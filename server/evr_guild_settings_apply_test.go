package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const applyTestKey = "0123456789abcdef0123456789abcdef-test"

// applyCtx is the context a server-to-server call arrives with: no session, the
// service key in the runtime env, and the caller's header (canonical name, the
// map[string][]string the runtime stores).
func applyCtx(header string) context.Context {
	ctx := context.Background()
	ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_ENV, map[string]string{"NEVR_API_SERVICE_KEY": applyTestKey}) //nolint:staticcheck // SA1029: key type is dictated by the runtime API
	if header != "" {
		ctx = context.WithValue(ctx, runtime.RUNTIME_CTX_HEADERS, map[string][]string{"X-Nevr-Service-Key": {header}}) //nolint:staticcheck // SA1029: as above
	}
	return ctx
}

// richStored is a guild whose stored metadata has a value in every kind of
// field the settings touch, including the omitempty ones, so a patch that loses
// a key it did not send shows up.
const richStored = `{
 "guild_id":"222","owner_id":"owner-uid",
 "minimum_discord_account_age_days":7,"minimum_account_age_days":5,"minimum_nakama_account_age_days":3,
 "members_only_matchmaking":true,"disable_create_command":true,"log_alternate_accounts":true,"moderators_have_gold_names":true,
 "roles":{"member":"r1","moderator":"r2"},
 "matchmaking_channel_ids":{"echo_arena":"100000000000000001"},
 "enforcement_notice_channel_id":"100000000000000002","audit_channel_id":"100000000000000003","error_channel_id":"100000000000000004",
 "sessions_channel_id":"100000000000000005","command_channel_id":"100000000000000006","server_reports_channel_id":"100000000000000007",
 "block_vpn_users":true,"fraud_score_threshold":80,
 "allowed_features":["a"],"allowed_levels":["l1"],"active_features":["f1"],
 "alt_notification_threshold":"2026-01-02T03:04:05Z",
 "enable_enforcement_count_in_names":true,"negated_enforcer_ids":["n1"],
 "reject_players_with_suspended_alternates":true,
 "suspension_inheritence_group_ids":["src-1"],
 "force_nick_to_ign":true,"display_name_in_use_notifications":true,"enable_global_ping_for_servers":true,
 "create_command_rate_limit_per_minute":2.5,"create_command_excluded_modes":["m1"],"create_command_max_players_by_mode":{"echo_arena":4},
 "enable_server_embeds_command":true,"default_block_minutes":60,"public_arena_round_length_seconds":300,"maintenance_minutes":12,
 "restrict_enforcer_note_visibility":true,
 "suspension_inheritance_filters":{"src-1":{"minimum_duration_seconds":600,"scope":"full_bans"}},
 "kick_player_allow_privates":false,"enforce_early_quit_penalty":true,
 "loadout_command_usernames":["u1"],"loadout_command_user_ids":["100000000000000009"],
 "suspension_dm_footer":"old footer",
 "listed_on_community_page":true,"discord_invite_url":"https://discord.gg/oldcode"
}`

// settingSamples gives, for every settable key, a valid value that differs from
// richStored's, and the value that undoes a true to false for the booleans.
var settingSamples = map[string]string{
	"listed_on_community_page":                 `false`,
	"discord_invite_url":                       `"https://discord.gg/new-code1"`,
	"minimum_discord_account_age_days":         `30`,
	"members_only_matchmaking":                 `false`,
	"disable_create_command":                   `false`,
	"log_alternate_accounts":                   `false`,
	"moderators_have_gold_names":               `false`,
	"enforcement_notice_channel_id":            `"200000000000000002"`,
	"audit_channel_id":                         `""`,
	"error_channel_id":                         `"200000000000000004"`,
	"command_channel_id":                       `"200000000000000006"`,
	"server_reports_channel_id":                `"200000000000000007"`,
	"block_vpn_users":                          `false`,
	"fraud_score_threshold":                    `55`,
	"allowed_features":                         `["x","y"]`,
	"enable_enforcement_count_in_names":        `false`,
	"negated_enforcer_ids":                     `[]`,
	"reject_players_with_suspended_alternates": `false`,
	"force_nick_to_ign":                        `false`,
	"display_name_in_use_notifications":        `false`,
	"enable_global_ping_for_servers":           `false`,
	"create_command_rate_limit_per_minute":     `0`,
	"enable_server_embeds_command":             `false`,
	"suspension_dm_footer":                     `"a new footer"`,
	"suspension_inheritence_group_ids":         `["src-1","src-2"]`,
	"suspension_inheritance_filters":           `{"src-1":{"scope":"all","default":"exclude"}}`,
}

