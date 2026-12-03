package server

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/atomic"
)

// TestIntegrationProcessorCombatCrossGuildIsolation asks: when two guilds queue
// echo_combat in the same matchmaker cycle, can a produced match mix their
// players (or carry one guild's players under the other guild's group_id)?
//
// Each ticket is built by the real LobbySessionParameters.MatchmakingParameters
// and the real DefaultMatchmakerTicketConfigs, so its query, string properties,
// numeric properties (combat is 4v4: min/max team size 4/4, evr_lobby_parameters.go
// ~790) and Add min/max/count_multiple are what production submits. The query
// carries +properties.group_id, so each ticket's index only searches its own
// guild. processWithProcessor (server/matchmaker_process.go:448-452) then
// unions every ticket's hits and partitions by game_mode alone, so the EVR
// processor receives both guilds in one batch. EvrMatchmakerFn must not let
// that batch cross a guild boundary.
//
// Each guild alone has 8 players: exactly one 4v4 match. A pure result is two
// matches, one per guild.
func TestIntegrationProcessorCombatCrossGuildIsolation(t *testing.T) {
	logger := loggerForTest(t)
	matchmaker, cleanup := createProcessorTestMatchmaker(t, logger)
	defer cleanup()

	wireEvrProcessor(matchmaker, NewRuntimeGoLogger(logger))

	guilds := []uuid.UUID{
		uuid.Must(uuid.FromString("aaaaaaaa-0000-4000-8000-000000000001")),
		uuid.Must(uuid.FromString("bbbbbbbb-0000-4000-8000-000000000002")),
	}
	const perGuild = 8

	ticketConfig := DefaultMatchmakerTicketConfigs[evr.ModeCombatPublic]

	for gi, guild := range guilds {
		for i := range perGuild {
			sessionID := fmt.Sprintf("xguild-g%d-%02d", gi, i)
			p := &LobbySessionParameters{
				Mode:                 evr.ModeCombatPublic,
				GroupID:              guild,
				UserID:               uuid.NewV5(guild, sessionID),
				DisplayName:          sessionID,
				MatchmakingTimestamp: time.Now().UTC(),
				FailsafeTimeout:      300 * time.Second,
				PartySize:            atomic.NewInt64(1),
				latencyHistory:       atomic.NewPointer(NewLatencyHistory()),
			}
			query, stringProps, numericProps := p.MatchmakingParameters(&ticketConfig)
			// The processor's RTT filter needs a server RTT; production sets
			// one rtt_<endpoint> key per known server, this is a single one.
			numericProps["rtt_test"] = 40
			numericProps["rating_mu"] = 25
			numericProps["rating_sigma"] = 8.33

			_, _, err := matchmaker.Add(
				context.Background(),
				[]*MatchmakerPresence{{UserId: sessionID, SessionId: sessionID, Username: sessionID, Node: "integration"}},
				sessionID, "",
				query,
				ticketConfig.MinCount, ticketConfig.MaxCount, ticketConfig.CountMultiple,
				stringProps, numericProps,
			)
			if err != nil {
				t.Fatalf("add ticket: %v", err)
			}
		}
	}

	matched, _ := runProcessorCycle(matchmaker)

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
