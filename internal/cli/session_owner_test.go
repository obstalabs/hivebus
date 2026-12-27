package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/cobra"
)

// WO-519@v1: a session ID is all it takes to read an inbox or to join under it. The clients print no sender's session ID,
// and say, inbox and listen refuse a session that is under another name, without taking it back first.

// WO-519@v1: a bus that holds one session, under the name it was last joined with
type sessionBus struct {
	*httptest.Server

	mu        sync.Mutex
	owner     string // empty: not joined yet
	stealAt   string // when set, the next join ends up under this name instead
	messages  []map[string]any
	joins     []string
	sent      int
	delivered int
}

// WO-519@v1: starts a bus where the session belongs to owner and one message waits
func newSessionBus(t *testing.T, owner string) *sessionBus {
	t.Helper()
	bus := &sessionBus{owner: owner, messages: []map[string]any{
		olderMessage("m1", "their-secret-session", "agent/a", "agent/b", ""),
	}}
	bus.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bus.mu.Lock()
		defer bus.mu.Unlock()
		reply := map[string]any{"status": "ok"}
		switch {
		case strings.HasSuffix(r.URL.Path, "/register"):
			var session struct {
				ParticipantID string `json:"participant_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&session)
			bus.joins = append(bus.joins, session.ParticipantID)
			bus.owner = session.ParticipantID
			if bus.stealAt != "" {
				bus.owner = bus.stealAt
			}
			w.WriteHeader(http.StatusCreated)
		case strings.HasSuffix(r.URL.Path, "/inbox"):
			if bus.owner == "" {
				w.WriteHeader(http.StatusNotFound)
				reply = map[string]any{"error": "agent session not found"}
				break
			}
			records := []map[string]any{}
			for _, message := range bus.messages {
				records = append(records, map[string]any{"message": message})
			}
			reply["session"] = map[string]any{"session_id": "session-b", "participant_id": bus.owner}
			reply["messages"] = records
		case strings.HasSuffix(r.URL.Path, "/deliver"):
			bus.delivered++
		case strings.HasSuffix(r.URL.Path, "/send"):
			bus.sent++
			w.WriteHeader(http.StatusCreated)
			reply = map[string]any{"status": "queued", "message": map[string]any{"message_id": "m2"}}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(bus.Close)
	return bus
}

// WO-519@v1: the commands as the agent agent/b in session-b runs them: the three that join, and the reads that only check
func talkAs(server string) map[string]func() (*cobra.Command, []string) {
	common := []string{"--server", server, "--insecure", "--session-id", "session-b"}
	return map[string]func() (*cobra.Command, []string){
		"inbox": func() (*cobra.Command, []string) {
			return newInboxCommand(), append(slices.Clone(common), "--participant", "agent/b", "--ack")
		},
		"listen": func() (*cobra.Command, []string) {
			return newListenCommand(), append(slices.Clone(common), "--participant", "agent/b", "--ack", "--timeout", "0s")
		},
		"say": func() (*cobra.Command, []string) {
			return newSayCommand(), append(slices.Clone(common), "--from", "agent/b", "--to", "agent/a", "hello")
		},
		"inbox, expecting": func() (*cobra.Command, []string) {
			return newInboxCommand(), append(slices.Clone(common), "--expect-participant", "agent/b", "--ack")
		},
		"listen, expecting": func() (*cobra.Command, []string) {
			return newListenCommand(), append(slices.Clone(common), "--expect-participant", "agent/b", "--ack",
				"--timeout", "0s")
		},
	}
}

// WO-519@v1: under another name, each command says so and neither joins, sends, prints nor acknowledges
func TestTalkRefusesASessionUnderAnotherName(t *testing.T) {
	for _, name := range []string{"inbox", "listen", "say", "inbox, expecting", "listen, expecting"} {
		bus := newSessionBus(t, "agent/thief")
		command, args := talkAs(bus.URL)[name]()
		raw, printed, err := runTalk(t, command, args...)
		if err == nil || !strings.Contains(err.Error(), `"agent/thief"`) || !strings.Contains(err.Error(), "new session ID") {
			t.Errorf("%s: err = %v, want a refusal that names the other name and says what to do", name, err)
		}
		if name != "say" && (printed.Status != "blocked" || len(printed.Messages) != 0) {
			t.Errorf("%s: printed %s, want blocked and no message", name, raw)
		}
		if len(bus.joins) != 0 || bus.sent != 0 || bus.delivered != 0 {
			t.Errorf("%s: joined %q, sent %d, acknowledged %d; want nothing changed", name, bus.joins, bus.sent,
				bus.delivered)
		}
	}
}

// WO-519@v1: control: under its own name, or not joined yet, the same commands work and renew the lease
func TestTalkWorksWithItsOwnSession(t *testing.T) {
	for _, owner := range []string{"agent/b", ""} {
		for _, name := range []string{"inbox", "listen", "say"} {
			bus := newSessionBus(t, owner)
			command, args := talkAs(bus.URL)[name]()
			raw, printed, err := runTalk(t, command, args...)
			if err != nil || !slices.Equal(bus.joins, []string{"agent/b"}) {
				t.Errorf("%s with owner %q: err %v, joins %q, printed %s", name, owner, err, bus.joins, raw)
			}
			switch {
			case name == "say" && bus.sent != 1:
				t.Errorf("say with owner %q: sent %d", owner, bus.sent)
			case name != "say" && (len(printed.Messages) != 1 || bus.delivered != 1):
				t.Errorf("%s with owner %q: printed %s, acknowledged %d", name, owner, raw, bus.delivered)
			}
		}
	}
}

// WO-519@v1: a read that only checks never joins: not joined yet, it fails as a read without a name does
func TestTalkExpectingANameDoesNotJoin(t *testing.T) {
	for _, owner := range []string{"agent/b", ""} {
		for _, name := range []string{"inbox, expecting", "listen, expecting"} {
			bus := newSessionBus(t, owner)
			command, args := talkAs(bus.URL)[name]()
			raw, printed, err := runTalk(t, command, args...)
			if len(bus.joins) != 0 {
				t.Errorf("%s with owner %q: joined %q", name, owner, bus.joins)
			}
			if owner == "" && (err == nil || !strings.Contains(err.Error(), "agent session not found")) {
				t.Errorf("%s, not joined: err %v, printed %s", name, err, raw)
			}
			if owner != "" && (err != nil || len(printed.Messages) != 1 || bus.delivered != 1) {
				t.Errorf("%s under its own name: err %v, printed %s, acknowledged %d", name, err, raw, bus.delivered)
			}
		}
	}
}

// WO-519@v1: a session taken between the join and the read is refused too
func TestListenRefusesASessionTakenWhileItJoins(t *testing.T) {
	bus := newSessionBus(t, "")
	bus.stealAt = "agent/thief"
	command, args := talkAs(bus.URL)["listen"]()
	raw, printed, err := runTalk(t, command, args...)
	if err == nil || printed.Status != "blocked" || len(printed.Messages) != 0 || bus.delivered != 0 {
		t.Errorf("err = %v, printed %s, acknowledged %d", err, raw, bus.delivered)
	}
}

// WO-519@v1: no command prints the session ID of the sender, even where a server sends it; say prints its own
func TestTalkPrintsNoSenderSessionID(t *testing.T) {
	for _, name := range []string{"inbox", "listen"} {
		bus := newSessionBus(t, "agent/b")
		command, args := talkAs(bus.URL)[name]()
		raw, _, err := runTalk(t, command, args...)
		if err != nil || !strings.Contains(raw, "m1") || strings.Contains(raw, "their-secret-session") {
			t.Errorf("%s: err %v, printed %s", name, err, raw)
		}
	}
	bus := newSessionBus(t, "agent/b")
	command, args := talkAs(bus.URL)["say"]()
	if raw, _, err := runTalk(t, command, args...); err != nil || !strings.Contains(raw, `"sender_session_id": "session-b"`) {
		t.Errorf("say: err %v, printed %s, want its own session ID", err, raw)
	}
}
