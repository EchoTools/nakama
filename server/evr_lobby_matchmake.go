package server

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

const (
	LatencyCacheRefreshInterval = time.Hour * 3
	LatencyCacheExpiry          = time.Hour * 72 // 3 hours

	LatencyCacheStorageKey = "LatencyCache"
)

const (
	MatchmakingStartGracePeriod = 10 * time.Second
	MadeMatchBackfillDelay      = 15 * time.Second
)

var (
	ErrMatchmakingPingTimeout        = NewLobbyErrorf(Timeout, "Ping timeout")
	ErrMatchmakingTimeout            = NewLobbyErrorf(Timeout, "Matchmaking timeout")
	ErrMatchmakingNoAvailableServers = NewLobbyError(ServerFindFailed, "No available servers")
	ErrMatchmakingCanceled           = NewLobbyErrorf(BadRequest, "Matchmaking canceled")
	ErrMatchmakingCanceledByPlayer   = NewLobbyErrorf(BadRequest, "Matchmaking canceled by player")
	ErrMatchmakingCanceledByParty    = NewLobbyErrorf(BadRequest, "Matchmaking canceled by party member")
	ErrMatchmakingRestarted          = NewLobbyErrorf(BadRequest, "matchmaking restarted")
	ErrMatchmakingUnknownError       = NewLobbyErrorf(InternalError, "Unknown error")
	MatchmakingStreamSubject         = uuid.NewV5(uuid.Nil, "matchmaking").String()
	MatchmakerStorageCollection      = "Matchmaker"
	MatchmakerLatestCandidatesKey    = "latestCandidates"
	MatchmakingConfigStorageKey      = "config"
)

// RegionFallbackInfo contains information about alternative servers when requested region has none
type RegionFallbackInfo struct {
	RequestedRegions    []string
	RequestedRegionCode string // The primary requested region code for display
	ServerCount         int    // Number of servers in the requested region
	ClosestServer       *MatchLabel
	ClosestRegion       string
	ClosestLatencyMs    int
}

// ErrMatchmakingNoServersInRegion is returned when no servers are available in the requested region,
// but servers are available in other regions
type ErrMatchmakingNoServersInRegion struct {
	FallbackInfo *RegionFallbackInfo
}

func (e ErrMatchmakingNoServersInRegion) Error() string {
	if e.FallbackInfo != nil {
		serverMsg := fmt.Sprintf("There are %d servers", e.FallbackInfo.ServerCount)
		if e.FallbackInfo.ServerCount == 0 {
			serverMsg = "No servers are available"
		}
		return fmt.Sprintf("server find failed: %s in region code %s, but a server is available in %s (%dms)",
			serverMsg, e.FallbackInfo.RequestedRegionCode, e.FallbackInfo.ClosestRegion, e.FallbackInfo.ClosestLatencyMs)
	}
	return "server find failed: No servers available in requested region"
}

type MatchmakingTicketParameters struct {
	MinCount                int
	MaxCount                int
	CountMultiple           int
	IncludeSBMMRanges       bool
	IncludeEarlyQuitPenalty bool
}

func (m *MatchmakingTicketParameters) MarshalText() ([]byte, error) {
	// encode it as minCount/maxCount/countMultiple/includeRankRange/includeEarlyQuitPenalty
	s := fmt.Sprintf("%d/%d/%d/%t/%t", m.MinCount, m.MaxCount, m.CountMultiple, m.IncludeSBMMRanges, m.IncludeEarlyQuitPenalty)
	return []byte(s), nil
}

func (m *MatchmakingTicketParameters) UnmarshalText(text []byte) error {

	parts := strings.Split(string(text), "/")
	if len(parts) != 5 {
		return fmt.Errorf("invalid MatchmakingTicketParameters format")
	}

	minCount, err := strconv.Atoi(parts[0])
	if err != nil {
		return err
	}

	maxCount, err := strconv.Atoi(parts[1])
	if err != nil {
		return err
	}

	countMultiple, err := strconv.Atoi(parts[2])
	if err != nil {
		return err
	}

	includeRankRange := parts[3] == "true"
	includeEarlyQuitPenalty := parts[4] == "true"

	m.MinCount = minCount
	m.MaxCount = maxCount
	m.CountMultiple = countMultiple
	m.IncludeSBMMRanges = includeRankRange
	m.IncludeEarlyQuitPenalty = includeEarlyQuitPenalty

	return nil
}

