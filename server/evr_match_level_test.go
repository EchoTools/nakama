package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
)

// testLevelRootType is the manifest entry type of a level root, copied as a literal so a typo in levelRootType fails.
const testLevelRootType = "0xe8e38d7781a338a6"

// manifestFrame builds a zstd-compressed manifest document the way the CDN serves it: labels.<name>.entries[],
// type and name as "0x" + 16 hex digits. Every level is a level-root entry; other holds names of entries of
// another type, which are not levels.
func manifestFrame(t testing.TB, levels []evr.Symbol, other ...uint64) []byte {
	t.Helper()
	type entry struct {
		Platform string `json:"platform"`
		Type     string `json:"type"`
		Name     string `json:"name"`
		SHA256   string `json:"sha256"`
	}
	var a, b []entry
	for i, l := range levels {
		e := entry{"windows-x86_64", testLevelRootType, fmt.Sprintf("0x%016x", uint64(l)), "00"}
		if i%2 == 0 {
			a = append(a, e)
		} else {
			b = append(b, e) // a level may sit under any label
		}
	}
	for _, n := range other {
		a = append(a, entry{"windows-x86_64", "0xbeac1969cb7b8861", fmt.Sprintf("0x%016x", n), "00"})
	}
	doc := map[string]any{
		"schema":         "nevr-cargo-manifest",
		"schema_version": 1,
		"labels": map[string]any{
			"combat_content": map[string]any{"entries": a},
			"xmas_lobby":     map[string]any{"entries": b},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeClock is a settable clock for the manifest refetch window.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

// manifestWith is a LevelManifest whose fetch serves frame and counts fetches; the clock is the returned one.
func manifestWith(t testing.TB, frame []byte) (*LevelManifest, *fakeClock, *int) {
	t.Helper()
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	fetches := 0
	m := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
	m.now = clock.now
	m.fetch = func(context.Context, string) ([]byte, error) {
		fetches++
		return frame, nil
	}
	return m, clock, &fetches
}

func levelTestLogger() runtime.Logger { return NewRuntimeGoLogger(zap.NewNop()) }

func TestResolveSessionLevel_CustomLevelGate(t *testing.T) {
	ctx := context.Background()
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	notListed := evr.ToSymbol("mpl_combat_not_in_manifest")
	frame := manifestFrame(t, []evr.Symbol{custom, evr.ToSymbol("mpl_other_level")}, uint64(notListed))
	// Every server below lists both levels as installed: the old rule would accept either.
	installed := []evr.Symbol{custom, notListed}
	server := func(version string) *GameServerPresence {
		return &GameServerPresence{NativeSupport: true, NativeVersion: version, InstalledLevels: installed}
	}
	resolve := func(m levelManifestSource, mode, level evr.Symbol, gs *GameServerPresence) (evr.Symbol, error) {
		return resolveSessionLevel(ctx, levelTestLogger(), m, mode, level, gs)
	}

	t.Run("TestShippedLevelPassesAsBefore", func(t *testing.T) {
		m, _, fetches := manifestWith(t, frame)
		for name, gs := range map[string]*GameServerPresence{"6.x": server("6.19.0"), "no version": server(""), "nil server": nil} {
			got, err := resolve(m, evr.ModeCombatPrivate, evr.LevelGauss, gs)
			if err != nil || got != evr.LevelGauss {
				t.Errorf("%s: got (%v, %v), want (%v, nil)", name, got, err, evr.LevelGauss)
			}
		}
		if _, err := resolve(m, evr.ModeArenaPrivate, evr.LevelFission, server("7.0.0")); err == nil {
			t.Error("shipped combat level accepted for arena")
		}
		if *fetches != 0 {
			t.Errorf("a shipped level fetched the manifest %d times", *fetches)
		}
	})

	t.Run("TestUnknownModeStillRefused", func(t *testing.T) {
		m, _, _ := manifestWith(t, frame)
		if _, err := resolve(m, evr.ToSymbol("not_a_mode"), custom, server("7.0.0")); err == nil {
			t.Fatal("unknown mode accepted")
		}
	})

	t.Run("TestUnsetLevelStillBecomesShippedLevel", func(t *testing.T) {
		m, _, fetches := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeSocialPrivate, evr.LevelUnspecified, server(""))
		if err != nil || got != evr.LevelSocial {
			t.Fatalf("got (%v, %v), want (%v, nil)", got, err, evr.LevelSocial)
		}
		if *fetches != 0 {
			t.Errorf("an unset level fetched the manifest %d times", *fetches)
		}
	})

	t.Run("TestCustomLevelInManifestOnSevenPassesServer", func(t *testing.T) {
		for _, version := range []string{"7.0.0", "v7.0.0", "7.1.3", "v7.0.0-12-g09a0ed6-dirty (09a0ed6 Release signed-release)", "8.0.0", "10.2.0"} {
			m, _, _ := manifestWith(t, frame)
			// The server lists no installed levels: the manifest and the version alone decide.
			got, err := resolve(m, evr.ModeCombatPrivate, custom, &GameServerPresence{NativeSupport: true, NativeVersion: version})
			if err != nil || got != custom {
				t.Errorf("version %q: got (%v, %v), want (%v, nil)", version, got, err, custom)
			}
		}
	})

	t.Run("TestCustomLevelNotInManifestRefused", func(t *testing.T) {
		m, _, _ := manifestWith(t, frame)
		_, err := resolve(m, evr.ModeCombatPrivate, notListed, server("7.0.0"))
		if err == nil {
			t.Fatal("level absent from the manifest accepted on a 7.0 server that lists it as installed")
		}
		if !strings.Contains(err.Error(), "not in manifest") {
			t.Errorf("error %q does not name the manifest rule", err)
		}
	})

	t.Run("TestCustomLevelOnOldOrUnversionedServerRefused", func(t *testing.T) {
		for _, version := range []string{"6.19.0", "v6.99.9", "", "unknown", "7", "7.x.0", "v0.7.0", "garbage 7.0.0"} {
			m, _, _ := manifestWith(t, frame)
			_, err := resolve(m, evr.ModeCombatPrivate, custom, server(version))
			if err == nil {
				t.Errorf("version %q: custom level in the manifest accepted", version)
				continue
			}
			if !strings.Contains(err.Error(), "server version") {
				t.Errorf("version %q: error %q does not name the server-version rule", version, err)
			}
		}
		m, _, _ := manifestWith(t, frame)
		if _, err := resolve(m, evr.ModeCombatPrivate, custom, nil); err == nil {
			t.Error("custom level accepted with no server")
		}
		// A registration that is not a nevr-runtime server carries no nevr-runtime version, whatever the string says.
		m, _, _ = manifestWith(t, frame)
		if _, err := resolve(m, evr.ModeCombatPrivate, custom, &GameServerPresence{NativeVersion: "34.4.631547.1"}); err == nil {
			t.Error("custom level accepted on a non-native server reporting a high version")
		}
		// An old server is refused without fetching the manifest.
		m, _, fetches := manifestWith(t, frame)
		if _, err := resolve(m, evr.ModeCombatPrivate, custom, server("6.19.0")); err == nil || *fetches != 0 {
			t.Errorf("old server: err=%v fetches=%d, want a refusal with no fetch", err, *fetches)
		}
	})

	t.Run("TestCustomLevelRefusedWhenManifestNeverFetched", func(t *testing.T) {
		m := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
		m.fetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("dial: no route") }
		_, err := resolve(m, evr.ModeCombatPrivate, custom, server("7.0.0"))
		if err == nil || !strings.Contains(err.Error(), "never fetched") {
			t.Fatalf("got %v, want a refusal saying the manifest was never fetched", err)
		}
	})
}

// A fetch that fails because the caller's context ended says nothing about the CDN, so it must not spend the
// 60 s window: the next lookup, with a live context, fetches.
func TestLevelManifest_CancelledContextDoesNotSpendWindow(t *testing.T) {
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, _, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	good := m.fetch
	m.fetch = func(ctx context.Context, url string) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			*fetches++
			return nil, err
		}
		return good(ctx, url)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, loaded := m.HasLevel(cancelled, levelTestLogger(), custom); loaded {
		t.Fatal("a cancelled fetch loaded a set")
	}
	if in, loaded := m.HasLevel(context.Background(), levelTestLogger(), custom); !in || !loaded {
		t.Fatalf("the lookup after a cancelled fetch: in=%v loaded=%v, want the manifest fetched now", in, loaded)
	}
}

