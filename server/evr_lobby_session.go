package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

func (p *EvrPipeline) handleLobbySessionRequest(ctx context.Context, logger *zap.Logger, session *sessionWS, in evr.LobbySessionRequest, lobbyParams *LobbySessionParameters) error {
	var err error
	var matchID MatchID

	switch in.(type) {
	case *evr.LobbyFindSessionRequest:

		// If a "next match ID" is set, send the user to that match. (i.e. Echo Taxi)
		if !lobbyParams.NextMatchID.IsNil() {

			p.nk.metrics.CustomCounter("lobby_join_next_match", lobbyParams.MetricsTags(), 1)
			logger.Info("Joining next match", zap.String("mid", lobbyParams.NextMatchID.UUID.String()))
			joinErr := p.lobbyJoin(ctx, logger, session, lobbyParams, lobbyParams.NextMatchID)
			// Observer: log reconnect outcome.
			if lc := getMatchLifecycle(session); lc != nil {
				if joinErr == nil {
					lc.TransitionTo(StateInMatch, "reconnected", WithMatchID(lobbyParams.NextMatchID.String()))
				} else {
					lc.Transition(StateIdle, "reconnect failed, reservation expired")
				}
			}
			return joinErr
		}

		if len(lobbyParams.RequiredFeatures) > 0 {
			// reject matchmaking with required features
			return NewLobbyErrorf(MissingEntitlement, "required features not supported in matchmaking.")
		}

		// Rewrite mode 'echo_arena_public_ai' as 'echo_combat' for PCVR users (unless Global Developer)
		if lobbyParams.Mode == evr.ModeArenaPublicAI {

			isGlobalDeveloper, err := CheckSystemGroupMembership(ctx, p.db, session.userID.String(), GroupGlobalDevelopers)
			if err != nil {
				logger.Warn("Failed to check Global Developers group membership", zap.Error(err))
			}

			if isGlobalDeveloper {
				// Allow Global Developers to use AI CO-OP mode directly
			} else {
				params, ok := LoadParams(ctx)
				if ok && params.IsPCVR() {
					lobbyParams.Mode = evr.ModeCombatPublic
					lobbyParams.Level = evr.LevelUnspecified
				} else {
					return NewLobbyErrorf(BadRequest, "mode `%s` not supported", lobbyParams.Mode.String())
				}
			}
		}

		if lobbyParams.Role == evr.TeamSpectator {
			// Spectators are only allowed in arena and combat matches.
			//
			// Validated BEFORE the teardown below, and returned rather than
			// stored. Both halves of that broke at 55834b2c6 ("Add detailed
			// matchmaking errors"), which dropped the trailing
			// session.SendEvr(params.ResponseFromError(err)) reader and closed
			// the case with a bare `return nil`. That orphaned this branch's
			// `err = NewLobbyErrorf(...)`: the only remaining readers of the
			// function-scoped `err` were in the non-spectator branch, so the
			// rejection was discarded, the function reported success, and the
			// party teardown below it had already run.
			//
			// Checking ahead of the teardown is a DECISION — recorded in #581,
			// which resolved KEEP — and not a rule inherited from anywhere. It
			// follows the precedent of 1fa4f2823 / PR #392, which took
			// LeavePartyStream out of the matchmaking error path because
			// "matchmaking timeout/failure should not destroy the player's
			// party", extended by c68761e65 to three further paths and pinned
			// by TestHandleMatchmakingError_PreservesPartyStream in
			// evr_lobby_configure_party_test.go. It supersedes the original
			// design at f931439f7 (2024-08-07, "Leave the party, if
			// spectator"), which deliberately tore the party down first and
			// validated the mode second. The reason to prefer the precedent: a
			// refused *evr.LobbyFindSessionRequest should look refused. The
			// client is handed BadRequest and nothing else moves; under the
			// original order it silently lost its party as well.
			if lobbyParams.Mode != evr.ModeArenaPublic && lobbyParams.Mode != evr.ModeCombatPublic {
				// warn, not info: the entrant role is client-claimed and no
				// legitimate client offers spectate outside arena/combat, so
				// this means a modified client or a bug upstream of here.
				logger.Warn("Rejected spectate request; mode does not allow spectators, party retained",
					zap.String("mode", lobbyParams.Mode.String()),
					zap.String("gid", lobbyParams.GroupID.String()),
					zap.Int("role", lobbyParams.Role))
				return NewLobbyErrorf(BadRequest, "spectators are only allowed in arena and combat matches")
			}

			// Leave the party if the user is in one
			LeavePartyStream(session)
			// Group-leave field-clear (D3): LeavePartyStream untracks the party
			// stream but does not touch params. Clear currentPartyID so a
			// spectating ex-member does not carry stale party state (BAC-4).
			if params, ok := LoadParams(ctx); ok {
				clearPartyParams(ctx, params)
			}

			// Spectators don't matchmake, and they don't have a delay for backfill.
			// Spectators also don't timeout.
			p.nk.metrics.CustomCounter("lobby_find_spectate", lobbyParams.MetricsTags(), 1)
			logger.Info("Finding spectate match")
			return p.lobbyFindSpectate(ctx, logger, session, lobbyParams)
		}

		// Otherwise, find a match via the matchmaker or backfill.
		// This is also responsible for creation of social lobbies.

		err = p.lobbyFind(ctx, logger, session, lobbyParams)
		if err == nil {
			return nil
		}
		return handleMatchmakingError(logger, session, lobbyParams, p.nk.metrics, err)

	case *evr.LobbyJoinSessionRequest:
		p.nk.metrics.CustomCounter("lobby_join_session", lobbyParams.MetricsTags(), 1)
		logger.Info("Joining session", zap.String("mid", lobbyParams.CurrentMatchID.String()), zap.String("role", TeamIndex(lobbyParams.Role).String()))

		return p.lobbyJoin(ctx, logger, session, lobbyParams, lobbyParams.CurrentMatchID)

	case *evr.LobbyCreateSessionRequest:
		if len(lobbyParams.RequiredFeatures) > 0 {
			// Reject public creation
			if lobbyParams.Mode == evr.ModeArenaPublic || lobbyParams.Mode == evr.ModeCombatPublic || lobbyParams.Mode == evr.ModeSocialPublic {
				return NewLobbyErrorf(MissingEntitlement, "required features not supported")
			}
		}

		p.nk.metrics.CustomCounter("lobby_create_session", lobbyParams.MetricsTags(), 1)
		logger.Info("Creating session", zap.String("mode", lobbyParams.Mode.String()), zap.String("level", lobbyParams.Level.String()), zap.String("region", lobbyParams.RegionCode))
		matchID, err = p.lobbyCreate(ctx, logger, session, lobbyParams)
		if err == nil {
			return p.lobbyJoin(ctx, logger, session, lobbyParams, matchID)
		} else {
			return err
		}
	}

	return nil
}

