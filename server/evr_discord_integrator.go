package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	ErrMemberNotFound = errors.New("member not found")
)

var mentionRegex = regexp.MustCompile(`<@([-0-9A-Fa-f]+?)>`)

type QueueEntry struct {
	DiscordID    string
	GuildID      string
	DoFullUpdate bool
}

type cachedMember struct {
	member    *discordgo.Member
	expiresAt time.Time
}

// memberCacheTTL is how long a guild member lookup is cached locally before
// a fresh API call is made. This prevents repeated Discord API calls for the
// same member across logins and sync operations.
const memberCacheTTL = 5 * time.Minute

// Responsible for caching and synchronizing data with Discord.
type DiscordIntegrator struct {
	ctx      context.Context
	cancelFn context.CancelFunc
	logger   *zap.Logger

	nk runtime.NakamaModule
	db *sql.DB
	dg *discordgo.Session

	guildGroupRegistry *GuildGroupRegistry
	// sendChannelMessageFn replaces the Discord channel post in focused tests.
	sendChannelMessageFn func(channelID string, msg *discordgo.MessageSend) error
	// noticeWG tracks in-flight inherited enforcement notices (#818).
	noticeWG       sync.WaitGroup
	queueCh        chan QueueEntry
	queueCooldowns *MapOf[QueueEntry, time.Time]
	idcache        *MapOf[string, string]
	memberCache    *MapOf[string, cachedMember]
	// unreachableGuilds holds guild ids Discord answered 10004 (Unknown Guild)
	// for: the bot is no longer in them. syncMember skips them instead of asking
	// Discord once per member. In memory only; cleared by resetUnreachableGuilds
	// on each full refresh (the prune tick) and by restart.
	unreachableGuilds sync.Map
	// guildGroupMemberRemoveFn replaces the external removal boundary in focused tests.
	guildGroupMemberRemoveFn func(context.Context, string, string, string) error

	// ignSyncMu serializes syncMembersIGN per Nakama user id. discordgo
	// dispatches each gateway event handler in its own goroutine, and a single
	// member can generate several GUILD_MEMBER_UPDATE events in quick
	// succession (role, nick, avatar); each reaches syncMembersIGN for that
	// SAME user concurrently, racing the user's own inline 3-attempt
	// version-conflict retry loop (no backoff) against itself and exhausting
	// it under fan-out. This key is only ever a user id, and the map is left
	// to grow with the active user population rather than evicted -- see the
	// "Not fixed here" note on the PR that added this field. A value type
	// (not *MapOf) so every zero-value DiscordIntegrator -- including the
	// many test fixtures that construct one as a bare struct literal without
	// listing this field -- gets a ready-to-use map rather than a nil one.
	ignSyncMu MapOf[string, *sync.Mutex]

	// unavailableGuilds records, by guild ID, when the bot last saw a guild
	// go unavailable. discordgo drops such guilds from State.Guilds, so this
	// is the only remaining evidence that they exist. See
	// unavailableGuildIDsAsOf.
	unavailableGuilds *MapOf[string, time.Time]

	// startedAt is when this process began tracking guild availability. The
	// unavailable-guild record above lives only in memory, so immediately after
	// a restart there is none -- see pruneDeleteStartupGrace.
	startedAt time.Time
}

// unavailableGuildGraceTTL is how long a guild that went unavailable keeps
// being treated as present. It bounds the damage of a Discord outage without
// pinning a guild forever: after a full IDENTIFY, a guild the bot is no longer
// in is simply absent from READY and no GUILD_DELETE ever arrives for it, so
// without an expiry its entry would never be cleared.
const unavailableGuildGraceTTL = 24 * time.Hour

// pruneDeleteStartupGrace is how long after boot the prune pass refuses to
// DELETE guild groups, regardless of configuration.
//
// unavailableGuilds is process-local: a restart erases every record of which
// guilds were merely dark, and the only thing standing between a Discord read
// anomaly and an unrecoverable GroupDelete is that record. Normally READY
// lists unavailable guilds as stubs and they are protected anyway -- but a
// READY that omits a member guild is exactly the "Discord is lying" case this
// pass was hardened against, and it is most likely during the incident that
// caused the restart.
//
// Two prune intervals is enough for a gateway to settle and for the first
// GUILD_CREATE burst to land. Leaves and the non-destructive repair pass are
// unaffected: a leave is recoverable by re-inviting the bot, a delete is not.
const pruneDeleteStartupGrace = 30 * time.Minute

// pruneDeletesAllowed reports whether the prune pass may delete guild groups,
// given how long this process has been tracking guild availability.
//
// Split out from the loop so the rule can be tested without a gateway: the
// decision is the whole point, and it runs inside a goroutine started by
// Start().
func pruneDeletesAllowed(configured bool, uptime time.Duration) bool {
	return configured && uptime >= pruneDeleteStartupGrace
}

func NewDiscordIntegrator(ctx context.Context, logger *zap.Logger, config Config, metrics Metrics, nk runtime.NakamaModule, db *sql.DB, dg *discordgo.Session, guildGroupRegistry *GuildGroupRegistry) *DiscordIntegrator {
	ctx, cancelFn := context.WithCancel(ctx)

	guildGroups := &atomic.Value{}
	guildGroups.Store(make(map[string]*GuildGroup))

	return &DiscordIntegrator{
		ctx:      ctx,
		cancelFn: cancelFn,
		logger:   logger,

		nk: nk,
		db: db,
		dg: dg,

		guildGroupRegistry: guildGroupRegistry,
		queueCooldowns:     &MapOf[QueueEntry, time.Time]{},
		idcache:            &MapOf[string, string]{},
		memberCache:        &MapOf[string, cachedMember]{},
		unavailableGuilds:  &MapOf[string, time.Time]{},
		startedAt:          time.Now(),

		queueCh: make(chan QueueEntry, 50),
	}
}

func (c *DiscordIntegrator) Stop() {
	c.cancelFn()
}

