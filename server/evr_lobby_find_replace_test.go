package server

import (
	"context"
	"net"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	uatomic "go.uber.org/atomic"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// A player who queues for one mode and then for another must be matched only
// in the mode they asked for last.
//
// These tests run a find the way lobbySessionRequest and lobbyFind run it for
// a solo player, against the real functions, a real LocalMatchmaker and the
// real EVR processor (SkillBasedMatchmaker.EvrMatchmakerFn). A player's
// placement is read where production reads it: the matched entries the
// matchmaker hands to LobbyBuilder.handleMatchedEntries, which takes the
// match's mode from the ticket and joins every session on it.
//
// Left out, because the suite has no database or game server:
//
//   - NewLobbyParametersFromRequest and lobbyAuthorize (storage reads). Each
//     find is handed its parameters directly.
//   - CheckServerPing. Each player is given a latency history instead.
//   - LobbyBuilder.buildMatch (game server allocation). The tests stop at the
//     entries it would be called with.

const (
	// requeueWatch is how long a test watches a player's tickets after a
	// re-queue. It covers the matchmaking monitor's check and grace period
	// (1s + 1s, evr_lobby_find.go, monitorMatchmakingStream) and two fallback
	// ticks of the matchmaking loop (1s each with requeueEnv's config).
	requeueWatch = 3500 * time.Millisecond
	// requeueStep bounds a single step that should be immediate.
	requeueStep = 5 * time.Second
)

type requeueEnv struct {
	t        *testing.T
	mm       *LocalMatchmaker
	tracker  *mockMatchmakingTracker
	pipeline *EvrPipeline
	groupID  uuid.UUID
	logger   *zap.Logger
	logs     *observer.ObservedLogs

	mu       sync.Mutex
	matched  [][]*MatchmakerEntry // every group handed to the lobby builder
	wake     chan struct{}
	sessions []*sessionWS
	finds    []*requeueFind
}

func newRequeueEnv(t *testing.T) *requeueEnv {
	t.Helper()

	core, logs := observer.New(zapcore.DebugLevel)

	mm, mmCleanup := createLightMatchmaker(t, loggerForTest(t))
	t.Cleanup(mmCleanup)
	var e *requeueEnv
	// Runs before mmCleanup: a find removes its ticket as it exits, and must
	// have done so before the matchmaker's index is closed.
	t.Cleanup(func() { e.stop() })
	wireEvrProcessor(mm, NewRuntimeGoLogger(loggerForTest(t)))
	// The tests run whole matchmaker cycles (Process), which record
	// completion stats; the light matchmaker leaves these unset.
	mm.statsCompletions = NewBuffer(10)
	mm.statsSnapshot = uatomic.NewPointer(&api.MatchmakerStats{})

	tracker := newMockMatchmakingTracker()

	// A one second matchmaker interval makes the matchmaking loop's fallback
	// tick one second, so a find that is still running re-submits its ticket
	// within the watch window.
	pcfg := NewConfig(loggerForTest(t))
	pcfg.Matchmaker.IntervalSec = 1
	pcfg.Matchmaker.MaxIntervals = 5

	const node = "testnode"
	e = &requeueEnv{
		t:       t,
		mm:      mm,
		tracker: tracker,
		groupID: uuid.Must(uuid.NewV4()),
		logger:  zap.New(core),
		logs:    logs,
		wake:    make(chan struct{}, 64),
		pipeline: &EvrPipeline{
			node:   node,
			config: pcfg,
			db:     stubDB(t),
			nk: &RuntimeGoNakamaModule{
				logger:        loggerForTest(t),
				tracker:       tracker,
				streamManager: testStreamManager{},
				metrics:       &testMetrics{},
				node:          node,
			},
		},
	}

	// Production: matchmaker.OnMatchedEntries(lobbyBuilder.handleMatchedEntries).
	mm.OnMatchedEntries(func(groups [][]*MatchmakerEntry) {
		e.mu.Lock()
		e.matched = append(e.matched, groups...)
		e.mu.Unlock()
		select {
		case e.wake <- struct{}{}:
		default:
		}
	})

	return e
}

// stop closes every session and waits for the finds running on them to exit.
func (e *requeueEnv) stop() {
	e.mu.Lock()
	sessions, finds := e.sessions, e.finds
	e.mu.Unlock()
	for _, s := range sessions {
		s.ctxCancelFn()
	}
	for _, f := range finds {
		select {
		case <-f.done:
		case <-time.After(requeueStep):
			e.t.Errorf("a %s find did not exit after its session closed", f.mode.String())
		}
	}
}

// player is a solo client session with no party.
func (e *requeueEnv) player(name string) *sessionWS {
	e.t.Helper()
	const node = "testnode"
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(),
		ctxSessionParametersKey{}, uatomic.NewPointer(&SessionParameters{})))
	e.t.Cleanup(cancel)
	s := &sessionWS{}
	s.id = uuid.Must(uuid.NewV4())
	s.userID = uuid.Must(uuid.NewV4())
	s.username = uatomic.NewString(name)
	s.ctx = ctx
	s.ctxCancelFn = cancel
	s.logger = loggerForTest(e.t)
	s.format = SessionFormatProtobuf
	s.outgoingCh = make(chan []byte, 16)
	s.matchmaker = e.mm
	s.tracker = e.tracker
	s.pipeline = &Pipeline{node: node, tracker: e.tracker, router: &DummyMessageRouter{}}
	e.mu.Lock()
	e.sessions = append(e.sessions, s)
	e.mu.Unlock()
	return s
}