var DefaultMatchmakerTicketConfigs = map[evr.Symbol]MatchmakingTicketParameters{
	evr.ModeArenaPublic: {
		MinCount:                2,
		MaxCount:                100,
		CountMultiple:           2,
		IncludeSBMMRanges:       false,
		IncludeEarlyQuitPenalty: false,
	},
	evr.ModeCombatPublic: {
		MinCount:                2,
		MaxCount:                100,
		CountMultiple:           2,
		IncludeSBMMRanges:       false,
		IncludeEarlyQuitPenalty: false,
	},
}

const (
	// partyFormationTimeoutDefault is how long a party waits for all of its
	// members to start matchmaking before submitting the first ticket with
	// whoever is ready.
	partyFormationTimeoutDefault = 15 * time.Second
	// partyFormationPollIntervalDefault is how often the formation phase
	// re-checks which members have arrived on the matchmaking stream.
	partyFormationPollIntervalDefault = 1 * time.Second
)

// partyFormationTiming returns the formation window and its poll interval.
//
// Zero fields on the pipeline mean "use the defaults"; they exist so tests can
// compress the window instead of spending it in real time. Same arrangement as
// pollFollowInterval / pollFollowMaxDuration.
func (p *EvrPipeline) partyFormationTiming() (timeout, pollInterval time.Duration) {
	timeout = p.partyFormationTimeout
	if timeout <= 0 {
		timeout = partyFormationTimeoutDefault
	}
	pollInterval = p.partyFormationPollInterval
	if pollInterval <= 0 {
		pollInterval = partyFormationPollIntervalDefault
	}
	return timeout, pollInterval
}

func (p *EvrPipeline) matchmakingTicketTimeout() time.Duration {
	maxIntervals := p.config.GetMatchmaker().MaxIntervals
	intervalSecs := p.config.GetMatchmaker().IntervalSec
	return time.Duration(maxIntervals*intervalSecs) * time.Second
}