func asMap(t *testing.T, md *GroupMetadata) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(md)
	require.NoError(t, err)
	m := map[string]json.RawMessage{}
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func storedMetadata(t *testing.T, stored string) *GroupMetadata {
	t.Helper()
	md := &GroupMetadata{}
	require.NoError(t, json.Unmarshal([]byte(stored), md))
	return md
}

// jsonSubset reports whether every value in want is in got: objects may gain keys
// (the struct materializes empty defaults the stored bytes never had), and
// everything else must be equal.
func jsonSubset(want, got json.RawMessage) bool {
	var w, g any
	if json.Unmarshal(want, &w) != nil || json.Unmarshal(got, &g) != nil {
		return false
	}
	var sub func(w, g any) bool
	sub = func(w, g any) bool {
		wm, wok := w.(map[string]any)
		gm, gok := g.(map[string]any)
		if wok && gok {
			for k, wv := range wm {
				gv, ok := gm[k]
				if !ok || !sub(wv, gv) {
					return false
				}
			}
			return true
		}
		return fmt.Sprint(w) == fmt.Sprint(g) && wok == gok
	}
	return sub(w, g)
}

// NK-T3. Every settable key, sent alone, changes that key and no other: the keys
// that were not sent keep what was stored, including the omitempty ones, and a
// false sent explicitly overwrites a stored true.
func TestApplyGuildSettingsPatch_EachKeyChangesOnlyItself(t *testing.T) {
	keys := slices.Sorted(maps.Keys(guildSettingKeys))
	require.NotEmpty(t, keys, "the allowlist is empty")
	for _, k := range keys {
		sample, ok := settingSamples[k]
		require.True(t, ok, "settable key %q has no sample in this test: add one", k)

		t.Run(k, func(t *testing.T) {
			md := storedMetadata(t, richStored)
			before := asMap(t, md)
			// The bytes as stored, not as this process would marshal them: a field
			// that round-trips differently (time, nil versus empty, a float) would
			// change on both sides of a before/after comparison and be missed.
			orig := map[string]json.RawMessage{}
			require.NoError(t, json.Unmarshal([]byte(richStored), &orig))
			require.NotEqual(t, strings.Join(strings.Fields(sample), ""), strings.Join(strings.Fields(string(orig[k])), ""), "the sample for %s equals the stored value, so it proves nothing", k)

			err := applyGuildSettingsPatch(md, map[string]json.RawMessage{k: json.RawMessage(sample)})
			require.NoError(t, err)

			after := asMap(t, md)
			assert.JSONEq(t, sample, string(after[k]), "%s was not applied", k)
			// The one key that follows another: the age gate's legacy twin is
			// cleared when the new key is sent (see AgeGateAndItsLegacyKey).
			derived := map[string]bool{}
			if k == "minimum_discord_account_age_days" {
				derived["minimum_account_age_days"] = true
			}
			for other, was := range orig {
				if other == k || derived[other] {
					continue
				}
				assert.True(t, jsonSubset(was, after[other]), "%s changed while only %s was sent: stored %s, now %s", other, k, was, after[other])
			}
			for other, was := range before {
				if other == k || derived[other] {
					continue
				}
				assert.JSONEq(t, string(was), string(after[other]), "%s changed while only %s was sent", other, k)
			}
			if !derived["minimum_account_age_days"] {
				assert.Len(t, after, len(before), "a key appeared or vanished")
			}
		})
	}
	for k := range settingSamples {
		if _, ok := guildSettingKeys[k]; !ok {
			t.Errorf("sample for %q, which is not a settable key", k)
		}
	}
}

