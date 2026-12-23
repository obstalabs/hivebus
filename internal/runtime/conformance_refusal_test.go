package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/conformance"
)

// WO-426: what 0.4.0 changed on the agent routes is pinned against the real runtime
func TestRuntimeAnswersNewInThisContractMatchItsFixtures(t *testing.T) {
	if conformance.Version != "0.4.0" {
		t.Errorf("conformance.Version = %q, want 0.4.0", conformance.Version)
	}

	st := openTestStore(t)
	keys := testKeys(t,
		TokenEntry{ID: "nr-participant-1", KeyHash: HashToken("sender"), Role: RoleWorker},
		TokenEntry{ID: "nr-participant-2", KeyHash: HashToken("holder"), Role: RoleWorker,
			Handles: []HandleGrant{{Handle: "architect", Repository: "neurorouter-pro"}}},
		TokenEntry{ID: "op", KeyHash: HashToken("op"), Role: RoleOperator})
	now := time.Date(2026, 1, 1, 0, 0, 30, 0, time.UTC)
	handler := NewHandlerWithOptions(st, openTestArtifactStore(t), keys, HandlerOptions{
		Now: func() time.Time { return now },
	})
	post := func(path, token string, value any) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(marshalJSON(t, value)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	check := func(route conformance.Route, status int, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != status {
			t.Errorf("%s: status = %d, body = %s", route, rec.Code, rec.Body.String())
			return
		}
		if err := conformance.CompareBytes(route, rec.Body.Bytes()); err != nil {
			t.Errorf("%v\nbody: %s", err, rec.Body.String())
		}
	}

	session := conformanceAgentSessionPayload()
	session.SessionID = "nr-session-1"
	session.ParticipantID = "nr-participant-1"
	session.Handle, session.Repository = "", ""
	if rec := post("/v0/agents/sessions/register", "sender", session); rec.Code != http.StatusCreated {
		t.Fatalf("register status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// unknown, and another participant's, read the same
	unknown := session
	unknown.SessionID = "nr-session-9"
	check("agents.sessions.unknown", http.StatusNotFound,
		post("/v0/agents/sessions/heartbeat", "sender", unknown))
	theirs := session
	theirs.ParticipantID = "nr-participant-2"
	check("agents.sessions.unknown", http.StatusNotFound,
		post("/v0/agents/sessions/heartbeat", "holder", theirs))
	check("agents.messages.unknown", http.StatusNotFound,
		post("/v0/agents/messages/hbm-9/deliver", "sender", deliverAgentMessageRequest{SessionID: "nr-session-1"}))

	// a handle's holder with no live session still receives
	sent := post("/v0/agents/messages/send", "op", sendAgentMessageRequest{
		MessageID:           "hbm-3",
		SenderSessionID:     "nr-session-1",
		SenderParticipantID: "nr-participant-1",
		TargetHandle:        "architect",
		Repository:          "neurorouter-pro",
		Body:                "which work order are you on?",
		TTLSeconds:          600,
	})
	var reply struct {
		Message json.RawMessage `json:"message"`
	}
	if err := json.Unmarshal(sent.Body.Bytes(), &reply); err != nil || sent.Code != http.StatusCreated {
		t.Fatalf("send by handle: status = %d, body = %s, error = %v", sent.Code, sent.Body.String(), err)
	}
	if err := conformance.CompareBytes("agents.messages.send_by_handle_away", reply.Message); err != nil {
		t.Errorf("%v", err)
	}
}
