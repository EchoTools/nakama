package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
)

const (
	// DefaultLevelManifestURL is the alpha channel of the nevr CDN: a zstd-compressed JSON document. It is
	// used when ServiceSettingsData.LevelManifestURL is empty.
	DefaultLevelManifestURL = "https://cargo.echo.taxi/v2/channels/alpha/manifest.json.zst"

	// levelManifestRefetchInterval is the least time between two fetch attempts, successful or not.
	levelManifestRefetchInterval = 60 * time.Second
	levelManifestFetchTimeout    = 10 * time.Second
	// levelManifestMaxFrameBytes and levelManifestMaxDecodedBytes bound a hostile or broken CDN response.
	// The alpha frame is ~250 KiB and decodes to ~2.3 MiB.
	levelManifestMaxFrameBytes   = 16 << 20
	levelManifestMaxDecodedBytes = 64 << 20

	// levelRootType is the manifest entry type of a level root. The name of such an entry is a level symbol.
	levelRootType uint64 = 0xe8e38d7781a338a6
)

// levelManifestSource answers whether a level is in the CDN manifest.
type levelManifestSource interface {
	// HasLevel reports whether level is in the manifest, and loaded=false when no manifest was ever fetched.
	HasLevel(ctx context.Context, logger runtime.Logger, level evr.Symbol) (in, loaded bool)
}

// customLevelManifest is the process-wide manifest the session path consults.
var customLevelManifest levelManifestSource = NewLevelManifest(func() string { return ServiceSettings().LevelManifestURL })

// LevelManifest is the set of level names in the nevr CDN manifest. It is fetched lazily by the first
// lookup, refetched no more than once per levelManifestRefetchInterval, and cached by the sha256 of the
// manifest frame. A failed fetch keeps the last good set.
type LevelManifest struct {
	url   func() string
	fetch func(ctx context.Context, url string) ([]byte, error)
	now   func() time.Time

	fetchMu sync.Mutex // serialises fetches so concurrent lookups share one

	mu        sync.Mutex // guards the fields below
	set       map[evr.Symbol]struct{}
	frameSHA  string
	nextFetch time.Time
}

// NewLevelManifest returns a manifest that reads url() on every fetch; an empty URL means
// DefaultLevelManifestURL.
func NewLevelManifest(url func() string) *LevelManifest {
	return &LevelManifest{url: url, fetch: newLevelManifestFetcher(), now: time.Now}
}

// HasLevel implements levelManifestSource.
func (m *LevelManifest) HasLevel(ctx context.Context, logger runtime.Logger, level evr.Symbol) (in, loaded bool) {
	m.refreshIfDue(ctx, logger)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.set == nil {
		return false, false
	}
	_, in = m.set[level]
	return in, true
}

// Levels is the level set as last fetched, without fetching: empty when none was ever fetched.
func (m *LevelManifest) Levels() []evr.Symbol {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]evr.Symbol, 0, len(m.set))
	for level := range m.set {
		out = append(out, level)
	}
	return out
}

func (m *LevelManifest) refreshIfDue(ctx context.Context, logger runtime.Logger) {
	m.fetchMu.Lock()
	defer m.fetchMu.Unlock()

	m.mu.Lock()
	if m.now().Before(m.nextFetch) {
		m.mu.Unlock()
		return
	}
	m.nextFetch = m.now().Add(levelManifestRefetchInterval)
	m.mu.Unlock()

	url := m.url()
	if url == "" {
		url = DefaultLevelManifestURL
	}
	frame, err := m.fetch(ctx, url)
	if err != nil {
		if ctx.Err() != nil {
			// The caller's context ended; that says nothing about the CDN, so the window is not spent.
			m.mu.Lock()
			m.nextFetch = time.Time{}
			m.mu.Unlock()
		}
		m.logRefreshFailure(logger, url, "fetch failed", err)
		return
	}
	sum := sha256.Sum256(frame)
	frameSHA := hex.EncodeToString(sum[:])

	m.mu.Lock()
	unchanged := m.set != nil && m.frameSHA == frameSHA
	m.mu.Unlock()
	if unchanged {
		return
	}

	set, err := parseLevelManifest(frame)
	if err != nil {
		m.logRefreshFailure(logger, url, "manifest rejected", err)
		return
	}
	m.mu.Lock()
	m.set, m.frameSHA = set, frameSHA
	m.mu.Unlock()
	LogInfo(logger, "Level manifest loaded", zap.String("url", url), zap.String("frame_sha256", frameSHA), zap.Int("levels", len(set)))
}

