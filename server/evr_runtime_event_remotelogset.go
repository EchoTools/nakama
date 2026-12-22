package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/types"
)

// voipLoudnessLastWrite tracks the last time a leaderboard write was issued per player UID.
// This is used to rate-limit VOIP_LOUDNESS leaderboard writes to at most once per 30 seconds
// per player, preventing bluge index OOM from high-frequency remote log events.
var voipLoudnessLastWrite sync.Map // map[string]time.Time

const voipLoudnessWriteInterval = 30 * time.Second

func init() {
	// Periodically purge stale entries from voipLoudnessLastWrite so the map
	// does not grow without bound over the lifetime of the process.
	go func() {
		ticker := time.NewTicker(voipLoudnessWriteInterval * 2)
		defer ticker.Stop()
		for range ticker.C {
			cutoff := time.Now().Add(-voipLoudnessWriteInterval * 2)
			voipLoudnessLastWrite.Range(func(k, v any) bool {
				if t, ok := v.(time.Time); ok && t.Before(cutoff) {
					voipLoudnessLastWrite.Delete(k)
				}
				return true
			})
		}
	}()
}

var _ = Event(&EventRemoteLogSet{})

type EventRemoteLogSet struct {
	Node         string            `json:"node"`
	UserID       string            `json:"user_id"`
	SessionID    string            `json:"session_id"`
	XPID         evr.EvrId         `json:"xp_id"`
	Username     string            `json:"username"`
	RemoteLogSet *evr.RemoteLogSet `json:"remote_log_set"`

	// matchStatsStore overrides where combat match stats are kept. Nil means
	// match_summaries in MongoDB when a client is configured.
	matchStatsStore playerMatchStatsStore
}

func (s *EventRemoteLogSet) playerMatchStatsStore() playerMatchStatsStore {
	if s.matchStatsStore != nil {
		return s.matchStatsStore
	}
	if mc := globalMongoClient.Load(); mc != nil {
		return mongoPlayerMatchStatsStore{client: mc}
	}
	return nil
}

func NewEventPostMatchRemoteLog(userID, sessionID string, xpid evr.EvrId, username string, node string, logSet *evr.RemoteLogSet) *EventRemoteLogSet {
	return &EventRemoteLogSet{
		Node:         node,
		UserID:       userID,
		SessionID:    sessionID,
		XPID:         xpid,
		Username:     username,
		RemoteLogSet: logSet,
	}
}

func (s *EventRemoteLogSet) unmarshalLogs(logger runtime.Logger, logStrs []string) ([]evr.RemoteLog, error) {
	entries := make([]evr.RemoteLog, 0, len(logStrs))
	var unknownCount, failedCount int
	for _, logStr := range logStrs {
		// Parse the useful remote logs from the set.
		parsed, err := evr.UnmarshalRemoteLog([]byte(logStr))
		if err != nil {
			if errors.Is(err, evr.ErrUnknownRemoteLogMessageType) {
				unknownCount++
			} else if !errors.Is(err, evr.ErrRemoteLogIsNotJSON) {
				failedCount++
			}
			continue
		}
		entries = append(entries, parsed)
	}
	// Log once per batch rather than once per entry.
	if unknownCount > 0 {
		logger.WithField("count", unknownCount).Debug("Unknown remote log message types in batch")
	}
	if failedCount > 0 {
		logger.WithField("count", failedCount).Debug("Failed to parse remote log messages in batch")
	}
	return entries, nil
}

