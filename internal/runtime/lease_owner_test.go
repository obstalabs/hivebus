package runtime

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-416@v2: a running server with one task for alice, and one request for each lease operation.
type leaseBus struct {
	sessionBus
	task model.Envelope
}

// WO-416@v2: the leased routes, each with a request a given worker would make.
var leaseOperations = []struct {
	verb string
	code int
	body func(t *testing.T, task model.Envelope, worker string) string
}{
	{"renew", http.StatusOK, func(t *testing.T, _ model.Envelope, worker string) string {
		return string(marshalJSON(t, leaseRenewRequest{WorkerID: worker, LeaseSeconds: 300}))
	}},
	{"partial", http.StatusAccepted, func(t *testing.T, task model.Envelope, worker string) string {
		part := sampleResultEnvelope(task, worker, "msg_part", "idem_part", task.SentAt.Add(time.Minute))
		part.Type = model.MessageTypeTaskResultPart
		return string(marshalJSON(t, leasePartialRequest{WorkerID: worker, ResultEnvelope: part}))
	}},
	{"clarifications/request", http.StatusAccepted, func(t *testing.T, task model.Envelope, worker string) string {
		deadline := time.Now().UTC().Add(5 * time.Minute)
		question := sampleResultEnvelope(task, worker, "msg_ask", "idem_ask", time.Now().UTC().Add(-time.Minute))
		question.Type = model.MessageTypeClarifyRequest
		question.Payload = json.RawMessage(`{"question":"which release?","round":1}`)
		question.Deadline = &deadline
		return string(marshalJSON(t, clarificationRequestPayload{WorkerID: worker, Request: question}))
	}},
	{"complete", http.StatusOK, func(t *testing.T, task model.Envelope, worker string) string {
		result := sampleResultEnvelope(task, worker, "msg_done", "idem_done", task.SentAt.Add(2*time.Minute))
		return string(marshalJSON(t, leaseCompleteRequest{WorkerID: worker, ResultEnvelope: result}))
	}},
}

// WO-416@v2: a bus with one task two workers could ask for.
func newLeaseBus(t *testing.T) leaseBus {
	t.Helper()
	b := leaseBus{sessionBus: newSessionBus(t)}
	thread := sampleThread()
	if code, body := b.do("op", http.MethodPost, "/v0/threads", string(marshalJSON(t, thread))); code != http.StatusCreated {
		t.Fatalf("thread = %d: %s", code, body)
	}
	b.task = sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "alice")
	path := "/v0/threads/" + thread.ThreadID + "/messages"
	if code, body := b.do("op", http.MethodPost, path, string(marshalJSON(t, b.task))); code != http.StatusAccepted {
		t.Fatalf("task = %d: %s", code, body)
	}
	return b
}

// WO-416@v2: claims the task with one token for a named worker.
func (b leaseBus) claim(as, worker string) (int, string) {
	accepted := sampleAcceptedEnvelope(b.task, worker, "msg_accepted", "idem_accepted", b.task.SentAt.Add(time.Second))
	return b.do(as, http.MethodPost, "/v0/workers/claim", string(marshalJSON(b.t, workerClaimRequest{
		WorkerID: worker, TaskMessageID: b.task.MessageID, AcceptedEnvelope: accepted, LeaseSeconds: 120,
	})))
}

// WO-416@v2: calls one lease action with one token.
func (b leaseBus) lease(as, verb, leaseID, body string) (int, string) {
	return b.do(as, http.MethodPost, "/v0/workers/leases/"+leaseID+"/"+verb, body)
}

// WO-416@v2: design points 1 and 9, one subtest for each route and check.
func TestLeaseRoutesActOnlyForTheToken(t *testing.T) {
	const held = "msg_accepted" // a lease takes its ID from the acceptance

	t.Run("POST workers/poll participant_name", func(t *testing.T) {
		b := newLeaseBus(t)
		poll := `{"worker_id":"alice"}`
		if code, body := b.do("bob", http.MethodPost, "/v0/workers/poll", poll); code != http.StatusForbidden {
			t.Errorf("bob polled as alice = %d: %s", code, body)
		}
		if code, body := b.do("alice", http.MethodPost, "/v0/workers/poll", poll); code != http.StatusOK {
			t.Errorf("alice's poll = %d: %s", code, body)
		}
	})

	t.Run("POST workers/claim participant_name", func(t *testing.T) {
		b := newLeaseBus(t)
		if code, body := b.claim("bob", "alice"); code != http.StatusForbidden {
			t.Errorf("bob claimed as alice = %d: %s", code, body)
		}
		if code, body := b.claim("alice", "alice"); code != http.StatusAccepted {
			t.Errorf("alice's claim = %d: %s", code, body)
		}
	})

	for _, op := range leaseOperations {
		t.Run("POST leases/"+op.verb+" participant_name", func(t *testing.T) {
			b := newLeaseBus(t)
			if code, body := b.claim("alice", "alice"); code != http.StatusAccepted {
				t.Fatalf("claim = %d: %s", code, body)
			}
			// a busy poll shows the held lease, so a refusal that wrote anything to it would show
			_, before := b.do("alice", http.MethodPost, "/v0/workers/poll", `{"worker_id":"alice"}`)
			if code, body := b.lease("bob", op.verb, held, op.body(t, b.task, "alice")); code != http.StatusForbidden {
				t.Errorf("bob acted as alice = %d: %s", code, body)
			}
			if _, after := b.do("alice", http.MethodPost, "/v0/workers/poll", `{"worker_id":"alice"}`); after != before {
				t.Errorf("the refused request changed the lease: %s, was %s", after, before)
			}
			if code, body := b.lease("alice", op.verb, held, op.body(t, b.task, "alice")); code != op.code {
				t.Errorf("alice on her lease = %d: %s", code, body)
			}
		})

		t.Run("POST leases/"+op.verb+" lease_owner", func(t *testing.T) {
			b := newLeaseBus(t)
			if code, body := b.claim("alice", "alice"); code != http.StatusAccepted {
				t.Fatalf("claim = %d: %s", code, body)
			}
			unknownCode, unknown := b.lease("bob", op.verb, "msg_none", op.body(t, b.task, "bob"))
			if unknownCode != http.StatusNotFound {
				t.Errorf("unknown lease = %d: %s", unknownCode, unknown)
			}
			others := func(state, as string) {
				if code, body := b.lease(as, op.verb, held, op.body(t, b.task, "bob")); code != unknownCode || body != unknown {
					t.Errorf("%s by %s = %d %s, unknown = %d %s", state, as, code, body, unknownCode, unknown)
				}
			}
			others("another's active lease", "bob")
			others("another worker's lease", "op")
			done := leaseOperations[len(leaseOperations)-1]
			if code, body := b.lease("alice", done.verb, held, done.body(t, b.task, "alice")); code != done.code {
				t.Fatalf("alice completing = %d: %s", code, body)
			}
			others("another's finished lease", "bob")
		})
	}
}
