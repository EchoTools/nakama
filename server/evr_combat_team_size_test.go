package server

// Public combat lobbies are 5v5 (DefaultPublicCombatTeamSize = 5, PlayerLimit
// 10). The matchmaker ticket still forms 4v4 (min_team_size = max_team_size = 4),
// and backfill fills a match to 10. These tests build the ticket properties with
// the real LobbySessionParameters.MatchmakingParameters and feed them to the real
// matchmaker processor, so they pin what a combat ticket actually asks for rather
// than a constant in isolation.

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
)

const combatFailsafeSeconds = 300

func combatTicketProperties(t *testing.T) map[string]float64 {
	t.Helper()
	p := &LobbySessionParameters{
		Mode:                 evr.ModeCombatPublic,
		GroupID:              uuid.Must(uuid.NewV4()),
		UserID:               uuid.Must(uuid.NewV4()),
		MatchmakingTimestamp: time.Now().UTC(),
		FailsafeTimeout:      combatFailsafeSeconds * time.Second,
		PartySize:            atomic.NewInt64(1),
		latencyHistory:       atomic.NewPointer(NewLatencyHistory()),
	}
	ticketParams := DefaultMatchmakerTicketConfigs[evr.ModeCombatPublic]
	_, _, numeric := p.MatchmakingParameters(&ticketParams)
	return numeric
}

// A combat backfill only finds matches with room for the whole party: each
// extra member lowers the player-count bound by one.
func TestCombatBackfillQuery_LeavesRoomForTheWholeParty(t *testing.T) {
	bound := func(partySize int64) int {
		p := &LobbySessionParameters{
			Mode:                 evr.ModeCombatPublic,
			GroupID:              uuid.Must(uuid.NewV4()),
			MatchmakingTimestamp: time.Now().UTC(),
			PartySize:            atomic.NewInt64(partySize),
		}
		m := regexp.MustCompile(`\+label\.player_count:<=(\d+)`).FindStringSubmatch(p.BackfillSearchQuery(false, false))
		require.NotNil(t, m, "the backfill query has no player-count bound")
		n, err := strconv.Atoi(m[1])
		require.NoError(t, err)
		return n
	}
	solo := bound(1)
	for size := int64(2); size <= 4; size++ {
		assert.Equal(t, solo-int(size-1), bound(size), "party of %d", size)
	}
}

// addCombatTickets submits n solo combat tickets carrying the properties a real
// combat ticket carries, aged waited.
func addCombatTickets(t *testing.T, matchmaker *LocalMatchmaker, n int, waited time.Duration) {
	t.Helper()
	numeric := combatTicketProperties(t)
	props := map[string]float64{
		"min_team_size":    numeric["min_team_size"],
		"max_team_size":    numeric["max_team_size"],
		"failsafe_timeout": numeric["failsafe_timeout"],
		"count_multiple":   numeric["count_multiple"],
		"max_count":        numeric["max_count"],
		"timestamp":        float64(time.Now().UTC().Add(-waited).Unix()),
	}
	for i := range n {
		addIntegrationProcessorTicketWithProps(t, matchmaker, fmt.Sprintf("combat4v4-%d-%02d", n, i),
			map[string]string{"game_mode": evr.ModeCombatPublic.String()}, props)
	}
}

func TestCombatMatchmaking_UndersizedUntilFailsafe(t *testing.T) {
	for _, n := range []int{2, 4, 6} {
		t.Run(fmt.Sprintf("%d players", n), func(t *testing.T) {
			logger := loggerForTest(t)

			// Fresh tickets: fewer than 8 players is undersized and must wait.
			matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
			defer cleanup()
			wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
			addCombatTickets(t, matchmaker, n, 0)
			matched, _ := runProcessorCycle(matchmaker)
			require.Empty(t, matched, "%d combat players form no match before the failsafe timeout", n)

			// Oldest ticket past failsafe_timeout: the undersized match is allowed.
			matchmaker2, cleanup2 := createProcessorTestMatchmaker(t, logger)
			defer cleanup2()
			wireEvrProcessor(matchmaker2, NewRuntimeGoLogger(logger))
			addCombatTickets(t, matchmaker2, n, (combatFailsafeSeconds+100)*time.Second)
			matched, _ = runProcessorCycle(matchmaker2)
			require.Len(t, matched, 1, "%d combat players form a match once failsafe_timeout has passed", n)
			assert.Len(t, matched[0], n)
		})
	}
}

func TestCombatMatchmaking_EightFormsImmediately(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()
	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
	addCombatTickets(t, matchmaker, 8, 0)

	matched, _ := runProcessorCycle(matchmaker)

	require.Len(t, matched, 1)
	assert.Len(t, matched[0], 8)
}

func TestCombatMatchmaking_TenIsNotFormed(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()
	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))
	addCombatTickets(t, matchmaker, 10, 0)

	matched, _ := runProcessorCycle(matchmaker)

	require.Len(t, matched, 1, "8 of the 10 form a match; the other 2 are undersized and keep waiting")
	assert.Len(t, matched[0], 8, "max is 8")
}

// A public combat match seats each team up to its TeamSize and refuses the next
// player on that team, whatever TeamSize is set to; the other team still has room.
func TestCombatTeams_FillToTheTeamSizeAndNoFurther(t *testing.T) {
	for _, teamSize := range []int{4, 5} {
		t.Run(fmt.Sprintf("team size %d", teamSize), func(t *testing.T) {
			state := atJoinSocialLabel(t, MatchLobbyMaxSize, teamSize*2, 0)
			state.Mode = evr.ModeCombatPublic
			state.Level = evr.LevelCombustion
			state.TeamSize = teamSize
			state.rebuildCache()

			m := &EvrMatch{}
			join := func(role int, account uint64) (bool, string) {
				p := atJoinPresence(role, account)
				meta := EntrantMetadata{Presence: p}
				_, accepted, reason := m.MatchJoinAttempt(context.Background(), reconnectTestLogger(), nil, nil, nil, 10, state, p, meta.ToMatchMetadata())
				return accepted, reason
			}

			for i := range teamSize {
				accepted, reason := join(evr.TeamBlue, uint64(1+i))
				require.Truef(t, accepted, "blue player %d of %d refused: %s", i+1, teamSize, reason)
			}
			accepted, reason := join(evr.TeamBlue, 99)
			require.False(t, accepted, "blue took a player past its team size")
			assert.Equal(t, ErrJoinRejectReasonLobbyFull.Error(), reason)

			accepted, reason = join(evr.TeamOrange, 200)
			require.Truef(t, accepted, "orange refused with room left: %s", reason)
		})
	}
}
