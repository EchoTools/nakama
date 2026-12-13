package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

const (
	MaxMatchListResults = 100
)

type MatchLabelMeta struct {
	TickRate  int
	Presences []*rtapi.UserPresence
	State     *MatchLabel
}

type PlayerTags struct {
	Group             uuid.UUID
	Mode              evr.Symbol
	Level             evr.Symbol
	PlayerGeoHash     string
	GameServerGeoHash string
	Latency           int
}

func NewPlayerTags(group uuid.UUID, mode, level evr.Symbol, playerGeoHash, gameServerGeoHash string, rtt int) PlayerTags {

	// Reduce the precision of the geohash to two characters
	if len(playerGeoHash) > 2 {
		playerGeoHash = playerGeoHash[:2]
	}
	if len(gameServerGeoHash) > 2 {
		gameServerGeoHash = gameServerGeoHash[:2]
	}

	// Reduce the precision of the latency to 10ms
	const precision_ms = 10

	return PlayerTags{
		Group:             group,
		Mode:              mode,
		Level:             level,
		PlayerGeoHash:     playerGeoHash,
		GameServerGeoHash: gameServerGeoHash,
		Latency:           ((rtt / 2) + (precision_ms / 2)) / precision_ms * precision_ms,
	}
}

func (t PlayerTags) AsMap() map[string]string {
	return map[string]string{
		"group":              t.Group.String(),
		"mode":               t.Mode.String(),
		"level":              t.Level.String(),
		"player_geohash":     t.PlayerGeoHash,
		"gameserver_geohash": t.GameServerGeoHash,
		"latency":            strconv.Itoa(t.Latency),
	}
}

type MatchStateTags struct {
	Type             LobbyType
	Mode             evr.Symbol
	Level            evr.Symbol
	OperatorID       string
	OperatorUsername string
	IPAddress        string
	Port             uint16
	Group            string
	Geohash          string
	Latitude         float64
	Longitude        float64
	ASNumber         int
}

func (t MatchStateTags) AsMap() map[string]string {
	return map[string]string{
		"type":              t.Type.String(),
		"mode":              t.Mode.String(),
		"level":             t.Level.String(),
		"operator_id":       t.OperatorID,
		"operator_username": t.OperatorUsername,
		"ext_ip":            t.IPAddress,
		"port":              strconv.Itoa(int(t.Port)),
		"group":             t.Group,
		"geohash":           t.Geohash,
		"latitude":          strconv.FormatFloat(t.Latitude, 'f', 2, 64),
		"longitude":         strconv.FormatFloat(t.Longitude, 'f', 2, 64),
		"as_number":         strconv.Itoa(t.ASNumber),
	}
}

type MatchmakingStatusTags struct {
	Mode      string
	Level     string
	Group     string
	PartySize string
}

func (t MatchmakingStatusTags) AsMap() map[string]string {
	return map[string]string{
		"mode":       t.Mode,
		"level":      t.Level,
		"group":      t.Group,
		"party_size": t.PartySize,
	}
}

var _ = Metrics(&EVRMetrics{})

type EVRMetrics struct {
	Metrics
}

func NewEVRMetrics(metrics Metrics) *EVRMetrics {
	return &EVRMetrics{
		Metrics: metrics,
	}
}

func (m *EVRMetrics) CountWebsocketOpened(delta int64) {
	m.Metrics.CountWebsocketOpened(delta)
	m.CustomCounter("session_evr_opened", nil, delta)
}

func (m *EVRMetrics) CountWebsocketClosed(delta int64) {
	m.Metrics.CountWebsocketClosed(delta)
	m.CustomCounter("session_evr_closed", nil, delta)
}

