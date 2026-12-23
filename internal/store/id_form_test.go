package store

import (
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-414: every write that takes a new ID or label refuses one outside the stated form, and nothing is trimmed.
func TestWritesRefuseOutOfFormIDs(t *testing.T) {
	now := time.Date(2026, 4, 18, 2, 0, 0, 0, time.UTC)
	register := func(change func(*model.AgentSessionPayload)) func(*testing.T, *Store) error {
		return func(t *testing.T, st *Store) error {
			payload := sampleAgentSessionPayload("sess_1", "codex/hivebus", now.Add(time.Hour))
			change(&payload)
			_, err := st.RegisterAgentSession(t.Context(), LocalCaller(), payload, model.MessageTypeAgentSessionRegistered, now)
			return err
		}
	}
	queue := func(change func(*AgentMessageInput)) func(*testing.T, *Store) error {
		return func(t *testing.T, st *Store) error {
			input := AgentMessageInput{
				MessageID: "msg_1", SenderSessionID: "sess_op", SenderParticipantID: "agent.dispatch",
				TargetParticipantID: "codex/hivebus", Body: "hello", TTL: time.Hour,
			}
			change(&input)
			target := sampleAgentSessionPayload("sess_1", "codex/hivebus", now.Add(time.Hour))
			if _, err := st.RegisterAgentSession(t.Context(), LocalCaller(), target, model.MessageTypeAgentSessionRegistered, now); err != nil {
				t.Fatalf("register target: %v", err)
			}
			_, err := st.QueueAgentMessage(t.Context(), input, now)
			return err
		}
	}
	envelope := func(change func(*model.Envelope)) func(*testing.T, *Store) error {
		return func(t *testing.T, st *Store) error {
			if _, err := st.AppendThread(t.Context(), sampleThread()); err != nil {
				t.Fatalf("append thread: %v", err)
			}
			task := sampleWorkerTask(sampleThread().ThreadID, "msg_task", "idem_task", "worker.smokevm")
			change(&task)
			return st.AppendEnvelope(t.Context(), task)
		}
	}
	thread := func(change func(*model.Thread)) func(*testing.T, *Store) error {
		return func(t *testing.T, st *Store) error {
			value := sampleThread()
			change(&value)
			_, err := st.AppendThread(t.Context(), value)
			return err
		}
	}
	channel := func(change func(*model.Channel)) func(*testing.T, *Store) error {
		return func(t *testing.T, st *Store) error {
			value := model.Channel{ChannelID: "ops", DisplayName: "Ops", Restricted: true, AllowedParticipants: []string{"codex/hivebus"}, CreatedAt: now, UpdatedAt: now}
			change(&value)
			_, err := st.UpsertChannel(t.Context(), value)
			return err
		}
	}

	refused := map[string]func(*testing.T, *Store) error{
		"session: padded participant": register(func(p *model.AgentSessionPayload) { p.ParticipantID = "codex " }),
		"session: agent with space":   register(func(p *model.AgentSessionPayload) { p.AgentID = "a b" }),
		"session: slash in session":   register(func(p *model.AgentSessionPayload) { p.SessionID = "sess/1" }),
		"session: padded capability":  register(func(p *model.AgentSessionPayload) { p.Capabilities = []string{" x"} }),
		"session: newline in role":    register(func(p *model.AgentSessionPayload) { p.Roles = []string{"a\nb"} }),
		"session: padded handle":      register(func(p *model.AgentSessionPayload) { p.Handle = "rev " }),
		"session: padded repository":  register(func(p *model.AgentSessionPayload) { p.Repository = " org/repo" }),
		"session: replaces a bad id": register(func(p *model.AgentSessionPayload) {
			p.ReplacesSessionID, p.SessionStatus = "a/b", model.AgentSessionReplaced
		}),
		"message: padded target":     queue(func(m *AgentMessageInput) { m.TargetParticipantID = "codex " }),
		"message: bad sender":        queue(func(m *AgentMessageInput) { m.SenderParticipantID = "a b" }),
		"message: slash in session":  queue(func(m *AgentMessageInput) { m.SenderSessionID = "a/b" }),
		"envelope: bad recipient":    envelope(func(e *model.Envelope) { e.To = []string{"worker smokevm"} }),
		"envelope: padded sender":    envelope(func(e *model.Envelope) { e.From = " collector.nullbot" }),
		"thread: padded participant": thread(func(v *model.Thread) { v.Participants[0].ID = "collector.nullbot " }),
		"thread: padded capability":  thread(func(v *model.Thread) { v.Participants[0].Capabilities = []string{"x "} }),
		"channel: bad participant":   channel(func(c *model.Channel) { c.AllowedParticipants = []string{"a b"} }),
		"channel: bad agent":         channel(func(c *model.Channel) { c.AllowedAgents = []string{"a b"} }),
		"channel: padded role":       channel(func(c *model.Channel) { c.AllowedRoles = []string{"role "} }),
		"claim: bad worker id": func(t *testing.T, st *Store) error {
			_, err := st.ClaimTask(t.Context(), LocalCaller(), "a b", "msg_task", model.Envelope{}, time.Minute, now)
			return err
		},
		// the write a transaction makes, not only the direct append
		"claim: bad recipient in the accept": func(t *testing.T, st *Store) error {
			if _, err := st.AppendThread(t.Context(), sampleThread()); err != nil {
				t.Fatalf("append thread: %v", err)
			}
			task := sampleWorkerTask(sampleThread().ThreadID, "msg_task", "idem_task", "worker.smokevm")
			if err := st.AppendEnvelope(t.Context(), task); err != nil {
				t.Fatalf("append task: %v", err)
			}
			accepted := sampleAcceptedEnvelope(task, "worker.smokevm", "msg_accepted", "idem_accepted", now)
			accepted.To = []string{"collector nullbot"}
			_, err := st.ClaimTask(t.Context(), LocalCaller(), "worker.smokevm", task.MessageID, accepted, time.Minute, now)
			return err
		},
		"poll: bad worker id": func(t *testing.T, st *Store) error {
			_, err := st.PollTask(t.Context(), LocalCaller(), "a b", nil, now)
			return err
		},
	}
	for name, write := range refused {
		t.Run(name, func(t *testing.T) {
			// The message has to be the form refusal, not some other failure.
			if err := write(t, openTestStore(t)); err == nil || !strings.Contains(err.Error(), "must be a valid") {
				t.Errorf("error = %v, want the ID form refusal", err)
			}
		})
	}

	accepted := map[string]func(*testing.T, *Store) error{
		"session":  register(func(*model.AgentSessionPayload) {}),
		"message":  queue(func(*AgentMessageInput) {}),
		"envelope": envelope(func(*model.Envelope) {}),
		"thread":   thread(func(*model.Thread) {}),
		"channel":  channel(func(*model.Channel) {}),
	}
	for name, write := range accepted {
		t.Run("in form: "+name, func(t *testing.T) {
			if err := write(t, openTestStore(t)); err != nil {
				t.Error(err)
			}
		})
	}
}
