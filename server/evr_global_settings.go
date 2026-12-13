package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/heroiclabs/nakama-common/runtime"
	"go.uber.org/atomic"
)

const (
	ServiceSettingsStorageCollection = "Global"
	ServiceSettingStorageKey         = "settings"
)

var serviceSettings = atomic.NewPointer((*ServiceSettingsData)(nil))

// serviceSettingsLoaded is closed by the first successful ServiceSettingsLoad,
// the read of the stored Global/settings record. Work started before that
// load, such as the CGNAT startup cleanup, waits on it rather than reading the
// zero struct ServiceSettings() returns until then.
//
// It is marked by ServiceSettingsLoad and not by every ServiceSettingsUpdate,
// as a precaution: the Discord READY handler and the status loop update a copy
// of the current settings, so if either ran before the load it would publish
// the zero struct's values and a waiter would take them for the stored ones.
// Today neither can: the Discord session opens (evr_pipeline.go, dg.Open)
// after NewEvrPipeline's first load. Marking at the load keeps the signal
// right if that ordering ever changes.
var serviceSettingsLoaded = newSettingsLoadedSignal()

// settingsLoadedSignal is a channel closed once, however many loads follow.
type settingsLoadedSignal struct {
	once sync.Once
	ch   chan struct{}
}

func newSettingsLoadedSignal() *settingsLoadedSignal {
	return &settingsLoadedSignal{ch: make(chan struct{})}
}

func (s *settingsLoadedSignal) mark() { s.once.Do(func() { close(s.ch) }) }

func (s *settingsLoadedSignal) done() <-chan struct{} { return s.ch }

// ServiceSettings returns the current service settings, never nil.
// Callers can safely access fields without nil checks.
func ServiceSettings() *ServiceSettingsData {
	if s := serviceSettings.Load(); s != nil {
		return s
	}
	return &ServiceSettingsData{}
}

func ServiceSettingsUpdate(data *ServiceSettingsData) {
	serviceSettings.Store(data)
	if data != nil {
		if d := GetCGNATDetector(); d != nil {
			d.UpdateSettings(data.CGNAT)
		}
	}
}

// RatingDefaults contains the default values for skill ratings
type RatingDefaults struct {
	Z     int     `json:"z"`     // Number of standard deviations for ordinal calculation
	Mu    float64 `json:"mu"`    // Initial mean skill rating
	Sigma float64 `json:"sigma"` // Initial uncertainty (standard deviation)
	Tau   float64 `json:"tau"`   // Dynamics factor - prevents sigma from dropping too low
}

// SkillRatingSettings contains configuration for skill-based matchmaking ratings
type SkillRatingSettings struct {
	Defaults RatingDefaults `json:"defaults"` // Default rating values

	// TeamStatMultipliers are used for team-based rating calculations
	// Keys should match the JSON field names from evr.MatchTypeStats
	// Example: {"Points": 1.0, "Assists": 2.0, "Saves": 3.0, "Passes": 1.0, "ShotsOnGoal": -1.0}
	TeamStatMultipliers map[string]float64 `json:"team_stat_multipliers"`

	// PlayerStatMultipliers are used for individual player rating calculations
	// Uses a simpler formula focused on personal contribution
	// Example: {"Points": 1.0, "Assists": 1.0, "Saves": 2.0}
	PlayerStatMultipliers map[string]float64 `json:"player_stat_multipliers"`

	// WinningTeamBonus is added to winning team players' scores before rating calculation
	WinningTeamBonus float64 `json:"winning_team_bonus"`
}