// requeueFind is one find request in flight.
type requeueFind struct {
	mode evr.Symbol
	done chan struct{}
	err  error
}

func (f *requeueFind) running() bool {
	select {
	case <-f.done:
		return false
	default:
		return true
	}
}

// params are a solo player's parameters for one find in mode, with the
// production timeouts and a latency history every player shares a server in.
func (e *requeueEnv) params(s *sessionWS, mode evr.Symbol) *LobbySessionParameters {
	lobbyParams := makeMatchmakeTestLobbyParams(s.userID, e.groupID, mode, 1)
	lobbyParams.MatchmakingTimeout = 6 * time.Minute // production default
	lobbyParams.FailsafeTimeout = 5 * time.Minute    // production default; only full matches form
	lobbyParams.MaxServerRTT = 180
	lh := NewLatencyHistory()
	lh.Add(net.ParseIP("203.0.113.10"), 40, 25, time.Now().Add(-time.Hour))
	lobbyParams.latencyHistory.Store(lh)
	return lobbyParams
}

// find is the client sending a LobbyFindSessionRequest for mode, as a solo
// player. It returns once the request's goroutine is started, as
// lobbySessionRequest does.
func (e *requeueEnv) find(s *sessionWS, mode evr.Symbol) *requeueFind {
	e.t.Helper()

	// NewLobbyParametersFromRequest: every request gets its own parameters.
	lobbyParams := e.params(s, mode)

	f := &requeueFind{mode: mode, done: make(chan struct{})}
	e.mu.Lock()
	e.finds = append(e.finds, f)
	e.mu.Unlock()

	// lobbySessionRequest: the request is registered as it arrives, then runs
	// in its own goroutine under a context of its own.
	ctx, done := e.pipeline.beginLobbySessionRequest(s.Context(), s, &evr.LobbyFindSessionRequest{})

	go func() {
		defer close(f.done)
		defer done()

		// lobbyFind, for a player with no party, from the matchmaking
		// timeout on (evr_lobby_find.go).
		ctx, cancel := context.WithTimeoutCause(ctx, lobbyParams.MatchmakingTimeout, ErrMatchmakingTimeout)
		defer cancel()

		if err := JoinMatchmakingStream(e.logger, s, lobbyParams); err != nil {
			f.err = err
			return
		}

		go e.pipeline.monitorMatchmakingStream(ctx, e.logger, s, lobbyParams, cancel)

		lobbyParams.SetPartySize(1)

		f.err = e.pipeline.lobbyMatchMakeWithFallback(ctx, e.logger, s, lobbyParams, nil)
	}()
	return f
}

