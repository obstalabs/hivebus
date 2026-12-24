package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-421@v2: a send by handle goes to the participant the token file names, whoever claims the handle or is live.
func TestHandlesResolveFromTheTokenFile(t *testing.T) {
	const one, two, claimer, op = "w/one", "w/two", "w/claimer", "op"
	entry := func(id string, handles ...HandleGrant) TokenEntry {
		e := TokenEntry{ID: id, Role: RoleWorker, Handles: handles}
		e.KeyHash = HashToken("as " + id)
		if id == op {
			e.Role = RoleOperator
		}
		return e
	}
	st := openTestStore(t)
	rotated := entry(one, HandleGrant{Handle: "reviewer", Repository: "repo-a"}, HandleGrant{Handle: "solo"})
	rotated.KeyHash = HashToken("second key of one")
	keys := testKeys(t, rotated,
		entry(one, HandleGrant{Handle: "reviewer", Repository: "repo-a"}, HandleGrant{Handle: "solo"}),
		entry(two, HandleGrant{Handle: "reviewer", Repository: "repo-b"}),
		entry(claimer), entry(op))
	handler := NewHandler(st, openTestArtifactStore(t), keys)

	call := func(handler http.Handler, path, as string, body map[string]any) (int, []byte) {
		t.Helper()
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
	register := func(id, session, handle, repository string) {
		t.Helper()
		code, reply := call(handler, "/v0/agents/sessions/register", id, map[string]any{
			"agent_id": "agent", "participant_id": id, "session_id": session, "installation_id": "i",
			"handle": handle, "repository": repository, "delivery_mode": "queued_delivery",
			"session_status": "online", "lease_expires_at": "2099-01-01T00:00:00Z",
		})
		if code != http.StatusCreated {
			t.Fatalf("register = %d %s", code, reply)
		}
	}
	sent := 0
	send := func(handler http.Handler, handle, repository string) (int, store.AgentMessage, string) {
		t.Helper()
		sent++
		code, reply := call(handler, "/v0/agents/messages/send", op, map[string]any{
			"message_id": "m-" + strings.Repeat("x", sent), "sender_session_id": "s", "sender_participant_id": op,
			"target_handle": handle, "repository": repository, "body": "hello",
		})
		var response sendAgentMessageResponse
		if err := json.Unmarshal(reply, &response); err != nil {
			t.Fatalf("send reply = %s", reply)
		}
		return code, response.Message, string(reply)
	}

	// someone else's session claims both handles, and a handle nobody was granted
	register(claimer, "s-claim-1", "reviewer", "repo-a")
	register(claimer, "s-claim-2", "solo", "")
	register(claimer, "s-claim-3", "self-made", "")

	for name, c := range map[string]struct {
		handle, repository, want string
		code                     int
	}{
		"a pair":                        {"reviewer", "repo-a", one, http.StatusCreated},
		"the other pair":                {"reviewer", "repo-b", two, http.StatusCreated},
		"a bare handle one ID holds":    {"solo", "", one, http.StatusCreated},
		"a bare handle two IDs hold":    {"reviewer", "", "target_handle_ambiguous", http.StatusConflict},
		"a handle a worker registered":  {"self-made", "", "target_handle_not_found", http.StatusNotFound},
		"a repository nobody was given": {"reviewer", "repo-c", "target_handle_not_found", http.StatusNotFound},
		"a repository on a bare grant":  {"solo", "repo-a", "target_handle_not_found", http.StatusNotFound},
	} {
		code, message, reply := send(handler, c.handle, c.repository)
		if code != c.code {
			t.Errorf("%s: %d %s, want %d", name, code, reply, c.code)
		} else if code == http.StatusCreated && message.TargetParticipantID != c.want {
			t.Errorf("%s: routed to %q, want %q", name, message.TargetParticipantID, c.want)
		} else if code != http.StatusCreated && !strings.Contains(reply, c.want) {
			t.Errorf("%s: %s, want %s", name, reply, c.want)
		}
	}

	// the response still says which session is live, once there is one
	if _, message, _ := send(handler, "solo", ""); message.ResolvedTargetSessionID != "" {
		t.Errorf("session = %q, want none while the holder is away", message.ResolvedTargetSessionID)
	}
	register(one, "s-one", "", "")
	if _, message, reply := send(handler, "solo", ""); message.ResolvedTargetSessionID != "s-one" ||
		message.ResolvedTargetParticipantID != one || message.ResolutionMode != store.ResolutionModeServerSideHandle {
		t.Errorf("resolution facts = %s", reply)
	}

	inbox := func(id, session string) int {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/v0/agents/sessions/"+session+"/inbox", nil)
		request.Header.Set("Authorization", "Bearer as "+id)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		var reply inboxResponse
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &reply) != nil {
			t.Fatalf("inbox = %d %s", recorder.Code, recorder.Body.String())
		}
		return len(reply.Messages)
	}
	// "a pair" and "a bare handle one ID holds" above, and the two sends to solo
	if got := inbox(one, "s-one"); got != 4 {
		t.Errorf("the holder's inbox holds %d, want 4", got)
	}
	if got := inbox(claimer, "s-claim-3"); got != 0 {
		t.Errorf("the claimant's inbox holds %d, want none", got)
	}

	// a server whose file no longer grants the handle does not route it
	without := NewHandler(st, openTestArtifactStore(t), testKeys(t, entry(one), entry(op)))
	if code, _, reply := send(without, "solo", ""); code != http.StatusNotFound {
		t.Errorf("after removal = %d %s", code, reply)
	}
}
