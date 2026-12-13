package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// prepareFailNK lists unassigned matches in a fixed order and answers each
// SignalPrepareSession with the failure message chosen for that match ("" = success).
type prepareFailNK struct {
	runtime.NakamaModule
	matches  []*api.Match
	failures map[string]string
	labels   map[string]string
	signaled []string
}

func (n *prepareFailNK) add(extIP, failure string) {
	label := &MatchLabel{
		ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		LobbyType: UnassignedLobby,
		Mode:      evr.ModeUnloaded,
		GameServer: &GameServerPresence{
			Endpoint: evr.Endpoint{ExternalIP: net.ParseIP(extIP), Port: 6792},
		},
	}
	id := label.ID.String()
	n.matches = append(n.matches, &api.Match{MatchId: id, Label: wrapperspb.String(label.GetLabel())})
	n.failures[id] = failure
	n.labels[id] = label.GetLabel()
}

func (n *prepareFailNK) MatchList(_ context.Context, _ int, _ bool, _ string, _, _ *int, _ string) ([]*api.Match, error) {
	return n.matches, nil
}

func (n *prepareFailNK) MatchSignal(_ context.Context, id string, _ string) (string, error) {
	n.signaled = append(n.signaled, id)
	resp := SignalResponse{Success: true, Payload: n.labels[id]}
	if msg := n.failures[id]; msg != "" {
		resp = SignalResponse{Message: msg}
	}
	b, _ := json.Marshal(resp)
	return string(b), nil
}

// The level is resolved before any server is chosen (resolveMatchSettingsLevel), so an invalid level is
// refused without a single prepare, and a prepare failure is never a level failure. This replaces the
// earlier rule, "invalid level only when every prepare refuses it", which held while the match handler
// resolved the level.
func TestLobbyGameServerAllocate_InvalidLevelRefusedBeforeAnyPrepare(t *testing.T) {
	const busy = "session already prepared"
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))

	t.Run("invalid level: no server is signalled", func(t *testing.T) {
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", "")
		nk.add("198.51.100.2", "")
		settings := &MatchSettings{Mode: evr.ModeCombatPrivate, Level: evr.LevelArena}
		label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
		if label != nil || !IsInvalidLevelError(err) {
			t.Fatalf("got (%v, %v), want an invalid-level error", label, err)
		}
		if len(nk.signaled) != 0 {
			t.Errorf("signalled %d servers for an invalid level, want 0", len(nk.signaled))
		}
	})

	t.Run("every prepare fails otherwise: no available servers", func(t *testing.T) {
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", busy)
		nk.add("198.51.100.2", busy)
		settings := &MatchSettings{Mode: evr.ModeCombatPrivate, Level: evr.LevelGauss}
		label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
		if label != nil || !errors.Is(err, ErrMatchmakingNoAvailableServers) {
			t.Fatalf("got (%v, %v), want ErrMatchmakingNoAvailableServers", label, err)
		}
		if len(nk.signaled) != 2 {
			t.Errorf("signalled %d servers, want 2", len(nk.signaled))
		}
	})

	t.Run("a later success still wins", func(t *testing.T) {
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", busy)
		nk.add("198.51.100.2", "")
		settings := &MatchSettings{Mode: evr.ModeCombatPrivate, Level: evr.LevelGauss}
		label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
		if err != nil || label == nil {
			t.Fatalf("got (%v, %v), want a label", label, err)
		}
	})

	t.Run("an unset level is resolved before the prepare", func(t *testing.T) {
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", "")
		settings := &MatchSettings{Mode: evr.ModeSocialPrivate, Level: evr.LevelUnspecified}
		if _, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil); err != nil {
			t.Fatal(err)
		}
		if settings.Level != evr.LevelSocial {
			t.Errorf("settings.Level = %v, want mpl_lobby_b2", settings.Level)
		}
	})
}

// Only a refusal of the level itself is an invalid level. An unknown mode answers as it did before the
// resolution moved here (every prepare refused it, so: no available servers). A manifest that was never fetched
// is the CDN's fault, not the level's: the session gets the mode's default level. A CDN level the manifest does
// not list is invalid.
func TestLobbyGameServerAllocate_InvalidLevelOnlyForLevelRefusals(t *testing.T) {
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	allocate := func(t *testing.T, manifest levelManifestSource, settings *MatchSettings) (*prepareFailNK, error) {
		t.Helper()
		useManifest(t, manifest)
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", "")
		label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
		if label != nil {
			t.Fatalf("label = %v, want nil", label)
		}
		if len(nk.signaled) != 0 {
			t.Errorf("signalled %d servers for settings that cannot be resolved, want 0", len(nk.signaled))
		}
		return nk, err
	}
	neverFetched := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
	neverFetched.fetch = func(context.Context, string, string) ([]byte, string, error) {
		return nil, "", errors.New("dial: no route")
	}

	t.Run("unknown mode: no available servers, not an invalid level", func(t *testing.T) {
		_, err := allocate(t, listedManifest{}, &MatchSettings{Mode: evr.ToSymbol("not_a_mode"), Level: evr.LevelArena})
		if !errors.Is(err, ErrMatchmakingNoAvailableServers) || IsInvalidLevelError(err) {
			t.Errorf("got %v, want ErrMatchmakingNoAvailableServers", err)
		}
	})
	t.Run("manifest never fetched: the mode's default level, not a refusal", func(t *testing.T) {
		useManifest(t, neverFetched)
		nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
		nk.add("198.51.100.1", "")
		settings := &MatchSettings{Mode: evr.ModeCombatPrivate, Level: custom}
		label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, nil, settings, nil, false, false, "", nil)
		if err != nil || label == nil {
			t.Fatalf("got (%v, %v), want a match on the mode's default level", label, err)
		}
		if !evr.IsStockLevel(settings.Level) {
			t.Errorf("settings.Level = %v, want a stock combat level", settings.Level)
		}
	})
	t.Run("CDN level not in the manifest: invalid level", func(t *testing.T) {
		_, err := allocate(t, listedManifest{}, &MatchSettings{Mode: evr.ModeCombatPrivate, Level: custom})
		if !IsInvalidLevelError(err) {
			t.Errorf("got %v, want an invalid-level error", err)
		}
	})
}
