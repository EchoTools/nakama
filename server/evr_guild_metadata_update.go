package server

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"sync"

	"github.com/heroiclabs/nakama-common/runtime"
)

// Every write to a guild's metadata goes through guildMetadataUpdate.
//
// groups.metadata has no version column: GroupMetadataSave is a bare
// "UPDATE groups SET metadata = $1", so two writers that each load, change one
// key and save the whole struct silently revert each other. The Discord side
// used to write back whole cached copies (the role-cache paths), which could
// undo a settings change made seconds earlier. The helper below closes that by
// running load -> apply -> save under one mutex per guild, so on a single node a
// write conflict cannot happen. This is the same re-read-and-re-apply shape as
// evrProfileUpdateWithRetry (evr_account.go), serialized in process the way
// ignSyncMu serializes per-user work, because there is no version to retry on.
// The deployment runs one node (AGENTS.md, Production).

// loadGroupMetadata reads a guild's stored metadata. It is a variable so a test
// can drive guildMetadataUpdate without a database, like saveGroupMetadata.
var loadGroupMetadata = func(ctx context.Context, nk runtime.NakamaModule, groupID string) (*GroupMetadata, error) {
	_nk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok {
		return nil, errors.New("nakama module has no database")
	}
	return GroupMetadataLoad(ctx, _nk.db, groupID)
}

// guildMetadataRegistry returns the registry a finished write is published to,
// or nil when there is none yet (early boot, or a test). It is a variable for
// tests.
var guildMetadataRegistry = func() *GuildGroupRegistry {
	if appBot := globalAppBot.Load(); appBot != nil {
		return appBot.guildGroupRegistry
	}
	return nil
}

var guildMetadataLocks MapOf[string, *sync.Mutex]

// guildMetadataUpdate applies a change to one guild's metadata.
//
// Under the guild's lock it loads the stored metadata fresh, hands it to apply,
// saves the result and publishes it to the registry. apply must be free of side
// effects outside the metadata it is given: it sees the current stored value,
// and an error from it refuses the change and writes nothing.
func guildMetadataUpdate(ctx context.Context, nk runtime.NakamaModule, groupID string, apply func(*GroupMetadata) error) (*GroupMetadata, error) {
	mu, _ := guildMetadataLocks.LoadOrStore(groupID, &sync.Mutex{})
	mu.Lock()
	defer mu.Unlock()

	md, err := loadGroupMetadata(ctx, nk, groupID)
	if err != nil {
		return nil, fmt.Errorf("load guild metadata: %w", err)
	}
	if err := apply(md); err != nil {
		return nil, err
	}
	if err := saveGroupMetadata(ctx, nk, groupID, md); err != nil {
		return nil, err
	}
	publishGuildMetadata(groupID, md)
	return md, nil
}

// publishGuildMetadata puts the metadata that was just stored into the guild's
// registry entry. The entry is replaced by a copy rather than edited, because
// readers hold the old pointer without a lock; the State pointer is shared and
// has its own lock. A guild the registry doesn't hold yet is left to its next
// rebuild.
func publishGuildMetadata(groupID string, md *GroupMetadata) {
	registry := guildMetadataRegistry()
	if registry == nil {
		return
	}
	current := registry.Get(groupID)
	if current == nil {
		return
	}
	next := *current
	next.GroupMetadata = *md
	// The entry gets its own copy of the one map callers index into, and never a
	// nil one (NewGuildGroup guarantees the same), so it shares nothing with md.
	next.MatchmakingChannelIDs = maps.Clone(md.MatchmakingChannelIDs)
	if next.MatchmakingChannelIDs == nil {
		next.MatchmakingChannelIDs = make(map[string]string)
	}
	registry.Add(&next)
}

// serviceKeyHeader carries the shared secret of a server-to-server caller, such
// as nevr-api. The Nakama http_key is not a secret (the web app ships it), so it
// cannot authenticate a caller on its own.
const serviceKeyHeader = "X-Nevr-Service-Key"

// minServiceKeyLen is the shortest shared secret serviceKeyOK accepts.
const minServiceKeyLen = 32

// serviceKeyEnv names the runtime.env entry that holds the secret.
const serviceKeyEnv = "NEVR_API_SERVICE_KEY"

// serviceKeyOK reports whether the call carries the configured service key. It
// fails closed: an unset or short key in the runtime env, a missing header or a
// mismatch all refuse.
//
// The headers are read as map[string][]string, the type the runtime stores in
// RUNTIME_CTX_HEADERS, with canonical names (api_rpc.go copies them that way).
// Do not read them as map[string]string: that cast never succeeds on an RPC path
// and a check built on it would always see no header.
func serviceKeyOK(ctx context.Context) bool {
	env, _ := ctx.Value(runtime.RUNTIME_CTX_ENV).(map[string]string)
	want := env[serviceKeyEnv]
	if len(want) < minServiceKeyLen {
		return false
	}
	headers, _ := ctx.Value(runtime.RUNTIME_CTX_HEADERS).(map[string][]string)
	got := headers[textproto.CanonicalMIMEHeaderKey(serviceKeyHeader)]
	if len(got) != 1 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got[0]), []byte(want)) == 1
}
