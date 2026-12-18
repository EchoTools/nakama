package server

import (
	"context"
	"sync"

	"github.com/gofrs/uuid/v5"
	"github.com/heroiclabs/nakama/v3/server/evr"
)

// lobbyFindsInFlight holds, per session, the cancel func of the find request
// that is running on it. The zero value is ready to use.
type lobbyFindsInFlight struct {
	mu    sync.Mutex
	finds map[uuid.UUID]*lobbyFindInFlight
}

type lobbyFindInFlight struct {
	cancel context.CancelCauseFunc
}

// replace makes find the session's find in flight and returns the one it
// replaced, if any.
func (r *lobbyFindsInFlight) replace(sessionID uuid.UUID, find *lobbyFindInFlight) *lobbyFindInFlight {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finds == nil {
		r.finds = make(map[uuid.UUID]*lobbyFindInFlight)
	}
	previous := r.finds[sessionID]
	r.finds[sessionID] = find
	return previous
}

// remove forgets find, unless a newer one has already replaced it.
func (r *lobbyFindsInFlight) remove(sessionID uuid.UUID, find *lobbyFindInFlight) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finds[sessionID] == find {
		delete(r.finds, sessionID)
	}
}

// beginLobbySessionRequest returns the context a lobby session request runs
// under, and the func that ends it when the request has been handled.
//
// A client has one pending find at a time, so a find request replaces the find
// before it: the earlier find's context is cancelled with
// ErrMatchmakingRestarted, which stops it and has it remove its ticket.
// Without that the earlier find keeps running beside the new one and keeps
// submitting tickets for its own mode. Every find on a session watches the
// same matchmaking stream presence, and the new find keeps it tracked, so the
// earlier find's monitor never sees a reason to cancel.
//
// Call it in message order, not from the request's goroutine: the request the
// client sent last is the one that must be left running.
func (p *EvrPipeline) beginLobbySessionRequest(ctx context.Context, session *sessionWS, request evr.LobbySessionRequest) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	if _, isFind := request.(*evr.LobbyFindSessionRequest); !isFind {
		return ctx, func() { cancel(nil) }
	}

	find := &lobbyFindInFlight{cancel: cancel}
	if previous := p.lobbyFinds.replace(session.id, find); previous != nil {
		previous.cancel(ErrMatchmakingRestarted)
	}

	return ctx, func() {
		cancel(nil)
		p.lobbyFinds.remove(session.id, find)
	}
}

// lobbyFindReplaced reports whether ctx belongs to a find that a newer find
// request on the same session replaced (beginLobbySessionRequest).
func lobbyFindReplaced(ctx context.Context) bool {
	cause, ok := context.Cause(ctx).(LobbyError)
	return ok && cause == ErrMatchmakingRestarted
}

// untrackLeaderMatchmakingPresence takes the party leader off the matchmaking
// stream when the leader's find ends. A find that was replaced leaves the
// presence where it is: the find that replaced it is tracked on the same
// stream, and its monitor would cancel it if the presence went away.
func (p *EvrPipeline) untrackLeaderMatchmakingPresence(ctx context.Context, session *sessionWS, groupID uuid.UUID) {
	if lobbyFindReplaced(ctx) {
		return
	}
	p.nk.tracker.Untrack(session.id, PresenceStream{Mode: StreamModeMatchmaking, Subject: groupID}, session.userID)
}
