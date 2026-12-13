package server

import (
	"context"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// useManifest swaps the process-wide manifest for m for the test's duration, so no test fetches the CDN.
func useManifest(t *testing.T, m levelManifestSource) {
	t.Helper()
	prev := customLevelManifest
	customLevelManifest = m
	t.Cleanup(func() { customLevelManifest = prev })
}

// listedManifest is a fetched manifest listing exactly its levels; it never fetches.
type listedManifest []evr.Symbol

func (m listedManifest) HasLevel(_ context.Context, _ runtime.Logger, level evr.Symbol) (bool, bool) {
	return slices.Contains(m, level), true
}

func (m listedManifest) Levels() []evr.Symbol { return m }

func TestNevrRuntimeLoadsCDNLevels(t *testing.T) {
	for version, want := range map[string]bool{
		"": false, "6.19.0": false, "6.20.0": false, "v6.99.99": false, "6.99.9": false,
		"7.0.0-dev.19334+c330de77b": true, "7.0.0": true, "v7.0.0": true, "7.1.0": true, "10.0.0": true,
		"7.0": false, "7.4.1-rc.1": true, "7.0.0+abc": true,
		"v7.0.0-12-g09a0ed6-dirty (09a0ed6 Release signed-release)": true,
		"7.x.1": false, "07.0.0": false, "x7.0.0": false, "7.0abc": false,
	} {
		assert.Equalf(t, want, nevrRuntimeLoadsCDNLevels(version), "%q", version)
	}
}

func TestSessionParametersCanLoadLevel(t *testing.T) {
	xmas := evr.LevelSocialXMAS
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	for version, want := range map[string]bool{
		"": false, "6.19.0": false, "6.20.0": false,
		"7.0.0-dev.19334+c330de77b": true, "7.0.0": true, "7.1.0": true,
	} {
		p := clientWithRuntime(version)
		assert.Equalf(t, want, p.CanLoadLevel(xmas), "%q loads mpl_lobby_xmas", version)
		assert.Equalf(t, want, p.CanLoadLevel(custom), "%q loads a custom CDN level", version)
		for _, stock := range evr.StockLevels {
			assert.Truef(t, p.CanLoadLevel(stock), "%q loads stock %v", version, stock)
		}
		assert.True(t, p.CanLoadLevel(evr.LevelUnspecified))
	}
	var none *SessionParameters
	assert.False(t, none.CanLoadLevel(xmas), "no parameters: an unknown client loads stock levels only")
	assert.True(t, none.CanLoadLevel(evr.LevelSocial))
}

// Every level a mode lists is stock except the known CDN ones, so a new stock level added to LevelsByMode
// without StockLevels fails here rather than becoming CDN-gated by accident.
func TestStockLevels_CoverLevelsByModeExceptXmas(t *testing.T) {
	for mode, levels := range evr.LevelsByMode {
		assert.Truef(t, evr.IsStockLevel(levels[0]), "%v: its first level (the social default) must be stock", mode)
		for _, level := range levels {
			if level == evr.LevelSocialXMAS {
				continue
			}
			assert.Truef(t, evr.IsStockLevel(level), "%v lists %v, which is not in StockLevels", mode, level)
		}
	}
	assert.False(t, evr.IsStockLevel(evr.LevelSocialXMAS))
	assert.Contains(t, evr.LevelsByMode[evr.ModeSocialPublic], evr.LevelSocialXMAS)
}

func TestBackfillSearchQuery_ExcludesCDNLevelsWhenAsked(t *testing.T) {
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	useManifest(t, listedManifest{custom, evr.LevelArena}) // a stock level in the manifest is not excluded
	p := &LobbySessionParameters{Mode: evr.ModeSocialPublic, GroupID: uuid.Must(uuid.NewV4()), MatchmakingTimestamp: time.Now().UTC(), PartySize: atomic.NewInt64(1)}

	assert.NotContains(t, p.BackfillSearchQuery(false, false), "-label.level:")
	p.ExcludeCDNLevels = true
	q := p.BackfillSearchQuery(false, false)
	assert.Contains(t, q, "-label.level:"+evr.LevelSocialXMAS.String())
	assert.Contains(t, q, "-label.level:"+custom.String())
	assert.NotContains(t, q, "-label.level:"+evr.LevelArena.String())
	assert.NotContains(t, q, "+label.level:", "a plain find still carries no level")
}

// The post-matchmaker backfill places candidates without knowing their clients, so it never targets a
// match on a CDN level.
func TestBackfillMatchesQuery_ExcludesCDNLevels(t *testing.T) {
	q := backfillMatchesQuery(uuid.Must(uuid.NewV4()), evr.ModeCombatPublic)
	assert.Contains(t, q, "-label.level:"+evr.LevelSocialXMAS.String())
}

// The exclusion through the real label index: a party with a member who cannot load CDN levels backfills
// only into the stock lobby.
func TestBackfillSearchQuery_ExclusionAgainstTheLabelIndex(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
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
	stockID, xmasID := social(evr.LevelSocial), social(evr.LevelSocialXMAS)
	time.Sleep(100 * time.Millisecond)

	p := &LobbySessionParameters{Mode: evr.ModeSocialPublic, GroupID: groupID, MatchmakingTimestamp: time.Now().UTC(), PartySize: atomic.NewInt64(2), ExcludeCDNLevels: true}
	got := listMatchIDs(t, matchRegistry, p.BackfillSearchQuery(false, false))
	assert.Contains(t, got, stockID)
	assert.NotContains(t, got, xmasID)
}

// Find: an unloadable level becomes the mode's default (solo player, or a leader for the party), and a
// party with anyone who cannot load CDN levels excludes them from backfill, followers included.
func TestLobbyFindLevelRules(t *testing.T) {
	for name, tc := range map[string]struct {
		self, member string // member "-" is no party
		leader       bool
		wantLevel    evr.Symbol
		wantExclude  bool
	}{
		"solo stock client":                   {"", "-", true, evr.LevelUnspecified, true},
		"solo 6.20.0":                         {"6.20.0", "-", true, evr.LevelUnspecified, true},
		"solo 7.0.0-dev.19334+c330de77b":      {"7.0.0-dev.19334+c330de77b", "-", true, evr.LevelSocialXMAS, false},
		"leader 7.0.0, member 6.19.0":         {"7.0.0", "6.19.0", true, evr.LevelUnspecified, true},
		"leader 7.0.0, member 7.1.0":          {"7.0.0", "7.1.0", true, evr.LevelSocialXMAS, false},
		"follower 7.0.0, leader 6.19.0":       {"7.0.0", "6.19.0", false, evr.LevelSocialXMAS, true},
		"follower 6.19.0 asks for xmas":       {"6.19.0", "7.0.0", false, evr.LevelUnspecified, true},
		"leader stock client, member 7.0.0":   {"", "7.0.0", true, evr.LevelUnspecified, true},
		"leader 7.1.0, member unknown client": {"7.1.0", "", true, evr.LevelUnspecified, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyCapFixture(t)
			self := f.session("self", true)
			setClientRuntime(t, self, tc.self)
			params := makeMatchmakeTestLobbyParams(self.userID, f.groupID, evr.ModeSocialPublic, 1)
			var group *LobbyGroup
			if tc.member != "-" {
				other := f.session("other", true)
				setClientRuntime(t, other, tc.member)
				leader, follower := self, other
				if !tc.leader {
					leader, follower = other, self
				}
				f.env.tabletParty(101, leader, follower)
				var isLeader bool
				var err error
				group, isLeader, err = f.env.ep.joinLobbyParty(f.logger, self, params)
				require.NoError(t, err)
				require.Equal(t, tc.leader, isLeader)
			}
			params.Level = evr.LevelSocialXMAS
			f.env.ep.lobbyFindLevelRules(self.Context(), f.logger, self, params, group, tc.leader)
			assert.Equal(t, tc.wantLevel, params.Level, "level")
			assert.Equal(t, tc.wantExclude, params.ExcludeCDNLevels, "ExcludeCDNLevels")
		})
	}
}

