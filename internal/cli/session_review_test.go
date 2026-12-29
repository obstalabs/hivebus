package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-519@v2: a real server and its store
func busWithStore(t *testing.T) (string, *store.Store) {
	t.Helper()
	st, err := store.Open(t.TempDir() + "/hivebus.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bus := httptest.NewServer(runtime.NewHandler(st, artifacts, nil))
	t.Cleanup(bus.Close)
	return bus.URL, st
}

// WO-519@v2: any session ID the server accepts works with the talk commands, one with a slash included
func TestTalkWithASlashInTheSessionID(t *testing.T) {
	bus, _ := busWithStore(t)
	common := []string{"--server", bus, "--insecure", "--session-id", "team/one"}
	if raw, _, err := runTalk(t, newSayCommand(), append(slices.Clone(common), "--from", "agent/b", "--to",
		"agent/b", "hello")...); err != nil {
		t.Fatalf("say: %v, printed %s", err, raw)
	}
	raw, printed, err := runTalk(t, newInboxCommand(), append(slices.Clone(common), "--participant", "agent/b")...)
	if err != nil || len(printed.Messages) != 1 {
		t.Errorf("inbox: %v, printed %s", err, raw)
	}
}

// WO-519@v2: talking in a running answerer's session, under its own name, leaves its key and roles
func TestTalkLeavesAnAnswerersSessionAsItIs(t *testing.T) {
	bus, st := busWithStore(t)
	declared := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if _, err := st.RegisterAgentSession(context.Background(), model.AgentSessionPayload{
		AgentID: "agent/b", InstallationID: "i-1", SessionID: "answers-1", ParticipantID: "agent/b",
		Capabilities: []string{"repo_status"}, Roles: []string{"answerer"}, AnswerPublicKey: declared,
		DeliveryMode: model.AgentDeliveryQueued, SessionStatus: model.AgentSessionOnline,
		LeaseExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}, model.MessageTypeAgentSessionRegistered, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	common := []string{"--server", bus, "--insecure", "--session-id", "answers-1"}
	for _, args := range [][]string{{"--from", "agent/b", "--to", "agent/a", "hello"}} {
		if raw, _, err := runTalk(t, newSayCommand(), append(slices.Clone(common), args...)...); err != nil {
			t.Fatalf("say: %v, printed %s", err, raw)
		}
	}
	if raw, _, err := runTalk(t, newInboxCommand(), append(slices.Clone(common), "--participant", "agent/b")...); err != nil {
		t.Fatalf("inbox: %v, printed %s", err, raw)
	}
	session, _, _, err := st.PeekAgentInbox(context.Background(), "answers-1", time.Now().UTC(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if session.AnswerPublicKey != declared || !slices.Equal(session.Roles, []string{"answerer"}) {
		t.Errorf("the session now has key %q and roles %q", session.AnswerPublicKey, session.Roles)
	}
}

// WO-519@v2: a read that fails for any other reason than "no such session" joins nothing and writes nothing
func TestTalkDoesNotJoinAfterAFailedRead(t *testing.T) {
	for _, name := range []string{"inbox", "listen", "say"} {
		bus := newSessionBus(t, "agent/thief")
		inner := bus.Config.Handler
		failed := false
		bus.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && !failed {
				failed = true
				http.Error(w, `{"error":"try later"}`, http.StatusInternalServerError)
				return
			}
			inner.ServeHTTP(w, r)
		})
		command, args := talkAs(bus.URL)[name]()
		raw, _, err := runTalk(t, command, args...)
		if err == nil || len(bus.joins) != 0 || bus.sent != 0 {
			t.Errorf("%s: err %v, joins %q, sent %d, printed %s", name, err, bus.joins, bus.sent, raw)
		}
	}
}
