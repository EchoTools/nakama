package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"strings"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/intinig/go-openskill/rating"
	"github.com/intinig/go-openskill/types"
)

const MatchHistoryStorageCollection = "MatchHistory"

type slotReservation struct {
	Presence *EvrMatchPresence
	Expiry   time.Time
}

type reconnectReservation struct {
	Presence *EvrMatchPresence
	Expiry   time.Time
	UserID   string
	// ID correlates the three events of a crash-and-return across a session ID
	// change: the reservation being created, the player reconnecting, and any
	// rejection they hit on the way back in. The session ID changes across a
	// crash and the user ID does not, so before this the only join key was
	// uid + mid + a time window. See #585.
	ID           string
	DeferPenalty bool // Whether early quit penalty should be applied on expiry
}

type MatchLabel struct {
	ID               MatchID      `json:"id"`                   // The Session Id used by EVR (the same as match id)
	Open             bool         `json:"open"`                 // Whether the lobby is open to new players (Matching Only)
	LockedAt         *time.Time   `json:"locked_at,omitempty"`  // The time the match was locked.
	LobbyType        LobbyType    `json:"lobby_type"`           // The type of lobby (Public, Private, Unassigned) (EVR)
	Mode             evr.Symbol   `json:"mode,omitempty"`       // The mode of the lobby (Arena, Combat, Social, etc.) (EVR)
	Level            evr.Symbol   `json:"level,omitempty"`      // The level to play on (EVR).
	Size             int          `json:"size"`                 // The number of actual players (including spectators) in the match.
	PlayerCount      int          `json:"player_count"`         // The number of participants (not including spectators) in the match.
	ReservationCount int          `json:"reservation_count"`    // The number of reserved slots (party + reconnect, not yet connected).
	Players          []PlayerInfo `json:"players,omitempty"`    // The displayNames of the players (by team name) in the match.
	RatingMu         float64      `json:"rating_mu"`            // The average rating mu of the players in the match.
	GameState        *GameState   `json:"game_state,omitempty"` // The game state for the match.
	GameStatus       GameStatus   `json:"game_status"`          // The current phase of the match.

	TeamSize         int      `json:"team_size,omitempty"`    // The size of each team in arena/combat (4 for public arena, 5 for public combat)
	MaxSize          int      `json:"limit,omitempty"`        // The total lobby size limit (players + specs)
	PlayerLimit      int      `json:"player_limit,omitempty"` // The number of players in the match (not including spectators).
	RequiredFeatures []string `json:"features,omitempty"`     // The required features for the match.

	GroupID         *uuid.UUID                `json:"group_id,omitempty"`         // The channel id of the broadcaster. (EVR)
	SpawnedBy       string                    `json:"spawned_by,omitempty"`       // The userId of the player that spawned this match.
	Owner           uuid.UUID                 `json:"owner,omitempty"`            // The userId of the match owner (has same permissions as SpawnedBy)
	Classification  SessionClassification     `json:"classification,omitempty"`   // Priority classification for purging logic
	StartTime       time.Time                 `json:"start_time,omitempty"`       // The time the match was, or will be started.
	CreatedAt       time.Time                 `json:"created_at,omitempty"`       // The time the match was created.
	Description     string                    `json:"description,omitempty"`      // The description of the match.
	GameServer      *GameServerPresence       `json:"broadcaster,omitempty"`      // The broadcaster's data
	SessionSettings *evr.LobbySessionSettings `json:"session_settings,omitempty"` // The session settings for the match (EVR).
	TeamAlignments  map[string]int            `json:"team_alignments,omitempty"`  // map[userID]TeamIndex

	server                runtime.Presence                 // The broadcaster's presence
	levelLoaded           bool                             // Whether the server has been sent the start instruction.
	presenceMap           map[string]*EvrMatchPresence     // [sessionId]EvrMatchPresence
	reservationMap        map[string]*slotReservation      // map[sessionID]slotReservation
	reconnectReservations map[string]*reconnectReservation // map[userID]reconnectReservation
	presenceByEvrID       map[evr.EvrId]*EvrMatchPresence  // map[evrID]EvrMatchPresence

	joinTimestamps       map[string]time.Time            // The timestamps of when players joined the match. map[sessionId]time.Time
	joinTimeMilliseconds map[string]int64                // The round clock time of when players joined the match. map[sessionId]time.Time
	participations       map[string]*PlayerParticipation // map[userID]*PlayerParticipation - tracks all players who ever joined
	tickRate             int64                           // The number of ticks per second.
	emptyTicks           int64                           // The number of ticks the match has been empty.
	startAttempts        int64                           // Number of MatchStart attempts made; bounds the start retry loop (MatchStartMaxAttempts).
	lastStartAttemptTick int64                           // MatchLoop tick of the most recent MatchStart attempt; throttles the retry to one per second. Its own field: sharing storage with a timer would let that timer's reset re-open the throttle.
	terminateTick        int64                           // The tick count at which the match will be shut down.
	goals                []*evr.MatchGoal                // The goals scored in the match.
	matchSummarySent     bool                            // Whether the match summary has been sent.
	preLockGameStatus    GameStatus                      // GameStatus before SignalLockSession set RoundClosing; restored by a combat unlock.
}

