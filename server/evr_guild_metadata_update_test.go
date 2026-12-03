package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"go.uber.org/atomic"
)

// memGroupsTable is the groups table as guildMetadataUpdate sees it through the
// load and save seams: one metadata document per guild, guarded by its own
// mutex, the way a database serializes single statements and nothing more.
// loadDelay widens the gap between a load and the save that follows it, so two
// writers that are not serialized by the caller overlap every time.
type memGroupsTable struct {
	mu        sync.Mutex
	docs      map[string]string
	loadDelay time.Duration
	saves     int
}

func newMemGroupsTable(t *testing.T, groupID, stored string) *memGroupsTable {
	t.Helper()
	tbl := &memGroupsTable{docs: map[string]string{groupID: stored}}
	prevLoad, prevSave := loadGroupMetadata, saveGroupMetadata
	t.Cleanup(func() { loadGroupMetadata, saveGroupMetadata = prevLoad, prevSave })
	loadGroupMetadata = func(_ context.Context, _ runtime.NakamaModule, id string) (*GroupMetadata, error) {
		tbl.mu.Lock()
		doc, ok := tbl.docs[id]
		tbl.mu.Unlock()
		if !ok {
			return nil, errors.New("guild not found")
		}
		md := &GroupMetadata{}
		if err := json.Unmarshal([]byte(doc), md); err != nil {
			return nil, err
		}
		time.Sleep(tbl.loadDelay)
		return md, nil
	}
	saveGroupMetadata = func(_ context.Context, _ runtime.NakamaModule, id string, md *GroupMetadata) error {
		b, err := json.Marshal(md)
		if err != nil {
			return err
		}
		tbl.mu.Lock()
		tbl.docs[id] = string(b)
		tbl.saves++
		tbl.mu.Unlock()
		return nil
	}
	return tbl
}

func (tbl *memGroupsTable) metadata(t *testing.T, id string) *GroupMetadata {
	t.Helper()
	tbl.mu.Lock()
	defer tbl.mu.Unlock()
	md := &GroupMetadata{}
	if err := json.Unmarshal([]byte(tbl.docs[id]), md); err != nil {
		t.Fatal(err)
	}
	return md
}

// NK-T5. Twenty writers, each changing a different key of one guild's metadata,
// all land. Without the per-guild lock each loads the same stored value, so the
// last save wins and most keys are lost.
//
// The goroutines wait on one barrier so they really overlap (AGENTS.md defect
// class 2). This test was run once with the lock removed and failed with
// "lost update"; see the PR body.
func TestGuildMetadataUpdate_ConcurrentWritersAllLand(t *testing.T) {
	const gid = "11111111-1111-1111-1111-111111111111"
	tbl := newMemGroupsTable(t, gid, `{"guild_id":"222","owner_id":"owner-uid"}`)
	tbl.loadDelay = 2 * time.Millisecond

	const writers = 20
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(writers)
	done.Add(writers)
	errs := make(chan error, writers)
	for i := range writers {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			_, err := guildMetadataUpdate(context.Background(), nil, gid, func(md *GroupMetadata) error {
				if md.MatchmakingChannelIDs == nil {
					md.MatchmakingChannelIDs = map[string]string{}
				}
				md.MatchmakingChannelIDs[fmt.Sprintf("k%02d", i)] = "v"
				return nil
			})
			if err != nil {
				errs <- err
			}
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("writer failed: %v", err)
	}

	got := tbl.metadata(t, gid)
	if len(got.MatchmakingChannelIDs) != writers {
		t.Fatalf("lost update: %d of %d keys landed: %v", len(got.MatchmakingChannelIDs), writers, got.MatchmakingChannelIDs)
	}
	if got.GuildID != "222" || got.OwnerID != "owner-uid" {
		t.Fatalf("unrelated keys changed: guild_id=%q owner_id=%q", got.GuildID, got.OwnerID)
	}
}

// A refused change writes nothing, and the stored value is what apply saw.
func TestGuildMetadataUpdate_RefusalWritesNothing(t *testing.T) {
	const gid = "11111111-1111-1111-1111-111111111111"
	tbl := newMemGroupsTable(t, gid, `{"guild_id":"222","block_vpn_users":true}`)

	var seen bool
	_, err := guildMetadataUpdate(context.Background(), nil, gid, func(md *GroupMetadata) error {
		seen = md.BlockVPNUsers
		md.BlockVPNUsers = false
		return errors.New("refused")
	})
	if err == nil || err.Error() != "refused" {
		t.Fatalf("err = %v, want the apply error unchanged", err)
	}
	if !seen {
		t.Fatalf("apply did not see the stored value")
	}
	if tbl.saves != 0 || !tbl.metadata(t, gid).BlockVPNUsers {
		t.Fatalf("a refused change was written: saves=%d", tbl.saves)
	}
}

