package server

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/types"
	"go.uber.org/zap"
)

const (
	spectateMinSize = 1
	spectateMaxSize = MatchLobbyMaxSize - 1
)

// spectateQuery is the match-list query for a spectate find. A spectator whose client cannot load CDN levels
// (loadsCDNLevels false) never lists a lobby on one, whether or not the request names a level: a named level
// it cannot load simply finds nothing.
func spectateQuery(params *LobbySessionParameters, loadsCDNLevels bool) string {
	qparts := []string{
		"+label.open:T",
		"+label.lobby_type:public",
		fmt.Sprintf("+label.broadcaster.group_ids:/(%s)/", regexEscapeForBluge(params.GroupID.String())),
		fmt.Sprintf("+label.mode:%s", params.Mode.String()),
		fmt.Sprintf("+label.size:>=%d +label.size:<=%d", spectateMinSize, spectateMaxSize),
	}
	if params.Level != evr.LevelUnspecified {
		qparts = append(qparts, fmt.Sprintf("+label.level:%s", params.Level.String()))
	}
	if !loadsCDNLevels {
		qparts = append(qparts, cdnLevelExclusions()...)
	}
	return strings.Join(qparts, " ")
}

func (p *EvrPipeline) lobbyFindSpectate(ctx context.Context, logger *zap.Logger, session *sessionWS, params *LobbySessionParameters) error {

	var (
		limit   = 100
		minSize = spectateMinSize
		maxSize = spectateMaxSize
	)

	// Spectating joins through LobbyJoinEntrants, not lobbyJoin, so the level check is applied here: in the
	// query, and again per label below so a stale index cannot slip a CDN-level lobby through.
	selfParams, _ := LoadParams(ctx)
	query := spectateQuery(params, selfParams.LoadsCDNLevels())
	// create a delay timer
	listIntervalDelay := time.NewTimer(250 * time.Millisecond)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-listIntervalDelay.C:
		case <-time.After(3 * time.Second):
		}

		// list existing matches
		matches, err := LobbyList(ctx, p.nk, limit, minSize+1, maxSize+1, query)
		if err != nil {
			return fmt.Errorf("failed to find spectate match: %w", err)
		}

		if len(matches) != 0 {

			// Shuffle the matches for load distribution.
			// math/rand is fine: match ordering is non-security game logic.
			for i := range matches {
				j := rand.Intn(i + 1)
				matches[i], matches[j] = matches[j], matches[i]
			}

			slices.SortStableFunc(matches, func(a, b *api.Match) int {
				return int(a.Size - b.Size)
			})
			slices.Reverse(matches)

			labels := make([]*MatchLabel, 0, len(matches))
			for _, match := range matches {
				matchID := MatchIDFromStringOrNil(match.GetMatchId())
				if matchID.IsNil() {
					continue
				}
				label := &MatchLabel{}
				if err := json.Unmarshal([]byte(match.GetLabel().GetValue()), label); err != nil {
					logger.Debug("Failed to parse match label", zap.Error(err))
					continue
				}

				labels = append(labels, label)
			}

			// Sort the labels by whether there's spectators, then by size
			slices.SortStableFunc(labels, func(a, b *MatchLabel) int {
				if a.RoleCount(SpectatorRole) == 0 && b.RoleCount(SpectatorRole) > 0 {
					return -1
				} else if a.RoleCount(SpectatorRole) > 0 && b.RoleCount(SpectatorRole) == 0 {
					return 1
				}
				return int(a.Size - b.Size)
			})

			for _, label := range labels {
				if !selfParams.CanLoadLevel(label.Level) {
					logger.Debug("Spectate skipped a lobby whose level the client cannot load",
						zap.String("mid", label.ID.UUID.String()),
						zap.String("level", label.Level.String()),
						zap.String("client_version", selfParams.NevrRuntimeVersionOrEmpty()))
					continue
				}
				entrant, err := EntrantPresenceFromSession(session, uuid.Nil, SpectatorRole, types.Rating{}, label.GetGroupID().String(), 0, "")
				if err != nil {
					logger.Warn("Failed to create entrant presence", zap.String("session_id", session.ID().String()), zap.Error(err))
					continue
				}

				entrant.RoleAlignment = SpectatorRole

				if err := p.LobbyJoinEntrants(logger, label, entrant); err != nil {
					// Send the error to the client
					if err := SendEVRMessages(session, false, LobbySessionFailureFromError(label.Mode, label.GetGroupID(), err)); err != nil {
						logger.Debug("Failed to send error message", zap.Error(err))
						return err
					}
				}
				return nil
			}
		}
	}
}