type ServiceSettingsData struct {
	LinkInstructions                  string                    `json:"link_instructions"`     // Instructions for linking the headset
	DisableLoginMessage               string                    `json:"disable_login_message"` // Disable the login, and show this message
	ServiceGuildID                    string                    `json:"service_guild_id"`      // Central/Support guild ID
	DisableStatisticsUpdates          bool                      `json:"disable_statistics_updates"`
	PruneSettings                     PruneSettings             `json:"prune_settings"` // Settings for pruning Discord guilds and Nakama groups
	SkillRating                       SkillRatingSettings       `json:"skill_rating"`   // Skill rating configuration
	Matchmaking                       GlobalMatchmakingSettings `json:"matchmaking"`
	RemoteLogFilters                  map[string][]string       `json:"remote_logs_filter"` //	Ignore remote logs from specific servers
	ReportURL                         string                    `json:"report_url"`         // URL to report issues
	ServiceAuditChannelID             string                    `json:"service_audit_channel_id"`
	ServiceSessionsChannelID          string                    `json:"service_sessions_channel_id"` // Service-wide sessions channel
	ServiceDebugChannelID             string                    `json:"service_debug_channel_id"`
	GlobalErrorChannelID              string                    `json:"service_error_channel_id"`
	CommandLogChannelID               string                    `json:"service_command_log_channel_id"`
	DiscordBotUserID                  string                    `json:"discord_bot_user_id"`
	KickPlayersWithDisabledAlternates bool                      `json:"kick_players_with_disabled_alts"` // Kick players with disabled alts
	// RejectDisabledAlternatesOnMachineMatch refuses the LOGIN, rather than
	// admitting the session and kicking it 1-4 minutes later, when the account
	// shares a full machine fingerprint with a currently-disabled account.
	//
	// Narrow on purpose: only the machine fingerprint, and only a specific one
	// (commodity headset profiles and degenerate all-empty profiles are
	// excluded, since those are buckets rather than keys). IP and HMD serial do
	// NOT trigger it -- they are rotated trivially, and a shared IP is a
	// household, not a person.
	//
	// OFF, AND IT STAYS OFF UNLESS THE SERVICE OWNER SAYS OTHERWISE. The
	// existing delayed kick is deliberate and is not a placeholder for this.
	// Do not enable this, and do not change the kick timing, without asking
	// first. See #516.
	RejectDisabledAlternatesOnMachineMatch bool   `json:"reject_disabled_alts_on_machine_match"`
	VRMLEntitlementNotifyChannelID         string `json:"vrml_entitlement_notify_channel_id"`
	VRMLOutageMode                         bool   `json:"vrml_outage_mode"` // Disable live VRML API calls and rely on cached data only.
	EnableContinuousGameserverHealthCheck  bool   `json:"enable_continuous_gameserver_health_check"`
	DisplayNameInUseNotifications          bool   `json:"display_name_in_use_notifications"` // Display name in use notifications
	EnableSessionDebug                     bool   `json:"enable_session_debug"`
	// RequestGuildMembersIntent asks Discord for the privileged GUILD_MEMBERS
	// intent and uses member gateway events. Off by default: members are synced
	// over REST instead. Changing it takes effect after a process restart.
	RequestGuildMembersIntent bool `json:"request_guild_members_intent"`
	version                   string
	serviceStatusMessage      string
	PingServerBeforeJoin      bool          `json:"ping_server_before_join"`   // Ping the server before joining to measure latency
	EnableVibinatorsGravity   bool          `json:"enable_vibinators_gravity"` // Novelty: redirect social-lobby echo_arena matchmakers toward vibinator's echo_combat
	UseQuestEncoderFlags      bool          `json:"use_quest_encoder_flags"`   // Send Quest-shifted encoder flag bit layout in LobbySessionSuccessv5 for standalone clients
	CGNAT                     CGNATSettings `json:"cgnat"`
	// CFConnectingIPBlocking selects how CF-Connecting-IP is treated. false, the default, is log/warn:
	// the client address is resolved exactly as before the Cloudflare check, and a WARN is logged
	// wherever the check would ignore the header. true is blocking: the header is ignored unless the
	// TCP peer is a published Cloudflare address. Read per session, so a change needs no restart.
	CFConnectingIPBlocking bool `json:"cf_connecting_ip_blocking"`

	// CDNManifestURL is the zstd-compressed nevr CDN manifest (every label, the runtime and the levels). A
	// session may use its levels beyond the shipped ones. Empty means DefaultCDNManifestURL (the alpha channel).
	CDNManifestURL string `json:"cdn_manifest_url"`

	// BlockedQuestVersions refuses the login of a standalone Quest client whose nevr_identity.version (leading
	// "v" ignored) is listed, unless the account is a Global Operator or Global Developer. Empty changes nothing.
	// PCVR clients are never refused by it.
	BlockedQuestVersions []string `json:"blocked_quest_versions"`
	// BlockedQuestVersionsMessage is what a refused Quest login is shown. Empty uses a default.
	BlockedQuestVersionsMessage string `json:"blocked_quest_versions_message"`
}

// CGNATSettings configures detection of CGNAT and shared-IP providers
// to prevent false-positive alt account linking.
type CGNATSettings struct {
	CIDRs                     []string `json:"cidrs"`                      // CIDR ranges known to be CGNAT (e.g. "100.64.0.0/10")
	CommodityProfilePrefixes  []string `json:"commodity_profile_prefixes"` // SystemProfile prefixes for commodity hardware (e.g. "Meta Quest 3::")
	HeuristicEnabled          bool     `json:"heuristic_enabled"`          // Enable heuristic CGNAT detection (warns moderators only)
	HeuristicAccountThreshold int      `json:"heuristic_threshold"`        // Accounts per IP to trigger warning
	HeuristicWindowDays       int      `json:"heuristic_window_days"`      // Time window for heuristic in days
	CleanupOnStartup          bool     `json:"cleanup_on_startup"`         // Run retroactive cleanup on server startup (default false)
}

