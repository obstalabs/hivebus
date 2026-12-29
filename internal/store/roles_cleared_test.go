package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-20: roles and capabilities sent as empty lists are cleared; sent not at all they stay
func TestEmptyListsClearAndMissingListsKeep(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	now := time.Now().UTC()
	join := func(capabilities, roles []string) AgentSession {
		t.Helper()
		session, err := st.RegisterAgentSession(context.Background(), model.AgentSessionPayload{AgentID: "a",
			InstallationID: "local", SessionID: "s", ParticipantID: "p", Capabilities: capabilities, Roles: roles,
			DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
			LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339)}, model.MessageTypeAgentSessionRegistered, now)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	join([]string{"read"}, []string{"reviewer"})
	if got := join(nil, nil); strings.Join(got.Roles, ",") != "reviewer" || strings.Join(got.Capabilities, ",") != "read" {
		t.Errorf("missing lists: %v %v", got.Capabilities, got.Roles)
	}
	if got := join([]string{}, []string{}); len(got.Roles) != 0 || len(got.Capabilities) != 0 {
		t.Errorf("empty lists: %v %v", got.Capabilities, got.Roles)
	}
}
