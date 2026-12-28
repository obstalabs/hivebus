package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-433@v2: an overdue message is not listed, also when the read's own check of expiry did not move it
func TestAnOverdueMessageIsNotListed(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	sent := time.Date(2026, 1, 1, 11, 59, 0, 0, time.UTC)
	if _, err := st.RegisterAgentSession(ctx, model.AgentSessionPayload{AgentID: "a", InstallationID: "local",
		SessionID: "s", ParticipantID: "p", DeliveryMode: model.AgentDeliveryQueued,
		SessionStatus: model.AgentSessionOnline, LeaseExpiresAt: sent.Add(time.Hour).Format(time.RFC3339)},
		model.MessageTypeAgentSessionRegistered, sent); err != nil {
		t.Fatal(err)
	}
	// due at 12:00:00, which as text sorts after 12:00:00.1
	if _, err := st.QueueAgentMessage(ctx, AgentMessageInput{MessageID: "m", SenderSessionID: "z",
		SenderParticipantID: "z", TargetParticipantID: "p", Body: "late", TTL: time.Minute}, sent); err != nil {
		t.Fatal(err)
	}
	_, listed, _, err := st.PeekAgentInbox(ctx, "s", time.Date(2026, 1, 1, 12, 0, 0, 100_000_000, time.UTC), 10)
	if err != nil || len(listed) != 0 {
		t.Errorf("listed %d, err %v", len(listed), err)
	}
}
