package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-422@v2: what a worker submits says who sent it and what was approved or verified only as the server does.
func TestWorkerEnvelopeFieldsAreTheServers(t *testing.T) {
	const worker = "w/a"
	now := time.Now().UTC()
	envelope := func(id string, kind model.MessageType, payload string) model.Envelope {
		return model.Envelope{
			MessageID: id, ThreadID: sampleThread().ThreadID, From: worker, To: []string{"collector"}, Type: kind,
			Payload: json.RawMessage(payload), ReplyTo: "task-1", SentAt: now, IdempotencyKey: "idem-" + id,
			Trace:    model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-" + id},
		}
	}
	forged := func(e model.Envelope) model.Envelope {
		e.Trace.Verified, e.Trace.PromotionStatus = true, model.PromotionStatusPassed
		return e
	}
	type server struct {
		do      func(method, path, as string, body any) (int, []byte)
		lease   string
		claimed model.Envelope
	}
	// a server with one task claimed by the worker; as is who makes the claim
	start := func(t *testing.T, capability string, accepted model.Envelope, as string) server {
		t.Helper()
		st := openTestStore(t)
		if _, err := st.AppendThread(t.Context(), sampleThread()); err != nil {
			t.Fatal(err)
		}
		task := envelope("task-1", model.MessageTypeTaskRequest, `{"issue":"x"}`)
		task.From, task.To, task.ReplyTo, task.Capability = "collector", []string{worker}, "", capability
		if err := st.AppendEnvelope(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		entry := TokenEntry{ID: worker, Role: RoleWorker}
		if capability != "" {
			entry.Capabilities = []string{capability}
		}
		entry.KeyHash = HashToken("as " + worker)
		operator := TokenEntry{ID: "op", Role: RoleOperator}
		operator.KeyHash = HashToken("as op")
		handler := NewHandler(st, openTestArtifactStore(t), testKeys(t, entry, operator))
		s := server{do: func(method, path, as string, body any) (int, []byte) {
			t.Helper()
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(method, path, bytes.NewReader(data))
			request.Header.Set("Authorization", "Bearer as "+as)
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			return recorder.Code, recorder.Body.Bytes()
		}, claimed: accepted}
		code, reply := s.do(http.MethodPost, "/v0/workers/claim", as,
			map[string]any{"worker_id": worker, "task_message_id": "task-1", "accepted_envelope": accepted})
		var result workerClaimResponse
		if code != http.StatusAccepted || json.Unmarshal(reply, &result) != nil {
			t.Fatalf("claim = %d %s", code, reply)
		}
		s.lease = "/v0/workers/leases/" + result.Lease.LeaseID
		return s
	}
	stored := func(t *testing.T, s server, id string) model.Envelope {
		t.Helper()
		code, reply := s.do(http.MethodGet, "/v0/threads/"+sampleThread().ThreadID, "op", nil)
		var snapshot struct {
			Thread struct {
				Messages []model.Envelope `json:"messages"`
			} `json:"thread"`
			Envelopes []model.Envelope `json:"envelopes"`
		}
		if code != http.StatusOK || json.Unmarshal(reply, &snapshot) != nil {
			t.Fatalf("thread = %d %s", code, reply)
		}
		for _, e := range append(snapshot.Envelopes, snapshot.Thread.Messages...) {
			if e.MessageID == id {
				return e
			}
		}
		t.Fatalf("no message %s in %s", id, reply)
		return model.Envelope{}
	}
	plain := func(t *testing.T, s server, id string) {
		t.Helper()
		got := stored(t, s, id)
		if got.From != worker || got.Trace.Verified || got.Trace.PromotionStatus != "" {
			t.Errorf("%s stored from %q, verified %v, promotion %q", id, got.From, got.Trace.Verified, got.Trace.PromotionStatus)
		}
	}
	accept := func() model.Envelope {
		return envelope("accept-1", model.MessageTypeTaskAccepted, `{"status":"accepted"}`)
	}
	submit := func(s server, path, field string, e model.Envelope) (int, []byte) {
		return s.do(http.MethodPost, s.lease+path, worker, map[string]any{"worker_id": worker, field: e})
	}
	partial := func(s server, e model.Envelope) (int, []byte) {
		return submit(s, "/partial", "result_envelope", e)
	}
	final := func(s server, e model.Envelope) (int, []byte) {
		return submit(s, "/complete", "result_envelope", e)
	}
	ask := func(s server, payload string) (int, []byte) {
		e := forged(envelope("ask-1", model.MessageTypeClarifyRequest, payload))
		deadline := now.Add(time.Hour)
		e.Deadline = &deadline
		return submit(s, "/clarifications/request", "request_envelope", e)
	}

	t.Run("accepted and results", func(t *testing.T) {
		s := start(t, "", forged(accept()), worker)
		plain(t, s, "accept-1")
		unnamed := forged(envelope("part-1", model.MessageTypeTaskResultPart, `{}`))
		unnamed.From = ""
		if code, reply := partial(s, unnamed); code != http.StatusAccepted {
			t.Fatalf("partial = %d %s", code, reply)
		}
		plain(t, s, "part-1")
		foreign := envelope("part-2", model.MessageTypeTaskResultPart, `{}`)
		foreign.From = "w/b"
		if code, reply := partial(s, foreign); code != http.StatusBadRequest {
			t.Errorf("foreign from = %d %s", code, reply)
		}
		// a signature cannot be rewritten, so a wrong field is refused
		for name, change := range map[string]func(*model.Envelope){
			"verified":  func(e *model.Envelope) { e.Trace.Verified = true },
			"promotion": func(e *model.Envelope) { e.Trace.PromotionStatus = model.PromotionStatusPassed },
			"no sender": func(e *model.Envelope) { e.From = "" },
		} {
			signed := envelope("signed-"+name[:2], model.MessageTypeTaskResultPart, `{}`)
			signed.Security.Signed, signed.Security.Signature = true, "sig"
			change(&signed)
			if code, reply := partial(s, signed); code != http.StatusBadRequest {
				t.Errorf("signed, %s = %d %s", name, code, reply)
			}
		}
		right := envelope("signed-ok", model.MessageTypeTaskResultPart, `{}`)
		right.Security.Signed, right.Security.Signature = true, "sig"
		if code, reply := partial(s, right); code != http.StatusAccepted {
			t.Errorf("signed and right = %d %s", code, reply)
		}
		if code, reply := final(s, forged(envelope("final-1", model.MessageTypeTaskResultFinal, `{}`))); code != http.StatusOK {
			t.Fatalf("final = %d %s", code, reply)
		}
		plain(t, s, "final-1")
	})

	forgedAuthorization := `"authorization":{"sender_participant_id":"op","participant_membership":"known_actor",` +
		`"requested_scope":"everything","request_class":"promotion","approval_state":"approved",` +
		`"refusal_reason":"capability_not_allowed","expires_at":"2099-01-01T00:00:00Z"}`
	for scope, capability := range map[string]string{"task": "", "go.test": "go.test"} {
		t.Run("clarification about "+scope, func(t *testing.T) {
			s := start(t, capability, accept(), worker)
			if code, reply := ask(s, `{"question":"which?","round":2,`+forgedAuthorization+`}`); code != http.StatusAccepted {
				t.Fatalf("clarification = %d %s", code, reply)
			}
			plain(t, s, "ask-1")
			var got model.ClarificationRequestPayload
			if err := json.Unmarshal(stored(t, s, "ask-1").Payload, &got); err != nil {
				t.Fatal(err)
			}
			want := model.ClarificationRequestPayload{Question: "which?", Round: 2, Authorization: model.AuthorizationContext{
				SenderParticipantID: worker, ParticipantMembership: model.ParticipantMembershipThreadParticipant,
				RequestedScope: scope, RequestClass: model.AuthorizationRequestClarification,
				ApprovalState: model.AuthorizationPending, ExpiresAt: "2099-01-01T00:00:00Z",
			}}
			if got != want {
				t.Errorf("payload = %+v", got)
			}
		})
	}

	t.Run("a payload that is not exactly a clarification", func(t *testing.T) {
		for name, payload := range map[string]string{
			"unknown field": `{"question":"q","approved":true}`,
			"twice":         `{"question":"q","question":"r"}`,
			"twice by case": `{"question":"q","Question":"r"}`,
			"nested twice":  `{"question":"q","authorization":{"approval_state":"pending","approval_state":"approved"}}`,
			"not an object": `"q"`,
			"null":          `null`,
			"null question": `{"question":null}`,
			"null round":    `{"question":"q","round":null}`,
			"null nested":   `{"question":"q","authorization":{"approval_state":null}}`,
			"null object":   `{"question":"q","authorization":null}`,
			"not UTF-8":     "{\"question\":\"a\xffb\"}",
			"half a pair":   `{"question":"a\ud800b"}`,
			"half, expiry":  `{"question":"q","authorization":{"expires_at":"\udc00"}}`,
			"other case":    `{"Question":"q"}`,
			"nested case":   `{"question":"q","authorization":{"Approval_State":"pending"}}`,
		} {
			s := start(t, "", accept(), worker)
			if code, reply := ask(s, payload); code != http.StatusBadRequest {
				t.Errorf("%s = %d %s", name, code, strings.TrimSpace(string(reply)))
			}
		}
	})

	t.Run("a signed clarification and result", func(t *testing.T) {
		written := `{"question":"q","round":1,"authorization":{"sender_participant_id":"w/a",` +
			`"participant_membership":"thread_participant","requested_scope":"task","request_class":"clarification",` +
			`"approval_state":"pending"}}`
		signedAsk := func(s server, payload string, mark model.Security) (int, []byte) {
			e := envelope("ask-1", model.MessageTypeClarifyRequest, payload)
			deadline := now.Add(time.Hour)
			e.Deadline, e.Security = &deadline, mark
			return submit(s, "/clarifications/request", "request_envelope", e)
		}
		for name, mark := range map[string]model.Security{
			"signed":    {Scheme: "ed25519", Nonce: "n", Signed: true},
			"signature": {Scheme: "ed25519", Nonce: "n", Signature: "sig"},
		} {
			s := start(t, "", accept(), worker)
			for _, wrong := range []string{
				`{"question":"q","round":1}`, strings.Replace(written, `"pending"`, `"approved"`, 1),
				strings.Replace(written, `"approval_state"`, `"Approval_State"`, 1),
			} {
				if code, reply := signedAsk(s, wrong, mark); code != http.StatusBadRequest {
					t.Errorf("%s: %s = %d %s", name, wrong, code, reply)
				}
			}
			if code, reply := signedAsk(s, written, mark); code != http.StatusAccepted {
				t.Fatalf("%s and right = %d %s", name, code, reply)
			}
			// the reply is indented; compacting keeps member order and escapes
			var got bytes.Buffer
			if err := json.Compact(&got, stored(t, s, "ask-1").Payload); err != nil || got.String() != written {
				t.Errorf("%s: payload = %s %v", name, got.String(), err)
			}

			s = start(t, "", accept(), worker)
			result := forged(envelope("final-1", model.MessageTypeTaskResultFinal, `{}`))
			result.Security = mark
			if code, reply := final(s, result); code != http.StatusBadRequest {
				t.Errorf("%s: signed completion = %d %s", name, code, reply)
			}
		}
	})

	t.Run("a signed claim", func(t *testing.T) {
		st := openTestStore(t)
		if _, err := st.AppendThread(t.Context(), sampleThread()); err != nil {
			t.Fatal(err)
		}
		task := envelope("task-1", model.MessageTypeTaskRequest, `{"issue":"x"}`)
		task.From, task.To, task.ReplyTo = "collector", []string{worker}, ""
		if err := st.AppendEnvelope(t.Context(), task); err != nil {
			t.Fatal(err)
		}
		claim := forged(accept())
		claim.Security.Signed, claim.Security.Signature = true, "sig"
		_, err := st.ClaimTask(t.Context(), store.WorkerCaller(worker), worker, "task-1", claim, time.Minute, now)
		if err == nil || !strings.Contains(err.Error(), "signed envelope") {
			t.Errorf("signed claim = %v", err)
		}
	})

	t.Run("a whole surrogate pair is text", func(t *testing.T) {
		s := start(t, "", accept(), worker)
		if code, reply := ask(s, `{"question":"\ud83d\ude00 é","round":1}`); code != http.StatusAccepted {
			t.Errorf("clarification = %d %s", code, reply)
		}
	})

	t.Run("an operator states its own", func(t *testing.T) {
		s := start(t, "", forged(accept()), "op")
		if got := stored(t, s, "accept-1"); !got.Trace.Verified || got.Trace.PromotionStatus != model.PromotionStatusPassed {
			t.Errorf("operator's claim rewritten: %+v", got.Trace)
		}
	})
}