// The age gate is the field with a legacy twin, and the effective gate is the new
// key when it is above zero and the old one otherwise. A guild that still has the
// old key and sets the new one to 0 must end with the gate off, not stuck on the
// old value, so sending the new key clears the old one. The old key itself is not
// settable.
func TestApplyGuildSettingsPatch_AgeGateAndItsLegacyKey(t *testing.T) {
	t.Run("the legacy key is not settable", func(t *testing.T) {
		md := storedMetadata(t, richStored)
		err := applyGuildSettingsPatch(md, map[string]json.RawMessage{"minimum_account_age_days": json.RawMessage(`1`)})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "minimum_account_age_days")
		assert.Equal(t, 5, md.LegacyMinimumAccountAgeDays)
	})
	for _, tc := range []struct {
		sent string
		want int
	}{{"0", 0}, {"3", 3}, {"30", 30}} {
		t.Run("sending "+tc.sent+" over a stored legacy 5", func(t *testing.T) {
			md := storedMetadata(t, `{"guild_id":"222","minimum_account_age_days":5}`)
			require.NoError(t, applyGuildSettingsPatch(md, map[string]json.RawMessage{"minimum_discord_account_age_days": json.RawMessage(tc.sent)}))
			assert.Equal(t, tc.want, md.MinimumDiscordAccountAge(), "the gate the guild now enforces")
			assert.Zero(t, md.LegacyMinimumAccountAgeDays)
		})
	}
	t.Run("other keys leave the legacy key alone", func(t *testing.T) {
		md := storedMetadata(t, `{"guild_id":"222","minimum_account_age_days":5}`)
		require.NoError(t, applyGuildSettingsPatch(md, map[string]json.RawMessage{"block_vpn_users": json.RawMessage(`true`)}))
		assert.Equal(t, 5, md.MinimumDiscordAccountAge())
	})
}

// A stored value that predates a bound is not the caller's to fix: a stored
// inheritance filter for a link that is gone does not stop an unrelated save.
func TestApplyGuildSettingsPatch_StoredInheritanceProblemDoesNotBlockOtherKeys(t *testing.T) {
	md := storedMetadata(t, `{"guild_id":"222","suspension_inheritence_group_ids":[],"suspension_inheritance_filters":{"gone":{"scope":"all"}}}`)
	require.NoError(t, applyGuildSettingsPatch(md, map[string]json.RawMessage{"block_vpn_users": json.RawMessage(`true`)}))
	assert.True(t, md.BlockVPNUsers)
	// But sending a filter for a link that is not there is refused.
	err := applyGuildSettingsPatch(md, map[string]json.RawMessage{"suspension_inheritance_filters": json.RawMessage(`{"gone":{"scope":"all"}}`)})
	require.Error(t, err)
	// And touching the links without sending filters drops the orphan, as a link
	// being removed does.
	require.NoError(t, applyGuildSettingsPatch(md, map[string]json.RawMessage{"suspension_inheritence_group_ids": json.RawMessage(`[]`)}))
	assert.Empty(t, md.SuspensionInheritanceFilters)
}

// Dropping an inheritance link without saying what becomes of its filter drops the
// filter with it, as guild/group/update has always done, and keeps the filters of
// the links that stay.
func TestApplyGuildSettingsPatch_DroppingALinkDropsItsFilter(t *testing.T) {
	md := storedMetadata(t, richStored)
	md.SuspensionInheritanceGroupIDs = []string{"src-1", "src-2"}
	md.SuspensionInheritanceFilters["src-2"] = SuspensionInheritanceFilter{Scope: InheritScopeFullBans}

	require.NoError(t, applyGuildSettingsPatch(md, map[string]json.RawMessage{"suspension_inheritence_group_ids": json.RawMessage(`["src-2"]`)}))
	assert.Equal(t, []string{"src-2"}, md.SuspensionInheritanceGroupIDs)
	assert.Equal(t, map[string]SuspensionInheritanceFilter{"src-2": {Scope: InheritScopeFullBans}}, md.SuspensionInheritanceFilters)
}