func (c *DiscordIntegrator) Start() {
	dg := c.dg
	logger := c.logger.With(zap.String("module", "discord_integration"))

	// Start the cache worker.
	go func() {

		var (
			queueEmpty     bool
			started        time.Time
			maxQueueLength int
			processed      int
			cooldownTicker = time.NewTicker(time.Second * 3)
			pruneTicker    = time.NewTicker(time.Second * 30) // Sets itself to 15 after the first run.
			runtimeLogger  = NewRuntimeGoLogger(c.logger)
		)

		for {

			// Log the queue length every time it empties
			switch len(c.queueCh) {
			case 0:
				if !queueEmpty {
					if maxQueueLength > 0 {
						logger.Debug("Sync queue is empty", zap.Duration("uptime", time.Since(started)), zap.Int("max_queue_len", maxQueueLength), zap.Int("processed", processed))
					}
					queueEmpty = true
				}
			case 1:
				if queueEmpty {
					queueEmpty = false
					started = time.Now()
					maxQueueLength = 1
				}

			default:
				if len(c.queueCh) > maxQueueLength {
					maxQueueLength = len(c.queueCh)
				}
			}

			select {
			case <-c.ctx.Done():
				logger.Warn("Stopping Discord integrator syncing")
				return
			case entry := <-c.queueCh:
				if !isSyncableGuildID(entry.GuildID) || entry.DiscordID == "" {
					logger.Warn("Invalid queue entry", zap.String("discord_id", entry.DiscordID), zap.String("guild_id", entry.GuildID))
					continue
				}
				started = time.Now()
				processed++
				logger := logger.With(
					zap.String("discord_id", entry.DiscordID),
					zap.String("guild_id", entry.GuildID),
					zap.String("gid", c.GuildIDToGroupID(entry.GuildID)),
					zap.String("uid", c.DiscordIDToUserID(entry.DiscordID)),
					zap.Bool("full_update", entry.DoFullUpdate),
				)

				if err := c.syncMember(c.ctx, logger, entry.DiscordID, entry.GuildID, entry.DoFullUpdate); err != nil {
					logger.Warn("Error syncing guild group member", zap.Error(err))
				}
				logger.Debug("Synced guild group member", zap.Duration("duration", time.Since(started)))

			case <-cooldownTicker.C:

				c.queueCooldowns.Range(func(entry QueueEntry, t time.Time) bool {
					if time.Now().After(t) {
						logger := logger.With(
							zap.String("discord_id", entry.DiscordID),
							zap.String("guild_id", entry.GuildID),
							zap.String("gid", c.GuildIDToGroupID(entry.GuildID)),
							zap.String("uid", c.DiscordIDToUserID(entry.DiscordID)),
						)
						c.queueCooldowns.Delete(entry)
						processed++
						if !isSyncableGuildID(entry.GuildID) || entry.DiscordID == "" {
							logger.Warn("Invalid queue entry", zap.String("discord_id", entry.DiscordID), zap.String("guild_id", entry.GuildID))
							return true
						} else if err := c.syncMember(c.ctx, logger, entry.DiscordID, entry.GuildID, entry.DoFullUpdate); err != nil {
							logger.Warn("Error syncing guild group member", zap.Error(err))
						} else {
							logger.Debug("Synced guild group member")
						}
					}
					return true
				})

			case <-pruneTicker.C:
				// Adjust the prune ticker to run every 15 minutes after the first run.

				pruneTicker.Reset(time.Minute * 15)

				// The prune tick is the integrator's full refresh: let guilds
				// marked unreachable be checked again.
				c.resetUnreachableGuilds()

				// Prune the guild groups. Read the settings once: they are
				// swapped atomically, and three separate reads could mix two
				// generations of policy.
				prune := ServiceSettings().PruneSettings
				cfg := pruneConfig{
					doGuildLeaves:   prune.LeaveOrphanedGuilds,
					doGroupDeletes:  prune.DeleteOrphanedGroups,
					safetyThreshold: prune.SafetyLimit,
					reportOnly:      prune.ReportOnly,
				}
				if uptime := time.Since(c.startedAt); !pruneDeletesAllowed(cfg.doGroupDeletes, uptime) && cfg.doGroupDeletes {
					cfg.doGroupDeletes = false
					logger.Warn("Prune: group deletes suppressed, still inside the post-boot grace period",
						zap.Duration("uptime", uptime),
						zap.Duration("grace", pruneDeleteStartupGrace))
				}
				if err := c.pruneGuildGroups(c.ctx, runtimeLogger, cfg); err != nil {
					logger.Error("Error pruning guild groups", zap.Error(err), zap.Bool("do_leaves", cfg.doGuildLeaves), zap.Bool("do_deletes", cfg.doGroupDeletes), zap.Int("prune_safety_threshold", cfg.safetyThreshold))
				}
			}
		}
	}()

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildCreate) {
		if err := c.handleGuildCreate(logger, s, m); err != nil {
			logger.Error("Error handling guild create", zap.Any("guildCreate", m), zap.Error(err))
		}
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildUpdate) {
		if err := c.handleGuildUpdate(logger, s, m); err != nil {
			logger.Error("Error handling guild update", zap.Error(err))
		}
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildDelete) {
		c.onGuildDelete(logger, s, m)
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildMemberAdd) {
		if err := c.handleMemberAdd(logger, s, m); err != nil {
			logger.Error("Error handling member add", zap.Any("guildMemberAdd", m), zap.Error(err))
		}
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildMemberUpdate) {
		if err := c.handleMemberUpdate(logger, s, m); err != nil {
			logger.Error("Error handling member update", zap.Any("guildMemberUpdate", m), zap.Error(err))
		}
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildMemberRemove) {
		logger.Info("Member Remove", zap.Any("member", m.Member.User.ID))
		if err := c.GuildGroupMemberRemove(c.ctx, m.GuildID, m.Member.User.ID, ""); err != nil {
			logger.Warn("Error removing guild group member", zap.Any("guildMemberRemove", m), zap.Error(err))
		}
	})

	dg.AddHandler(func(s *discordgo.Session, m *discordgo.GuildBanAdd) {
		if err := c.handleGuildBanAdd(c.ctx, logger, s, m); err != nil {
			logger.Error("Error handling guild ban add", zap.Any("guildBanAdd", m), zap.Error(err))
		}
	})
	c.logger.Info("Starting Discord cache")
}

// Queue a user for caching/updating.
func (c *DiscordIntegrator) QueueSyncMember(guildID, discordID string, full bool) {
	if !isSyncableGuildID(guildID) {
		// No guild to sync against (empty or the all-zero id). Say who asked,
		// at debug: it is expected for a groupless profile.
		c.logger.Debug("Skipping member sync with no guild", zap.String("discord_id", discordID), zap.String("guild_id", guildID), zap.String("caller", callerName(2)))
		return
	}
	metricsTags := map[string]string{
		"guild_id": guildID,
		"group_id": c.GuildIDToGroupID(guildID),
	}
	defer func() { c.nk.MetricsCounterAdd("discord_integrator_queue_sync_member", metricsTags, 1) }()

	entry := QueueEntry{GuildID: guildID, DiscordID: discordID}
	_, exists := c.queueCooldowns.LoadOrStore(entry, time.Now().Add(time.Second*30))
	if exists {
		// Already in the queue, no need to add it again.
		metricsTags["result"] = "on_cooldown"
		return
	}

	select {
	case c.queueCh <- QueueEntry{GuildID: guildID, DiscordID: discordID, DoFullUpdate: full}:
		// Success
		metricsTags["result"] = "queued"
	default:
		// Queue is full
		metricsTags["result"] = "queue_full"
		c.logger.Warn("Queue is full; dropping entry", zap.String("discord_id", discordID), zap.String("guild_id", guildID))
	}
}

// Purge removes both the reference and the reverse from the cache.
func (d *DiscordIntegrator) Purge(id string) bool {
	value, loaded := d.idcache.LoadAndDelete(id)
	if !loaded {
		return false
	}
	d.idcache.Delete(value)
	return true
}

// onGuildDelete is the body of the GUILD_DELETE handler, extracted from the
// closure in Start() so the availability bookkeeping it performs can be
// tested. Discord sends GUILD_DELETE both when the bot genuinely leaves a
// guild and when a guild merely goes unavailable, and discordgo removes the
// guild from State.Guilds either way, so recording the difference here is the
// only thing that keeps a shard outage from looking like a mass departure to
// the prune pass.
func (c *DiscordIntegrator) onGuildDelete(logger *zap.Logger, s *discordgo.Session, m *discordgo.GuildDelete) {
	if m.Unavailable {
		// This is not an error; the guild is just temporarily unavailable.
		// discordgo has already removed it from State.Guilds, so record it or
		// pruning will see its group as orphaned and delete it.
		c.markGuildUnavailable(m.ID, time.Now())
		// Identifiers only: this branch fires once per affected guild when a
		// shard drops, and discordgo populates GuildDelete.BeforeDelete from
		// state, so zap.Any on m would dump every member, channel, presence
		// and emoji of every affected guild at once.
		logger.Warn("Guild became unavailable", zap.String("guild_id", m.ID))
		return
	}
	// A real departure, not an availability blip. Logged in full: it happens
	// at most once per guild, and BeforeDelete is the only surviving record of
	// what was lost.
	c.markGuildAvailable(m.ID)
	logger.Info("Guild Delete", zap.Any("guildDelete", m))
	if err := c.handleGuildDelete(logger, s, m); err != nil {
		logger.Error("Error handling guild delete", zap.Any("guildDelete", m), zap.Error(err))
	}
}

// markGuildUnavailable records that a guild went unavailable at the given
// time. discordgo removes a guild from State.Guilds on EVERY GUILD_DELETE,
// including Unavailable=true, and it does so before any handler runs, so this
// record is the only remaining evidence that the guild exists.
func (d *DiscordIntegrator) markGuildUnavailable(guildID string, at time.Time) {
	if d.unavailableGuilds == nil || guildID == "" {
		return
	}
	d.unavailableGuilds.Store(guildID, at)
}

// markGuildAvailable clears a guild's unavailable record. Called when the
// guild comes back (GUILD_CREATE) and when it is genuinely gone (a
// GUILD_DELETE that is not an availability blip).
func (d *DiscordIntegrator) markGuildAvailable(guildID string) {
	if d.unavailableGuilds == nil {
		return
	}
	d.unavailableGuilds.Delete(guildID)
}

// unavailableGuildIDsAsOf returns the guilds that are currently absent from
// Discord state only because they are unavailable. Pruning treats them as
// present, so a shard outage cannot make their groups look orphaned and get
// them deleted -- which would destroy role maps, channel IDs, suspension
// inheritance and every membership, none of it recoverable from Discord.
//
// Entries older than unavailableGuildGraceTTL are expired and removed, so the
// map cannot grow without bound.
func (d *DiscordIntegrator) unavailableGuildIDsAsOf(now time.Time) map[string]struct{} {
	ids := make(map[string]struct{})
	if d.unavailableGuilds == nil {
		return ids
	}
	d.unavailableGuilds.Range(func(guildID string, since time.Time) bool {
		if now.Sub(since) > unavailableGuildGraceTTL {
			d.unavailableGuilds.Delete(guildID)
			return true
		}
		ids[guildID] = struct{}{}
		return true
	})
	return ids
}

// Discord ID to Nakama UserID, with a lookup cache
func (d *DiscordIntegrator) DiscordIDToUserID(discordID string) string {
	userID, ok := d.idcache.Load(discordID)
	if !ok {
		var err error
		userID, err = GetUserIDByDiscordID(d.ctx, d.db, discordID)
		if err != nil {
			return ""
		}
		d.idcache.Store(discordID, userID)
		d.idcache.Store(userID, discordID)
	}
	return userID
}