// The registry entry is replaced by a copy carrying the new metadata, and the
// old entry, which readers may hold, is not edited.
func TestGuildMetadataUpdate_PublishesCopyToRegistry(t *testing.T) {
	const gid = "11111111-1111-1111-1111-111111111111"
	newMemGroupsTable(t, gid, `{"guild_id":"222"}`)

	state := &GuildGroupState{GroupID: gid}
	old := &GuildGroup{GroupMetadata: GroupMetadata{GuildID: "222"}, State: state, Group: &api.Group{Id: gid}}
	groups := map[string]*GuildGroup{gid: old}
	registry := &GuildGroupRegistry{guildGroups: atomic.NewPointer(&groups)}
	prev := guildMetadataRegistry
	t.Cleanup(func() { guildMetadataRegistry = prev })
	guildMetadataRegistry = func() *GuildGroupRegistry { return registry }

	if _, err := guildMetadataUpdate(context.Background(), nil, gid, func(md *GroupMetadata) error {
		md.BlockVPNUsers = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	got := registry.Get(gid)
	if got == nil || !got.BlockVPNUsers {
		t.Fatalf("registry entry does not carry the saved metadata: %+v", got)
	}
	if got.State != state || got.Group == nil || got.Group.Id != gid {
		t.Fatalf("registry copy lost its state or group")
	}
	if old.BlockVPNUsers {
		t.Fatalf("the entry readers hold was edited in place")
	}
}

// NK-T6. The Discord role-cache paths store the guild group they were handed:
// a registry copy that can be a minute old. A settings save made after that copy
// was taken must survive the store, and the store must not write metadata at all.
func TestGuildGroupStore_RoleCacheStoreLeavesSettingsAlone(t *testing.T) {
	nk, gid, _ := newGroupWriteFixture(t, `{"guild_id":"222","owner_id":"owner-uid"}`)
	ctx := context.Background()

	// The registry's copy, taken before the save below.
	stale, err := GuildGroupLoad(ctx, nk, gid)
	if err != nil {
		t.Fatal(err)
	}

	// An admin saves a setting.
	if _, err := guildMetadataUpdate(ctx, nk, gid, func(md *GroupMetadata) error {
		md.BlockVPNUsers = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A member-role event stores the stale copy.
	metadataSaves := 0
	realSave := saveGroupMetadata
	saveGroupMetadata = func(ctx context.Context, nk runtime.NakamaModule, id string, md *GroupMetadata) error {
		metadataSaves++
		return realSave(ctx, nk, id, md)
	}
	if err := GuildGroupStore(ctx, nk, nil, stale); err != nil {
		t.Fatalf("GuildGroupStore: %v", err)
	}

	if metadataSaves != 0 {
		t.Fatalf("GuildGroupStore wrote metadata %d time(s); it must store state only", metadataSaves)
	}
	var stored GroupMetadata
	if err := json.Unmarshal([]byte(nk.group.Metadata), &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.BlockVPNUsers {
		t.Fatalf("the role-cache store reverted the settings save: %s", nk.group.Metadata)
	}
}

// The registry serves enforcement and permission code, so a role-cache store must
// not put its old copy of the metadata back there either. The registry entry a
// settings save published carries the new value; a store of the stale group
// keeps it and takes only the state.
func TestGuildGroupStore_RoleCacheStoreKeepsRegistryMetadata(t *testing.T) {
	nk, gid, _ := newGroupWriteFixture(t, `{"guild_id":"222","owner_id":"owner-uid"}`)
	ctx := context.Background()

	stale, err := GuildGroupLoad(ctx, nk, gid)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string]*GuildGroup{gid: stale}
	registry := &GuildGroupRegistry{guildGroups: atomic.NewPointer(&groups)}
	prev := guildMetadataRegistry
	t.Cleanup(func() { guildMetadataRegistry = prev })
	guildMetadataRegistry = func() *GuildGroupRegistry { return registry }

	if _, err := guildMetadataUpdate(ctx, nk, gid, func(md *GroupMetadata) error {
		md.BlockVPNUsers = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !registry.Get(gid).BlockVPNUsers {
		t.Fatalf("the save did not reach the registry")
	}

	// stale is the copy the role-cache path holds; it still says false.
	if err := GuildGroupStore(ctx, nk, registry, stale); err != nil {
		t.Fatalf("GuildGroupStore: %v", err)
	}
	if !registry.Get(gid).BlockVPNUsers {
		t.Fatalf("the role-cache store put stale metadata back in the registry")
	}
	if registry.Get(gid).State != stale.State {
		t.Fatalf("the registry entry does not carry the stored state")
	}
}

// guild/group/update with metadata and rules text in one request: the registry
// ends with the new metadata, not the group read before the write.
func TestGuildGroupUpdateRPC_MetadataAndRulesTogetherReachRegistry(t *testing.T) {
	nk, gid, _ := newGroupWriteFixture(t, `{"guild_id":"222","owner_id":"owner-uid"}`)
	stale, err := GuildGroupLoad(context.Background(), nk, gid)
	if err != nil {
		t.Fatal(err)
	}
	groups := map[string]*GuildGroup{gid: stale}
	registry := &GuildGroupRegistry{guildGroups: atomic.NewPointer(&groups)}
	prev := guildMetadataRegistry
	t.Cleanup(func() { guildMetadataRegistry = prev })
	guildMetadataRegistry = func() *GuildGroupRegistry { return registry }

	payload := `{"group_id":"` + gid + `","rules_text":"new rules","metadata":{"block_vpn_users":true}}`
	if _, err := GuildGroupUpdateRPC(inhOwnerCtx, newCaptureLogger(), nil, nk, payload); err != nil {
		t.Fatal(err)
	}
	got := registry.Get(gid)
	if !got.BlockVPNUsers {
		t.Fatalf("the rules-text registry add put the metadata read before the write back")
	}
	if got.State.RulesText != "new rules" {
		t.Fatalf("registry rules = %q", got.State.RulesText)
	}
}

// NK-T7. GroupMetadataSave overwrites a guild's metadata row whole, and
// GroupUpdate with a metadata map does the same. Both are only safe under the
// per-guild lock, so outside the saveGroupMetadata default no server code may
// call either with metadata. This scan is what keeps a later change from adding
// a writer that bypasses guildMetadataUpdate.
func TestMetadataWritersAreRoutedThroughTheSeam(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var offenders []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The one allowed call site: the saveGroupMetadata default.
		var seamStart, seamEnd token.Pos
		ast.Inspect(f, func(n ast.Node) bool {
			if vs, ok := n.(*ast.ValueSpec); ok && len(vs.Names) == 1 && vs.Names[0].Name == "saveGroupMetadata" {
				seamStart, seamEnd = vs.Pos(), vs.End()
			}
			return true
		})
		// Raw SQL that writes the metadata column is a writer too. Upstream Nakama's
		// own group code is not ours; only evr_*.go is scanned for it.
		if strings.HasPrefix(name, "evr_") {
			for _, decl := range f.Decls {
				if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == "GroupMetadataSave" {
					continue
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING &&
						strings.Contains(lit.Value, "UPDATE groups") && strings.Contains(lit.Value, "metadata") {
						offenders = append(offenders, fset.Position(lit.Pos()).String()+": raw SQL writes groups.metadata")
					}
					return true
				})
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.Ident:
				if fn.Name == "GroupMetadataSave" && !(call.Pos() >= seamStart && call.End() <= seamEnd) {
					offenders = append(offenders, fset.Position(call.Pos()).String()+": GroupMetadataSave")
				}
			case *ast.SelectorExpr:
				// GroupUpdate(ctx, id, userID, name, creatorID, lang, desc, avatar, open, metadata, maxCount)
				if fn.Sel.Name == "GroupUpdate" && len(call.Args) == 11 {
					if id, ok := call.Args[9].(*ast.Ident); !ok || id.Name != "nil" {
						offenders = append(offenders, fset.Position(call.Pos()).String()+": GroupUpdate with metadata")
					}
				}
			}
			return true
		})
	}
	if len(offenders) > 0 {
		t.Fatalf("guild metadata is written outside guildMetadataUpdate:\n  %s", strings.Join(offenders, "\n  "))
	}
}

// NK-T1. serviceKeyOK refuses unless the env holds a long-enough key and the call
// carries exactly that key in the canonical header. Anything missing refuses.
func TestServiceKeyOK(t *testing.T) {
	key := strings.Repeat("k", 32)
	canon := "X-Nevr-Service-Key"
	ctxWith := func(env, headers any) context.Context {
		ctx := context.Background()
		if env != nil {
			ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_ENV, env) //nolint:staticcheck // SA1029: key type is dictated by the runtime API
		}
		if headers != nil {
			ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_HEADERS, headers) //nolint:staticcheck // SA1029: as above
		}
		return ctx
	}
	envKey := map[string]string{"NEVR_API_SERVICE_KEY": key}
	tests := []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"right key", ctxWith(envKey, map[string][]string{canon: {key}}), true},
		{"env unset, header present", ctxWith(nil, map[string][]string{canon: {key}}), false},
		{"env var empty", ctxWith(map[string]string{"NEVR_API_SERVICE_KEY": ""}, map[string][]string{canon: {""}}), false},
		{"short key in env, matching header", ctxWith(map[string]string{"NEVR_API_SERVICE_KEY": "short"}, map[string][]string{canon: {"short"}}), false},
		{"no header", ctxWith(envKey, map[string][]string{}), false},
		{"no headers in ctx", ctxWith(envKey, nil), false},
		{"wrong key", ctxWith(envKey, map[string][]string{canon: {strings.Repeat("x", 32)}}), false},
		{"wrong key, same length prefix", ctxWith(envKey, map[string][]string{canon: {key[:31] + "x"}}), false},
		{"lowercase header name", ctxWith(envKey, map[string][]string{"x-nevr-service-key": {key}}), false},
		{"two values", ctxWith(envKey, map[string][]string{canon: {key, key}}), false},
		{"headers of the wrong type", ctxWith(envKey, map[string]string{canon: key}), false},
		{"env of the wrong type", ctxWith(map[string]any{"NEVR_API_SERVICE_KEY": key}, map[string][]string{canon: {key}}), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := serviceKeyOK(tc.ctx); got != tc.want {
				t.Fatalf("serviceKeyOK = %v, want %v", got, tc.want)
			}
		})
	}
}