// NK-T4, the function half: a refused patch names the key and changes nothing.
func TestApplyGuildSettingsPatch_Refusals(t *testing.T) {
	tests := []struct {
		name  string
		patch string
		want  string // substring of the error
	}{
		{"unknown key", `{"bogus":true}`, "bogus"},
		{"guild_id is server-owned", `{"guild_id":"999"}`, "guild_id"},
		{"owner_id is server-owned", `{"owner_id":"x"}`, "owner_id"},
		{"roles are server-owned", `{"roles":{}}`, "roles"},
		{"matchmaking_channel_ids are server-owned", `{"matchmaking_channel_ids":{}}`, "matchmaking_channel_ids"},
		{"active_features are server-owned", `{"active_features":["x"]}`, "active_features"},
		{"alt_notification_threshold is server-owned", `{"alt_notification_threshold":"2026-01-01T00:00:00Z"}`, "alt_notification_threshold"},
		{"invite status is server-owned", `{"community_invite_status":{"state":"valid"}}`, "community_invite_status"},
		{"bool as string", `{"block_vpn_users":"yes"}`, "block_vpn_users"},
		{"bool as null", `{"block_vpn_users":null}`, "block_vpn_users"},
		{"channel id too short", `{"audit_channel_id":"123"}`, "audit_channel_id"},
		{"channel id not digits", `{"audit_channel_id":"abcdefghijklmnopqr"}`, "audit_channel_id"},
		{"channel id as number", `{"audit_channel_id":123456789012345678}`, "audit_channel_id"},
		{"fraud score over 100", `{"fraud_score_threshold":101}`, "fraud_score_threshold"},
		{"fraud score negative", `{"fraud_score_threshold":-1}`, "fraud_score_threshold"},
		{"fraud score fractional", `{"fraud_score_threshold":50.5}`, "fraud_score_threshold"},
		{"rate limit negative", `{"create_command_rate_limit_per_minute":-1}`, "create_command_rate_limit_per_minute"},
		{"rate limit tiny", `{"create_command_rate_limit_per_minute":1e-300}`, "create_command_rate_limit_per_minute"},
		{"rate limit over cap", `{"create_command_rate_limit_per_minute":1001}`, "create_command_rate_limit_per_minute"},
		{"age days over 3650", `{"minimum_discord_account_age_days":3651}`, "minimum_discord_account_age_days"},
		{"age days negative", `{"minimum_discord_account_age_days":-1}`, "minimum_discord_account_age_days"},
		{"footer over 1024 bytes", `{"suspension_dm_footer":"` + strings.Repeat("x", 1025) + `"}`, "suspension_dm_footer"},
		{"array over 100", `{"allowed_features":[` + strings.TrimSuffix(strings.Repeat(`"a",`, 101), ",") + `]}`, "allowed_features"},
		{"array of non-strings", `{"negated_enforcer_ids":[1]}`, "negated_enforcer_ids"},
		{"array entry empty", `{"negated_enforcer_ids":[""]}`, "negated_enforcer_ids"},
		{"array entry too long", `{"negated_enforcer_ids":["` + strings.Repeat("x", 129) + `"]}`, "negated_enforcer_ids"},
		{"invite not canonical", `{"discord_invite_url":"https://discord.com/invite/abc"}`, "discord_invite_url"},
		{"invite with path", `{"discord_invite_url":"https://discord.gg/channel/123"}`, "discord_invite_url"},
		{"invite elsewhere", `{"discord_invite_url":"https://evil.example/discord.gg/abc"}`, "discord_invite_url"},
		{"filter for an unlinked source", `{"suspension_inheritance_filters":{"nope":{"scope":"all"}}}`, "nope"},
		{"filter with a bad scope", `{"suspension_inheritance_filters":{"src-1":{"scope":"weird"}}}`, "scope"},
		{"key in another case", `{"Block_VPN_Users":true}`, "Block_VPN_Users"},
		{"server-owned key in another case", `{"GUILD_ID":"999"}`, "GUILD_ID"},
		{"int as a quoted string", `{"fraud_score_threshold":"30"}`, "fraud_score_threshold"},
		{"int as an exponent", `{"fraud_score_threshold":1e2}`, "fraud_score_threshold"},
		{"int beyond 64 bits", `{"fraud_score_threshold":9999999999999999999}`, "fraud_score_threshold"},
		{"int as null", `{"fraud_score_threshold":null}`, "fraud_score_threshold"},
		{"float as null", `{"create_command_rate_limit_per_minute":null}`, "create_command_rate_limit_per_minute"},
		{"float as a string", `{"create_command_rate_limit_per_minute":"1"}`, "create_command_rate_limit_per_minute"},
		{"list as null", `{"allowed_features":null}`, "allowed_features"},
		{"filters as null", `{"suspension_inheritance_filters":null}`, "suspension_inheritance_filters"},
		{"string as null", `{"suspension_dm_footer":null}`, "suspension_dm_footer"},
		{"invite as null", `{"discord_invite_url":null}`, "discord_invite_url"},
		{"channel as null", `{"audit_channel_id":null}`, "audit_channel_id"},
		{"NUL in the footer", `{"suspension_dm_footer":"a\u0000b"}`, "suspension_dm_footer"},
		{"control character in the footer", `{"suspension_dm_footer":"a\u0007b"}`, "suspension_dm_footer"},
		{"NUL in a list entry", `{"allowed_features":["a\u0000"]}`, "allowed_features"},
		{"links dropped but a filter for one sent", `{"suspension_inheritence_group_ids":[],"suspension_inheritance_filters":{"src-1":{"scope":"all"}}}`, "src-1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			md := storedMetadata(t, richStored)
			before := asMap(t, md)
			var patch map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(tc.patch), &patch))

			err := applyGuildSettingsPatch(md, patch)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, before, asMap(t, md), "a refused patch changed the metadata")
		})
	}
}

