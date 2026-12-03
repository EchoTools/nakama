# Spec: guild settings are applied by nakama, one writer at a time

nevr-api verifies a guild admin and validates the fields, then asks nakama to
apply the change. Nakama is the only writer of guild metadata. This document
holds the parts of that design that live in nakama.

## Every metadata write goes through `guildMetadataUpdate`

`groups.metadata` has no version column. `GroupMetadataSave` is a bare
`UPDATE groups SET metadata = $1 WHERE id = $2`, so two writers that each load,
change one key and save the whole struct silently revert each other.

`guildMetadataUpdate(ctx, nk, groupID, apply)` (`server/evr_guild_metadata_update.go`)
takes a mutex for that guild and then:

1. loads the stored metadata fresh (`loadGroupMetadata`, a test seam like
   `saveGroupMetadata`);
2. runs `apply` on it. An error refuses the change and nothing is written;
3. saves it (`saveGroupMetadata`);
4. replaces the guild's registry entry with a copy that carries the new metadata.

The registry serves enforcement and permission code, so it must not go back to
older metadata either. `GuildGroupRegistry.AddKeepingMetadata` is how a caller
that changed only state or the group (the role cache, the rules text, guild sync)
adds its group: it keeps the metadata the registry already holds.

`apply` sees the value stored now, so a change is re-applied on top of fresh data
instead of overwriting it. It must have no side effects outside the metadata it is
given. The lock makes a conflict impossible in one process, which is the
deployment (one nakama node). This is the shape of `evrProfileUpdateWithRetry`,
serialized the way `ignSyncMu` serializes per-user work, because there is no
version to retry on. If nakama ever runs on more than one node this needs a real
version column.

### Writers

| writer | how it writes |
|---|---|
| role cache (`evr_discord_integrator.go`, two call sites) | `GuildGroupStore`: state only |
| `/set command channel` (`evr_discord_appbot.go`) | `guildMetadataUpdate` |
| role select menu (`evr_discord_appbot_handlers.go`) | `guildMetadataUpdate` |
| guild sync (`evr_discord_integrator.go`) | `guildMetadataUpdate` for the owner, then `GuildGroupStore` for state |
| `guild/group/roles` update, `guild/group/transfer` | `guildMetadataUpdate` |
| `guild/group/update` | `guildMetadataUpdate`, whole-replace semantics unchanged |
| registry first-run write-back (`evr_guild_group_registry.go`) | `guildMetadataUpdate` with a no-op `apply` |

`GuildGroupStore` does not write metadata. The group it is given is usually a
registry copy that can be a minute old, and writing its metadata back reverted any
setting saved since. `TestMetadataWritersAreRoutedThroughTheSeam` scans the server
package and fails if `GroupMetadataSave` is called anywhere but the
`saveGroupMetadata` default, or if `GroupUpdate` is called with a metadata map.

## Server-to-server calls authenticate with a service key, not `http_key`

The Nakama `http_key` is not a secret: the web app ships it in its public
`config.json`, and any RPC gated only by it is a public RPC.

`serviceKeyOK` has no caller until the RPC that needs it is added (`guild/settings/apply`,
the next piece); it is here first so its table test and the lock land together.

A server-to-server RPC registers with `RequireAuth: false` and its handler starts
with `serviceKeyOK(ctx)`. The caller sends `X-Nevr-Service-Key`; nakama compares it
in constant time with `NEVR_API_SERVICE_KEY` from `runtime.env`. It fails closed:
an unset env var, a key shorter than 32 bytes, or a missing, repeated or
mismatched header all refuse (`16 Unauthenticated`), before anything is read or
written.

The headers are read as `map[string][]string` with canonical names, which is what
the runtime stores in `RUNTIME_CTX_HEADERS`. A read as `map[string]string` never
succeeds on an RPC path and would always see no header.
