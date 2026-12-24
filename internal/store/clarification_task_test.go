package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// claimedTasks gives each worker its own task in one thread and claims it.
// WO-438: two claimed tasks, so one question can be asked beside another.
func claimedTasks(t *testing.T, workers ...string) (*Store, model.Thread, map[string]model.Envelope, map[string]Lease) {
	t.Helper()
	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}
	tasks, leases := map[string]model.Envelope{}, map[string]Lease{}
	for _, worker := range workers {
		task := sampleWorkerTask(thread.ThreadID, "task_"+worker, "idem_task_"+worker, worker)
		if err := st.AppendEnvelope(t.Context(), task); err != nil {
			t.Fatalf("AppendEnvelope() error = %v", err)
		}
		now := task.SentAt.Add(time.Minute)
		accepted := sampleAcceptedEnvelope(task, worker, "accepted_"+worker, "idem_accepted_"+worker, now)
		lease, err := st.ClaimTask(t.Context(), WorkerCaller(worker), worker, task.MessageID, accepted, 10*time.Minute, now)
		if err != nil {
			t.Fatalf("ClaimTask(%s) error = %v", worker, err)
		}
		tasks[worker], leases[worker] = task, lease
	}
	return st, thread, tasks, leases
}

// WO-438: builds a clarification request for a task.
func question(task model.Envelope, worker, id, payload string, sent, deadline time.Time) model.Envelope {
	return model.Envelope{
		MessageID: id, ThreadID: task.ThreadID, From: worker, To: []string{task.From},
		Type: model.MessageTypeClarifyRequest, Payload: json.RawMessage(payload), ReplyTo: task.MessageID,
		Deadline: &deadline, SentAt: sent, IdempotencyKey: "idem_" + id,
		Trace:    model.Trace{CorrelationID: task.Trace.CorrelationID},
		Security: model.Security{Scheme: "ed25519", Nonce: "nonce_" + id},
	}
}

const askedWell = `{"question":"which release?","round":1}`

// WO-438: a question blocks the task it was asked under and no other
func TestQuestionBlocksItsOwnTaskOnly(t *testing.T) {
	st, thread, tasks, leases := claimedTasks(t, "w.a", "w.b")
	now := tasks["w.a"].SentAt.Add(2 * time.Minute)
	ask := func(worker, id string, deadline time.Time, at time.Time) error {
		request := question(tasks[worker], worker, id, askedWell, at, deadline)
		return st.AppendClarificationRequest(t.Context(), WorkerCaller(worker), leases[worker].LeaseID, worker, request, at)
	}
	finish := func(worker string, at time.Time) error {
		result := sampleResultEnvelope(tasks[worker], worker, "result_"+worker, "idem_result_"+worker, at)
		_, err := st.CompleteLease(t.Context(), WorkerCaller(worker), leases[worker].LeaseID, worker, result, at)
		return err
	}

	if err := ask("w.a", "q_past", now, now); err == nil {
		t.Errorf("a question whose deadline is not in the future was stored")
	}
	if err := ask("w.a", "q_a", now.Add(time.Minute), now); err != nil {
		t.Fatalf("ask(a) error = %v", err)
	}
	// long after its deadline it still blocks its own task, and nobody else's
	later := now.Add(3 * time.Minute)
	if err := ask("w.a", "q_a2", later.Add(time.Minute), later); !errors.Is(err, ErrClarificationPending) {
		t.Errorf("second question on the same task = %v, want %v", err, ErrClarificationPending)
	}
	if err := ask("w.b", "q_b", later.Add(time.Minute), later); err != nil {
		t.Fatalf("ask(b) while a's question is open = %v", err)
	}
	if err := finish("w.a", later); !errors.Is(err, ErrClarificationPending) {
		t.Errorf("finish(a) = %v, want %v", err, ErrClarificationPending)
	}

	// the reply finds its question by reply_to, although another task's is older
	reply := model.Envelope{
		MessageID: "answer_b", ThreadID: thread.ThreadID, From: tasks["w.b"].From, To: []string{"w.b"},
		Type: model.MessageTypeClarifyResponse, Payload: json.RawMessage(`{"answer":"v1"}`), ReplyTo: "q_b",
		SentAt: later, IdempotencyKey: "idem_answer_b", Trace: model.Trace{CorrelationID: tasks["w.b"].Trace.CorrelationID},
		Security: model.Security{Scheme: "ed25519", Nonce: "nonce_answer_b"},
	}
	if err := st.AppendClarificationResponse(t.Context(), thread.ThreadID, reply, later); err != nil {
		t.Fatalf("AppendClarificationResponse() error = %v", err)
	}
	if err := finish("w.b", later); err != nil {
		t.Errorf("finish(b) while a's question is open = %v", err)
	}
}