type PruneSettings struct {
	LeaveOrphanedGuilds bool `json:"leave_orphan_guilds"` // Prune Discord guilds that do not have a corresponding Nakama group

	// DeleteOrphanedGroups arms the DELETE of Nakama groups that have no
	// corresponding Discord guild.
	//
	// NOTE THE KEY: it is `leave_orphan_groups`, not `delete_orphan_groups`.
	// The name is wrong -- this flag deletes groups, it does not leave them --
	// and it is one character away from `leave_orphan_guilds` above, which is a
	// different setting. Read it carefully when editing settings by hand.
	//
	// The key is kept deliberately and MUST NOT be renamed in place.
	// ServiceSettingsLoad reads the settings object from storage and, on a
	// process's first load, writes the whole struct straight back (see below,
	// ~line 281) via json.Marshal with no omitempty. A rename would therefore
	// not just stop reading a deployment's stored `leave_orphan_groups` -- the
	// write-back on that same boot would re-serialize the object without it,
	// destroying the operator's configured value with no record left to migrate
	// from. The field falls back to false, which is the safe direction for a
	// delete, but the configuration is gone.
	//
	// Renaming it safely needs a migration: read both keys for at least one
	// release, write both, and only then drop the old one.
	// TestPruneSettingsWireKeysAreLoadBearing fails if this key changes.
	DeleteOrphanedGroups bool `json:"leave_orphan_groups"`

	SafetyLimit int `json:"safety_limit"` // The maximum number of orphaned groups or guilds that can be deleted/left before the pruning operation is aborted
	// ReportOnly makes a prune pass perform NO writes at all: no orphan-guild
	// repair, no guild leaves, no group deletes. It overrides the two flags
	// above, so it is the operator's single freeze switch during an incident.
	//
	// It defaults to false, which preserves this server's long-standing
	// behaviour: the non-destructive repair pass -- re-running guildSync for a
	// member guild that has no Nakama group -- runs on every tick regardless of
	// the two prune flags. That pass is the only thing that can ever heal a
	// guild whose join-time sync failed, because gateway Guild Create events
	// are not replayed on reconnect. Turning the repair off therefore requires
	// accepting that no writes happen at all, which is exactly what an operator
	// freezing writes wants; there is deliberately no way to disable the repair
	// while leaving group deletes armed.
	ReportOnly bool `json:"report_only"`
}

