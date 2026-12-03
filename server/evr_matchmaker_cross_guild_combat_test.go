package server

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestIntegrationProcessorCombatCrossGuildIsolation asks: when two guilds queue
// echo_combat in the same matchmaker cycle, can a produced match mix their
// players (or carry one guild's players under the other guild's group_id)?
//
// Tickets carry the production query shape (evr_lobby_parameters.go:799-802:
// +properties.game_mode and +properties.group_id), so each ticket's index only
// searches its own guild. processWithProcessor (matchmaker_process.go:448-461)
// then unions every ticket's hits and partitions by game_mode alone.
func TestIntegrationProcessorCombatCrossGuildIsolation(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()

	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))

	guilds := []string{
		"aaaaaaaa-0000-4000-8000-000000000001",
		"bbbbbbbb-0000-4000-8000-000000000002",
	}
	const perGuild = 4

	for gi, guild := range guilds {
		for i := range perGuild {
			sessionID := fmt.Sprintf("xguild-g%d-%02d", gi, i)
			_, _, err := matchmaker.Add(
				context.Background(),
				[]*MatchmakerPresence{{UserId: sessionID, SessionId: sessionID, Username: sessionID, Node: "integration"}},
				sessionID, "",
				"+properties.game_mode:echo_combat +properties.group_id:"+Query.QuoteStringValue(guild),
				2, 100, 2,
				map[string]string{"game_mode": "echo_combat", "group_id": guild},
				map[string]float64{
					"failsafe_timeout": 300,
					"min_team_size":    2,
					"max_team_size":    4,
					"max_count":        8,
					"count_multiple":   2,
					"max_rtt":          250,
					"rtt_test":         40,
					"rating_mu":        25,
					"rating_sigma":     8.33,
					"timestamp":        float64(time.Now().UTC().Unix()),
				},
			)
			if err != nil {
				t.Fatalf("add ticket: %v", err)
			}
		}
	}

	matched, _ := runProcessorCycle(matchmaker)

	// Non-vacuous: each guild alone has exactly min players (2x2), so a pure
	// result is two matches; a mixed result is fewer/other.
	if len(matched) == 0 {
		t.Fatalf("no matches produced; test would pass vacuously")
	}
	for mi, match := range matched {
		groups := map[string]int{}
		for _, e := range match {
			groups[e.StringProperties["group_id"]]++
		}
		if len(groups) != 1 {
			t.Errorf("match %d mixes guilds: %v", mi, groups)
		}
	}
	if t.Failed() {
		return
	}
	if len(matched) != len(guilds) {
		t.Errorf("expected one match per guild (%d), got %d", len(guilds), len(matched))
	}
}