func TestLevelManifest_FailedFetchKeepsLastGoodSet(t *testing.T) {
	ctx := context.Background()
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, clock, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	if in, loaded := m.HasLevel(ctx, levelTestLogger(), custom); !in || !loaded {
		t.Fatalf("first fetch: in=%v loaded=%v", in, loaded)
	}
	fail := true
	m.fetch = func(context.Context, string) ([]byte, error) {
		*fetches++
		if fail {
			return nil, errors.New("503 from CDN")
		}
		return manifestFrame(t, []evr.Symbol{evr.ToSymbol("mpl_replacement")}), nil
	}
	clock.t = clock.t.Add(61 * time.Second)
	before := *fetches
	if in, loaded := m.HasLevel(ctx, levelTestLogger(), custom); !in || !loaded {
		t.Errorf("after a failed refetch: in=%v loaded=%v, want the last good set kept", in, loaded)
	}
	if *fetches != before+1 {
		t.Errorf("a due refetch ran %d fetches, want 1", *fetches-before)
	}
	// A garbled frame is a failed fetch as well.
	m.fetch = func(context.Context, string) ([]byte, error) { *fetches++; return []byte("not zstd"), nil }
	clock.t = clock.t.Add(61 * time.Second)
	before = *fetches
	if in, _ := m.HasLevel(ctx, levelTestLogger(), custom); !in {
		t.Error("an undecodable frame replaced the last good set")
	}
	if *fetches != before+1 {
		t.Errorf("the undecodable frame case ran %d fetches, want 1", *fetches-before)
	}
	// A manifest that decodes to no levels is not trusted over a set that has them.
	m.fetch = func(context.Context, string) ([]byte, error) { *fetches++; return manifestFrame(t, nil), nil }
	clock.t = clock.t.Add(61 * time.Second)
	before = *fetches
	if in, _ := m.HasLevel(ctx, levelTestLogger(), custom); !in {
		t.Error("a manifest with no levels replaced the last good set")
	}
	if *fetches != before+1 {
		t.Errorf("the empty manifest case ran %d fetches, want 1", *fetches-before)
	}
	// A good fetch afterwards still replaces it.
	fail = false
	m.fetch = func(context.Context, string) ([]byte, error) {
		return manifestFrame(t, []evr.Symbol{evr.ToSymbol("mpl_replacement")}), nil
	}
	clock.t = clock.t.Add(61 * time.Second)
	if in, _ := m.HasLevel(ctx, levelTestLogger(), custom); in {
		t.Error("a good refetch did not replace the set")
	}
}