func (s *EventRemoteLogSet) Process(ctx context.Context, logger runtime.Logger, dispatcher *EventDispatcher) error {
	var (
		db              = dispatcher.db
		nk              = dispatcher.nk
		sessionRegistry = dispatcher.sessionRegistry
		matchRegistry   = dispatcher.matchRegistry
		statisticsQueue = dispatcher.statisticsQueue
	)
	logger = logger.WithFields(map[string]any{
		"uid":      s.UserID,
		"username": s.Username,
		"evrid":    s.XPID.String(),
	})

	// Drop unauthenticated events (zero UUID = client never completed login).
	if s.UserID == uuid.Nil.String() {
		return nil
	}

	// Skip processing for bot users (Practice_AI matches).
	if IsBotUserID(s.UserID) {
		logger.Debug("Skipping remote log processing for bot user")
		return nil
	}

	entries, err := s.unmarshalLogs(logger, s.RemoteLogSet.Logs)
	if err != nil {
		logger.WithField("error", err).Warn("Failed to unmarshal remote logs")
		return fmt.Errorf("failed to unmarshal remote logs: %w", err)
	} else {
		logger.WithField("logs", entries).Debug("Unmarshalled remote logs")
	}

	// Send the remote logs to the match data event.
	if matchDatas := make(map[MatchID][]evr.RemoteLog, len(entries)); len(entries) > 0 {
		for _, e := range entries {
			if m, ok := e.(evr.SessionIdentifierRemoteLog); ok {
				if m.SessionUUID().IsNil() {
					continue
				}
				matchID, err := NewMatchID(m.SessionUUID(), s.Node)
				if err != nil {
					continue
				}
				if _, ok := matchDatas[matchID]; !ok {
					matchDatas[matchID] = make([]evr.RemoteLog, 0, len(entries))
				}
				matchDatas[matchID] = append(matchDatas[matchID], e)
			}
		}

		for matchID, matchData := range matchDatas {
			entry := MatchDataRemoteLogSet{
				UserID:    s.UserID,
				SessionID: matchID.String(),
				Logs:      matchData,
			}
			if err := MatchDataEvent(ctx, nk, matchID, entry); err != nil {
				logger.WithField("error", err).Warn("Failed to process match data event")
			}
		}
	}

	// Collect the updates to the match's game metadata (e.g. game clock)
	updates := MapOf[uuid.UUID, *MatchGameStateUpdate]{}

	// Collect the post-match messages for processing
	postMatchMessages := make(map[uuid.UUID][]evr.RemoteLog)

	for _, e := range entries {
		logger := logger.WithField("message_type", fmt.Sprintf("%T", e))

		var update *MatchGameStateUpdate
		if msg, ok := e.(evr.GameTimer); ok {
			matchID, err := NewMatchID(msg.SessionUUID(), s.Node)
			if err != nil {
				logger.WithFields(map[string]any{
					"error": err,
					"msg":   msg,
				}).Warn("Failed to parse match ID")
				continue
			} else if msg.GameTime() > 0 {
				// Only update the game clock when the value is non-zero.
				// VOIP_LOUDNESS messages implement GameTimer but always
				// report game_time=0, which would overwrite valid clock
				// values set by GOAL or other gameplay messages.
				update, _ = updates.LoadOrStore(matchID.UUID, &MatchGameStateUpdate{})
				update.CurrentGameClock = time.Duration(msg.GameTime()) * time.Second
			}
		}

		switch msg := e.(type) {

		case *evr.RemoteLogDisconnectedDueToTimeout:
			logger.WithFields(map[string]any{
				"username": s.Username,
				"evrid":    s.XPID.String(),
				"msg":      msg,
			}).Debug("Disconnected due to timeout")

			// Record the server as unreachable for this player.
			if timeoutMatchID, err := NewMatchID(msg.SessionUUID(), s.Node); err == nil {
				if timeoutLabel, err := MatchLabelByID(ctx, nk, timeoutMatchID); err == nil && timeoutLabel != nil {
					timeoutSession := sessionRegistry.Get(uuid.FromStringOrNil(s.SessionID))
					if timeoutSession != nil {
						if timeoutParams, ok := LoadParams(timeoutSession.Context()); ok {
							if timeoutLabel.GameServer != nil {
								RecordUnreachableServer(ctx, nk, logger, timeoutSession.UserID().String(), timeoutParams, timeoutLabel.GameServer.Endpoint.GetExternalIP(), "disconnected_timeout")
							}
						}
					}
				}
			}

		case *evr.RemoteLogUserDisconnected:

			if !msg.GameInfoIsArena || msg.GameInfoIsPrivate {
				// Don't process disconnects for private games, or non-arena games.
				continue
			}

			// Do not process disconnects for games that have not started.
			if msg.GameInfoGameTime == 0 {
				continue
			}
			/*
				matchID, err := NewMatchID(msg.SessionUUID(), p.node)
				if err != nil {
					logger.WithField("error", err).Warn("Failed to create match ID")
					continue
				}

				label, err := MatchLabelByID(ctx, nk, matchID)
				if err != nil || label == nil {
					logger.WithField("error", err).Warn("Failed to get match label")
					continue
				}

				userID, err := GetUserIDByDeviceID(ctx, db, msg.PlayerEvrID)
				if err != nil || userID == "" {
				logger.WithField("error", err).Debug("Failed to get user ID by evr ID")
					continue
				}
			*/

		case *evr.RemoteLogGoal:
			if msg.GameInfoIsSocial {
				// Social matches do not have a game clock or pauses
				continue
			}
			sessionID := msg.SessionUUID()

			if sessionID.IsNil() {
				logger.Error("Goal message has no session ID")
				continue
			}

			update, _ = updates.LoadOrStore(sessionID, &MatchGameStateUpdate{})
			processMatchGoalIntoUpdate(msg, update)

		case *evr.RemoteLogGhostUser:
			// This is a ghost user message.

		case *evr.RemoteLogVOIPLoudness:
			// Process VOIP loudness data
			if err := s.processVOIPLoudness(ctx, logger, db, nk, statisticsQueue, msg); err != nil {
				logger.WithFields(map[string]any{
					"error": err,
					"msg":   msg,
				}).Debug("Failed to process VOIP loudness")
			}

		case *evr.RemoteLogSessionStarted:
			update, _ = updates.LoadOrStore(msg.SessionUUID(), &MatchGameStateUpdate{})
			update.GameStatus = GameStatusPreMatch

		case *evr.RemoteLogPauseSettings:
			if !s.XPID.IsValid() {
				continue
			}

			userID, err := GetUserIDByDeviceID(ctx, db, s.XPID.String())
			if err != nil {
				logger.WithField("error", err).Debug("Failed to get user ID by evr ID")
				continue
			}

			settings := &GamePauseSettingsStorage{GamePauseSettings: msg.Settings}
			if err := GamePauseSettingsStore(ctx, nk, userID, settings); err != nil {
				logger.WithField("error", err).Warn("Failed to store game pause settings")
			}

		case *evr.RemoteLogCustomizationMetricsPayload:

			if msg.EventType != "item_equipped" {
				continue
			}

			// NEVR (non-legacy) servers already persist loadout equips themselves.
			//
			// The server type is read from the match the equip was made in, which the
			// log names, not from the match the player's login session is in now: the
			// equip is saved even after that session is gone (below), and a late log
			// set from a NEVR match must still be skipped, or it could overwrite a
			// newer save the game server already made.
			if skip, reason := skipRemoteLogEquip(ctx, nk, msg.SessionUUID(), uuid.FromStringOrNil(s.SessionID), s.Node); skip {
				if reason != "" {
					logger.WithField("match_session_id", msg.SessionUUID().String()).Debug(reason)
				}
				continue
			}

			category, name, err := msg.GetEquippedCustomization()
			if err != nil {
				logger.WithField("error", err).Warn("Failed to get equipped customization")
				continue
			}
			if category == "" || name == "" {
				logger.Error("Equipped customization is empty")
				continue
			}

			// The equip is saved for the user the log set came from, not looked up
			// through their session. Clients send their last log set as they quit, and
			// by the time it is processed the session is gone; requiring it dropped
			// that equip, which then reverted on the next login.
			userID := s.UserID

			profile, err := EVRProfileLoad(ctx, nk, userID)
			if err != nil {
				logger.WithField("error", err).Warn("Failed to load account metadata")
				continue
			}

			// Update the equipped item in the profile, rejecting any cosmetic the
			// player does not own (COSMETIC-1). EquipAndSanitize mirrors the
			// broadcast-path sanitize, so an unowned item (e.g. a VRML finalist tag
			// on an empty wallet) is reset to the slot default instead of persisted.
			owned, err := profileOwnedCosmetics(profile)
			if err != nil {
				logger.WithField("error", err).Warn("Failed to compute owned cosmetics")
				continue
			}
			// Re-applied on every retry attempt against a freshly loaded
			// profile, so a conflict costs the write, not the player's equip.
			//
			// strips is overwritten, never appended to, and is read only after
			// the write succeeds. apply runs once here and again per retry
			// attempt, so accumulating would record one reject as several, and
			// logging inside the closure would emit a line for an attempt that
			// was then thrown away by a version conflict.
			var strips []cosmeticStrip
			applyEquip := func(p *EVRProfile) error {
				var applyErr error
				p.LoadoutCosmetics.Loadout, strips, applyErr = EquipAndSanitize(p.LoadoutCosmetics.Loadout, category, name, owned, nk.MetricsCounterAdd)
				return applyErr
			}
			if err := applyEquip(profile); err != nil {
				return fmt.Errorf("failed to update equipped item: %w", err)
			}

			// Retry on version conflict rather than logging and moving on.
			//
			// EVRProfileUpdate stopped retrying internally this cycle, so a
			// conflict now reaches callers -- and this one logged at Warn and
			// then adopted `profile` into the session parameters anyway. The
			// player saw the cosmetic equipped for the rest of their session
			// and it silently reverted on next login, because nothing had been
			// written. Any later write from that adopted object also started
			// from a stale version.
			//
			// The conflict is not hypothetical: the Discord member sync writes
			// the same EVRProfile key on ordinary member-update events.
			// evrProfileUpdateWithRetry is what the release built for this; its
			// sibling equip path in evr_pipeline_gameserver_loadout.go already
			// uses it.
			updated, err := evrProfileUpdateWithRetry(ctx, nk, userID, profile, applyEquip)
			if err != nil {
				// Do NOT adopt an unpersisted profile. Leaving the session on
				// the last known-good one means the equip is lost, which the
				// player can see and redo -- the alternative is a session that
				// disagrees with storage until logout.
				logger.WithField("error", err).Warn("Failed to persist equipped item; session profile left unchanged")
				continue
			}

			// The reject is recorded only now, once the sanitized loadout is
			// actually persisted. Nothing is sent to the player -- the owner's
			// ruling is that a reject logs and does not tell them -- and an
			// equip of an item the player owns produces no line here at all,
			// because strips is empty.
			logCosmeticStrips(logger, userID, sanitizePathEquip, strips)

			// Swap the metadata into the session parameters, if the player's login
			// session is still connected. The equip is already saved either way.
			session := sessionRegistry.Get(uuid.FromStringOrNil(s.SessionID))
			if session == nil {
				continue
			}
			params, ok := LoadParams(session.Context())
			if !ok {
				continue
			}

			params.profile = updated

			StoreParams(session.Context(), params)

			modes := []evr.Symbol{
				evr.ModeArenaPublic,
				evr.ModeCombatPublic,
			}

			groupID := params.profile.GetActiveGroupID().String()
			zapLogger := RuntimeLoggerToZapLogger(logger)
			serverProfile, err := UserServerProfileFromParameters(ctx, zapLogger, db, nk, params, groupID, modes, 0)
			if err != nil {
				return fmt.Errorf("failed to get server profile: %w", err)
			}

			if gg, ok := params.guildGroups[groupID]; ok {
				if gg.IsEnforcer(userID) && params.isGoldNameTag.Load() && serverProfile.DeveloperFeatures == nil {
					// Give the user a gold name if they are enabled as a moderator in the guild, and want it.
					serverProfile.DeveloperFeatures = &evr.DeveloperFeatures{}
				}
			}

			// Store the updated server profile
			if err := ServerProfileStore(ctx, nk, userID, serverProfile); err != nil {
				logger.WithField("error", err).Warn("Failed to store server profile")
			}

		case *evr.RemoteLogRepairMatrix:

		case *evr.RemoteLogPostMatchGeneric:

		case *evr.RemoteLogServerConnectionFailed:
			if strings.EqualFold(strings.TrimSpace(msg.ServerAddress), "[INVALID PEER ID]") {
				nk.MetricsCounterAdd("remotelog_invalid_peer_id_count", nil, 1)
			}

			session := sessionRegistry.Get(uuid.FromStringOrNil(s.SessionID))
			if session == nil {
				logger.Error("Failed to get session")
				continue
			}
			params, ok := LoadParams(session.Context())
			if !ok {
				logger.Error("Failed to load params")
				continue
			}

			msgData, err := json.MarshalIndent(msg, "", "  ")
			if err != nil {
				logger.WithField("error", err).Warn("Failed to marshal remote log message")
			}

			matchID, err := NewMatchID(msg.SessionUUID(), s.Node)
			if err != nil {
				logger.WithField("error", err).Warn("Failed to create match ID")
				continue
			}
			// Get the match label
			label, err := MatchLabelByID(ctx, nk, matchID)
			if err != nil || label == nil {
				logger.WithField("error", err).Warn("Failed to get match label")
				continue
			}

			messageContent := struct {
				MatchID          MatchID    `json:"match_id"`
				MatchMode        evr.Symbol `json:"match_mode"`
				MatchStartedAt   time.Time  `json:"match_start_time"`
				ServerID         string     `json:"server_id"`
				MatchOperator    string     `json:"server_operator"`
				MatchEndpoint    string     `json:"server_endpoint"`
				ClientUserID     string     `json:"client_user_id"`
				ClientUsername   string     `json:"client_username"`
				ClientDiscordID  string     `json:"client_discord_id"`
				ClientEvrID      evr.EvrId  `json:"client_evr_id"`
				ClientIsPCVR     bool       `json:"client_is_pcvr"`
				RemoteLogMessage string     `json:"remote_log_message"`
			}{
				MatchID:        matchID,
				MatchMode:      label.Mode,
				MatchStartedAt: label.StartTime,
				ServerID: func() string {
					if label.GameServer != nil {
						return label.GameServer.SessionID.String()
					}
					return ""
				}(),
				MatchOperator: func() string {
					if label.GameServer != nil {
						return label.GameServer.OperatorID.String()
					}
					return ""
				}(),
				MatchEndpoint: func() string {
					if label.GameServer != nil {
						return label.GameServer.Endpoint.String()
					}
					return ""
				}(),
				ClientIsPCVR:     params.IsPCVR(),
				ClientUserID:     session.UserID().String(),
				ClientUsername:   session.Username(),
				ClientDiscordID:  params.DiscordID(),
				ClientEvrID:      params.xpID,
				RemoteLogMessage: string(msgData),
			}
			// Check if the match's group wants audit messages
			contentData, err := json.MarshalIndent(messageContent, "", "  ")
			if err != nil {
				logger.WithField("error", err).Warn("Failed to marshal message content")
			}

			if appBot := globalAppBot.Load(); appBot != nil {
				appBot.LogUserErrorMessage(ctx, label.GetGroupID().String(), fmt.Sprintf("```json\n%s\n```", string(contentData)), false)
			}

			logger.WithFields(map[string]any{
				"username": session.Username(),
				"mid":      msg.SessionUUID().String(),
				"evrid":    s.XPID.String(),
				"msg":      msg,
			}).Warn("Server connection failed")

			if label.GameServer == nil {
				continue
			}
			acct, err := nk.AccountGetId(ctx, label.GameServer.OperatorID.String())
			if err != nil || acct == nil || acct.User == nil {
				logger.WithField("error", err).Warn("Failed to get account")
				continue
			}

			tags := map[string]string{
				"operator_id":       label.GameServer.OperatorID.String(),
				"operator_username": acct.User.Username,
				"ext_ip":            label.GameServer.Endpoint.GetExternalIP(),
				"port":              strconv.Itoa(int(label.GameServer.Endpoint.Port)),
				"mode":              label.Mode.String(),
				"is_pcvr":           strconv.FormatBool(params.IsPCVR()),
			}

			nk.MetricsCounterAdd("remotelog_error_server_connection_failed_count", tags, 1)

			// Record the server as unreachable for this player so future
			// matchmaking avoids sending them there.
			serverExtIP := label.GameServer.Endpoint.GetExternalIP()
			reason := "connection_failed"
			if strings.EqualFold(strings.TrimSpace(msg.ServerAddress), "[INVALID PEER ID]") {
				reason = "invalid_peer_id"
			}
			RecordUnreachableServer(ctx, nk, logger, session.UserID().String(), params, serverExtIP, reason)

		case *evr.RemoteLogPostMatchMatchStats:
			update, _ = updates.LoadOrStore(msg.SessionUUID(), &MatchGameStateUpdate{})
			update.MatchOver = true
			update.GameStatus = GameStatusPostMatch
			postMatchMessages[msg.SessionUUID()] = append(postMatchMessages[msg.SessionUUID()], msg)

		case *evr.RemoteLogPostMatchTypeStats:
			update, _ = updates.LoadOrStore(msg.SessionUUID(), &MatchGameStateUpdate{})
			update.MatchOver = true
			update.GameStatus = GameStatusPostMatch
			postMatchMessages[msg.SessionUUID()] = append(postMatchMessages[msg.SessionUUID()], msg)

		case *evr.RemoteLogPostMatchMatchTypeXPLevel:
			postMatchMessages[msg.SessionUUID()] = append(postMatchMessages[msg.SessionUUID()], msg)
		case *evr.RemoteLogLoadStats:

			if msg.ClientLoadTime > 45 {

				var gg *GuildGroup
				metadata := make(map[string]any)
				msgJSON, _ := json.MarshalIndent(msg, "", "  ")
				content := fmt.Sprintf("High load time detected: %ds\n```json\n%s\n```", int(msg.ClientLoadTime), string(msgJSON))

				matchID, presence, _ := GetMatchIDBySessionID(nk, uuid.FromStringOrNil(s.SessionID))

				if matchID.IsValid() {
					// Get the match label
					label, _ := MatchLabelByID(ctx, nk, matchID)
					if label != nil {
						discordID, _ := GetDiscordIDByUserID(ctx, db, presence.GetUserId())

						metadata["user_id"] = presence.GetUserId()
						metadata["match_id"] = matchID.String()
						metadata["username"] = presence.GetUsername()
						metadata["session_id"] = presence.GetSessionId()
						metadata["discord_id"] = discordID
						presenceJSON, _ := json.MarshalIndent(presence, "", "  ")
						content = content + fmt.Sprintf("\nPresence:\n```json\n%s\n```", string(presenceJSON))
						gg, _ = dispatcher.guildGroup(ctx, label.GetGroupID().String())
					}
				}
				if gg != nil {
					AuditLogSend(dg, gg.ErrorChannelID, content)
				}
				AuditLogSend(dg, ServiceSettings().GlobalErrorChannelID, content)
			}
			continue
		default:
		}
	}

	for sessionUUID, msgs := range postMatchMessages {
		matchID, err := NewMatchID(sessionUUID, s.Node)
		if err != nil {
			logger.Warn("Failed to create match ID for post match processing")
			continue
		}
		if err := s.processPostMatchMessages(ctx, logger, db, nk, sessionRegistry, statisticsQueue, matchID, msgs); err != nil {
			logger.WithField("error", err).Warn("Failed to process post match messages")
		}
	}

	updates.Range(func(key uuid.UUID, value *MatchGameStateUpdate) bool {
		matchRegistry.SendData(key, s.Node, uuid.FromStringOrNil(s.UserID), uuid.FromStringOrNil(s.SessionID), s.Username, s.Node, OpCodeMatchGameStateUpdate, value.Bytes(), false, time.Now().Unix())
		return true
	})

	return nil
}

