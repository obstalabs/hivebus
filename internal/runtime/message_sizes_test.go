package runtime

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-492@v1: the server takes a message body and each name and ID up to a stated size, and says which was over.

// WO-492@v1: posts a JSON body and returns the status and reply
func postJSON(t *testing.T, url string, payload map[string]any) (int, string) {
	t.Helper()
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(url, "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	reply, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(reply)
}

// WO-492@v1: a copy of a request with one field changed
func with(base map[string]any, field string, value any) map[string]any {
	changed := maps.Clone(base)
	changed[field] = value
	return changed
}

// WO-492@v1: oversized bodies and IDs are refused
func TestOversizedBodiesAndIDsAreRefused(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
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

	// the largest values that pass
	id, long := strings.Repeat("i", 256), strings.Repeat("i", 257)
	session := map[string]any{
		"agent_id": id, "installation_id": id, "session_id": id, "participant_id": id,
		"delivery_mode": "queued_delivery", "session_status": "online",
		"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339), "capabilities": []string{"x"},
		"roles": []string{"participant"},
	}
	register := server.URL + "/v0/agents/sessions/register"
	if status, reply := postJSON(t, register, with(session, "host_alias", id)); status != http.StatusCreated {
		t.Fatalf("control: registering at the limit: %d %s", status, reply)
	}
	message := map[string]any{
		"message_id": "m1", "sender_session_id": id, "sender_participant_id": id, "target_participant_id": id,
		"body": strings.Repeat("b", 64<<10),
	}
	send := server.URL + "/v0/agents/messages/send"
	if status, reply := postJSON(t, send, message); status != http.StatusCreated {
		t.Fatalf("control: sending at the limit: %d %s", status, reply)
	}
	// the largest message a released client creates: an ask query with a 4096-byte question
	if status, reply := postJSON(t, send, with(with(message, "message_id", "m2"), "body",
		strings.Repeat("q", 25429))); status != http.StatusCreated {
		t.Errorf("a released query of 25,429 bytes: %d %s", status, reply)
	}

	// an answer key that decodes to 32 bytes however many line breaks are in it
	paddedKey := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA" + strings.Repeat("\n", 300) + "="
	for _, test := range []struct {
		url   string
		base  map[string]any
		field string
		value any
	}{
		{send, message, "body", strings.Repeat("b", 64<<10+1)},
		{send, message, "sender_session_id", long},
		{send, message, "sender_participant_id", long},
		{send, message, "target_participant_id", long},
		{send, message, "channel_id", long},
		{register, session, "agent_id", long},
		{register, session, "installation_id", long},
		{register, session, "session_id", long},
		{register, session, "participant_id", long},
		{register, session, "host_alias", long},
		{register, session, "answer_public_key", paddedKey},
		{register, with(session, "session_status", "replaced"), "replaces_session_id", long},
		{server.URL + "/v0/agents/sessions/heartbeat", session, "agent_id", long},
	} {
		payload := with(test.base, test.field, test.value)
		if _, sending := payload["body"]; sending {
			payload["message_id"] = "over-" + test.field
		}
		status, reply := postJSON(t, test.url, payload)
		if status != http.StatusRequestEntityTooLarge || !strings.Contains(reply, test.field+" is too large") {
			t.Errorf("%s of %d bytes: %d %.200s", test.field, len(test.value.(string)), status, reply)
		}
	}
}
