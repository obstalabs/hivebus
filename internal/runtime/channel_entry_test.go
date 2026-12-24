package runtime

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// WO-419@v2: who reads a restricted channel is decided by the token, not by what a session says about itself.
func TestRestrictedChannelEntryComesFromTheToken(t *testing.T) {
	const granted, listed, named, outsider, op = "w/granted", "w/listed", "w/named", "w/outsider", "op"
	var entries []TokenEntry
	for _, id := range []string{granted, listed, named, outsider, op} {
		entry := TokenEntry{ID: id, Role: RoleWorker}
		entry.KeyHash = HashToken(t.Name() + id)
		switch id {
		case granted:
			entry.ChannelRoles = []string{"first", "security", "last"}
		case op:
			entry.Role = RoleOperator
		}
		entries = append(entries, entry)
	}
	st := openTestStore(t)
	secured := NewHandler(st, openTestArtifactStore(t), testKeys(t, entries...))
	open := NewHandler(st, openTestArtifactStore(t), nil)

	call := func(handler http.Handler, method, path, as string, body any) (int, []byte) {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(method, path, bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+t.Name()+as)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.Bytes()
	}
	must := func(method, path, as string, body any) {
		t.Helper()
		if code, reply := call(secured, method, path, as, body); code >= 300 {
			t.Fatalf("%s %s = %d %s", method, path, code, reply)
		}
	}
	must(http.MethodPost, "/v0/channels", op, map[string]any{
		"channel_id": "private", "display_name": "Private", "restricted": true,
		"allowed_roles": []string{"security"}, "allowed_participants": []string{listed},
		"allowed_agents": []string{named, "label"},
		"created_at":     "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z",
	})

	// what each session says about itself is the opposite of what its token holds
	for id, claim := range map[string]struct {
		agent string
		roles []string
	}{
		granted:  {agent: "plain"},
		listed:   {agent: "plain"},
		named:    {agent: "plain"},
		outsider: {agent: "label", roles: []string{"security"}},
	} {
		session := "s-" + id[2:]
		must(http.MethodPost, "/v0/agents/sessions/register", id, map[string]any{
			"agent_id": claim.agent, "participant_id": id, "session_id": session, "installation_id": "i",
			"roles": claim.roles, "delivery_mode": "queued_delivery", "session_status": "online", "lease_expires_at": "2099-01-01T00:00:00Z",
		})
		must(http.MethodPost, "/v0/agents/messages/send", op, map[string]any{
			"message_id": "m-" + id[2:], "sender_session_id": "s", "sender_participant_id": op,
			"target_participant_id": id, "channel_id": "private", "body": "hello",
		})
	}

	count := func(handler http.Handler, id, as string) int {
		t.Helper()
		code, reply := call(handler, http.MethodGet, fmt.Sprintf("/v0/agents/sessions/s-%s/inbox", id[2:]), as, nil)
		var inbox inboxResponse
		if code != http.StatusOK || json.Unmarshal(reply, &inbox) != nil {
			t.Fatalf("inbox of %s as %q = %d %s", id, as, code, reply)
		}
		return len(inbox.Messages)
	}
	for id, want := range map[string]int{granted: 1, listed: 1, named: 1, outsider: 0} {
		if got := count(secured, id, id); got != want {
			t.Errorf("%s reads %d, want %d", id, got, want)
		}
	}
	// an operator and a server without auth are not held to the channel
	if got := count(secured, outsider, op); got != 1 {
		t.Errorf("operator reads %d, want 1", got)
	}
	if got := count(open, outsider, ""); got != 1 {
		t.Errorf("auth off reads %d, want 1", got)
	}

	deliver := func(id, as string) int {
		t.Helper()
		code, _ := call(secured, http.MethodPost, "/v0/agents/messages/m-"+id[2:]+"/deliver", as,
			map[string]any{"session_id": "s-" + id[2:]})
		return code
	}
	if code := deliver(outsider, outsider); code != http.StatusNotFound {
		t.Errorf("outsider delivers = %d, want 404", code)
	}
	if code := deliver(granted, granted); code != http.StatusOK {
		t.Errorf("granted delivers = %d, want 200", code)
	}
	if code := deliver(outsider, op); code != http.StatusOK {
		t.Errorf("operator delivers = %d, want 200", code)
	}
	// once delivered it is still not the outsider's to hear about
	if code := deliver(outsider, outsider); code != http.StatusNotFound {
		t.Errorf("outsider delivers a finalized message = %d, want 404", code)
	}
}