func (s *EventRemoteLogSet) incrementCompletedMatches(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, db *sql.DB, sessionRegistry SessionRegistry, userID, sessionID string, matchID MatchID) error {
	// Decrease the early quitter count for the player
	eqconfig := NewEarlyQuitPlayerState()
	if err := StorableRead(ctx, nk, userID, eqconfig, true); err != nil {
		logger.WithField("error", err).Warn("Failed to load early quitter config")
	} else {
		// Stage the completion in the detailed history; only credit the counter
		// when this is the first time the match is reported (the MatchLoop
		// MatchOver dispatch also reports it). The staged record is the dedupe
		// marker, so it is committed together with the credit below — never on
		// its own, which would make a failed counter write lose the credit for
		// good.
		// A history read failure no longer surfaces here: PrepareMatchCompletion
		// self-heals an unreadable row and logs it at Warn itself.
		first, history := PrepareMatchCompletion(ctx, logger, nk, userID, matchID, time.Now().UTC())
		if first {
			eqconfig.IncrementCompletedMatches()
		}

		// Check for tier change after completing match
		serviceSettings := ServiceSettings()
		oldTier, newTier, tierChanged := eqconfig.UpdateTier(serviceSettings.Matchmaking.EarlyQuitTier1Threshold)

		var writeErr error
		if first && history != nil {
			writeErr = StorableWriteMany(ctx, nk, userID, eqconfig, history)
		} else {
			writeErr = StorableWrite(ctx, nk, userID, eqconfig)
		}
		if writeErr != nil {
			logger.WithField("error", writeErr).Warn("Failed to store early quitter config")
		} else {
			// Update session cache
			if playerSession := sessionRegistry.Get(uuid.FromStringOrNil(sessionID)); playerSession != nil {
				if params, ok := LoadParams(playerSession.Context()); ok {
					params.earlyQuitConfig.Store(eqconfig)
				}
			}

			// Send Discord DM if tier changed (unless silent mode is enabled)
			if tierChanged && !serviceSettings.Matchmaking.SilentEarlyQuitSystem {
				discordID, err := GetDiscordIDByUserID(ctx, db, userID)
				if err != nil {
					logger.WithField("error", err).Warn("Failed to get Discord ID for tier notification")
				} else if appBot := globalAppBot.Load(); appBot != nil && appBot.dg != nil {
					var message string
					if oldTier < newTier {
						// Degraded to Tier 2+
						message = TierDegradedMessage
					} else {
						// Recovered to Tier 1
						message = TierRestoredMessage
					}
					if _, err := SendUserMessage(ctx, appBot.dg, discordID, message); err != nil {
						logger.WithField("error", err).Warn("Failed to send tier change DM")
					}
				}
			}
		}
	}
	return nil
}

