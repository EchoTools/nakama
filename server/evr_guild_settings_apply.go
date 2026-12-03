package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/heroiclabs/nakama-common/runtime"
)

// guild/settings/apply is how nevr-api, which has already checked the caller and
// validated the fields, asks nakama to change a guild's settings. Nakama stays the
// only writer of guild metadata. See docs/spec-guild-settings-apply.md.
//
// The request carries only the settings that changed. Metadata is decoded as a map
// of raw values, not into GroupMetadata: decoding into the struct is what loses
// "was this key sent?", and it is how listed_on_community_page was dropped without
// a word. A key outside guildSettingKeys is refused by name.

const (
	// maxSettingStringEntries is the most entries a list setting may hold.
	maxSettingStringEntries = 100
	// maxSettingStringEntryBytes is the longest entry of a list setting. They hold
	// feature names and Discord or Nakama user ids.
	maxSettingStringEntryBytes = 128
	// maxSuspensionDMFooterBytes bounds the footer of the suspension DM, which
	// goes into a Discord embed footer (2048 characters at most).
	maxSuspensionDMFooterBytes = 1024
	// maxAccountAgeDays is the largest account-age gate: ten years.
	maxAccountAgeDays = 3650
	// maxFraudScore is the top of the scale the IP-info providers report on:
	// ipapi gives 0 or 100, and IPQS documents fraud_score as 0 to 100.
	maxFraudScore = 100
	// minCreateRate and maxCreateRate bound create_command_rate_limit_per_minute
	// when it is on. The reader turns it into 60/rate seconds with an int
	// conversion, which a vanishingly small rate would overflow.
	minCreateRate = 0.01
	maxCreateRate = 1000
	// maxAvatarURLBytes is the size of the groups table's avatar_url column.
	maxAvatarURLBytes = 512
)

var (
	discordSnowflakeRE = regexp.MustCompile(`^[0-9]{17,20}$`)
	// discordInviteURLRE is the one form a stored invite takes. nevr-api writes it
	// from what it verified; nothing else is accepted.
	discordInviteURLRE = regexp.MustCompile(`^https://discord\.gg/([A-Za-z0-9-]{1,64})$`)
)

// guildSettingKeys is the allowlist of metadata keys guild/settings/apply will
// change, each with its validator. It is the keys the guild settings form shows,
// the two community-page keys, and the two inheritance keys of the Inheritance tab.
// Everything else in GroupMetadata is server-owned or set elsewhere (the ids, the
// role map, the matchmaking channels, the active features, the alt-notification
// time, the legacy age key, and the invite status) and is refused by name.
var guildSettingKeys = map[string]func(json.RawMessage) error{
	"listed_on_community_page":                 settingBool,
	"discord_invite_url":                       settingInviteURL,
	"minimum_discord_account_age_days":         settingInt(0, maxAccountAgeDays),
	"members_only_matchmaking":                 settingBool,
	"disable_create_command":                   settingBool,
	"log_alternate_accounts":                   settingBool,
	"moderators_have_gold_names":               settingBool,
	"enforcement_notice_channel_id":            settingSnowflake,
	"audit_channel_id":                         settingSnowflake,
	"error_channel_id":                         settingSnowflake,
	"command_channel_id":                       settingSnowflake,
	"server_reports_channel_id":                settingSnowflake,
	"block_vpn_users":                          settingBool,
	"fraud_score_threshold":                    settingInt(0, maxFraudScore),
	"allowed_features":                         settingStringList,
	"enable_enforcement_count_in_names":        settingBool,
	"negated_enforcer_ids":                     settingStringList,
	"reject_players_with_suspended_alternates": settingBool,
	"force_nick_to_ign":                        settingBool,
	"display_name_in_use_notifications":        settingBool,
	"enable_global_ping_for_servers":           settingBool,
	"create_command_rate_limit_per_minute":     settingCreateRate,
	"enable_server_embeds_command":             settingBool,
	"suspension_dm_footer":                     settingFooter,
	"suspension_inheritence_group_ids":         settingStringList,
	"suspension_inheritance_filters":           settingInheritanceFilters,
}

// hasControlChars reports whether v holds a control character: NUL, which the
// database refuses in jsonb and text and so would fail a write after others
// had landed, or any other control character that is not meant to be there.
// allowLayout permits tab, line feed and carriage return, for free text.
func hasControlChars(v string, allowLayout bool) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			if allowLayout && (r == '\t' || r == '\n' || r == '\r') {
				continue
			}
			return true
		}
	}
	return false
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// decodeSetting decodes raw into v and refuses null, which encoding/json would
// otherwise accept for any type and leave the zero value, silently resetting the
// setting.
func decodeSetting(raw json.RawMessage, v any) error {
	if isJSONNull(raw) {
		return errors.New("must not be null")
	}
	return json.Unmarshal(raw, v)
}

