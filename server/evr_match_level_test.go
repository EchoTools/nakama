package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
	"net/http"
	"net/http/httptest"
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

// manifestWith is a LevelManifest that has fetched frame once; its fetch serves frame with ETag "e1", answers
// 304 to "e1", and counts fetches from here on (the count starts at 0).
func manifestWith(t testing.TB, frame []byte) (*LevelManifest, *int) {
	t.Helper()
	fetches := 0
	m := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
	m.fetch = func(_ context.Context, _ string, etag string) ([]byte, string, error) {
		fetches++
		if etag == "e1" {
			return nil, etag, nil
		}
		return frame, "e1", nil
	}
	if _, err := m.Refresh(context.Background(), levelTestLogger()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	fetches = 0
	return m, &fetches
}

func levelTestLogger() runtime.Logger { return NewRuntimeGoLogger(zap.NewNop()) }

func TestResolveSessionLevel_CustomLevelGate(t *testing.T) {
	ctx := context.Background()
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	notListed := evr.ToSymbol("mpl_combat_not_in_manifest")
	frame := manifestFrame(t, []evr.Symbol{custom, evr.ToSymbol("mpl_other_level"), evr.LevelSocialXMAS}, uint64(notListed))
	resolve := func(m levelManifestSource, mode, level evr.Symbol) (evr.Symbol, error) {
		return resolveSessionLevel(ctx, levelTestLogger(), m, mode, level)
	}

	t.Run("TestShippedLevelPassesAsBefore", func(t *testing.T) {
		m, fetches := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeCombatPrivate, evr.LevelGauss)
		if err != nil || got != evr.LevelGauss {
			t.Errorf("got (%v, %v), want (%v, nil)", got, err, evr.LevelGauss)
		}
		if _, err := resolve(m, evr.ModeArenaPrivate, evr.LevelFission); err == nil {
			t.Error("shipped combat level accepted for arena")
		}
		if *fetches != 0 {
			t.Errorf("a shipped level fetched the manifest %d times", *fetches)
		}
	})

	t.Run("TestUnknownModeStillRefused", func(t *testing.T) {
		m, _ := manifestWith(t, frame)
		if _, err := resolve(m, evr.ToSymbol("not_a_mode"), custom); err == nil {
			t.Fatal("unknown mode accepted")
		}
	})

	t.Run("TestUnsetLevelStillBecomesShippedLevel", func(t *testing.T) {
		m, fetches := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeSocialPrivate, evr.LevelUnspecified)
		if err != nil || got != evr.LevelSocial {
			t.Fatalf("got (%v, %v), want (%v, nil)", got, err, evr.LevelSocial)
		}
		if *fetches != 0 {
			t.Errorf("an unset level fetched the manifest %d times", *fetches)
		}
	})

	t.Run("TestCustomLevelInManifestPasses", func(t *testing.T) {
		m, _ := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeCombatPrivate, custom)
		if err != nil || got != custom {
			t.Errorf("got (%v, %v), want (%v, nil)", got, err, custom)
		}
	})

	t.Run("TestCustomLevelNotInManifestRefused", func(t *testing.T) {
		m, _ := manifestWith(t, frame)
		_, err := resolve(m, evr.ModeCombatPrivate, notListed)
		if err == nil {
			t.Fatal("level absent from the manifest accepted")
		}
		if !strings.Contains(err.Error(), "not in manifest") {
			t.Errorf("error %q does not name the manifest rule", err)
		}
	})

	t.Run("TestCustomLevelFallsBackToTheModeDefaultWhenManifestNeverFetched", func(t *testing.T) {
		m := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
		for mode, want := range map[evr.Symbol]func(evr.Symbol) bool{
			evr.ModeCombatPrivate: evr.IsStockLevel,
			evr.ModeSocialPrivate: func(l evr.Symbol) bool { return l == evr.LevelSocial },
		} {
			got, err := resolve(m, mode, evr.LevelSocialXMAS)
			if mode == evr.ModeCombatPrivate {
				got, err = resolve(m, mode, custom)
			}
			if err != nil || !want(got) {
				t.Errorf("%v: got (%v, %v), want the mode's default and no error", mode, got, err)
			}
		}
	})

	// mpl_lobby_xmas is in the social modes' lists, and being there does not exempt it from the manifest:
	// it is a CDN level all the same.
	t.Run("TestXmasIsASocialCDNLevel", func(t *testing.T) {
		m, fetches := manifestWith(t, frame)
		for _, mode := range []evr.Symbol{evr.ModeSocialPublic, evr.ModeSocialPrivate, evr.ModeSocialNPE} {
			got, err := resolve(m, mode, evr.LevelSocialXMAS)
			if err != nil || got != evr.LevelSocialXMAS {
				t.Errorf("%v: got (%v, %v), want (%v, nil)", mode, got, err, evr.LevelSocialXMAS)
			}
		}
		if *fetches != 0 {
			t.Errorf("lookups fetched the manifest %d times; only a refresh fetches", *fetches)
		}
		if _, err := resolve(m, evr.ModeArenaPrivate, evr.LevelSocialXMAS); err == nil {
			t.Error("mpl_lobby_xmas accepted for arena")
		}
		absent, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
		if _, err := resolve(absent, evr.ModeSocialPrivate, evr.LevelSocialXMAS); err == nil {
			t.Error("mpl_lobby_xmas accepted while the manifest does not list it")
		}
	})
}