func (s *EventRemoteLogSet) processPostMatchMessages(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, sessionRegistry SessionRegistry, statisticsQueue *StatisticsQueue, matchID MatchID, msgs []evr.RemoteLog) error {
	var statsByPlayer = make(map[evr.EvrId]evr.MatchTypeStats, 8)
	var matchStatsByPlayer = make(map[evr.EvrId]*evr.RemoteLogPostMatchMatchStats, 1)

	//var xpLevel *evr.RemoteLogPostMatchMatchTypeXPLevel

	for _, msg := range msgs {
		switch m := msg.(type) {
		case *evr.RemoteLogPostMatchMatchTypeXPLevel:
			continue
		case *evr.RemoteLogPostMatchMatchStats:
			xpid, err := evr.ParseEvrId(m.XPID)
			if err != nil {
				// Not fatal, unlike the type stats below: these are kept, not
				// scored, and must not cost the player their type stats.
				logger.WithFields(map[string]any{"error": err, "claimed": m.XPID}).Warn("Failed to parse evr ID in match stats")
				continue
			}
			if !s.mayReportPostMatchStats(logger, *xpid) {
				continue
			}
			matchStatsByPlayer[*xpid] = m
		case *evr.RemoteLogPostMatchTypeStats:

			xpid, err := evr.ParseEvrId(m.XPID)
			if err != nil {
				return fmt.Errorf("failed to parse evr ID: %w", err)
			}

			if !s.mayReportPostMatchStats(logger, *xpid) {
				continue
			}

			statsByPlayer[*xpid] = m.Stats

		}
	}

	label, err := MatchLabelByID(ctx, nk, matchID)
	if err != nil || label == nil {
		label, err = LoadStoredMatchLabel(ctx, nk, matchID)
		if err != nil || label == nil {
			if errors.Is(err, ErrMatchNotFound) {
				logger.WithField("mid", matchID.String()).Debug("Match not found for post-match processing, skipping")
				return nil
			}
			return fmt.Errorf("failed to get match label: %w", err)
		}
	}

	// Kept before the public-only gate below: a private combat match's stats
	// are as much the match's record as a public one's.
	if label.Mode == evr.ModeCombatPublic || label.Mode == evr.ModeCombatPrivate {
		s.keepCombatMatchStats(logger, label, matchStatsByPlayer)
	}

	if label.Mode != evr.ModeArenaPublic && label.Mode != evr.ModeCombatPublic {
		if err := DeleteStoredMatchLabel(ctx, nk, matchID); err != nil && !errors.Is(err, ErrMatchNotFound) {
			logger.WithField("error", err).Warn("failed to delete stored match label for non-public mode")
		}
		return nil // Only process type stats for arena and combat modes
	}

	return runWithStoredMatchLabelCleanup(ctx, logger, nk, matchID, func() error {
		groupIDStr := label.GetGroupID().String()

		logger = logger.WithFields(map[string]any{
			"mid": matchID.String(),
		})

		allStatEntries := make([]*StatisticsQueueEntry, 0)

		// Load individual player ratings from leaderboards for MMR calculation
		// This is necessary because label.Players contains matchmaking ratings (aggregate for parties)
		// rather than individual player ratings
		playersWithTeamRatings := make([]PlayerInfo, len(label.Players))
		playersWithPlayerRatings := make([]PlayerInfo, len(label.Players))
		copy(playersWithTeamRatings, label.Players)
		copy(playersWithPlayerRatings, label.Players)

		serviceSettings := ServiceSettings()
		ratingsOn := serviceSettings.UseSkillBasedMatchmaking()
		if ratingsOn {
			for i, p := range playersWithTeamRatings {
				// Only load ratings for competitors (blue/orange team)
				if !p.IsCompetitor() {
					continue
				}

				// Load the player's individual team-based rating from leaderboards
				teamRating, err := MatchmakingRatingLoad(ctx, nk, p.UserID, groupIDStr, label.Mode)
				if err != nil {
					logger.WithFields(map[string]any{
						"error":   err,
						"user_id": p.UserID,
					}).Warn("Failed to load team rating, using default")
					teamRating = NewDefaultRating()
				}
				playersWithTeamRatings[i].RatingMu = teamRating.Mu
				playersWithTeamRatings[i].RatingSigma = teamRating.Sigma

				// Load the player's individual player-based rating from leaderboards
				playerRating, err := MatchmakingPlayerRatingLoad(ctx, nk, p.UserID, groupIDStr, label.Mode)
				if err != nil {
					logger.WithFields(map[string]any{
						"error":   err,
						"user_id": p.UserID,
					}).Warn("Failed to load player rating, using default")
					playerRating = NewDefaultRating()
				}
				playersWithPlayerRatings[i].RatingMu = playerRating.Mu
				playersWithPlayerRatings[i].RatingSigma = playerRating.Sigma
			}
		}

		// Determine winning team once for the entire match
		// Check the first player's stats to determine which team won
		var blueWins bool
		resultDecided := label.Mode != evr.ModeCombatPublic // arena has always rated on whatever it read
		for _, playerInfo := range label.Players {
			if playerInfo.Team == BlueTeam || playerInfo.Team == OrangeTeam {
				if stats, ok := statsByPlayer[playerInfo.EvrID]; ok {
					if label.Mode == evr.ModeCombatPublic {
						// Combat sends CombatWins/CombatLosses, not the arena keys.
						// A player with neither (nor an arena key) says nothing
						// about the result.
						if decided, blue := combatBlueWins(playerInfo.Team, stats); decided {
							blueWins = blue
							resultDecided = true
							break
						}
						continue
					}
					blueWins = (playerInfo.Team == BlueTeam && stats.ArenaWins > 0) || (playerInfo.Team == OrangeTeam && stats.ArenaLosses > 0)
					break
				}
			}
		}

		// A combat match with no decided winner (a tie, or no result key) moves no
		// rating; before, it was rated as an orange win.
		if ratingsOn && !resultDecided {
			ratingsOn = false
			logger.WithFields(map[string]any{
				"mid":  matchID.String(),
				"mode": label.Mode.String(),
			}).Info("Combat match has no decided winner; ratings not updated")
		}

		// Calculate new ratings once for all players (before the loop to avoid O(n²) complexity)
		var teamRatings map[string]types.Rating
		var playerRatings map[string]types.Rating
		if ratingsOn {
			// For combat mode, use win/loss only (no individual stats) for rating calculation
			// For arena mode, use full stats-based rating calculation
			statsForRating := statsByPlayer
			if label.Mode == evr.ModeCombatPublic {
				// Empty stats map means ratings are based purely on winning team status
				statsForRating = make(map[evr.EvrId]evr.MatchTypeStats)
			}

			// Calculate new team-based ratings using individual player ratings loaded from leaderboards
			teamRatings = CalculateNewTeamRatings(playersWithTeamRatings, statsForRating, blueWins)

			// Calculate new individual player ratings using individual player ratings loaded from leaderboards
			playerRatings = CalculateNewIndividualRatings(playersWithPlayerRatings, statsForRating, blueWins)
		}

		// Note: typeStats is a copy from the range loop, not a reference to the map value.
		// Modifications to typeStats only affect the local copy, which is then passed to
		// typeStatsToScoreMap() below. The original statsByPlayer map remains unchanged.
		for xpid, typeStats := range statsByPlayer {
			if IsBotEvrID(xpid) {
				continue
			}

			// Get the match label

			// Get the player's information
			playerInfo := label.GetPlayerByEvrID(xpid)
			if playerInfo == nil {
				logger.WithField("player_xpid", xpid.String()).Warn("player not found in match label during post-match processing")
				continue
			}

			// If the player isn't in the match, or isn't a player, do not update the stats
			if playerInfo.Team != BlueTeam && playerInfo.Team != OrangeTeam {
				logger.WithField("player_xpid", xpid.String()).Warn("non-competitor player stats ignored during post-match processing")
				continue
			}

			logger = logger.WithFields(map[string]any{
				"player_uid":  playerInfo.UserID,
				"player_sid":  playerInfo.SessionID,
				"player_xpid": playerInfo.EvrID.String(),
			})

			// Apply backfill player loss exemption logic
			// Backfill players should not get a loss if the team loses, unless they early quit.
			// Wins are still counted for backfill players.
			// Note: ArenaLosses is used for both Arena and Combat modes (no separate CombatLosses field exists)
			if playerInfo.IsBackfill() {
				// Check if this player early quit by examining participation records
				isEarlyQuitter := false
				if participation := label.participations[playerInfo.UserID]; participation != nil {
					isEarlyQuitter = participation.IsAbandoner
				}

				// If backfill player lost but did not early quit, exempt them from the loss
				if typeStats.ArenaLosses > 0 && !isEarlyQuitter {
					logger.Debug("Backfill player loss exemption applied (stayed until end)")
					typeStats.ArenaLosses = 0
				} else if isEarlyQuitter {
					logger.Debug("Backfill player early quit - loss counted")
				}
			}

			// Record per-player match result for rolling win-rate calculation.
			// Arena uses ArenaWins/ArenaLosses; combat doesn't populate those
			// fields, so derive the outcome from blueWins and team assignment.
			var matchResultWon bool
			var hasMatchResult bool
			if typeStats.ArenaWins > 0 || typeStats.ArenaLosses > 0 {
				matchResultWon = typeStats.ArenaWins > 0
				hasMatchResult = true
			} else if label.Mode == evr.ModeCombatPublic && resultDecided {
				matchResultWon = (playerInfo.Team == BlueTeam && blueWins) || (playerInfo.Team == OrangeTeam && !blueWins)
				hasMatchResult = true
			}
			if hasMatchResult {
				if mc := globalMongoClient.Load(); mc != nil {
					go func(log runtime.Logger, uid, mid, mode string, won bool) {
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						if err := StorePlayerMatchResult(ctx, mc, &PlayerMatchResult{
							UserID:    uid,
							MatchID:   mid,
							Mode:      mode,
							Won:       won,
							CreatedAt: time.Now().UTC(),
						}); err != nil {
							log.WithField("error", err).Warn("Failed to store player match result")
						}
					}(logger, playerInfo.UserID, matchID.String(), label.Mode.String(), matchResultWon)
				}
			}

			// Increment the completed matches for the player (arena only — early quit system doesn't apply to combat)
			if label.Mode == evr.ModeArenaPublic {
				if err := s.incrementCompletedMatches(ctx, logger, nk, db, sessionRegistry, playerInfo.UserID, playerInfo.SessionID, matchID); err != nil {
					logger.WithField("error", err).Warn("Failed to increment completed matches")
				}
			}

			if ratingsOn {

				// Use the pre-calculated team ratings for this player
				if rating, ok := teamRatings[playerInfo.SessionID]; ok {
					// Add team skill rating entries to the statistics queue
					muScore, muSubscore, err := Float64ToScore(rating.Mu)
					if err != nil {
						logger.WithField("error", err).Warn("Failed to convert Team Mu rating to score")
					} else {
						// Write to new TeamSkillRating stat
						allStatEntries = append(allStatEntries, &StatisticsQueueEntry{
							BoardMeta: LeaderboardMeta{
								GroupID:       groupIDStr,
								Mode:          label.Mode,
								StatName:      TeamSkillRatingMuStatisticID,
								Operator:      OperatorSet,
								ResetSchedule: evr.ResetScheduleAllTime,
							},
							UserID:      playerInfo.UserID,
							DisplayName: playerInfo.DisplayName,
							Score:       muScore,
							Subscore:    muSubscore,
							Metadata:    map[string]string{"discord_id": playerInfo.DiscordID},
						})
					}

					sigmaScore, sigmaSubscore, err := Float64ToScore(rating.Sigma)
					if err != nil {
						logger.WithField("error", err).Warn("Failed to convert Team Sigma rating to score")
					} else {
						// Write to new TeamSkillRating stat
						allStatEntries = append(allStatEntries, &StatisticsQueueEntry{
							BoardMeta: LeaderboardMeta{
								GroupID:       groupIDStr,
								Mode:          label.Mode,
								StatName:      TeamSkillRatingSigmaStatisticID,
								Operator:      OperatorSet,
								ResetSchedule: evr.ResetScheduleAllTime,
							},
							UserID:      playerInfo.UserID,
							DisplayName: playerInfo.DisplayName,
							Score:       sigmaScore,
							Subscore:    sigmaSubscore,
							Metadata:    map[string]string{"discord_id": playerInfo.DiscordID},
						})
					}
				} else {
					logger.WithField("target_sid", playerInfo.SessionID).Warn("No team rating found for player in matchmaking ratings")
				}

				// Use the pre-calculated individual player ratings for this player
				if rating, ok := playerRatings[playerInfo.SessionID]; ok {
					// Add player skill rating entries to the statistics queue
					muScore, muSubscore, err := Float64ToScore(rating.Mu)
					if err != nil {
						logger.WithField("error", err).Warn("Failed to convert Player Mu rating to score")
					} else {
						allStatEntries = append(allStatEntries, &StatisticsQueueEntry{
							BoardMeta: LeaderboardMeta{
								GroupID:       groupIDStr,
								Mode:          label.Mode,
								StatName:      PlayerSkillRatingMuStatisticID,
								Operator:      OperatorSet,
								ResetSchedule: evr.ResetScheduleAllTime,
							},
							UserID:      playerInfo.UserID,
							DisplayName: playerInfo.DisplayName,
							Score:       muScore,
							Subscore:    muSubscore,
							Metadata:    map[string]string{"discord_id": playerInfo.DiscordID},
						})
					}

					sigmaScore, sigmaSubscore, err := Float64ToScore(rating.Sigma)
					if err != nil {
						logger.WithField("error", err).Warn("Failed to convert Player Sigma rating to score")
					} else {
						allStatEntries = append(allStatEntries, &StatisticsQueueEntry{
							BoardMeta: LeaderboardMeta{
								GroupID:       groupIDStr,
								Mode:          label.Mode,
								StatName:      PlayerSkillRatingSigmaStatisticID,
								Operator:      OperatorSet,
								ResetSchedule: evr.ResetScheduleAllTime,
							},
							UserID:      playerInfo.UserID,
							DisplayName: playerInfo.DisplayName,
							Score:       sigmaScore,
							Subscore:    sigmaSubscore,
							Metadata:    map[string]string{"discord_id": playerInfo.DiscordID},
						})
					}
				} else {
					logger.WithField("target_sid", playerInfo.SessionID).Warn("No player rating found for player in matchmaking ratings")
				}
			}

			// Update the player's statistics, if the service settings allow it
			if !serviceSettings.DisableStatisticsUpdates {
				statEntries, err := typeStatsToScoreMap(playerInfo.UserID, playerInfo.DisplayName, groupIDStr, label.Mode, typeStats)
				if err != nil {
					return fmt.Errorf("failed to convert type stats to score map: %w", err)
				}
				allStatEntries = append(allStatEntries, statEntries...)
			}
		}

		if len(allStatEntries) > 0 {
			for _, e := range allStatEntries {
				e.Writer = StatisticsWriterRemoteLog
				e.MatchID = matchID.String()
			}
			if err := statisticsQueue.Add(allStatEntries); err != nil {
				return err
			}
		}

		return nil
	})
}

