package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/blugelabs/bluge"
	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/rtapi"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// For public combat the matchmaker builds no new match while an open one has a
// free seat: it leaves the queued players to backfill. These tests run the real
// matchmaker function and the real backfill match search against the same
// running match, to pin that the matchmaker only defers to a match backfill
// will actually fill.

// combatDeferralRegistry is a match registry holding a fixed set of running
// matches. ListMatches answers with the registry's own label index mapping and
// query parser, so a query term behaves as it does in production.
type combatDeferralRegistry struct {
	MatchRegistry
	labels []*MatchLabel
}

func (r *combatDeferralRegistry) ListMatches(ctx context.Context, limit int, authoritative *wrapperspb.BoolValue, label *wrapperspb.StringValue, minSize *wrapperspb.Int32Value, maxSize *wrapperspb.Int32Value, queryString *wrapperspb.StringValue, node *wrapperspb.StringValue) ([]*api.Match, []string, error) {
	if len(r.labels) == 0 || queryString == nil {
		return nil, nil, nil
	}

	writer, err := bluge.OpenWriter(BlugeInMemoryConfig())
	if err != nil {
		return nil, nil, err
	}
	defer writer.Close()

	batch := bluge.NewBatch()
	for _, l := range r.labels {
		l.rebuildCache()
		labelStr := l.GetLabel()
		var labelJSON map[string]interface{}
		if err := json.Unmarshal([]byte(labelStr), &labelJSON); err != nil {
			return nil, nil, err
		}
		id := l.ID.String()
		doc, err := MapMatchIndexEntry(id, &MatchIndexEntry{
			Node:        l.ID.Node,
			Label:       labelJSON,
			TickRate:    10,
			HandlerName: "evr",
			LabelString: labelStr,
			CreateTime:  time.Now().Unix(),
		})
		if err != nil {
			return nil, nil, err
		}
		batch.Update(bluge.Identifier(id), doc)
	}
	if err := writer.Batch(batch); err != nil {
		return nil, nil, err
	}

	reader, err := writer.Reader()
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()

	parsed, err := ParseQueryString(queryString.Value)
	if err != nil {
		return nil, nil, err
	}
	itr, err := reader.Search(ctx, bluge.NewTopNSearch(100, parsed))
	if err != nil {
		return nil, nil, err
	}
	res, err := IterateBlugeMatches(itr, map[string]struct{}{"label_string": {}}, zap.NewNop())
	if err != nil {
		return nil, nil, err
	}
	out := make([]*api.Match, 0, len(res.Hits))
	for _, hit := range res.Hits {
		out = append(out, &api.Match{MatchId: hit.ID, Authoritative: true})
	}
	return out, nil, nil
}

// GetState returns what the Go match core returns: fmt "%+v" of the state.
func (r *combatDeferralRegistry) GetState(ctx context.Context, id uuid.UUID, node string) ([]*rtapi.UserPresence, int64, string, error) {
	for _, l := range r.labels {
		if l.ID.UUID == id {
			return nil, 10, fmt.Sprintf("%+v", l), nil
		}
	}
	return nil, 0, "", fmt.Errorf("match %s not found", id)
}

// runningCombat4v4 is an open public combat match (5 per team) with 4 players on
// each team, so it has two free seats.
func runningCombat4v4(groupID uuid.UUID, level evr.Symbol, status GameStatus) *MatchLabel {
	gid := groupID
	l := &MatchLabel{
		ID:          MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		CreatedAt:   time.Now().UTC(),
		Open:        true,
		LobbyType:   PublicLobby,
		Mode:        evr.ModeCombatPublic,
		Level:       level,
		GroupID:     &gid,
		MaxSize:     MatchLobbyMaxSize,
		PlayerLimit: DefaultPublicCombatTeamSize * 2,
		TeamSize:    DefaultPublicCombatTeamSize,
		GameStatus:  status,
		GameServer: &GameServerPresence{
			SessionID:  uuid.Must(uuid.NewV4()),
			OperatorID: uuid.Must(uuid.NewV4()),
			GroupIDs:   []uuid.UUID{gid},
		},
		Players:               make([]PlayerInfo, 0, MatchLobbyMaxSize),
		presenceMap:           make(map[string]*EvrMatchPresence, MatchLobbyMaxSize),
		reservationMap:        make(map[string]*slotReservation, 2),
		reconnectReservations: make(map[string]*reconnectReservation),
		presenceByEvrID:       make(map[evr.EvrId]*EvrMatchPresence, MatchLobbyMaxSize),
		TeamAlignments:        make(map[string]int, MatchLobbyMaxSize),
		joinTimestamps:        make(map[string]time.Time, MatchLobbyMaxSize),
		joinTimeMilliseconds:  make(map[string]int64, MatchLobbyMaxSize),
		tickRate:              10,
	}
	for i := 0; i < 8; i++ {
		p := &EvrMatchPresence{
			Node:          "testnode",
			SessionID:     uuid.Must(uuid.NewV4()),
			UserID:        uuid.Must(uuid.NewV4()),
			EvrID:         evr.EvrId{PlatformCode: 4, AccountId: uint64(1000 + i)},
			Username:      "seated",
			RoleAlignment: evr.TeamBlue + i%2,
		}
		l.presenceMap[p.GetSessionId()] = p
	}
	l.rebuildCache()
	return l
}

