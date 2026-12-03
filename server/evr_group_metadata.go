package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type GroupMetadata struct {
	GuildID string `json:"guild_id"` // The guild ID
	OwnerID string `json:"owner_id"` // The owner ID
	// MinimumDiscordAccountAgeDays is the minimum age of the DISCORD account,
	// measured from the snowflake, to play on this guild's sessions.
	//
	// Read it through MinimumDiscordAccountAge(), never directly -- see
	// LegacyMinimumAccountAgeDays below.
	MinimumDiscordAccountAgeDays int `json:"minimum_discord_account_age_days"`

	// LegacyMinimumAccountAgeDays carries the original key for the field above.
	//
	// The old name was `minimum_account_age_days`, which does not say WHICH
	// account -- and that ambiguity is exactly how the Discord-versus-EchoVR
	// confusion in #516 stayed invisible for as long as it did. The Go field is
	// renamed; the stored key could not simply follow it.
	//
	// Renaming a key in place resets it to zero for every guild that had it
	// set, and zero on an age gate means the gate is OFF. A rename that
	// silently disables a security control on the guilds already using it is a
	// fail-open, so this field keeps reading the old key and
	// MinimumDiscordAccountAge() prefers whichever is set.
	//
	// Deprecated: write MinimumDiscordAccountAgeDays. This exists only so
	// existing guild metadata keeps working until it is rewritten.
	LegacyMinimumAccountAgeDays int `json:"minimum_account_age_days,omitempty"`

	// MinimumNakamaAccountAgeDays gates on the age of the EchoVR account itself,
	// which MinimumDiscordAccountAgeDays does not: that one reads the Discord
	// snowflake, so a fresh burner created on an aged Discord account passes it
	// unchanged. See #516.
	//
	// Zero means off, and off is the default, because this gate is not a
	// strictly better version of the Discord one -- it rejects genuinely new
	// EchoVR players who happen to have long-standing Discord accounts, which
	// is a real population and not the one it is aimed at. Guilds opt in.
	//
	// The two are independent and both apply when both are set: an account must
	// clear whichever gates the guild has enabled.
	MinimumNakamaAccountAgeDays          int               `json:"minimum_nakama_account_age_days"`
	EnableMembersOnlyMatchmaking         bool              `json:"members_only_matchmaking"`      // Restrict matchmaking to members only (when this group is the active one)
	DisableCreateCommand                 bool              `json:"disable_create_command"`        // Disable the public allocate command
	LogAlternateAccounts                 bool              `json:"log_alternate_accounts"`        // Log alternate accounts
	EnforcersHaveGoldNames               bool              `json:"moderators_have_gold_names"`    // Enforcers have gold display names
	RoleMap                              GuildGroupRoles   `json:"roles"`                         // The roles text displayed on the main menu
	MatchmakingChannelIDs                map[string]string `json:"matchmaking_channel_ids"`       // The matchmaking channel IDs
	EnforcementNoticeChannelID           string            `json:"enforcement_notice_channel_id"` // The enforcement notice channel
	AuditChannelID                       string            `json:"audit_channel_id"`              // The audit channel
	ErrorChannelID                       string            `json:"error_channel_id"`              // The error channel
	SessionsChannelID                    string            `json:"sessions_channel_id"`           // The sessions channel
	CommandChannelID                     string            `json:"command_channel_id"`            // The command channel
	ServerReportsChannelID               string            `json:"server_reports_channel_id"`     // The server reports channel for issue reporting
	BlockVPNUsers                        bool              `json:"block_vpn_users"`               // Block VPN users
	FraudScoreThreshold                  int               `json:"fraud_score_threshold"`         // The fraud score threshold
	AllowedFeatures                      []string          `json:"allowed_features"`              // Allowed features
	AllowedLevels                        []string          `json:"allowed_levels"`                // Allowed match/map levels (token strings); empty = no restriction
	ActiveFeatures                       []string          `json:"active_features,omitempty"`     // Active feature plugins sent to clients at login
	AlternateAccountNotificationExpiry   time.Time         `json:"alt_notification_threshold"`    // Show alternate notifications newer than this time.
	EnableEnforcementCountInNames        bool              `json:"enable_enforcement_count_in_names"`
	NegatedEnforcerIDs                   []string          `json:"negated_enforcer_ids"`                        // Enforcers that are not allowed to enforce this group
	RejectPlayersWithSuspendedAlternates bool              `json:"reject_players_with_suspended_alternates"`    // Reject players with suspended alternate accounts
	SuspensionInheritanceGroupIDs        []string          `json:"suspension_inheritence_group_ids"`            // Groups that this group inherits suspensions from
	DisplayNameForceNickToIGN            bool              `json:"force_nick_to_ign"`                           // Force nicknames to be the same as the in-game name
	DisplayNameInUseNotifications        bool              `json:"display_name_in_use_notifications"`           // Display name in use notification on nick change
	EnableGlobalPingForServers           bool              `json:"enable_global_ping_for_servers"`              // Enable global ping for servers (they will be in all pools for ping checks)
	CreateCommandRateLimitPerMinute      float64           `json:"create_command_rate_limit_per_minute"`        // Rate limit for /create command (max creates per minute), 0 = disabled
	CreateCommandExcludedModes           []string          `json:"create_command_excluded_modes"`               // Explicitly excluded /create modes for this guild group
	CreateCommandMaxPlayersByMode        map[string]int    `json:"create_command_max_players_by_mode"`          // Max online players (per mode) before /create is disabled for non-privileged users (0 = no limit)
	EnableServerEmbedsCommand            bool              `json:"enable_server_embeds_command"`                // Enable /show command for allocators to see server status embeds
	DefaultBlockMinutes                  int               `json:"default_block_minutes,omitempty"`             // Default match block duration in minutes (default: 50)
	PublicArenaRoundLengthSeconds        int               `json:"public_arena_round_length_seconds,omitempty"` // Public Arena round length in seconds (default: 480)

	MaintenanceMinutes int `json:"maintenance_minutes,omitempty"` // Maintenance window duration in minutes (default: 10)

	RestrictEnforcerNoteVisibility bool `json:"restrict_enforcer_note_visibility"` // Enforcers only see notes on their own records; auditors see all

	// SuspensionInheritanceFilters narrows each inheritance link, keyed by source
	// group ID. A source with no entry is inherited in full.
	SuspensionInheritanceFilters map[string]SuspensionInheritanceFilter `json:"suspension_inheritance_filters,omitempty"`

	KickPlayerAllowPrivates  *bool    `json:"kick_player_allow_privates"`           // Default allow_privates for /kick-player suspensions (default: true)
	EnforceEarlyQuitPenalty  *bool    `json:"enforce_early_quit_penalty,omitempty"` // Enforce early quit penalties (default: false)
	LoadoutCommandUsernames  []string `json:"loadout_command_usernames"`            // Discord usernames allowed to use /loadout (legacy, prefer IDs)
	LoadoutCommandDiscordIDs []string `json:"loadout_command_user_ids"`             // Discord user IDs allowed to use /loadout
	SuspensionDMFooter       string   `json:"suspension_dm_footer"`                 // Custom footer for suspension DM notifications; empty = default footer

	// ListedOnCommunityPage is the guild admin's wish to appear on the
	// echovrce.com community page. It is intent only: nothing here lists the
	// guild, and nothing reads it yet.
	ListedOnCommunityPage bool `json:"listed_on_community_page"`
	// DiscordInviteURL is the guild's Discord invite in canonical form,
	// https://discord.gg/<code>, or empty. guild/settings/apply refuses a value
	// that is not that form or that its caller did not verify leads to this guild.
	DiscordInviteURL string `json:"discord_invite_url,omitempty"`
}

