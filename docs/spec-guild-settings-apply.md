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

## `guild/settings/apply`: apply only what was sent

`server/evr_guild_settings_apply.go`. nevr-api verifies the caller and validates the
fields; nakama applies them. The RPC is registered with `RequireAuth: false`, and
its handler starts with `serviceKeyOK`.

### Request

```json
{
  "group_id": "…", "actor_user_id": "…",
  "metadata": { "<key>": <value>, … },
  "rules_text": "…", "open": true, "name": "…", "description": "…", "avatar_url": "…",
  "invite_check": { "code": "abc-123", "discord_guild_id": "…", "expires_at": null,
                    "approximate_member_count": 412, "checked_at": "2026-12-02T09:00:00Z" }
}
```

Only the two ids are required. Every other member is optional, and an absent member
means unchanged. An unknown member is refused. A request that changes nothing is
refused (`3`). The response is `{"guild_group": …}`, the shape `guild/group/update`
returns.

| code | when |
|---|---|
| `3` | bad payload, a key that is not settable, a value its validator refuses, an invite that is not verified for this guild, nothing to change |
| `5` | no such guild |
| `7` | the actor cannot manage the guild |
| `13` | a write failed |
| `16` | no valid service key |

### What is applied

`metadata` is decoded as a map of raw values, not into `GroupMetadata`: decoding into
the struct loses "was this key sent?", and that is how `listed_on_community_page` was
dropped without a word. `applyGuildSettingsPatch` refuses any key outside
`guildSettingKeys`, validates the sent values, merges them over the stored metadata
as a JSON object, and decodes the result with unknown fields refused. Keys that were
not sent keep their stored bytes, including the `omitempty` ones, and a `false` sent
explicitly overwrites a stored `true`. `null` is refused for every key.

Settable keys, with their bounds:

| key | bound |
|---|---|
| `listed_on_community_page`, `members_only_matchmaking`, `disable_create_command`, `log_alternate_accounts`, `moderators_have_gold_names`, `block_vpn_users`, `enable_enforcement_count_in_names`, `reject_players_with_suspended_alternates`, `force_nick_to_ign`, `display_name_in_use_notifications`, `enable_global_ping_for_servers`, `enable_server_embeds_command` | bool |
| `enforcement_notice_channel_id`, `audit_channel_id`, `error_channel_id`, `command_channel_id`, `server_reports_channel_id` | 17 to 20 digits, or `""` |
| `minimum_discord_account_age_days` | whole number, 0 to 3650 |
| `fraud_score_threshold` | whole number, 0 to 100 |
| `create_command_rate_limit_per_minute` | 0, or 0.01 to 1000 |
| `allowed_features`, `negated_enforcer_ids`, `suspension_inheritence_group_ids` | list of at most 100 strings, each 1 to 128 bytes |
| `suspension_dm_footer` | at most 1024 bytes |
| `discord_invite_url` | `https://discord.gg/<code>`, or `""` to clear |
| `suspension_inheritance_filters` | at most 100 filters, then `ValidateSuspensionInheritanceFilters` on the result |

Not settable, and refused by name: `guild_id`, `owner_id`, `roles`,
`matchmaking_channel_ids`, `sessions_channel_id`, `active_features`,
`alt_notification_threshold`, the legacy `minimum_account_age_days`,
`community_invite_status` (reserved: the daily
invite check will own it), and every key not in the table.

The bounds were checked against the code that reads each value. `fraud_score_threshold`
is compared with the provider's score: ipapi reports 0 or 100
(`evr_ip_info_provider_ipapi.go`), and IPQS reports its `fraud_score`, which IPQS
documents as 0 to 100 (not checked in this repo).
`create_command_rate_limit_per_minute` is turned into `int(60/rate)` seconds, so a
vanishingly small rate would overflow the conversion; hence the 0.01 floor. The footer
goes into a Discord embed footer, which allows 2048 characters. Dropping an
inheritance link without sending its filter drops the filter too, as
`guild/group/update` does; a filter sent for a link that is not there is refused.

The legacy age key is not settable, but it is retired: the gate a guild enforces is
`minimum_discord_account_age_days` when that is above zero and the legacy key
otherwise (`MinimumDiscordAccountAge`), so sending the new key, zero included,
clears the legacy one. Without that a guild that still carries the legacy key could
not turn its gate down. This is the one key that changes beside the one sent.

Text is refused if it holds a control character: NUL, which the database refuses and
which would fail a write after others had landed, and any other control character
except tab and line feed in the free-text fields (footer, rules, description).
Inheritance links and filters are validated only when the patch sends one of them: a
stored filter that predates a rule does not block an unrelated save.

`rules_text` goes through `applyRulesTextUpdate` (4096 bytes). `open`, `name`,
`description` and `avatar_url` go through `buildGroupUpdateInput`, so an empty name,
description or avatar means unchanged, as it does for `guild/group/update`. Discord
guild sync overwrites name, description and avatar on its next run.

### Invite

Verifying an invite against Discord happens in nevr-api. When `discord_invite_url` is
set to a non-empty value, `invite_check` is required, and nakama refuses (`3`) unless
`invite_check.code` is the code in the URL and `invite_check.discord_guild_id` is
this guild's own Discord id. The id nakama holds is the authoritative one. Clearing
the invite needs no check, and a check without an invite is refused. Nakama does not
store the check: the daily re-check and the invite status are a later piece. The
check is as trustworthy as the service key: nakama does not look at `expires_at` or
`checked_at`, and compares the code exactly (Discord codes are not case-sensitive,
so a differently cased URL is refused, which is the safe side).

### Order and logging

A call without a valid service key is refused with `16`, logged at Warn with no key
material, and reads and writes nothing. The actor is checked first (`canManageGuild`, as defence in depth: it catches a
caller that checked one guild and applied to another, and does not stop a leaked
service key, which can name any actor). Then everything is validated. Only then does
anything write: the metadata first, under the guild's lock and against the value
stored now, then the group row, then the rules. One Info line, "Guild settings
applied", carries `op`, `actor_user_id`, `group_id` and the sorted key names, and no
values: the footer and the rules are free text.