func (p *EvrPipeline) lobbyMatchMakeWithFallback(ctx context.Context, logger *zap.Logger, session *sessionWS, lobbyParams *LobbySessionParameters, lobbyGroup *LobbyGroup, _ ...*EvrMatchPresence) (err error) {

	stream := lobbyParams.GuildGroupStream()
	count, err := p.nk.StreamCount(stream.Mode, stream.Subject.String(), "", stream.Label)
	if err != nil {
		logger.Error("Failed to get stream count", zap.Error(err))
	}

	// If there are fewer players online, reduce the fallback delay

	var (
		mmInterval               = time.Duration(p.config.GetMatchmaker().IntervalSec) * time.Second
		matchmakingTicketTimeout = time.Duration(p.config.GetMatchmaker().MaxIntervals) * mmInterval
		timeoutTimer             = time.NewTimer(lobbyParams.MatchmakingTimeout)
		fallbackInterval         = max(mmInterval, min(lobbyParams.FallbackTimeout, matchmakingTicketTimeout-mmInterval))
		fallbackTimer            = time.NewTimer(fallbackInterval)
		currentTicket            string // Only allow one ticket at a time
		fallbackCount            int    // Number of times the fallback has fired
		initialFailsafeTimeout   = lobbyParams.FailsafeTimeout
	)

	ticketConfig, ok := DefaultMatchmakerTicketConfigs[lobbyParams.Mode]
	if !ok && lobbyParams.Mode != evr.ModeSocialPublic {
		return fmt.Errorf("matchmaking ticket config not found for mode %s", lobbyParams.Mode)
	}

	if !strings.Contains(p.node, "dev") {
		// If there are fewer than SBMMMinPlayerCount players online, reduce the fallback delay
		if count < ServiceSettings().Matchmaking.SBMMMinPlayerCount {
			ticketConfig.IncludeSBMMRanges = false
		}
	}
	defer func() {
		// Clean up the current ticket on exit
		if currentTicket != "" {
			session.matchmaker.Remove([]string{currentTicket})
		}
	}()

	// Helper to replace the current ticket with a new one
	replaceTicket := func(newTicketConfig MatchmakingTicketParameters) error {
		// Remove the existing ticket first to ensure only one ticket at a time
		if currentTicket != "" {
			session.matchmaker.Remove([]string{currentTicket})
			currentTicket = ""
		}

		ticket, addErr := p.addTicket(ctx, logger, session, lobbyParams, lobbyGroup, newTicketConfig)
		if addErr != nil {
			if addErr != ErrMatchmakingTicketLimitReached {
				return fmt.Errorf("failed to add ticket: %w", addErr)
			}
			// Ticket limit reached - continue waiting
			return nil
		}
		if ticket != "" {
			currentTicket = ticket
		}
		return nil
	}

	// Formation phase: if in a party, wait up to 15 seconds for all
	// members to start matchmaking before submitting the first ticket.
	// Solo players or single-member parties skip this phase entirely.
	// So does a tablet party: the wait gives party group members time to
	// hit matchmaking, and a tablet party's members never do (the game
	// client drops a member's find, CR15NetGame::FindIfPartyHost echovr.exe
	// 0x14016afc0; members follow the leader from party data), so for it
	// the wait always ran out.
	if lobbyGroup.IsTablet() && lobbyGroup.Size() > 1 {
		logger.Info("Tablet party: submitting ticket without the formation wait",
			zap.String("party_id", lobbyGroup.IDStr()), zap.Int("party_size", lobbyGroup.Size()))
	} else if lobbyGroup != nil && lobbyGroup.Size() > 1 {
		formationTimeout, formationPollInterval := p.partyFormationTiming()
		formationTimer := time.NewTimer(formationTimeout)
		defer formationTimer.Stop()

		// Poll ticker for checking party readiness. Using a ticker (instead of
		// time.After per iteration) avoids leaking a timer channel on every loop tick.
		pollTicker := time.NewTicker(formationPollInterval)
		defer pollTicker.Stop()

		// Wait for all party members to be on the matchmaking stream,
		// or for the formation timer to fire, or for the context to
		// be cancelled (e.g., a member cancels matchmaking).
		partyStream := PresenceStream{Mode: StreamModeParty, Subject: lobbyGroup.ID(), Label: session.pipeline.node}
		mmStream := lobbyParams.MatchmakingStream()
	formationLoop:
		for {
			select {
			case <-ctx.Done():
				return nil // Cancelled during formation (BAC-023)
			case <-formationTimer.C:
				// Formation timeout fired. Submit ticket with whoever
				// is ready. Members NOT on the matchmaking stream are
				// excluded from the ticket but remain in the party.
				logger.Info("Formation timeout -- submitting ticket with ready members",
					zap.Int("party_size", lobbyGroup.Size()))
				break formationLoop
			case <-pollTicker.C:
				// Check if all party members are now on the matchmaking stream.
				partyPresences := session.tracker.ListByStream(partyStream, true, true)
				allReady := true
				for _, pp := range partyPresences {
					if session.tracker.GetLocalBySessionIDStreamUserID(pp.ID.SessionID, mmStream, pp.UserID) == nil {
						allReady = false
						break
					}
				}
				if allReady {
					logger.Info("All party members ready -- submitting ticket early",
						zap.Int("party_size", lobbyGroup.Size()))
					break formationLoop
				}
			}
		}
	}

	// A find that was cancelled on its way here (replaced by a newer find, or
	// cancelled by the player) submits nothing. Its ticket would be live, in
	// this find's mode, until the loop below saw the cancel.
	if ctx.Err() != nil {
		return nil
	}

	// Add initial ticket (after formation phase for parties, immediately for solo)
	if err := replaceTicket(ticketConfig); err != nil {
		return err
	}

	// rebuildCh is signalled by cancelTicketForLateArrival when a late
	// party member arrives and the current ticket must be rebuilt with the
	// full party. May be nil when there is no party.
	var rebuildCh <-chan struct{}
	if lobbyGroup != nil {
		rebuildCh = lobbyGroup.TicketRebuildCh()
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timeoutTimer.C:
			logger.Debug("Matchmaking timeout")
			return ErrMatchmakingTimeout

		case <-rebuildCh:
			// A late party member arrived. Rebuild immediately with the
			// full party. replaceTicket removes currentTicket itself: the
			// signal does not mean the canceller removed it. A signal sent
			// while this loop held no ticket yet (formation) is still
			// buffered after the first submit, and the canceller's removal
			// never saw that ticket. Removing an already-removed ticket is
			// a no-op.
			logger.Info("Ticket rebuild triggered by late party arrival",
				zap.Int("party_size", lobbyGroup.Size()))
			if err := replaceTicket(ticketConfig); err != nil {
				return err
			}

		case <-fallbackTimer.C:
			fallbackCount++

			// On first fallback: relax Nakama-level count constraints.
			if fallbackCount == 1 {
				ticketConfig.MinCount = 2
				ticketConfig.MaxCount = 8
			}

			// Progressively reduce the failsafe timeout so isUndersizedMatch
			// allows smaller matches sooner. Each fallback cycle reduces the
			// remaining failsafe proportionally. The failsafe_timeout is
			// written into the ticket's numeric properties and read by the
			// matchmaker processor's isUndersizedMatch check.
			elapsed := time.Since(lobbyParams.MatchmakingTimestamp)
			remaining := initialFailsafeTimeout - elapsed
			if remaining < 0 {
				remaining = 0
			}
			lobbyParams.FailsafeTimeout = remaining

			logger.Debug("Matchmaking fallback, refreshing ticket with relaxed criteria",
				zap.Int("fallback_count", fallbackCount),
				zap.Duration("elapsed", elapsed),
				zap.Duration("failsafe_remaining", remaining))

			// Replace the ticket — this keeps it in activeIndexes and
			// updates the failsafe_timeout property.
			if err := replaceTicket(ticketConfig); err != nil {
				return err
			}

			// Reset the fallback timer for the next cycle.
			fallbackTimer.Reset(fallbackInterval)
		}
	}
}