// cancel is the client sending LobbyPendingSessionCancel.
func (e *requeueEnv) cancel(s *sessionWS) {
	e.t.Helper()
	if err := e.pipeline.lobbyPendingSessionCancel(s.Context(), e.logger, s, &evr.LobbyPendingSessionCancel{}); err != nil {
		e.t.Fatalf("lobbyPendingSessionCancel: %v", err)
	}
}

// ticketModes returns the game modes of the live tickets that carry the
// session, sorted.
func (e *requeueEnv) ticketModes(s *sessionWS) []string {
	e.mm.Lock()
	defer e.mm.Unlock()
	modes := make([]string, 0, 1)
	for ticket := range e.mm.sessionTickets[s.id.String()] {
		index, ok := e.mm.indexes[ticket]
		if !ok {
			continue
		}
		modes = append(modes, index.StringProperties["game_mode"])
	}
	sort.Strings(modes)
	return modes
}

func (e *requeueEnv) holdsTicket(s *sessionWS, mode evr.Symbol) bool {
	for _, m := range e.ticketModes(s) {
		if m == mode.String() {
			return true
		}
	}
	return false
}

// awaitTicket waits for the session to hold a live ticket in mode.
func (e *requeueEnv) awaitTicket(s *sessionWS, mode evr.Symbol) {
	e.t.Helper()
	deadline := time.Now().Add(requeueStep)
	for !e.holdsTicket(s, mode) {
		if time.Now().After(deadline) {
			e.t.Fatalf("%s never held a live %s ticket; holds %v", s.Username(), mode.String(), e.ticketModes(s))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// watchForTicket watches the session's tickets for d and returns true as soon
// as it holds a live ticket in mode.
func (e *requeueEnv) watchForTicket(s *sessionWS, mode evr.Symbol, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if e.holdsTicket(s, mode) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// queue puts n other solo players in the queue for mode and waits for their
// tickets.
func (e *requeueEnv) queue(prefix string, n int, mode evr.Symbol) []*sessionWS {
	e.t.Helper()
	players := make([]*sessionWS, 0, n)
	for i := range n {
		s := e.player(prefix + string(rune('a'+i)))
		e.find(s, mode)
		players = append(players, s)
	}
	for _, s := range players {
		e.awaitTicket(s, mode)
	}
	return players
}

// placement runs one matchmaker cycle and returns the mode of the match the
// session was placed in by it, or "" when it was not placed. A cycle hands its
// matches to the lobby builder on a goroutine, so "not placed" is read after a
// short wait.
func (e *requeueEnv) placement(s *sessionWS) string {
	e.t.Helper()
	e.mu.Lock()
	from := len(e.matched)
	e.mu.Unlock()

	e.mm.Process()

	deadline := time.After(500 * time.Millisecond)
	for {
		e.mu.Lock()
		for _, group := range e.matched[from:] {
			for _, entry := range group {
				if entry.Presence.SessionId == s.id.String() {
					e.mu.Unlock()
					return entry.StringProperties["game_mode"]
				}
			}
		}
		e.mu.Unlock()
		select {
		case <-e.wake:
		case <-deadline:
			return ""
		}
	}
}

// Control: the harness places a player who queues for arena, and stays in the
// arena queue, into an arena match once eight are queued. Without this, "was
// not placed in arena" below would prove nothing.
func TestRequeue_Control_ArenaQueuePlacesInArena(t *testing.T) {
	e := newRequeueEnv(t)
	p := e.player("player")

	e.find(p, evr.ModeArenaPublic)
	e.awaitTicket(p, evr.ModeArenaPublic)
	e.queue("arena-", 7, evr.ModeArenaPublic)

	if got := e.placement(p); got != evr.ModeArenaPublic.String() {
		t.Fatalf("a player queued for %s with seven others was placed in %q, want %s",
			evr.ModeArenaPublic.String(), got, evr.ModeArenaPublic.String())
	}
}

// requeueCase is a player who queues for arena, then for combat: with or
// without cancelling the arena queue first, and gap after the cancel.
func requeueCase(t *testing.T, sendCancel bool, gap time.Duration) {
	e := newRequeueEnv(t)
	p := e.player("player")

	arenaFind := e.find(p, evr.ModeArenaPublic)
	e.awaitTicket(p, evr.ModeArenaPublic)

	if sendCancel {
		e.cancel(p)
	}
	time.Sleep(gap)
	combatFind := e.find(p, evr.ModeCombatPublic)
	e.awaitTicket(p, evr.ModeCombatPublic)

	// The player asked for combat last. From here on they must never hold an
	// arena ticket again.
	if e.watchForTicket(p, evr.ModeArenaPublic, requeueWatch) {
		t.Errorf("after re-queueing for %s the player holds live tickets for %v; the earlier %s find is still running (%t) "+
			"and re-submitted its ticket. %q logged %d time(s)",
			evr.ModeCombatPublic.String(), e.ticketModes(p), evr.ModeArenaPublic.String(), arenaFind.running(),
			"Player re-queued during grace period, continuing to monitor",
			e.logs.FilterMessage("Player re-queued during grace period, continuing to monitor").Len())
	}

	// The combat find is the player's live request: it must still be running,
	// with a ticket, after the monitor's check and grace period have passed.
	// (The loop holds no ticket for an instant while it replaces one at a
	// fallback tick, hence the wait.)
	if !combatFind.running() {
		t.Fatalf("the %s find ended (err=%v) after the player re-queued; it is the player's live request",
			evr.ModeCombatPublic.String(), combatFind.err)
	}
	e.awaitTicket(p, evr.ModeCombatPublic)

	// Seven others are queued for arena: one short of a match without the
	// player. Whatever tickets the player holds, they must not be placed in it.
	e.queue("arena-", 7, evr.ModeArenaPublic)
	if got := e.placement(p); got == evr.ModeArenaPublic.String() {
		t.Fatalf("the player asked for %s last and was placed in an %s match with the seven queued for %s",
			evr.ModeCombatPublic.String(), got, evr.ModeArenaPublic.String())
	}

	// Seven others queue for combat: the player completes that match.
	e.queue("combat-", 7, evr.ModeCombatPublic)
	if got := e.placement(p); got != evr.ModeCombatPublic.String() {
		t.Fatalf("the player asked for %s last and, with seven others queued for it, was placed in %q",
			evr.ModeCombatPublic.String(), got)
	}

	// The earlier find must have ended without an error to report: nothing is
	// sent to the client for a request it has replaced.
	select {
	case <-arenaFind.done:
		if arenaFind.err != nil {
			t.Errorf("the replaced %s find returned an error, which lobbySessionRequest would send to the client: %v",
				evr.ModeArenaPublic.String(), arenaFind.err)
		}
	default:
		t.Errorf("the %s find is still running after the player re-queued for %s and was placed",
			evr.ModeArenaPublic.String(), evr.ModeCombatPublic.String())
	}
}

// The player cancels the arena queue and queues for combat straight away.
func TestRequeue_CancelArenaThenQueueCombat_PlacedInCombat(t *testing.T) {
	requeueCase(t, true, 0)
}

// The player cancels the arena queue and picks combat a second and a half
// later. That lands in the grace second of the arena find's monitor, which
// has seen the cancel but not yet acted on it: the combat find's presence on
// the matchmaking stream reads to it as "player re-queued".
func TestRequeue_CancelArenaThenQueueCombatDuringMonitorGrace_PlacedInCombat(t *testing.T) {
	requeueCase(t, true, 1500*time.Millisecond)
}

// The client sends the combat find without cancelling the arena one.
func TestRequeue_QueueCombatWhileQueuedForArena_PlacedInCombat(t *testing.T) {
	requeueCase(t, false, 0)
}

// A re-queue in the same mode leaves one live find and one ticket.
func TestRequeue_SameMode_OneFindOneTicket(t *testing.T) {
	e := newRequeueEnv(t)
	p := e.player("player")

	first := e.find(p, evr.ModeArenaPublic)
	e.awaitTicket(p, evr.ModeArenaPublic)
	second := e.find(p, evr.ModeArenaPublic)

	deadline := time.Now().Add(requeueWatch)
	most := 0
	for time.Now().Before(deadline) {
		if n := len(e.ticketModes(p)); n > most {
			most = n
		}
		time.Sleep(10 * time.Millisecond)
	}
	if most > 1 {
		t.Errorf("the player held %d live tickets at once after sending the same find twice, want 1", most)
	}
	if first.running() {
		t.Errorf("the first find is still running after the client sent a second one")
	}
	if !second.running() {
		t.Fatalf("the second find ended (err=%v); it is the player's live request", second.err)
	}
	if got := e.ticketModes(p); len(got) != 1 || got[0] != evr.ModeArenaPublic.String() {
		t.Fatalf("the player holds %v, want one %s ticket", got, evr.ModeArenaPublic.String())
	}
}

// The same for a party: the leader queues the party for arena, then for
// combat. The party must be left with one live ticket, for combat.
func TestRequeue_PartyLeader_QueueCombatWhileQueuedForArena_OneCombatTicket(t *testing.T) {
	f := newMultiMatchParty(t)
	pcfg := NewConfig(loggerForTest(t))
	pcfg.Matchmaker.IntervalSec = 1 // a one second fallback tick, as in requeueEnv
	pcfg.Matchmaker.MaxIntervals = 5
	f.pipeline.config = pcfg

	leader := f.leaderSession
	var finds []*requeueFind
	t.Cleanup(func() {
		// Before the fixture closes the matchmaker's index: a find removes
		// its ticket as it exits.
		leader.ctxCancelFn()
		for _, lf := range finds {
			select {
			case <-lf.done:
			case <-time.After(requeueStep):
				t.Errorf("the leader's %s find did not exit after its session closed", lf.mode.String())
			}
		}
	})

	// The leader's branch of lobbyFind from the matchmaking timeout on, as
	// requeueEnv.find runs the solo one. configureParty is left out: the
	// fixture hands in its result (the party, leader tracked on the stream).
	find := func(mode evr.Symbol) *requeueFind {
		lobbyParams := makeMatchmakeTestLobbyParams(leader.userID, f.leaderParams.GroupID, mode, 2)
		lobbyParams.PartyGroupName = f.leaderParams.PartyGroupName
		lobbyParams.CurrentMatchID = f.leaderParams.CurrentMatchID
		lobbyParams.MatchmakingTimeout = 6 * time.Minute

		lf := &requeueFind{mode: mode, done: make(chan struct{})}
		finds = append(finds, lf)
		ctx, done := f.pipeline.beginLobbySessionRequest(leader.Context(), leader, &evr.LobbyFindSessionRequest{})
		go func() {
			defer close(lf.done)
			defer done()

			ctx, cancel := context.WithTimeoutCause(ctx, lobbyParams.MatchmakingTimeout, ErrMatchmakingTimeout)
			defer cancel()

			if err := JoinMatchmakingStream(f.logger, leader, lobbyParams); err != nil {
				lf.err = err
				return
			}
			go f.pipeline.monitorMatchmakingStream(ctx, f.logger, leader, lobbyParams, cancel)

			lf.err = f.pipeline.lobbyMatchMakeWithFallback(ctx, f.logger, leader, lobbyParams, f.lobbyGroup)
		}()
		return lf
	}

	partyTicketModes := func() []string {
		f.mm.Lock()
		defer f.mm.Unlock()
		modes := make([]string, 0, 1)
		for ticket := range f.mm.partyTickets[f.ph.IDStr] {
			if index, ok := f.mm.indexes[ticket]; ok {
				modes = append(modes, index.StringProperties["game_mode"])
			}
		}
		sort.Strings(modes)
		return modes
	}
	holds := func(mode evr.Symbol) bool {
		for _, m := range partyTicketModes() {
			if m == mode.String() {
				return true
			}
		}
		return false
	}
	await := func(mode evr.Symbol) {
		t.Helper()
		deadline := time.Now().Add(requeueStep)
		for !holds(mode) {
			if time.Now().After(deadline) {
				t.Fatalf("the party never held a live %s ticket; holds %v", mode.String(), partyTicketModes())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	arenaFind := find(evr.ModeArenaPublic)
	await(evr.ModeArenaPublic)
	combatFind := find(evr.ModeCombatPublic)
	await(evr.ModeCombatPublic)

	deadline := time.Now().Add(requeueWatch)
	for time.Now().Before(deadline) {
		if holds(evr.ModeArenaPublic) {
			t.Errorf("after the leader re-queued the party for %s it holds live tickets for %v; the earlier %s find is still running (%t)",
				evr.ModeCombatPublic.String(), partyTicketModes(), evr.ModeArenaPublic.String(), arenaFind.running())
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !combatFind.running() {
		t.Fatalf("the leader's %s find ended (err=%v); it is the party's live request", evr.ModeCombatPublic.String(), combatFind.err)
	}
	await(evr.ModeCombatPublic)
	if arenaFind.running() {
		t.Errorf("the leader's %s find is still running after the leader re-queued for %s",
			evr.ModeArenaPublic.String(), evr.ModeCombatPublic.String())
	} else if arenaFind.err != nil {
		t.Errorf("the replaced %s find returned an error, which lobbySessionRequest would send to the client: %v",
			evr.ModeArenaPublic.String(), arenaFind.err)
	}
}

// A find replaces the find before it on the same session, and nothing else.
func TestBeginLobbySessionRequest_FindReplacesTheFindBeforeIt(t *testing.T) {
	p := &EvrPipeline{}
	session := &sessionWS{id: uuid.Must(uuid.NewV4())}
	other := &sessionWS{id: uuid.Must(uuid.NewV4())}
	find := func(s *sessionWS) (context.Context, func()) {
		return p.beginLobbySessionRequest(context.Background(), s, &evr.LobbyFindSessionRequest{})
	}

	ctx1, done1 := find(session)
	otherCtx, otherDone := find(other)

	// Join and create requests leave a find alone.
	_, joinDone := p.beginLobbySessionRequest(context.Background(), session, &evr.LobbyJoinSessionRequest{})
	_, createDone := p.beginLobbySessionRequest(context.Background(), session, &evr.LobbyCreateSessionRequest{})
	if ctx1.Err() != nil {
		t.Fatalf("a join or create request cancelled the find in flight: %v", context.Cause(ctx1))
	}
	joinDone()
	createDone()
	if ctx1.Err() != nil {
		t.Fatalf("a join or create request ending cancelled the find in flight: %v", context.Cause(ctx1))
	}

	ctx2, done2 := find(session)
	if ctx1.Err() == nil || !lobbyFindReplaced(ctx1) {
		t.Fatalf("the second find did not replace the first: err=%v cause=%v", ctx1.Err(), context.Cause(ctx1))
	}
	// lobbyFind reads it from the timeout context it derives.
	child, cancelChild := context.WithTimeoutCause(ctx1, time.Minute, ErrMatchmakingTimeout)
	defer cancelChild()
	if !lobbyFindReplaced(child) {
		t.Errorf("a context derived from a replaced find's does not read as replaced: cause=%v", context.Cause(child))
	}
	if ctx2.Err() != nil || otherCtx.Err() != nil {
		t.Fatalf("replacing a find cancelled the new find (%v) or another session's (%v)", ctx2.Err(), otherCtx.Err())
	}

	// The replaced find finishing late must not unregister the one that
	// replaced it: a third find still has to cancel the second.
	done1()
	ctx3, done3 := find(session)
	if !lobbyFindReplaced(ctx2) {
		t.Fatalf("the third find did not replace the second after the first one ended: err=%v", ctx2.Err())
	}
	done2()

	// A find that ends on its own was not replaced, and leaves nothing behind.
	done3()
	if ctx3.Err() == nil {
		t.Errorf("a find's context is still live after the request ended")
	}
	if lobbyFindReplaced(ctx3) {
		t.Errorf("a find that ended on its own reads as replaced")
	}
	otherDone()
	if n := len(p.lobbyFinds.finds); n != 0 {
		t.Errorf("%d find(s) still registered after every request ended", n)
	}
}

// untrackingTracker is the mock matchmaking tracker with an Untrack that
// removes the presence.
type untrackingTracker struct {
	*mockMatchmakingTracker
}

func (t untrackingTracker) Untrack(sessionID uuid.UUID, stream PresenceStream, userID uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.presences, presenceKey{sessionID: sessionID, stream: stream, userID: userID})
}

// A party leader's find takes the leader off the matchmaking stream when it
// ends. A replaced find must not: the presence now belongs to the find that
// replaced it, whose monitor cancels it when the presence is gone.
func TestUntrackLeaderMatchmakingPresence_ReplacedFindLeavesIt(t *testing.T) {
	tracker := untrackingTracker{newMockMatchmakingTracker()}
	p := &EvrPipeline{nk: &RuntimeGoNakamaModule{tracker: tracker}}
	leader := &sessionWS{id: uuid.Must(uuid.NewV4()), userID: uuid.Must(uuid.NewV4())}
	groupID := uuid.Must(uuid.NewV4())
	stream := PresenceStream{Mode: StreamModeMatchmaking, Subject: groupID}

	ctx1, done1 := p.beginLobbySessionRequest(context.Background(), leader, &evr.LobbyFindSessionRequest{})
	defer done1()
	tracker.Track(ctx1, leader.id, stream, leader.userID, PresenceMeta{})

	ctx2, done2 := p.beginLobbySessionRequest(context.Background(), leader, &evr.LobbyFindSessionRequest{})
	tracker.Track(ctx2, leader.id, stream, leader.userID, PresenceMeta{})

	p.untrackLeaderMatchmakingPresence(ctx1, leader, groupID)
	if !tracker.hasPresence(leader.id, stream, leader.userID) {
		t.Fatalf("the replaced find took the leader off the matchmaking stream; the find that replaced it is tracked there")
	}

	done2()
	p.untrackLeaderMatchmakingPresence(ctx2, leader, groupID)
	if tracker.hasPresence(leader.id, stream, leader.userID) {
		t.Fatalf("the leader's last find ended and left the leader on the matchmaking stream")
	}
}

// A find that is already cancelled when it reaches the matchmaking loop
// submits no ticket.
func TestLobbyMatchMake_CancelledBeforeFirstTicket_SubmitsNothing(t *testing.T) {
	e := newRequeueEnv(t)
	p := e.player("player")

	ctx, cancel := context.WithCancel(p.Context())
	cancel()

	if err := e.pipeline.lobbyMatchMakeWithFallback(ctx, e.logger, p, e.params(p, evr.ModeArenaPublic), nil); err != nil {
		t.Fatalf("lobbyMatchMakeWithFallback on a cancelled context returned %v, want nil", err)
	}
	if n := e.logs.FilterMessage("Matchmaking ticket added").Len(); n != 0 {
		t.Errorf("a find that was cancelled before the matchmaking loop submitted %d ticket(s), want none", n)
	}
	if got := e.ticketModes(p); len(got) != 0 {
		t.Errorf("the cancelled find left live tickets: %v", got)
	}
}
