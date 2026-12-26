package runtime

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-483@v1: NeuroRouter composes its longest IDs from two 65-character names and a time: 161 characters.
var longestNeuroRouterID = "hbm-" + strings.Repeat("s", 65) + "-" + strings.Repeat("t", 65) + "-20261227T010203.000000001"

// WO-483@v1: a real runtime over a temporary database
func messageIDServer(t *testing.T) *httptest.Server {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/bus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(NewHandler(st, artifacts, nil))
	t.Cleanup(server.Close)
	return server
}

// WO-483@v1: posts a JSON body and returns the status and reply
func postJSONTo(t *testing.T, server *httptest.Server, path string, body any) (int, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(server.URL+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var out bytes.Buffer
	_, _ = out.ReadFrom(response.Body)
	return response.StatusCode, out.String()
}

// WO-483@v1: a send request for a message with this ID
func sendBody(id string) map[string]any {
	return map[string]any{
		"message_id":            id,
		"sender_session_id":     "session-a",
		"sender_participant_id": "agent/a",
		"target_participant_id": "agent/b",
		"body":                  "hello",
	}
}

// WO-483@v1: send refuses an ID no client can acknowledge
func TestSendRefusesAnIDNoClientCanAcknowledge(t *testing.T) {
	server := messageIDServer(t)

	for _, id := range []string{"..", "a b", " a", strings.Repeat("a", 201)} {
		status, body := postJSONTo(t, server, "/v0/agents/messages/send", sendBody(id))
		if status != http.StatusBadRequest || !strings.Contains(body, "invalid message_id") {
			t.Errorf("send %q: %d %s, want 400", id, status, body)
		}
	}
}

// WO-483@v1: the longest neuro router ID can be sent read and acknowledged
func TestTheLongestNeuroRouterIDCanBeSentReadAndAcknowledged(t *testing.T) {
	if len(longestNeuroRouterID) != 161 {
		t.Fatalf("the fixture is %d long, want 161", len(longestNeuroRouterID))
	}
	server := messageIDServer(t)

	status, body := postJSONTo(t, server, "/v0/agents/sessions/register", map[string]any{
		"agent_id": "agent/b", "installation_id": "install-b", "session_id": "session-b", "participant_id": "agent/b",
		"delivery_mode": "queued_delivery", "session_status": "online", "lease_expires_at": "2099-01-01T00:00:00Z",
	})
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("register: %d %s", status, body)
	}
	if status, body = postJSONTo(t, server, "/v0/agents/messages/send", sendBody(longestNeuroRouterID)); status != http.StatusCreated {
		t.Fatalf("send: %d %s", status, body)
	}

	response, err := http.Get(server.URL + "/v0/agents/sessions/session-b/inbox")
	if err != nil {
		t.Fatal(err)
	}
	var inbox struct {
		Messages []struct {
			Message struct {
				MessageID string `json:"message_id"`
			} `json:"message"`
		} `json:"messages"`
	}
	err = json.NewDecoder(response.Body).Decode(&inbox)
	_ = response.Body.Close()
	if err != nil || len(inbox.Messages) != 1 || inbox.Messages[0].Message.MessageID != longestNeuroRouterID {
		t.Fatalf("inbox = %+v, %v", inbox, err)
	}

	status, body = postJSONTo(t, server, "/v0/agents/messages/"+url.PathEscape(longestNeuroRouterID)+"/deliver",
		map[string]any{"session_id": "session-b"})
	if status != http.StatusOK {
		t.Fatalf("deliver: %d %s", status, body)
	}
}
