package runtime

import (
	"strings"
	"testing"
)

// WO-530@v2: what an earlier version stored about a recipient's session neither hides a message nor grows the reply
func TestInboxWithAnEarlierSessionsFields(t *testing.T) {
	bus := newReplyBus(t, false)
	bus.register("reader-session", "agent/reader", []string{"x"})
	long := strings.Repeat("h", 100_000)
	bus.exec("UPDATE agent_sessions SET agent_id = ?", "no agent name")
	bus.exec("UPDATE agent_sessions SET host_alias = ?", long)
	bus.exec("UPDATE agent_sessions SET installation_id = ?", long)
	bus.send("new", "agent/sender", "", "hello")
	read := bus.read()
	if strings.Join(read.ids(), " ") != "new" || read.LeftOut != 0 {
		t.Errorf("got %v, left out %d, want the message sent now", read.ids(), read.LeftOut)
	}
	for _, field := range []string{"host_alias", "installation_id"} {
		if value, _ := read.Session[field].(string); len(value) > 256 {
			t.Errorf("the reply carries a %s of %d bytes", field, len(value))
		}
	}
}

// WO-530@v2: what a session may not read is not counted to it, whatever else is wrong with the message
func TestLeftOutCountsOnlyWhatTheSessionMayRead(t *testing.T) {
	bus := newReplyBus(t, false)
	bus.register("reader-session", "agent/reader", []string{"x"})
	if status, data := bus.channel(map[string]any{"restricted": true,
		"allowed_participants": []string{"agent/other"}}); status != 201 {
		t.Fatalf("channel: %d %.300s", status, data)
	}
	bus.send("hidden", "agent/sender", "c", "hello")
	bus.exec("UPDATE agent_messages SET sender_participant_id = ?", "no name")
	if read := bus.read(); len(read.Messages) != 0 || read.LeftOut != 0 {
		t.Errorf("got %v, left out %d, want nothing", read.ids(), read.LeftOut)
	}
}

// WO-530@v3: no field an earlier version stored at any length reaches a reply
func TestNoStoredSessionFieldMakesAReplyLarge(t *testing.T) {
	bus := newReplyBus(t, false)
	bus.register("reader-session", "agent/reader", []string{"x"})
	long := strings.Repeat("h", 100_000)
	for _, column := range []string{"agent_id", "replaces_session_id", "answer_public_key"} {
		bus.exec("UPDATE agent_sessions SET " + column + " = '" + long + "'")
	}
	status, sent := bus.request("POST", "/v0/agents/messages/send", "", map[string]any{"message_id": "m", "sender_session_id": "z",
		"sender_participant_id": "agent/sender", "target_participant_id": "agent/reader", "body": "hello"})
	if status != 201 || len(sent) > 4096 {
		t.Errorf("send: %d with %d bytes", status, len(sent))
	}
	read := bus.read()
	for _, field := range []string{"agent_id", "replaces_session_id", "answer_public_key"} {
		if value, _ := read.Session[field].(string); len(value) > 256 {
			t.Errorf("the inbox carries a %s of %d bytes", field, len(value))
		}
	}
}
