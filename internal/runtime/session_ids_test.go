package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-519@v1: a session ID lets its holder read that session's inbox. No route answers one participant with another's,
// except where the message itself states it (an answer of NeuroRouter) and in the older task protocol, which shows the
// dispatcher's. A route added to the server fails this test until it is called here.
// WO-519@v2: "states it" now covers only a body, which its author wrote; sender_session_id is never an exception.

const (
	senderSID = "sid-sender-4b1d"
	readerSID = "sid-reader-9c2e"
	takerSID  = "sid-taker-7f3a" // joins under the reader's name
	// WO-519@v2: registers as `ask` before 0.4.0 does, with its session ID as agent ID
	askerSID = "sid-asker-5d3e"
)

// WO-519@v1: routes of the older task protocol, which show the dispatcher's session ID inside its task; closing that
// is hivebus/WO-528
var showsDispatcher = []string{
	"GET /v0/dispatch/{threadID}/resume",
	"GET /v0/threads/{threadID}",
	"GET /v0/threads/{threadID}/watch",
	"POST /v0/threads/{threadID}/promote",
	"POST /v0/workers/poll",
}

// WO-519@v1: calls a route as one participant and checks what it is told
type routeChecker struct {
	t       *testing.T
	handler http.Handler
	called  map[string]bool
	showed  map[string]bool // exception routes that did show the dispatcher's ID
}

// WO-519@v1: own is the caller's session ID, empty for a caller that has none. The call must succeed: a refusal would
// show nothing, whatever the route holds
func (c *routeChecker) call(route, path, own string, body any) []byte {
	c.t.Helper()
	method, _, _ := strings.Cut(route, " ")
	var encoded []byte
	if body != nil {
		encoded = marshalJSON(c.t, body)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second) // a watch ends with its request
	defer cancel()
	request := newLocalRequest(method, path, bytes.NewReader(encoded)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	c.handler.ServeHTTP(recorder, request)
	c.called[route] = true
	reply := recorder.Body.Bytes()
	if recorder.Code >= http.StatusBadRequest {
		c.t.Errorf("%s (%s): status %d, so nothing is checked: %s", route, path, recorder.Code, reply)
	}

	for _, id := range []string{senderSID, readerSID, takerSID, askerSID} {
		switch {
		case id == own || !bytes.Contains(reply, []byte(id)):
		case id == senderSID && slices.Contains(showsDispatcher, route):
			c.showed[route] = true
		case !bytes.Contains(withoutStated(reply, id), []byte(id)):
		default:
			c.t.Errorf("%s (%s) shows the session ID %s to %q:\n%s", route, path, id, own, reply)
		}
	}
	return reply
}

// WO-519@v1: the answer without the places where a message states this ID itself: its body and its sender_session_id
// WO-519@v2: only its body now; sender_session_id is the server's to give, so it stays and is checked
func withoutStated(reply []byte, id string) []byte {
	var decoded any
	if json.Unmarshal(reply, &decoded) != nil {
		return reply
	}
	var strip func(any)
	strip = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			var statement struct {
				FromSessionID string `json:"from_session_id"`
			}
			if body, ok := value["body"].(string); ok && value["message_id"] != nil &&
				json.Unmarshal([]byte(body), &statement) == nil && statement.FromSessionID == id {
				delete(value, "body")
			}
			for _, inner := range value {
				strip(inner)
			}
		case []any:
			for _, inner := range value {
				strip(inner)
			}
		}
	}
	strip(decoded)
	rest, err := json.Marshal(decoded)
	if err != nil {
		return reply
	}
	return rest
}

