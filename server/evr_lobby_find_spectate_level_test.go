package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Spectating joins through LobbyJoinEntrants, not lobbyJoin, so it carries its own level check. A stock
// spectator never reaches a lobby on a CDN level, whether it names the level or not; a 7.0.0+ spectator does.
// The fixture's registry ignores the query, so this is the per-label check: what a stale index or a named
// level would otherwise slip through.
func TestLobbyFindSpectate_SkipsLobbiesOnLevelsTheClientCannotLoad(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	for name, tc := range map[string]struct {
		version   string
		requested evr.Symbol
		reached   bool
	}{
		"stock spectator, level unrequested":     {"", evr.LevelUnspecified, false},
		"stock spectator, xmas requested":        {"", evr.LevelSocialXMAS, false},
		"6.20.0 spectator, xmas requested":       {"6.20.0", evr.LevelSocialXMAS, false},
		"7.0.0-dev spectator, level unrequested": {"7.0.0-dev.19334+c330de77b", evr.LevelUnspecified, true},
		"7.1.0 spectator, xmas requested":        {"7.1.0", evr.LevelSocialXMAS, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyCapFixture(t)
			spectator := f.session("spectator", true)
			setClientRuntime(t, spectator, tc.version)
			// EntrantPresenceFromSession reads the login session's parameters; the spectator is its own.
			sp, _ := LoadParams(spectator.Context())
			sp.loginSession = spectator

			lobby := f.socialLabel(2, 0)
			lobby.Mode = evr.ModeArenaPublic
			lobby.Level = evr.LevelSocialXMAS
			f.register(lobby)
			// register lists the match by id only; spectate reads the label from the list entry.
			labelJSON, err := json.Marshal(lobby)
			require.NoError(t, err)
			f.registry.mu.Lock()
			f.registry.listMatches[len(f.registry.listMatches)-1].Label = wrapperspb.String(string(labelJSON))
			f.registry.mu.Unlock()

			params := makeMatchmakeTestLobbyParams(spectator.userID, f.groupID, evr.ModeArenaPublic, 1)
			params.Role = evr.TeamSpectator
			params.Level = tc.requested

			ctx, cancel := context.WithTimeout(spectator.Context(), 1500*time.Millisecond)
			defer cancel()
			_ = f.env.ep.lobbyFindSpectate(ctx, f.logger, spectator, params)

			if tc.reached {
				if !assert.Positive(t, f.joinsTo(lobby.ID), "a 7.0.0+ spectator must still reach the lobby") {
					for _, e := range f.logs.All() {
						t.Logf("log: %s %s %v", e.Level, e.Message, e.ContextMap())
					}
				}
			} else {
				f.requireNotReached(lobby.ID)
				f.requireLog(zapcore.DebugLevel, "Spectate skipped a lobby whose level the client cannot load", map[string]any{"mid": lobby.ID.UUID.String()})
			}
		})
	}
}

// The spectate query itself, through the real label index: a stock spectator's query lists no lobby on a CDN
// level, requested or not; a 7.0.0+ spectator's query lists it.
func TestSpectateQuery_ExcludesCDNLevelsForAClientThatCannotLoadThem(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger := loggerForTest(t)
	groupID := uuid.Must(uuid.NewV4())
	matchRegistry, createFn, cancel, err := createTestMatchRegistryWithInterval(t, logger, 10)
	require.NoError(t, err)
	defer cancel()

	arena := func(level evr.Symbol) string {
		s := newRoundLockTestState(evr.ModeArenaPublic, groupID, GameStatusPlaying)
		s.Level = level
		s.Size = 2
		s.GameServer.GroupIDs = []uuid.UUID{groupID}
		return mustCreateLabelledMatch(t, matchRegistry, createFn, s)
	}
	stockID, xmasID := arena(evr.LevelArena), arena(evr.LevelSocialXMAS)
	time.Sleep(100 * time.Millisecond) // label flush interval is 10ms

	params := func(level evr.Symbol) *LobbySessionParameters {
		return &LobbySessionParameters{Mode: evr.ModeArenaPublic, Level: level, GroupID: groupID}
	}
	list := func(p *LobbySessionParameters, loads bool) []string {
		return listMatchIDs(t, matchRegistry, spectateQuery(p, loads))
	}

	got := list(params(evr.LevelUnspecified), false)
	assert.Contains(t, got, stockID, "the stock spectator still finds the stock lobby")
	assert.NotContains(t, got, xmasID, "stock spectator, unrequested")
	assert.NotContains(t, list(params(evr.LevelSocialXMAS), false), xmasID, "stock spectator, xmas requested")
	assert.Contains(t, list(params(evr.LevelUnspecified), true), xmasID, "7.0.0+ spectator, unrequested")
	assert.Contains(t, list(params(evr.LevelSocialXMAS), true), xmasID, "7.0.0+ spectator, xmas requested")
}
