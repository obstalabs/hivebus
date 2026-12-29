package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-483@v1: the longest ID NeuroRouter composes goes through sending, `listen --ack` and `answer`, and `answer` is
// not held up by one message it cannot acknowledge.

var longNeuroRouterID = "hbm-" + strings.Repeat("s", 65) + "-" + strings.Repeat("t", 65) + "-20261227T010203.000000001"

// WO-483@v1: a real bus over a temporary database
func realBus(t *testing.T) *httptest.Server {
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
	server := httptest.NewServer(runtime.NewHandler(st, artifacts, nil))
	t.Cleanup(server.Close)
	return server
}

// WO-483@v1: sends one message with the given ID
func sendWithID(t *testing.T, server *httptest.Server, id string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"message_id":            id,
		"sender_session_id":     "session-a",
		"sender_participant_id": "agent/a",
		"target_participant_id": "agent/b",
		"body":                  "hello",
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(server.URL+"/v0/agents/messages/send", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("send: status %d", response.StatusCode)
	}
}

// WO-483@v1: the delivery state the bus keeps for a message
func deliveryState(t *testing.T, server *httptest.Server, id string) string {
	t.Helper()
	response, err := http.Get(server.URL + "/v0/agents/messages/" + id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	var record struct {
		Message struct {
			State string `json:"state"`
		} `json:"message"`
	}
	if err := json.NewDecoder(response.Body).Decode(&record); err != nil {
		t.Fatal(err)
	}
	return record.Message.State
}

// WO-483@v1: listen acknowledges the longest neuro router ID
func TestListenAcknowledgesTheLongestNeuroRouterID(t *testing.T) {
	server := realBus(t)
	sendWithID(t, server, longNeuroRouterID)

	listen := newListenCommand()
	listen.SetArgs([]string{"--server", server.URL, "--insecure", "--session-id", "session-b",
		"--participant", "agent/b", "--timeout", "0s", "--ack"})
	var out bytes.Buffer
	listen.SetOut(&out)
	listen.SetErr(io.Discard)
	if err := listen.Execute(); err != nil {
		t.Fatalf("listen: %v (%s)", err, out.String())
	}

	var printed boardroomListenOutput
	if err := json.Unmarshal(out.Bytes(), &printed); err != nil {
		t.Fatalf("printed %q: %v", out.String(), err)
	}
	if len(printed.Delivered) != 1 || printed.Delivered[0] != longNeuroRouterID {
		t.Fatalf("delivered = %v, want the long ID", printed.Delivered)
	}
	if state := deliveryState(t, server, longNeuroRouterID); state != "delivered" {
		t.Fatalf("state = %q, want delivered", state)
	}
}

// WO-483@v1: answer reads and acknowledges the longest neuro router ID
func TestAnswerReadsAndAcknowledgesTheLongestNeuroRouterID(t *testing.T) {
	server := realBus(t)
	runner := &answerRunner{
		options: answerOptions{
			agentID: "agent/b", sessionID: "session-b", installationID: "install-b", leaseDuration: time.Hour,
		},
		transport: answerHTTPTransport{baseURL: server.URL, client: http.DefaultClient},
		logs:      io.Discard,
		answered:  map[string]struct{}{},
	}
	if err := runner.register(context.Background()); err != nil {
		t.Fatal(err)
	}
	sendWithID(t, server, longNeuroRouterID) // not a query: answer refuses it and acknowledges it

	if err := runner.pollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if state := deliveryState(t, server, longNeuroRouterID); state != "delivered" {
		t.Fatalf("state = %q, want delivered", state)
	}
}

// deliveryFails answers one poll with two messages and cannot acknowledge the first.
type deliveryFails struct {
	answerTransport
	delivered []string
}

// WO-483@v1: two messages, the first of which cannot be acknowledged
func (d *deliveryFails) FetchInbox(context.Context, string) ([]answerAgentMessageRecord, error) {
	return []answerAgentMessageRecord{
		{Message: answerAgentMessage{MessageID: "first", Body: "not a query"}},
		{Message: answerAgentMessage{MessageID: "second", Body: "not a query"}},
	}, nil
}

// WO-481@v1: heartbeats succeed
func (d *deliveryFails) HeartbeatSession(context.Context, model.AgentSessionPayload) error {
	return nil
}

// WO-483@v1: acknowledging the first message fails
func (d *deliveryFails) DeliverMessage(_ context.Context, messageID string, _ string) error {
	if messageID == "first" {
		return errors.New("cannot acknowledge")
	}
	d.delivered = append(d.delivered, messageID)
	return nil
}

// WO-483@v1: answer goes on when one delivery fails
func TestAnswerGoesOnWhenOneDeliveryFails(t *testing.T) {
	transport := &deliveryFails{}
	runner := &answerRunner{transport: transport, logs: io.Discard, answered: map[string]struct{}{}}

	err := runner.pollOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "cannot acknowledge") {
		t.Fatalf("err = %v, want the failure", err)
	}
	if len(transport.delivered) != 1 || transport.delivered[0] != "second" {
		t.Fatalf("delivered = %v, want the second message", transport.delivered)
	}
}