func settingBool(raw json.RawMessage) error {
	var v bool
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be true or false")
	}
	return nil
}

func settingSnowflake(raw json.RawMessage) error {
	var v string
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be a Discord channel id or an empty string")
	}
	if v != "" && !discordSnowflakeRE.MatchString(v) {
		return errors.New("must be a Discord channel id (17 to 20 digits) or an empty string")
	}
	return nil
}

func settingInt(lo, hi int64) func(json.RawMessage) error {
	return func(raw json.RawMessage) error {
		var n json.Number
		// json.Number would accept the string "30"; a number must be a number.
		if bytes.HasPrefix(bytes.TrimSpace(raw), []byte(`"`)) {
			return fmt.Errorf("must be a whole number from %d to %d", lo, hi)
		}
		if err := decodeSetting(raw, &n); err != nil {
			return fmt.Errorf("must be a whole number from %d to %d", lo, hi)
		}
		v, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil || v < lo || v > hi {
			return fmt.Errorf("must be a whole number from %d to %d", lo, hi)
		}
		return nil
	}
}

func settingCreateRate(raw json.RawMessage) error {
	var v float64
	if err := decodeSetting(raw, &v); err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return errors.New("must be a number")
	}
	if v != 0 && (v < minCreateRate || v > maxCreateRate) {
		return fmt.Errorf("must be 0 (off) or from %v to %v", minCreateRate, maxCreateRate)
	}
	return nil
}

func settingStringList(raw json.RawMessage) error {
	var v []string
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be a list of strings")
	}
	if len(v) > maxSettingStringEntries {
		return fmt.Errorf("must have at most %d entries", maxSettingStringEntries)
	}
	for _, e := range v {
		if e == "" || len(e) > maxSettingStringEntryBytes || hasControlChars(e, false) {
			return fmt.Errorf("entries must be 1 to %d bytes, with no control characters", maxSettingStringEntryBytes)
		}
	}
	return nil
}

func settingFooter(raw json.RawMessage) error {
	var v string
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be a string")
	}
	if len(v) > maxSuspensionDMFooterBytes {
		return fmt.Errorf("must be at most %d bytes", maxSuspensionDMFooterBytes)
	}
	if hasControlChars(v, true) {
		return errors.New("must not contain control characters")
	}
	return nil
}

func settingInviteURL(raw json.RawMessage) error {
	var v string
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be a string")
	}
	if v != "" && !discordInviteURLRE.MatchString(v) {
		return errors.New("must be https://discord.gg/<code> or an empty string")
	}
	return nil
}

func settingInheritanceFilters(raw json.RawMessage) error {
	var v map[string]SuspensionInheritanceFilter
	if err := decodeSetting(raw, &v); err != nil {
		return errors.New("must be an object of filters keyed by source group")
	}
	if len(v) > maxSettingStringEntries {
		return fmt.Errorf("must have at most %d entries", maxSettingStringEntries)
	}
	return nil
}

