package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-519@v3: a reply that does not name the session's owner is no reason to register, send or acknowledge
func TestNothingIsWrittenWhenTheOwnerIsUnknown(t *testing.T) {
	for _, reply := range []struct {
		status int
		body   string
	}{
		{http.StatusOK, `{}`},
		{http.StatusOK, `null`},
		{http.StatusOK, ``},
		{http.StatusOK, `{"session":{},"messages":[]}`},
		{http.StatusNotFound, `<p>agent session not found</p>`},
	} {
		var writes atomic.Int32
		bus := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				writes.Add(1)
			}
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.body))
		}))
		_, _, err := runTalk(t, newSayCommand(), "--server", bus.URL, "--insecure", "--session-id", "s", "--from", "a",
			"--to", "b", "hello")
		bus.Close()
		if err == nil || writes.Load() != 0 {
			t.Errorf("reply %d %q: err = %v, %d writes", reply.status, reply.body, err, writes.Load())
		}
	}
}

// WO-519@v3: two different names are refused before the server is asked anything
func TestTwoDifferentNamesAreRefusedFirst(t *testing.T) {
	bus, st := busWithStore(t)
	_, _, err := runTalk(t, newInboxCommand(), "--server", bus, "--insecure", "--session-id", "sx", "--participant", "alice",
		"--expect-participant", "bob")
	if err == nil || !strings.Contains(err.Error(), "different participants") {
		t.Errorf("err = %v", err)
	}
	if _, _, _, err := st.PeekAgentInbox(context.Background(), "sx", time.Now().UTC(), 1); err == nil {
		t.Error("the refused command left a session")
	}
}

// WO-519@v3: joining a session again renews it and leaves its agent and roles
func TestJoiningAgainKeepsTheAgentAndRoles(t *testing.T) {
	bus, st := busWithStore(t)
	ctx := context.Background()
	if _, err := st.RegisterAgentSession(ctx, model.AgentSessionPayload{
		AgentID: "agent/r", InstallationID: "i-1", SessionID: "sr", ParticipantID: "alice", Roles: []string{"reviewer"},
		Capabilities: []string{"review"}, DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
		LeaseExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339),
	}, model.MessageTypeAgentSessionRegistered, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	common := []string{"--server", bus, "--insecure", "--session-id", "sr"}
	if raw, _, err := runTalk(t, newInboxCommand(), append(slices.Clone(common), "--participant", "alice")...); err != nil {
		t.Fatalf("%v, printed %s", err, raw)
	}
	session, _, _, err := st.PeekAgentInbox(ctx, "sr", time.Now().UTC(), 1)
	if err != nil || session.AgentID != "agent/r" || !slices.Equal(session.Roles, []string{"reviewer"}) ||
		!slices.Equal(session.Capabilities, []string{"review"}) {
		t.Errorf("after joining again: %v, %+v", err, session)
	}
	if time.Until(session.LeaseExpiresAt) < 2*time.Minute {
		t.Errorf("the lease was not renewed: %v", session.LeaseExpiresAt)
	}
}

// WO-519@v3: ask under the session ID of an answerer with another name leaves that session alone
func TestAskDoesNotTakeAnAnswerersSession(t *testing.T) {
	bus, st := busWithStore(t)
	ctx := context.Background()
	key := "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
	if _, err := st.RegisterAgentSession(ctx, model.AgentSessionPayload{
		AgentID: "a/b", InstallationID: "i-1", SessionID: "wl", ParticipantID: "a/b", Roles: []string{"answerer"},
		AnswerPublicKey: key, DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
		LeaseExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}, model.MessageTypeAgentSessionRegistered, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	command := newAskCommand()
	command.SetArgs([]string{"--server", bus, "--insecure", "--session-id", "wl", "--from", "c/d", "--to", "a/b",
		"--timeout", "1s"})
	command.SetIn(strings.NewReader("state?"))
	var out strings.Builder
	command.SetOut(&out)
	command.SetErr(&out)
	err := command.Execute()
	session, _, _, readErr := st.PeekAgentInbox(ctx, "wl", time.Now().UTC(), 1)
	if err == nil || readErr != nil || session.ParticipantID != "a/b" || session.AnswerPublicKey != key {
		t.Errorf("ask: %v; session %v %+v", err, readErr, session)
	}
}
