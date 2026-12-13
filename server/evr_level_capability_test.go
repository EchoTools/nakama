package server

// Players and servers only meet on levels both can load. A CDN level (outside evr.StockLevels;
// mpl_lobby_xmas is one) needs nevr-runtime 7.0.0 or newer on the client and on the game server;
// a prerelease of 7.0.0 counts. These tests use only APIs that existed before the rule, so they
// ran red against the code without it.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// clientWithRuntime is session parameters for a game client that declared version at login ("" is a
// stock client: no nevr_identity).
func clientWithRuntime(version string) *SessionParameters {
	payload := &evr.LoginProfile{}
	if version != "" {
		payload.NevrIdentity = &evr.NevrIdentity{Version: version}
	}
	return &SessionParameters{loginPayload: payload}
}

func TestGameServerPresenceCanHostLevel_CDNLevelNeedsSeven(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	server := func(native bool, version string, installed ...evr.Symbol) *GameServerPresence {
		return &GameServerPresence{NativeSupport: native, NativeVersion: version, InstalledLevels: installed}
	}
	for _, level := range []evr.Symbol{xmas, custom} {
		for name, tc := range map[string]struct {
			gs   *GameServerPresence
			want bool
		}{
			// The hole: a server that reports no installed list passed any level.
			"6.19.0, no installed list":              {server(true, "6.19.0"), false},
			"6.20.0, lists the level":                {server(true, "6.20.0", level), false},
			"no version, lists the level":            {server(true, "", level), false},
			"not native, high version":               {server(false, "34.4.631547.1", level), false},
			"7.0.0-dev.19334+c330de77b, no list":     {server(true, "7.0.0-dev.19334+c330de77b"), true},
			"7.0.0, no list":                         {server(true, "7.0.0"), true},
			"7.1.0, lists the level":                 {server(true, "7.1.0", level, evr.LevelArena), true},
			"7.0.0, lists other levels only":         {server(true, "7.0.0", evr.LevelArena), false},
			"registration form v7.0.0 (abc Release)": {server(true, "v7.0.0-12-g09a0ed6-dirty (09a0ed6 Release signed-release)"), true},
		} {
			assert.Equalf(t, tc.want, tc.gs.CanHostLevel(level), "%s: %s", level, name)
		}
	}
	// Stock levels are as before, whatever the version.
	for _, gs := range []*GameServerPresence{server(true, "6.19.0"), server(false, ""), server(true, "7.0.0")} {
		assert.True(t, gs.CanHostLevel(evr.LevelSocial), "mpl_lobby_b2 on %q", gs.NativeVersion)
		assert.True(t, gs.CanHostLevel(evr.LevelArena), "mpl_arena_a on %q", gs.NativeVersion)
		assert.True(t, gs.CanHostLevel(evr.LevelUnspecified))
	}
	assert.False(t, server(true, "6.19.0", evr.LevelFission).CanHostLevel(evr.LevelArena), "an installed list still excludes a stock level it lacks")
}

// A social lobby's map rotation never reaches mpl_lobby_xmas.
func TestSelectNextMap_NeverRotatesIntoACDNLevel(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	b := &LobbyBuilder{mapQueue: make(map[evr.Symbol][]evr.Symbol)}
	for _, mode := range []evr.Symbol{evr.ModeSocialPublic, evr.ModeSocialPrivate, evr.ModeSocialNPE, evr.ModeCombatPublic, evr.ModeArenaPublic} {
		for range 200 {
			got := b.selectNextMap(mode)
			require.NotEqualf(t, xmas, got, "%v rotated into mpl_lobby_xmas", mode)
		}
	}
	// Combat still rotates through all four stock maps.
	seen := map[evr.Symbol]bool{}
	for range 200 {
		seen[b.selectNextMap(evr.ModeCombatPublic)] = true
	}
	assert.Len(t, seen, 4)
}

// The backfill query carries +label.level only for a concrete level.
func TestBackfillSearchQuery_LevelTermOnlyForAConcreteLevel(t *testing.T) {
	params := func(level evr.Symbol) *LobbySessionParameters {
		return &LobbySessionParameters{Mode: evr.ModeSocialPublic, Level: level, GroupID: uuid.Must(uuid.NewV4()), MatchmakingTimestamp: time.Now().UTC(), PartySize: atomic.NewInt64(1)}
	}
	for _, unset := range []evr.Symbol{evr.LevelUnspecified, evr.LevelUnloaded} {
		assert.NotContains(t, params(unset).BackfillSearchQuery(false, false), "label.level", "level %v", unset)
	}
	assert.Contains(t, params(evr.LevelSocial).BackfillSearchQuery(false, false), "+label.level:mpl_lobby_b2")
}