// queueCombatPlayers queues n solo public combat players in the group with the
// ticket a real client gets from MatchmakingParameters.
func queueCombatPlayers(t *testing.T, mm *LocalMatchmaker, groupID uuid.UUID, n int) {
	t.Helper()
	cfg := DefaultMatchmakerTicketConfigs[evr.ModeCombatPublic]
	for i := 0; i < n; i++ {
		p := &LobbySessionParameters{
			Mode:                 evr.ModeCombatPublic,
			GroupID:              groupID,
			UserID:               uuid.Must(uuid.NewV4()),
			MatchmakingTimestamp: time.Now().UTC(),
			FailsafeTimeout:      combatFailsafeSeconds * time.Second,
			MaxServerRTT:         180,
			PartySize:            atomic.NewInt64(1),
			latencyHistory:       atomic.NewPointer(NewLatencyHistory()),
		}
		query, sprops, nprops := p.MatchmakingParameters(&cfg)
		// A ticket carries its rating when skill-based matchmaking is on; setting
		// it here keeps the combat team sort from reading ratings from a database.
		nprops["rating_mu"], nprops["rating_sigma"] = 25, 8.333
		nprops[RTTPropertyPrefix+"testserver"] = 40
		sid := uuid.Must(uuid.NewV4()).String()
		_, _, err := mm.Add(context.Background(),
			[]*MatchmakerPresence{{UserId: p.UserID.String(), SessionId: sid, Username: "p", Node: "local"}},
			sid, "", query, cfg.MinCount, cfg.MaxCount, cfg.CountMultiple, sprops, nprops)
		require.NoError(t, err)
	}
}

// combatDeferralOutcome queues 8 combat players while running is the group's
// only combat match. It returns the sizes of the matches the matchmaker built on
// that cycle and how many matches backfill would place players into.
func combatDeferralOutcome(t *testing.T, groupID uuid.UUID, running *MatchLabel) (built []int, backfillTargets int) {
	t.Helper()
	registry := &combatDeferralRegistry{labels: []*MatchLabel{running}}
	nk := &RuntimeGoNakamaModule{logger: zap.NewNop(), metrics: &testMetrics{}, matchRegistry: registry, db: stubDB(t)}

	mm, cleanup := createProcessorTestMatchmaker(t, zap.NewNop())
	defer cleanup()
	sbmm := NewSkillBasedMatchmaker()
	logger := NewRuntimeGoLogger(zap.NewNop())
	mm.runtime.matchmakerProcessorFunction = func(ctx context.Context, entries []*MatchmakerEntry) [][]*MatchmakerEntry {
		re := make([]runtime.MatchmakerEntry, len(entries))
		for i, e := range entries {
			re[i] = runtime.MatchmakerEntry(e)
		}
		var result [][]*MatchmakerEntry
		for _, group := range sbmm.EvrMatchmakerFn(ctx, logger, nil, nk, re) {
			converted := make([]*MatchmakerEntry, 0, len(group))
			for _, entry := range group {
				if internal, ok := entry.(*MatchmakerEntry); ok && internal != nil {
					converted = append(converted, internal)
				}
			}
			if len(converted) > 0 {
				result = append(result, converted)
			}
		}
		return result
	}

	queueCombatPlayers(t, mm, groupID, 8)
	matched, _ := runProcessorCycle(mm)
	for _, m := range matched {
		built = append(built, len(m))
	}

	targets, err := NewPostMatchmakerBackfill(zap.NewNop(), nk, &testSessionRegistry{}, registry, nil, nil).
		GetBackfillMatches(context.Background(), groupID, evr.ModeCombatPublic)
	require.NoError(t, err)
	return built, len(targets)
}

// Mid-round, the running 4v4 is a backfill target, so the matchmaker leaves the
// queued players to backfill. This is the deferral working as intended.
func TestCombatMatchmaker_DefersToAMatchBackfillWillFill(t *testing.T) {
	groupID := uuid.Must(uuid.NewV4())
	built, targets := combatDeferralOutcome(t, groupID, runningCombat4v4(groupID, evr.LevelCombustion, GameStatusPlaying))

	require.Equal(t, 1, targets, "backfill fills a combat match that is mid-round")
	require.Empty(t, built, "the matchmaker leaves the queued players to backfill")
}

// In round_closing the match is still open, but backfill no longer fills it. The
// matchmaker must not hold 8 queued players back for seats nobody will be given.
func TestCombatMatchmaker_DoesNotDeferToAMatchInRoundClosing(t *testing.T) {
	groupID := uuid.Must(uuid.NewV4())
	built, targets := combatDeferralOutcome(t, groupID, runningCombat4v4(groupID, evr.LevelCombustion, GameStatusRoundClosing))

	require.Zero(t, targets, "backfill skips a match whose round is closing")
	require.Equal(t, []int{8}, built, "8 queued players were held back for a match backfill will not fill")
}

// Backfill from the matchmaker never targets a match on a CDN level, so such a
// match must not hold the queued players back either.
func TestCombatMatchmaker_DoesNotDeferToAMatchOnACDNLevel(t *testing.T) {
	levels := cdnLevels()
	if len(levels) == 0 {
		t.Skip("no CDN level is known")
	}
	groupID := uuid.Must(uuid.NewV4())
	built, targets := combatDeferralOutcome(t, groupID, runningCombat4v4(groupID, levels[0], GameStatusPlaying))

	require.Zero(t, targets, "backfill skips a match on a CDN level")
	require.Equal(t, []int{8}, built, "8 queued players were held back for a match backfill will not fill")
}