func (s *MatchLabel) LoadAndDeleteReservation(sessionID string) (*EvrMatchPresence, bool) {
	r, ok := s.reservationMap[sessionID]

	if !ok || r.Expiry.Before(time.Now()) {
		delete(s.reservationMap, sessionID)
		return nil, false
	}

	delete(s.reservationMap, sessionID)
	s.rebuildCache()

	return r.Presence, true
}

// LoadAndDeleteReservationByUserID searches the reservation map for a reservation
// matching the given user ID. This is a fallback for when the session ID has changed
// (e.g., party follower disconnected and reconnected with a new session).
// Expired reservations are cleaned up during the scan.
func (s *MatchLabel) LoadAndDeleteReservationByUserID(userID string) (*EvrMatchPresence, bool) {
	for sessionID, r := range s.reservationMap {
		if r.Presence.GetUserId() != userID {
			continue
		}
		if r.Expiry.Before(time.Now()) {
			delete(s.reservationMap, sessionID)
			continue
		}
		delete(s.reservationMap, sessionID)
		s.rebuildCache()
		return r.Presence, true
	}
	return nil, false
}

// LoadAndDeleteReservationRaw returns the full slotReservation (including its original
// Expiry) and removes it from the map. Returns nil, false if absent or expired.
// Use this when the caller needs to restore the reservation on failure.
func (s *MatchLabel) LoadAndDeleteReservationRaw(sessionID string) (*slotReservation, bool) {
	r, ok := s.reservationMap[sessionID]
	if !ok || r.Expiry.Before(time.Now()) {
		delete(s.reservationMap, sessionID)
		return nil, false
	}
	delete(s.reservationMap, sessionID)
	s.rebuildCache()
	return r, true
}

// LoadAndDeleteReservationByUserIDRaw searches the reservation map for a reservation
// matching the given user ID and returns the full slotReservation. This is the raw
// counterpart of LoadAndDeleteReservationByUserID, preserving the original Expiry so
// the caller can restore the reservation on failure.
func (s *MatchLabel) LoadAndDeleteReservationByUserIDRaw(userID string) (*slotReservation, bool) {
	for sessionID, r := range s.reservationMap {
		if r.Presence.GetUserId() != userID {
			continue
		}
		if r.Expiry.Before(time.Now()) {
			delete(s.reservationMap, sessionID)
			continue
		}
		delete(s.reservationMap, sessionID)
		s.rebuildCache()
		return r, true
	}
	return nil, false
}

// upsertReservationByUserID inserts a slot reservation keyed by its presence's
// session ID, after first removing any existing reservation held by the SAME
// user ID under a (possibly stale) different session ID.
//
// EVR clients receive a NEW nakama session ID on every WebSocket reconnect while
// their user ID (from the auth token) stays stable. Keying create-side dedup on
// session ID alone therefore lets a reconnected member acquire a SECOND
// reservation while their original one is still un-expired -- a phantom seat that
// counts toward capacity (OpenSlots/ReservationCount) until it expires. This
// makes the CREATE side symmetric with the already-UserID-aware consume path
// (LoadAndDeleteReservationByUserIDRaw): a member always ends with exactly one
// reservation.
//
// Removal and insertion happen in the same call, so a re-seed/restore of the
// same member can never net to zero reservations. Callers are expected to
// rebuildCache() afterward (as the create paths already do) so the derived
// capacity counters reflect the change.
// hasReservationFor reports whether this member already holds a slot
// reservation, under any session ID.
//
// It exists to tell a REFRESH from a new booking. upsertReservationByUserID
// deletes any existing reservation for the user before inserting, so refreshing
// one is slot-neutral -- and a capacity check that cannot see the difference
// refuses to extend the expiry of a member who is already holding a seat.
//
// The match falls back to the session ID when the user ID is nil, exactly as
// upsertReservationByUserID does: a nil user ID is not a stable identity, so
// those reservations are keyed on session instead. Matching only on user ID
// would treat a nil-ID member's refresh as a new booking and skip it in a full
// lobby -- the very case this exists to prevent.
func (s *MatchLabel) hasReservationFor(presence *EvrMatchPresence) bool {
	if presence == nil {
		return false
	}
	if presence.UserID != uuid.Nil {
		for _, r := range s.reservationMap {
			if r.Presence.UserID == presence.UserID {
				return true
			}
		}
		return false
	}
	_, ok := s.reservationMap[presence.GetSessionId()]
	return ok
}

func (s *MatchLabel) upsertReservationByUserID(reservation *slotReservation) {
	userID := reservation.Presence.UserID
	// A nil user ID is not a stable identity; key on session ID only in that
	// case so two distinct members that both lack a user ID are never collapsed.
	if userID != uuid.Nil {
		for sid, r := range s.reservationMap {
			if r.Presence.UserID == userID {
				delete(s.reservationMap, sid)
			}
		}
	}
	s.reservationMap[reservation.Presence.GetSessionId()] = reservation
}

func (s *MatchLabel) IsPublic() bool {
	return s.LobbyType == PublicLobby
}

func (s *MatchLabel) IsPrivate() bool {
	return s.LobbyType == PrivateLobby
}

func (s *MatchLabel) IsSocial() bool {
	return s.Mode == evr.ModeSocialPublic || s.Mode == evr.ModeSocialPrivate
}

func (s *MatchLabel) IsArena() bool {
	return s.Mode == evr.ModeArenaPublic || s.Mode == evr.ModeArenaPrivate
}

func (s *MatchLabel) IsCombat() bool {
	return s.Mode == evr.ModeCombatPublic || s.Mode == evr.ModeCombatPrivate
}