// ErrMatchmakingTicketLimitReached is returned when the matchmaking ticket limit for the interval is reached
var ErrMatchmakingTicketLimitReached = NewLobbyErrorf(BadRequest, "matchmaking ticket limit reached for this interval")

func (p *EvrPipeline) addTicket(ctx context.Context, logger *zap.Logger, session *sessionWS, lobbyParams *LobbySessionParameters, lobbyGroup *LobbyGroup, ticketConfig MatchmakingTicketParameters) (string, error) {
	var err error

	// Check if we've exceeded the maximum matchmaking tickets for this interval
	maxTickets := ServiceSettings().Matchmaking.MaxMatchmakingTickets
	if maxTickets <= 0 {
		maxTickets = 24 // default
	}

	stream := lobbyParams.MatchmakingStream()
	streamCount, err := p.nk.StreamCount(stream.Mode, stream.Subject.String(), stream.Subcontext.String(), stream.Label)
	if err != nil {
		logger.Warn("Failed to get matchmaking stream count", zap.Error(err))
	} else if streamCount >= maxTickets {
		logger.Debug("Matchmaking ticket limit reached, skipping ticket creation",
			zap.Int("current_count", streamCount),
			zap.Int("max_tickets", maxTickets))
		return "", ErrMatchmakingTicketLimitReached
	}

	query, stringProps, numericProps := lobbyParams.MatchmakingParameters(&ticketConfig)

	// Detect player archetype from rolling stats and add to ticket properties.
	if ServiceSettings().Matchmaking.ArchetypeDetectionEnabled() {
		threshold := ServiceSettings().Matchmaking.NewPlayerMaxGames
		archetypeStats, gamesPlayed, arcErr := LoadArchetypeStats(ctx, p.db, logger, session.UserID().String(), lobbyParams.GroupID.String())
		if arcErr != nil {
			logger.Debug("Failed to load archetype stats, defaulting to rookie", zap.Error(arcErr))
			stringProps["archetype"] = ArchetypeRookie
		} else {
			stringProps["archetype"] = DetectArchetype(archetypeStats, gamesPlayed, threshold)
		}
	}

	// Known limitation: for party tickets, has_suspension_history and
	// games_played reflect only the leader, not all party members. A toxic
	// or new party member bypasses separation when the leader is clean.

	// The matchmaker will always prioritize the players that are about to timeout.
	priorityThreshold := time.Now().UTC().Add((p.matchmakingTicketTimeout() / 3) * 2)

	stringProps["priority_threshold"] = priorityThreshold.UTC().Format(time.RFC3339)

	minCount := ticketConfig.MinCount
	maxCount := ticketConfig.MaxCount
	countMultiple := ticketConfig.CountMultiple

	ticket := ""
	otherPresences := []*PresenceID{}
	sessionID := session.ID().String()
	if lobbyGroup != nil && lobbyGroup.Size() > 1 {

		// Only the party leader submits matchmaking tickets; non-leaders are
		// included automatically via the leader's ticket.
		leader := lobbyGroup.GetLeader()
		if leader == nil || leader.SessionId != sessionID {
			logger.Warn("Non-leader party member attempted to submit matchmaking ticket")
			return "", fmt.Errorf("non-leader party member cannot submit matchmaking ticket")
		}

		// Matchmake with the lobby group via the party handler.
		ticket, otherPresences, err = lobbyGroup.MatchmakerAdd(sessionID, session.pipeline.node, query, minCount, maxCount, countMultiple, stringProps, numericProps)
		if err != nil {
			return "", fmt.Errorf("failed to add party matchmaker ticket: %w", err)
		}

	} else {
		// This is a solo matchmaker.
		presences := []*MatchmakerPresence{
			{
				UserId:    session.UserID().String(),
				SessionId: session.ID().String(),
				Username:  session.Username(),
				Node:      p.node,
				SessionID: session.id,
			},
		}

		// If the user is not in a party, the must submit the ticket through the matchmaker instead of the party handler.
		ticket, _, err = session.matchmaker.Add(ctx, presences, sessionID, "", query, minCount, maxCount, countMultiple, stringProps, numericProps)
		if err != nil {
			logger.Error("Failed to add solo matchmaker ticket", zap.Error(err), zap.String("query", query), zap.Any("string_properties", stringProps), zap.Any("numeric_properties", numericProps))
			return "", fmt.Errorf("failed to add solo matchmaker ticket: %w", err)
		}

	}

	logger.Debug("Matchmaking ticket added", zap.String("query", query), zap.Any("string_properties", stringProps), zap.Any("numeric_properties", numericProps), zap.Any("ticket_config", ticketConfig), zap.String("ticket", ticket), zap.Any("presences", otherPresences))

	return ticket, nil
}