func (d *DiscordIntegrator) UserIDToDiscordID(userID string) string {
	discordID, ok := d.idcache.Load(userID)
	if !ok {
		var err error
		discordID, err = GetDiscordIDByUserID(d.ctx, d.db, userID)
		if err != nil {
			return ""
		}
		d.idcache.Store(userID, discordID)
		d.idcache.Store(discordID, userID)
	}
	return discordID
}

// Guild ID to Nakama Group ID, with a lookup cache
func (d *DiscordIntegrator) GuildIDToGroupID(guildID string) string {
	groupID, ok := d.idcache.Load(guildID)
	if !ok {
		var err error
		groupID, err = GetGroupIDByGuildID(d.ctx, d.db, guildID)
		if err != nil || groupID == "" || groupID == uuid.Nil.String() {
			return ""
		}

		d.idcache.Store(guildID, groupID)
		d.idcache.Store(groupID, guildID)
	}
	return groupID
}

func (c *DiscordIntegrator) GroupIDToGuildID(groupID string) string {
	guildID, ok := c.idcache.Load(groupID)
	if !ok {
		var err error
		guildID, err = GetGuildIDByGroupID(c.ctx, c.db, groupID)
		if err != nil {
			return ""
		}
		c.idcache.Store(groupID, guildID)
		c.idcache.Store(guildID, groupID)
	}
	return guildID
}

func syncGuildMembersForSession(ctx context.Context, logger *zap.Logger, enabled bool, discordID string, groups map[string]*GuildGroup, full bool, syncMember func(context.Context, *zap.Logger, string, string, bool) error) error {
	if !enabled || discordID == "" {
		return nil
	}
	var syncErrors []error
	for _, group := range groups {
		if group == nil || !isSyncableGuildID(group.GuildID) {
			continue
		}
		if err := syncMember(ctx, logger, discordID, group.GuildID, full); err != nil {
			logger.Warn("Failed to sync guild member", zap.String("guild_id", group.GuildID), zap.Error(err))
			syncErrors = append(syncErrors, fmt.Errorf("guild %s: %w", group.GuildID, err))
		}
	}
	return errors.Join(syncErrors...)
}

// syncGuildMembersAndReloadGroups keeps the groups loaded for the current login
// or lobby authorization when any Discord role refresh fails. The sync helper
// logs each failed guild with its guild_id; reloading after a partial sync
// could otherwise apply an incomplete role snapshot to the current request.
func syncGuildMembersAndReloadGroups(ctx context.Context, logger *zap.Logger, discordID string, groups map[string]*GuildGroup, full bool, syncMember func(context.Context, *zap.Logger, string, string, bool) error, reloadGroups func() (map[string]*GuildGroup, error)) (map[string]*GuildGroup, error) {
	if err := syncGuildMembersForSession(ctx, logger, true, discordID, groups, full, syncMember); err != nil {
		return groups, nil
	}
	return reloadGroups()
}

// resetUnreachableGuilds forgets every guild marked unreachable so the next
// sync asks Discord about it again.
func (c *DiscordIntegrator) resetUnreachableGuilds() {
	c.unreachableGuilds.Clear()
}