// PublicArenaRoundLength returns the configured public Arena round length,
// defaulting to eight minutes when unset or invalid.
func (g *GroupMetadata) PublicArenaRoundLength() time.Duration {
	if g != nil && g.PublicArenaRoundLengthSeconds > 0 {
		seconds := min(g.PublicArenaRoundLengthSeconds, MaxPublicArenaRoundLengthSeconds)
		return time.Duration(seconds) * time.Second
	}
	return DefaultPublicArenaRoundDuration
}

const MaxPublicArenaRoundLengthSeconds = 1800

func NewGuildGroupMetadata(guildID string) *GroupMetadata {
	return &GroupMetadata{
		GuildID:               guildID,
		MatchmakingChannelIDs: make(map[string]string),
		AllowedFeatures:       make([]string, 0),
		AllowedLevels:         make([]string, 0),
		CreateCommandMaxPlayersByMode: map[string]int{
			"echo_arena":          0,
			"echo_combat":         0,
			"echo_arena_private":  0,
			"echo_combat_private": 0,
			"social_2.0_private":  0,
		},
	}
}

// MinimumDiscordAccountAge returns the configured minimum Discord account age
// in days, 0 meaning no gate.
//
// It reads the current key and falls back to the legacy one, because guild
// metadata written before the rename still carries `minimum_account_age_days`
// and a gate that reads only the new key would report 0 -- i.e. disabled -- for
// exactly the guilds that had bothered to configure it.
//
// This lives on an accessor rather than in GroupMetadataLoad because
// GroupMetadata is unmarshalled from more than one place; a migration wired
// into one loader is a migration the other loaders skip.
func (g *GroupMetadata) MinimumDiscordAccountAge() int {
	if g.MinimumDiscordAccountAgeDays > 0 {
		return g.MinimumDiscordAccountAgeDays
	}
	return g.LegacyMinimumAccountAgeDays
}

// IsPrivate returns true if the group is private, meaning it has members-only matchmaking enabled.
func (g *GroupMetadata) IsPrivate() bool {
	return g.EnableMembersOnlyMatchmaking
}