// mayReportPostMatchStats reports whether this log set's sender may submit
// post-match stats for the claimed player:
//  1. the sender is reporting their own stats (self-reporting), or
//  2. the sender is a game server operator (unknown platform code / UNK-*),
//     a trusted authority submitting stats on behalf of players.
//
// Any other cross-player submission is rejected, to prevent stat injection.
func (s *EventRemoteLogSet) mayReportPostMatchStats(logger runtime.Logger, claimed evr.EvrId) bool {
	isSelfReporting := claimed == s.XPID
	isGameServerOperator := !s.XPID.IsValid()
	if !isSelfReporting && !isGameServerOperator {
		logger.WithFields(map[string]any{
			"submitter": s.XPID.String(),
			"claimed":   claimed.String(),
		}).Warn("Rejected stats submission for mismatched XPID")
		return false
	}
	return true
}

// keepCombatMatchStats puts each player's POST_MATCH_MATCH_STATS on the
// match's record. The Info line carries the stats too, so a combat match's
// numbers survive in the server log even where no MongoDB is configured.
func (s *EventRemoteLogSet) keepCombatMatchStats(logger runtime.Logger, label *MatchLabel, byPlayer map[evr.EvrId]*evr.RemoteLogPostMatchMatchStats) {
	if len(byPlayer) == 0 {
		return
	}
	store := s.playerMatchStatsStore()
	matchID := label.ID.String()
	for xpid, m := range byPlayer {
		rec := PlayerMatchStats{
			XPID:         xpid.String(),
			SenderUserID: s.UserID,
			MatchType:    m.MatchType,
			Stats:        m.MatchStats.Values(),
			ReceivedAt:   time.Now().UTC(),
		}
		if p := label.GetPlayerByEvrID(xpid); p != nil {
			rec.UserID = p.UserID
		}
		logger.WithFields(map[string]any{
			"mid":         matchID,
			"mode":        label.Mode.String(),
			"player_xpid": rec.XPID,
			"player_uid":  rec.UserID,
			"sender_uid":  rec.SenderUserID,
			"match_type":  rec.MatchType,
			"stats":       rec.Stats,
		}).Info("Combat match stats received")

		if store == nil {
			logger.WithField("mid", matchID).Debug("mongodb client not configured; combat match stats not kept on the match summary")
			continue
		}
		store.Store(logger, matchID, rec)
	}
}

