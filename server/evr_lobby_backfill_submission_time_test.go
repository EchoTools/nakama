package server

import (
	"testing"
	"time"

	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
)

// Post-matchmaker backfill reads how long a player has queued from
// BackfillCandidate.SubmissionTime: a periodic run admits a ticket that has
// waited one matchmaker interval, and the constraints relax as the oldest
// ticket waits. These tests pin where that time comes from.

func backfillExtract(ticket, sessionID string, createdAt time.Time, submitted *time.Time) *MatchmakerExtract {
	props := map[string]string{"game_mode": evr.ModeCombatPublic.String()}
	if submitted != nil {
		props["submission_time"] = submitted.UTC().Format(time.RFC3339)
	}
	return &MatchmakerExtract{
		Ticket:           ticket,
		Presences:        []*MatchmakerPresence{{UserId: "u-" + sessionID, SessionId: sessionID}},
		StringProperties: props,
		CreatedAt:        createdAt.UTC().UnixNano(),
	}
}

// A player who has queued for two minutes holds a ticket that was replaced a
// moment ago by a fallback. The wait is the two minutes, not the ticket's age.
func TestExtractCandidatesFromMatchmaker_SubmissionTimeIsQueueStart(t *testing.T) {
	queued := time.Now().Add(-2 * time.Minute)
	b := &PostMatchmakerBackfill{}

	c := b.ExtractCandidatesFromMatchmaker([]*MatchmakerExtract{
		backfillExtract("t", "s", time.Now(), &queued),
	})

	require.Len(t, c, 1)
	require.InDelta(t, 2*time.Minute, time.Since(c[0].SubmissionTime), float64(5*time.Second),
		"wait is measured from when the player started queueing")
}

// A ticket without submission_time falls back to its own creation time, which
// the matchmaker records in nanoseconds.
func TestExtractCandidatesFromMatchmaker_CreatedAtIsNanoseconds(t *testing.T) {
	b := &PostMatchmakerBackfill{}

	c := b.ExtractCandidatesFromMatchmaker([]*MatchmakerExtract{
		backfillExtract("t", "s", time.Now().Add(-2*time.Minute), nil),
	})

	require.Len(t, c, 1)
	require.InDelta(t, 2*time.Minute, time.Since(c[0].SubmissionTime), float64(5*time.Second),
		"CreatedAt read in the wrong unit puts the submission far in the future")
}

// Two tickets of one player carry the same submission_time. The older ticket is
// still the one kept, whichever order they arrive in.
func TestExtractCandidatesFromMatchmaker_KeepsOldestTicketOfAPlayer(t *testing.T) {
	queued := time.Now().Add(-2 * time.Minute)
	older := backfillExtract("older", "s", time.Now().Add(-30*time.Second), &queued)
	newer := backfillExtract("newer", "s", time.Now(), &queued)
	b := &PostMatchmakerBackfill{}

	for _, extracts := range [][]*MatchmakerExtract{{older, newer}, {newer, older}} {
		c := b.ExtractCandidatesFromMatchmaker(extracts)
		require.Len(t, c, 1)
		require.Equal(t, "older", c[0].Ticket)
	}
}
