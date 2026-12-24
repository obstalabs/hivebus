package runtime

import (
	"fmt"
	"net/http"

	"github.com/obstalabs/hivebus/internal/runtime/router"
)

// WO-413@v2: the table below is in the router's terms; the router applies the guard.
type (
	// WO-413@v2: one check a route needs.
	workerCheck = router.Check
	// WO-413@v2: one row of the table.
	workerRoute = router.Route
)

// WO-413@v2: one name per independent check.
const (
	// WO-413@v2: the ID in the request is the caller's.
	checkParticipantName workerCheck = "participant_name"
	// WO-413@v2: the session is the caller's.
	checkSessionOwner workerCheck = "session_owner"
	// WO-413@v2: the message is addressed to the caller.
	checkMessageRecipient workerCheck = "message_recipient"
	// WO-413@v2: the caller may enter the channel.
	checkChannelEntry workerCheck = "channel_entry"
	// WO-413@v2: the task admits the caller.
	checkTaskEligibility workerCheck = "task_eligibility"
	// WO-413@v2: the lease is the caller's.
	checkLeaseOwner workerCheck = "lease_owner"
	// WO-413@v2: the file belongs to the caller's task.
	checkTaskFiles workerCheck = "task_files"
)

// WO-413@v2: the whole worker surface. The router owns the mux, so there is no other way in for a worker.
func (s *server) workerRoutes() []workerRoute {
	return []workerRoute{
		{Pattern: "POST /v0/agents/sessions/register", Handle: s.handleRegisterAgentSession,
			Checks: []workerCheck{checkParticipantName, checkSessionOwner}},
		{Pattern: "POST /v0/agents/sessions/heartbeat", Handle: s.handleHeartbeatAgentSession,
			Checks: []workerCheck{checkParticipantName, checkSessionOwner}},
		{Pattern: "GET /v0/agents/sessions/{sessionID}/inbox", Handle: s.handlePeekAgentInbox,
			Checks: []workerCheck{checkSessionOwner, checkChannelEntry}},
		{Pattern: "POST /v0/agents/messages/{messageID}/deliver", Handle: s.handleDeliverAgentMessage,
			Checks: []workerCheck{checkSessionOwner, checkMessageRecipient, checkChannelEntry}},
		{Pattern: "GET /v0/artifacts/{sha256}", Handle: s.handleGetArtifact,
			Checks: []workerCheck{checkTaskFiles}},
		{Pattern: "POST /v0/threads/{threadID}/artifacts", Handle: s.handlePutArtifact,
			Checks: []workerCheck{checkTaskFiles}},
		{Pattern: "POST /v0/workers/poll", Handle: s.handleWorkerPoll,
			Checks: []workerCheck{checkParticipantName, checkTaskEligibility}},
		{Pattern: "POST /v0/workers/claim", Handle: s.handleWorkerClaim,
			Checks: []workerCheck{checkParticipantName, checkTaskEligibility}},
		{Pattern: "POST /v0/workers/leases/{leaseID}/clarifications/request", Handle: s.handleClarificationRequest,
			Checks: []workerCheck{checkParticipantName, checkLeaseOwner}},
		{Pattern: "POST /v0/workers/leases/{leaseID}/renew", Handle: s.handleLeaseRenew,
			Checks: []workerCheck{checkParticipantName, checkLeaseOwner}},
		{Pattern: "POST /v0/workers/leases/{leaseID}/partial", Handle: s.handleLeasePartial,
			Checks: []workerCheck{checkParticipantName, checkLeaseOwner}},
		{Pattern: "POST /v0/workers/leases/{leaseID}/complete", Handle: s.handleLeaseComplete,
			Checks: []workerCheck{checkParticipantName, checkLeaseOwner}},
	}
}

// WO-413@v2: authentication for the router, from the key store.
type tokenGate struct{ keys *KeyStore }

// WO-413@v2: resolves the bearer token, or writes the 401.
func (g tokenGate) Authenticate(w http.ResponseWriter, r *http.Request) (router.Principal, bool) {
	entry, ok := authenticateRequest(g.keys, w, r)
	if !ok {
		return router.Principal{}, false
	}
	return router.Principal{ID: entry.ID, Role: string(entry.Role), ChannelRoles: entry.ChannelRoles,
		Capabilities: entry.Capabilities}, true
}

// WO-413@v2: writes the 403 for a role the route does not admit.
func (g tokenGate) Forbid(w http.ResponseWriter, principal router.Principal) {
	writeError(w, http.StatusForbidden, fmt.Errorf("role %q cannot access this endpoint", principal.Role))
}

// WO-413@v2: the one place auth off is decided. No key store means the server runs open.
func newRouter(keys *KeyStore) *router.Router {
	if keys == nil {
		return router.NewWithoutAuth()
	}
	return router.New(tokenGate{keys})
}