// mroundRTT rounds the rtt to the nearest modulus
func mroundRTT[T time.Duration | int](rtt T, modulus T) T {
	if rtt == 0 {
		return 0
	}
	if rtt <= modulus {
		return rtt
	}
	r := float64(rtt) / float64(modulus)
	return T(math.Round(r)) * modulus
}

// LatencyCmp compares by latency, round to the nearest 10ms
func LatencyCmp[T int | time.Duration](i, j T, mround T) bool {
	// Round to the closest 10ms
	return mroundRTT(i, mround) < mroundRTT(j, mround)
}

type MatchmakingSettings struct {
	DisableArenaBackfill   bool     `json:"disable_arena_backfill"`    // Disable backfilling for arena matches
	BackfillQueryAddon     string   `json:"backfill_query_addon"`      // Additional query to add to the matchmaking query
	LobbyBuilderQueryAddon string   `json:"lobby_builder_query_addon"` // Additional query to add to the matchmaking query
	CreateQueryAddon       string   `json:"create_query_addon"`        // Additional query to add to the matchmaking query
	MatchmakerQueryAddon   string   `json:"matchmaker_query_addon"`    // Additional query to add to the matchmaking query
	LobbyGroupName         string   `json:"group_id"`                  // Group ID to matchmake with
	StaticRatingMu         *float64 `json:"static_rating_mu"`          // The static rating mu to use
	StaticRatingSigma      *float64 `json:"static_rating_sigma"`       // The static rating sigma to use
	Divisions              []string `json:"divisions"`                 // The division to use
	ExcludedDivisions      []string `json:"excluded_divisions"`        // The division to use

	// Match lock fields for moderation - forces player to follow a leader
	MatchLockLeaderDiscordID string `json:"match_lock_leader_discord_id,omitempty"` // Discord ID of the leader to follow
	MatchLockOperatorUserID  string `json:"match_lock_operator_user_id,omitempty"`  // User ID of the operator who set the lock
	MatchLockReason          string `json:"match_lock_reason,omitempty"`            // Reason for the lock
	MatchLockEnabledAt       int64  `json:"match_lock_enabled_at,omitempty"`        // Unix timestamp when lock was enabled
}