func TestLevelManifest_RefetchWindowAndFrameCache(t *testing.T) {
	ctx := context.Background()
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, clock, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	for range 5 {
		m.HasLevel(ctx, levelTestLogger(), custom)
	}
	if *fetches != 1 {
		t.Fatalf("5 lookups inside the window ran %d fetches, want 1", *fetches)
	}
	clock.t = clock.t.Add(59 * time.Second)
	m.HasLevel(ctx, levelTestLogger(), custom)
	if *fetches != 1 {
		t.Fatalf("a lookup at 59s ran a refetch")
	}
	clock.t = clock.t.Add(2 * time.Second)
	m.HasLevel(ctx, levelTestLogger(), custom)
	if *fetches != 2 {
		t.Fatalf("a lookup at 61s ran %d fetches in total, want 2", *fetches)
	}
	// The same frame is not decoded again: its sha256 is the cache key.
	m.mu.Lock()
	set := reflect.ValueOf(m.set).Pointer()
	m.mu.Unlock()
	clock.t = clock.t.Add(61 * time.Second)
	m.HasLevel(ctx, levelTestLogger(), custom)
	m.mu.Lock()
	again := reflect.ValueOf(m.set).Pointer()
	m.mu.Unlock()
	if *fetches != 3 || set != again {
		t.Errorf("an identical frame was decoded again (fetches=%d, same set=%v)", *fetches, set == again)
	}
}

func TestLevelManifest_ParseLevelRootsOnly(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	if xmas != evr.Symbol(0x502bb0dd84567391) {
		t.Fatalf("mpl_lobby_xmas hashes to %#x", uint64(xmas))
	}
	other := uint64(0x2dfe2e7610506f03)
	m, _, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{xmas}, other))
	ctx := context.Background()
	if in, _ := m.HasLevel(ctx, levelTestLogger(), xmas); !in {
		t.Error("mpl_lobby_xmas is not in the set")
	}
	if in, _ := m.HasLevel(ctx, levelTestLogger(), evr.Symbol(other)); in {
		t.Error("an entry of another type counted as a level")
	}
}

func TestNevrRuntimeVersionAtLeast(t *testing.T) {
	for version, want := range map[string]bool{
		"7.0.0": true, "v7.0.0": true, "7.0": true, "7.4.1-rc.1": true, "7.0.0+abc": true, "9.1.0": true,
		"v7.0.0-12-g09a0ed6-dirty (09a0ed6 Release signed-release)": true,
		"6.99.9": false, "": false, "7": false, "v7": false, "7.x.1": false, "07.0.0": false, "x7.0.0": false, "7.0abc": false,
	} {
		if got := nevrRuntimeVersionAtLeast(version, 7, 0); got != want {
			t.Errorf("nevrRuntimeVersionAtLeast(%q, 7, 0) = %v, want %v", version, got, want)
		}
	}
}
