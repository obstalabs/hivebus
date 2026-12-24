package runtime

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-415@v2: a server with two workers and an operator; each bearer value is just the ID.
type sessionBus struct {
	t       *testing.T
	handler http.Handler
}

// WO-415@v2: a server with two worker tokens and an operator token.
func newSessionBus(t *testing.T) sessionBus {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	keys := testKeys(t,
		TokenEntry{ID: "alice", KeyHash: HashToken("alice"), Role: RoleWorker},
		TokenEntry{ID: "bob", KeyHash: HashToken("bob"), Role: RoleWorker},
		TokenEntry{ID: "op", KeyHash: HashToken("op"), Role: RoleOperator})
	return sessionBus{t: t, handler: NewHandler(st, nil, keys)}
}

// WO-415@v2: one request with one token.
func (b sessionBus) do(as, method, path, body string) (int, string) {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+as)
	response := httptest.NewRecorder()
	b.handler.ServeHTTP(response, request)
	return response.Code, strings.TrimSpace(response.Body.String())
}

// WO-415@v2: register or heartbeat, as the token `as`, for a participant and session.
func (b sessionBus) session(as, verb, participant, session string) (int, string) {
	return b.sessionUntil(as, verb, participant, session, "2126-01-01T00:00:00Z")
}

// WO-415@v2: the same, with the session's lease deadline stated.
func (b sessionBus) sessionUntil(as, verb, participant, session, until string) (int, string) {
	return b.do(as, http.MethodPost, "/v0/agents/sessions/"+verb, fmt.Sprintf(
		`{"agent_id":%q,"installation_id":"i","session_id":%q,"participant_id":%q,`+
			`"delivery_mode":"queued_delivery","session_status":"online","lease_expires_at":%q}`,
		participant, session, participant, until))
}

// WO-415@v2: registers a session and fails the test if refused.
func (b sessionBus) register(participant, session string) {
	b.t.Helper()
	if code, body := b.session(participant, "register", participant, session); code != http.StatusCreated {
		b.t.Fatalf("register %s/%s = %d: %s", participant, session, code, body)
	}
}

// WO-415@v2: queues a message as the operator.
func (b sessionBus) send(message, target string) {
	b.t.Helper()
	code, body := b.do("op", http.MethodPost, "/v0/agents/messages/send", fmt.Sprintf(
		`{"message_id":%q,"sender_session_id":"s","sender_participant_id":"op","target_participant_id":%q,"body":"x"}`,
		message, target))
	if code != http.StatusCreated {
		b.t.Fatalf("send %s = %d: %s", message, code, body)
	}
}

// WO-415@v2: marks a message delivered with one token.
func (b sessionBus) deliver(as, message, session string) (int, string) {
	return b.do(as, http.MethodPost, "/v0/agents/messages/"+message+"/deliver", fmt.Sprintf(`{"session_id":%q}`, session))
}

// WO-415@v2: reads a session's inbox with one token.
func (b sessionBus) inbox(as, session string) (int, string) {
	return b.do(as, http.MethodGet, "/v0/agents/sessions/"+session+"/inbox", "")
}