// applyFixture is a guild the apply RPC runs against: stored metadata and a groups
// table whose writes are counted.
func applyFixture(t *testing.T, stored string) (*groupWriteNakama, string, *groupsTableConnector) {
	t.Helper()
	return newGroupWriteFixture(t, stored)
}

func applyPayload(gid, actor, rest string) string {
	if rest != "" {
		rest = "," + rest
	}
	return fmt.Sprintf(`{"group_id":%q,"actor_user_id":%q%s}`, gid, actor, rest)
}

func applyRPC(ctx context.Context, nk runtime.NakamaModule, payload string) (string, error) {
	return GuildSettingsApplyRPC(ctx, NewRuntimeGoLogger(zap.NewNop()), (*sql.DB)(nil), nk, payload)
}

// NK-T2. The RPC is registered so that a call with no session reaches the
// handler, and the handler then refuses every call that lacks the service key,
// including the one that has the public http_key and nothing else.
func TestGuildSettingsApply_ReachableWithoutSessionThenRefusedWithoutKey(t *testing.T) {
	regs := buildEVRRPCRegistrations(nil, nil)
	reg := findRPCRegistration(regs, "guild/settings/apply")
	require.NotNil(t, reg, "guild/settings/apply must be registered")

	perm := DefaultRPCPermission()
	if reg.Permission != nil {
		perm = *reg.Permission
	}
	base, gid, table := applyFixture(t, richStored)
	nk := &readCountingNakama{groupWriteNakama: base}
	wrapped := WithRPCAuthorization(reg.ID, perm, reg.Handler)
	payload := applyPayload(gid, "owner-uid", `"metadata":{"block_vpn_users":false}`)

	for name, ctx := range map[string]context.Context{
		"no header at all (the http_key alone)": applyCtx(""),
		"wrong key":                             applyCtx(strings.Repeat("w", 40)),
		"key env unset":                         context.WithValue(context.Background(), runtime.RUNTIME_CTX_HEADERS, map[string][]string{"X-Nevr-Service-Key": {applyTestKey}}), //nolint:staticcheck // SA1029: key type is dictated by the runtime API
	} {
		t.Run(name, func(t *testing.T) {
			logger := newCaptureLogger()
			_, err := wrapped(ctx, logger, nil, nk, payload)
			require.Error(t, err)
			assert.Equal(t, 16, runtimeErrCode(t, err), "want Unauthenticated from the handler, not the middleware's refusal or another code")
			assert.Equal(t, 0, table.updates, "a refused call wrote")
			assert.Equal(t, 0, nk.reads, "a refused call read the guild")
			var warned bool
			for _, e := range *logger.events {
				warned = warned || (e.level == "warn" && strings.Contains(e.msg, "service key"))
			}
			assert.True(t, warned, "a refused service key is not logged: a probe of the public endpoint would be invisible")
		})
	}

	// And the right key gets through the same wrapper.
	_, err := wrapped(applyCtx(applyTestKey), NewRuntimeGoLogger(zap.NewNop()), nil, nk, payload)
	require.NoError(t, err)
}

