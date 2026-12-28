package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-516@v3: a message queued by a sender whose name is now refused is read without the name, and can be marked read
func TestAMessageFromAnEarlierSenderNameIsRead(t *testing.T) {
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
	if _, err := st.db.Exec("UPDATE agent_messages SET sender_participant_id = 'zed two', sender_session_id = 'zed session'"); err != nil {
		t.Fatal(err)
	}
	_, listed, rest, err := st.PeekAgentInbox(ctx, "s", now, 10)
	if err != nil || len(listed) != 1 || rest.LeftOut != 0 {
		t.Fatalf("listed %d, left out %d, err %v", len(listed), rest.LeftOut, err)
	}
	record, err := st.DeliverAgentMessage(ctx, "m", "s", now)
	if err != nil {
		t.Fatal(err)
	}
	for _, read := range []AgentMessageRecord{listed[0], record} {
		read.Events = nil
		if data, err := json.Marshal(read); err != nil || strings.Contains(string(data), "zed") {
			t.Errorf("the refused name is shown: %s %v", data, err)
		}
	}
}