func (s *MatchLabel) IsMatch() bool {
	return s.IsArena() || s.IsCombat()
}

func (s *MatchLabel) IsPrivateMatch() bool {
	return s.Mode == evr.ModeArenaPrivate || s.Mode == evr.ModeCombatPrivate || s.Mode == evr.ModeSocialPrivate
}

func (s *MatchLabel) IsPublicMatch() bool {
	return s.Mode == evr.ModeArenaPublic || s.Mode == evr.ModeCombatPublic || s.Mode == evr.ModeSocialPublic
}

func (s *MatchLabel) IsLocked() bool {
	if !s.Open || (s.LockedAt != nil && !s.LockedAt.IsZero()) {
		return true
	}
	return false
}

// privateRowTeam is the team a private arena or combat label row carries: the
// moderator role for a moderator, AnyTeam for everyone else.
func privateRowTeam(roleAlignment int) TeamIndex {
	if roleAlignment == evr.TeamModerator {
		return TeamIndex(evr.TeamModerator)
	}
	return AnyTeam
}

// isNonPlayerRow reports whether the row is a spectator, or a moderator in a mode
// that counts moderators apart from players. A moderator row in a private arena or
// combat label is counted as a player.
func (s *MatchLabel) isNonPlayerRow(p PlayerInfo) bool {
	switch int(p.Team) {
	case evr.TeamSpectator:
		return true
	case evr.TeamModerator:
		return s.Mode != evr.ModeArenaPrivate && s.Mode != evr.ModeCombatPrivate
	}
	return false
}

// GetPlayerCount returns the number of actual players (not spectators, moderators, or reservations).
func (s *MatchLabel) GetPlayerCount() int {
	count := 0
	for _, p := range s.Players {
		if !p.IsReservation && !s.isNonPlayerRow(p) {
			count++
		}
	}
	return count
}

// GetNonPlayerCount returns the number of actual spectators/moderators (not reservations).
func (s *MatchLabel) GetNonPlayerCount() int {
	count := 0
	for _, p := range s.Players {
		if !p.IsReservation && s.isNonPlayerRow(p) {
			count++
		}
	}
	return count
}

func (s *MatchLabel) GetPlayerByEvrID(evrID evr.EvrId) *PlayerInfo {
	for _, p := range s.Players {
		if p.EvrID == evrID {
			return &p
		}
	}
	return nil
}

// hasConnectedSession reports whether sessionID holds a connected presence in
// the match. A reservation (party slot or crash-recovery reconnect) is a held
// seat, not a presence.
func (s *MatchLabel) hasConnectedSession(sessionID string) bool {
	for _, p := range s.Players {
		if p.SessionID == sessionID && !p.IsReservation {
			return true
		}
	}
	return false
}

func (s *MatchLabel) GetPlayerByUserID(userID string) *PlayerInfo {
	for _, p := range s.Players {
		if p.UserID == userID {
			return &p
		}
	}
	return nil
}

// ReservedPlayerCount returns the number of player seats held by a reservation
// (party slot or crash-recovery reconnect) rather than by a connected presence.
// Mirrors GetPlayerCount: spectator and moderator seats are excluded, because
// they are governed by MaxSize-PlayerLimit and not by PlayerLimit.
func (s *MatchLabel) ReservedPlayerCount() int {
	count := 0
	for _, p := range s.Players {
		if p.IsReservation && !s.isNonPlayerRow(p) {
			count++
		}
	}
	return count
}

// OpenPlayerSlots answers "how many more players can this lobby take", so a
// reserved seat is not open: it is committed capacity that OpenSlots() already
// withholds. Counting only connected presences here let the backfill and
// matchmaker selectors advertise a crashed player's held seat as free and route
// a stranger into it (#584).
func (s *MatchLabel) OpenPlayerSlots() int {
	return s.PlayerLimit - s.GetPlayerCount() - s.ReservedPlayerCount()
}

func (s *MatchLabel) OpenNonPlayerSlots() int {
	return int(s.MaxSize) - s.PlayerLimit - s.GetNonPlayerCount()
}

func (s *MatchLabel) OpenSlots() int {
	return int(s.MaxSize) - s.Size - s.ReservationCount
}

// seatCount is the gate's capacity arithmetic for one join, read from the label.
type seatCount struct {
	joinerSeated    bool // entrants[0] is already a connected presence, or nil
	heldReservation bool // entrants[0] holds a reservation (by session id or user id)
	seatedEntrants  int  // entrants[1:] already connected; they need no seat
	open            int  // OpenSlots() plus every seat the gate frees
	need            int  // seats the gate requires: entrants[0] plus unseated entrants[1:]
}

func (c seatCount) fits() bool { return c.joinerSeated || c.open >= c.need }

// hasReservationForSession reports whether the label holds a reservation keyed
// by sessionID, as the gate's reservationMap is.
func (s *MatchLabel) hasReservationForSession(sessionID string) bool {
	for _, p := range s.Players {
		if p.IsReservation && p.SessionID == sessionID {
			return true
		}
	}
	return false
}