// WO-519@v1: every route of the server, as the sender, the recipient, a second session under the recipient's name and
// a worker of the task protocol call it
func TestNoRouteShowsAnotherParticipantsSessionID(t *testing.T) {
	_, st := newOpenServer(t)
	bridge := &fakeWorkOrderBridge{ref: WorkOrderRef{Project: "check", ID: 1, Title: "check"}}
	handler := NewHandlerWithOptions(st, openTestArtifactStore(t), nil, HandlerOptions{WorkOrders: bridge})
	checker := &routeChecker{t: t, handler: handler, called: map[string]bool{}, showed: map[string]bool{}}
	call := checker.call

	session := func(id, participant string) map[string]any {
		return map[string]any{
			"agent_id": participant, "installation_id": "local", "session_id": id, "participant_id": participant,
			"delivery_mode": "queued_delivery", "session_status": "online",
			"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			"capabilities":     []string{"x"}, "roles": []string{"participant"},
		}
	}
	send := func(id, from, fromID, to, body string) []byte {
		return call("POST /v0/agents/messages/send", "/v0/agents/messages/send", fromID, map[string]any{
			"message_id": id, "sender_session_id": fromID, "sender_participant_id": from,
			"target_participant_id": to, "channel_id": "c1", "body": body,
		})
	}
	inbox := func(id string) []byte {
		return call("GET /v0/agents/sessions/{sessionID}/inbox", "/v0/agents/sessions/"+id+"/inbox", id, nil)
	}
	get := func(message, own string) []byte {
		return call("GET /v0/agents/messages/{messageID}", "/v0/agents/messages/"+message, own, nil)
	}
	deliver := func(message, own string) []byte {
		return call("POST /v0/agents/messages/{messageID}/deliver", "/v0/agents/messages/"+message+"/deliver", own,
			map[string]any{"session_id": own})
	}

	call("GET /healthz", "/healthz", readerSID, nil)
	register := "POST /v0/agents/sessions/register"
	call(register, "/v0/agents/sessions/register", senderSID, session(senderSID, "agent/sender"))
	call(register, "/v0/agents/sessions/register", readerSID, session(readerSID, "agent/reader"))
	heartbeat := "POST /v0/agents/sessions/heartbeat"
	call(heartbeat, "/v0/agents/sessions/heartbeat", senderSID, session(senderSID, "agent/sender"))
	call(heartbeat, "/v0/agents/sessions/heartbeat", readerSID, session(readerSID, "agent/reader"))
	now := time.Now().UTC().Format(time.RFC3339)
	call("POST /v0/channels", "/v0/channels", senderSID,
		map[string]any{"channel_id": "c1", "display_name": "c1", "created_at": now, "updated_at": now})
	call("GET /v0/channels/{channelID}", "/v0/channels/c1", readerSID, nil)

	// a plain message and an answer whose body states its sender's session ID
	send("say", "agent/sender", senderSID, "agent/reader", "What is 17 plus 25?")
	send("answer", "agent/reader", readerSID, "agent/sender",
		`{"kind":"agent_answer","from_session_id":"`+readerSID+`","from_participant_id":"agent/reader","text":"42"}`)
	inbox(readerSID)
	inbox(senderSID)
	get("say", senderSID)
	get("say", readerSID)
	get("answer", senderSID)
	deliver("say", readerSID)
	get("say", senderSID) // after delivery
	get("say", readerSID)
	deliver("answer", senderSID)
	get("answer", readerSID)

	// another session joins under the reader's name and takes a message
	send("late", "agent/sender", senderSID, "agent/reader", "and now?")
	call(register, "/v0/agents/sessions/register", takerSID, session(takerSID, "agent/reader"))
	inbox(takerSID)
	deliver("late", takerSID)
	get("late", senderSID)
	get("late", readerSID)

	// WO-519@v2: a sender and a reader of a message to an asker of an older release learn nothing of its session ID
	asker := session(askerSID, "agent/asker")
	asker["agent_id"] = askerSID
	call(register, "/v0/agents/sessions/register", askerSID, asker)
	send("to-asker", "agent/sender", senderSID, "agent/asker", "ping")
	get("to-asker", senderSID)
	inbox(askerSID)
	deliver("to-asker", askerSID)
	get("to-asker", senderSID)

	// the older task protocol: the sender dispatches, a worker takes the task
	var dispatched dispatchResponse
	reply := call("POST /v0/dispatch", "/v0/dispatch", senderSID, dispatchRequest{
		Title: "check", Task: "Run the check.", Target: "worker.one",
		Sender: dispatchSender{ID: "agent.sender", SessionID: senderSID},
	})
	if err := json.Unmarshal(reply, &dispatched); err != nil || dispatched.ThreadID == "" {
		t.Fatalf("dispatch: %s %v", reply, err)
	}
	thread := "/v0/threads/" + dispatched.ThreadID
	var poll workerPollResponse
	reply = call("POST /v0/workers/poll", "/v0/workers/poll", "", workerPollRequest{WorkerID: "worker.one"})
	if err := json.Unmarshal(reply, &poll); err != nil || poll.Task == nil {
		t.Fatalf("poll: %s %v", reply, err)
	}
	task := poll.Task.Envelope
	call("GET /v0/threads/{threadID}", thread, "", nil)
	call("GET /v0/dispatch/{threadID}/resume", "/v0/dispatch/"+dispatched.ThreadID+"/resume", "", nil)
	call("GET /v0/threads/{threadID}/watch", thread+"/watch", "", nil)

	var claim workerClaimResponse
	reply = call("POST /v0/workers/claim", "/v0/workers/claim", "", workerClaimRequest{
		WorkerID: "worker.one", TaskMessageID: task.MessageID, LeaseSeconds: 300,
		AcceptedEnvelope: sampleAcceptedEnvelope(task, "worker.one", "msg_accepted", "idem_accepted",
			task.SentAt.Add(time.Second)),
	})
	if err := json.Unmarshal(reply, &claim); err != nil || claim.Lease.LeaseID == "" {
		t.Fatalf("claim: %s %v", reply, err)
	}
	lease := "/v0/workers/leases/" + claim.Lease.LeaseID
	call("POST /v0/workers/leases/{leaseID}/renew", lease+"/renew", "", leaseRenewRequest{WorkerID: "worker.one"})
	partial := sampleResultEnvelope(task, "worker.one", "msg_part", "idem_part", task.SentAt.Add(2*time.Second))
	partial.Type = model.MessageTypeTaskResultPart
	call("POST /v0/workers/leases/{leaseID}/partial", lease+"/partial", "",
		leasePartialRequest{WorkerID: "worker.one", ResultEnvelope: partial})
	deadline := time.Now().Add(5 * time.Minute)
	question := sampleAcceptedEnvelope(task, "worker.one", "msg_question", "idem_question", task.SentAt.Add(3*time.Second))
	question.Type, question.Deadline = model.MessageTypeClarifyRequest, &deadline
	question.Payload = []byte(`{"question":"which one?"}`)
	call("POST /v0/workers/leases/{leaseID}/clarifications/request", lease+"/clarifications/request", "",
		clarificationRequestPayload{WorkerID: "worker.one", Request: question})
	answered := question
	answered.MessageID, answered.IdempotencyKey, answered.ReplyTo = "msg_reply", "idem_reply", question.MessageID
	answered.From, answered.To = task.From, []string{"worker.one"}
	answered.Type, answered.Deadline = model.MessageTypeClarifyResponse, nil
	answered.Payload, answered.Security.Nonce = []byte(`{"answer":"one"}`), "nonce_reply"
	call("POST /v0/threads/{threadID}/clarifications/response", thread+"/clarifications/response", "",
		clarificationResponsePayload{Response: answered})
	var stored putArtifactResponse
	reply = call("POST /v0/threads/{threadID}/artifacts", thread+"/artifacts", "", putArtifactRequest{
		ArtifactID: "art_check", Name: "check.log", Kind: "log", ContentType: "text/plain",
		BodyBase64: base64.StdEncoding.EncodeToString([]byte("checked")),
	})
	if err := json.Unmarshal(reply, &stored); err != nil || stored.Manifest.SHA256 == "" {
		t.Fatalf("artifact: %s %v", reply, err)
	}
	call("GET /v0/artifacts/{sha256}", "/v0/artifacts/"+stored.Manifest.SHA256, "", nil)
	call("POST /v0/workers/leases/{leaseID}/complete", lease+"/complete", "", leaseCompleteRequest{
		WorkerID: "worker.one", ResultEnvelope: sampleResultEnvelopeWithTools(task, "worker.one", "msg_done",
			"idem_done", task.SentAt.Add(4*time.Second), "jq"),
	})
	var found struct {
		Capabilities []struct {
			CapabilityID string `json:"capability_id"`
		} `json:"capabilities"`
	}
	reply = call("GET /v0/workers/{workerID}/capabilities", "/v0/workers/worker.one/capabilities", "", nil)
	if err := json.Unmarshal(reply, &found); err != nil || len(found.Capabilities) == 0 {
		t.Fatalf("capabilities: %s %v", reply, err)
	}
	call("POST /v0/workers/{workerID}/capabilities/{capabilityID}/approve",
		"/v0/workers/worker.one/capabilities/"+found.Capabilities[0].CapabilityID+"/approve", "",
		approveCapabilityRequest{ApprovedBy: "agent.sender"})
	more := sampleWorkerTask(dispatched.ThreadID, "msg_more", "idem_more", "worker.one")
	more.SentAt = task.SentAt.Add(5 * time.Second)
	call("POST /v0/threads/{threadID}/messages", thread+"/messages", "", more)
	call("POST /v0/threads/{threadID}/promote", thread+"/promote", "", promoteThreadRequest{
		RequestedBy: "agent.sender", WorkledgerProject: "check",
		Diagnosis: model.Diagnosis{
			Problem: "The check needs a follow-up.", LikelyCause: "A test.",
			ProposedRemediation: []string{"Follow up."}, EvidenceIDs: []string{"art_check"},
			Confidence: model.ConfidenceHigh, Verified: true,
		},
	})
	call("GET /v0/threads/{threadID}/recovery", thread+"/recovery", "", nil)
	call("GET /v0/threads/{threadID}", thread, "", nil)
	created := sampleThread()
	created.ThreadID = "thr_created"
	call("POST /v0/threads", "/v0/threads", "", created)
	intake := sampleThread()
	intake.ThreadID = "thr_intake"
	call("POST /v0/intake/nullbot", "/v0/intake/nullbot", "", nullbotIntakeRequest{
		Thread: intake, InitialTask: sampleEnvelope(intake.ThreadID, "msg_intake", "idem_intake"),
	})

	source, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	registered := regexp.MustCompile(`mux\.HandleFunc\("([^"]+)"`).FindAllSubmatch(source, -1)
	if len(registered) == 0 {
		t.Fatal("no routes found in server.go")
	}
	for _, match := range registered {
		if route := string(match[1]); !checker.called[route] {
			t.Errorf("route %q is not called here: call it as its users do and check what it shows", route)
		}
	}
	for _, route := range showsDispatcher {
		if !checker.showed[route] {
			t.Errorf("%s no longer shows the dispatcher's session ID: take it off the list of exceptions", route)
		}
	}
}
