package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-413@v2: each call is made twice with the same valid arguments, in an order that keeps them valid:
// with no caller it must be refused for that reason, and with one it must succeed.
func TestStoreCallsRefuseAnEmptyCaller(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	thread := sampleThread()
	if _, err := st.AppendThread(ctx, thread); err != nil {
		t.Fatalf("append thread: %v", err)
	}
	task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "worker-a")
	if err := st.AppendEnvelope(ctx, task); err != nil {
		t.Fatalf("append task: %v", err)
	}
	now := task.SentAt.Add(time.Minute)
	worker := "worker-a"
	session := sampleAgentSessionPayload("sess_a", worker, now.Add(30*time.Minute))
	artifact := model.Artifact{
		ArtifactID: "art_1", Name: "log", Kind: "log", URI: "artifact://sha256/abc",
		SHA256: strings.Repeat("a", 64), SizeBytes: 1, ContentType: "text/plain",
	}
	accepted := sampleAcceptedEnvelope(task, worker, "msg_accepted", "idem_accepted", now)
	part := sampleResultEnvelope(task, worker, "msg_part", "idem_part", now.Add(time.Minute))
	part.Type = model.MessageTypeTaskResultPart
	part.Payload = []byte(`{"sequence":1,"content":"working"}`)
	deadline := now.Add(4 * time.Minute)
	question := model.Envelope{
		MessageID: "msg_question", ThreadID: thread.ThreadID, From: worker, To: []string{task.From},
		Type: model.MessageTypeClarifyRequest, Payload: []byte(`{"question":"which release?"}`),
		ReplyTo: task.MessageID, Deadline: &deadline, SentAt: now.Add(2 * time.Minute), IdempotencyKey: "idem_question",
		Trace: model.Trace{CorrelationID: task.Trace.CorrelationID}, Security: model.Security{Scheme: "ed25519", Nonce: "nonce_q"},
	}
	answer := question
	answer.MessageID, answer.IdempotencyKey, answer.ReplyTo = "msg_answer", "idem_answer", question.MessageID
	answer.From, answer.To, answer.Type = task.From, []string{worker}, model.MessageTypeClarifyResponse
	answer.Payload, answer.Deadline, answer.SentAt = []byte(`{"answer":"v1"}`), nil, now.Add(3*time.Minute)
	result := sampleResultEnvelope(task, worker, "msg_result", "idem_result", now.Add(4*time.Minute))
	var leaseID string

	var called []string
	check := func(name string, call func(Caller) error) {
		called = append(called, name)
		if err := call(Caller{}); !errors.Is(err, ErrNoCaller) {
			t.Errorf("%s with no caller: error = %v, want ErrNoCaller", name, err)
		}
		if err := call(LocalCaller()); err != nil {
			t.Fatalf("%s with a caller and the same arguments: %v", name, err)
		}
	}

	check("RegisterAgentSession", func(c Caller) error {
		_, err := st.RegisterAgentSession(ctx, c, session, model.MessageTypeAgentSessionRegistered, now)
		return err
	})
	if _, err := st.QueueAgentMessage(ctx, AgentMessageInput{
		MessageID: "msg_note", SenderSessionID: "sess_op", SenderParticipantID: "op",
		TargetParticipantID: worker, Body: "hello", TTL: time.Hour,
	}, now); err != nil {
		t.Fatalf("queue message: %v", err)
	}
	check("PeekAgentInbox", func(c Caller) error {
		_, _, err := st.PeekAgentInbox(ctx, c, session.SessionID, now, 10)
		return err
	})
	check("DeliverAgentMessage", func(c Caller) error {
		_, err := st.DeliverAgentMessage(ctx, c, "msg_note", session.SessionID, now)
		return err
	})
	check("MayAddArtifact", func(c Caller) error {
		_, err := st.MayAddArtifact(ctx, c, thread.ThreadID, now)
		return err
	})
	check("AppendArtifact", func(c Caller) error {
		return st.AppendArtifact(ctx, c, thread.ThreadID, artifact, formatTime(now))
	})
	check("MayReadArtifact", func(c Caller) error {
		_, err := st.MayReadArtifact(ctx, c, artifact.SHA256, now)
		return err
	})
	check("PollTask", func(c Caller) error {
		_, err := st.PollTask(ctx, c, worker, nil, now)
		return err
	})
	check("ClaimTask", func(c Caller) error {
		lease, err := st.ClaimTask(ctx, c, worker, task.MessageID, accepted, 10*time.Minute, now)
		if err == nil {
			leaseID = lease.LeaseID
		}
		return err
	})
	check("RenewLease", func(c Caller) error {
		_, err := st.RenewLease(ctx, c, leaseID, worker, 10*time.Minute, now)
		return err
	})
	check("AppendLeaseResultPart", func(c Caller) error {
		return st.AppendLeaseResultPart(ctx, c, leaseID, worker, part, part.SentAt)
	})
	check("AppendClarificationRequest", func(c Caller) error {
		return st.AppendClarificationRequest(ctx, c, leaseID, worker, question, question.SentAt)
	})
	if err := st.AppendClarificationResponse(ctx, thread.ThreadID, answer, answer.SentAt); err != nil {
		t.Fatalf("answer the question: %v", err)
	}
	check("CompleteLease", func(c Caller) error {
		_, err := st.CompleteLease(ctx, c, leaseID, worker, result, result.SentAt)
		return err
	})

	// A new store call that takes a caller has to be added above.
	var declared []string
	storeType := reflect.TypeOf(st)
	for i := range storeType.NumMethod() {
		method := storeType.Method(i)
		if method.Type.NumIn() > 2 && method.Type.In(2) == reflect.TypeOf(Caller{}) {
			declared = append(declared, method.Name)
		}
	}
	slices.Sort(declared)
	slices.Sort(called)
	if !slices.Equal(declared, called) {
		t.Errorf("store calls that take a caller = %v, tested = %v", declared, called)
	}
}

// WO-413@v2: a worker caller without an ID is as empty as no caller.
func TestWorkerCallerNeedsAnID(t *testing.T) {
	if err := WorkerCaller("").require(); !errors.Is(err, ErrNoCaller) {
		t.Errorf("empty worker ID: error = %v, want ErrNoCaller", err)
	}
	for name, caller := range map[string]Caller{
		"worker": WorkerCaller("worker-a"), "operator": OperatorCaller(), "local": LocalCaller(),
	} {
		if err := caller.require(); err != nil {
			t.Errorf("%s caller refused: %v", name, err)
		}
	}
}