// Syncs a user to all of their guilds.
func (c *DiscordIntegrator) syncMember(ctx context.Context, logger *zap.Logger, discordID, guildID string, full bool) error {
	if guildID == "" {
		return errors.New("guild not specified")
	}
	if _, unreachable := c.unreachableGuilds.Load(guildID); unreachable {
		return nil
	}
	groupID := c.GuildIDToGroupID(guildID)
	if groupID == "" {
		return errors.New("guild group not found")
	}

	var member *discordgo.Member
	var err error
	if ServiceSettings().SyncGuildMembersWithoutIntent() {
		member, err = c.GuildMemberFresh(guildID, discordID)
	} else {
		member, err = c.GuildMember(guildID, discordID)
	}
	if errors.Is(err, ErrDiscordRESTOverloaded) {
		// Discord REST API is temporarily unavailable due to rate limiting.
		// Skip the sync rather than treating this as "user not found."
		logger.Warn("Discord REST overloaded, skipping guild member sync", zap.String("discord_id", discordID), zap.String("guild_id", guildID))
		if ServiceSettings().SyncGuildMembersWithoutIntent() {
			return fmt.Errorf("Discord REST overloaded during no-intent member sync: %w", err)
		}
		return nil
	}
	if errors.Is(err, ErrMemberNotFound) {
		removeMember := c.guildGroupMemberRemoveFn
		if removeMember == nil {
			removeMember = c.GuildGroupMemberRemove
		}
		if removeErr := removeMember(ctx, guildID, discordID, ""); removeErr != nil {
			return fmt.Errorf("failed to remove guild group member: %w", removeErr)
		}
		logger.Info("Member not found, removed from guild group", zap.String("discord_id", discordID), zap.String("guild_id", guildID))
		return nil
	}
	if err != nil && IsDiscordErrorCode(err, discordgo.ErrCodeUnknownGuild) {
		// The bot is no longer in this guild. Remember that, say so once, and
		// skip the guild until the next full refresh.
		if _, already := c.unreachableGuilds.LoadOrStore(guildID, struct{}{}); !already {
			logger.Warn("Guild is unreachable (Discord 10004 Unknown Guild); skipping member sync for it until the next refresh", zap.String("guild_id", guildID), zap.String("group_id", groupID))
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("error getting guild member: %w", err)
	}

	userID := c.DiscordIDToUserID(discordID)
	account, err := c.nk.AccountGetId(ctx, userID)
	if err != nil {
		return fmt.Errorf("error getting account: %w", err)
	}

	profile, err := BuildEVRProfileFromAccount(account)
	if err != nil {
		return fmt.Errorf("error building evr account: %w", err)
	}

	groups, err := GuildUserGroupsList(ctx, c.nk, c.guildGroupRegistry, userID)
	if err != nil {
		return fmt.Errorf("error getting user guild groups: %w", err)
	}

	group, ok := groups[groupID]
	if !ok || group == nil {
		if err := c.nk.GroupUsersAdd(ctx, SystemUserID, groupID, []string{profile.ID()}); err != nil {
			return fmt.Errorf("error joining group: %w", err)
		}
		// Refresh group data
		groups, err = GuildUserGroupsList(ctx, c.nk, c.guildGroupRegistry, userID)
		if err != nil {
			return fmt.Errorf("error getting user guild groups: %w", err)
		}
		group, ok = groups[groupID]
		if !ok || group == nil {
			return errors.New("guild group not found")
		}
	}

	// Update the group state with the member's roles.
	if group.RoleCacheUpdate(profile, member.Roles) {
		if err := GuildGroupStore(ctx, c.nk, c.guildGroupRegistry, group); err != nil {
			return fmt.Errorf("error storing guild group: %w", err)
		}
	}

	// Update the display name if needed
	if currentDisplayName, _ := profile.GetGroupDisplayName(groupID); full || currentDisplayName != InGameName(member) {
		// Adopt the returned profile: a conflict retry reloads it, and the role
		// check below reads IsLinked/IsDisabled off whichever object was written.
		updated, err := c.syncMembersIGN(ctx, logger, profile, member, group)
		if err != nil {
			return fmt.Errorf("error syncing display name: %w", err)
		}
		profile = updated
	}
	if ServiceSettings().SyncGuildMembersWithoutIntent() {
		if err := syncMemberProfileCosmetics(ctx, c.nk, profile, member, groupID); err != nil {
			return fmt.Errorf("error syncing account cosmetics: %w", err)
		}
	}

	// Update headset-linked role
	roleID := group.RoleMap.AccountLinked
	hasRole := profile.IsLinked() && !profile.IsDisabled()
	if _, err := c.updateMemberRole(member, roleID, hasRole); err != nil {
		logger.Warn("Error updating headset-linked role", zap.String("role", roleID), zap.Error(err))
	}

	// Update platform-based roles (Standalone/PCVR)
	if err := c.updatePlatformRoles(ctx, logger, member, group, userID); err != nil {
		logger.Warn("Error updating platform roles", zap.Error(err))
	}

	return nil
}

func syncMemberProfileCosmetics(ctx context.Context, nk runtime.NakamaModule, profile *EVRProfile, member *discordgo.Member, groupID string) error {
	if member == nil || member.User == nil {
		return errors.New("guild member is missing user data")
	}
	username := member.User.Username
	locale := profile.LangTag()
	if member.User.Locale != "" {
		locale = member.User.Locale
	}
	avatarURL := profile.AvatarURL()
	if profile.GetActiveGroupID().String() == groupID {
		avatarURL = member.AvatarURL("512")
	}
	if profile.Username() == username && profile.LangTag() == locale && profile.AvatarURL() == avatarURL {
		return nil
	}
	metadata, err := profile.MarshalMap()
	if err != nil {
		return fmt.Errorf("failed to marshal account metadata: %w", err)
	}
	if err := nk.AccountUpdateId(ctx, profile.ID(), username, metadata, profile.GetActiveGroupDisplayName(), "", "", locale, avatarURL); err != nil {
		return fmt.Errorf("failed to update account: %w", err)
	}
	return nil
}

func (d *DiscordIntegrator) updateLinkStatus(ctx context.Context, discordID string) error {
	userID := d.DiscordIDToUserID(discordID)
	if userID == "" {
		return fmt.Errorf("failed to get user ID by discord ID")
	}
	account, err := d.nk.AccountGetId(ctx, userID)
	if err != nil {
		return fmt.Errorf("error getting account: %w", err)
	}

	evrAccount, err := BuildEVRProfileFromAccount(account)
	if err != nil {
		return fmt.Errorf("error building evr account: %w", err)
	}
	// Get the GroupID from the user's metadata
	guildGroups, err := GuildUserGroupsList(ctx, d.nk, d.guildGroupRegistry, userID)
	if err != nil {
		return fmt.Errorf("failed to get guild group memberships: %w", err)
	}

	isLinked := evrAccount.IsLinked()

	for gid, g := range guildGroups {
		member, err := d.GuildMember(g.GuildID, discordID)
		if err != nil {
			d.logger.Warn("Error getting guild member", zap.String("guild_id", gid), zap.String("discord_id", discordID), zap.Error(err))
			continue
		}
		// If the guild has a linked role, update it.
		if _, err := d.updateMemberRole(member, g.RoleMap.AccountLinked, isLinked); err != nil {
			d.logger.Warn("Error updating headset-linked role", zap.String("discord_id", discordID), zap.String("guild_id", gid), zap.String("role", g.RoleMap.AccountLinked), zap.Error(err))
			continue
		}
	}

	return nil
}

func InGameName(m *discordgo.Member) string {
	if m == nil || m.User == nil {
		return ""
	}
	for _, name := range [...]string{m.Nick, m.User.GlobalName, m.User.Username} {
		if n := sanitizeDisplayName(name); n != "" {
			return n
		}
	}
	return ""
}

// Loads/Adds a user to the cache. When the REST limiter is overloaded it serves
// an expired cache entry rather than failing; callers that grant privileges
// from the result must use GuildMemberFresh instead.
func (c *DiscordIntegrator) GuildMember(guildID, discordID string) (member *discordgo.Member, err error) {
	return c.guildMember(guildID, discordID, true)
}

func (c *DiscordIntegrator) guildMember(guildID, discordID string, allowStale bool) (member *discordgo.Member, err error) {
	cacheKey := guildID + ":" + discordID

	// Check local TTL cache first to avoid redundant Discord API calls.
	if cached, ok := c.memberCache.Load(cacheKey); ok && time.Now().Before(cached.expiresAt) {
		return cached.member, nil
	}

	// With the members intent disabled, state has no member-update events to
	// keep it current. Use the TTL cache and REST as the only sources then.
	if !ServiceSettings().SyncGuildMembersWithoutIntent() && c.dg.State != nil {
		if member, err = c.dg.State.Member(guildID, discordID); err == nil && member != nil {
			c.memberCache.Store(cacheKey, cachedMember{member: member, expiresAt: time.Now().Add(memberCacheTTL)})
			return member, nil
		}
	}

	// Fall back to the Discord API.
	if member, err = c.dg.GuildMember(guildID, discordID); err != nil {
		if IsDiscordErrorCode(err, discordgo.ErrCodeUnknownMember) {
			return nil, ErrMemberNotFound
		}

		// If the REST limiter is overloaded (too many concurrent requests
		// blocked by rate limits), return stale cached data rather than
		// failing the entire login/interaction flow.
		if allowStale && errors.Is(err, ErrDiscordRESTOverloaded) {
			if cached, ok := c.memberCache.Load(cacheKey); ok {
				return cached.member, nil
			}
		}

		return nil, fmt.Errorf("error getting guild member: %w", err)
	}

	if !ServiceSettings().SyncGuildMembersWithoutIntent() && c.dg.State != nil {
		if err := c.dg.State.MemberAdd(member); err != nil {
			c.logger.Debug("Error caching guild member in Discord state", zap.String("guild_id", guildID), zap.String("discord_id", discordID), zap.Error(err))
		}
	}
	c.memberCache.Store(cacheKey, cachedMember{member: member, expiresAt: time.Now().Add(memberCacheTTL)})
	return member, nil
}

// GuildMemberFresh is GuildMember for callers that grant privileges from the
// result. A cache hit inside memberCacheTTL is fine, but when the REST limiter
// is overloaded it fails instead of serving an expired entry.
func (c *DiscordIntegrator) GuildMemberFresh(guildID, discordID string) (*discordgo.Member, error) {
	return c.guildMember(guildID, discordID, false)
}

// GuildRoles returns the guild's roles (with their permission bits), from
// discordgo's gateway-populated state when present, else from the API.
func (c *DiscordIntegrator) GuildRoles(guildID string) ([]*discordgo.Role, error) {
	if c.dg.State != nil {
		if g, err := c.dg.State.Guild(guildID); err == nil && g != nil && len(g.Roles) > 0 {
			return g.Roles, nil
		}
	}
	return c.dg.GuildRoles(guildID)
}

// GuildOwnerID returns the Discord ID of the guild's owner, from discordgo's
// gateway-populated state when present, else from the API.
func (c *DiscordIntegrator) GuildOwnerID(guildID string) (string, error) {
	if c.dg.State != nil {
		if g, err := c.dg.State.Guild(guildID); err == nil && g != nil && g.OwnerID != "" {
			return g.OwnerID, nil
		}
	}
	g, err := c.dg.Guild(guildID)
	if err != nil {
		return "", err
	}
	return g.OwnerID, nil
}

// maxGroupTextLength is the column size, IN CHARACTERS, of the groups table's
// name and description columns (VARCHAR(255),
// migrate/sql/20180103142001_initial_schema.sql:182-183). PostgreSQL and
// CockroachDB both measure VARCHAR(n) in characters, not bytes.
//
// Discord guild descriptions can reach 300 characters and so can exceed it,
// which makes GroupCreate/GroupUpdate fail with SQLSTATE 22001 ("value too
// long for type character varying(255)") and permanently prevents the guild's
// group from being registered. Discord guild names cap at 100 characters and
// therefore never reach this limit.
const maxGroupTextLength = 255

// truncateRuneSafe truncates s to at most maxChars characters, never splitting
// a multi-byte character (Discord names and descriptions contain emoji). The
// unit is characters because that is the unit VARCHAR(n) counts; measuring in
// bytes would cut a 100-character emoji guild name down to 63 characters and
// could collapse two distinct guild names onto the same 255-byte prefix, which
// the UNIQUE constraint groups_name_key would then reject.
//
// On a string that is not valid UTF-8 AND longer than maxChars, the []rune
// conversion replaces each invalid byte with U+FFFD, so the result is a
// sanitised string rather than a byte prefix of the input. The character count
// is still correct, and Discord only ever hands us valid UTF-8, so this is a
// property of the function rather than a reachable behaviour.
func truncateRuneSafe(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	if len(s) <= maxChars {
		// A string can never have more characters than bytes, so this is
		// already within the limit.
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars])
}

// newGuildMetadata builds the initial GroupMetadata for a guild that is
// registering with Nakama for the first time.
//
// EchoVRCE retired global suspension inheritance. New guilds start with no
// inherited suspensions; guild owners choose their own.
func newGuildMetadata(guildID string) *GroupMetadata {
	return NewGuildGroupMetadata(guildID)
}