// readCountingNakama counts how many times the guild was read, which a call that
// failed authentication must never do.
type readCountingNakama struct {
	*groupWriteNakama
	reads int
}

func (n *readCountingNakama) GroupsGetId(ctx context.Context, ids []string) ([]*api.Group, error) {
	n.reads++
	return n.groupWriteNakama.GroupsGetId(ctx, ids)
}

// NK-T8. Even with a valid service key, an actor who cannot manage the guild is
// refused and nothing is written.
func TestGuildSettingsApply_StrangerActorRefused(t *testing.T) {
	nk, gid, table := applyFixture(t, richStored)
	_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "stranger-uid", `"metadata":{"block_vpn_users":false},"rules_text":"hijack","name":"hijacked"`))
	require.Error(t, err)
	assert.Equal(t, 7, runtimeErrCode(t, err))
	assert.Equal(t, 0, table.updates)
	assert.Equal(t, 0, nk.groupUpdates)
	assert.Equal(t, "old rules", storedRules(t, nk.rulesRPCNakama, gid))
}

// NK-T4, the RPC half: each refused request answers 3 and nothing was written,
// whatever else the request asked for.
func TestGuildSettingsApply_RefusalWritesNothing(t *testing.T) {
	requests := map[string]string{
		"unknown key":               `"metadata":{"bogus":true}`,
		"server-owned key":          `"metadata":{"guild_id":"999"}`,
		"invite status":             `"metadata":{"community_invite_status":{"state":"valid"}}`,
		"wrong type":                `"metadata":{"block_vpn_users":"yes"}`,
		"one good key, one bad key": `"metadata":{"block_vpn_users":false,"audit_channel_id":"x"},"rules_text":"new","name":"renamed","open":true`,
		"bad key and valid rules":   `"metadata":{"nope":1},"rules_text":"new rules"`,
		"oversized rules":           `"rules_text":"` + strings.Repeat("x", maxGuildRulesTextLen+1) + `"`,
		"empty patch":               ``,
		"empty metadata":            `"metadata":{}`,
		"name too long":             `"name":"` + strings.Repeat("n", maxGroupTextLength+1) + `"`,
		"metadata not an object":    `"metadata":[1]`,
		"unknown member":            `"metadatum":{"block_vpn_users":false}`,
		"NUL in rules":              `"rules_text":"a\u0000b"`,
		"NUL in name":               `"name":"a\u0000b"`,
		"NUL in description":        `"description":"a\u0000b"`,
		"NUL in avatar":             `"avatar_url":"http://x/\u0000"`,
		"control char in name":      `"name":"a\nb"`,
		"NUL in the footer":         `"metadata":{"suspension_dm_footer":"a\u0000b"},"name":"renamed"`,
		"invite_check without url":  `"metadata":{"block_vpn_users":false},"invite_check":{"code":"abc","discord_guild_id":"222"}`,
	}
	for name, rest := range requests {
		t.Run(name, func(t *testing.T) {
			nk, gid, table := applyFixture(t, richStored)
			before := nk.group.Metadata
			_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", rest))
			require.Error(t, err)
			assert.Equal(t, 3, runtimeErrCode(t, err), err.Error())
			assert.Equal(t, 0, table.updates, "metadata was written")
			assert.Equal(t, 0, nk.groupUpdates, "the group row was written")
			assert.Equal(t, before, nk.group.Metadata)
			assert.Equal(t, "old rules", storedRules(t, nk.rulesRPCNakama, gid), "rules were written")
		})
	}

	t.Run("missing ids", func(t *testing.T) {
		nk, _, table := applyFixture(t, richStored)
		for _, p := range []string{`{}`, `{"actor_user_id":"owner-uid","metadata":{"block_vpn_users":false}}`, `{"group_id":"` + nk.group.Id + `","metadata":{"block_vpn_users":false}}`, `not json`} {
			_, err := applyRPC(applyCtx(applyTestKey), nk, p)
			require.Error(t, err, p)
			assert.Equal(t, 3, runtimeErrCode(t, err), p)
		}
		assert.Equal(t, 0, table.updates)
	})
}

