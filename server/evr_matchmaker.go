package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/samber/lo"
	"go.uber.org/atomic"
)

const (
	MaximumRankDelta  = 0.10
	RTTPropertyPrefix = "rtt_"
)

// EncodeEndpointID creates a short, obfuscated identifier from an IP address
// This is used to avoid exposing raw IP addresses in matchmaking ticket properties
func EncodeEndpointID(ip string) string {
	hash := sha256.Sum256([]byte(ip))
	// Use base32 encoding (alphanumeric, case-insensitive) and take first 8 chars
	encoded := base32.StdEncoding.EncodeToString(hash[:])
	return strings.ToLower(encoded[:8])
}

// isNilPresence returns true for a nil interface value or an interface
// holding a typed-nil pointer/map/chan/slice/func. The latter case is the
// common "gotcha" — `var p *MatchmakerPresence = nil; var rp runtime.Presence = p`
// makes `rp != nil` but any method call on rp panics.
func isNilPresence(p runtime.Presence) bool {
	if p == nil {
		return true
	}
	v := reflect.ValueOf(p)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Chan, reflect.Func, reflect.Map, reflect.Slice:
		return v.IsNil()
	}
	return false
}

type SkillBasedMatchmaker struct {
	latestCandidates *atomic.Value // [][]runtime.MatchmakerEntry
	latestMatches    *atomic.Value // [][]runtime.MatchmakerEntry

	// Timing tracking for backfill coordination
	lastProcessStart *atomic.Int64 // Unix nanoseconds when matchmaker started processing
	lastProcessEnd   *atomic.Int64 // Unix nanoseconds when matchmaker finished processing
	isProcessing     *atomic.Bool  // Whether matchmaker is currently processing
	// Reservation state (persists across cycles, in-memory only)
	reservationMu   sync.Mutex
	starvingTickets map[string]*StarvingTicket // ticket ID -> state
}

type StarvingTicket struct {
	Ticket         string
	GroupID        string    // Guild the ticket queued in; scopes pruning to that guild's pass
	FirstStarvedAt time.Time // When this ticket first became starving
}

func (s *SkillBasedMatchmaker) StoreLatestResult(candidates, madeMatches [][]runtime.MatchmakerEntry) {

	s.latestCandidates.Store(candidates)
	s.latestMatches.Store(madeMatches)

}

func (s *SkillBasedMatchmaker) GetLatestResult() (candidates, madeMatches [][]runtime.MatchmakerEntry) {
	var ok bool
	candidates, ok = s.latestCandidates.Load().([][]runtime.MatchmakerEntry)
	if !ok {
		return
	}
	madeMatches, ok = s.latestMatches.Load().([][]runtime.MatchmakerEntry)
	if !ok {
		return candidates, nil
	}
	return
}

// IsProcessing returns whether the matchmaker is currently processing
func (s *SkillBasedMatchmaker) IsProcessing() bool {
	return s.isProcessing.Load()
}

