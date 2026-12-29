package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-433@v2: rounds of each size, not one: a refusal for a locked database comes and goes
const togetherRounds = 20

// WO-433@v2: sends the requests at once and fails on any reply that is not the wanted one
func together(t *testing.T, label string, want int, requests []func() *httptest.ResponseRecorder) []string {
	t.Helper()
	replies := make([]string, len(requests))
	codes := make([]int, len(requests))
	start := make(chan struct{})
	var group sync.WaitGroup
	for i, request := range requests {
		group.Go(func() {
			<-start
			rec := request()
			codes[i], replies[i] = rec.Code, rec.Body.String()
		})
	}
	close(start)
	group.Wait()
	for i, code := range codes {
		if code != want {
			t.Fatalf("%s, %d at once: %d %s", label, len(requests), code, strings.Join(strings.Fields(replies[i]), " "))
		}
	}
	return replies
}

// WO-433@v2: every write an agent or a worker makes succeeds when others write at the same moment
func TestWritesAtTheSameMoment(t *testing.T) {
	handler, _, _ := newUploadHandler(t)
	now := time.Now().UTC().Truncate(time.Second)
	for _, size := range []int{2, 4, 8, 16} {
		for round := range togetherRounds {
			tag := fmt.Sprintf("%d_%d", size, round)
			requests := func(build func(i int) (string, string, any)) []func() *httptest.ResponseRecorder {
				out := make([]func() *httptest.ResponseRecorder, size)
				for i := range out {
					target, token, body := build(i)
					data := marshalJSON(t, body)
					out[i] = func() *httptest.ResponseRecorder {
						return serveAs(handler, http.MethodPost, target, token, data)
					}
				}
				return out
			}
			session := func(i int) model.AgentSessionPayload {
				return model.AgentSessionPayload{
					AgentID: fmt.Sprintf("a%s_%d", tag, i), InstallationID: "local",
					SessionID: fmt.Sprintf("s%s_%d", tag, i), ParticipantID: fmt.Sprintf("a%s_%d", tag, i),
					DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
					LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
				}
			}
			together(t, "join", http.StatusCreated, requests(func(i int) (string, string, any) {
				return "/v0/agents/sessions/register", "worker-secret", session(i)
			}))
			together(t, "heartbeat", http.StatusOK, requests(func(i int) (string, string, any) {
				return "/v0/agents/sessions/heartbeat", "worker-secret", session(i)
			}))
			together(t, "send", http.StatusCreated, requests(func(i int) (string, string, any) {
				return "/v0/agents/messages/send", "operator-secret", sendAgentMessageRequest{
					MessageID: fmt.Sprintf("m%s_%d", tag, i), SenderSessionID: fmt.Sprintf("s%s_%d", tag, i),
					SenderParticipantID: fmt.Sprintf("a%s_%d", tag, i),
					TargetParticipantID: fmt.Sprintf("a%s_%d", tag, i), Body: "text",
				}
			}))
			together(t, "acknowledge", http.StatusOK, requests(func(i int) (string, string, any) {
				return fmt.Sprintf("/v0/agents/messages/m%s_%d/deliver", tag, i), "worker-secret",
					deliverAgentMessageRequest{SessionID: fmt.Sprintf("s%s_%d", tag, i)}
			}))

			bus := newTaskBus(t, handler)
			tasks := make([]model.Envelope, size)
			for i := range tasks {
				worker := fmt.Sprintf("w%s_%d", tag, i)
				tasks[i] = sampleWorkerTask("thr_"+worker, "msg_"+worker, "idem_"+worker, worker)
				bus.send(tasks[i])
			}
			claimed := together(t, "claim", http.StatusAccepted, requests(func(i int) (string, string, any) {
				task := tasks[i]
				worker := fmt.Sprintf("w%s_%d", tag, i)
				return "/v0/workers/claim", "worker-secret", workerClaimRequest{
					WorkerID: worker, TaskMessageID: task.MessageID, LeaseSeconds: 300,
					AcceptedEnvelope: sampleAcceptedEnvelope(task, worker, "acc_"+worker, "idem_acc_"+worker,
						task.SentAt.Add(time.Minute)),
				}
			}))
			leases := make([]string, size)
			for i, reply := range claimed {
				var response workerClaimResponse
				if err := json.Unmarshal([]byte(reply), &response); err != nil {
					t.Fatal(err)
				}
				leases[i] = response.Lease.LeaseID
			}
			// half ask a question first, the others finish
			together(t, "clarification", http.StatusAccepted, requests(func(i int) (string, string, any) {
				task := tasks[i]
				worker := fmt.Sprintf("w%s_%d", tag, i)
				deadline := now.Add(time.Hour)
				return "/v0/workers/leases/" + leases[i] + "/clarifications/request", "worker-secret",
					clarificationRequestPayload{WorkerID: worker, Request: model.Envelope{
						MessageID: "ask_" + worker, ThreadID: task.ThreadID, From: worker, To: []string{task.From},
						Type: model.MessageTypeClarifyRequest, Payload: []byte(`{"question":"which?"}`),
						ReplyTo: task.MessageID, Deadline: &deadline, SentAt: task.SentAt.Add(90 * time.Second),
						IdempotencyKey: "idem_ask_" + worker,
						Trace:          model.Trace{CorrelationID: task.Trace.CorrelationID},
						Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_ask_" + worker},
					}}
			}))
			for i := range tasks {
				worker := fmt.Sprintf("x%s_%d", tag, i)
				tasks[i] = sampleWorkerTask("thr_"+worker, "msg_"+worker, "idem_"+worker, worker)
				bus.send(tasks[i])
				rec := serveAs(handler, http.MethodPost, "/v0/workers/claim", "worker-secret", marshalJSON(t,
					workerClaimRequest{WorkerID: worker, TaskMessageID: "msg_" + worker, LeaseSeconds: 300,
						AcceptedEnvelope: sampleAcceptedEnvelope(tasks[i], worker, "acc_"+worker, "idem_acc_"+worker,
							tasks[i].SentAt.Add(time.Minute))}))
				var response workerClaimResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != http.StatusAccepted {
					t.Fatalf("claim = %d %s", rec.Code, rec.Body)
				}
				leases[i] = response.Lease.LeaseID
			}
			together(t, "complete", http.StatusOK, requests(func(i int) (string, string, any) {
				task := tasks[i]
				worker := fmt.Sprintf("x%s_%d", tag, i)
				return "/v0/workers/leases/" + leases[i] + "/complete", "worker-secret", leaseCompleteRequest{
					WorkerID: worker, ResultEnvelope: sampleResultEnvelope(task, worker, "res_"+worker, "idem_res_"+worker,
						task.SentAt.Add(2*time.Minute)),
				}
			}))
		}
	}
}