// AllowsLevel reports whether an explicitly specified level is permitted by the
// guild's map allowlist.
//
// An empty or nil AllowedLevels allowlist imposes no restriction. An
// unspecified or unloaded level (i.e. no explicit map choice) is always
// permitted, deferring to the caller's default selection. Otherwise the level's
// token must be named in the allowlist.
func (g *GroupMetadata) AllowsLevel(level evr.Symbol) bool {
	if g == nil || len(g.AllowedLevels) == 0 {
		return true
	}
	if level == evr.LevelUnspecified || level == evr.LevelUnloaded {
		return true
	}
	for _, token := range g.AllowedLevels {
		if evr.ToSymbol(token) == level {
			return true
		}
	}
	return false
}

func (g *GroupMetadata) GetDefaultBlockMinutes() int {
	if g.DefaultBlockMinutes <= 0 {
		return 50
	}
	return g.DefaultBlockMinutes
}

func (g *GroupMetadata) GetMaintenanceMinutes() int {
	if g.MaintenanceMinutes <= 0 {
		return 10
	}
	return g.MaintenanceMinutes
}

func (g *GroupMetadata) GetKickPlayerAllowPrivates() bool {
	if g.KickPlayerAllowPrivates == nil {
		return true
	}
	return *g.KickPlayerAllowPrivates
}

// GetEnforceEarlyQuitPenalty returns whether the guild has opted in to
// server-side early quit enforcement. Defaults to false when unset.
//
// The `g == nil` guard only protects a genuinely nil *GroupMetadata. It does NOT
// protect a nil *GuildGroup: GroupMetadata is embedded by value, so
// gg.GetEnforceEarlyQuitPenalty() evaluates &gg.GroupMetadata before entering
// this body and panics on a nil gg. Callers holding a *GuildGroup must nil-check
// it themselves (see earlyQuitEnforcementEnabled).
func (g *GroupMetadata) GetEnforceEarlyQuitPenalty() bool {
	if g == nil || g.EnforceEarlyQuitPenalty == nil {
		return false
	}
	return *g.EnforceEarlyQuitPenalty
}

func (g *GroupMetadata) MarshalMap() map[string]any {
	m := make(map[string]any)
	data, _ := json.Marshal(g)
	_ = json.Unmarshal(data, &m)
	return m
}

func (g *GroupMetadata) MarshalToMap() (map[string]interface{}, error) {

	guildGroupBytes, err := json.Marshal(g)
	if err != nil {
		return nil, err
	}

	var guildGroupMap map[string]interface{}
	err = json.Unmarshal(guildGroupBytes, &guildGroupMap)
	if err != nil {
		return nil, err
	}

	return guildGroupMap, nil
}

func GroupMetadataLoad(ctx context.Context, db *sql.DB, groupID string) (*GroupMetadata, error) {
	// Look for an existing account.
	query := "SELECT metadata FROM groups WHERE id = $1"
	var dbGuildMetadataJSON string
	var found = true
	var err error
	if err = db.QueryRowContext(ctx, query, groupID).Scan(&dbGuildMetadataJSON); err != nil {
		if err == sql.ErrNoRows {
			found = false
		} else {
			return nil, fmt.Errorf("error finding guild metadata: %w", err)
		}
	}
	if !found {
		return nil, status.Error(codes.NotFound, "guild ID not found")
	}

	metadata := &GroupMetadata{}
	if err := json.Unmarshal([]byte(dbGuildMetadataJSON), metadata); err != nil {
		return nil, status.Error(codes.Internal, "error unmarshalling guild metadata")
	}
	return metadata, nil
}

func GroupMetadataSave(ctx context.Context, db *sql.DB, groupID string, metadata *GroupMetadata) error {
	if metadata == nil {
		return status.Error(codes.InvalidArgument, "metadata must not be nil")
	}

	// Load existing metadata to preserve immutable fields (GuildID, OwnerID).
	// These fields are set during group creation and ownership transfer and
	// must never be overwritten by a caller passing stale or zeroed values.
	existing, err := GroupMetadataLoad(ctx, db, groupID)
	if err != nil {
		return fmt.Errorf("error loading existing metadata before save: %w", err)
	}

	if metadata.GuildID == "" {
		metadata.GuildID = existing.GuildID
	} else if existing.GuildID != "" && metadata.GuildID != existing.GuildID {
		return fmt.Errorf("cannot change guild_id (have %q, got %q)", existing.GuildID, metadata.GuildID)
	}

	if metadata.OwnerID == "" {
		metadata.OwnerID = existing.OwnerID
	}

	query := "UPDATE groups SET update_time = now(), metadata = $1 WHERE id = $2"
	metadataJSON, err := json.Marshal(metadata)
	if err != nil {
		return status.Error(codes.Internal, "error marshalling guild metadata")
	}
	if _, err := db.ExecContext(ctx, query, string(metadataJSON), groupID); err != nil {
		return fmt.Errorf("error saving guild metadata: %w", err)
	}
	return nil
}