func iterateMatchTypeStatsFields(stats evr.MatchTypeStats, fn func(statName string, op LeaderboardOperator, value float64)) {
	statsBaseType := reflect.TypeOf(stats)
	statsValue := reflect.ValueOf(stats)
	for i := 0; i < statsBaseType.NumField(); i++ {
		field := statsBaseType.Field(i)
		value := statsValue.Field(i)

		opTag := field.Tag.Get("op")
		opParts := strings.Split(opTag, ",")

		// op:"-" is parsed for the match record but has another writer on the
		// leaderboards; see the combat fields of evr.MatchTypeStats.
		if opParts[0] == "-" {
			continue
		}

		if value.IsZero() && slices.Contains(opParts, "omitzero") {
			continue
		}

		jsonTag := field.Tag.Get("json")
		statName := strings.SplitN(jsonTag, ",", 2)[0]

		op := OperatorSet
		switch opParts[0] {
		case "avg":
			op = OperatorSet
		case "add":
			op = OperatorIncrement
		case "max":
			op = OperatorBest
		case "rep":
			op = OperatorSet
		}

		var statValue float64 = 0
		if value.CanInt() {
			statValue = float64(value.Int())
		} else if value.CanUint() {
			statValue = float64(value.Uint())
		} else if value.CanFloat() {
			statValue = float64(value.Float())
		}

		fn(statName, op, statValue)
	}
}

