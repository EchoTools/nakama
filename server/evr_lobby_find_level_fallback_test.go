package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

// A social find for mpl_lobby_xmas, a CDN level, on game servers that cannot host it (nevr-runtime 6) allocates on
// the mode's default level, once, and logs the fallback. A create for the same level still refuses, unchanged.

// levelFallbackMsg is the Info record a find writes when no server can host the requested level and it retries on
// the mode's default level. It is the text evr_lobby_find.go logs.
const levelFallbackMsg = "Requested level has no game server: retrying on the mode's default level"

// levelRecordingNK is the runtime module for an allocation: prepareFailNK's servers, and the level of each prepare.
type levelRecordingNK struct {
	*prepareFailNK
	levels []evr.Symbol
}

func (n *levelRecordingNK) MatchSignal(ctx context.Context, id string, data string) (string, error) {
	var envelope SignalEnvelope
	if err := json.Unmarshal([]byte(data), &envelope); err != nil {
		return "", err
	}
	var settings MatchSettings
	if err := json.Unmarshal(envelope.Payload, &settings); err != nil {
		return "", err
	}
	n.levels = append(n.levels, settings.Level)
	return n.prepareFailNK.MatchSignal(ctx, id, data)
}

// newStockRuntimeServers is a module whose game servers run nevr-runtime 6 (prepareFailNK declares no runtime, so
// none can host a CDN level).
func newStockRuntimeServers(extIPs ...string) *levelRecordingNK {
	base := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
	for _, ip := range extIPs {
		base.add(ip, "")
	}
	return &levelRecordingNK{prepareFailNK: base}
}

// TestAllocateFindLobby_UnhostableLevelFallsBackToModeDefault: the find allocates the social lobby, which is what
// newLobby does for a find. Only servers without the requested level exist, so the find allocates on the mode's
// default level and logs one record that names both levels.
func TestAllocateFindLobby_UnhostableLevelFallsBackToModeDefault(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger, logs := followSkipObservedLogger()
	nk := newStockRuntimeServers("198.51.100.1", "198.51.100.2")
	lobbyParams := &LobbySessionParameters{GroupID: uuid.Must(uuid.NewV4())}
	settings := &MatchSettings{Mode: evr.ModeSocialPublic, Level: evr.LevelSocialXMAS}

	label, err := allocateFindLobby(context.Background(), logger, nk, lobbyParams, settings, nil, nil)

	require.NoError(t, err)
	require.NotNil(t, label, "the find must get a server")
	require.Equal(t, []evr.Symbol{evr.LevelSocial}, nk.levels,
		"the find allocates once, on the mode's default level, after no server took the requested level")
	require.Len(t, nk.signaled, 1, "one server is prepared")
	require.Equal(t, evr.LevelSocialXMAS, settings.Level, "the caller's settings keep the requested level")

	records := logs.FilterMessage(levelFallbackMsg).All()
	require.Len(t, records, 1, "exactly one record names the fallback")
	require.Equal(t, zapcore.InfoLevel, records[0].Level)
	fields := records[0].ContextMap()
	require.Equal(t, evr.ModeSocialPublic.String(), fields["mode"])
	require.Equal(t, evr.LevelSocialXMAS.String(), fields["level"], "the record names the requested level")
	require.Equal(t, evr.LevelSocial.String(), fields["default_level"], "the record names the default level")
}

// TestAllocateFindLobby_NoGameServerAtAllDoesNotRetry: with no game server at all, the failure is not a level
// failure, so the find does not retry and does not log the fallback.
func TestAllocateFindLobby_NoGameServerAtAllDoesNotRetry(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger, logs := followSkipObservedLogger()
	nk := newStockRuntimeServers()
	lobbyParams := &LobbySessionParameters{GroupID: uuid.Must(uuid.NewV4())}
	settings := &MatchSettings{Mode: evr.ModeSocialPublic, Level: evr.LevelSocialXMAS}

	label, err := allocateFindLobby(context.Background(), logger, nk, lobbyParams, settings, nil, nil)

	require.Nil(t, label)
	require.ErrorIs(t, err, ErrMatchmakingNoAvailableServers)
	require.Empty(t, nk.levels, "nothing is allocated")
	require.Empty(t, logs.FilterMessage(levelFallbackMsg).All(), "no fallback is logged")
}

// TestLobbyGameServerAllocate_UnhostableLevelStillErrorsForCreate: the create path allocates the level it asked for,
// with no fallback. A level no server can host still refuses with the same error, and nothing is signalled.
func TestLobbyGameServerAllocate_UnhostableLevelStillErrorsForCreate(t *testing.T) {
	useManifest(t, listedManifest{evr.LevelSocialXMAS})
	logger := NewRuntimeGoLogger(loggerForTest(t))
	nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
	nk.add("198.51.100.1", "")
	nk.add("198.51.100.2", "")

	settings := &MatchSettings{Mode: evr.ModeSocialPublic, Level: evr.LevelSocialXMAS}
	label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)

	require.Nil(t, label)
	require.ErrorIs(t, err, ErrMatchmakingNoAvailableServers)
	require.Equal(t, ErrMatchmakingNoAvailableServers, err, "the create's error is the sentinel itself, as before")
	require.Equal(t, ServerFindFailed, LobbyErrorCode(err))
	require.Empty(t, nk.signaled, "a create for an unhostable level signals no server")
	require.Equal(t, evr.LevelSocialXMAS, settings.Level, "the create keeps the level it asked for")
}