// WO-415@v2: a worker token speaks only for the participant whose ID is the token's.
func TestSessionRoutesActOnlyForTheToken(t *testing.T) {
	for _, verb := range []string{"register", "heartbeat"} {
		t.Run("POST sessions/"+verb+" participant_name", func(t *testing.T) {
			b := newSessionBus(t)
			b.register("alice", "s-alice")
			if code, body := b.session("bob", verb, "alice", "s-alice"); code != http.StatusForbidden {
				t.Errorf("bob for alice = %d: %s", code, body)
			}
		})
	}

	t.Run("POST sessions/register session_owner", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-alice")
		b.send("m1", "alice")
		for _, as := range []string{"bob", "op"} {
			code, body := b.session(as, "register", "bob", "s-alice")
			if code != http.StatusConflict || strings.Contains(body, "alice") {
				t.Errorf("%s taking alice's session = %d: %s", as, code, body)
			}
		}
		if code, body := b.inbox("alice", "s-alice"); code != http.StatusOK || !strings.Contains(body, `"m1"`) {
			t.Errorf("alice's inbox afterwards = %d: %s", code, body)
		}
		b.register("alice", "s-alice") // registering one's own session again still works
	})

	t.Run("POST sessions/heartbeat session_owner", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-old")
		b.register("alice", "s-new") // replaces s-old
		b.register("bob", "s-bob")
		unknownCode, unknown := b.session("alice", "heartbeat", "alice", "s-none")
		if unknownCode != http.StatusNotFound {
			t.Errorf("heartbeat of an unknown session = %d: %s", unknownCode, unknown)
		}
		for name, session := range map[string]string{"replaced": "s-old", "another's": "s-bob"} {
			if code, body := b.session("alice", "heartbeat", "alice", session); code != http.StatusNotFound || body != unknown {
				t.Errorf("heartbeat of %s session = %d: %s", name, code, body)
			}
		}
		// Another's expired session is no more renewable than a live one.
		if code, body := b.sessionUntil("bob", "heartbeat", "bob", "s-bob", "2001-01-01T00:00:00Z"); code != http.StatusOK {
			t.Fatalf("bob shortening his lease = %d: %s", code, body)
		}
		if code, body := b.session("alice", "heartbeat", "alice", "s-bob"); code != http.StatusNotFound || body != unknown {
			t.Errorf("heartbeat of another's expired session = %d: %s", code, body)
		}
		if code, _ := b.inbox("alice", "s-old"); code != http.StatusNotFound {
			t.Errorf("the replaced session came back: inbox = %d", code)
		}
		code, body := b.sessionUntil("alice", "heartbeat", "alice", "s-new", "2127-01-01T00:00:00Z")
		if code != http.StatusOK {
			t.Errorf("heartbeat of a live session = %d: %s", code, body)
		}
		if _, inbox := b.inbox("alice", "s-new"); !strings.Contains(inbox, "2127-01-01T00:00:00Z") {
			t.Errorf("the renewal was not stored: %s", inbox)
		}
		// Expired but not replaced: nothing newer registered, so its owner may keep it (design point 1).
		if code, body := b.sessionUntil("alice", "heartbeat", "alice", "s-new", "2001-01-01T00:00:00Z"); code != http.StatusOK {
			t.Fatalf("shortening one's own lease = %d: %s", code, body)
		}
		if code, _ := b.inbox("alice", "s-new"); code != http.StatusNotFound {
			t.Errorf("inbox of an expired session = %d", code)
		}
		if code, body := b.session("alice", "heartbeat", "alice", "s-new"); code != http.StatusOK {
			t.Errorf("heartbeat of an expired, unreplaced session = %d: %s", code, body)
		}
		if _, inbox := b.inbox("alice", "s-new"); !strings.Contains(inbox, "2126-01-01T00:00:00Z") {
			t.Errorf("the renewal of an expired session was not stored: %s", inbox)
		}
	})

	t.Run("GET sessions/inbox session_owner", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-alice")
		unknownCode, unknown := b.inbox("bob", "s-none")
		code, body := b.inbox("bob", "s-alice")
		if unknownCode != http.StatusNotFound || code != unknownCode || body != unknown {
			t.Errorf("another's inbox = %d %s, unknown = %d %s", code, body, unknownCode, unknown)
		}
	})

	t.Run("POST messages/deliver session_owner", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-alice")
		b.send("m1", "alice")
		unknownCode, unknown := b.deliver("bob", "m1", "s-none")
		code, body := b.deliver("bob", "m1", "s-alice")
		if unknownCode != http.StatusNotFound || code != unknownCode || body != unknown {
			t.Errorf("deliver with another's session = %d %s, unknown = %d %s", code, body, unknownCode, unknown)
		}
	})

	t.Run("POST messages/deliver channel_entry before state", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-alice")
		channel := func(member string) {
			code, body := b.do("op", http.MethodPost, "/v0/channels", fmt.Sprintf(
				`{"channel_id":"ops","display_name":"Ops","restricted":true,"allowed_participants":[%q]}`, member))
			if code != http.StatusCreated {
				t.Fatalf("channel = %d: %s", code, body)
			}
		}
		channel("alice")
		code, body := b.do("op", http.MethodPost, "/v0/agents/messages/send",
			`{"message_id":"m1","sender_session_id":"s","sender_participant_id":"op","target_participant_id":"alice",`+
				`"channel_id":"ops","body":"x"}`)
		if code != http.StatusCreated {
			t.Fatalf("send = %d: %s", code, body)
		}
		if code, body := b.deliver("alice", "m1", "s-alice"); code != http.StatusOK {
			t.Fatalf("delivery = %d: %s", code, body)
		}
		channel("bob") // alice is no longer admitted
		unknownCode, unknown := b.deliver("alice", "m-none", "s-alice")
		if code, body := b.deliver("alice", "m1", "s-alice"); code != unknownCode || body != unknown {
			t.Errorf("finalized message in a closed channel = %d %s, unknown = %d %s", code, body, unknownCode, unknown)
		}
	})

	t.Run("POST messages/deliver message_recipient", func(t *testing.T) {
		b := newSessionBus(t)
		b.register("alice", "s-alice")
		b.register("bob", "s-bob")
		b.send("m1", "alice")
		unknownCode, unknown := b.deliver("bob", "m-none", "s-bob")
		check := func(when string) {
			if code, body := b.deliver("bob", "m1", "s-bob"); code != unknownCode || body != unknown {
				t.Errorf("%s: another's message = %d %s, unknown = %d %s", when, code, body, unknownCode, unknown)
			}
		}
		if unknownCode != http.StatusNotFound {
			t.Fatalf("unknown message = %d: %s", unknownCode, unknown)
		}
		check("queued")
		if code, body := b.deliver("alice", "m1", "s-alice"); code != http.StatusOK {
			t.Fatalf("alice's own delivery = %d: %s", code, body)
		}
		check("delivered") // ownership is answered before state
		if code, body := b.deliver("alice", "m1", "s-alice"); code != http.StatusConflict {
			t.Errorf("delivering one's own message twice = %d: %s", code, body)
		}
	})
}

// WO-428: a newer session replaces every older one, so an offline one cannot come back by heartbeat.
func TestRegisterReplacesOfflineSessions(t *testing.T) {
	b := newSessionBus(t)
	b.register("alice", "s-old")
	b.register("bob", "s-bob")
	for as, session := range map[string]string{"alice": "s-old", "bob": "s-bob"} {
		code, body := b.do(as, http.MethodPost, "/v0/agents/sessions/heartbeat", fmt.Sprintf(
			`{"session_id":%q,"participant_id":%q,"agent_id":"agent","installation_id":"host",`+
				`"delivery_mode":"queued_delivery",`+
				`"session_status":"offline","lease_expires_at":"2126-01-01T00:00:00Z"}`, session, as))
		if code != http.StatusOK {
			t.Fatalf("going offline = %d: %s", code, body)
		}
	}
	b.register("alice", "s-new")

	if code, body := b.session("alice", "heartbeat", "alice", "s-old"); code != http.StatusNotFound {
		t.Errorf("heartbeat of the replaced offline session = %d: %s", code, body)
	}
	if code, body := b.session("bob", "heartbeat", "bob", "s-bob"); code != http.StatusOK {
		t.Errorf("another participant's offline session = %d: %s", code, body)
	}
}
