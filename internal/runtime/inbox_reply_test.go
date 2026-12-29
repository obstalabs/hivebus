package runtime

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-530@v1: one inbox reply stays within its budget, whatever a channel, a stored message or a session holds

// WO-530@v1: the contract: a released client reads at most 64 MiB; the server keeps the records within 16 MiB
const (
	replyBudget   = 16 << 20
	replyOverhead = 64 << 10 // the session and the frame around the records
)

// WO-530@v1: a server over a database the test also writes to, as an older server did
type replyBus struct {
	t                *testing.T
	url              string
	db               *sql.DB
	operator, worker string
}

// WO-530@v1: a server with login off or on, over its own database
func newReplyBus(t *testing.T, login bool) *replyBus {
	t.Helper()
	path := t.TempDir() + "/hivebus.db"
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bus := &replyBus{t: t}
	var keys *KeyStore
	if login {
		bus.operator, bus.worker = "operator-of-this-test", "worker-of-this-test"
		entries, err := json.Marshal([]TokenEntry{
			{ID: "o", KeyHash: HashToken(bus.operator), Role: RoleOperator},
			{ID: "w", KeyHash: HashToken(bus.worker), Role: RoleWorker},
		})
		if err == nil {
			keys, err = ParseKeyStore(entries)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(NewHandler(st, artifacts, keys))
	t.Cleanup(server.Close)
	bus.url = server.URL
	bus.db, err = sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bus.db.Close() })
	return bus
}

// WO-530@v1: one request and the status and bytes that come back
func (bus *replyBus) request(method, path, token string, body any) (int, []byte) {
	bus.t.Helper()
	var encoded []byte
	if body != nil {
		encoded = marshalJSON(bus.t, body)
	}
	request, err := http.NewRequest(method, bus.url+path, bytes.NewReader(encoded))
	if err != nil {
		bus.t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		bus.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		bus.t.Fatal(err)
	}
	return response.StatusCode, data
}

