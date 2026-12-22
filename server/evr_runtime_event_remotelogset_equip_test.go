package server

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama-common/api"
	"github.com/heroiclabs/nakama-common/runtime"
	"github.com/heroiclabs/nakama/v3/server/evr"
	"github.com/stretchr/testify/require"
	"go.uber.org/atomic"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// A client reports an equip in a remote log set, which it sends on its own
// schedule over the login connection. By the time the set is processed the
// player may have left the match the equip was made in, joined another one, or
// quit. These tests cover an equip report that arrives late.

const equipLogNode = "testnode"

// equipLogNK is a profile store with programmable matches: which match a login
// session is in, and what kind of game server each match runs on.
type equipLogNK struct {
	*loadoutRetryModule
	labels       map[string]*MatchLabel
	sessionMatch map[string]MatchID
}

func newEquipLogNK() *equipLogNK {
	return &equipLogNK{
		loadoutRetryModule: newLoadoutRetryModule(),
		labels:             map[string]*MatchLabel{},
		sessionMatch:       map[string]MatchID{},
	}
}

func (m *equipLogNK) addMatch(t *testing.T, native bool) MatchID {
	t.Helper()
	matchID, err := NewMatchID(uuid.Must(uuid.NewV4()), equipLogNode)
	require.NoError(t, err)
	m.labels[matchID.String()] = &MatchLabel{GameServer: &GameServerPresence{NativeSupport: native}}
	return matchID
}

func (m *equipLogNK) StreamUserList(mode uint8, subject, subcontext, label string, includeHidden, includeNotHidden bool) ([]runtime.Presence, error) {
	matchID, ok := m.sessionMatch[subject]
	if !ok || mode != StreamModeService || label != StreamLabelMatchService {
		return nil, nil
	}
	return []runtime.Presence{protoLoadoutPresence{status: matchID.String(), sessionID: uuid.FromStringOrNil(subject), node: equipLogNode}}, nil
}

func (m *equipLogNK) StreamUserGet(mode uint8, subject, subcontext, label, userID, sessionID string) (runtime.PresenceMeta, error) {
	return runtime.PresenceMeta(protoLoadoutPresence{}), nil
}

func (m *equipLogNK) MatchGet(ctx context.Context, id string) (*api.Match, error) {
	label, ok := m.labels[id]
	if !ok {
		return nil, ErrMatchNotFound
	}
	data, _ := json.Marshal(label)
	return &api.Match{MatchId: id, Label: &wrapperspb.StringValue{Value: string(data)}}, nil
}

// equipLog is the entry a client logs when the player equips an item, naming the
// match it was equipped in (uuid.Nil for none).
func equipLog(matchUUID uuid.UUID, item string) string {
	session := ""
	if !matchUUID.IsNil() {
		session = "{" + matchUUID.String() + "}"
	}
	return fmt.Sprintf(`{"message":"CUSTOMIZATION_METRICS_PAYLOAD","[session][uuid]":%q,"[panel_id]":"item_panel","[event_type]":"item_equipped","[event_detail]":"","[item_id]":1,"[item_name]":%q,"[user_id]":"OVR-ORG-1"}`, session, item)
}

// processEquipLog runs one equip log through the real handler for a player whose
// login session is no longer registered, and returns the tag left in storage.
func processEquipLog(t *testing.T, nk *equipLogNK, loginSessionID uuid.UUID, log string) string {
	t.Helper()
	const userID = "66666666-6666-4666-8666-666666666666"
	seedStoredProfile(t, nk.profileUpdateTestModule, userID,
		&EVRProfile{LoadoutCosmetics: AccountCosmetics{Loadout: evr.DefaultCosmeticLoadout()}})

	event := &EventRemoteLogSet{
		Node:         equipLogNode,
		UserID:       userID,
		SessionID:    loginSessionID.String(),
		Username:     "tester",
		RemoteLogSet: &evr.RemoteLogSet{Logs: []string{log}},
	}
	dispatcher := &EventDispatcher{nk: nk, sessionRegistry: &testSessionRegistry{}}
	require.NoError(t, event.Process(context.Background(), NewRuntimeGoLogger(zap.NewNop()), dispatcher))

	return nk.storedProfile(t, userID).LoadoutCosmetics.Loadout.Tag
}

