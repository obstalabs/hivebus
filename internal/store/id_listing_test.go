package store

import (
	"encoding/json"
	"slices"
	"strconv"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-414: only work that can no longer be delivered is named: queued messages and tasks without a final result.
func TestStoredOutOfFormAddresseesAreListed(t *testing.T) {
	st := openTestStore(t)
	insert := func(query string, args ...any) {
		t.Helper()
		if _, err := st.db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	rows := 0
	message := func(target, state string) {
		rows++
		insert(`INSERT INTO agent_messages (message_id, sender_session_id, sender_participant_id, target_participant_id,
			target_agent_id, body, created_at, expires_at, state, delivered_session_id, delivered_at, reason)
			VALUES (?, 's', 'p', ?, 'a', 'b', '', '', ?, '', '', '')`, strconv.Itoa(rows), target, state)
	}
	envelope := func(value model.Envelope) {
		t.Helper()
		payload, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		insert(`INSERT INTO thread_events (thread_id, event_kind, message_id, event_at, payload_json)
			VALUES ('t', ?, ?, '', ?)`, eventKindEnvelopeAppended, value.MessageID, payload)
	}

	message("old queued", "queued")
	message("old queued", "queued")
	message("codex/hivebus", "queued")
	message("old delivered", "delivered")
	message("old expired", "expired")

	task := model.MessageTypeTaskRequest
	envelope(model.Envelope{MessageID: "open", Type: task, To: []string{"old open ", "worker.smokevm"}})
	envelope(model.Envelope{MessageID: "open2", Type: task, Recipient: "old recipient "})
	envelope(model.Envelope{MessageID: "leased", Type: task, To: []string{"old leased "}})
	envelope(model.Envelope{MessageID: "done", Type: task, To: []string{"old done "}})
	envelope(model.Envelope{MessageID: "replied", Type: task, To: []string{"old replied "}})
	envelope(model.Envelope{MessageID: "r", Type: model.MessageTypeTaskResultFinal, ReplyTo: "replied", To: []string{"old asker "}})
	for i, lease := range []struct{ task, status string }{{"leased", "active"}, {"done", "completed"}} {
		insert(`INSERT INTO worker_leases (lease_id, thread_id, task_message_id, accepted_message_id, worker_id,
			claimed_at, leased_until, status) VALUES (?, 't', ?, 'a', ?, '', '', ?)`,
			strconv.Itoa(i), lease.task, strconv.Itoa(i), lease.status)
	}

	got, err := st.OutOfFormAddressees(t.Context())
	if err != nil {
		t.Fatalf("OutOfFormAddressees() error = %v", err)
	}
	if want := []string{"old leased ", "old open ", "old queued", "old recipient "}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
