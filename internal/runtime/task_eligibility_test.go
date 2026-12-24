package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-420@v2: a task goes only to a worker that every selector it names admits, at poll and at claim alike.
func TestTaskEligibility(t *testing.T) {
	const a, b = "w/a", "w/b"
	task := func(to []string, recipient, capability string) model.Envelope {
		return model.Envelope{
			MessageID: "task-1", ThreadID: sampleThread().ThreadID, From: "collector", To: to, Recipient: recipient,
			Capability: capability, Type: model.MessageTypeTaskRequest, Payload: json.RawMessage(`{"issue":"x"}`),
			SentAt: time.Now().UTC(), IdempotencyKey: "idem-1", Trace: model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n"},
		}
	}
	broadcast := func(envelope model.Envelope) model.Envelope {
		envelope.To, envelope.Scope = nil, model.ScopeBroadcast
		return envelope
	}
	// each worker holds what the case gives it in the token file
	serve := func(t *testing.T, envelope model.Envelope, holds map[string][]string, auth bool) func(string, any, string) (int, []byte) {
		t.Helper()
		st := openTestStore(t)
		if _, err := st.AppendThread(t.Context(), sampleThread()); err != nil {
			t.Fatal(err)
		}
		if err := st.AppendEnvelope(t.Context(), envelope); err != nil {
			t.Fatal(err)
		}
		var keys *KeyStore
		if auth {
			var entries []TokenEntry
			for _, id := range []string{a, b} {
				entry := TokenEntry{ID: id, Role: RoleWorker, Capabilities: holds[id]}
				entry.KeyHash = HashToken("as " + id)
				entries = append(entries, entry)
			}
			operator := TokenEntry{ID: "op", Role: RoleOperator}
			operator.KeyHash = HashToken("as op")
			keys = testKeys(t, append(entries, operator)...)
		}
		handler := NewHandler(st, openTestArtifactStore(t), keys)
		return func(path string, body any, as string) (int, []byte) {
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
			request.Header.Set("Authorization", "Bearer as "+as)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			return recorder.Code, recorder.Body.Bytes()
		}
	}
	type call = func(string, any, string) (int, []byte)
	poll := func(t *testing.T, do call, id string, states ...string) string {
		t.Helper()
		code, reply := do("/v0/workers/poll", map[string]any{"worker_id": id, "capabilities": states}, id)
		var result workerPollResponse
		if code != http.StatusOK || json.Unmarshal(reply, &result) != nil {
			t.Fatalf("poll = %d %s", code, reply)
		}
		return result.Status
	}
	claim := func(do call, id, taskID string, envelope model.Envelope) (int, []byte) {
		accepted := envelope
		accepted.MessageID, accepted.From, accepted.To = "accept-"+id[2:], id, []string{envelope.From}
		accepted.Recipient, accepted.Capability, accepted.ReplyTo = "", "", taskID
		accepted.Scope = ""
		accepted.Type, accepted.IdempotencyKey = model.MessageTypeTaskAccepted, "idem-accept-"+id[2:]
		accepted.Payload, accepted.Security.Nonce = json.RawMessage(`{"status":"accepted"}`), "n-"+id[2:]
		return do("/v0/workers/claim",
			map[string]any{"worker_id": id, "task_message_id": taskID, "accepted_envelope": accepted}, id)
	}

	c := []string{"c"}
	for name, tc := range map[string]struct {
		envelope model.Envelope
		holds    map[string][]string
		admits   map[string]bool
	}{
		"to":                               {task([]string{a}, "", ""), nil, map[string]bool{a: true, b: false}},
		"recipient":                        {task(nil, a, ""), nil, map[string]bool{a: true, b: false}},
		"recipient and another to":         {task([]string{b}, a, ""), nil, map[string]bool{a: false, b: false}},
		"capability":                       {task(nil, "", "c"), map[string][]string{a: c}, map[string]bool{a: true, b: false}},
		"to without the capability":        {task([]string{a}, "", "c"), map[string][]string{b: c}, map[string]bool{a: false, b: false}},
		"recipient and capability":         {task(nil, a, "c"), map[string][]string{a: c, b: c}, map[string]bool{a: true, b: false}},
		"recipient without the capability": {task(nil, a, "c"), map[string][]string{b: c}, map[string]bool{a: false, b: false}},
		"no selector":                      {broadcast(task([]string{"x"}, "", "")), map[string][]string{a: c, b: c}, map[string]bool{a: false, b: false}},
	} {
		for id, admitted := range tc.admits {
			t.Run(name+"/"+id, func(t *testing.T) {
				do := serve(t, tc.envelope, tc.holds, true)
				// what a worker says it can do grants nothing
				want := map[bool]string{true: "available", false: "idle"}[admitted]
				if got := poll(t, do, id); got != want {
					t.Errorf("poll = %s, want %s", got, want)
				}
				if !admitted {
					if got := poll(t, do, id, "c"); got != "idle" {
						t.Errorf("poll stating the capability = %s, want idle", got)
					}
					code, reply := claim(do, id, "task-1", tc.envelope)
					unknownCode, unknown := claim(do, id, "task-none", tc.envelope)
					if code != http.StatusNotFound || code != unknownCode || !bytes.Equal(reply, unknown) {
						t.Errorf("claim = %d %s, want as unknown: %d %s", code, reply, unknownCode, unknown)
					}
					return
				}
				if code, reply := claim(do, id, "task-1", tc.envelope); code != http.StatusAccepted {
					t.Errorf("claim = %d %s", code, reply)
				}
			})
		}
	}

	t.Run("a stated list only narrows", func(t *testing.T) {
		envelope := task(nil, "", "c")
		do := serve(t, envelope, map[string][]string{a: c}, true)
		if got := poll(t, do, a, "other"); got != "idle" {
			t.Errorf("poll stating another = %s, want idle", got)
		}
		if got := poll(t, do, a, "c", "other"); got != "available" {
			t.Errorf("poll stating it = %s, want available", got)
		}
	})

	t.Run("an omitted or empty list narrows nothing", func(t *testing.T) {
		do := serve(t, task(nil, "", "c"), map[string][]string{a: c}, true)
		for name, body := range map[string]map[string]any{
			"omitted": {"worker_id": a}, "empty": {"worker_id": a, "capabilities": []string{}},
		} {
			code, reply := do("/v0/workers/poll", body, a)
			var result workerPollResponse
			if code != http.StatusOK || json.Unmarshal(reply, &result) != nil || result.Status != "available" {
				t.Errorf("%s: poll = %d %s", name, code, reply)
			}
		}
	})

	// an operator polling or claiming for a worker is held to what that worker holds
	t.Run("an operator acting for a worker", func(t *testing.T) {
		envelope := task(nil, "", "c")
		do := serve(t, envelope, map[string][]string{a: c}, true)
		asOperator := func(path string, body any, _ string) (int, []byte) { return do(path, body, "op") }
		if got := poll(t, asOperator, b, "c"); got != "idle" {
			t.Errorf("poll for a worker without it = %s, want idle", got)
		}
		if code, reply := claim(asOperator, b, "task-1", envelope); code != http.StatusNotFound {
			t.Errorf("claim for a worker without it = %d %s", code, reply)
		}
		if got := poll(t, asOperator, a); got != "available" {
			t.Errorf("poll for the worker with it = %s, want available", got)
		}
		if code, reply := claim(asOperator, a, "task-1", envelope); code != http.StatusAccepted {
			t.Errorf("claim for the worker with it = %d %s", code, reply)
		}
	})

	// eligibility is settled before anything else about the task is said
	t.Run("refused before the rest is looked at", func(t *testing.T) {
		envelope := task([]string{a}, "", "")
		do := serve(t, envelope, nil, true)
		unknownCode, unknown := claim(do, b, "task-none", envelope)
		other := envelope
		other.ThreadID = "another-thread" // the acceptance does not fit the task
		for name, sent := range map[string]model.Envelope{"a misfit": other, "after it was claimed": envelope} {
			if name == "after it was claimed" {
				if code, reply := claim(do, a, "task-1", envelope); code != http.StatusAccepted {
					t.Fatalf("claim by the named worker = %d %s", code, reply)
				}
			}
			if code, reply := claim(do, b, "task-1", sent); code != unknownCode || !bytes.Equal(reply, unknown) {
				t.Errorf("%s: claim = %d %s, want as unknown", name, code, reply)
			}
		}
	})

	t.Run("auth off", func(t *testing.T) {
		envelope := task(nil, "", "c")
		do := serve(t, envelope, nil, false)
		if got := poll(t, do, a); got != "idle" {
			t.Errorf("poll stating nothing = %s, want idle", got)
		}
		if got := poll(t, do, a, "c"); got != "available" {
			t.Errorf("poll stating it = %s, want available", got)
		}
		if code, reply := claim(do, a, "task-1", envelope); code != http.StatusAccepted {
			t.Errorf("claim states no capability = %d %s", code, reply)
		}
		named := task(nil, a, "")
		do = serve(t, named, nil, false)
		if code, reply := claim(do, b, "task-1", named); code != http.StatusNotFound {
			t.Errorf("claim of a task naming another = %d %s", code, reply)
		}
	})
}