// Refresh fetches the manifest now, whatever is left of the refetch window, and reports the level set it
// holds afterwards. A failed fetch keeps the last good set, as a timed refresh does.
func (m *LevelManifest) Refresh(ctx context.Context, logger runtime.Logger) (levels int, frameSHA string) {
	m.mu.Lock()
	m.nextFetch = time.Time{}
	m.mu.Unlock()
	m.refreshIfDue(ctx, logger)
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.set), m.frameSHA
}

// LevelManifestRefreshRPC refetches the CDN level manifest now, for when a new one is published, instead of
// waiting out the refetch window.
func LevelManifestRefreshRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	m, ok := customLevelManifest.(*LevelManifest)
	if !ok {
		return "", runtime.NewError("no level manifest to refresh", 13)
	}
	levels, frameSHA := m.Refresh(ctx, logger)
	out, err := json.Marshal(map[string]any{"levels": levels, "frame_sha256": frameSHA})
	if err != nil {
		return "", runtime.NewError(err.Error(), 13)
	}
	return string(out), nil
}

func (m *LevelManifest) logRefreshFailure(logger runtime.Logger, url, msg string, err error) {
	m.mu.Lock()
	kept := len(m.set)
	m.mu.Unlock()
	// The last good set (if any) stays in force; with none, custom levels are refused.
	LogWarn(logger, "Level manifest refresh failed: "+msg, zap.String("url", url), zap.Int("levels_kept", kept), zap.Error(err))
}

// newLevelManifestFetcher returns a fetch that sends the last frame's ETag as If-None-Match. On a 304 it
// returns the frame it already holds, so an unchanged manifest is not downloaded again.
func newLevelManifestFetcher() func(ctx context.Context, url string) ([]byte, error) {
	var (
		mu      sync.Mutex
		lastURL string
		etag    string
		frame   []byte
	)
	return func(ctx context.Context, url string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, levelManifestFetchTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		if url == lastURL && etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		mu.Unlock()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotModified {
			mu.Lock()
			defer mu.Unlock()
			if url != lastURL || frame == nil {
				return nil, fmt.Errorf("manifest fetch: 304 with no frame held for %s", url)
			}
			return frame, nil
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("manifest fetch: status %d", resp.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, levelManifestMaxFrameBytes+1))
		if err != nil {
			return nil, err
		}
		if len(body) > levelManifestMaxFrameBytes {
			return nil, fmt.Errorf("manifest fetch: frame exceeds %d bytes", levelManifestMaxFrameBytes)
		}
		mu.Lock()
		lastURL, etag, frame = url, resp.Header.Get("ETag"), body
		mu.Unlock()
		return body, nil
	}
}

// parseLevelManifest decodes a manifest frame and returns the name of every level-root entry in any label.
// A manifest with no level at all is an error: it is a malformed document far more often than an empty channel.
func parseLevelManifest(frame []byte) (map[evr.Symbol]struct{}, error) {
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(levelManifestMaxDecodedBytes))
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	raw, err := dec.DecodeAll(frame, nil)
	if err != nil {
		return nil, fmt.Errorf("decode manifest frame: %w", err)
	}
	var doc struct {
		Labels map[string]struct {
			Entries []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"entries"`
		} `json:"labels"`
	}
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode manifest json: %w", err)
	}
	set := make(map[evr.Symbol]struct{})
	for _, label := range doc.Labels {
		for _, e := range label.Entries {
			typ, ok := parseManifestHex(e.Type)
			if !ok || typ != levelRootType {
				continue
			}
			name, ok := parseManifestHex(e.Name)
			if !ok {
				continue
			}
			set[evr.Symbol(name)] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil, errors.New("manifest has no level entries")
	}
	return set, nil
}

// parseManifestHex parses a "0x" + 16 hex digit manifest identifier.
func parseManifestHex(s string) (uint64, bool) {
	rest, ok := strings.CutPrefix(s, "0x")
	if !ok || len(rest) != 16 {
		return 0, false
	}
	v, err := strconv.ParseUint(rest, 16, 64)
	return v, err == nil
}
