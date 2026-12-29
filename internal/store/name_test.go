package store

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-516@v1: agents type names into commands, so a name a shell or a command line would read as more than a name is
// refused where it would be stored, and one stored by an earlier version is left out of inboxes.

// WO-516@v1: names that must never be stored, one of each kind of trouble
var unusableNames = []string{"x; touch pwned", "$(id)", "a b", "--server=x", "a'b", "-n", "é"}

// WO-516@v1: a session registration with every name in order
func namedSession(now time.Time) model.AgentSessionPayload {
	return model.AgentSessionPayload{
		AgentID:        "agent/n",
		InstallationID: "install-n",
		SessionID:      "session-n",
		ParticipantID:  "agent/n",
		DeliveryMode:   model.AgentDeliveryQueued,
		SessionStatus:  model.AgentSessionOnline,
		LeaseExpiresAt: now.Add(time.Hour).Format(time.RFC3339),
	}
}

// WO-516@v1: register refuses an unusable name in each name field and names the field
func TestRegisterRefusesUnusableNames(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()
	register := func(change func(*model.AgentSessionPayload)) error {
		payload := namedSession(now)
		change(&payload)
		_, err := st.RegisterAgentSession(context.Background(), payload, model.MessageTypeAgentSessionRegistered, now)
		return err
	}

	// only a session marked replaced may name the one it replaced
	replacing := func(p *model.AgentSessionPayload, v string) {
		p.SessionStatus, p.ReplacesSessionID = model.AgentSessionReplaced, v
	}
	fields := map[string]func(*model.AgentSessionPayload, string){
		"agent_id":            func(p *model.AgentSessionPayload, v string) { p.AgentID = v },
		"session_id":          func(p *model.AgentSessionPayload, v string) { p.SessionID = v },
		"participant_id":      func(p *model.AgentSessionPayload, v string) { p.ParticipantID = v },
		"replaces_session_id": replacing,
	}
	for field, set := range fields {
		for _, name := range unusableNames {
			err := register(func(p *model.AgentSessionPayload) { set(p, name) })
			if err == nil || !strings.Contains(err.Error(), "invalid "+field) {
				t.Errorf("register with %s %q: err = %v, want a refusal that names the field", field, name, err)
			}
		}
	}
	if err := register(func(p *model.AgentSessionPayload) { replacing(p, "session-old") }); err != nil {
		t.Fatalf("control: %v", err)
	}
}

// WO-516@v1: a send with an unusable name in any name field is refused
func TestSendRefusesUnusableNames(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()
	input := AgentMessageInput{
		SenderSessionID:     "session-a",
		SenderParticipantID: "agent/a",
		TargetParticipantID: "agent/b",
		Body:                "hello",
		TTL:                 time.Hour,
	}
	queue := func(id string, change func(*AgentMessageInput)) error {
		changed := input
		changed.MessageID = id
		change(&changed)
		_, err := st.QueueAgentMessage(context.Background(), changed, now)
		return err
	}

	fields := map[string]func(*AgentMessageInput, string){
		"sender_session_id":     func(m *AgentMessageInput, v string) { m.SenderSessionID = v },
		"sender_participant_id": func(m *AgentMessageInput, v string) { m.SenderParticipantID = v },
		"target_participant_id": func(m *AgentMessageInput, v string) { m.TargetParticipantID = v },
		"channel_id":            func(m *AgentMessageInput, v string) { m.ChannelID = v },
	}
	number := 0
	for field, set := range fields {
		for _, name := range unusableNames {
			number++
			err := queue("m"+strconv.Itoa(number), func(m *AgentMessageInput) { set(m, name) })
			if err == nil || !strings.Contains(err.Error(), "invalid "+field) {
				t.Errorf("send with %s %q: err = %v, want a refusal that names the field", field, name, err)
			}
		}
	}
	if err := queue("control", func(*AgentMessageInput) {}); err != nil {
		t.Fatalf("control: %v", err)
	}
}

// WO-516@v1: a channel definition with an unusable channel, participant or agent name is refused
func TestChannelRefusesUnusableNames(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()
	define := func(change func(*model.Channel)) error {
		channel := model.Channel{
			ChannelID: "hivebus.asks", DisplayName: "Asks: who, what; all welcome", Restricted: true,
			AllowedParticipants: []string{"agent/a"}, AllowedAgents: []string{"agent/a"},
			AllowedRoles: []string{"participant"}, CreatedAt: now, UpdatedAt: now,
		}
		change(&channel)
		_, err := st.UpsertChannel(context.Background(), channel)
		return err
	}

	fields := map[string]func(*model.Channel, string){
		"channel_id":           func(c *model.Channel, v string) { c.ChannelID = v },
		"allowed_participants": func(c *model.Channel, v string) { c.AllowedParticipants = []string{"agent/a", v} },
		"allowed_agents":       func(c *model.Channel, v string) { c.AllowedAgents = []string{v} },
	}
	for field, set := range fields {
		for _, name := range unusableNames {
			err := define(func(c *model.Channel) { set(c, name) })
			if err == nil || !strings.Contains(err.Error(), "invalid "+field) {
				t.Errorf("channel with %s %q: err = %v, want a refusal that names the field", field, name, err)
			}
		}
	}
	// a display name is free text; only names and IDs that are typed into commands are held to the rule
	if err := define(func(*model.Channel) {}); err != nil {
		t.Fatalf("control: %v", err)
	}
}

// WO-516@v1: a message as an earlier version may have stored it, with any names
func insertMisnamedMessage(t *testing.T, st *Store, id string, names [4]string, at time.Time) {
	t.Helper()
	if _, err := st.db.Exec(`
		INSERT INTO agent_messages (
			message_id, sender_session_id, sender_participant_id, target_participant_id, target_agent_id, channel_id,
			body, created_at, expires_at, state, delivered_session_id, delivered_at, reason
		) VALUES (?, ?, ?, 'agent/b', ?, ?, 'old', ?, ?, ?, '', '', '')
	`, id, names[0], names[1], names[2], names[3], formatTime(at), formatTime(at.Add(time.Hour)),
		string(model.DeliveryReceiptQueued)); err != nil {
		t.Fatal(err)
	}
}

// WO-516@v1: stored messages with an unusable name take none of an inbox's room, so later messages still arrive
func TestPeekAgentInboxLeavesOutUnusableNames(t *testing.T) {
	st := openMessageIDStore(t)
	now := time.Now().UTC()
	registerReader(t, st, now)

	places := [][4]string{
		{"session-a", "agent/a", "", "$(id)"},
		{"session-a", "agent/a", "", "x; touch pwned"},
		{"session-a", "agent/a", "", "a b"},
		{"session-a", "agent/a", "", "--channel"},
	}
	for n := range defaultInboxLimit + 1 {
		insertMisnamedMessage(t, st, "old-"+strconv.Itoa(n), places[n%len(places)],
			now.Add(time.Duration(n)*time.Millisecond))
	}
	if err := queueWithID(st, "honest", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	_, records, _, err := st.PeekAgentInbox(context.Background(), "session-b", now.Add(2*time.Second), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Message.MessageID != "honest" {
		ids := []string{}
		for _, record := range records {
			ids = append(ids, record.Message.MessageID)
		}
		t.Fatalf("records = %v, want only the honest one", ids)
	}
}