// guildSync registers (or updates) the Nakama group backing a Discord guild.
// When the guild owner is globally banned, the sync normally leaves the guild;
// leaveOnBannedOwner controls that. Reconciliation during pruning passes false
// so that leaving is deferred to the safety-threshold-checked prune path and
// no guild is left before the threshold check can run.
func (d *DiscordIntegrator) guildSync(ctx context.Context, logger *zap.Logger, guild *discordgo.Guild, leaveOnBannedOwner bool) error {
	logger = logger.With(zap.String("guild_id", guild.ID), zap.String("guild_name", guild.Name))

	// An unavailable-guild stub carries no name. groups.name is NOT NULL and
	// carries the UNIQUE constraint groups_name_key, so syncing one would
	// either fail outright or collide with every other unnamed guild. Refuse
	// explicitly rather than relying on the owner lookup below happening to
	// fail first.
	if guild.Name == "" {
		return fmt.Errorf("guild %s has no name; refusing to sync (unavailable guild stub?)", guild.ID)
	}

	var err error
	botUserID := d.DiscordIDToUserID(botDiscordIDFromState(d.dg.State))
	if botUserID == "" {
		return fmt.Errorf("failed to get bot user ID from state")
	}

	var groupID string
	// Ensure the guild owner is in the system.
	ownerUserID := d.DiscordIDToUserID(guild.OwnerID)
	if ownerUserID == "" {
		ownerMember, err := d.dg.GuildMember(guild.ID, guild.OwnerID)
		if err != nil {
			return fmt.Errorf("failed to get guild owner: %w", err)
		}

		ownerUserID, _, _, err = AuthenticateCustom(ctx, logger, d.db, ownerMember.User.ID, ownerMember.User.Username, true)
		if err != nil {
			// Leave guilds where the owner is globally banned. When called
			// from reconciliation (leaveOnBannedOwner=false), the leave is
			// deferred: the guild remains an orphan candidate and is left by
			// the safety-threshold-checked prune path instead.
			if leaveOnBannedOwner && status.Code(err) == codes.PermissionDenied {
				logger.Warn("Guild owner is globally banned. Leaving guild.", zap.String("guild_id", guild.ID), zap.String("owner_id", guild.OwnerID))
				if err := d.dg.GuildLeave(guild.ID); err != nil {
					return fmt.Errorf("error leaving guild: %w", err)
				}
			}
			return fmt.Errorf("failed to authenticate (or create) guild owner %s: %w", guild.OwnerID, err)
		}
		defer func() { d.QueueSyncMember(groupID, ownerMember.User.ID, false) }()
	}

	ownerAccount, err := d.nk.AccountGetId(ctx, ownerUserID)
	if err != nil {
		return fmt.Errorf("error getting owner account: %w", err)
	}

	if ownerAccount.GetDisableTime() != nil {
		if leaveOnBannedOwner {
			message := fmt.Sprintf("The owner of the guild `%s` (ID: %s) owned by <@%s> is globally banned. The guild will be removed.", guild.Name, guild.ID, guild.OwnerID)
			d.LogServiceAuditMessage(ctx, message, false)

			logger.Warn("Guild owner is globally banned. Leaving guild.", zap.String("guild_id", guild.ID), zap.String("owner_id", guild.OwnerID))
			if err := d.dg.GuildLeave(guild.ID); err != nil {
				return fmt.Errorf("error leaving guild: %w", err)
			}

			return nil
		}
		// Reconciliation must not leave guilds: leave decisions belong to the
		// safety-threshold-checked prune path. Report the failure so the guild
		// remains an orphan candidate and is left there instead.
		return fmt.Errorf("guild owner %s is globally banned", guild.OwnerID)
	}

	// Fit within the groups table's VARCHAR(255) name/description columns;
	// oversize values fail with SQLSTATE 22001 and the guild can never register.
	groupName := truncateRuneSafe(guild.Name, maxGroupTextLength)
	groupDescription := truncateRuneSafe(guild.Description, maxGroupTextLength)

	groupID = d.GuildIDToGroupID(guild.ID)
	if groupID == "" {
		// This is a new guild.
		gm := newGuildMetadata(guild.ID)

		metadataMap, err := gm.MarshalToMap()
		if err != nil {
			return fmt.Errorf("error marshalling guild group metadata: %w", err)
		}

		group, err := d.nk.GroupCreate(ctx, ownerUserID, groupName, botUserID, GuildGroupLangTag, groupDescription, guild.IconURL("512"), false, metadataMap, 100000)
		if err != nil {
			return fmt.Errorf("error creating group: %w", err)
		}

		groupID = group.Id
		d.LogServiceAuditMessage(ctx, fmt.Sprintf("Created guild `%s` (ID: %s) owned by <@%s>", guild.Name, guild.ID, guild.OwnerID), false)
		// Invite the owner to the game service guild.
	} else {
		// Update the group data
		if err := d.nk.GroupUpdate(ctx, groupID, SystemUserID, groupName, botUserID, GuildGroupLangTag, groupDescription, guild.IconURL("512"), false, nil, 100000); err != nil {
			return fmt.Errorf("error updating group: %w", err)
		}
	}

	// Load the guild group
	gg, err := GuildGroupLoad(ctx, d.nk, groupID)
	if err != nil {
		return fmt.Errorf("error loading guild group: %w", err)
	}

	gg.OwnerID = ownerUserID
	// RulesText is set by guild admins through the guild/group/update RPC and is
	// never derived from Discord. Only the legacy placeholder is erased here.
	migrateRulesText(gg.State)

	if err := GuildGroupStore(ctx, d.nk, d.guildGroupRegistry, gg); err != nil {
		logger.Error("Error storing guild group", zap.Error(err))
		return fmt.Errorf("error storing guild group: %w", err)
	}

	d.guildGroupRegistry.Add(gg)

	return nil
}

func (d *DiscordIntegrator) handleGuildCreate(logger *zap.Logger, _ *discordgo.Session, e *discordgo.GuildCreate) error {
	// Identifiers only, and typed: this fires once per guild on every reconnect,
	// so zap.Any here would silently accept a whole *discordgo.Guild in a later
	// refactor and dump every member, channel and presence of every returning
	// guild -- the same failure removed from the "Guild became unavailable"
	// branch above.
	logger.Info("Guild Create", zap.String("guild_id", e.Guild.ID))
	// The guild is back in state; it no longer needs outage protection.
	d.markGuildAvailable(e.Guild.ID)
	if err := d.guildSync(d.ctx, logger, e.Guild, true); err != nil {
		return fmt.Errorf("error during guild sync: %w", err)
	}
	return nil
}

func (d *DiscordIntegrator) handleGuildUpdate(logger *zap.Logger, _ *discordgo.Session, e *discordgo.GuildUpdate) error {
	logger.Info("Guild Update", zap.Any("guild", e.Guild.ID))
	if err := d.guildSync(d.ctx, logger, e.Guild, true); err != nil {
		return fmt.Errorf("error during guild sync: %w", err)
	}
	return nil
}

func (d *DiscordIntegrator) handleGuildDelete(logger *zap.Logger, _ *discordgo.Session, e *discordgo.GuildDelete) error {

	d.LogServiceAuditMessage(d.ctx, fmt.Sprintf("Deleted guild `%s` (ID: %s), owned by <@%s>", e.Guild.ID, e.Guild.ID, e.Guild.OwnerID), false)
	logger.Info("Guild Delete", zap.Any("guild", e.Guild.ID))
	groupID := d.GuildIDToGroupID(e.Guild.ID)
	if groupID == "" {
		return nil
	}

	// Log the metadata of the group before deleting it.
	//
	// Get returns nil when the group exists in the database but is absent from the
	// registry (the rebuild filters on GuildGroupLangTag, and any failure between
	// GroupCreate and registry.Add in guildSync leaves that window open).
	// GroupMetadata is an embedded VALUE, so dereferencing a nil *GuildGroup here
	// panics — and discordgo runs handlers on bare goroutines with no recover, so
	// the panic would take down the process. Still delete the group; only the
	// metadata detail in the log is lost.
	if gg := d.guildGroupRegistry.Get(groupID); gg != nil {
		logger.Info("Deleting guild group", zap.String("group_id", groupID), zap.Any("metadata", gg.GroupMetadata))
	} else {
		logger.Info("Deleting guild group (not present in registry)", zap.String("group_id", groupID))
	}

	// report_only is documented as "the operator's single freeze switch during
	// an incident", and it was not one: it gated the prune pass only, while
	// this event path deleted groups regardless. A GUILD_DELETE arriving mid
	// incident -- which is precisely when Discord's reads are least
	// trustworthy, and the reason the prune pass learned to distrust them --
	// destroyed the group's role mappings, channel IDs and suspension
	// inheritance despite the freeze, and a re-add would come back as a fresh
	// group with default metadata.
	//
	// Under the freeze the group is left in place. If the bot really was
	// removed, the prune pass collects it once writes are re-armed; the cost
	// of waiting is a stale group, and the cost of not waiting is
	// unrecoverable.
	if ServiceSettings().PruneSettings.ReportOnly {
		logger.Warn("Guild delete: group NOT deleted, prune settings are report-only",
			zap.String("group_id", groupID), zap.String("guild_id", e.Guild.ID))
		return nil
	}

	if err := d.nk.GroupDelete(d.ctx, groupID); err != nil {
		return fmt.Errorf("error deleting group: %w", err)
	}
	d.Purge(e.Guild.ID)
	return nil
}

func (d *DiscordIntegrator) handleMemberAdd(_ *zap.Logger, _ *discordgo.Session, _ *discordgo.GuildMemberAdd) error {
	/*
		logger.Info("Member Add", zap.Any("member", e))
		if err := d.SyncGuildGroupMember(ctx, d.DiscordIDToUserID(e.Member.User.ID), d.GuildIDToGroupID(e.GuildID)); err != nil {
			return fmt.Errorf("failed to sync guild group member: %w", err)
		}
	*/

	return nil
}