// seatedInLabel reports whether sessionID is a connected presence as far as the
// label can tell. A non-reservation row says so directly. Two or more rows for one
// session also say so: rebuildCache (evr_match_label.go:616, :634, :650, :665,
// :680 @ 8d796a21c) sets IsReservation from reservationMap by session id, so a
// seated player who also holds a reservation appears as the presence row AND the
// reservation row, both marked IsReservation. Fail-open by principle: the
// pre-check may only skip what the gate would refuse, so an ambiguous label
// answers "seated" (fits) rather than "needs a seat". A wrongly skipped join is
// the party split; a wrongly attempted join is one more gate refusal.
func (s *MatchLabel) seatedInLabel(sessionID string) bool {
	if s.hasConnectedSession(sessionID) {
		return true
	}
	rows := 0
	for _, p := range s.Players {
		if p.SessionID == sessionID {
			rows++
		}
	}
	return rows > 1
}

// staleSameUserSeat reports whether the label shows e's user connected under a
// different session. The gate evicts such a presence before it counts
// (evr_match.go:430-445), freeing a seat. The gate also requires a matching
// EVR-ID, which the label row carries but this does not check: matching on the
// user alone can only over-count seats, the fail-open direction.
func (s *MatchLabel) staleSameUserSeat(e *EvrMatchPresence) bool {
	if e.UserID.IsNil() {
		return false
	}
	uid, sid := e.UserID.String(), e.SessionID.String()
	for _, p := range s.Players {
		if !p.IsReservation && p.UserID == uid && p.SessionID != sid {
			return true
		}
	}
	return false
}

// joinerReservations counts the distinct reservation rows the gate frees for
// entrants[0], capped at 2: its slot reservation, by session id else user id
// (evr_match.go:459-473), and its crash-recovery reconnect reservation, which
// adds one to the available seats (:517-520). The label does not say which row
// is which, so any reservation row for the joiner's session or user counts.
func (s *MatchLabel) joinerReservations(e *EvrMatchPresence) int {
	uid, sid := e.UserID.String(), e.SessionID.String()
	n := 0
	for _, p := range s.Players {
		if p.IsReservation && (p.SessionID == sid || (!e.UserID.IsNil() && p.UserID == uid)) {
			n++
		}
	}
	return min(n, 2)
}

// countSeats mirrors MatchJoinAttempt's capacity steps (evr_match.go), in order:
//
//   - :388 entrants[0] already a connected presence: the gate answers
//     DuplicateJoin, which the caller treats as success. Not a capacity refusal.
//   - :397-412 each of entrants[1:]: a held reservation for its session is
//     deleted (one seat freed), and an entrant already connected is dropped from
//     the list (needs no seat). Both apply independently. A reservation under
//     some other session of the same user is not freed.
//   - :430-445 a presence of the same user under another session is evicted, for
//     entrants[0] and each surviving entrant (one seat freed each; see
//     staleSameUserSeat).
//   - :459-473 and :517-520 entrants[0]'s slot reservation and reconnect
//     reservation each free a seat (see joinerReservations).
//   - :517-521 refused as lobby_full (or reservation_violated) when OpenSlots()
//     plus the freed seats is less than entrants[0] plus the surviving entrants[1:].
//
// Wherever the label cannot tell, the count leans to "fits": the pre-check may
// only skip what the gate would refuse. Nil entrants are skipped; a nil
// entrants[0] fits. Deliberately NOT mirrored: the role gate (evr_match.go:579) is
// a separate gate, kept as the OpenSlotsByRole check at the generic-search site;
// and a different-user duplicate EVR-ID, which the gate refuses as
// duplicate_evrid rather than for capacity.
func (s *MatchLabel) countSeats(entrants ...*EvrMatchPresence) seatCount {
	c := seatCount{open: s.OpenSlots(), need: 1}
	joiner := entrants[0]
	if joiner == nil || s.seatedInLabel(joiner.SessionID.String()) {
		c.joinerSeated = true
		return c
	}
	if n := s.joinerReservations(joiner); n > 0 {
		c.heldReservation = true
		c.open += n
	}
	if s.staleSameUserSeat(joiner) {
		c.open++
	}
	for _, e := range entrants[1:] {
		if e == nil {
			continue
		}
		sid := e.SessionID.String()
		if s.hasReservationForSession(sid) {
			c.open++
		}
		if s.seatedInLabel(sid) {
			c.seatedEntrants++
		} else {
			c.need++
		}
		if s.staleSameUserSeat(e) {
			c.open++
		}
	}
	return c
}

// CanSeatEntrants reports whether the join gate (MatchJoinAttempt) would not
// refuse these entrants for capacity. See countSeats for exactly what is and is
// not mirrored. Party joins pre-check with this so a lobby the gate would refuse
// as lobby_full is never sent a join.
func (s *MatchLabel) CanSeatEntrants(entrants ...*EvrMatchPresence) bool {
	if len(entrants) == 0 {
		return true
	}
	return s.countSeats(entrants...).fits()
}

func (s *MatchLabel) OpenSlotsByRole(role int) (int, error) {
	if evr.RolesByMode[s.Mode] == nil {
		return 0, fmt.Errorf("mode %s is not a valid mode", s.Mode)
	}

	return s.roleLimit(role) - s.RoleCount(role) - s.RoleReservationCount(role), nil
}

func (s *MatchLabel) String() string {
	return s.GetLabelIndented()
}

func (s *MatchLabel) roleLimit(role int) int {

	switch s.Mode {

	case evr.ModeArenaPublic, evr.ModeCombatPublic:

		switch role {
		case evr.TeamBlue, evr.TeamOrange:

			return s.TeamSize

		case evr.TeamSpectator, evr.TeamModerator:

			return s.MaxSize - s.PlayerLimit
		}

	default:
		return s.PlayerLimit
	}

	return 0
}