// Join: a player whose client cannot load the lobby's level is refused, and told why.
func TestLobbyJoin_RefusedWhenThePlayerCannotLoadTheLevel(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	join := func(t *testing.T, client *SessionParameters, level evr.Symbol) error {
		userID, guild := uuid.Must(uuid.NewV4()), uuid.Must(uuid.NewV4())
		client.guildGroups = map[string]*GuildGroup{}
		f := newLobbyJoinModeratorFixture(t, guild, userID, client, evr.TeamSocial)
		f.pipeline.nk.matchRegistry.(*mockFollowMatchRegistry).SetMatch(f.matchID, &MatchLabel{ID: f.matchID, GroupID: &guild, Mode: evr.ModeSocialPublic, Level: level})
		f.lobbyParams.Mode = evr.ModeSocialPublic
		return f.pipeline.lobbyJoin(f.ctx, loggerForTest(t), f.session, f.lobbyParams, f.matchID)
	}
	for _, version := range []string{"", "6.19.0", "6.20.0"} {
		err := join(t, clientWithRuntime(version), xmas)
		require.Errorf(t, err, "client %q joined a lobby on mpl_lobby_xmas", version)
		assert.Containsf(t, err.Error(), "this lobby needs nevr-runtime 7 or newer", "client %q", version)
	}
	for _, version := range []string{"7.0.0-dev.19334+c330de77b", "7.0.0", "7.1.0"} {
		// The fixture cannot complete a join (no guild registry), so the join fails later, but not on the level.
		if err := join(t, clientWithRuntime(version), xmas); err != nil {
			assert.NotContainsf(t, err.Error(), "nevr-runtime 7", "client %q refused for the level", version)
		}
	}
	if err := join(t, clientWithRuntime(""), evr.LevelSocial); err != nil {
		assert.NotContains(t, err.Error(), "nevr-runtime 7", "a stock client refused a stock level")
	}
}

// setClientRuntime makes sess a client that declared version at login.
func setClientRuntime(t *testing.T, sess *sessionWS, version string) {
	t.Helper()
	params, ok := LoadParams(sess.Context())
	require.True(t, ok)
	if version == "" {
		params.loginPayload.NevrIdentity = nil
		return
	}
	params.loginPayload.NevrIdentity = &evr.NevrIdentity{Version: version}
}

// Join: a party leader is refused when any member cannot load the lobby's level, so the party never splits.
func TestLobbyJoin_PartyLeaderRefusedWhenAMemberCannotLoadTheLevel(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	for name, tc := range map[string]struct {
		member  string
		refused bool
	}{
		"member on 6.20.0":                    {"6.20.0", true},
		"stock member":                        {"", true},
		"member on 7.0.0-dev.19334+c330de77b": {"7.0.0-dev.19334+c330de77b", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyCapFixture(t)
			leader := f.session("leader", true)
			member := f.session("member", true)
			setClientRuntime(t, leader, "7.0.0")
			setClientRuntime(t, member, tc.member)
			lobbyParams := makeMatchmakeTestLobbyParams(leader.userID, f.groupID, evr.ModeSocialPublic, 2)
			f.tabletPartyPair(leader, member, lobbyParams)

			lobby := f.socialLabel(0, 0)
			lobby.Level = xmas
			f.register(lobby)

			err := f.env.ep.lobbyJoin(leader.Context(), f.logger, leader, lobbyParams, lobby.ID)
			if tc.refused {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "this lobby needs nevr-runtime 7 or newer")
				f.requireNotReached(lobby.ID)
				f.requireLog(zapcore.InfoLevel, "Refused lobby join: the lobby's level needs nevr-runtime 7 or newer", map[string]any{"party_leader": true, "self_unable": false})
				return
			}
			if err != nil {
				assert.NotContains(t, err.Error(), "nevr-runtime 7")
			}
		})
	}
}