// IsMatchLocked returns true if the user has an active match lock
func (m *MatchmakingSettings) IsMatchLocked() bool {
	return m.MatchLockLeaderDiscordID != "" && m.MatchLockEnabledAt > 0
}

func (MatchmakingSettings) StorageMeta() StorableMetadata {
	return StorableMetadata{
		Collection: MatchmakerStorageCollection,
		Key:        MatchmakingConfigStorageKey,
	}
}

func (m MatchmakingSettings) SetStorageMeta(meta StorableMetadata) {
	// MatchmakingSettings doesn't track version, so nothing to set
}

func (MatchmakingSettings) StorageIndexes() []StorableIndexMeta {
	return []StorableIndexMeta{{
		Name:           ActivePartyGroupIndex,
		Collection:     MatchmakerStorageCollection,
		Key:            MatchmakingConfigStorageKey,
		Fields:         []string{"group_id"},
		SortableFields: nil,
		MaxEntries:     100000,
		IndexOnly:      false,
	}}
}

func LoadMatchmakingSettings(ctx context.Context, nk runtime.NakamaModule, userID string) (settings MatchmakingSettings, err error) {
	err = StorableRead(ctx, nk, userID, &settings, true)
	return
}

func StoreMatchmakingSettings(ctx context.Context, nk runtime.NakamaModule, userID string, settings MatchmakingSettings) error {
	err := StorableWrite(ctx, nk, userID, settings)
	return err
}

const JoinDirectiveStorageKey = "join"
const JoinDirectiveMatchIDIndex = "Index_JoinDirective_MatchID"

type JoinDirective struct {
	MatchID       MatchID `json:"match_id"`
	Role          string  `json:"role,omitempty"`
	HostDiscordID string  `json:"host_discord_id,omitempty"`
	meta          StorableMetadata
}

func (JoinDirective) StorageMeta() StorableMetadata {
	return StorableMetadata{
		Collection: MatchmakerStorageCollection,
		Key:        JoinDirectiveStorageKey,
	}
}

func (j *JoinDirective) SetStorageMeta(meta StorableMetadata) {
	j.meta = meta
}

func (JoinDirective) StorageIndexes() []StorableIndexMeta {
	return []StorableIndexMeta{{
		Name:       JoinDirectiveMatchIDIndex,
		Collection: MatchmakerStorageCollection,
		Key:        JoinDirectiveStorageKey,
		Fields:     []string{"match_id"},
		MaxEntries: 100000,
	}}
}

func LoadJoinDirective(ctx context.Context, nk runtime.NakamaModule, userID string) (*JoinDirective, error) {
	directive := &JoinDirective{}
	if err := StorableRead(ctx, nk, userID, directive, false); err != nil {
		return nil, err
	}
	return directive, nil
}

func StoreJoinDirective(ctx context.Context, nk runtime.NakamaModule, userID string, directive *JoinDirective) error {
	return StorableWrite(ctx, nk, userID, directive)
}

func DeleteJoinDirective(ctx context.Context, nk runtime.NakamaModule, userID string) error {
	meta := JoinDirective{}.StorageMeta()
	return nk.StorageDelete(ctx, []*runtime.StorageDelete{{
		Collection: meta.Collection,
		Key:        meta.Key,
		UserID:     userID,
	}})
}

type LatencyMetric struct {
	Endpoint  evr.Endpoint
	RTT       time.Duration
	Timestamp time.Time
}

// String returns a string representation of the endpoint
func (e *LatencyMetric) String() string {
	return fmt.Sprintf("EndpointRTT(InternalIP=%s, ExternalIP=%s, RTT=%s, Timestamp=%s)", e.Endpoint.InternalIP, e.Endpoint.ExternalIP, e.RTT, e.Timestamp)
}

// ID returns a unique identifier for the endpoint
func (e *LatencyMetric) ID() string {
	return e.Endpoint.GetExternalIP()
}

// The key used for matchmaking properties
func (e *LatencyMetric) AsProperty() (string, float64) {
	k := RTTPropertyPrefix + EncodeEndpointID(e.Endpoint.ExternalIP.String())
	v := float64(e.RTT / time.Millisecond)
	return k, v
}