// rowRole is the role a row is counted under by RoleCount and RoleReservationCount.
// A moderator row in a private arena or combat label is counted as AnyTeam.
func (s *MatchLabel) rowRole(p PlayerInfo) TeamIndex {
	if int(p.Team) == evr.TeamModerator && (s.Mode == evr.ModeArenaPrivate || s.Mode == evr.ModeCombatPrivate) {
		return AnyTeam
	}
	return p.Team
}

// RoleCount returns the number of actual players (not reservations) in the given role.
func (s *MatchLabel) RoleCount(role int) int {
	count := 0
	for _, p := range s.Players {
		if s.rowRole(p) == TeamIndex(role) && !p.IsReservation {
			count++
		}
	}
	return count
}

// RoleReservationCount returns the number of seats in the given role that are
// held by a reservation rather than a connected presence.
//
// The whole-lobby gate counts reservations (OpenSlots subtracts
// ReservationCount) but the per-role gate did not, and in public arena/combat
// MaxSize (16) exceeds PlayerLimit (8) by the spectator headroom — so the
// whole-lobby gate is never binding there and the per-role gate is the only
// one that decides. A reconnect reservation that the per-role gate cannot see
// therefore protects nothing. See #584.
func (s *MatchLabel) RoleReservationCount(role int) int {
	count := 0
	for _, p := range s.Players {
		if s.rowRole(p) == TeamIndex(role) && p.IsReservation {
			count++
		}
	}
	return count
}

// CommittedRoleCount is RoleCount plus the seats reserved in that role — the
// count a capacity or team-balance decision must use, so that balancing never
// steers a joiner onto a role the gate will then refuse.
func (s *MatchLabel) CommittedRoleCount(role int) int {
	return s.RoleCount(role) + s.RoleReservationCount(role)
}

func (s *MatchLabel) Started() bool {
	return !s.StartTime.IsZero() && time.Now().After(s.StartTime)
}

func (s *MatchLabel) GetLabel() string {
	labelJson, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return string(labelJson)
}

func (s *MatchLabel) GetLabelIndented() string {
	labelJson, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return ""
	}
	return string(labelJson)
}

func (s *MatchLabel) GetGroupID() uuid.UUID {
	if s.GroupID == nil {
		return uuid.Nil
	}
	return *s.GroupID
}

func (s *MatchLabel) GetEndpoint() evr.Endpoint {
	if s.GameServer == nil {
		return evr.Endpoint{}
	}
	return s.GameServer.Endpoint
}

func (s *MatchLabel) GetEntrantConnectMessage(role int, disableEncryption bool, disableMAC bool) *evr.LobbySessionSuccessv5 {
	return evr.NewLobbySessionSuccessv5(s.Mode, s.ID.UUID, s.GetGroupID(), s.GetEndpoint(), int16(role), disableEncryption, disableMAC).Version5()
}

func (s *MatchLabel) MetricsTags() map[string]string {

	operatorUsername := ""
	if s.server != nil {
		operatorUsername = strings.TrimPrefix(s.server.GetUsername(), "broadcaster:")
	}

	operatorID := ""
	if s.GameServer != nil {
		operatorID = s.GameServer.OperatorID.String()
	}

	tags := map[string]string{
		"mode":              s.Mode.String(),
		"level":             s.Level.String(),
		"type":              s.LobbyType.String(),
		"group_id":          s.GetGroupID().String(),
		"operator_id":       operatorID,
		"operator_username": operatorUsername,
	}

	return tags
}

func (l *MatchLabel) publicGameServer() *GameServerPresence {
	if l.GameServer == nil {
		return nil
	}
	return &GameServerPresence{
		OperatorID:    l.GameServer.OperatorID,
		GroupIDs:      l.GameServer.GroupIDs,
		VersionLock:   l.GameServer.VersionLock,
		DefaultRegion: l.GameServer.DefaultRegion,
		Tags:          l.GameServer.Tags,
		Features:      l.GameServer.Features,
		Region:        l.GameServer.Region,
		CountryCode:   l.GameServer.CountryCode,
	}
}

func (s *MatchLabel) ratingMu() float64 {
	mus := make([]float64, 0, len(s.Players))
	for _, p := range s.Players {
		if p.RatingMu == 0 || !p.IsCompetitor() {
			continue
		}
		mus = append(mus, p.RatingMu)
	}
	if len(mus) == 0 {
		return 0.0
	}
	var sum float64
	for _, v := range mus {
		sum += v
	}
	return sum / float64(len(mus))

}