type GlobalMatchmakingSettings struct {
	DisableMatchmaker              bool                    `json:"disable_matchmaker"`                  // Completely disable matchmaker — tickets are rejected immediately
	MatchmakingTimeoutSecs         int                     `json:"matchmaking_timeout_secs"`            // The matchmaking timeout
	FailsafeTimeoutSecs            int                     `json:"failsafe_timeout_secs"`               // The failsafe timeout
	FallbackTimeoutSecs            int                     `json:"fallback_timeout_secs"`               // The fallback timeout
	MaxMatchmakingTickets          int                     `json:"max_matchmaking_tickets"`             // Maximum number of matchmaking tickets allowed per interval (default 24)
	DisableArenaBackfill           bool                    `json:"disable_arena_backfill"`              // Disable backfilling for arena matches
	ArenaBackfillMaxAgeSecs        int                     `json:"arena_backfill_max_age_secs"`         // Maximum age of arena matches to backfill (default 270s)
	QueryAddons                    QueryAddons             `json:"query_addons"`                        // Additional queries to add to matchmaking queries
	MaxServerRTT                   int                     `json:"max_server_rtt"`                      // The maximum RTT to allow
	EnableSBMM                     bool                    `json:"enable_skill_based_mm"`               // Disable SBMM
	EnableDivisions                bool                    `json:"enable_divisions"`                    // Enable divisions
	GreenDivisionMaxAccountAgeDays int                     `json:"green_division_max_account_age_days"` // The maximum account age to be in the green division
	EnableEarlyQuitPenalty         bool                    `json:"enable_early_quit_penalty"`           // Disable early quit penalty
	SilentEarlyQuitSystem          bool                    `json:"silent_early_quit_system"`            // Disable Discord DM notifications for tier changes
	DisableEarlyQuitAutoReport     bool                    `json:"disable_early_quit_auto_report"`      // Disable the auto-report at max early quit penalty (on by default)
	EarlyQuitTier1Threshold        *int32                  `json:"early_quit_tier1_threshold"`          // Penalty level threshold for Tier 1 (good standing). Players with penalty <= threshold stay in Tier 1. Nil means not configured.
	EarlyQuitTier2Threshold        *int32                  `json:"early_quit_tier2_threshold"`          // Penalty level threshold for Tier 2 (reserved for future Tier 3+ implementation). Nil means not configured.
	ServerSelection                ServerSelectionSettings `json:"server_selection"`                    // The server selection settings
	EnableOrdinalRange             bool                    `json:"enable_ordinal_range"`                // Enable ordinal range
	RatingRange                    float64                 `json:"rating_range"`                        // The rating range
	MatchmakingTicketsUseMu        bool                    `json:"sbmm_matchmaking_tickets_use_mu"`     // Use Mu instead of Ordinal for matchmaking tickets
	BackfillQueriesUseMu           bool                    `json:"sbmm_backfill_queries_use_mu"`        // Use Mu instead of Ordinal for backfill queries
	MatchmakerUseMu                bool                    `json:"sbmm_matchmaker_use_mu"`              // Use Mu instead of Ordinal for matchmaker player MMR values
	BackfillMinTimeSecs            int                     `json:"backfill_min_time_secs"`              // Minimum time in seconds before backfilling a player to a match
	SBMMMinPlayerCount             int                     `json:"sbmm_min_player_count"`               // Minimum player count to enable skill-based matchmaking
	PartySkillBoostPercent         float64                 `json:"party_skill_boost_percent"`           // Boost party effective skill by this percentage (e.g., 0.10 = 10%) to account for coordination advantage
	EnableRosterVariants           bool                    `json:"enable_roster_variants"`              // Generate multiple roster variants (balanced/stacked) for better match selection
	UseSnakeDraftTeamFormation     bool                    `json:"use_snake_draft_team_formation"`      // Use snake draft instead of sequential filling for team formation
	EnablePostMatchmakerBackfill   bool                    `json:"enable_post_matchmaker_backfill"`     // Enable post-matchmaker backfill using matchmaker exports and match list
	EnablePostMatchSocialLobby     bool                    `json:"enable_post_match_social_lobby"`      // Create a social lobby for players to transition to after a private arena match ends
	ReducingPrecisionIntervalSecs  int                     `json:"reducing_precision_interval_secs"`    // Interval in seconds after which constraints are relaxed for backfill (0 = disabled)
	ReducingPrecisionMaxCycles     int                     `json:"reducing_precision_max_cycles"`       // Maximum number of precision reduction cycles before fully relaxing constraints
	EnableMatchmakerStateCapture   bool                    `json:"enable_matchmaker_state_capture"`     // Enable capturing matchmaker state to files for debugging and replay (default false)
	MatchmakerStateCaptureDir      string                  `json:"matchmaker_state_capture_dir"`        // Directory to save matchmaker state files (default "/tmp/matchmaker_replay")
	WaitTimePriorityThresholdSecs  int                     `json:"wait_time_priority_threshold_secs"`   // Wait time threshold in seconds when wait time priority overrides match size priority (default 120)
	RatingRangeExpansionPerMinute  float64                 `json:"rating_range_expansion_per_minute"`   // How much to expand rating range per minute of wait time (default 0.5)
	MaxRatingRangeExpansion        float64                 `json:"max_rating_range_expansion"`          // Maximum total rating range expansion allowed (default 5.0)
	ReservationThresholdSecs       int                     `json:"reservation_threshold_secs"`          // Wait time before a ticket becomes "starving" and gets hard reservations (default 90)
	MaxReservationRatio            float64                 `json:"max_reservation_ratio"`               // Max fraction of pool that can be reserved (0.0-1.0, default 0.4)
	ReservationSafetyValveSecs     int                     `json:"reservation_safety_valve_secs"`       // After this many seconds, release reservations and let the system flow (default 300)
	EnableTicketReservation        bool                    `json:"enable_ticket_reservation"`           // Enable the ticket reservation system (default false)
	CrashRecoveryWindowSecs        int                     `json:"crash_recovery_window_secs"`          // Seconds to hold a disconnected player's spot (default 60, 0 = use default, <0 = disabled)
	RequirePreMatchPing            *bool                   `json:"require_pre_match_ping"`              // Require players to ping all candidate servers before matchmaking (default true)
	NewPlayerMaxGames              int                     `json:"new_player_max_games"`                // Games played threshold below which a player is considered "new" (default 50)
	EnableHardDivisions            *bool                   `json:"enable_hard_divisions"`               // Separate matchmaking pools by skill division (default false — needs boundary tuning)
	DivisionBoundaries             []float64               `json:"division_boundaries"`                 // Mu thresholds between hard skill divisions (default [15.0, 25.0, 35.0])
	DivisionNames                  []string                `json:"division_names"`                      // Human-readable division bracket names (default ["Bronze", "Silver", "Gold", "Diamond"])
	EnableAmbassadorProgram        *bool                   `json:"enable_ambassador_program"`           // Allow veterans to opt-in as mentors in lower divisions (default false)
	AmbassadorMuReduction          float64                 `json:"ambassador_mu_reduction"`             // Effective mu reduction when playing as ambassador (default 10.0)
	AmbassadorCooldownMatches      int                     `json:"ambassador_cooldown_matches"`         // Matches between ambassador activations (default 1)
	AmbassadorMinGamesPlayed       int                     `json:"ambassador_min_games_played"`         // Minimum games played to be eligible as ambassador (default 200)
	AmbassadorMinMu                float64                 `json:"ambassador_min_mu"`                   // Minimum mu to be eligible as ambassador (default 30.0)
	EnableNewPlayerTeamBias        *bool                   `json:"enable_new_player_team_bias"`         // Bias new players onto the predicted-stronger team during team formation (default true)
	EnableArchetypeDetection       *bool                   `json:"enable_archetype_detection"`          // Classify players into play style archetypes at ticket creation (default true)
	EnableToxicSeparation          *bool                   `json:"enable_toxic_separation"`             // Prevent players with suspension history from matching with new players (default true)
	EnableQualityFloor             bool                    `json:"enable_quality_floor"`                // Reject match candidates below a predicted draw probability floor (default false)
	QualityFloorInitial            float64                 `json:"quality_floor_initial"`               // Minimum predicted draw probability at t=0 (default 0.10)
	QualityFloorDecayPerSecond     float64                 `json:"quality_floor_decay_per_second"`      // How fast the floor drops per second of wait time (default 0.0005)
	QualityFloorMinimum            float64                 `json:"quality_floor_minimum"`               // Floor never drops below this value (default 0.0)
	EnableArchetypeBalancing       *bool                   `json:"enable_archetype_balancing"`          // Use archetype data to prefer balanced team compositions as a tiebreaker (default false, needs tuning)
	EnableCombatMatchmaking        bool                    `json:"enable_combat_matchmaking"`           // Enable combat-specific matchmaking: split party tickets and allow uneven teams
	CombatDrawTolerance            float64                 `json:"combat_draw_tolerance"`               // Combat team sort: how far (in draw probability) a split that keeps every party together may fall short of the closest-to-draw split and still be taken (default 0.003; 0 = default)
	CombatSplitPenaltyWeight       float64                 `json:"combat_split_penalty_weight"`         // Combat team sort: when parties must be split, mu points charged per moved player, multiplied by (1 + that player's recent-split score) (default 1.0; 0 = default)
}

