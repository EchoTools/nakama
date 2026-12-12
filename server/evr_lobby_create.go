package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"go.uber.org/zap"
)

func (p *EvrPipeline) lobbyCreate(ctx context.Context, logger *zap.Logger, session Session, params *LobbySessionParameters) (MatchID, error) {
	nk := p.nk

	// A level the creator, or (for a party leader) a member, cannot load becomes the mode's default.
	var memberSessionIDs []uuid.UUID
	if ws, ok := session.(*sessionWS); ok {
		if group, isLeader := p.currentLobbyParty(ws, params); isLeader {
			memberSessionIDs = partyMemberSessionIDs(group, ws.ID())
		}
	}
	selfParams, _ := LoadParams(ctx)
	unsetLevelIfUnloadable(logger, nk.sessionRegistry, selfParams, memberSessionIDs, params, "create")

	// Do authorization checks related to the guild.
	if err := p.lobbyAuthorize(ctx, logger, session, params); err != nil {
		logger.Warn("Failed to authorize create session request", zap.Error(err))
		return MatchID{}, err
	}

	settings := &MatchSettings{
		Mode:             params.Mode,
		Level:            params.Level,
		StartTime:        time.Now().UTC(),
		SpawnedBy:        session.UserID().String(),
		Owner:            session.UserID().String(),
		GroupID:          params.GroupID,
		RequiredFeatures: params.RequiredFeatures,
		TeamAlignments:   map[string]int{session.UserID().String(): params.Role},
	}

	var latestRTTs map[string]int
	if params.latencyHistory != nil {
		if lh := params.latencyHistory.Load(); lh != nil {
			latestRTTs = lh.LatestRTTs()
		}
	}

	userBL := loadUserBlacklist(ctx, nk, session.UserID().String())

	queryAddon := ServiceSettings().Matchmaking.QueryAddons.Create
	label, err := LobbyGameServerAllocate(ctx, NewRuntimeGoLogger(logger), nk, []string{params.GroupID.String()}, latestRTTs, settings, []string{params.RegionCode}, false, false, queryAddon, userBL.IPs())
	if err != nil {
		// Check if this is a region fallback error - for lobby create, auto-select closest
		var regionErr ErrMatchmakingNoServersInRegion
		if errors.As(err, &regionErr) && regionErr.FallbackInfo != nil {
			logger.Info("Auto-selecting closest server for lobby creation (no servers in requested region)",
				zap.String("requested_region", params.RegionCode),
				zap.String("selected_region", regionErr.FallbackInfo.ClosestRegion),
				zap.Int("latency_ms", regionErr.FallbackInfo.ClosestLatencyMs))

			// Allocate without region requirement to get the closest server
			label, err = LobbyGameServerAllocate(ctx, NewRuntimeGoLogger(logger), nk, []string{params.GroupID.String()}, latestRTTs, settings, nil, false, false, queryAddon, userBL.IPs())
		}

		if err != nil {
			if strings.Contains(err.Error(), "bad request: feature not supported") {
				err = NewLobbyErrorf(BadRequest, "required features not supported")
			}
			logger.Warn("Failed to allocate game server", zap.Error(err), zap.Any("settings", settings))
			return MatchID{}, err
		}
	}

	// Return the prepared session
	matchID := label.ID

	// Post to Discord sessions channel if available
	if appBot := globalAppBot.Load(); appBot != nil && appBot.sessionsManager != nil {
		// Get the guild group for this session
		if guildGroup := appBot.guildGroupRegistry.Get(params.GroupID.String()); guildGroup != nil {
			if err := appBot.sessionsManager.PostSessionMessage(label, guildGroup); err != nil {
				logger.Warn("Failed to post session message to Discord", zap.Error(err))
			}
		}
	}

	return matchID, nil
}