// The log set a client sends as it quits is processed after its login session
// has closed. The equip in it must still be saved.
func TestRemoteLogEquip_SavedAfterLoginSessionClosed(t *testing.T) {
	nk := newEquipLogNK()
	got := processEquipLog(t, nk, uuid.Must(uuid.NewV4()), equipLog(uuid.Nil, retryTestOwnedTag))
	require.Equal(t, retryTestOwnedTag, got, "an equip reported after the login session closed was not saved")
}

// A player equips in a match on a legacy game server, then joins a match on a
// NEVR one before the client sends the log. Nothing else saves that equip: the
// NEVR server never saw it.
func TestRemoteLogEquip_LegacyMatchEquipSavedAfterJoiningNativeMatch(t *testing.T) {
	nk := newEquipLogNK()
	legacy := nk.addMatch(t, false)
	loginSessionID := uuid.Must(uuid.NewV4())
	nk.sessionMatch[loginSessionID.String()] = nk.addMatch(t, true)

	got := processEquipLog(t, nk, loginSessionID, equipLog(legacy.UUID, retryTestOwnedTag))
	require.Equal(t, retryTestOwnedTag, got, "an equip made on a legacy server was dropped because the player is now on a NEVR server")
}

// A NEVR game server saves the loadout itself, so an equip logged in a NEVR
// match is not saved a second time, wherever the player is now.
func TestRemoteLogEquip_NativeMatchEquipLeftToGameServer(t *testing.T) {
	nk := newEquipLogNK()
	native := nk.addMatch(t, true)
	loginSessionID := uuid.Must(uuid.NewV4())
	nk.sessionMatch[loginSessionID.String()] = nk.addMatch(t, false)

	got := processEquipLog(t, nk, loginSessionID, equipLog(native.UUID, retryTestOwnedTag))
	require.Equal(t, evr.DefaultCosmeticLoadout().Tag, got, "an equip from a NEVR match must be left to its game server")
}

// When the match the log names is gone, the match the player is in now decides,
// as it did before the log's own match was consulted.
func TestRemoteLogEquip_UnknownMatchFallsBackToCurrentMatch(t *testing.T) {
	gone := uuid.Must(uuid.NewV4())

	t.Run("now on a NEVR server", func(t *testing.T) {
		nk := newEquipLogNK()
		loginSessionID := uuid.Must(uuid.NewV4())
		nk.sessionMatch[loginSessionID.String()] = nk.addMatch(t, true)
		got := processEquipLog(t, nk, loginSessionID, equipLog(gone, retryTestOwnedTag))
		require.Equal(t, evr.DefaultCosmeticLoadout().Tag, got)
	})
	t.Run("in no match", func(t *testing.T) {
		nk := newEquipLogNK()
		got := processEquipLog(t, nk, uuid.Must(uuid.NewV4()), equipLog(gone, retryTestOwnedTag))
		require.Equal(t, retryTestOwnedTag, got)
	})
}

// An item the player does not own is still refused on the session-less path.
func TestRemoteLogEquip_UnownedItemNotSavedAfterLoginSessionClosed(t *testing.T) {
	nk := newEquipLogNK()
	got := processEquipLog(t, nk, uuid.Must(uuid.NewV4()), equipLog(uuid.Nil, protoLoadoutUnownedTag))
	require.Equal(t, evr.DefaultCosmeticLoadout().Tag, got, "an unowned tag was saved")
}

// The log set a client sends as it quits reaches processRemoteLogSets with a
// session context that is already done. It must still be handed to the event
// dispatcher.
//
// Dispatch selects between the done context and a queue with room, and Go picks
// at random when both are ready, so a done context dropped about half the sets.
// One send proves nothing; every one of many must arrive.
func TestProcessRemoteLogSets_DispatchedAfterSessionContextDone(t *testing.T) {
	const sets = 200
	dispatcher := &EventDispatcher{logger: NewRuntimeGoLogger(zap.NewNop()), directQueue: make(chan Event, sets)}
	previous := globalEventDispatcher.Swap(dispatcher)
	t.Cleanup(func() { globalEventDispatcher.Store(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	session := &sessionWS{id: uuid.Must(uuid.NewV4()), username: atomic.NewString("tester")}
	p := &EvrPipeline{node: equipLogNode}
	for i := 0; i < sets; i++ {
		request := &evr.RemoteLogSet{Logs: []string{equipLog(uuid.Nil, retryTestOwnedTag)}}
		require.NoError(t, p.processRemoteLogSets(ctx, zap.NewNop(), session, evr.EvrId{}, request))
	}

	require.Equal(t, sets, len(dispatcher.directQueue),
		"log sets were dropped because the session context was done")
}