type QueryAddons struct {
	Backfill     string `json:"lobby_backfill"`
	LobbyBuilder string `json:"matchmaker_server_allocation"`
	Create       string `json:"lobby_create"`
	Allocate     string `json:"allocate"`
	Matchmaking  string `json:"matchmaking_ticket"`
	RPCAllocate  string `json:"rpc_allocate"`
}

type ServerSelectionSettings struct {
	Ratings     map[string]float64 `json:"ratings"`
	ExcludeList []string           `json:"exclude_list"`
	RTTDelta    map[string]int     `json:"rtt_delta"`
}

func (g *ServiceSettingsData) String() string {
	data, _ := json.Marshal(g)
	return string(data)
}

func (g ServiceSettingsData) UseSkillBasedMatchmaking() bool {
	return g.Matchmaking.EnableSBMM
}

// RequiresPreMatchPing returns whether players must ping all candidate servers
// before entering matchmaking. Defaults to true when not explicitly configured.
func (g GlobalMatchmakingSettings) RequiresPreMatchPing() bool {
	return g.RequirePreMatchPing == nil || *g.RequirePreMatchPing
}

// HardDivisionsEnabled returns whether hard skill divisions are active.
// Defaults to false (disabled) when not explicitly configured.
func (g GlobalMatchmakingSettings) HardDivisionsEnabled() bool {
	return g.EnableHardDivisions != nil && *g.EnableHardDivisions
}

// AmbassadorProgramEnabled returns whether the ambassador program is active.
// Defaults to false (disabled) when not explicitly configured.
func (g GlobalMatchmakingSettings) AmbassadorProgramEnabled() bool {
	return g.EnableAmbassadorProgram != nil && *g.EnableAmbassadorProgram
}

// NewPlayerTeamBiasEnabled returns whether new players should be biased onto
// the predicted-stronger team during team formation. Defaults to true.
func (g GlobalMatchmakingSettings) NewPlayerTeamBiasEnabled() bool {
	return g.EnableNewPlayerTeamBias == nil || *g.EnableNewPlayerTeamBias
}

// ArchetypeDetectionEnabled returns whether archetype detection is active.
// Defaults to true when not explicitly configured.
func (g GlobalMatchmakingSettings) ArchetypeDetectionEnabled() bool {
	return g.EnableArchetypeDetection == nil || *g.EnableArchetypeDetection
}

// ArchetypeBalancingEnabled returns whether archetype-aware team composition
// scoring is used as a tiebreaker during team formation.
// Defaults to false (disabled) when not explicitly configured.
func (g GlobalMatchmakingSettings) ArchetypeBalancingEnabled() bool {
	return g.EnableArchetypeBalancing != nil && *g.EnableArchetypeBalancing
}

// ToxicSeparationEnabled returns whether players with suspension history
// should be prevented from matching with new players. Defaults to true.
func (g GlobalMatchmakingSettings) ToxicSeparationEnabled() bool {
	return g.EnableToxicSeparation == nil || *g.EnableToxicSeparation
}

