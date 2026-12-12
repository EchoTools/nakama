package server

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap"
)

// A CDN level is a level that is not one of evr.StockLevels: it is delivered by the nevr CDN (the level
// manifest, evr_level_manifest.go), so only a client or game server running nevr-runtime 7.0.0 or newer can
// load it. Quest standalone and PCVR follow the same rule. A stock client (no nevr_identity) loads stock
// levels only.

// cdnLevelMinRuntime is the least nevr-runtime MAJOR.MINOR.PATCH that loads CDN levels. A prerelease or build
// suffix is ignored, so 7.0.0-dev.19334+c330de77b counts as 7.0.0 (semver.Compare would sort it below 7.0.0,
// which is why it is not used here).
var cdnLevelMinRuntime = [3]int{7, 0, 0}

// cdnLevelRefusal is what a player is told when a lobby's level needs a newer client than theirs.
const cdnLevelRefusal = "this lobby needs nevr-runtime 7 or newer"

// nevrRuntimeVersionCore reads MAJOR.MINOR[.PATCH] from the start of a version: "7.0.0", "v7.0.0-dev.3+abc",
// "v7.0.0-12-gabc-dirty", or the registration form "v7.0.0 (abc Release signed-release)". The core must end
// at '.', '-', '+', ' ' or the end. A missing PATCH reads as 0.
var nevrRuntimeVersionCore = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,8})\.(0|[1-9][0-9]{0,8})(?:\.(0|[1-9][0-9]{0,8}))?(?:[+ -]|$)`)

// nevrRuntimeVersionAtLeast reports whether a nevr-runtime version's MAJOR.MINOR.PATCH is min or newer,
// ignoring any prerelease and build. A version that is empty or does not start with MAJOR.MINOR is not.
func nevrRuntimeVersionAtLeast(version string, min [3]int) bool {
	m := nevrRuntimeVersionCore.FindStringSubmatch(version)
	if m == nil {
		return false
	}
	var got [3]int
	for i, part := range m[1:4] {
		if part != "" {
			got[i], _ = strconv.Atoi(part)
		}
	}
	for i := range got {
		if got[i] != min[i] {
			return got[i] > min[i]
		}
	}
	return true
}

// nevrRuntimeLoadsCDNLevels reports whether a nevr-runtime version can load CDN levels.
func nevrRuntimeLoadsCDNLevels(version string) bool {
	return nevrRuntimeVersionAtLeast(version, cdnLevelMinRuntime)
}

// isConcreteLevel reports whether level names a level, rather than "none chosen" (unset, unspecified or
// unloaded).
func isConcreteLevel(level evr.Symbol) bool {
	return level != evr.LevelUnspecified && level != evr.LevelUnloaded
}

// isCDNLevel reports whether level is a concrete level outside evr.StockLevels. Any such level needs
// nevr-runtime 7.0.0+; whether it may be used at all is the manifest's call (resolveSessionLevel).
func isCDNLevel(level evr.Symbol) bool {
	return isConcreteLevel(level) && !evr.IsStockLevel(level)
}

// CanLoadLevel reports whether the session's game client can load level: always for a stock level or no
// level, and for a CDN level only when the client declared nevr-runtime 7.0.0 or newer at login.
func (s *SessionParameters) CanLoadLevel(level evr.Symbol) bool {
	return !isCDNLevel(level) || s.LoadsCDNLevels()
}

// LoadsCDNLevels reports whether the session's game client declared nevr-runtime 7.0.0 or newer at login.
// A stock client, or a session with no parameters, does not.
func (s *SessionParameters) LoadsCDNLevels() bool {
	return s != nil && nevrRuntimeLoadsCDNLevels(s.NevrRuntimeVersion())
}

// cdnLevels lists the levels a backfill query excludes for a player (or party) that cannot load CDN levels:
// every non-stock level of any mode's list, and every level the manifest last fetched lists. It reads the
// cached manifest set and never fetches.
func cdnLevels() []evr.Symbol {
	set := make(map[evr.Symbol]struct{})
	for _, levels := range evr.LevelsByMode {
		for _, level := range levels {
			if isCDNLevel(level) {
				set[level] = struct{}{}
			}
		}
	}
	if m, ok := customLevelManifest.(interface{ Levels() []evr.Symbol }); ok {
		for _, level := range m.Levels() {
			if isCDNLevel(level) {
				set[level] = struct{}{}
			}
		}
	}
	out := make([]evr.Symbol, 0, len(set))
	for level := range set {
		out = append(out, level)
	}
	slices.Sort(out)
	return out
}

// cdnLevelExclusions is one "-label.level:<level>" query term for each of cdnLevels.
func cdnLevelExclusions() []string {
	levels := cdnLevels()
	terms := make([]string, 0, len(levels))
	for _, level := range levels {
		terms = append(terms, fmt.Sprintf("-label.level:%s", level.String()))
	}
	return terms
}

// sessionsUnableToLoadLevel returns the user id of each session in sessionIDs whose client cannot load
// level. A session that cannot be found, or has no parameters, counts as unable: its client is unknown.
func sessionsUnableToLoadLevel(registry SessionRegistry, sessionIDs []uuid.UUID, level evr.Symbol) []string {
	if !isCDNLevel(level) {
		return nil
	}
	return sessionsUnableToLoadCDNLevels(registry, sessionIDs)
}

// sessionsUnableToLoadCDNLevels returns the user id of each session in sessionIDs whose client cannot load
// CDN levels; a session that cannot be found is named "session:<id>" and counts as unable.
func sessionsUnableToLoadCDNLevels(registry SessionRegistry, sessionIDs []uuid.UUID) []string {
	var unable []string
	for _, sid := range sessionIDs {
		var s Session
		if registry != nil {
			s = registry.Get(sid)
		}
		if s == nil {
			unable = append(unable, "session:"+sid.String())
			continue
		}
		params, _ := LoadParams(s.Context())
		if !params.LoadsCDNLevels() {
			unable = append(unable, s.UserID().String())
		}
	}
	return unable
}

// currentLobbyParty is the session's lobby party as a find would see it (the tablet party when usable,
// else the party group named by PartyGroupName), looked up without joining or creating anything, and
// whether this session leads it. nil when the session is in none.
func (p *EvrPipeline) currentLobbyParty(session *sessionWS, lobbyParams *LobbySessionParameters) (*LobbyGroup, bool) {
	if ph, _, inTablet, usable := p.tabletParty(session); inTablet {
		if !usable || ph == nil {
			return nil, false
		}
		group := &LobbyGroup{ph: ph, tablet: true, sessions: p.nk.sessionRegistry}
		loginSID := ""
		if params, _ := LoadParams(session.Context()); params != nil && params.loginSession != nil {
			loginSID = params.loginSession.ID().String()
		}
		return group, group.isLeaderSession(session.ID().String(), loginSID)
	}
	if lobbyParams.PartyGroupName == "" || session.pipeline == nil || session.pipeline.partyRegistry == nil {
		return nil, false
	}
	id, ok := session.pipeline.partyRegistry.LookupGroupPartyID(lobbyParams.PartyGroupName)
	if !ok {
		return nil, false
	}
	ph, ok := session.pipeline.partyRegistry.Get(id)
	if !ok || ph == nil {
		return nil, false
	}
	group := &LobbyGroup{name: lobbyParams.PartyGroupName, ph: ph}
	leader := group.GetLeader()
	return group, leader != nil && leader.GetSessionId() == session.ID().String()
}

// partyMemberSessionIDs is every member session of group other than self.
func partyMemberSessionIDs(group *LobbyGroup, self uuid.UUID) []uuid.UUID {
	if group == nil {
		return nil
	}
	var ids []uuid.UUID
	for _, member := range group.List() {
		sid := uuid.FromStringOrNil(member.Presence.GetSessionId())
		if sid == self {
			continue
		}
		ids = append(ids, sid)
	}
	return ids
}

// NevrRuntimeVersionOrEmpty is NevrRuntimeVersion for a session that may have no parameters.
func (s *SessionParameters) NevrRuntimeVersionOrEmpty() string {
	if s == nil {
		return ""
	}
	return s.NevrRuntimeVersion()
}

// unsetLevelIfUnloadable sets lobbyParams.Level to LevelUnspecified (the mode's default: a stock level, see
// resolveSessionLevel) when it is a CDN level the player's client (selfParams) or a member's (memberSessionIDs)
// cannot load, and says so. It is how find and create treat such a level: not a refusal, the mode's default.
func unsetLevelIfUnloadable(logger *zap.Logger, registry SessionRegistry, selfParams *SessionParameters, memberSessionIDs []uuid.UUID, lobbyParams *LobbySessionParameters, path string) {
	if !isCDNLevel(lobbyParams.Level) {
		return
	}
	var unable []string
	if !selfParams.CanLoadLevel(lobbyParams.Level) {
		unable = append(unable, lobbyParams.UserID.String())
	}
	unable = append(unable, sessionsUnableToLoadLevel(registry, memberSessionIDs, lobbyParams.Level)...)
	if len(unable) == 0 {
		return
	}
	logger.Info("Level unset to the mode's default: a player cannot load it",
		zap.String("path", path),
		zap.String("mode", lobbyParams.Mode.String()),
		zap.String("level", lobbyParams.Level.String()),
		zap.String("client_version", selfParams.NevrRuntimeVersionOrEmpty()),
		zap.Strings("unable_uids", unable),
		zap.Int("party_members", len(memberSessionIDs)))
	lobbyParams.Level = evr.LevelUnspecified
}

// partyLoadsCDNLevels reports whether the player's client (selfParams) and every member's
// (memberSessionIDs) can load CDN levels.
func partyLoadsCDNLevels(registry SessionRegistry, selfParams *SessionParameters, memberSessionIDs []uuid.UUID) bool {
	return selfParams.LoadsCDNLevels() && len(sessionsUnableToLoadCDNLevels(registry, memberSessionIDs)) == 0
}

// lobbyFindLevelRules applies the level rules to a find. A requested level the player, or (for a party
// leader) any member, cannot load becomes the mode's default; and if anyone in the party cannot load CDN
// levels, backfill skips lobbies on them (ExcludeCDNLevels), for leader and followers alike, so the party
// lands together.
func (p *EvrPipeline) lobbyFindLevelRules(ctx context.Context, logger *zap.Logger, session *sessionWS, lobbyParams *LobbySessionParameters, lobbyGroup *LobbyGroup, isLeader bool) {
	selfParams, _ := LoadParams(ctx)
	partyMembers := partyMemberSessionIDs(lobbyGroup, session.id)
	var levelMembers []uuid.UUID
	if isLeader {
		levelMembers = partyMembers
	}
	unsetLevelIfUnloadable(logger, p.nk.sessionRegistry, selfParams, levelMembers, lobbyParams, "find")
	lobbyParams.ExcludeCDNLevels = !partyLoadsCDNLevels(p.nk.sessionRegistry, selfParams, partyMembers)
	if lobbyParams.ExcludeCDNLevels {
		logger.Debug("Find excludes CDN levels: the player or a party member cannot load them",
			zap.String("client_version", selfParams.NevrRuntimeVersionOrEmpty()),
			zap.Int("party_members", len(partyMembers)))
	}
}

// resolveMatchSettingsLevel validates and fills in settings.Level before a server is chosen or a session is
// prepared, so the allocation knows the level and the match never has to refuse it. A Global Developer's
// settings pass as given (the long-standing bypass); everyone else's go through resolveSessionLevel.
func resolveMatchSettingsLevel(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, settings *MatchSettings) error {
	if settings == nil {
		return fmt.Errorf("no match settings")
	}
	isDeveloper, err := isGlobalDeveloperNK(ctx, nk, settings.SpawnedBy)
	if err != nil {
		return fmt.Errorf("failed to check group membership: %w", err)
	}
	if isDeveloper {
		return nil
	}
	level, err := resolveSessionLevel(ctx, logger, customLevelManifest, settings.Mode, settings.Level)
	if err != nil {
		return err
	}
	settings.Level = level
	return nil
}

// isGlobalDeveloperNK reports whether userID is a Global Developer. It needs the database behind nk; with
// none (a module that is not the Go runtime module) the answer is no, which only withholds the bypass.
func isGlobalDeveloperNK(ctx context.Context, nk runtime.NakamaModule, userID string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	rnk, ok := nk.(*RuntimeGoNakamaModule)
	if !ok || rnk == nil || rnk.db == nil {
		return false, nil
	}
	return CheckSystemGroupMembership(ctx, rnk.db, userID, GroupGlobalDevelopers)
}
