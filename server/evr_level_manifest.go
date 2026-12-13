package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	// levelManifestRefetchInterval is how often the background refresh asks the CDN for the manifest.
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
	HasLevel(level evr.Symbol) (in, loaded bool)
}

// customLevelManifest is the process-wide manifest the session path consults.
var customLevelManifest levelManifestSource = NewLevelManifest(func() string { return ServiceSettings().LevelManifestURL })

// levelManifestSnapshot is one fetched manifest: its level set, the URL it came from and that response's
// ETag. A snapshot is never changed; a refresh replaces it.
type levelManifestSnapshot struct {
	levels map[evr.Symbol]struct{}
	url    string
	etag   string
}

// LevelManifest is the set of level names in the nevr CDN manifest. A background refresh (Start) fetches it
// every levelManifestRefetchInterval, and Refresh fetches it on demand; each replaces the snapshot. A lookup
// reads the snapshot and never waits on the CDN. A failed fetch keeps the last good snapshot.
type LevelManifest struct {
	url func() string
	// fetch GETs url, sending etag as If-None-Match when it is not empty. A 304 is a nil frame and a nil error.
	fetch func(ctx context.Context, url, etag string) (frame []byte, newETag string, err error)

	current atomic.Pointer[levelManifestSnapshot]

	cancel context.CancelFunc
	done   chan struct{}
}

// NewLevelManifest returns a manifest that reads url() on every fetch; an empty URL means
// DefaultLevelManifestURL. It holds nothing until Start or Refresh fetches.
func NewLevelManifest(url func() string) *LevelManifest {
	return &LevelManifest{url: url, fetch: fetchLevelManifestFrame}
}

// HasLevel implements levelManifestSource.
func (m *LevelManifest) HasLevel(level evr.Symbol) (in, loaded bool) {
	snap := m.current.Load()
	if snap == nil {
		return false, false
	}
	_, in = snap.levels[level]
	return in, true
}

// Levels is the level set as last fetched: empty when none was ever fetched.
func (m *LevelManifest) Levels() []evr.Symbol {
	snap := m.current.Load()
	if snap == nil {
		return nil
	}
	out := make([]evr.Symbol, 0, len(snap.levels))
	for level := range snap.levels {
		out = append(out, level)
	}
	return out
}

// Start refreshes now and then every levelManifestRefetchInterval in the background, until ctx is done or
// Stop is called. It does not wait for a fetch.
func (m *LevelManifest) Start(ctx context.Context, logger runtime.Logger) {
	runCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.done = make(chan struct{})
	go func() {
		defer close(m.done)
		ticker := time.NewTicker(levelManifestRefetchInterval)
		defer ticker.Stop()
		for {
			_, _ = m.Refresh(runCtx, logger) // failure is logged inside Refresh
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// Stop ends the background refresh and waits for it.
func (m *LevelManifest) Stop() {
	if m == nil || m.cancel == nil {
		return
	}
	m.cancel()
	<-m.done
}

// Refresh fetches the manifest now, conditionally on the last response's ETag, and returns the number of
// levels held afterwards. A 304 keeps the snapshot; a 200 replaces it. A failed or rejected fetch keeps the
// last good snapshot and is logged.
func (m *LevelManifest) Refresh(ctx context.Context, logger runtime.Logger) (int, error) {
	url := m.url()
	if url == "" {
		url = DefaultLevelManifestURL
	}
	prev := m.current.Load()
	etag := ""
	if prev != nil && prev.url == url {
		etag = prev.etag
	}
	frame, newETag, err := m.fetch(ctx, url, etag)
	if err != nil {
		LogWarn(logger, "Level manifest refresh failed: fetch failed", zap.String("url", url), zap.Int("levels_kept", heldLevels(prev)), zap.Error(err))
		return heldLevels(prev), err
	}
	if frame == nil {
		return heldLevels(prev), nil
	}
	set, err := parseLevelManifest(frame)
	if err != nil {
		LogWarn(logger, "Level manifest refresh failed: manifest rejected", zap.String("url", url), zap.Int("levels_kept", heldLevels(prev)), zap.Error(err))
		return heldLevels(prev), err
	}
	m.current.Store(&levelManifestSnapshot{levels: set, url: url, etag: newETag})
	LogInfo(logger, "Level manifest loaded", zap.String("url", url), zap.String("etag", newETag), zap.Int("levels", len(set)))
	return len(set), nil
}

func heldLevels(snap *levelManifestSnapshot) int {
	if snap == nil {
		return 0
	}
	return len(snap.levels)
}

// LevelManifestRefreshRPC refetches the CDN level manifest now, for when a new one is published, instead of
// waiting for the background refresh.
func LevelManifestRefreshRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	m, ok := customLevelManifest.(*LevelManifest)
	if !ok {
		return "", runtime.NewError("no level manifest to refresh", 13)
	}
	levels, err := m.Refresh(ctx, logger)
	if err != nil {
		return "", runtime.NewError(fmt.Sprintf("level manifest refresh failed: %v", err), 14)
	}
	out, err := json.Marshal(map[string]any{"levels": levels})
	if err != nil {
		return "", runtime.NewError(err.Error(), 13)
	}
	return string(out), nil
}

// fetchLevelManifestFrame GETs the manifest frame, sending etag as If-None-Match when it is not empty. A 304
// is a nil frame and a nil error.
func fetchLevelManifestFrame(ctx context.Context, url, etag string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, levelManifestFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil, etag, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("manifest fetch: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, levelManifestMaxFrameBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > levelManifestMaxFrameBytes {
		return nil, "", fmt.Errorf("manifest fetch: frame exceeds %d bytes", levelManifestMaxFrameBytes)
	}
	return body, resp.Header.Get("ETag"), nil
}

// levelManifestDecoder is the one zstd decoder every parse shares; DecodeAll is safe to call concurrently.
var levelManifestDecoder = sync.OnceValues(func() (*zstd.Decoder, error) {
	return zstd.NewReader(nil, zstd.WithDecoderMaxMemory(levelManifestMaxDecodedBytes))
})

// parseLevelManifest decodes a manifest frame and returns the name of every level-root entry in any label.
// A manifest with no level at all is an error: it is a malformed document far more often than an empty channel.
func parseLevelManifest(frame []byte) (map[evr.Symbol]struct{}, error) {
	dec, err := levelManifestDecoder()
	if err != nil {
		return nil, err
	}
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