func typeStatsToScoreMap(userID, displayName, groupID string, mode evr.Symbol, stats evr.MatchTypeStats) ([]*StatisticsQueueEntry, error) {
	resetSchedules := []evr.ResetSchedule{evr.ResetScheduleDaily, evr.ResetScheduleWeekly, evr.ResetScheduleAllTime}

	entries := make([]*StatisticsQueueEntry, 0)
	var conversionErr error
	iterateMatchTypeStatsFields(stats, func(statName string, op LeaderboardOperator, value float64) {
		if conversionErr != nil {
			return
		}
		for _, r := range resetSchedules {
			meta := LeaderboardMeta{
				GroupID:       groupID,
				Mode:          mode,
				StatName:      statName,
				Operator:      op,
				ResetSchedule: r,
			}

			score, subscore, err := Float64ToScore(value)
			if err != nil {
				conversionErr = fmt.Errorf("failed to convert stat %s: %w", statName, err)
				return
			}
			entries = append(entries, &StatisticsQueueEntry{
				BoardMeta:   meta,
				UserID:      userID,
				DisplayName: displayName,
				Score:       score,
				Subscore:    subscore,
				Metadata:    nil,
			})
		}
	})

	if conversionErr != nil {
		return nil, conversionErr
	}
	return entries, nil
}