// The settings in a good request land, the keys it did not send keep their stored
// value, and the top-level fields go where they belong.
func TestGuildSettingsApply_AppliesOnlyWhatWasSent(t *testing.T) {
	nk, gid, table := applyFixture(t, richStored)
	before := asMap(t, storedMetadata(t, nk.group.Metadata))

	out, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid",
		`"metadata":{"block_vpn_users":false,"audit_channel_id":"","fraud_score_threshold":55},"rules_text":"1. Be kind","name":"New name","open":true`))
	require.NoError(t, err)

	assert.Equal(t, 1, table.updates, "one metadata write")
	assert.Equal(t, 1, nk.groupUpdates, "one group row write")
	assert.Equal(t, "1. Be kind", storedRules(t, nk.rulesRPCNakama, gid))
	assert.Equal(t, "New name", nk.group.Name)

	after := asMap(t, storedMetadata(t, nk.group.Metadata))
	changed := map[string]bool{"block_vpn_users": true, "audit_channel_id": true, "fraud_score_threshold": true}
	for k, was := range before {
		if changed[k] {
			assert.NotEqual(t, string(was), string(after[k]), "%s should have changed", k)
			continue
		}
		assert.JSONEq(t, string(was), string(after[k]), "%s changed but was not sent", k)
	}
	var resp struct {
		GuildGroup map[string]json.RawMessage `json:"guild_group"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	assert.JSONEq(t, `false`, string(resp.GuildGroup["block_vpn_users"]))
	assert.JSONEq(t, `55`, string(resp.GuildGroup["fraud_score_threshold"]))
}

// A request with only top-level fields writes no metadata, and the reverse.
func TestGuildSettingsApply_OnlyTheSentPartsAreWritten(t *testing.T) {
	t.Run("rules only", func(t *testing.T) {
		nk, gid, table := applyFixture(t, richStored)
		_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"rules_text":"only rules"`))
		require.NoError(t, err)
		assert.Equal(t, 0, table.updates)
		assert.Equal(t, 0, nk.groupUpdates)
		assert.Equal(t, "only rules", storedRules(t, nk.rulesRPCNakama, gid))
	})
	t.Run("metadata only", func(t *testing.T) {
		nk, gid, table := applyFixture(t, richStored)
		_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"metadata":{"block_vpn_users":false}`))
		require.NoError(t, err)
		assert.Equal(t, 1, table.updates)
		assert.Equal(t, 0, nk.groupUpdates)
		assert.Equal(t, "old rules", storedRules(t, nk.rulesRPCNakama, gid))
	})
}

// NK-T9. The invite is stored only with a check that names this guild and this
// code. A guild id that is not the stored one, a code that is not the URL's, or no
// check at all, is refused and nothing is written.
func TestGuildSettingsApply_InviteCheck(t *testing.T) {
	const url = `"discord_invite_url":"https://discord.gg/abc-123"`
	check := func(code, guild string) string {
		return fmt.Sprintf(`"invite_check":{"code":%q,"discord_guild_id":%q,"expires_at":null,"approximate_member_count":412,"checked_at":"2026-12-02T09:00:00Z"}`, code, guild)
	}
	refused := map[string]string{
		"another guild":     `"metadata":{` + url + `},` + check("abc-123", "999"),
		"another code":      `"metadata":{` + url + `},` + check("zzz", "222"),
		"no check":          `"metadata":{` + url + `}`,
		"empty guild in it": `"metadata":{` + url + `},` + check("abc-123", ""),
	}
	for name, rest := range refused {
		t.Run("refused: "+name, func(t *testing.T) {
			nk, gid, table := applyFixture(t, richStored)
			_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", rest))
			require.Error(t, err)
			assert.Equal(t, 3, runtimeErrCode(t, err))
			assert.Equal(t, 0, table.updates)
			assert.Equal(t, 0, nk.groupUpdates)
			assert.Equal(t, "old rules", storedRules(t, nk.rulesRPCNakama, gid))
		})
	}

	t.Run("this guild and this code", func(t *testing.T) {
		nk, gid, table := applyFixture(t, richStored)
		_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"metadata":{`+url+`},`+check("abc-123", "222")))
		require.NoError(t, err)
		assert.Equal(t, 1, table.updates)
		assert.Equal(t, "https://discord.gg/abc-123", storedMetadata(t, nk.group.Metadata).DiscordInviteURL)
	})

	t.Run("clearing the invite needs no check", func(t *testing.T) {
		nk, gid, table := applyFixture(t, richStored)
		_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"metadata":{"discord_invite_url":""}`))
		require.NoError(t, err)
		assert.Equal(t, 1, table.updates)
		assert.Equal(t, "", storedMetadata(t, nk.group.Metadata).DiscordInviteURL)
	})

	t.Run("a save that leaves the invite alone needs no check", func(t *testing.T) {
		nk, gid, _ := applyFixture(t, richStored)
		_, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"metadata":{"listed_on_community_page":false}`))
		require.NoError(t, err)
		assert.Equal(t, "https://discord.gg/oldcode", storedMetadata(t, nk.group.Metadata).DiscordInviteURL)
	})
}

