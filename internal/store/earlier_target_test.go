package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-516@v1: a message queued for an agent ID the name rule refuses is read without it, and can be marked read
func TestAMessageForAnEarlierAgentIDIsRead(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := st.RegisterAgentSession(ctx, model.AgentSessionPayload{AgentID: "a", InstallationID: "local",
		SessionID: "s", ParticipantID: "p", DeliveryMode: model.AgentDeliveryQueued,
		SessionStatus: model.AgentSessionOnline, LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339)},
		model.MessageTypeAgentSessionRegistered, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.QueueAgentMessage(ctx, AgentMessageInput{MessageID: "m", SenderSessionID: "z",
		SenderParticipantID: "z", TargetParticipantID: "p", Body: "queued before", TTL: time.Hour}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec("UPDATE agent_messages SET target_agent_id = 'agent one'"); err != nil {
		t.Fatal(err)
	}
	_, listed, rest, err := st.PeekAgentInbox(ctx, "s", now, 10)
	if err != nil || len(listed) != 1 || listed[0].Message.TargetAgentID != "" || rest.LeftOut != 0 {
		t.Fatalf("listed %d, left out %d, err %v", len(listed), rest.LeftOut, err)
	}
}