// handleMatchmakingError classifies a matchmaking error and performs cleanup.
// Returns nil if the error is a context cancellation (no error to report),
// or a wrapped LobbyError for all other cases.
func handleMatchmakingError(logger *zap.Logger, _ *sessionWS, lobbyParams *LobbySessionParameters, metrics Metrics, err error) error {
	if errors.Is(err, context.Canceled) {
		logger.Debug("Matchmaking context canceled")
		return nil
	}
	if errors.Is(err, ErrMatchmakingTimeout) {
		logger.Warn("Matchmaking timed out", zap.String("mode", lobbyParams.Mode.String()), zap.Error(err))
		return NewLobbyError(Timeout, "matchmaking timed out")
	}

	code := InternalError
	lobbyErr := &LobbyError{}
	if errors.As(err, &lobbyErr) {
		code = lobbyErr.code
	} else {
		logger.Warn("Unexpected error while finding match", zap.Error(err))
	}

	tags := lobbyParams.MetricsTags()
	tags["error_code"] = strconv.Itoa(int(code))
	tags["error_str"] = code.String()

	metrics.CustomCounter("lobby_find_match_error", tags, int64(lobbyParams.GetPartySize()))
	return err
}

// LobbyPrepareSession prepares a session on the named match's game server. The level is resolved first
// (resolveMatchSettingsLevel) and the server must be able to host it (CanHostLevel); both are checked here,
// before the match is signalled, so a refusal leaves the match untouched.
func LobbyPrepareSession(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, matchID MatchID, settings *MatchSettings) (*MatchLabel, error) {
	if err := resolveMatchSettingsLevel(ctx, logger, nk, settings); err != nil {
		return nil, fmt.Errorf("failed to prepare session: %w", err)
	}
	label, err := MatchLabelByID(ctx, nk, matchID)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare session: %w", err)
	} else if label == nil {
		return nil, fmt.Errorf("failed to prepare session: match not found")
	}
	if !label.GameServer.CanHostLevel(settings.Level) {
		logger.WithFields(map[string]any{"mid": matchID.String(), "mode": settings.Mode.String(), "level": settings.Level.String(), "server_version": label.GameServer.RuntimeVersion()}).Warn("Refused session prepare: the game server cannot host the level")
		return nil, fmt.Errorf("failed to prepare session: bad request: game server version %q cannot host level `%v` (a CDN level needs nevr-runtime 7.0.0 or newer)", label.GameServer.RuntimeVersion(), settings.Level)
	}
	return lobbyPrepareSession(ctx, nk, matchID, settings)
}

// lobbyPrepareSession signals the match to prepare the session. The caller has resolved the level and chosen a
// server that can host it (LobbyGameServerAllocate, LobbyPrepareSession).
func lobbyPrepareSession(ctx context.Context, nk runtime.NakamaModule, matchID MatchID, settings *MatchSettings) (*MatchLabel, error) {

	response, err := SignalMatch(ctx, nk, matchID, SignalPrepareSession, settings)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare session: %w", err)
	}

	label := &MatchLabel{}
	if err := json.Unmarshal([]byte(response), label); err != nil {
		return nil, fmt.Errorf("failed to unmarshal match label: %w", err)
	}

	return label, nil
}
