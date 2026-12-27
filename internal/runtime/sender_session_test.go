package runtime

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-519@v1: the sender's session ID lets its holder read the sender's inbox, so a reader is given it only where the
// message already says it: a JSON object with one top-level "from_session_id" equal to it.
// WO-519@v2: that exception is gone: a reader is never given it, whatever the message's body says.

// WO-519@v1: the parts of a message record that NeuroRouter's checks of an answer read
// WO-519@v2: now what a reader is checked for
type shownRecord struct {
	Message struct {
		SenderSessionID string `json:"sender_session_id"`
		Body            string `json:"body"`
	} `json:"message"`
}

// WO-519@v2: over every route a recipient can read: the inbox, the message by its ID and the reply to an
// acknowledgement
func TestSenderSessionIsNeverShownToARecipient(t *testing.T) {
	handler, _ := newOpenServer(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	for _, participant := range []string{"agent/a", "agent/b"} {
		status, reply := postJSON(t, server.URL+"/v0/agents/sessions/register", map[string]any{
			"agent_id": participant, "installation_id": "local", "session_id": participant[len("agent/"):] + "-secret",
			"participant_id": participant, "delivery_mode": "queued_delivery", "session_status": "online",
			"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "capabilities": []string{"x"},
			"roles": []string{"participant"},
		})
		if status != http.StatusCreated {
			t.Fatalf("register %s: %d %s", participant, status, reply)
		}
	}
	get := func(path string) []byte {
		t.Helper()
		response, err := http.Get(server.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		data, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("get %s: %d %s %v", path, response.StatusCode, data, err)
		}
		return data
	}

	const mine = "a-secret"
	answer := `{"kind":"agent_answer","from_session_id":"a-secret","from_participant_id":"agent/a","text":"42"}`
	query, err := json.Marshal(model.Envelope{MessageID: "q", ThreadID: "t", From: "agent/a", To: []string{"agent/b"},
		Payload: json.RawMessage(`{"question":"head?","question_type":"question","read_only":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, body string }{
		{"say", "What is 17 plus 25?"},
		{"ask", string(query)},
		{"answer-that-states-it", answer},
		{"spaced", "  \n" + answer + "\n "},
	}
	for _, test := range cases {
		status, reply := postJSON(t, server.URL+"/v0/agents/messages/send", map[string]any{
			"message_id": test.name, "sender_session_id": mine, "sender_participant_id": "agent/a",
			"target_participant_id": "agent/b", "body": test.body,
		})
		// control: the sender is told its own ID
		var sent shownRecord
		if status != http.StatusCreated || json.Unmarshal([]byte(reply), &sent) != nil || sent.Message.SenderSessionID != mine {
			t.Fatalf("%s: send %d %s, want the sender's own ID back", test.name, status, reply)
		}

		var inbox struct {
			Messages []shownRecord `json:"messages"`
		}
		if err := json.Unmarshal(get("/v0/agents/sessions/b-secret/inbox"), &inbox); err != nil || len(inbox.Messages) != 1 {
			t.Fatalf("%s: inbox %+v %v", test.name, inbox, err)
		}
		var byID, delivered shownRecord // both answers hold the message under "message"
		raw := get("/v0/agents/messages/" + test.name)
		if err := json.Unmarshal(raw, &byID); err != nil {
			t.Fatalf("%s: %s %v", test.name, raw, err)
		}
		status, reply = postJSON(t, server.URL+"/v0/agents/messages/"+test.name+"/deliver",
			map[string]any{"session_id": "b-secret"})
		if status != http.StatusOK || json.Unmarshal([]byte(reply), &delivered) != nil {
			t.Fatalf("%s: deliver %d %s", test.name, status, reply)
		}
		for route, record := range map[string]shownRecord{"inbox": inbox.Messages[0], "by ID": byID, "deliver": delivered} {
			if record.Message.Body != test.body || record.Message.SenderSessionID != "" {
				t.Errorf("%s, %s: sender_session_id %q body %q, want none", test.name, route,
					record.Message.SenderSessionID, record.Message.Body)
			}
		}
	}
}