// rebuildCache is called after the presences map is updated.
func (s *MatchLabel) rebuildCache() {
	presences := make([]*EvrMatchPresence, 0, len(s.presenceMap))
	for _, p := range s.presenceMap {
		presences = append(presences, p)
	}

	// presenceByEvrID is a derived lookup over presenceMap; rebuild it here so it
	// stays consistent with presenceMap and is always non-nil after rebuildCache
	// (matching the other caches), regardless of how the MatchLabel was constructed.
	s.presenceByEvrID = make(map[evr.EvrId]*EvrMatchPresence, len(s.presenceMap))
	for _, p := range s.presenceMap {
		s.presenceByEvrID[p.EvrID] = p
	}

	// joinTimestamps accumulates real join times, so it is preserved rather than
	// rebuilt; ensure it is non-nil so later writes (and MatchJoinAttempt) never
	// assign into a nil map when the label was not built via MatchInit.
	if s.joinTimestamps == nil {
		s.joinTimestamps = make(map[string]time.Time)
	}

	// Include the reservations in the cache.
	for id, r := range s.reservationMap {
		if r.Expiry.Before(time.Now()) {
			delete(s.reservationMap, id)
			continue
		}
		// Include the reservation in the cache.
		presences = append(presences, r.Presence)
	}

	// Include reconnect reservations in the cache (holds slot for crashed players).
	reconnectBySessionID := make(map[string]*reconnectReservation, len(s.reconnectReservations))
	for uid, r := range s.reconnectReservations {
		if r.Expiry.Before(time.Now()) {
			delete(s.reconnectReservations, uid)
			continue
		}
		presences = append(presences, r.Presence)
		reconnectBySessionID[r.Presence.SessionID.String()] = r
	}

	// Rebuild the lookup tables.
	// Size reflects actual presences only (not reservations). Reservations are
	// tracked separately in ReservationCount so consumers can distinguish real
	// occupancy from committed capacity.
	s.Size = len(s.presenceMap)
	s.ReservationCount = len(presences) - len(s.presenceMap)
	s.Players = make([]PlayerInfo, 0, len(presences))
	// PlayerCount reflects only actual presences (not reservations) so that the
	// search index field "player_count" shows real occupancy.
	s.PlayerCount = 0
	for _, p := range s.presenceMap {
		if p.RoleAlignment != evr.TeamSpectator && p.RoleAlignment != evr.TeamModerator {
			s.PlayerCount++
		}
	}
	for _, p := range presences {
		// Players slice still iterates all presences (actual + reserved) for full
		// roster visibility, but PlayerCount is already set above.

		if p.RoleAlignment == evr.TeamSpectator {
			s.Players = append(s.Players, PlayerInfo{
				UserID:      p.UserID.String(),
				Username:    p.Username,
				DisplayName: p.DisplayName,
				EvrID:       p.EvrID,
				Team:        TeamIndex(p.RoleAlignment),
				ClientIP:    p.ClientIP,
				DiscordID:   p.DiscordID,
				SessionID:   p.SessionID.String(),
				JoinTime:    s.joinTimeMilliseconds[p.SessionID.String()],
				GeoHash:     p.GeoHash,
			})
		} else {
			switch s.Mode {
			case evr.ModeArenaPublic:
				s.Players = append(s.Players, PlayerInfo{
					UserID:        p.UserID.String(),
					Username:      p.Username,
					DisplayName:   p.DisplayName,
					EvrID:         p.EvrID,
					Team:          TeamIndex(p.RoleAlignment),
					ClientIP:      p.ClientIP,
					DiscordID:     p.DiscordID,
					PartyID:       p.PartyID.String(),
					RatingMu:      p.Rating.Mu,
					RatingSigma:   p.Rating.Sigma,
					JoinTime:      s.joinTimeMilliseconds[p.SessionID.String()],
					SessionID:     p.SessionID.String(),
					IsReservation: s.reservationMap[p.SessionID.String()] != nil || reconnectBySessionID[p.SessionID.String()] != nil,
					GeoHash:       p.GeoHash,
					PingMillis:    p.PingMillis,
				})
			case evr.ModeCombatPublic, evr.ModeSocialPublic:
				s.Players = append(s.Players, PlayerInfo{
					UserID:        p.UserID.String(),
					Username:      p.Username,
					DisplayName:   p.DisplayName,
					EvrID:         p.EvrID,
					Team:          TeamIndex(p.RoleAlignment),
					ClientIP:      p.ClientIP,
					DiscordID:     p.DiscordID,
					PartyID:       p.PartyID.String(),
					JoinTime:      s.joinTimeMilliseconds[p.SessionID.String()],
					RatingMu:      p.Rating.Mu,
					RatingSigma:   p.Rating.Sigma,
					SessionID:     p.SessionID.String(),
					IsReservation: s.reservationMap[p.SessionID.String()] != nil || reconnectBySessionID[p.SessionID.String()] != nil,
					GeoHash:       p.GeoHash,
					PingMillis:    p.PingMillis,
				})

			case evr.ModeArenaPrivate, evr.ModeCombatPrivate:
				s.Players = append(s.Players, PlayerInfo{
					UserID:        p.UserID.String(),
					Username:      p.Username,
					DisplayName:   p.DisplayName,
					EvrID:         p.EvrID,
					Team:          privateRowTeam(p.RoleAlignment),
					ClientIP:      p.ClientIP,
					DiscordID:     p.DiscordID,
					PartyID:       p.PartyID.String(),
					SessionID:     p.SessionID.String(),
					IsReservation: s.reservationMap[p.SessionID.String()] != nil || reconnectBySessionID[p.SessionID.String()] != nil,
					GeoHash:       p.GeoHash,
					PingMillis:    p.PingMillis,
				})
			case evr.ModeSocialPrivate:
				s.Players = append(s.Players, PlayerInfo{
					UserID:        p.UserID.String(),
					Username:      p.Username,
					DisplayName:   p.DisplayName,
					EvrID:         p.EvrID,
					Team:          TeamIndex(p.RoleAlignment),
					ClientIP:      p.ClientIP,
					DiscordID:     p.DiscordID,
					PartyID:       p.PartyID.String(),
					SessionID:     p.SessionID.String(),
					IsReservation: s.reservationMap[p.SessionID.String()] != nil || reconnectBySessionID[p.SessionID.String()] != nil,
					GeoHash:       p.GeoHash,
					PingMillis:    p.PingMillis,
				})
			default:
				s.Players = append(s.Players, PlayerInfo{
					UserID:        p.UserID.String(),
					Username:      p.Username,
					DisplayName:   p.DisplayName,
					EvrID:         p.EvrID,
					Team:          TeamIndex(p.RoleAlignment),
					ClientIP:      p.ClientIP,
					DiscordID:     p.DiscordID,
					PartyID:       p.PartyID.String(),
					SessionID:     p.SessionID.String(),
					IsReservation: s.reservationMap[p.SessionID.String()] != nil || reconnectBySessionID[p.SessionID.String()] != nil,
					GeoHash:       p.GeoHash,
					PingMillis:    p.PingMillis,
				})
			}
		}
		if p.MatchmakingAt != nil {
			if s.joinTimestamps == nil {
				s.joinTimestamps = make(map[string]time.Time)
			}
			s.joinTimestamps[p.SessionID.String()] = *p.MatchmakingAt
		}
		switch s.Mode {
		case evr.ModeArenaPublic:
			teamRatings := make([]types.Team, 2)

			teams := make(map[TeamIndex]RatedTeam, 2)
			for _, p := range s.Players {
				if p.Team != BlueTeam && p.Team != OrangeTeam {
					continue
				}
				teams[p.Team] = append(teams[p.Team], p.Rating())
				teamRatings[p.Team] = append(teamRatings[p.Team], p.Rating())
			}

			winPredictions := rating.PredictWin(teamRatings, nil)
			meta := make(map[TeamIndex]TeamMetadata, 2)
			for _, t := range [...]TeamIndex{BlueTeam, OrangeTeam} {
				meta[t] = TeamMetadata{
					Strength:   teams[t].Strength(),
					PredictWin: winPredictions[t],
				}
			}

			if s.GameState == nil {
				s.GameState = &GameState{}
			}
			s.GameState.Teams = meta
		}
	}
	// Annotate held seats with their provenance and expiry. Done as a single
	// pass rather than at each of the five per-mode PlayerInfo builders above,
	// so a builder cannot be added later that forgets it.
	for i := range s.Players {
		if !s.Players[i].IsReservation {
			continue
		}
		sid := s.Players[i].SessionID
		if rr, ok := reconnectBySessionID[sid]; ok {
			expiry := rr.Expiry
			s.Players[i].ReservationKind = ReservationKindReconnect
			s.Players[i].ReservationExpiry = &expiry
			s.Players[i].ReservationID = rr.ID
		} else if sr, ok := s.reservationMap[sid]; ok {
			expiry := sr.Expiry
			s.Players[i].ReservationKind = ReservationKindSlot
			s.Players[i].ReservationExpiry = &expiry
		}
	}

	// Sort the players by team, party ID, and join time.
	sort.SliceStable(s.Players, func(i, j int) bool {
		// by team
		if s.Players[i].Team < s.Players[j].Team {
			return true
		}
		if s.Players[i].Team > s.Players[j].Team {
			return false
		}

		// by party ID
		if s.Players[i].PartyID < s.Players[j].PartyID {
			return true
		}
		if s.Players[i].PartyID > s.Players[j].PartyID {
			return false
		}

		// by join time
		return s.Players[i].JoinTime < s.Players[j].JoinTime
	})

	s.RatingMu = s.ratingMu()
}