func (s *EventRemoteLogSet) processVOIPLoudness(ctx context.Context, _ runtime.Logger, _ *sql.DB, nk runtime.NakamaModule, _ *StatisticsQueue, msg *evr.RemoteLogVOIPLoudness) error {
	// Get the match ID
	matchID, err := NewMatchID(msg.SessionUUID(), s.Node)
	if err != nil {
		return fmt.Errorf("failed to create match ID: %w", err)
	}

	// Get the match label
	label, err := MatchLabelByID(ctx, nk, matchID)
	if err != nil || label == nil {
		return fmt.Errorf("failed to get match label: %w", err)
	}

	if label.Mode != evr.ModeArenaPublic && label.Mode != evr.ModeCombatPublic && label.Mode != evr.ModeSocialPublic {
		return nil // Only process VOIP loudness for arena, combat, and social modes
	}

	// Parse the player's EVR ID
	xpid, err := evr.ParseEvrId(msg.PlayerInfoUserid)
	if err != nil {
		return fmt.Errorf("failed to parse evr ID: %w", err)
	}

	// Get the player's information from the match
	playerInfo := label.GetPlayerByEvrID(*xpid)
	if playerInfo == nil {
		// If the player isn't in the match, don't process
		return fmt.Errorf("player %s not found in match %s", msg.PlayerInfoUserid, matchID.String())
	}

	// Only process for actual players (not spectators)
	if playerInfo.Team != BlueTeam && playerInfo.Team != OrangeTeam && playerInfo.Team != SocialLobbyParticipant {
		return fmt.Errorf("player %s is not on a playing team (team: %d, expected blue, orange, or social)",
			msg.PlayerInfoUserid, playerInfo.Team)
	}

	groupIDStr := label.GetGroupID().String()
	mode := label.Mode

	// Rate-limit leaderboard writes to at most once per 30 seconds per player.
	// VOIP_LOUDNESS events arrive very frequently and each write is a bluge index
	// allocation — without this guard they are the primary OOM driver.
	now := time.Now()
	if last, ok := voipLoudnessLastWrite.Load(playerInfo.UserID); ok {
		if now.Sub(last.(time.Time)) < voipLoudnessWriteInterval {
			return nil
		}
	}
	voipLoudnessLastWrite.Store(playerInfo.UserID, now)

	// Get the loudness value from the message
	loudnessDB := msg.VoiceLoudnessDB

	// Read the current leaderboard record to get existing metadata
	boardID := StatisticBoardID(groupIDStr, mode, PlayerLoudnessStatisticID, evr.ResetScheduleDaily)

	err = UpdateLeaderboardStat(ctx, nk, boardID, playerInfo.UserID, playerInfo.DisplayName, func(currentScore float64, currentMetadata map[string]any) (float64, map[string]any, error) {
		var minLoudness, maxLoudness float64
		var count int64

		// Decode existing metadata
		if currentMetadata != nil {
			if v, ok := currentMetadata["min_loudness"]; ok {
				if s, ok := v.(string); ok {
					minLoudness, _ = strconv.ParseFloat(s, 64)
				}
			}
			if v, ok := currentMetadata["max_loudness"]; ok {
				if s, ok := v.(string); ok {
					maxLoudness, _ = strconv.ParseFloat(s, 64)
				}
			}
			if v, ok := currentMetadata["count"]; ok {
				if s, ok := v.(string); ok {
					count, _ = strconv.ParseInt(s, 10, 64)
				}
			}
		}

		// Update values
		currentScore += loudnessDB
		count++

		// Update min/max
		if count == 1 {
			minLoudness = loudnessDB
			maxLoudness = loudnessDB
		} else {
			if loudnessDB < minLoudness {
				minLoudness = loudnessDB
			}
			if loudnessDB > maxLoudness {
				maxLoudness = loudnessDB
			}
		}

		// Create metadata with min, max, and count
		md := VOIPLoudnessRecordMetadata{
			MinLoudness: minLoudness,
			MaxLoudness: maxLoudness,
			Count:       count,
		}

		// Convert map[string]string to map[string]any
		mdMap := make(map[string]any)
		for k, v := range md.ToMap() {
			mdMap[k] = v
		}

		return currentScore, mdMap, nil
	})

	return err
}

func processMatchGoalIntoUpdate(msg *evr.RemoteLogGoal, update *MatchGameStateUpdate) {
	playerInfoXPID := evr.XPIDFromStringOrNil(msg.PlayerXPID)
	prevPlayerXPID := evr.XPIDFromStringOrNil(msg.PrevPlayerXPID)

	// Arena goals have a predictable pause duration

	update.CurrentGameClock = time.Duration(msg.GameInfoGameTime * float64(time.Second))

	if update.CurrentGameClock > 0 && msg.GameInfoIsArena && !msg.GameInfoIsPrivate {
		update.PauseDuration = AfterGoalDuration + RespawnDuration + CatapultDuration
	}
	update.Goals = append(update.Goals, &evr.MatchGoal{
		GoalTime:              msg.GameInfoGameTime,
		GoalType:              msg.GoalType,
		DisplayName:           msg.PlayerInfoDisplayName,
		TeamID:                int64(msg.PlayerInfoTeamID),
		XPID:                  playerInfoXPID,
		PrevPlayerDisplayName: msg.PrevPlayerDisplayname,
		PrevPlayerTeamID:      int64(msg.PrevPlayerTeamID),
		PrevPlayerXPID:        prevPlayerXPID,
		WasHeadbutt:           msg.WasHeadbutt,
		PointsValue:           GoalTypeToPoints(msg.GoalType),
	})
}

type VOIPLoudnessRecordMetadata struct {
	MinLoudness float64 `json:"min_loudness"`
	MaxLoudness float64 `json:"max_loudness"`
	Count       int64   `json:"count"`
}

func (m *VOIPLoudnessRecordMetadata) ToMap() map[string]string {
	return map[string]string{
		"min_loudness": fmt.Sprintf("%f", m.MinLoudness),
		"max_loudness": fmt.Sprintf("%f", m.MaxLoudness),
		"count":        fmt.Sprintf("%d", m.Count),
	}
}

func VOIPLoudnessRecordMetadataFromString(data string) (*VOIPLoudnessRecordMetadata, error) {
	var dataMap map[string]string
	if err := json.Unmarshal([]byte(data), &dataMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal VOIP loudness metadata: %w", err)
	}

	minLoudness, err := strconv.ParseFloat(dataMap["min_loudness"], 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse min_loudness: %w", err)
	}

	maxLoudness, err := strconv.ParseFloat(dataMap["max_loudness"], 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse max_loudness: %w", err)
	}

	count, err := strconv.ParseInt(dataMap["count"], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("failed to parse count: %w", err)
	}

	return &VOIPLoudnessRecordMetadata{
		MinLoudness: minLoudness,
		MaxLoudness: maxLoudness,
		Count:       count,
	}, nil
}

// skipRemoteLogEquip reports whether an item_equipped remote log must not be
// saved, and why (empty when there is nothing worth logging).
//
// The match is the one named in the log (matchSessionID). Logs that carry none
// fall back to the match the login session is in. NEVR (NativeSupport) game
// servers persist loadouts themselves, so their equips are skipped; so is an
// equip whose match can no longer be found, because without it there is no
// telling whether a NEVR server already saved a newer loadout.
func skipRemoteLogEquip(ctx context.Context, nk runtime.NakamaModule, matchSessionID, loginSessionID uuid.UUID, node string) (bool, string) {
	var matchID MatchID
	if !matchSessionID.IsNil() {
		matchID, _ = NewMatchID(matchSessionID, node)
	} else if id, _, err := GetMatchIDBySessionID(nk, loginSessionID); err == nil {
		matchID = id
	}
	if matchID.IsNil() {
		// No match to check: the equip was made outside one (e.g. the main menu).
		return false, ""
	}
	label, err := MatchLabelByID(ctx, nk, matchID)
	if err != nil || label == nil {
		return true, "Skipping equip from a match that no longer exists; cannot tell whether its server saved the loadout"
	}
	if label.GameServer != nil && label.GameServer.NativeSupport {
		return true, ""
	}
	return false, ""
}

// combatBlueWins reads a combat player's result: CombatWins / CombatLosses, the
// keys the game sends for combat, and failing those the arena keys, which are
// what this path read before. decided is false when the stats carry none of
// them.
func combatBlueWins(team TeamIndex, stats evr.MatchTypeStats) (decided, blueWins bool) {
	switch {
	case stats.CombatWins > 0:
		return true, team == BlueTeam
	case stats.CombatLosses > 0:
		return true, team == OrangeTeam
	case stats.ArenaWins > 0:
		return true, team == BlueTeam
	case stats.ArenaLosses > 0:
		return true, team == OrangeTeam
	}
	return false, false
}