// A social request with no level always gets mpl_lobby_b2, never mpl_lobby_xmas, and an unset level of any
// mode becomes a stock level.
func TestResolveSessionLevel_UnsetNeverBecomesACDNLevel(t *testing.T) {
	ctx := context.Background()
	m, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{evr.LevelSocialXMAS}))
	for _, mode := range []evr.Symbol{evr.ModeSocialPublic, evr.ModeSocialPrivate, evr.ModeSocialNPE} {
		for _, unset := range []evr.Symbol{evr.LevelUnspecified, evr.LevelUnloaded} {
			for range 200 {
				got, err := resolveSessionLevel(ctx, levelTestLogger(), m, mode, unset)
				if err != nil || got != evr.LevelSocial {
					t.Fatalf("%v with level %v: got (%v, %v), want (mpl_lobby_b2, nil)", mode, unset, got, err)
				}
			}
		}
	}
	for mode := range evr.LevelsByMode {
		for range 50 {
			got, err := resolveSessionLevel(ctx, levelTestLogger(), m, mode, evr.LevelUnspecified)
			if err != nil || !evr.IsStockLevel(got) {
				t.Fatalf("%v unset: got (%v, %v), want a stock level", mode, got, err)
			}
		}
	}
}

// The hash is a literal so a change to ToSymbol or to the level name fails here; the lookup entry
// makes the symbol print (and marshal) as its name rather than as hex.
func TestLevelSymbol_MplLobbyXmas(t *testing.T) {
	const want = evr.Symbol(0x502bb0dd84567391)
	if got := evr.ToSymbol("mpl_lobby_xmas"); got != want {
		t.Fatalf("ToSymbol(%q) = %#x, want %#x", "mpl_lobby_xmas", uint64(got), uint64(want))
	}
	if got := want.Token().String(); got != "mpl_lobby_xmas" {
		t.Fatalf("Symbol(%#x).Token() = %q, want %q", uint64(want), got, "mpl_lobby_xmas")
	}
}

func TestLevelManifest_ParseLevelRootsOnly(t *testing.T) {
	xmas := evr.ToSymbol("mpl_lobby_xmas")
	if xmas != evr.Symbol(0x502bb0dd84567391) {
		t.Fatalf("mpl_lobby_xmas hashes to %#x", uint64(xmas))
	}
	other := uint64(0x2dfe2e7610506f03)
	m, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{xmas}, other))
	if in, _ := m.HasLevel(xmas); !in {
		t.Error("mpl_lobby_xmas is not in the set")
	}
	if in, _ := m.HasLevel(evr.Symbol(other)); in {
		t.Error("an entry of another type counted as a level")
	}
}