// ListMatchStates lists active authoritative matches and unmarshals their
// labels. minSize is the minimum presence count a match must have to be
// returned; pass 0 to include freshly-allocated matches that have not yet
// tracked any presence (e.g. a parking-lot or just-prepared social lobby).
//
// Historically this function hardcoded minSize=1, which hid newly-allocated
// social lobbies from BackfillSearchQuery-style callers — the underlying cause
// of the "6 players, 6 separate solo lobbies" bug that
// TestSocialLobbySearchAfterCreate documents.
func ListMatchStates(ctx context.Context, nk runtime.NakamaModule, query string, minSize int) ([]*MatchLabelMeta, error) {
	if query == "" {
		query = "*"
	}
	if minSize < 0 {
		minSize = 0
	}
	maxSize := MatchLobbyMaxSize

	matches, err := nk.MatchList(ctx, MaxMatchListResults, true, "", &minSize, &maxSize, query)
	if err != nil {
		return nil, err
	}

	var matchStates []*MatchLabelMeta
	for _, match := range matches {
		mt := MatchIDFromStringOrNil(match.MatchId)
		presences, tickRate, data, err := nk.(*RuntimeGoNakamaModule).matchRegistry.GetState(ctx, mt.UUID, mt.Node)
		if err != nil {
			return nil, err
		}

		state := MatchLabel{}
		if err := json.Unmarshal([]byte(data), &state); err != nil {
			return nil, err
		}

		matchStates = append(matchStates, &MatchLabelMeta{
			State:     &state,
			TickRate:  int(tickRate),
			Presences: presences,
		})
	}
	return matchStates, nil
}