func (d *DiscordIntegrator) handleMemberUpdate(logger *zap.Logger, s *discordgo.Session, e *discordgo.GuildMemberUpdate) error {
	if e.Member == nil || e.Member.User == nil {
		return nil
	}

	// Keep the local member cache fresh with data received from the gateway.
	cacheKey := e.GuildID + ":" + e.Member.User.ID
	d.memberCache.Store(cacheKey, cachedMember{member: e.Member, expiresAt: time.Now().Add(memberCacheTTL)})

	// Ignore unknown guilds
	groupID := d.GuildIDToGroupID(e.GuildID)
	if groupID == "" {
		return nil
	}

	ctx := d.ctx
	userID := d.DiscordIDToUserID(e.Member.User.ID)

	if userID == "" {
		return nil
	}

	// Ignore members who haven't logged into echo
	if ok, _ := HasLoggedIntoEcho(ctx, d.nk, userID); !ok {
		return nil
	}

	// Retrieve the EVR account for the user
	evrAccount, err := EVRProfileLoad(ctx, d.nk, userID)
	if err != nil {
		return fmt.Errorf("error loading evr profile: %w", err)
	}

	// Get the guild group
	group := d.guildGroupRegistry.Get(groupID)
	if group == nil {
		return nil // No group found, nothing to do.
	}

	accountUpdate := false

	// If the guild has a linked role, update it. Gate on whether the role
	// actually moved: this returns cleanly for a member whose roles already
	// match, which is the overwhelmingly common case, and treating that as a
	// change made almost every member-update event issue an account write.
	isActive := evrAccount.IsLinked() && !evrAccount.IsDisabled()
	if roleChanged, err := d.updateMemberRole(e.Member, group.RoleMap.AccountLinked, isActive); err != nil {
		logger.Warn("Error updating headset-linked role", zap.String("role", group.RoleMap.AccountLinked), zap.Error(err))
	} else if roleChanged {
		accountUpdate = true
	}

	// Ensure the user is in the group
	if groups, err := GuildUserGroupsList(ctx, d.nk, d.guildGroupRegistry, userID); err != nil {
		return fmt.Errorf("error getting user guild groups: %w", err)
		// Check if the user is already in the group
	} else if _, ok := groups[groupID]; !ok {
		// Add the player to the group
		if err := d.nk.GroupUsersAdd(ctx, SystemUserID, groupID, []string{evrAccount.ID()}); err != nil {
			return fmt.Errorf("error joining group: %w", err)
		}
		accountUpdate = true
	}

	// Update the role cache
	if updated := group.RoleCacheUpdate(evrAccount, e.Member.Roles); updated {
		if err := GuildGroupStore(ctx, d.nk, d.guildGroupRegistry, group); err != nil {
			return fmt.Errorf("error storing guild group: %w", err)
		}
	}

	locale := e.User.Locale
	avatarURL := ""
	// If this is there active group, update the account with this guild
	if groupID == evrAccount.GetActiveGroupID().String() {
		avatarURL = e.Member.AvatarURL("512")
		accountUpdate = true
	}

	// Update the username if it has changed.
	if evrAccount.Username() != e.User.Username {
		accountUpdate = true
	}

	// Update the display name if it has changed.
	if InGameName(e.Member) != evrAccount.GetGroupIGNData(groupID).DisplayName {
		// Adopt the returned profile: a conflict retry reloads it, and the
		// account metadata written below is marshalled from this pointer.
		updated, err := d.syncMembersIGN(ctx, logger, evrAccount, e.Member, group)
		if err != nil {
			return fmt.Errorf("error syncing display name: %w", err)
		}
		evrAccount = updated
		accountUpdate = true
	}

	if accountUpdate {
		accountMetadata, err := evrAccount.MarshalMap()
		if err != nil {
			return fmt.Errorf("failed to marshal account metadata: %w", err)
		}
		if err := d.nk.AccountUpdateId(ctx, evrAccount.ID(), e.Member.User.Username, accountMetadata, evrAccount.GetActiveGroupDisplayName(), "", "", locale, avatarURL); err != nil {
			return fmt.Errorf("failed to update account: %w", err)
		}
	}

	// If the guild forces IGNs to match discord while online
	if group.DisplayNameForceNickToIGN {
		// And the player is online
		// Search for them in a match from this guild
		query := fmt.Sprintf("+group_id:%s +players.user_id:%s", Query.EscapeIndexValue(groupID), Query.EscapeIndexValue(evrAccount.ID()))
		matches, err := d.nk.MatchList(ctx, 100, true, "", nil, nil, query)
		if err != nil {
			logger.Warn("Failed to list matches for guild group member", zap.Error(err), zap.String("query", query))
			return fmt.Errorf("failed to list matches for guild group member: %w", err)
		}
		// Check that the player is not just a spectator
		if len(matches) > 0 {
			for _, match := range matches {
				label := MatchLabel{}
				if err := json.Unmarshal([]byte(match.GetLabel().GetValue()), &label); err != nil {
					logger.Warn("Failed to unmarshal match label", zap.Error(err), zap.String("string", match.GetLabel().GetValue()))
					continue
				}
				if player := label.GetPlayerByUserID(evrAccount.ID()); player != nil {
					if player.DisplayName != InGameName(e.Member) {
						AuditLogSendGuild(s, group, fmt.Sprintf("Forcing guild nick to match in-game name for `%s` (`%s` -> `%s`)", EscapeDiscordMarkdown(e.Member.User.Username), EscapeDiscordMarkdown(InGameName(e.Member)), EscapeDiscordMarkdown(player.DisplayName)))
						// Force the display name to match the in-game name
						if err := s.GuildMemberNickname(group.GuildID, e.Member.User.ID, player.DisplayName); err != nil {
							logger.Warn("Failed to set display name", zap.Error(err))
						}
					}
					break
				}
			}
		}
	}

	logger.Info("Member Updated", zap.Any("before_update", e.BeforeUpdate), zap.Any("member", e.Member))

	return nil
}

// syncMembersIGN updates the member's in-game name for guildGroup from Discord.
//
// It returns the profile that was actually written. On a version conflict the
// retry below RE-READS the stored profile, which rebinds the local `profile` to
// a different object -- so a caller that keeps using the pointer it passed in is
// holding a profile that predates the reload, and any account metadata it builds
// from that pointer discards whatever the concurrent writer committed. That is
// the exact clobber the retry exists to prevent, so the new pointer is returned
// and callers must adopt it. The no-op paths return the caller's own profile
// unchanged; only an error returns nil.
func (d *DiscordIntegrator) syncMembersIGN(ctx context.Context, logger *zap.Logger, profile *EVRProfile, member *discordgo.Member, guildGroup *GuildGroup) (*EVRProfile, error) {
	groupID := guildGroup.IDStr()
	displayName := InGameName(member)

	// Check if the current IGN data is locked or an override - if so, don't update from Discord.
	// The write below goes through SetGroupDisplayName, which stores
	// IsOverride: false, so letting a protected name through here does not just
	// shadow the override for one session — it destroys it in storage.
	currentIGN := profile.GetGroupIGNData(groupID)
	if currentIGN.IsProtectedFromDiscordSync(displayName) {
		// Held by its override. An unlocked override with no baseline records the
		// current nickname now, so the player's next nickname change releases it.
		return d.recordOverrideNick(ctx, logger, profile, groupID, displayName)
	}

	// Check if display name actually changed
	if currentIGN.DisplayName == displayName {
		// No change needed
		return profile, nil
	}

	ownerMap, err := DisplayNameOwnerSearch(ctx, d.nk, []string{displayName})
	if err != nil {
		// If it errors, set the display name to their username
		logger.Error("Error checking owner of display name.", zap.String("display_name", displayName), zap.Error(err))
		return nil, err
	}
	if len(ownerMap) > 0 && !slices.Contains(ownerMap[displayName], profile.ID()) {
		// The display name is owned by some one else.
		if guildGroup.DisplayNameInUseNotifications {
			// Notify the user that the display name they have chosen is in use.
			ownerID := ownerMap[displayName][0]
			logger.Warn("Display name in use", zap.String("owner_id", ownerID), zap.String("display_name", displayName), zap.String("caller_user_id", profile.ID()))
			if err := d.SendDisplayNameInUseNotification(ctx, member.User.ID, d.ownerUsername(ctx, ownerID), displayName, member.User.Username); err != nil {
				logger.Debug("Error sending display name in use notification", zap.String("owner_id", ownerID), zap.String("display_name", displayName), zap.Error(err))
			}
		}
		return profile, nil
	}

	// This user may use this display name.
	//
	// Serialize the write-and-retry below per user id. Both call paths --
	// handleMemberUpdate, invoked once per discordgo gateway-event goroutine,
	// and syncMember, invoked from the single-worker queue drain loop -- reach
	// here, and for the SAME user they can otherwise run concurrently and
	// race this version-conflict retry loop against each other rather than
	// against an unrelated writer, exhausting it under fan-out. Locking here
	// (rather than at each call site) covers both by construction instead of
	// relying on two call sites staying in sync. The lock starts here, not at
	// the top of the function, so it is never held across the storage-index
	// read above or the Discord API notification call in the branch above it
	// -- neither touches the retry loop below, and the notification call in
	// particular is an unbounded external HTTP request that must not be able
	// to stall every other concurrent event for this user.
	mu, _ := d.ignSyncMu.LoadOrStore(profile.ID(), &sync.Mutex{})
	mu.Lock()
	defer mu.Unlock()

	// Update the EVRProfile's InGameNames map and persist with retry on version conflict.
	// Re-load the full profile on each retry to avoid overwriting concurrent changes.
	const maxDisplayNameRetries = 3
	for attempt := 0; attempt < maxDisplayNameRetries; attempt++ {
		if attempt > 0 {
			var err error
			profile, err = EVRProfileLoad(ctx, d.nk, profile.ID())
			if err != nil {
				return nil, fmt.Errorf("error reloading EVR profile for retry: %w", err)
			}
		}
		profile.SetGroupDisplayName(groupID, displayName)
		err := EVRProfileUpdate(ctx, d.nk, profile.ID(), profile)
		if err == nil {
			if currentIGN.IsOverride {
				// The write released an override: the player changed their nickname.
				logger.Info("Released IGN override on nickname change", zap.String("user_id", profile.ID()), zap.String("group_id", groupID))
			}
			break
		}
		if !isVersionConflictError(err) || attempt == maxDisplayNameRetries-1 {
			logger.Error("Error updating EVR profile with new display name", zap.String("display_name", displayName), zap.Error(err))
			return nil, fmt.Errorf("error updating EVR profile: %w", err)
		}
		logger.Warn("Version conflict updating display name, retrying", zap.Int("attempt", attempt+1), zap.String("display_name", displayName))
	}

	// Update the display name history as well
	history, err := DisplayNameHistoryLoad(ctx, d.nk, profile.ID())
	if err != nil {
		return nil, fmt.Errorf("error loading display name history: %w", err)
	}
	// Update and store the display name history.
	history.Update(groupID, displayName, member.User.Username, false)
	err = DisplayNameHistoryStore(ctx, d.nk, profile.ID(), history)
	if err != nil {
		return nil, fmt.Errorf("error storing display name history: %w", err)
	}

	logger.Info("Updated display name from Discord",
		zap.String("user_id", profile.ID()),
		zap.String("group_id", groupID),
		zap.String("old_display_name", currentIGN.DisplayName),
		zap.String("new_display_name", displayName))

	return profile, nil
}

