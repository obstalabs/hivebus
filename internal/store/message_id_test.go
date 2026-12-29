package store

import (
	"bytes"
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-483@v1: a stored ID that a reader could not send back is never accepted, and one that is already there does not
// stand in the way of anything else.

// WO-483@v1: a store over a temporary database
func openMessageIDStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir() + "/bus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// WO-483@v1: queues one message with this ID
func queueWithID(st *Store, id string, now time.Time) error {
	_, err := st.QueueAgentMessage(context.Background(), AgentMessageInput{
		MessageID:           id,
		SenderSessionID:     "session-a",
		SenderParticipantID: "agent/a",
		TargetParticipantID: "agent/b",
		Body:                "hello",
		TTL:                 time.Hour,
	}, now)
	return err
}

// WO-483@v1: registers the session that reads
func registerReader(t *testing.T, st *Store, now time.Time) {
	t.Helper()
	_, err := st.RegisterAgentSession(context.Background(), model.AgentSessionPayload{
		AgentID:        "agent/b",
		InstallationID: "install-b",
		SessionID:      "session-b",
		ParticipantID:  "agent/b",
		DeliveryMode:   model.AgentDeliveryQueued,
		SessionStatus:  model.AgentSessionOnline,
		LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
	}, model.MessageTypeAgentSessionRegistered, now)
	if err != nil {
		t.Fatal(err)
	}
}

// WO-483@v1: queue agent message refuses an ID no client can acknowledge
func TestQueueAgentMessageRefusesAnIDNoClientCanAcknowledge(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()

	for _, id := range []string{".", "..", " a", "a ", "a b", "a/b", "é", strings.Repeat("a", 201)} {
		err := queueWithID(st, id, now)
		if err == nil || !strings.Contains(err.Error(), "invalid message_id") {
			t.Errorf("queue %q: err = %v, want an invalid message_id refusal", id, err)
		}
	}
	for _, id := range []string{"plain", strings.Repeat("a", 200)} {
		if err := queueWithID(st, id, now); err != nil {
			t.Errorf("queue %q: %v", id, err)
		}
	}
}

// WO-483@v1: A database written by an earlier version can hold such IDs already.
func TestPeekAgentInboxLeavesOutAnIDNoClientCanAcknowledge(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()
	registerReader(t, st, now)

	for n := range defaultInboxLimit + 1 {
		insertStoredMessage(t, st, "old id "+strconv.Itoa(n), now.Add(time.Duration(n)*time.Millisecond))
	}
	if err := queueWithID(st, "honest", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for round := range 2 {
		_, records, _, err := st.PeekAgentInbox(context.Background(), "session-b", now.Add(2*time.Second), 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(records) != 1 || records[0].Message.MessageID != "honest" {
			t.Fatalf("round %d: records = %d, want only the honest one", round, len(records))
		}
	}

	lines := 0
	for _, line := range strings.Split(logged.String(), "\n") {
		if !strings.Contains(line, "no client can acknowledge") {
			continue
		}
		lines++
		if strings.Contains(line, "old id") {
			t.Fatalf("the line repeats what a sender chose: %q", line)
		}
	}
	if lines != defaultInboxLimit+1 {
		t.Fatalf("lines = %d, want one for each of the %d stored messages, once", lines, defaultInboxLimit+1)
	}
}

// WO-483@v1: a message as an earlier version may have stored it, past today's checks
func insertStoredMessage(t *testing.T, st *Store, id string, at time.Time) {
	t.Helper()
	if _, err := st.db.Exec(`
		INSERT INTO agent_messages (
			message_id, sender_session_id, sender_participant_id, target_participant_id, target_agent_id, channel_id,
			body, created_at, expires_at, state, delivered_session_id, delivered_at, reason
		) VALUES (?, 'session-a', 'agent/a', 'agent/b', '', '', 'old', ?, ?, ?, '', '', '')
	`, id, formatTime(at), formatTime(at.Add(time.Hour)), string(model.DeliveryReceiptQueued)); err != nil {
		t.Fatal(err)
	}
}