// cdnServerNK lists unassigned matches on given game servers and records which were signalled.
type cdnServerNK struct {
	runtime.NakamaModule
	matches  []*api.Match
	labels   map[string]*MatchLabel
	signaled []string
}

func (n *cdnServerNK) add(extIP, version string) MatchID {
	label := &MatchLabel{
		ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		LobbyType: UnassignedLobby,
		Mode:      evr.ModeUnloaded,
		GameServer: &GameServerPresence{
			Endpoint:      evr.Endpoint{ExternalIP: net.ParseIP(extIP), Port: 6792},
			NativeSupport: version != "",
			NativeVersion: version,
		},
	}
	n.matches = append(n.matches, &api.Match{MatchId: label.ID.String(), Label: wrapperspb.String(label.GetLabel())})
	n.labels[label.ID.String()] = label
	return label.ID
}

func (n *cdnServerNK) MatchList(context.Context, int, bool, string, *int, *int, string) ([]*api.Match, error) {
	return n.matches, nil
}

func (n *cdnServerNK) MatchGet(_ context.Context, id string) (*api.Match, error) {
	if l, ok := n.labels[id]; ok {
		return &api.Match{MatchId: id, Label: wrapperspb.String(l.GetLabel())}, nil
	}
	return nil, nil
}

func (n *cdnServerNK) MatchSignal(_ context.Context, id string, _ string) (string, error) {
	n.signaled = append(n.signaled, id)
	return SignalResponse{Success: true, Payload: n.labels[id].GetLabel()}.String(), nil
}