func (d *DiscordIntegrator) SendDisplayNameInUseNotification(ctx context.Context, discordID, ownerUsername, displayName string, fallbackDisplayName string) error {
	// Only notify the user if the force display name to match IGN is set.
	message := displayNameInUseMessage(displayName, ownerUsername, fallbackDisplayName)
	if _, err := SendUserMessage(ctx, d.dg, discordID, message); err != nil {
		return fmt.Errorf("error sending message: %w", err)
	}
	return nil
}

// updateMemberRole grants or revokes roleID on member, and reports whether it
// actually changed anything.
//
// Three paths here do nothing at all: an unconfigured (empty) role ID, a nil
// member, and -- by far the most common -- a member whose roles already match
// the requested state. All three used to return a bare nil, which is
// indistinguishable from "I changed something" to a caller that only checks the
// error. Callers that gate a side effect must gate it on changed, not on
// err == nil.
func (d *DiscordIntegrator) updateMemberRole(member *discordgo.Member, roleID string, hasRole bool) (changed bool, err error) {
	if roleID == "" || member == nil {
		return false, nil
	}
	if hasRole && !slices.Contains(member.Roles, roleID) {
		if err := d.dg.GuildMemberRoleAdd(member.GuildID, member.User.ID, roleID); err != nil {
			return false, fmt.Errorf("error adding role to member: %w", err)
		}
		return true, nil
	} else if !hasRole && slices.Contains(member.Roles, roleID) {
		if err := d.dg.GuildMemberRoleRemove(member.GuildID, member.User.ID, roleID); err != nil {
			return false, fmt.Errorf("error removing role from member: %w", err)
		}
		return true, nil
	}
	return false, nil
}

func (d *DiscordIntegrator) GuildGroupMemberRemove(ctx context.Context, guildID, discordID string, callerDiscordID string) error {
	groupID := d.GuildIDToGroupID(guildID)
	if groupID == "" {
		return nil
	}

	// Membership of the default guild group is not derived from Discord, so a
	// Discord-driven removal (no issuing moderator) must not undo it (#749).
	// An explicit kick or ban by a moderator still applies.
	if callerDiscordID == "" && isDefaultGuildGroup(groupID) {
		return nil
	}

	userID := d.DiscordIDToUserID(discordID)
	if userID == "" {
		return nil
	}

	callerID := ""
	if callerDiscordID != "" {
		callerID = d.DiscordIDToUserID(callerDiscordID)
	}

	md, err := EVRProfileLoad(ctx, d.nk, userID)
	if err != nil {
		return fmt.Errorf("error getting account metadata: %w", err)
	}

	if callerID != "" {
		if err := d.nk.GroupUsersKick(ctx, callerID, groupID, []string{userID}); err != nil {
			return fmt.Errorf("error kicking user from group: %w", err)
		}
	} else {
		if err := d.nk.GroupUserLeave(ctx, groupID, userID, md.Username()); err != nil {
			return fmt.Errorf("error removing user from group: %w", err)
		}
	}

	md.DeleteGroupDisplayName(groupID)
	if md.GetActiveGroupID().String() == groupID {
		md.SetActiveGroupID(uuid.Nil)
	}

	// Store the account metadata and invalidate the ServerProfile cache
	if err := EVRProfileUpdate(ctx, d.nk, userID, md); err != nil {
		return fmt.Errorf("failed to update account: %w", err)
	}
	return nil
}

// guildBanEnforcementNotice is the user-facing notice attached to the
// enforcement record written when a player is banned from a guild via Discord.
const guildBanEnforcementNotice = "Banned from this guild's Discord server."

// writeGuildBanEnforcement records a durable, lifetime enforcement suspension so
// that the shared lobby join gate (lobbyAuthorize) rejects the banned user on
// BOTH the direct-join and matchmaking/find paths, for PUBLIC and private guilds
// alike (issue #467: a Discord guild ban previously only removed group membership,
// which has zero effect on join authorization for public guilds).
//
// The record is scoped to the banning guild's groupID and is written with
// AllowPrivateLobbies=false so CheckEnforcementSuspensions applies it to every
// game mode (evr.AllModes). It MUST NOT be widened to other guilds: guild
// isolation is absolute (AGENTS.md). reason is recorded as the auditor note;
// enforcerUserID/enforcerDiscordID identify the banning moderator when known.
func (d *DiscordIntegrator) writeGuildBanEnforcement(ctx context.Context, logger *zap.Logger, groupID, userID, enforcerUserID, enforcerDiscordID, reason string) error {
	if groupID == "" {
		return fmt.Errorf("writeGuildBanEnforcement: empty groupID")
	}
	if userID == "" {
		return fmt.Errorf("writeGuildBanEnforcement: empty userID")
	}

	journal := NewGuildEnforcementJournal(userID)
	if err := StorableRead(ctx, d.nk, userID, journal, false); err != nil {
		// A missing journal is expected for users who have never been
		// enforced; continue with the freshly-initialized journal. Any other
		// read failure (e.g. storage unavailable) is logged but must not abort
		// the ban: failing to read MUST NOT leave the ban unenforced.
		if status.Code(err) != codes.NotFound {
			logger.Warn("Failed to read enforcement journal for guild ban; continuing with new journal",
				zap.String("uid", userID), zap.String("gid", groupID), zap.Error(err))
		}
	}

	// Lifetime suspension scoped to the banning guild. AllowPrivateLobbies=false
	// ensures the suspension covers all modes (public and private lobbies).
	record := journal.AddRecord(groupID, enforcerUserID, enforcerDiscordID,
		guildBanEnforcementNotice, reason,
		false, // requireCommunityValues
		false, // allowPrivateLobbies: false -> blocks ALL modes
		LifetimeSuspensionDuration)

	if err := SyncJournalAndProfileWithRetry(ctx, d.nk, userID, journal); err != nil {
		return fmt.Errorf("writeGuildBanEnforcement: failed to persist enforcement journal: %w", err)
	}

	// Tell the guilds that inherit this lifetime ban (#818). The ban posts no
	// notice in the banning guild (Discord shows its own), so nothing is skipped.
	if d.guildGroupRegistry != nil {
		notifyInheritingGuildsAsync(ctx, logger, d.nk, d.guildGroupRegistry, func(channelID string, msg *discordgo.MessageSend) error {
			return postChannelMessage(d.dg, d.sendChannelMessageFn, channelID, msg)
		}, &d.noticeWG,
			d.guildGroupRegistry.Get(groupID), record, userID, "", nil)
	}

	return nil
}