func (l *MatchLabel) CalculateRatingWeights() map[evr.EvrId]int {
	// Calculate the weight of each player's rating in the match
	byPlayer := make(map[evr.EvrId]int)
	// Seed every player at 0 so the result always represents the full roster,
	// including players who neither scored nor were on the winning team.
	for _, p := range l.Players {
		byPlayer[p.EvrID] = 0
	}
	byTeam := make(map[TeamIndex]int)
	for _, g := range l.goals {
		byPlayer[g.XPID] += g.PointsValue            // Shooter gets the points
		byTeam[TeamIndex(g.TeamID)] += g.PointsValue // Team gets the points
		if !g.PrevPlayerXPID.IsNil() && g.PrevPlayerXPID != g.XPID {
			byPlayer[g.PrevPlayerXPID] += g.PointsValue - 1 // Assist gets the points - 1
		}
	}

	winningTeam := BlueTeam
	if byTeam[BlueTeam] < byTeam[OrangeTeam] {
		winningTeam = OrangeTeam
	}

	for _, p := range l.Players {
		if p.Team == winningTeam {
			byPlayer[p.EvrID] += 4
		}
	}
	return byPlayer
}

// RedactPlayerLocation returns a copy of the label with every field that says
// where a player is removed: each player's ClientIP and the GeoHash derived from
// it. The game server's endpoint, region and coordinates stay: where a server runs
// is not a player's location, and allocators join through the endpoint.
//
// This is the one place player location is stripped. Every surface that returns a
// label to a caller without GroupGlobalPrivateDataAccess must pass it through here
// first. TestRedactPlayerLocation_ClassifiesEveryField fails when PlayerInfo gains
// a field that has not been classified as player location or not, so a new field
// cannot reach a caller by omission.
func (l *MatchLabel) RedactPlayerLocation() *MatchLabel {
	if l == nil {
		return nil
	}
	redacted := *l
	if l.Players != nil {
		redacted.Players = make([]PlayerInfo, len(l.Players))
		for i, p := range l.Players {
			p.ClientIP = ""
			p.GeoHash = ""
			redacted.Players[i] = p
		}
	}
	return &redacted
}