// Allocation: the server is chosen knowing the level, so a CDN level goes only to a 7.0.0+ server and an
// old server is never signalled for it.
func TestLobbyGameServerAllocate_CDNLevelOnlyOnASevenServer(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))

	nk := &cdnServerNK{labels: map[string]*MatchLabel{}}
	nk.add("198.51.100.1", "6.20.0")
	nk.add("198.51.100.2", "")
	seven := nk.add("198.51.100.3", "7.0.0-dev.19334+c330de77b")
	settings := &MatchSettings{Mode: evr.ModeSocialPrivate, Level: evr.LevelSocialXMAS}
	label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
	require.NoError(t, err)
	require.NotNil(t, label)
	assert.Equal(t, []string{seven.String()}, nk.signaled, "only the 7.0.0 server is signalled")

	old := &cdnServerNK{labels: map[string]*MatchLabel{}}
	old.add("198.51.100.1", "6.20.0")
	_, err = LobbyGameServerAllocate(context.Background(), logger, old, []string{uuid.Must(uuid.NewV4()).String()}, nil, &MatchSettings{Mode: evr.ModeSocialPrivate, Level: evr.LevelSocialXMAS}, nil, false, false, "", nil)
	assert.ErrorIs(t, err, ErrMatchmakingNoAvailableServers)
	assert.Empty(t, old.signaled)
}

// LobbyPrepareSession on a named match refuses a server that cannot host the level before signalling it.
func TestLobbyPrepareSession_RefusesAnOldServerForACDNLevelBeforeSignalling(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))

	nk := &cdnServerNK{labels: map[string]*MatchLabel{}}
	old := nk.add("198.51.100.1", "6.20.0")
	_, err := LobbyPrepareSession(context.Background(), logger, nk, old, &MatchSettings{Mode: evr.ModeSocialPrivate, Level: evr.LevelSocialXMAS})
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "cannot host level"), err.Error())
	assert.Empty(t, nk.signaled)

	seven := nk.add("198.51.100.2", "7.0.0")
	_, err = LobbyPrepareSession(context.Background(), logger, nk, seven, &MatchSettings{Mode: evr.ModeSocialPrivate, Level: evr.LevelSocialXMAS})
	require.NoError(t, err)
	assert.Equal(t, []string{seven.String()}, nk.signaled)
}
