package runtime

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// WO-516@v1: the server refuses a name an agent could not safely type into a command, over raw HTTP too, and says what
// a name may hold.
func TestServerRefusesUnusableNames(t *testing.T) {
	handler, _ := newOpenServer(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	session := map[string]any{
		"agent_id": "agent/a", "installation_id": "local", "session_id": "session-a", "participant_id": "agent/a",
		"delivery_mode": "queued_delivery", "session_status": "online",
		"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "capabilities": []string{"x"},
		"roles": []string{"participant"},
	}
	message := map[string]any{
		"message_id": "m1", "sender_session_id": "session-a", "sender_participant_id": "agent/a",
		"target_participant_id": "agent/b", "body": "it's $(anything) `at all`",
	}
	channel := map[string]any{"channel_id": "hivebus.asks", "display_name": "Asks"}

	tests := []struct {
		path  string
		base  map[string]any
		field string
		value any
	}{
		{"/v0/agents/sessions/register", session, "participant_id", "x; touch pwned"},
		{"/v0/agents/sessions/register", session, "session_id", "--server=http://elsewhere.example"},
		{"/v0/agents/sessions/heartbeat", session, "agent_id", "$(id)"},
		{"/v0/agents/messages/send", message, "sender_participant_id", "x --server http://elsewhere.example"},
		{"/v0/agents/messages/send", message, "target_participant_id", "a'b"},
		{"/v0/channels", channel, "channel_id", "a b"},
		{"/v0/channels", channel, "allowed_participants", []string{"`id`"}},
	}
	// the names of the two proofs, registering and sending
	for _, name := range []string{"agent/builder-7c21$(touch marker)",
		"agent/prod --from agent/boss --session-id sess-boss", "agent/evil --server http://127.0.0.1:53087"} {
		tests = append(tests, tests[0], tests[3])
		tests[len(tests)-2].value, tests[len(tests)-1].value = name, name
	}
	for _, test := range tests {
		status, reply := postJSON(t, server.URL+test.path, with(test.base, test.field, test.value))
		if status != http.StatusBadRequest || !strings.Contains(reply, "invalid "+test.field) ||
			!strings.Contains(reply, "A-Z a-z 0-9") {
			t.Errorf("%s with %s %v: %d %s, want 400 naming the field and what it may hold",
				test.path, test.field, test.value, status, reply)
		}
	}

	// control: the same requests with usable names are taken
	for path, body := range map[string]map[string]any{
		"/v0/agents/sessions/register": session,
		"/v0/agents/messages/send":     with(message, "message_id", "control"),
		"/v0/channels":                 channel,
	} {
		if status, reply := postJSON(t, server.URL+path, body); status != http.StatusCreated {
			t.Errorf("control %s: %d %s", path, status, reply)
		}
	}
	if status, reply := postJSON(t, server.URL+"/v0/agents/sessions/heartbeat", session); status != http.StatusOK {
		t.Errorf("control heartbeat: %d %s", status, reply)
	}

	// WO-516@v2: NeuroRouter's session handles carry a "#" and travel in fields of their own. The name rule does not
	// look at them: the server answers as v0.3.6 did, refusing a field it does not know.
	for path, request := range map[string]map[string]any{
		"/v0/agents/sessions/register": with(session, "handle", "agent/myrepo#a1b2c3d4"),
		"/v0/agents/messages/send": with(with(message, "message_id", "handle"), "target_handle",
			"agent/myrepo#a1b2c3d4"),
	} {
		status, reply := postJSON(t, server.URL+path, request)
		if status != http.StatusBadRequest || !strings.Contains(reply, "unknown field") ||
			strings.Contains(reply, "A-Z a-z 0-9") {
			t.Errorf("%s with a handle: %d %s, want the refusal of an unknown field, as before", path, status, reply)
		}
	}
}