// NK-T10. The toggle the web has been sending: apply it, and the guild comes back
// with it at the top level. This is the drop FINDINGS §2 described, closed.
func TestGuildSettingsApply_ListedOnCommunityPageRoundTrip(t *testing.T) {
	nk, gid, _ := applyFixture(t, `{"guild_id":"222","owner_id":"owner-uid"}`)
	out, err := applyRPC(applyCtx(applyTestKey), nk, applyPayload(gid, "owner-uid", `"metadata":{"listed_on_community_page":true}`))
	require.NoError(t, err)
	assert.Contains(t, out, `"listed_on_community_page":true`)

	var resp struct {
		GuildGroup map[string]json.RawMessage `json:"guild_group"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &resp))
	assert.JSONEq(t, `true`, string(resp.GuildGroup["listed_on_community_page"]))

	// And it is what a later load reads.
	gg, err := GuildGroupLoad(context.Background(), nk, gid)
	require.NoError(t, err)
	assert.True(t, gg.ListedOnCommunityPage)
}

// One Info line per apply, with the actor, the guild and the key NAMES, and none
// of the values: the footer and the rules are free text.
func TestGuildSettingsApply_LogsKeyNamesNotValues(t *testing.T) {
	nk, gid, _ := applyFixture(t, richStored)
	logger := newCaptureLogger()
	_, err := GuildSettingsApplyRPC(applyCtx(applyTestKey), logger, nil, nk,
		applyPayload(gid, "owner-uid", `"metadata":{"suspension_dm_footer":"a secret-ish footer","block_vpn_users":false},"rules_text":"private rules text"`))
	require.NoError(t, err)

	var lines []captureLogEvent
	for _, e := range *logger.events {
		if e.level == "info" && e.msg == "Guild settings applied" {
			lines = append(lines, e)
		}
	}
	require.Len(t, lines, 1)
	f := lines[0].fields
	assert.Equal(t, "guild/settings/apply", f["op"])
	assert.Equal(t, "owner-uid", f["actor_user_id"])
	assert.Equal(t, gid, f["group_id"])
	assert.Equal(t, []string{"block_vpn_users", "rules_text", "suspension_dm_footer"}, f["keys"])
	for _, e := range *logger.events {
		line := fmt.Sprint(e.msg, e.fields)
		assert.NotContains(t, line, "secret-ish footer")
		assert.NotContains(t, line, "private rules text")
	}
}