func ServiceSettingsLoad(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule) (*ServiceSettingsData, error) {

	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{
		{
			Collection: ServiceSettingsStorageCollection,
			Key:        ServiceSettingStorageKey,
			UserID:     SystemUserID,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read global settings: %w", err)
	}

	data := ServiceSettingsData{}

	// Always write back on first load
	if len(objs) > 0 {
		data.version = objs[0].Version
		if err := json.Unmarshal([]byte(objs[0].Value), &data); err != nil {
			return nil, fmt.Errorf("failed to unmarshal global settings: %w", err)
		}
	}
	FixDefaultServiceSettings(logger, &data)

	// If the object doesn't exist, or this is the first start
	// write the settings to the storage
	if serviceSettings.Load() == nil || data.version == "" {

		_, err := nk.StorageWrite(ctx, []*runtime.StorageWrite{{
			Collection:      ServiceSettingsStorageCollection,
			Key:             ServiceSettingStorageKey,
			UserID:          SystemUserID,
			PermissionRead:  0,
			PermissionWrite: 0,
			Value:           data.String(),
		}})
		if err != nil {
			return nil, fmt.Errorf("failed to write global settings: %w", err)
		}
	}

	// Through ServiceSettingsUpdate, not a bare Store: this is the path that
	// reads Global/settings (at boot and on every 30 s poll), and the CGNAT
	// detector learns its CIDRs and commodity prefixes only from settings. A
	// bare Store left it unconfigured until something else happened to call
	// ServiceSettingsUpdate, and never passed on an edit to the stored record.
	ServiceSettingsUpdate(&data)
	serviceSettingsLoaded.mark()

	return &data, nil
}

// ValidTeamStatFields contains the valid JSON field names from evr.MatchTypeStats that can be used in stat multipliers
var ValidTeamStatFields = map[string]bool{
	"Assists": true, "Blocks": true, "BounceGoals": true, "Catches": true, "Clears": true,
	"Goals": true, "HatTricks": true, "Interceptions": true, "Passes": true, "Points": true,
	"PossessionTime": true, "PunchesReceived": true, "Saves": true, "ShotsOnGoal": true,
	"ShotsOnGoalAgainst": true, "Steals": true, "Stuns": true, "ThreePointGoals": true,
	"TwoPointGoals": true,
}

// SyncGuildMembersWithoutIntent reports whether members are synced over REST
// rather than through the privileged GUILD_MEMBERS gateway intent.
func (s *ServiceSettingsData) SyncGuildMembersWithoutIntent() bool {
	return !s.RequestGuildMembersIntent
}

func FixDefaultServiceSettings(logger runtime.Logger, data *ServiceSettingsData) {

	// Initialize skill rating defaults
	if data.SkillRating.Defaults.Z == 0 {
		data.SkillRating.Defaults.Z = 3
	}
	if data.SkillRating.Defaults.Mu == 0 {
		data.SkillRating.Defaults.Mu = 10.0
	}
	if data.SkillRating.Defaults.Sigma == 0 {
		data.SkillRating.Defaults.Sigma = data.SkillRating.Defaults.Mu / float64(data.SkillRating.Defaults.Z)
	}
	if data.SkillRating.Defaults.Tau == 0 {
		data.SkillRating.Defaults.Tau = 0.3
	}

	// Initialize default team stat multipliers
	if data.SkillRating.TeamStatMultipliers == nil {
		data.SkillRating.TeamStatMultipliers = map[string]float64{
			"Points":      1.0,  // base points
			"Assists":     2.0,  // bonus for assists
			"Saves":       3.0,  // bonus for saves
			"Passes":      1.0,  // bonus for successful passes
			"ShotsOnGoal": -1.0, // penalty for missed shots
		}
	} else {
		// Validate and remove invalid stat multiplier keys
		for key := range data.SkillRating.TeamStatMultipliers {
			if !ValidTeamStatFields[key] {
				if logger != nil {
					logger.WithField("key", key).Warn("Removing invalid team stat multiplier key from configuration")
				}
				delete(data.SkillRating.TeamStatMultipliers, key)
			}
		}
	}

	// Initialize default player stat multipliers
	if data.SkillRating.PlayerStatMultipliers == nil {
		data.SkillRating.PlayerStatMultipliers = map[string]float64{
			"Points":  1.0, // base points
			"Assists": 1.0, // same as points
			"Saves":   2.0, // bonus for saves
		}
	} else {
		// Validate and remove invalid stat multiplier keys
		for key := range data.SkillRating.PlayerStatMultipliers {
			if !ValidTeamStatFields[key] {
				if logger != nil {
					logger.WithField("key", key).Warn("Removing invalid player stat multiplier key from configuration")
				}
				delete(data.SkillRating.PlayerStatMultipliers, key)
			}
		}
	}

	// Initialize default winning team bonus
	if data.SkillRating.WinningTeamBonus == 0 {
		data.SkillRating.WinningTeamBonus = 4.0
	}

	if data.Matchmaking.ServerSelection.Ratings == nil {
		data.Matchmaking.ServerSelection.Ratings = make(map[string]float64)
	}

	if data.Matchmaking.MatchmakingTimeoutSecs == 0 {
		data.Matchmaking.MatchmakingTimeoutSecs = 360
	}

	// Hard upper bound: never allow matchmaking to run longer than 10 minutes.
	// Prevents indefinite hangs when clients silently re-queue expired tickets.
	const maxMatchmakingTimeoutSecs = 600
	if data.Matchmaking.MatchmakingTimeoutSecs > maxMatchmakingTimeoutSecs {
		data.Matchmaking.MatchmakingTimeoutSecs = maxMatchmakingTimeoutSecs
	}

	if data.Matchmaking.FailsafeTimeoutSecs == 0 {
		data.Matchmaking.FailsafeTimeoutSecs = data.Matchmaking.MatchmakingTimeoutSecs - 60
	}

	if data.Matchmaking.FallbackTimeoutSecs == 0 {
		data.Matchmaking.FallbackTimeoutSecs = data.Matchmaking.FailsafeTimeoutSecs / 2
	}

	if data.Matchmaking.MaxServerRTT == 0 {
		data.Matchmaking.MaxServerRTT = 180
	}

	if data.Matchmaking.ArenaBackfillMaxAgeSecs == 0 {
		data.Matchmaking.ArenaBackfillMaxAgeSecs = 270 // Default to 270 seconds (4.5 minutes)
	}

	if data.Matchmaking.SBMMMinPlayerCount == 0 {
		data.Matchmaking.SBMMMinPlayerCount = 24
	}

	// Combat team sort (#775): a party is kept together unless that costs more
	// than this much draw probability against the closest-to-draw split; when it
	// is split, each unit of the moved player's recent-split score costs this
	// many mu points.
	if data.Matchmaking.CombatDrawTolerance <= 0 {
		data.Matchmaking.CombatDrawTolerance = DefaultCombatDrawTolerance
	}
	if data.Matchmaking.CombatSplitPenaltyWeight <= 0 {
		data.Matchmaking.CombatSplitPenaltyWeight = DefaultCombatSplitPenaltyWeight
	}

	// Set default party skill boost (10% = 0.10)
	// This accounts for coordination advantage of parties
	if data.Matchmaking.PartySkillBoostPercent == 0 {
		data.Matchmaking.PartySkillBoostPercent = 0.10
	}

	// Set default tier thresholds if not configured
	// Tier 1 threshold default: 0 (players with penalty 0 or less are in good standing)
	// Tier 2 threshold default: 1 (reserved for future Tier 3+ implementation)
	if data.Matchmaking.EarlyQuitTier1Threshold == nil {
		tier1Threshold := int32(0)
		data.Matchmaking.EarlyQuitTier1Threshold = &tier1Threshold
	}
	if data.Matchmaking.EarlyQuitTier2Threshold == nil {
		tier2Threshold := int32(1)
		data.Matchmaking.EarlyQuitTier2Threshold = &tier2Threshold
	}

	if data.Matchmaking.ServerSelection.RTTDelta == nil {
		data.Matchmaking.ServerSelection.RTTDelta = make(map[string]int)
	}

	// Default to requiring pre-match pings so matchmaking only considers
	// servers with known latency.
	if data.Matchmaking.RequirePreMatchPing == nil {
		t := true
		data.Matchmaking.RequirePreMatchPing = &t
	}

	// 0 means "disabled" (no player is considered new). Clamp invalid
	// negative values to 0.
	if data.Matchmaking.NewPlayerMaxGames < 0 {
		data.Matchmaking.NewPlayerMaxGames = 0
	}

	if data.Matchmaking.EnableNewPlayerTeamBias == nil {
		t := true
		data.Matchmaking.EnableNewPlayerTeamBias = &t
	}

	// Archetype detection defaults to enabled.
	if data.Matchmaking.EnableArchetypeDetection == nil {
		t := true
		data.Matchmaking.EnableArchetypeDetection = &t
	}

	if data.Matchmaking.EnableToxicSeparation == nil {
		t := true
		data.Matchmaking.EnableToxicSeparation = &t
	}

	// Quality floor defaults -- disabled by default, needs tuning before enabling.
	// When enabled, rejects match candidates whose predicted draw probability
	// falls below a floor that decays with wait time.
	//
	// Defaults are intentionally conservative for small populations:
	//   - Initial=0.05  (halved from 0.10) — 6-14 player pools rarely reach 10%
	//   - DecayPerSecond=0.001 (doubled from 0.0005) — floor reaches 0 in 50s, not 200s
	if data.Matchmaking.QualityFloorInitial == 0 {
		data.Matchmaking.QualityFloorInitial = 0.05
	}
	if data.Matchmaking.QualityFloorDecayPerSecond == 0 {
		data.Matchmaking.QualityFloorDecayPerSecond = 0.001
	}
	// QualityFloorMinimum defaults to 0.0 (zero value), no init needed.

	// Set default reducing precision settings for post-matchmaker backfill
	if data.Matchmaking.ReducingPrecisionIntervalSecs == 0 {
		data.Matchmaking.ReducingPrecisionIntervalSecs = 30 // Relax constraints every 30 seconds
	}
	if data.Matchmaking.ReducingPrecisionMaxCycles == 0 {
		data.Matchmaking.ReducingPrecisionMaxCycles = 5 // Maximum 5 cycles before fully relaxing
	}

	// Hard skill divisions default to disabled; boundaries and names are
	// always populated so division labels appear on tickets for monitoring.
	defaultDivisionBoundaries := []float64{15.0, 25.0, 35.0}
	defaultDivisionNames := []string{"Bronze", "Silver", "Gold", "Diamond"}
	if data.Matchmaking.DivisionBoundaries == nil {
		data.Matchmaking.DivisionBoundaries = defaultDivisionBoundaries
	}
	if data.Matchmaking.DivisionNames == nil {
		data.Matchmaking.DivisionNames = defaultDivisionNames
	}
	// Validate boundaries are sorted and names length matches boundaries+1.
	validDivisionBoundaries := true
	for i := 1; i < len(data.Matchmaking.DivisionBoundaries); i++ {
		if data.Matchmaking.DivisionBoundaries[i-1] >= data.Matchmaking.DivisionBoundaries[i] {
			validDivisionBoundaries = false
			break
		}
	}
	if !validDivisionBoundaries || len(data.Matchmaking.DivisionNames) != len(data.Matchmaking.DivisionBoundaries)+1 {
		logger.Warn("Invalid matchmaking division settings (unsorted boundaries or mismatched name count), resetting to defaults")
		data.Matchmaking.DivisionBoundaries = defaultDivisionBoundaries
		data.Matchmaking.DivisionNames = defaultDivisionNames
	}

	// Archetype balancing defaults to disabled — needs tuning before enabling.
	if data.Matchmaking.EnableArchetypeBalancing == nil {
		f := false
		data.Matchmaking.EnableArchetypeBalancing = &f
	}

	// Ambassador program defaults — disabled by default, populate thresholds
	// so they are visible in the settings UI for tuning.
	// Only apply defaults when ALL ambassador fields are zero (uninitialized).
	// If any field is non-zero, the admin has intentionally configured them
	// and zero values should be preserved (e.g., cooldown=0 for every-match).
	if data.Matchmaking.AmbassadorMuReduction == 0 &&
		data.Matchmaking.AmbassadorCooldownMatches == 0 &&
		data.Matchmaking.AmbassadorMinGamesPlayed == 0 &&
		data.Matchmaking.AmbassadorMinMu == 0 {
		data.Matchmaking.AmbassadorMuReduction = 10.0
		data.Matchmaking.AmbassadorCooldownMatches = 1
		data.Matchmaking.AmbassadorMinGamesPlayed = 200
		data.Matchmaking.AmbassadorMinMu = 30.0
	}

	// Seed CGNAT detection defaults
	if len(data.CGNAT.CIDRs) == 0 {
		data.CGNAT.CIDRs = []string{"100.64.0.0/10"} // RFC 6598 shared address space
	}
	if len(data.CGNAT.CommodityProfilePrefixes) == 0 {
		data.CGNAT.CommodityProfilePrefixes = []string{"Meta Quest 2::", "Meta Quest 3::", "Meta Quest 3S::"}
	}

	if data.RemoteLogFilters == nil {
		data.RemoteLogFilters = map[string][]string{
			"message": {
				"Podium Interaction",
				"Customization Item Preview",
				"Customization Item Equip",
				"Confirmation Panel Press",
				"server library loaded",
				"r15 net game error message",
				"cst_usage_metrics",
				"purchasing item",
				"Tutorial progress",
			},
			"category": {
				"iap",
				"rich_presence",
				"social",
			},
			"message_type": {
				"OVR_IAP",
			},
		}
	}
}

func ServiceSettingsSave(ctx context.Context, nk runtime.NakamaModule) error {
	data := ServiceSettings()
	if data == nil {
		return fmt.Errorf("service settings not loaded")
	}
	dataCopy := *data
	dataCopy.version = ""

	_, err := nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection:      ServiceSettingsStorageCollection,
		Key:             ServiceSettingStorageKey,
		UserID:          SystemUserID,
		PermissionRead:  0,
		PermissionWrite: 0,
		Value:           dataCopy.String(),
	}})
	if err != nil {
		return fmt.Errorf("failed to write global settings: %w", err)
	}

	return nil
}