func (l *MatchLabel) PublicView() *MatchLabel {
	// Remove private data
	var gs *GameState
	if l.GameState != nil {
		gs = &GameState{
			BlueScore:   l.GameState.BlueScore,
			OrangeScore: l.GameState.OrangeScore,
			Teams:       l.GameState.Teams,
		}
		if l.GameState.SessionScoreboard != nil {
			gs.SessionScoreboard = l.GameState.SessionScoreboard.LatestAsNewScoreboard()
		}
	}

	v := &MatchLabel{
		LobbyType:        l.LobbyType,
		ID:               l.ID,
		Open:             l.Open,
		LockedAt:         l.LockedAt,
		GameState:        gs,
		StartTime:        l.StartTime,
		CreatedAt:        l.CreatedAt,
		GroupID:          l.GroupID,
		SpawnedBy:        l.SpawnedBy,
		Owner:            l.Owner,
		Classification:   l.Classification,
		Mode:             l.Mode,
		Level:            l.Level,
		RequiredFeatures: l.RequiredFeatures,
		MaxSize:          l.MaxSize,
		Size:             l.Size,
		PlayerCount:      l.PlayerCount,
		ReservationCount: l.ReservationCount,
		PlayerLimit:      l.PlayerLimit,
		TeamSize:         l.TeamSize,
		GameServer:       l.publicGameServer(),
		Players:          make([]PlayerInfo, 0),
		RatingMu:         l.RatingMu,
		GameStatus:       l.GameStatus,
	}
	if l.LobbyType == PrivateLobby || l.LobbyType == UnassignedLobby {
		// Set the last bytes to FF to hide the ID
		for i := 12; i < 16; i++ {
			v.ID.UUID[i] = 0xFF
		}
	} else {
		for i := range l.Players {
			v.Players = append(v.Players, PlayerInfo{
				IsReservation: l.Players[i].IsReservation,
				UserID:        l.Players[i].UserID,
				Username:      l.Players[i].Username,
				DisplayName:   l.Players[i].DisplayName,
				//EvrID:          l.Players[i].EvrID,
				Team:        l.Players[i].Team,
				DiscordID:   l.Players[i].DiscordID,
				PartyID:     l.Players[i].PartyID,
				JoinTime:    l.Players[i].JoinTime,
				RatingMu:    l.Players[i].RatingMu,
				RatingSigma: l.Players[i].RatingSigma,
			})
		}

	}
	return v
}

// MatchLabelFromString parses a MatchLabel from a JSON string
func MatchLabelFromString(labelJSON string) (*MatchLabel, error) {
	label := &MatchLabel{}
	if err := json.Unmarshal([]byte(labelJSON), label); err != nil {
		return nil, fmt.Errorf("failed to unmarshal match label: %w", err)
	}
	return label, nil
}

func StoreMatchLabel(ctx context.Context, nk runtime.NakamaModule, label *MatchLabel) error {
	data, err := json.Marshal(label)
	if err != nil {
		return fmt.Errorf("failed to marshal match label: %w", err)
	}
	if _, err := nk.StorageWrite(ctx, []*runtime.StorageWrite{{
		Collection:      MatchHistoryStorageCollection,
		Key:             label.ID.UUID.String(),
		UserID:          uuid.Nil.String(),
		Value:           string(data),
		PermissionRead:  runtime.STORAGE_PERMISSION_NO_READ,
		PermissionWrite: runtime.STORAGE_PERMISSION_NO_WRITE,
	}}); err != nil {
		return fmt.Errorf("failed to write stored match label: %w", err)
	}
	return nil
}

func LoadStoredMatchLabel(ctx context.Context, nk runtime.NakamaModule, matchID MatchID) (*MatchLabel, error) {
	objs, err := nk.StorageRead(ctx, []*runtime.StorageRead{{
		Collection: MatchHistoryStorageCollection,
		Key:        matchID.UUID.String(),
		UserID:     uuid.Nil.String(),
	}})
	if err != nil {
		return nil, fmt.Errorf("failed to read stored match label: %w", err)
	}
	if len(objs) == 0 {
		return nil, ErrMatchNotFound
	}
	label := &MatchLabel{}
	if err := json.Unmarshal([]byte(objs[0].Value), label); err != nil {
		return nil, fmt.Errorf("failed to unmarshal stored match label: %w", err)
	}
	return label, nil
}

func DeleteStoredMatchLabel(ctx context.Context, nk runtime.NakamaModule, matchID MatchID) error {
	if err := nk.StorageDelete(ctx, []*runtime.StorageDelete{{
		Collection: MatchHistoryStorageCollection,
		Key:        matchID.UUID.String(),
		UserID:     uuid.Nil.String(),
	}}); err != nil {
		return fmt.Errorf("failed to delete stored match label: %w", err)
	}
	return nil
}

func runWithStoredMatchLabelCleanup(ctx context.Context, logger runtime.Logger, nk runtime.NakamaModule, matchID MatchID, fn func() error) error {
	defer func() {
		if err := DeleteStoredMatchLabel(ctx, nk, matchID); err != nil && !errors.Is(err, ErrMatchNotFound) {
			logger.WithField("error", err).Warn("failed to delete stored match label after post-match processing")
		}
	}()

	return fn()
}