func (d *DiscordIntegrator) handleGuildBanAdd(ctx context.Context, logger *zap.Logger, s *discordgo.Session, e *discordgo.GuildBanAdd) error {

	groupID := d.GuildIDToGroupID(e.GuildID)
	if groupID == "" {
		return fmt.Errorf("guild not found")
	}

	userID := d.DiscordIDToUserID(e.User.ID)
	if userID == "" {
		return fmt.Errorf("user not found")
	}

	if ok, _ := HasLoggedIntoEcho(ctx, d.nk, userID); !ok {
		return nil
	}

	logger = logger.With(zap.String("event", "GuildBanAdd"), zap.String("guild_id", e.GuildID), zap.String("discord_id", e.User.ID), zap.String("gid", groupID), zap.String("uid", userID), zap.String("username", e.User.Username))

	// Fetch the audit log for recent bans
	auditLogs, err := s.GuildAuditLog(e.GuildID, "", "", int(discordgo.AuditLogActionMemberBanAdd), 1)
	if err != nil {
		return fmt.Errorf("error fetching audit log: %w", err)
	}
	var (
		issuerDiscordID string
		issuerUserID    string
		banReason       string
	)
	if len(auditLogs.AuditLogEntries) == 0 {
		logger.Warn("No relevant audit log entries found.")
	} else if latestBan := auditLogs.AuditLogEntries[0]; latestBan.TargetID != e.User.ID {
		logger.Warn("Latest ban action does not match the user ID", zap.String("target_id", latestBan.TargetID))
	} else if issuer, err := s.User(latestBan.UserID); err != nil {
		logger.Warn("Failed to fetch issuing user", zap.Error(err))
	} else {
		issuerDiscordID = issuer.ID
		issuerUserID = d.DiscordIDToUserID(issuer.ID)
		banReason = latestBan.Reason
		logger = logger.With(
			zap.String("issuer_username", issuer.Username),
			zap.String("issuer_user_id", issuerUserID),
			zap.String("issuer_discord_id", issuer.ID),
			zap.String("reason", latestBan.Reason),
			zap.Any("audit_log", latestBan),
		)
	}

	if err := d.GuildGroupMemberRemove(ctx, e.GuildID, e.User.ID, issuerDiscordID); err != nil {
		// A failed membership removal (e.g. "group permission denied") MUST NOT
		// silently leave the ban unenforced. The enforcement marker below is the
		// authoritative join gate, so we log and proceed to write it regardless.
		logger.Warn("Error removing guild group member", zap.Any("guildMemberRemove", e), zap.Error(err))
	}

	// Write a durable enforcement record scoped to THIS guild's group so the
	// shared lobby join gate rejects the banned user on both the direct-join and
	// matchmaking/find paths, regardless of guild privacy (issue #467). Membership
	// removal alone does not block joins to public guilds.
	auditNote := fmt.Sprintf("Discord guild ban (banned by <@%s>)", issuerDiscordID)
	if banReason != "" {
		auditNote = fmt.Sprintf("%s: %s", auditNote, banReason)
	}
	if err := d.writeGuildBanEnforcement(ctx, logger, groupID, userID, issuerUserID, issuerDiscordID, auditNote); err != nil {
		logger.Error("Failed to write guild ban enforcement; banned user may still be able to join", zap.Error(err))
		return fmt.Errorf("failed to enforce guild ban: %w", err)
	}

	logger.Info("User was banned from guild", zap.String("event", "GuildBanAdd"))
	return nil
}

type DisplayNameInUseError struct {
	DisplayName string
	UserIDs     []string
}

func (e DisplayNameInUseError) Error() string {
	return fmt.Sprintf("display name `%s` is already in use by %s", e.DisplayName, e.UserIDs)
}

func (d *DiscordIntegrator) CheckUser2FA(ctx context.Context, userID uuid.UUID) (bool, error) {
	discordID, err := GetDiscordIDByUserID(ctx, d.db, userID.String())
	if err != nil {
		return false, fmt.Errorf("error getting discord id: %w", err)
	}
	user, err := d.dg.User(discordID)
	if err != nil {
		return false, fmt.Errorf("error getting discord user: %w", err)
	}
	return user.MFAEnabled, nil
}

func (d *DiscordIntegrator) ReplaceMentions(message string) string {

	replacedMessage := mentionRegex.ReplaceAllStringFunc(message, func(mention string) string {
		matches := mentionRegex.FindStringSubmatch(mention)
		if len(matches) > 1 {
			userID := matches[1]
			if uuid.FromStringOrNil(userID).IsNil() {
				return mention
			}
			discordID := d.UserIDToDiscordID(userID)
			return "<@" + discordID + ">"
		}
		return mention
	})
	return replacedMessage
}

func (d *DiscordIntegrator) LogServiceAuditMessage(ctx context.Context, message string, replaceMentions bool) (*discordgo.Message, error) {
	// replace all <@uuid> mentions with <@discordID>

	if settings := ServiceSettings(); settings.ServiceGuildID != "" {
		if replaceMentions {
			message = d.ReplaceMentions(message)
		}
		return d.dg.ChannelMessageSend(settings.ServiceGuildID, message)
	}
	return nil, nil
}
func HasLoggedIntoEcho(ctx context.Context, nk runtime.NakamaModule, userID string) (bool, error) {
	// If the member hasn't ever logged into echo, then don't sync them.
	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{
		{
			Collection: LoginStorageCollection,
			Key:        LoginHistoryStorageKey,
			UserID:     userID,
		},
	})
	if err != nil {
		return false, fmt.Errorf("error reading game profile: %w", err)
	}

	return len(objs) > 0, nil
}

func SendUserMessage(ctx context.Context, dg *discordgo.Session, userID, message string) (*discordgo.Message, error) {
	channel, err := dg.UserChannelCreate(userID)
	if err != nil {
		return nil, fmt.Errorf("error creating user channel: %w", err)
	}

	return dg.ChannelMessageSend(channel.ID, message)
}

func (d *DiscordIntegrator) GuildGroupName(groupID string) string {
	guildID := d.GroupIDToGuildID(groupID)
	if guildID == "" {
		return ""
	}
	guild, err := d.dg.Guild(guildID)
	if err != nil {
		return ""
	}
	return guild.Name
}

// updatePlatformRoles updates Standalone and PCVR roles based on the user's login history
func (d *DiscordIntegrator) updatePlatformRoles(ctx context.Context, _ *zap.Logger, member *discordgo.Member, group *GuildGroup, userID string) error {
	// Skip if neither role is configured
	if group.RoleMap.Standalone == "" && group.RoleMap.PCVR == "" {
		return nil
	}

	// Get the user's login history to determine their platform
	objs, err := d.nk.StorageRead(ctx, []*runtime.StorageRead{
		{
			Collection: LoginStorageCollection,
			Key:        LoginHistoryStorageKey,
			UserID:     userID,
		},
	})
	if err != nil {
		return fmt.Errorf("error reading login history: %w", err)
	}

	if len(objs) == 0 {
		return nil
	}

	loginHistory := &LoginHistory{}
	if err := json.Unmarshal([]byte(objs[0].Value), loginHistory); err != nil {
		return fmt.Errorf("error unmarshalling login history: %w", err)
	}

	var mostRecentEntry *LoginHistoryEntry
	var mostRecentTime time.Time

	for _, entry := range loginHistory.Active {
		if entry.UpdatedAt.After(mostRecentTime) {
			mostRecentTime = entry.UpdatedAt
			mostRecentEntry = entry
		}
	}
	if mostRecentEntry == nil {
		for _, entry := range loginHistory.History {
			if entry.UpdatedAt.After(mostRecentTime) {
				mostRecentTime = entry.UpdatedAt
				mostRecentEntry = entry
			}
		}
	}

	if mostRecentEntry == nil {
		return nil
	}

	switch {
	case mostRecentEntry.LoginData.AppId == QuestAppId:
		if _, err := d.updateMemberRole(member, group.RoleMap.Standalone, true); err != nil {
			return fmt.Errorf("error updating Standalone role: %w", err)
		}
	case mostRecentEntry.LoginData.AppId == PcvrAppId:
		if _, err := d.updateMemberRole(member, group.RoleMap.PCVR, true); err != nil {
			return fmt.Errorf("error updating PCVR role: %w", err)
		}
	default:
		switch mostRecentEntry.LoginData.BuildNumber {
		case evr.PCVRBuild:
			if _, err := d.updateMemberRole(member, group.RoleMap.PCVR, true); err != nil {
				return fmt.Errorf("error updating PCVR role: %w", err)
			}
		case evr.StandaloneBuildNumber:
			if _, err := d.updateMemberRole(member, group.RoleMap.Standalone, true); err != nil {
				return fmt.Errorf("error updating Standalone role: %w", err)
			}
		}
	}

	return nil
}