// GetLastProcessEnd returns the time when the matchmaker last finished processing
func (s *SkillBasedMatchmaker) GetLastProcessEnd() time.Time {
	nanos := s.lastProcessEnd.Load()
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

// GetLastProcessStart returns the time when the matchmaker last started processing
func (s *SkillBasedMatchmaker) GetLastProcessStart() time.Time {
	nanos := s.lastProcessStart.Load()
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

// TimeSinceLastProcess returns the duration since the matchmaker last completed processing
func (s *SkillBasedMatchmaker) TimeSinceLastProcess() time.Duration {
	lastEnd := s.GetLastProcessEnd()
	if lastEnd.IsZero() {
		return time.Duration(0)
	}
	return time.Since(lastEnd)
}

// markProcessStart records the start of matchmaker processing
func (s *SkillBasedMatchmaker) markProcessStart() {
	s.lastProcessStart.Store(time.Now().UnixNano())
	s.isProcessing.Store(true)
}

// markProcessEnd records the end of matchmaker processing
func (s *SkillBasedMatchmaker) markProcessEnd() {
	s.lastProcessEnd.Store(time.Now().UnixNano())
	s.isProcessing.Store(false)
}

func NewSkillBasedMatchmaker() *SkillBasedMatchmaker {
	sbmm := SkillBasedMatchmaker{
		latestCandidates: &atomic.Value{},
		latestMatches:    &atomic.Value{},
		lastProcessStart: atomic.NewInt64(0),
		lastProcessEnd:   atomic.NewInt64(0),
		isProcessing:     atomic.NewBool(false),
		starvingTickets:  make(map[string]*StarvingTicket),
	}

	sbmm.latestCandidates.Store([][]runtime.MatchmakerEntry{})
	sbmm.latestMatches.Store([][]runtime.MatchmakerEntry{})
	return &sbmm
}

// Function to be used as a matchmaker processor in Nakama (RegisterMatchmakerProcessor)
//
// Guild isolation: the upstream matchmaker partitions the hits of every ticket's
// query by game_mode only (matchmaker_process.go), so one call can carry the
// tickets of several guilds. Each ticket's query is scoped to its own guild, but
// that scoping is not trusted here: the batch is partitioned by group_id and each
// guild is matched on its own, so no match can span two guilds.
func (m *SkillBasedMatchmaker) EvrMatchmakerFn(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, entries []runtime.MatchmakerEntry) [][]runtime.MatchmakerEntry {
	// Mark processing start for backfill coordination
	m.markProcessStart()
	defer m.markProcessEnd()

	if len(entries) == 0 {
		logger.Debug("No candidates found. Matchmaker cannot run.")
		return nil
	}

	// Entries with no usable group_id are not dropped here: they land in the
	// "" partition, where matchGuildEntries logs and refuses them exactly as it
	// did when such an entry led the batch.
	var groupOrder []string
	byGroup := make(map[string][]runtime.MatchmakerEntry)
	for _, e := range entries {
		groupID := ""
		if e != nil && !isNilPresence(e.GetPresence()) && e.GetProperties() != nil {
			groupID, _ = e.GetProperties()["group_id"].(string)
		}
		if _, ok := byGroup[groupID]; !ok {
			groupOrder = append(groupOrder, groupID)
		}
		byGroup[groupID] = append(byGroup[groupID], e)
	}

	var matches [][]runtime.MatchmakerEntry
	for _, groupID := range groupOrder {
		matches = append(matches, m.matchGuildEntries(ctx, logger, db, nk, byGroup[groupID])...)
	}
	return matches
}

// matchGuildEntries runs the matchmaker over entries that all belong to one
// guild. EvrMatchmakerFn is the only caller and guarantees that.
func (m *SkillBasedMatchmaker) matchGuildEntries(ctx context.Context, logger runtime.Logger, db *sql.DB, nk runtime.NakamaModule, entries []runtime.MatchmakerEntry) [][]runtime.MatchmakerEntry {

	// Filter out malformed entries (nil entry, nil/typed-nil presence, missing
	// properties). Downstream code in processPotentialMatches, reservations,
	// and snapshotting assumes every entry has a non-nil presence and a
	// non-nil properties map; a single malformed entry can panic the
	// matchmaker goroutine and stall the whole queue for the duration of the
	// nakama match cycle.
	filtered := entries[:0]
	droppedMalformed := 0
	for _, e := range entries {
		if e == nil || isNilPresence(e.GetPresence()) || e.GetProperties() == nil {
			droppedMalformed++
			continue
		}
		filtered = append(filtered, e)
	}
	if droppedMalformed > 0 {
		logger.WithField("dropped", droppedMalformed).Warn("Dropped malformed matchmaker entries")
	}
	entries = filtered
	if len(entries) == 0 {
		logger.Debug("No valid candidates found after filtering. Matchmaker cannot run.")
		return nil
	}

	startTime := time.Now()
	defer func() {
		if nk == nil {
			return
		}
		nk.MetricsTimerRecord("matchmaker_process_duration", nil, time.Since(startTime))
		nk.MetricsTimerRecord("matchmaker_per_candidate_duration", nil, time.Since(startTime)/time.Duration(len(entries)))
	}()

	groupID, ok := entries[0].GetProperties()["group_id"].(string)
	if !ok || groupID == "" {
		logger.Error("Group ID not found in entry properties.")
		return nil
	}

	modestr, ok := entries[0].GetProperties()["game_mode"].(string)
	if !ok || modestr == "" {
		logger.Error("Mode not found in entry properties. Matchmaker cannot run.")
		return nil
	}

	var (
		candidates   [][]runtime.MatchmakerEntry
		matches      [][]runtime.MatchmakerEntry
		filterCounts map[string]int
		predictions  []PredictedMatch
	)

	var combatDecisions []combatSortDecision
	candidates, matches, filterCounts, predictions, combatDecisions = m.processPotentialMatchesWith(ctx, nk, logger, entries)

	// For combat mode, prefer backfilling into existing open matches over
	// creating new ones. Only build a new match when no open combat matches
	// exist — otherwise leave the tickets in the queue for the periodic
	// backfill system, which handles pair-wise joining and team balance.
	if modestr == evr.ModeCombatPublic.String() && len(matches) > 0 && nk != nil {
		query := fmt.Sprintf("+label.open:T +label.mode:%s +label.group_id:%s",
			evr.ModeCombatPublic.String(),
			Query.QuoteStringValue(groupID))
		openMatches, err := ListMatchStates(ctx, nk, query, 0)
		if err != nil {
			logger.WithField("error", err.Error()).Warn("Failed to check for open combat matches")
		} else if combatHasOpenSlots(openMatches) {
			logger.WithFields(map[string]any{
				"open_matches":        len(openMatches),
				"skipped_new":         len(matches),
				"queued_for_backfill": len(entries),
			}).Info("Combat: skipping new match creation, open matches available for backfill")
			matches = nil
		}
	}

	// Log the combat sorts and record the history of the matches that stand (the
	// backfill-first path above may have dropped them).
	finishCombatSorts(ctx, nk, logger, combatDecisions, matches)

	// Extract all players from the candidates
	playerSet := make(map[string]struct{}, 0)
	ticketSet := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		ticketSet[e.GetTicket()] = struct{}{}
		playerSet[e.GetPresence().GetUserId()] = struct{}{}
	}

	// Extract all players from the matches
	matchedPlayerSet := make(map[string]struct{}, 0)
	for _, c := range matches {
		for _, e := range c {
			matchedPlayerSet[e.GetPresence().GetUserId()] = struct{}{}
		}
	}

	matchedPlayers := lo.Keys(matchedPlayerSet)

	// Create a list of excluded players
	unmatchedPlayers := lo.FilterMap(lo.Keys(playerSet), func(p string, _ int) (string, bool) {
		_, ok := matchedPlayerSet[p]
		return p, !ok
	})

	if nk != nil {
		nk.MetricsCounterAdd("matchmaker_candidate_count", nil, int64(len(candidates)))
		nk.MetricsCounterAdd("matchmaker_match_count", nil, int64(len(matches)))
		nk.MetricsCounterAdd("matchmaker_ticket_count", nil, int64(len(ticketSet)))
		nk.MetricsCounterAdd("matchmaker_unmatched_player_count", nil, int64(len(unmatchedPlayers)))
		nk.MetricsCounterAdd("matchmaker_matched_player_count", nil, int64(len(matchedPlayers)))
	}

	// Track unmatched party tickets (tickets with >1 player that failed to match).
	// This helps diagnose party splitting issues and slot constraint failures.
	unmatchedPartyTickets := make(map[string]int) // ticket -> party size
	for _, entry := range entries {
		ticket := entry.GetTicket()
		unmatchedPartyTickets[ticket]++
	}
	// Remove matched tickets
	for _, c := range matches {
		for _, e := range c {
			delete(unmatchedPartyTickets, e.GetTicket())
		}
	}
	// Filter to only party tickets (size > 1) and log them
	for ticket, size := range unmatchedPartyTickets {
		if size <= 1 {
			delete(unmatchedPartyTickets, ticket)
		}
	}
	if nk != nil && len(unmatchedPartyTickets) > 0 {
		for _, size := range unmatchedPartyTickets {
			nk.MetricsCounterAdd("matchmaker_unmatched_party_tickets", map[string]string{
				"party_size": fmt.Sprintf("%d", size),
			}, 1)
		}
	}

	// Calculate wait time statistics for logging
	now := time.Now().UTC().Unix()
	var maxWaitTime, totalWaitTime float64
	var highSkillWaiters []map[string]any
	waitTimeCount := 0

	for _, entry := range entries {
		if entry == nil {
			continue
		}
		props := entry.GetProperties()
		timestamp, ok := props["timestamp"].(float64)
		if !ok || timestamp <= 0 {
			continue
		}
		waitTime := float64(now) - timestamp
		totalWaitTime += waitTime
		waitTimeCount++
		if waitTime > maxWaitTime {
			maxWaitTime = waitTime
		}

		mu, hasMu := props["rating_mu"].(float64)
		_, matched := matchedPlayerSet[entry.GetPresence().GetUserId()]
		if hasMu && mu >= 25.0 && waitTime > 120 {
			highSkillWaiters = append(highSkillWaiters, map[string]any{
				"user_id":        entry.GetPresence().GetUserId(),
				"username":       entry.GetPresence().GetUsername(),
				"rating_mu":      mu,
				"wait_time_secs": waitTime,
				"ticket":         entry.GetTicket(),
				"matched":        matched,
			})
		}
	}

	avgWaitTime := float64(0)
	if waitTimeCount > 0 {
		avgWaitTime = totalWaitTime / float64(waitTimeCount)
	}

	logFields := map[string]any{
		"mode":                 modestr,
		"num_player_total":     len(playerSet),
		"num_tickets":          len(ticketSet),
		"num_players_matched":  len(matchedPlayers),
		"num_entries":          len(entries),
		"num_match_candidates": len(candidates),
		"num_matches_made":     len(matches),
		"filter_counts":        filterCounts,
		"matched_players":      matchedPlayerSet,
		"unmatched_players":    unmatchedPlayers,
		"duration":             time.Since(startTime),
		"max_wait_time_secs":   maxWaitTime,
		"avg_wait_time_secs":   avgWaitTime,
	}

	if fc, ok := filterCounts["starving_tickets"]; ok && fc > 0 {
		logFields["starving_tickets"] = fc
		logFields["reserved_players"] = filterCounts["reserved_players"]
	}

	if len(highSkillWaiters) > 0 {
		logFields["high_skill_waiters"] = highSkillWaiters
	}

	// Log per-division queue sizes for monitoring.
	divisionSizes := make(map[string]int)
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		div, _ := entry.GetProperties()["division"].(string)
		if div == "" {
			div = "unassigned"
		}
		divisionSizes[div]++
	}
	if len(divisionSizes) > 0 {
		logFields["division_queue_sizes"] = divisionSizes

		// Log divisions with waiting players that could not form a match.
		// Normalize division keys the same way as divisionSizes (empty -> "unassigned").
		matchedDivisions := make(map[string]bool)
		for _, match := range matches {
			for _, entry := range match {
				if entry == nil {
					continue
				}
				d, _ := entry.GetProperties()["division"].(string)
				if d == "" {
					d = "unassigned"
				}
				matchedDivisions[d] = true
			}
		}
		for div, size := range divisionSizes {
			if !matchedDivisions[div] && size > 0 {
				logger.WithFields(map[string]any{
					"division":   div,
					"queue_size": size,
				}).Info("Division has waiting players but no match formed")
			}
		}
	}

	logger.WithFields(logFields).Info("Skill-based matchmaker completed.")

	if candidates != nil && matches != nil && len(candidates) > 0 {
		m.StoreLatestResult(candidates, matches)
	}

	// Capture matchmaker state if enabled
	if settings := ServiceSettings(); settings != nil && settings.Matchmaking.EnableMatchmakerStateCapture {
		state := m.CaptureMatchmakerState(ctx, modestr, groupID, candidates, matches, filterCounts, time.Since(startTime), predictions)
		captureDir := settings.Matchmaking.MatchmakerStateCaptureDir
		if captureDir == "" {
			captureDir = "/tmp/matchmaker_replay"
		}
		if filepath, err := SaveMatchmakerState(state, captureDir); err != nil {
			logger.WithField("error", err).Error("Failed to save matchmaker state")
		} else {
			logger.WithField("filepath", filepath).Debug("Matchmaker state saved")
		}
	}

	return matches
}

// combatHasOpenSlots returns true if any of the listed matches are open and
// have at least one available player slot. Used by the combat backfill-first
// path to decide whether new match creation should be deferred.
func combatHasOpenSlots(matches []*MatchLabelMeta) bool {
	for _, m := range matches {
		if m.State != nil && m.State.Open && m.State.OpenPlayerSlots() > 0 {
			return true
		}
	}
	return false
}