// A level lookup never calls the CDN: it reads the last snapshot.
func TestLevelManifest_LookupsNeverFetch(t *testing.T) {
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	for range 1000 {
		if in, loaded := m.HasLevel(custom); !in || !loaded {
			t.Fatalf("HasLevel = (%v, %v), want (true, true)", in, loaded)
		}
	}
	if *fetches != 0 {
		t.Errorf("1000 lookups ran %d fetches, want 0", *fetches)
	}
}

// A refresh sends the last ETag; a 304 keeps the snapshot as it is, and a new frame replaces it.
func TestLevelManifest_RefreshKeepsOn304AndReplacesOnNewFrame(t *testing.T) {
	old, renamed := evr.ToSymbol("mpl_old_level"), evr.ToSymbol("mpl_new_level")
	m, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{old}))
	before := m.current.Load()
	if _, err := m.Refresh(context.Background(), levelTestLogger()); err != nil || *fetches != 1 {
		t.Fatalf("refresh: err=%v fetches=%d", err, *fetches)
	}
	if m.current.Load() != before {
		t.Error("a 304 replaced the snapshot")
	}
	m.fetch = func(context.Context, string, string) ([]byte, string, error) {
		return manifestFrame(t, []evr.Symbol{renamed}), "e2", nil
	}
	if n, err := m.Refresh(context.Background(), levelTestLogger()); err != nil || n != 1 {
		t.Fatalf("refresh with a new frame: n=%d err=%v", n, err)
	}
	if in, _ := m.HasLevel(renamed); !in {
		t.Error("the new frame's level is not held")
	}
	if in, _ := m.HasLevel(old); in {
		t.Error("the old frame's level is still held")
	}
}

// A failed or rejected refresh keeps the last good snapshot and reports the error.
func TestLevelManifest_FailedRefreshKeepsLastGoodSet(t *testing.T) {
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	for name, fetch := range map[string]func(context.Context, string, string) ([]byte, string, error){
		"fetch error": func(context.Context, string, string) ([]byte, string, error) {
			return nil, "", errors.New("dial: no route")
		},
		"rejected frame": func(context.Context, string, string) ([]byte, string, error) { return []byte("not zstd"), "e9", nil },
	} {
		m.fetch = fetch
		if _, err := m.Refresh(context.Background(), levelTestLogger()); err == nil {
			t.Errorf("%s: refresh reported no error", name)
		}
		if in, loaded := m.HasLevel(custom); !in || !loaded {
			t.Errorf("%s: last good set lost: in=%v loaded=%v", name, in, loaded)
		}
	}
}

// The fetch sends If-None-Match and reads a 304 as a nil frame with the same ETag.
func TestFetchLevelManifestFrame_ConditionalOnTheETag(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte("frame"))
	}))
	defer srv.Close()
	frame, etag, err := fetchLevelManifestFrame(context.Background(), srv.URL, "")
	if err != nil || string(frame) != "frame" || etag != `"v1"` {
		t.Fatalf("first fetch: frame=%q etag=%q err=%v", frame, etag, err)
	}
	frame, etag, err = fetchLevelManifestFrame(context.Background(), srv.URL, etag)
	if err != nil || frame != nil || etag != `"v1"` {
		t.Fatalf("conditional fetch: frame=%q etag=%q err=%v, want a 304 (nil frame)", frame, etag, err)
	}
}

// Lookups run while refreshes replace the snapshot; with -race this checks the pointer swap is the only sync.
func TestLevelManifest_LookupsDuringRefresh(t *testing.T) {
	a, b := evr.ToSymbol("mpl_level_a"), evr.ToSymbol("mpl_level_b")
	m, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{a}))
	frames := [][]byte{manifestFrame(t, []evr.Symbol{a}), manifestFrame(t, []evr.Symbol{b})}
	n := 0
	m.fetch = func(context.Context, string, string) ([]byte, string, error) {
		n++
		return frames[n%2], fmt.Sprintf("e%d", n), nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 50 {
			_, _ = m.Refresh(context.Background(), levelTestLogger())
		}
	}()
	for range 5000 {
		inA, _ := m.HasLevel(a)
		inB, _ := m.HasLevel(b)
		_ = inA || inB
	}
	<-done
}
