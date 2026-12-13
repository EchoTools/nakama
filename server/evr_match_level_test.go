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
	frame := manifestFrame(t, []evr.Symbol{custom, evr.ToSymbol("mpl_other_level"), evr.LevelSocialXMAS}, uint64(notListed))
	resolve := func(m levelManifestSource, mode, level evr.Symbol) (evr.Symbol, error) {
		return resolveSessionLevel(ctx, levelTestLogger(), m, mode, level)
	}

	t.Run("TestShippedLevelPassesAsBefore", func(t *testing.T) {
		m, _, fetches := manifestWith(t, frame)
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
		m, _, _ := manifestWith(t, frame)
		if _, err := resolve(m, evr.ToSymbol("not_a_mode"), custom); err == nil {
			t.Fatal("unknown mode accepted")
		}
	})

	t.Run("TestUnsetLevelStillBecomesShippedLevel", func(t *testing.T) {
		m, _, fetches := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeSocialPrivate, evr.LevelUnspecified)
		if err != nil || got != evr.LevelSocial {
			t.Fatalf("got (%v, %v), want (%v, nil)", got, err, evr.LevelSocial)
		}
		if *fetches != 0 {
			t.Errorf("an unset level fetched the manifest %d times", *fetches)
		}
	})

	t.Run("TestCustomLevelInManifestPasses", func(t *testing.T) {
		m, _, _ := manifestWith(t, frame)
		got, err := resolve(m, evr.ModeCombatPrivate, custom)
		if err != nil || got != custom {
			t.Errorf("got (%v, %v), want (%v, nil)", got, err, custom)
		}
	})

	t.Run("TestCustomLevelNotInManifestRefused", func(t *testing.T) {
		m, _, _ := manifestWith(t, frame)
		_, err := resolve(m, evr.ModeCombatPrivate, notListed)
		if err == nil {
			t.Fatal("level absent from the manifest accepted")
		}
		if !strings.Contains(err.Error(), "not in manifest") {
			t.Errorf("error %q does not name the manifest rule", err)
		}
	})

	t.Run("TestCustomLevelRefusedWhenManifestNeverFetched", func(t *testing.T) {
		m := NewLevelManifest(func() string { return "https://manifest.invalid/m.zst" })
		m.fetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("dial: no route") }
		_, err := resolve(m, evr.ModeCombatPrivate, custom)
		if err == nil || !strings.Contains(err.Error(), "never fetched") {
			t.Fatalf("got %v, want a refusal saying the manifest was never fetched", err)
		}
	})

	// mpl_lobby_xmas is in the social modes' lists, and being there does not exempt it from the manifest:
	// it is a CDN level all the same.
	t.Run("TestXmasIsASocialCDNLevel", func(t *testing.T) {
		m, _, fetches := manifestWith(t, frame)
		for _, mode := range []evr.Symbol{evr.ModeSocialPublic, evr.ModeSocialPrivate, evr.ModeSocialNPE} {
			got, err := resolve(m, mode, evr.LevelSocialXMAS)
			if err != nil || got != evr.LevelSocialXMAS {
				t.Errorf("%v: got (%v, %v), want (%v, nil)", mode, got, err, evr.LevelSocialXMAS)
			}
		}
		if *fetches == 0 {
			t.Error("mpl_lobby_xmas passed without the manifest being consulted")
		}
		if _, err := resolve(m, evr.ModeArenaPrivate, evr.LevelSocialXMAS); err == nil {
			t.Error("mpl_lobby_xmas accepted for arena")
		}
		absent, _, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
		if _, err := resolve(absent, evr.ModeSocialPrivate, evr.LevelSocialXMAS); err == nil {
			t.Error("mpl_lobby_xmas accepted while the manifest does not list it")
		}
	})
}

// A social request with no level always gets mpl_lobby_b2, never mpl_lobby_xmas, and an unset level of any
// mode becomes a stock level.
func TestResolveSessionLevel_UnsetNeverBecomesACDNLevel(t *testing.T) {
	ctx := context.Background()
	m, _, _ := manifestWith(t, manifestFrame(t, []evr.Symbol{evr.LevelSocialXMAS}))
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
	window := levelManifestRefetchInterval
	clock.t = clock.t.Add(window - time.Second)
	m.HasLevel(ctx, levelTestLogger(), custom)
	if *fetches != 1 {
		t.Fatalf("a lookup a second before the window ends ran a refetch")
	}
	clock.t = clock.t.Add(2 * time.Second)
	m.HasLevel(ctx, levelTestLogger(), custom)
	if *fetches != 2 {
		t.Fatalf("a lookup a second after the window ran %d fetches in total, want 2", *fetches)
	}
	// The same frame is not decoded again: its sha256 is the cache key.
	m.mu.Lock()
	set := reflect.ValueOf(m.set).Pointer()
	m.mu.Unlock()
	clock.t = clock.t.Add(window + time.Second)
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

// An unchanged manifest is not downloaded again: the second fetch sends the ETag and the CDN answers 304,
// and the fetch returns the frame it already holds. Another URL does not get the first one's ETag.
func TestLevelManifestFetch_SendsTheETagAndReusesTheFrameOn304(t *testing.T) {
	var full, notModified int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") == `"v1"` {
			notModified++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		full++
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte("frame"))
	}))
	defer srv.Close()

	fetch := newLevelManifestFetcher()
	for i := range 2 {
		frame, err := fetch(context.Background(), srv.URL+"/a")
		if err != nil || string(frame) != "frame" {
			t.Fatalf("fetch %d: frame=%q err=%v", i+1, frame, err)
		}
	}
	if full != 1 || notModified != 1 {
		t.Fatalf("two fetches of one URL: %d full, %d not-modified; want 1 and 1", full, notModified)
	}
	if _, err := fetch(context.Background(), srv.URL+"/b"); err != nil {
		t.Fatalf("other URL: %v", err)
	}
	if full != 2 {
		t.Fatalf("another URL sent the first one's ETag: %d full fetches, want 2", full)
	}
}

// A refresh fetches now, inside the refetch window, and reports what it holds.
func TestLevelManifest_RefreshFetchesInsideTheWindow(t *testing.T) {
	custom := evr.ToSymbol("mpl_combat_custom_host_level")
	m, _, fetches := manifestWith(t, manifestFrame(t, []evr.Symbol{custom}))
	m.HasLevel(context.Background(), levelTestLogger(), custom)
	levels, sha := m.Refresh(context.Background(), levelTestLogger())
	if *fetches != 2 {
		t.Fatalf("a refresh inside the window ran %d fetches in total, want 2", *fetches)
	}
	if levels != 1 || sha == "" {
		t.Errorf("refresh reported levels=%d sha=%q, want 1 and the frame's sha256", levels, sha)
	}
}