func metricsUpdateLoop(ctx context.Context, logger runtime.Logger, nk *RuntimeGoNakamaModule, db *sql.DB) {

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	previouslySeenMatches := make(map[MatchStateTags]struct{})
	previouslySeenMatchmaking := make(map[MatchmakingStatusTags]struct{})
	previouslySeenPlayers := make(map[PlayerTags]struct{})

	for {

		select {
		case <-ctx.Done():
			// Context has been cancelled, return
			return
		case <-ticker.C:
		}
		seenMatches := make(map[MatchStateTags]struct{})

		operatorUsernames := make(map[uuid.UUID]string)

		// Get the match states
		// Metrics loop: minSize=1 preserves prior behavior of excluding empty
		// parking-lot matches from match-count metrics.
		matchStates, err := ListMatchStates(ctx, nk, "", 1)
		if err != nil {
			logger.WithField("error", err).Error("Error listing match states")
			continue
		}

		playerData := make(map[PlayerTags]int)

		matchPlayerCounts := make(map[MatchStateTags][]int)

		groupIDs := make(map[string]struct{})

		playerSet := make(map[string]struct{})

		for _, state := range matchStates {
			if state.State.GameServer == nil {
				continue
			}
			groupID := state.State.GetGroupID()
			groupIDs[groupID.String()] = struct{}{}
			operatorUsername, ok := operatorUsernames[state.State.GameServer.OperatorID]
			if !ok {
				account, err := nk.AccountGetId(ctx, state.State.GameServer.OperatorID.String())
				if err != nil {
					logger.WithField("error", err).Error("Error getting operator account")
					continue
				}
				if account == nil || account.User == nil {
					logger.WithField("operator_id", state.State.GameServer.OperatorID.String()).Error("Operator account or user is nil")
					continue
				}
				operatorUsername = account.User.Username
				operatorUsernames[state.State.GameServer.OperatorID] = operatorUsername
			}

			stateTags := MatchStateTags{
				Type:             state.State.LobbyType,
				Mode:             state.State.Mode,
				Level:            state.State.Level,
				OperatorID:       state.State.GameServer.OperatorID.String(),
				OperatorUsername: operatorUsername,
				Group:            groupID.String(),
				IPAddress:        state.State.GameServer.Endpoint.ExternalIP.String(),
				Port:             state.State.GameServer.Endpoint.Port,
				Geohash:          state.State.GameServer.GeoHash,
				Latitude:         state.State.GameServer.Latitude,
				Longitude:        state.State.GameServer.Longitude,
				ASNumber:         state.State.GameServer.ASNumber,
			}

			activePlayerCount := 0
			for _, p := range state.State.Players {
				if _, ok := playerSet[p.UserID]; !ok {
					activePlayerCount++
					playerSet[p.UserID] = struct{}{}
				}
			}

			matchPlayerCounts[stateTags] = append(matchPlayerCounts[stateTags], activePlayerCount)

			for _, player := range state.State.Players {
				tags := NewPlayerTags(groupID, state.State.Mode, state.State.Level, player.GeoHash, state.State.GameServer.GeoHash, player.PingMillis)
				playerData[tags] += 1
			}
		}

		seenPlayers := make(map[PlayerTags]struct{})
		// Update the player to game server relationship metrics
		for tags, count := range playerData {
			seenPlayers[tags] = struct{}{}
			tagMap := tags.AsMap()
			nk.metrics.CustomGauge("player_geodata_gauge", tagMap, float64(count))
		}

		// Zero out the metrics for the previously seen, but not currently seen players
		for tags := range previouslySeenPlayers {
			if _, ok := seenPlayers[tags]; !ok {
				tagMap := tags.AsMap()
				nk.metrics.CustomGauge("player_geodata_gauge", tagMap, 0)
			}
		}

		previouslySeenPlayers = seenPlayers

		// Update the metrics
		for tags, matchCounts := range matchPlayerCounts {

			seenMatches[tags] = struct{}{}

			playerCount := 0
			for _, match := range matchCounts {
				playerCount += match
			}

			tagMap := tags.AsMap()

			nk.metrics.CustomGauge("match_active_gauge", tagMap, float64(len(matchCounts)))
			nk.metrics.CustomGauge("player_active_gauge", tagMap, float64(playerCount))
		}

		// Zero out the metrics for the previously seen, but not currently seen matches
		for tags := range previouslySeenMatches {
			if _, ok := seenMatches[tags]; !ok {
				tagMap := tags.AsMap()
				nk.metrics.CustomGauge("match_active_gauge", tagMap, 0)
				nk.metrics.CustomGauge("player_active_gauge", tagMap, 0)
			}
		}

		previouslySeenMatches = seenMatches

		// Update linked headset counts
		if linkedUsers, err := CountLinkedUsers(ctx, nk, db); err != nil {
			logger.WithField("error", err).Error("Error counting linked users")
		} else {
			nk.metrics.CustomGauge("linked_users_count_gauge", nil, float64(linkedUsers))
		}

		// Update the geomap data
		locations := make(map[string][]float64)

		for _, state := range matchStates {
			if state.State.GameServer == nil || state.State.GameServer.Endpoint.GetExternalIP() == "" {
				continue
			}
			locations[state.State.GameServer.Endpoint.GetExternalIP()] = []float64{
				state.State.GameServer.Latitude,
				state.State.GameServer.Longitude,
			}
		}

		seenMatchmaking := make(map[MatchmakingStatusTags]struct{})
		// Matchmaking gauge
		matchmakingPlayers := make(map[MatchmakingStatusTags]int)
		for groupID := range groupIDs {

			presences, err := nk.StreamUserList(StreamModeMatchmaking, groupID, "", "", false, true)
			if err != nil {
				logger.WithField("error", err).Error("Error listing matchmaking presences")
				continue
			}

			for _, presence := range presences {
				lobbyParams := LobbySessionParameters{}
				if err := json.Unmarshal([]byte(presence.GetStatus()), &lobbyParams); err != nil {
					logger.WithField("error", err).Error("Error unmarshalling matchmaking presence")
					continue
				}

				tags := MatchmakingStatusTags{
					Mode:      lobbyParams.Mode.String(),
					Level:     boundLevelMetricTag(lobbyParams.Level),
					Group:     groupID,
					PartySize: strconv.Itoa(lobbyParams.GetPartySize()),
				}
				matchmakingPlayers[tags] += 1
			}

			for tags, count := range matchmakingPlayers {
				seenMatchmaking[tags] = struct{}{}
				tagMap := tags.AsMap()
				nk.metrics.CustomGauge("matchmaking_active_gauge", tagMap, float64(count))
			}

		}
		// Zero out the metrics for the previously seen, but not currently seen matches
		for tags := range previouslySeenMatchmaking {
			if _, ok := seenMatchmaking[tags]; !ok {
				tagMap := tags.AsMap()
				nk.metrics.CustomGauge("matchmaking_active_gauge", tagMap, 0)
			}
		}
		previouslySeenMatchmaking = seenMatchmaking
	}
}

func CountLinkedUsers(ctx context.Context, nk runtime.NakamaModule, db *sql.DB) (int, error) {
	query := `
	SELECT COUNT(DISTINCT user_id) 
	FROM user_device 
	WHERE id LIKE 'OVR-%' OR id LIKE 'DMO-%';
	`
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	var count int
	for rows.Next() {
		if err := rows.Scan(&count); err != nil {
			return 0, err
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return count, nil
}