// Create: a level the creator, or a party leader's member, cannot load becomes the mode's default.
func TestLobbyCreate_UnloadableLevelBecomesTheModeDefault(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	for name, tc := range map[string]struct {
		self, member string // member "-" is no party
		want         evr.Symbol
	}{
		"solo stock client":              {"", "-", evr.LevelUnspecified},
		"solo 6.20.0":                    {"6.20.0", "-", evr.LevelUnspecified},
		"solo 7.0.0-dev.19334+c330de77b": {"7.0.0-dev.19334+c330de77b", "-", xmas},
		"leader 7.0.0, member 6.19.0":    {"7.0.0", "6.19.0", evr.LevelUnspecified},
		"leader 7.0.0, member 7.1.0":     {"7.0.0", "7.1.0", xmas},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyCapFixture(t)
			leader := f.session("leader", true)
			setClientRuntime(t, leader, tc.self)
			params := makeMatchmakeTestLobbyParams(leader.userID, f.groupID, evr.ModeSocialPrivate, 1)
			if tc.member != "-" {
				member := f.session("member", true)
				setClientRuntime(t, member, tc.member)
				f.tabletPartyPair(leader, member, params)
			}
			params.Level = xmas
			// No game server is registered, so the allocation fails after the level rule has run.
			_, err := f.env.ep.lobbyCreate(leader.Context(), f.logger, leader, params)
			if !assert.Equal(t, tc.want, params.Level) {
				t.Logf("lobbyCreate: %v", err)
				for _, e := range f.logs.All() {
					t.Logf("log: %s %s %v", e.Level, e.Message, e.ContextMap())
				}
			}
			if tc.want == evr.LevelUnspecified {
				f.requireLog(zapcore.InfoLevel, "Level unset to the mode's default: a player cannot load it", map[string]any{"path": "create", "level": xmas.String()})
			}
		})
	}
}

// The backfill exclusion, end to end through the real match registry and its label index.
func TestBackfillSearchQuery_CDNLevelCandidates(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	logger := loggerForTest(t)
	groupID := uuid.Must(uuid.NewV4())
	matchRegistry, createFn, cancel, err := createTestMatchRegistryWithInterval(t, logger, 10)
	require.NoError(t, err)
	defer cancel()

	social := func(level evr.Symbol) string {
		s := newRoundLockTestState(evr.ModeSocialPublic, groupID, GameStatusUnspecified)
		s.Level = level
		return mustCreateLabelledMatch(t, matchRegistry, createFn, s)
	}
	stockID, xmasID := social(evr.LevelSocial), social(xmas)
	time.Sleep(100 * time.Millisecond) // label flush interval is 10ms

	list := func(p *LobbySessionParameters) map[string]bool {
		got := map[string]bool{}
		for _, id := range listMatchIDs(t, matchRegistry, p.BackfillSearchQuery(false, false)) {
			switch id {
			case stockID:
				got["stock"] = true
			case xmasID:
				got["xmas"] = true
			}
		}
		return got
	}
	params := func(level evr.Symbol) *LobbySessionParameters {
		return &LobbySessionParameters{Mode: evr.ModeSocialPublic, Level: level, GroupID: groupID, MatchmakingTimestamp: time.Now().UTC(), PartySize: atomic.NewInt64(1)}
	}

	assert.Equal(t, map[string]bool{"stock": true, "xmas": true}, list(params(evr.LevelUnspecified)), "a plain find sees lobbies on any level")
	assert.Equal(t, map[string]bool{"stock": true}, list(params(evr.LevelSocial)), "a find for mpl_lobby_b2 sees only lobbies on it")
	assert.Equal(t, map[string]bool{"xmas": true}, list(params(xmas)), "a find for mpl_lobby_xmas sees only lobbies on it")
}

// mustCreateLabelledMatch creates a match in the registry whose label is state, and returns its id.
func mustCreateLabelledMatch(t *testing.T, registry MatchRegistry, createFn RuntimeMatchCreateFunction, state *MatchLabel) string {
	t.Helper()
	b, err := json.Marshal(state)
	require.NoError(t, err)
	id, err := registry.CreateMatch(context.Background(), createFn, "go", map[string]interface{}{"label": string(b)})
	require.NoError(t, err)
	return id
}

// listMatchIDs is the id of every match the registry lists for query.
func listMatchIDs(t *testing.T, registry MatchRegistry, query string) []string {
	t.Helper()
	matches, _, err := registry.ListMatches(context.Background(), 100, nil, nil,
		&wrapperspb.Int32Value{Value: 0}, &wrapperspb.Int32Value{Value: int32(MatchLobbyMaxSize)},
		&wrapperspb.StringValue{Value: query}, nil)
	require.NoError(t, err)
	ids := make([]string, 0, len(matches))
	for _, m := range matches {
		ids = append(ids, m.MatchId)
	}
	return ids
}