// WO-530@v1: writes what only an older server could have stored
func (bus *replyBus) exec(statement string, values ...any) {
	bus.t.Helper()
	result, err := bus.db.Exec(statement, values...)
	if err != nil {
		bus.t.Fatal(err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		bus.t.Fatalf("%s changed %d rows: %v", statement, changed, err)
	}
}

// WO-530@v1: joins a session with these capabilities and roles
func (bus *replyBus) register(session, participant string, capabilities []string) {
	bus.t.Helper()
	status, data := bus.request(http.MethodPost, "/v0/agents/sessions/register", bus.worker, map[string]any{
		"agent_id": participant, "installation_id": "local", "session_id": session, "participant_id": participant,
		"delivery_mode": "queued_delivery", "session_status": "online",
		"lease_expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		"capabilities":     capabilities, "roles": capabilities,
	})
	if status != http.StatusCreated {
		bus.t.Fatalf("register %s: %d %.300s", participant, status, data)
	}
}

// WO-530@v1: stores a channel and returns the server's status
func (bus *replyBus) channel(fields map[string]any) (int, []byte) {
	bus.t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	body := map[string]any{"channel_id": "c", "display_name": "c", "created_at": now, "updated_at": now}
	for key, value := range fields {
		body[key] = value
	}
	return bus.request(http.MethodPost, "/v0/channels", bus.operator, body)
}

// WO-530@v1: queues one message for the reader
func (bus *replyBus) send(id, from, channel, body string) {
	bus.t.Helper()
	status, data := bus.request(http.MethodPost, "/v0/agents/messages/send", bus.operator, map[string]any{
		"message_id": id, "sender_session_id": "sender-session", "sender_participant_id": from,
		"target_participant_id": "agent/reader", "channel_id": channel, "body": body,
	})
	if status != http.StatusCreated {
		bus.t.Fatalf("send %s: %d %.300s", id, status, data)
	}
}

// WO-530@v1: what a reader is told
type replyRead struct {
	Session  map[string]any `json:"session"`
	Messages []struct {
		Message struct {
			MessageID string `json:"message_id"`
			ChannelID string `json:"channel_id"`
			Body      string `json:"body"`
		} `json:"message"`
		Channel json.RawMessage   `json:"channel"`
		Events  []json.RawMessage `json:"events"`
	} `json:"messages"`
	MoreWaiting bool `json:"more_waiting"`
	LeftOut     int  `json:"left_out"`
}

// WO-530@v1: the IDs a read shows
func (r replyRead) ids() []string {
	ids := make([]string, 0, len(r.Messages))
	for _, record := range r.Messages {
		ids = append(ids, record.Message.MessageID)
	}
	return ids
}

// WO-530@v1: every read stays within the budget and carries nothing of a channel, a history or a session's lists
func (bus *replyBus) read() replyRead {
	bus.t.Helper()
	status, data := bus.request(http.MethodGet, "/v0/agents/sessions/reader-session/inbox", bus.worker, nil)
	if status != http.StatusOK {
		bus.t.Fatalf("inbox: %d %.300s", status, data)
	}
	if len(data) > replyBudget+replyOverhead {
		bus.t.Fatalf("inbox reply of %d bytes, over the budget of %d", len(data), replyBudget)
	}
	var read replyRead
	if err := json.Unmarshal(data, &read); err != nil {
		bus.t.Fatal(err)
	}
	for _, record := range read.Messages {
		if record.Channel != nil || len(record.Events) != 0 {
			bus.t.Fatalf("%s carries channel %.100s and %d events", record.Message.MessageID, record.Channel, len(record.Events))
		}
	}
	if read.Session["capabilities"] != nil || read.Session["roles"] != nil {
		bus.t.Fatalf("the reply carries the session's capabilities or roles")
	}
	return read
}

// WO-530@v1: text that takes six bytes a byte in JSON
func grown(bytes int) string { return strings.Repeat("<", bytes) }

// WO-530@v1: 32 messages in a channel, which the database then gives text no new request could store
func floodThrough(bus *replyBus, column, value string) replyRead {
	bus.t.Helper()
	if status, data := bus.channel(nil); status != http.StatusCreated {
		bus.t.Fatalf("channel: %d %.300s", status, data)
	}
	for number := range 32 {
		bus.send(fmt.Sprintf("m%02d", number), "agent/sender", "c", "hello")
	}
	bus.exec("UPDATE agent_channels SET "+column+" = ? WHERE channel_id = 'c'", value)
	return bus.read()
}

// WO-530@v1: every case that passed the 64 MiB a client reads (red team round 3), with login off and on
func TestInboxReplyStaysWithinItsBudget(t *testing.T) {
	participants := make([]string, 100_000)
	for number := range participants {
		participants[number] = fmt.Sprintf("agent/p%06d", number)
	}
	stored := map[string][2]string{
		"a large channel description":  {"description", grown(370_000)},
		"a large channel display name": {"display_name", grown(370_000)},
		"one long allowed role":        {"allowed_roles", grown(370_000)},
		"100,000 allowed participants": {"allowed_participants", strings.Join(participants, "\n")},
	}
	for _, login := range []bool{false, true} {
		for name, change := range stored {
			t.Run(fmt.Sprintf("%s, login %t", name, login), func(t *testing.T) {
				bus := newReplyBus(t, login)
				bus.register("reader-session", "agent/reader", []string{"x"})
				read := floodThrough(bus, change[0], change[1])
				if len(read.Messages) != 32 || read.MoreWaiting || read.LeftOut != 0 || read.Messages[0].Message.ChannelID != "c" {
					t.Fatalf("got %d messages, more %t, left out %d", len(read.Messages), read.MoreWaiting, read.LeftOut)
				}
			})
		}
		t.Run(fmt.Sprintf("large bodies stored earlier, login %t", login), func(t *testing.T) {
			bus := newReplyBus(t, login)
			bus.register("reader-session", "agent/reader", []string{"x"})
			for number := range 32 {
				bus.send(fmt.Sprintf("m%02d", number), "agent/sender", "", "hello")
			}
			bus.exec("UPDATE agent_messages SET body = ?", grown(370_000))
			var seen []string
			for reads := 0; len(seen) < 32; reads++ {
				read := bus.read()
				if reads > 10 || len(read.Messages) == 0 || read.LeftOut != 0 || read.MoreWaiting != (len(seen)+len(read.Messages) < 32) {
					t.Fatalf("after %d: %d messages, more %t, left out %d", len(seen), len(read.Messages), read.MoreWaiting, read.LeftOut)
				}
				for _, id := range read.ids() {
					status, data := bus.request(http.MethodPost, "/v0/agents/messages/"+id+"/deliver", bus.worker,
						map[string]any{"session_id": "reader-session"})
					if status != http.StatusOK {
						t.Fatalf("deliver %s: %d %.300s", id, status, data)
					}
					seen = append(seen, id)
				}
			}
			for number, id := range seen {
				if id != fmt.Sprintf("m%02d", number) {
					t.Fatalf("message %d is %s; order or content lost: %v", number, id, seen)
				}
			}
		})
		t.Run(fmt.Sprintf("a body over the budget by itself, login %t", login), func(t *testing.T) {
			bus := newReplyBus(t, login)
			bus.register("reader-session", "agent/reader", []string{"x"})
			bus.send("big-1", "agent/sender", "", "hello")
			bus.send("big-2", "agent/sender", "", "hello")
			bus.exec("UPDATE agent_messages SET body = ?", grown(3_000_000))
			if read := bus.read(); len(read.Messages) != 0 || read.LeftOut != 2 {
				t.Fatalf("nothing fits: got %v, left out %d, want a count of 2", read.ids(), read.LeftOut)
			}
			bus.send("small", "agent/sender", "", "hello")
			if read := bus.read(); strings.Join(read.ids(), " ") != "small" || read.LeftOut != 2 {
				t.Fatalf("got %v, left out %d, want the small one and a count of 2", read.ids(), read.LeftOut)
			}
		})
		t.Run(fmt.Sprintf("a session with huge capabilities and roles, login %t", login), func(t *testing.T) {
			bus := newReplyBus(t, login)
			bus.register("reader-session", "agent/reader", []string{strings.Repeat("c", 12_000_000)})
			bus.send("m", "agent/sender", "", "hello")
			if read := bus.read(); strings.Join(read.ids(), " ") != "m" {
				t.Fatalf("got %v", read.ids())
			}
		})
		t.Run(fmt.Sprintf("control: every field at its limit, login %t", login), func(t *testing.T) {
			bus := newReplyBus(t, login)
			bus.register("reader-session", "agent/reader", []string{"x"})
			from := "agent/" + strings.Repeat("s", 250)
			for number := range 32 {
				bus.send(fmt.Sprintf("m%02d", number), from, "", grown(64<<10))
			}
			if read := bus.read(); len(read.Messages) != 32 || read.MoreWaiting || read.LeftOut != 0 {
				t.Fatalf("got %d messages, more %t, left out %d", len(read.Messages), read.MoreWaiting, read.LeftOut)
			}
		})
		t.Run(fmt.Sprintf("names stored earlier, login %t", login), func(t *testing.T) {
			for _, name := range []string{"agent/" + strings.Repeat("s", 300), "x stranger"} {
				bus := newReplyBus(t, login)
				bus.register("reader-session", "agent/reader", []string{"x"})
				for number := range 40 {
					bus.send(fmt.Sprintf("old%02d", number), "agent/sender", "", "hello")
				}
				bus.exec("UPDATE agent_messages SET channel_id = ?", name) // a refused sender name is only left empty
				bus.send("new", "agent/sender", "", "hello")
				if read := bus.read(); strings.Join(read.ids(), " ") != "new" || read.LeftOut != 40 || read.MoreWaiting {
					t.Fatalf("%.20s: got %v, left out %d, more %t", name, read.ids(), read.LeftOut, read.MoreWaiting)
				}
			}
		})
	}
}

// WO-530@v1: what a channel may hold is bounded where it is stored, and a refusal says so
func TestChannelFieldsAreBoundedWhereStored(t *testing.T) {
	bus := newReplyBus(t, false)
	longest := "agent/" + strings.Repeat("p", 250)
	many := func(count int) []string {
		names := make([]string, count)
		for number := range names {
			names[number] = fmt.Sprintf("agent/p%05d", number)
		}
		return names
	}
	for name, test := range map[string]struct {
		fields map[string]any
		status int
	}{
		"at the limits": {map[string]any{
			"channel_id": strings.Repeat("c", 256), "display_name": strings.Repeat("d", 256),
			"description": strings.Repeat("e", 4096), "allowed_participants": many(1024),
			"allowed_agents": []string{longest}, "allowed_roles": []string{strings.Repeat("r", 256)},
		}, http.StatusCreated},
		"channel_id":           {map[string]any{"channel_id": strings.Repeat("c", 257)}, http.StatusRequestEntityTooLarge},
		"display_name":         {map[string]any{"display_name": strings.Repeat("d", 257)}, http.StatusRequestEntityTooLarge},
		"description":          {map[string]any{"description": strings.Repeat("e", 4097)}, http.StatusRequestEntityTooLarge},
		"participant":          {map[string]any{"allowed_participants": []string{longest + "p"}}, http.StatusRequestEntityTooLarge},
		"agent":                {map[string]any{"allowed_agents": []string{longest + "p"}}, http.StatusRequestEntityTooLarge},
		"role":                 {map[string]any{"allowed_roles": []string{strings.Repeat("r", 257)}}, http.StatusRequestEntityTooLarge},
		"too many of a list":   {map[string]any{"allowed_participants": many(1025)}, http.StatusRequestEntityTooLarge},
		"too many agent names": {map[string]any{"allowed_agents": many(1025)}, http.StatusRequestEntityTooLarge},
		"too many roles":       {map[string]any{"allowed_roles": many(1025)}, http.StatusRequestEntityTooLarge},
	} {
		if status, data := bus.channel(test.fields); status != test.status {
			t.Errorf("%s: status %d, want %d: %.200s", name, status, test.status, data)
		}
	}
}