// applyGuildSettingsPatch overlays patch on md and leaves every key the patch did
// not name exactly as stored. It refuses, naming the key, anything outside
// guildSettingKeys and any value its validator rejects, and md is unchanged when
// it does.
//
// The merge is done on the JSON object: the stored metadata is marshalled to a
// map, the patch keys replace theirs, and the result is decoded back into a fresh
// struct that refuses unknown fields. Only the sent keys are validated: a stored
// value that predates a bound is not the caller's to fix.
func applyGuildSettingsPatch(md *GroupMetadata, patch map[string]json.RawMessage) error {
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		validate, ok := guildSettingKeys[key]
		if !ok {
			return fmt.Errorf("%s is not a guild setting that can be changed here", key)
		}
		if err := validate(patch[key]); err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
	}

	stored, err := json.Marshal(md)
	if err != nil {
		return fmt.Errorf("marshal stored metadata: %w", err)
	}
	merged := map[string]json.RawMessage{}
	if err := json.Unmarshal(stored, &merged); err != nil {
		return fmt.Errorf("read stored metadata: %w", err)
	}
	for k, v := range patch {
		merged[k] = v
	}
	mergedJSON, err := json.Marshal(merged)
	if err != nil {
		return fmt.Errorf("marshal merged metadata: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(mergedJSON))
	dec.DisallowUnknownFields()
	var next GroupMetadata
	if err := dec.Decode(&next); err != nil {
		return fmt.Errorf("merged metadata: %w", err)
	}

	// A guild that drops an inheritance link and does not say what happens to that
	// link's filter drops the filter with it, as guild/group/update has always
	// done. A filter the patch sets for a link that is not there is still refused.
	_, linksSent := patch["suspension_inheritence_group_ids"]
	_, filtersSent := patch["suspension_inheritance_filters"]
	if linksSent && !filtersSent {
		next.SuspensionInheritanceFilters = retainedInheritanceFilters(md.SuspensionInheritanceFilters, next.SuspensionInheritanceGroupIDs)
	}
	// Only when the patch touches them: a stored filter that predates a rule is not
	// the business of a save that sets something else.
	if linksSent || filtersSent {
		if err := next.ValidateSuspensionInheritanceFilters(); err != nil {
			return err
		}
	}
	// The age gate the guild enforces is the new key when it is above zero and the
	// legacy key otherwise (MinimumDiscordAccountAge). Setting the new key, to zero
	// included, retires the legacy one, or a guild that still carries it could not
	// turn the gate down.
	if _, ageSent := patch["minimum_discord_account_age_days"]; ageSent {
		next.LegacyMinimumAccountAgeDays = 0
	}
	*md = next
	return nil
}

// guildSettingsInviteCheck is what nevr-api learned from Discord about the invite
// it sends. Nakama does not call Discord here: it compares the guild the invite
// leads to with the one it holds, which is authoritative.
type guildSettingsInviteCheck struct {
	Code                   string     `json:"code"`
	DiscordGuildID         string     `json:"discord_guild_id"`
	ExpiresAt              *time.Time `json:"expires_at"`
	ApproximateMemberCount int        `json:"approximate_member_count"`
	CheckedAt              time.Time  `json:"checked_at"`
}

// GuildSettingsApplyRequest is the body of guild/settings/apply. Every member but
// the two ids is optional, and an absent member means unchanged.
type GuildSettingsApplyRequest struct {
	GroupID     string                     `json:"group_id"`
	ActorUserID string                     `json:"actor_user_id"`
	Metadata    map[string]json.RawMessage `json:"metadata"`
	RulesText   *string                    `json:"rules_text"`
	Open        *bool                      `json:"open"`
	Name        *string                    `json:"name"`
	Description *string                    `json:"description"`
	AvatarURL   *string                    `json:"avatar_url"`
	InviteCheck *guildSettingsInviteCheck  `json:"invite_check"`
}

func invalidArg(format string, args ...any) error {
	return runtime.NewError(fmt.Sprintf(format, args...), 3)
}

// checkInvite refuses a change of the invite that nevr-api did not verify against
// this guild. A save that does not change the invite sends no check, and a check
// with nothing to check is refused.
func checkInvite(req *GuildSettingsApplyRequest, gg *GuildGroup) error {
	var url string
	if raw, ok := req.Metadata["discord_invite_url"]; ok {
		_ = json.Unmarshal(raw, &url) // validated as a string by applyGuildSettingsPatch
	}
	if url == "" {
		if req.InviteCheck != nil {
			return invalidArg("invite_check is only valid with a discord_invite_url")
		}
		return nil
	}
	c := req.InviteCheck
	if c == nil {
		return invalidArg("discord_invite_url needs an invite_check")
	}
	code := discordInviteURLRE.FindStringSubmatch(url)[1] // the pattern was matched above
	if c.Code != code {
		return invalidArg("invite_check is for a different invite than discord_invite_url")
	}
	if c.DiscordGuildID == "" || c.DiscordGuildID != gg.GuildID {
		return invalidArg("the invite leads to a different Discord server")
	}
	return nil
}

func GuildSettingsApplyRPC(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, payload string) (string, error) {
	// Before anything is read or written. The http_key that reaches this RPC is
	// public, so this is the only thing that authenticates the caller.
	if !serviceKeyOK(ctx) {
		// No key material, and no request detail: this is reachable by anyone who
		// knows the public http_key, so a probe should be visible and nothing more.
		logger.WithField("rpc_id", "guild/settings/apply").Warn("guild/settings/apply refused: missing or wrong service key")
		return "", runtime.NewError("unauthenticated", 16)
	}

	var req GuildSettingsApplyRequest
	dec := json.NewDecoder(bytes.NewReader([]byte(payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return "", invalidArg("invalid request payload: %v", err)
	}
	if req.GroupID == "" || req.ActorUserID == "" {
		return "", invalidArg("group_id and actor_user_id are required")
	}

	gg, err := GuildGroupLoad(ctx, nk, req.GroupID)
	if err != nil {
		return "", runtime.NewError("guild group not found", 5)
	}

	// Defence in depth: nevr-api has checked the actor, and nakama checks again
	// against its own view of the guild. This catches a caller that checked one
	// guild and applied to another. It does not stop a leaked service key, which
	// can name any actor.
	if !canManageGuild(ctx, logger, nk, guildPermissionSourceOrNil(), gg, req.ActorUserID) {
		return "", runtime.NewError("permission denied: only a guild admin can update the guild", 7)
	}

	// Everything is checked before the first write, so a refused request changes
	// nothing.
	top := &GuildGroupUpdateRequest{GroupID: req.GroupID, Open: req.Open, RulesText: req.RulesText}
	var keys []string
	for k := range req.Metadata {
		keys = append(keys, k)
	}
	if len(req.Metadata) > 0 {
		dry := gg.GroupMetadata
		if err := applyGuildSettingsPatch(&dry, req.Metadata); err != nil {
			return "", invalidArg("%v", err)
		}
	}
	if err := checkInvite(&req, gg); err != nil {
		return "", err
	}
	// Name, description and avatar: an empty value means unchanged, as it does
	// for guild/group/update (GroupUpdate treats "" as not updated).
	if req.Name != nil {
		if utf8.RuneCountInString(*req.Name) > maxGroupTextLength {
			return "", invalidArg("name must be at most %d characters", maxGroupTextLength)
		}
		if hasControlChars(*req.Name, false) {
			return "", invalidArg("name must not contain control characters")
		}
		top.Name = *req.Name
		if top.Name != "" {
			keys = append(keys, "name")
		}
	}
	if req.Description != nil {
		if utf8.RuneCountInString(*req.Description) > maxGroupTextLength {
			return "", invalidArg("description must be at most %d characters", maxGroupTextLength)
		}
		if hasControlChars(*req.Description, true) {
			return "", invalidArg("description must not contain control characters")
		}
		top.Description = *req.Description
		if top.Description != "" {
			keys = append(keys, "description")
		}
	}
	if req.AvatarURL != nil {
		if len(*req.AvatarURL) > maxAvatarURLBytes {
			return "", invalidArg("avatar_url must be at most %d bytes", maxAvatarURLBytes)
		}
		if hasControlChars(*req.AvatarURL, false) {
			return "", invalidArg("avatar_url must not contain control characters")
		}
		top.AvatarURL = *req.AvatarURL
		if top.AvatarURL != "" {
			keys = append(keys, "avatar_url")
		}
	}
	if req.Open != nil {
		keys = append(keys, "open")
	}
	if req.RulesText != nil && hasControlChars(*req.RulesText, true) {
		return "", invalidArg("rules_text must not contain control characters")
	}
	rulesChanged, err := applyRulesTextUpdate(gg, top)
	if err != nil {
		return "", invalidArg("%v", err)
	}
	if rulesChanged {
		keys = append(keys, "rules_text")
	}
	if len(keys) == 0 {
		return "", invalidArg("nothing to change")
	}
	slices.Sort(keys)

	// The metadata is written first: it is the one write that can still be refused,
	// because it is applied again to the value stored now, under the guild's lock.
	if len(req.Metadata) > 0 {
		var invalid error
		md, err := guildMetadataUpdate(ctx, nk, req.GroupID, func(md *GroupMetadata) error {
			invalid = applyGuildSettingsPatch(md, req.Metadata)
			return invalid
		})
		if err != nil {
			if invalid != nil {
				return "", invalidArg("%v", invalid)
			}
			logger.WithField("error", err).Error("Failed to save guild settings")
			return "", runtime.NewError("failed to save metadata", 13)
		}
		gg.GroupMetadata = *md
	}

	if update := buildGroupUpdateInput(gg, top); update != nil {
		if err := nk.GroupUpdate(ctx, req.GroupID, SystemUserID, update.Name, "", update.LangTag, update.Description, update.AvatarURL, update.Open, nil, int(gg.Group.MaxCount)); err != nil {
			return "", runtime.NewError("failed to update group", 13)
		}
	}

	if rulesChanged {
		if err := StorableWrite(ctx, nk, ServiceSettings().DiscordBotUserID, gg.State); err != nil {
			logger.WithField("error", err).Error("Failed to save guild rules text")
			return "", runtime.NewError("failed to save rules", 13)
		}
		if registry := guildMetadataRegistry(); registry != nil {
			registry.AddKeepingMetadata(gg)
		}
	}

	// The names of what changed, never the values: the footer and the rules are
	// free text.
	logger.WithFields(map[string]interface{}{
		"op":            "guild/settings/apply",
		"actor_user_id": req.ActorUserID,
		"group_id":      req.GroupID,
		"keys":          keys,
	}).Info("Guild settings applied")

	return guildGroupResponse(ctx, nk, req.GroupID)
}
