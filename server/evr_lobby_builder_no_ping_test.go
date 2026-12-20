package server

import (
	"context"
	"net"
	"os"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Tests for how server selection treats a player who has no ping to a server.
// They state what a player would expect and are expected to FAIL on main until
// the behaviour is decided and fixed; each failure message names the defect.

// pingEntrant is a matchmaker entry whose ticket carries rtt_<endpoint id> for each given server IP.
// A server IP absent from rttsByIP is a server this player has no ping to.
func pingEntrant(userID string, rttsByIP map[string]float64) *MatchmakerEntry {
	props := make(map[string]any, len(rttsByIP))
	for ip, rtt := range rttsByIP {
		props[RTTPropertyPrefix+EncodeEndpointID(ip)] = rtt
	}
	return &MatchmakerEntry{
		Ticket:     "ticket-" + userID,
		Presence:   &MatchmakerPresence{UserId: userID},
		Properties: props,
	}
}

func withMaxServerRTT(t *testing.T, maxRTT int) {
	t.Helper()
	original := ServiceSettings()
	t.Cleanup(func() { ServiceSettingsUpdate(original) })
	ServiceSettingsUpdate(&ServiceSettingsData{Matchmaking: GlobalMatchmakingSettings{MaxServerRTT: maxRTT}})
}

// addServer registers an unassigned game server on the fake. designated lists the modes the server is designated for.
func (n *prepareFailNK) addServer(extIP string, designated ...evr.Symbol) {
	label := &MatchLabel{
		ID:        MatchID{UUID: uuid.Must(uuid.NewV4()), Node: "testnode"},
		LobbyType: UnassignedLobby,
		Mode:      evr.ModeUnloaded,
		GameServer: &GameServerPresence{
			Endpoint:        evr.Endpoint{ExternalIP: net.ParseIP(extIP), Port: 6792},
			DesignatedModes: designated,
		},
	}
	id := label.ID.String()
	n.matches = append(n.matches, &api.Match{MatchId: id, Label: wrapperspb.String(label.GetLabel())})
	n.failures[id] = ""
	n.labels[id] = label.GetLabel()
}

// A player with no ping to a server must not make that server look closer. With players at 20 ms and 20 ms and a
// third player who has no ping to the server at all, the lobby's figure for that server cannot be below what the
// players who did measure it saw: a missing ping is unknown, not 0 ms.
//
// Defect: rankEndpointsByAverageLatency sums only the rtt_ values that exist and divides by len(entrants), so the
// missing ping counts as 0 and the 20 ms server is scored 13 ms.
func TestRankEndpointsByAverageLatency_MissingPingIsNotZero(t *testing.T) {
	withMaxServerRTT(t, 240)
	const usServer = "203.0.113.10"
	const bneServer = "203.0.113.20"

	entrants := []*MatchmakerEntry{
		pingEntrant("user-us-1", map[string]float64{usServer: 20}),
		pingEntrant("user-us-2", map[string]float64{usServer: 20}),
		// The Australian player has a ping to the Brisbane server only.
		pingEntrant("user-au", map[string]float64{bneServer: 20}),
	}

	meanRTTByExtIP, _ := (&LobbyBuilder{}).rankEndpointsByAverageLatency(entrants)

	key := EncodeEndpointID(usServer)
	got, ok := meanRTTByExtIP[key]
	if !ok {
		t.Fatalf("no figure for the US server %s; got %v", key, meanRTTByExtIP)
	}
	if got < 20 {
		t.Errorf("US server scored %d ms for a lobby where the only measured pings are 20 ms and 20 ms and one player has no ping: "+
			"the missing ping was counted as 0 ms and dragged the score below every measured ping", got)
	}
}

// The same defect seen from the outcome: a player in Australia has a measured 20 ms to Brisbane and no ping at all to
// a US server; the two US players are at 20 ms to the US server and 200 ms to Brisbane. A server the Australian
// player has no ping to must not be chosen as if they were next door to it, so Brisbane (140 ms mean, under the
// cap for everyone) is expected to win over the US server (13 ms "mean" only because one ping is missing).
//
// Defect: the missing ping is counted as 0 ms in rankEndpointsByAverageLatency, so LobbyGameServerAllocate is handed
// 13 ms for the US server and picks it.
func TestAllocateAfterRank_PlayerWithoutPingToServerDoesNotPullLobbyToIt(t *testing.T) {
	withMaxServerRTT(t, 240)
	const usServer = "203.0.113.10"
	const bneServer = "203.0.113.20"

	entrants := []*MatchmakerEntry{
		pingEntrant("user-us-1", map[string]float64{usServer: 20, bneServer: 200}),
		pingEntrant("user-us-2", map[string]float64{usServer: 20, bneServer: 200}),
		pingEntrant("user-au", map[string]float64{bneServer: 20}), // no ping to usServer
	}
	rtts, _ := (&LobbyBuilder{}).rankEndpointsByAverageLatency(entrants)

	nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
	nk.addServer(usServer)
	nk.addServer(bneServer)

	got := allocateExtIP(t, nk, rtts)
	if got != bneServer {
		t.Errorf("allocated %s, want the Brisbane server %s: the US server won because the Australian player's missing ping counted as 0 ms", got, bneServer)
	}
}

// When one server is under the cap for every player, a server that is over the cap for one of them must not be chosen
// over it. The US server is designated for the mode (as the arena servers are in production); the Australian player is
// 260 ms from it, over the 240 ms cap, while Brisbane is under the cap for all three players.
//
// Defect: LobbyGameServerAllocate never applies the cap. rankEndpointsByAverageLatency only swaps mean for max, and
// sortLabelIndexes orders IsPriorityForMode (and rating) before RTT, so the designated US server at 260 ms is first.
// Whether a designation or rating may override the cap is a decision for Andrew; this test states that it may not.
func TestAllocateAfterRank_ServerOverCapForOnePlayerLosesToServerUnderCapForAll(t *testing.T) {
	withMaxServerRTT(t, 240)
	const usServer = "203.0.113.10"
	const bneServer = "203.0.113.20"

	entrants := []*MatchmakerEntry{
		pingEntrant("user-us-1", map[string]float64{usServer: 20, bneServer: 200}),
		pingEntrant("user-us-2", map[string]float64{usServer: 20, bneServer: 200}),
		pingEntrant("user-au", map[string]float64{usServer: 260, bneServer: 20}),
	}
	rtts, _ := (&LobbyBuilder{}).rankEndpointsByAverageLatency(entrants)

	nk := &prepareFailNK{failures: map[string]string{}, labels: map[string]string{}}
	nk.addServer(usServer, evr.ModeArenaPublic)
	nk.addServer(bneServer)

	got := allocateExtIP(t, nk, rtts)
	if got != bneServer {
		t.Errorf("allocated %s, want the Brisbane server %s: the US server is over the 240 ms cap for the Australian player (260 ms) "+
			"and Brisbane is under it for all three, but the US server is designated for the mode and sorts before RTT", got, bneServer)
	}
}

func allocateExtIP(t *testing.T, nk *prepareFailNK, rtts map[string]int) string {
	t.Helper()
	logger := NewRuntimeGoLogger(NewJSONLogger(os.Stdout, zapcore.ErrorLevel, JSONFormat))
	settings := &MatchSettings{Mode: evr.ModeArenaPublic, Level: evr.LevelArena}
	label, err := LobbyGameServerAllocate(context.Background(), logger, nk, []string{uuid.Must(uuid.NewV4()).String()}, rtts, settings, nil, true, false, "", nil)
	if err != nil || label == nil {
		t.Fatalf("LobbyGameServerAllocate = (%v, %v), want a label", label, err)
	}
	return label.GameServer.Endpoint.ExternalIP.String()
}