// WO-438: a worker's question has text and a round
func TestWorkerQuestionIsValidated(t *testing.T) {
	st, _, tasks, leases := claimedTasks(t, "w.a")
	now := tasks["w.a"].SentAt.Add(2 * time.Minute)
	for name, payload := range map[string]string{
		"empty":       `{}`,
		"no question": `{"question":" ","round":1}`,
		"no round":    `{"question":"which?"}`,
		"bad expiry":  `{"question":"which?","round":1,"authorization":{"expires_at":"soon"}}`,
	} {
		request := question(tasks["w.a"], "w.a", "q_"+name[:2]+name[len(name)-2:], payload, now, now.Add(time.Minute))
		err := st.AppendClarificationRequest(t.Context(), WorkerCaller("w.a"), leases["w.a"].LeaseID, "w.a", request, now)
		if err == nil {
			t.Errorf("%s: %s was stored", name, payload)
		}
	}
}

// WO-438: what a worker submits decodes to exactly what it says
func TestWorkerPayloadsDecodeExactly(t *testing.T) {
	st, _, tasks, leases := claimedTasks(t, "w.a")
	now := tasks["w.a"].SentAt.Add(2 * time.Minute)
	for name, payload := range map[string]string{
		"repeated field":   `{"status":"failed","status":"done"}`,
		"repeated by case": `{"status":"failed","Status":"done"}`,
		"name in capitals": `{"Tools_Used":["docker"]}`,
		"wrong type":       `{"tools_used":"docker"}`,
		"half a surrogate": `{"summary":"` + "\\" + `ud800"}`,
		"not UTF-8":        "{\"summary\":\"\xff\"}",
		// the escape is judged as written: a real U+FFFD elsewhere excuses nothing
		"half beside one":  `{"summary":"` + "�" + `","extra":"` + "\\" + `ud800"}`,
		"second half only": `{"extra":"` + "\\" + `udc00"}`,
		"half then letter": `{"extra":"` + "\\" + `ud800x"}`,
		"half as a name":   `{"` + "\\" + `ud800":1}`,
	} {
		result := sampleResultEnvelope(tasks["w.a"], "w.a", "bad_"+name[:3]+name[len(name)-3:], "idem_"+name, now)
		result.Payload = json.RawMessage(payload)
		if _, err := st.CompleteLease(t.Context(), WorkerCaller("w.a"), leases["w.a"].LeaseID, "w.a", result, now); err == nil {
			t.Fatalf("%s: %q completed the task", name, payload)
		}
	}
	// a replacement character that the worker wrote is text like any other
	result := sampleResultEnvelope(tasks["w.a"], "w.a", "good", "idem_good", now)
	result.Payload = json.RawMessage(`{"status":"done","summary":"log held ` + "�" + `","extra":{"n":null,"big":1e400,"pair":"` + "\\" + `ud83d` + "\\" + `ude00",` +
		`"text":"` + "\\\\" + `ud800"}}`)
	if _, err := st.CompleteLease(t.Context(), WorkerCaller("w.a"), leases["w.a"].LeaseID, "w.a", result, now); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}
}
