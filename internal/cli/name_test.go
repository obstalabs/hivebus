package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// WO-516@v1: a server older than this release can hold names that a shell or a command line reads as more than a name.
// inbox and listen leave such messages out, acknowledge only what they printed and say how many they left out.

// WO-516@v1: an older server: it serves what it is given, with no rule for names, and notes what it is asked
type olderBus struct {
	*httptest.Server
	messages []map[string]any
	leftOut  int            // WO-530@v1: what a newer server says it left out itself; this helper then stands in for one
	sent     map[string]any // WO-516@v2: when set, the reply to a send

	mu        sync.Mutex
	requests  int
	reads     int
	delivered []string
}

// WO-516@v1: starts an older server whose inbox holds these messages
func newOlderBus(t *testing.T, session map[string]any, messages ...map[string]any) *olderBus {
	t.Helper()
	bus := &olderBus{messages: messages}
	bus.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bus.mu.Lock()
		defer bus.mu.Unlock()
		bus.requests++
		reply := map[string]any{"status": "ok", "session": session}
		switch {
		case strings.HasSuffix(r.URL.Path, "/inbox"):
			bus.reads++
			records := []map[string]any{}
			for _, message := range bus.messages {
				records = append(records, map[string]any{"message": message})
			}
			reply["messages"] = records
			if bus.leftOut != 0 {
				reply["left_out"] = bus.leftOut // WO-530@v1
			}
		case strings.HasSuffix(r.URL.Path, "/deliver"):
			parts := strings.Split(r.URL.Path, "/")
			bus.delivered = append(bus.delivered, parts[len(parts)-2])
		case strings.HasSuffix(r.URL.Path, "/send"):
			w.WriteHeader(http.StatusCreated)
			reply = map[string]any{"status": "queued", "message": map[string]any{
				"message_id": "m1", "target_agent_id": "x; touch pwned",
			}}
			if bus.sent != nil {
				reply = bus.sent // WO-516@v2
			}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(bus.Close)
	return bus
}

// WO-516@v1: what inbox and listen print, with the count of what they left out
type talkPrinted struct {
	Status   string `json:"status"`
	Messages []struct {
		Message struct {
			MessageID string `json:"message_id"`
		} `json:"message"`
	} `json:"messages"`
	Delivered []string `json:"delivered"`
	LeftOut   int      `json:"left_out"`
	Error     string   `json:"error"`

	MoreWaiting bool `json:"more_waiting"`
}

// WO-516@v1: runs one talk command and returns what it printed, raw and read
func runTalk(t *testing.T, command *cobra.Command, args ...string) (string, talkPrinted, error) {
	t.Helper()
	command.SetArgs(args)
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	err := command.Execute()
	var printed talkPrinted
	if out.Len() > 0 {
		if decodeErr := json.Unmarshal(out.Bytes(), &printed); decodeErr != nil {
			t.Fatalf("printed %q: %v", out.String(), decodeErr)
		}
	}
	return out.String(), printed, err
}

// WO-516@v1: a queued message with these names
func olderMessage(id, senderSession, sender, targetAgent, channel string) map[string]any {
	return map[string]any{
		"message_id": id, "sender_session_id": senderSession, "sender_participant_id": sender,
		"target_participant_id": "agent/b", "target_agent_id": targetAgent, "channel_id": channel, "body": "hello",
	}
}

// WO-516@v1: names that must not be printed, one in each place a message can carry one
func misnamedMessages() []map[string]any {
	return []map[string]any{
		olderMessage("bad-1", "session-a", "x; touch pwned", "", ""),
		olderMessage("bad-2", "$(id)", "agent/a", "", ""),
		olderMessage("bad-3", "session-a", "agent/a", "a b", ""),
		olderMessage("bad-4", "session-a", "agent/a", "", "--server=http://elsewhere.example"),
		olderMessage("an id", "session-a", "agent/a", "", ""),
	}
}

// WO-516@v1: inbox and listen print only usable names, acknowledge only what they printed and count the rest
func TestTalkLeavesOutUnusableNames(t *testing.T) {
	honest := olderMessage("good", "session-a", "agent/a", "agent/b", "")
	honest["target_handle"] = "agent/myrepo#a1b2c3d4" // WO-516@v2: a handle is no name, and does not leave a message out
	session := map[string]any{"session_id": "session-b", "participant_id": "agent/b", "agent_id": "`id`"}
	for name, command := range map[string]func() *cobra.Command{"listen": newListenCommand, "inbox": newInboxCommand} {
		bus := newOlderBus(t, session, append(misnamedMessages(), honest)...)
		args := []string{"--server", bus.URL, "--insecure", "--session-id", "session-b", "--ack"}
		if name == "listen" {
			args = append(args, "--timeout", "0s")
		}
		raw, printed, err := runTalk(t, command(), args...)
		if err != nil {
			t.Fatalf("%s: %v (%s)", name, err, raw)
		}
		if len(printed.Messages) != 1 || printed.Messages[0].Message.MessageID != "good" || printed.LeftOut != 5 {
			t.Errorf("%s: printed %s, want only the honest message and left_out 5", name, raw)
		}
		for _, hidden := range []string{"touch", "$(id)", "a b", "elsewhere", "an id", "`id`"} {
			if strings.Contains(raw, hidden) {
				t.Errorf("%s: printed %q: %s", name, hidden, raw)
			}
		}
		if !slices.Equal(printed.Delivered, []string{"good"}) || !slices.Equal(bus.delivered, []string{"good"}) {
			t.Errorf("%s: delivered %v, asked to deliver %v, want only the honest one", name, printed.Delivered,
				bus.delivered)
		}
	}
}

// WO-516@v1: a full read from an older server that holds nothing printable ends at once and says why
func TestTalkSaysWhenAnOlderServerHoldsUpTheInbox(t *testing.T) {
	var messages []map[string]any
	for n := range 32 {
		messages = append(messages, olderMessage("bad-"+strconv.Itoa(n), "session-a", "x y", "", ""))
	}
	for name, command := range map[string]func() *cobra.Command{"listen": newListenCommand, "inbox": newInboxCommand} {
		bus := newOlderBus(t, nil, messages...)
		args := []string{"--server", bus.URL, "--insecure", "--session-id", "session-b", "--ack"}
		if name == "listen" {
			args = append(args, "--timeout", "60s")
		}
		started := time.Now()
		raw, printed, err := runTalk(t, command(), args...)
		if err == nil || printed.Status != "blocked" || printed.LeftOut != 32 || !printed.MoreWaiting ||
			!strings.Contains(printed.Error, "update") {
			t.Errorf("%s: err %v, printed %s, want an error that says to update the server", name, err, raw)
		}
		if time.Since(started) > 10*time.Second || bus.reads != 1 || len(bus.delivered) != 0 {
			t.Errorf("%s: %s, %d reads, delivered %v, want one read and nothing acknowledged", name,
				time.Since(started), bus.reads, bus.delivered)
		}
	}
}

// WO-516@v1: fewer than a full read hold nothing back, so listen keeps waiting and its timeout says what it left out
func TestListenTimeoutCountsWhatItLeftOut(t *testing.T) {
	bus := newOlderBus(t, nil, misnamedMessages()...)
	raw, printed, err := runTalk(t, newListenCommand(), "--server", bus.URL, "--insecure", "--session-id", "session-b",
		"--ack", "--timeout", "0s")
	if err != nil || printed.Status != "timeout" || printed.LeftOut != 5 || len(bus.delivered) != 0 {
		t.Fatalf("err %v, delivered %v, printed %s", err, bus.delivered, raw)
	}
}

// WO-530@v1: the server's own count is printed, added to the client's, with or without messages; below zero is nothing
func TestTalkCountsWhatTheServerLeftOut(t *testing.T) {
	honest := olderMessage("good", "", "agent/a", "agent/b", "")
	for name, test := range map[string]struct {
		messages []map[string]any
		server   int
		want     int
	}{
		"server only":             {[]map[string]any{honest}, 3, 3},
		"server and client":       {append(misnamedMessages(), honest), 3, 8},
		"nothing to show":         {nil, 2, 2},
		"a count below zero":      {[]map[string]any{honest}, -4, 0},
		"below zero and a client": {misnamedMessages(), -4, 5},
	} {
		for command, build := range map[string]func() *cobra.Command{"listen": newListenCommand, "inbox": newInboxCommand} {
			bus := newOlderBus(t, nil, test.messages...)
			bus.leftOut = test.server
			args := []string{"--server", bus.URL, "--insecure", "--session-id", "session-b", "--ack"}
			if command == "listen" {
				args = append(args, "--timeout", "0s")
			}
			raw, printed, err := runTalk(t, build(), args...)
			if err != nil || printed.LeftOut != test.want {
				t.Errorf("%s, %s: err %v, printed %s, want left_out %d", name, command, err, raw, test.want)
			}
		}
	}
}

// WO-516@v1: the commands refuse their own unusable names before anything is sent
func TestTalkRefusesItsOwnUnusableNames(t *testing.T) {
	bus := newOlderBus(t, nil)
	common := []string{"--server", bus.URL, "--insecure"}
	for name, test := range map[string]struct {
		command *cobra.Command
		args    []string
	}{
		"say from":     {newSayCommand(), []string{"--session-id", "s", "--from", "a b", "--to", "agent/b", "hi"}},
		"say to":       {newSayCommand(), []string{"--session-id", "s", "--from", "agent/a", "--to", "x;y", "hi"}},
		"say session":  {newSayCommand(), []string{"--session-id", "s s", "--from", "agent/a", "--to", "b", "hi"}},
		"listen who":   {newListenCommand(), []string{"--session-id", "s", "--participant", "O'Brien", "--timeout", "0s"}},
		"inbox":        {newInboxCommand(), []string{"--session-id", "-s"}},
		"inbox who":    {newInboxCommand(), []string{"--session-id", "s", "--participant", "é"}},
		"inbox expect": {newInboxCommand(), []string{"--session-id", "s", "--expect-participant", "a b"}},
		"listen waits": {newListenCommand(), []string{"--session-id", "s t", "--timeout", "0s"}},
	} {
		_, _, err := runTalk(t, test.command, append(append([]string{}, common...), test.args...)...)
		if err == nil || !strings.Contains(err.Error(), "A-Z a-z 0-9") {
			t.Errorf("%s: err = %v, want a refusal that says what a name may hold", name, err)
		}
	}
	if bus.requests != 0 {
		t.Errorf("%d requests reached the server", bus.requests)
	}
}

// WO-516@v1: ask refuses a target name outside the rule before it sends anything or could write a pin
func TestAskRefusesAnUnusableTargetName(t *testing.T) {
	bus := newOlderBus(t, nil)
	pins := filepath.Join(t.TempDir(), "known_answerers")
	ask := func(to string) error {
		command := newAskCommand() // it prints its usage with an error, so the output is not read
		command.SetArgs([]string{"--server", bus.URL, "--insecure", "--session-id", "asker-1", "--from", "agent/asker",
			"--to", to, "--type", "question", "--timeout", "0s", "--known-answerers-file", pins})
		command.SetIn(strings.NewReader("what is your head?"))
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		return command.Execute()
	}
	// a line of the pin file, forged by a name; and a name that would break the file
	for _, to := range []string{"agent/friend AAAA 2026-12-27T00:00:00Z\nx", "agent/evil two"} {
		if err := ask(to); err == nil || !strings.Contains(err.Error(), "A-Z a-z 0-9") {
			t.Errorf("ask --to %q: err = %v, want a refusal that says what a name may hold", to, err)
		}
	}
	if _, err := os.Stat(pins); err == nil || bus.requests != 0 {
		t.Errorf("a pin file was written or %d requests reached the server", bus.requests)
	}
	if err := ask("agent/friend"); err != nil && strings.Contains(err.Error(), "A-Z a-z 0-9") || bus.requests == 0 {
		t.Errorf("control: err = %v after %d requests, want the usable name sent", err, bus.requests)
	}
}

// WO-516@v1: say does not print an unusable name that an older server returns for the target
func TestSayDoesNotPrintAnUnusableTargetAgentID(t *testing.T) {
	bus := newOlderBus(t, map[string]any{"session_id": "session-a", "participant_id": "agent/a"})
	raw, printed, err := runTalk(t, newSayCommand(), "--server", bus.URL, "--insecure", "--session-id", "session-a",
		"--from", "agent/a", "--to", "agent/b", "hello")
	if err != nil || printed.Status != "queued" {
		t.Fatalf("err %v, printed %s", err, raw)
	}
	if strings.Contains(raw, "touch") {
		t.Fatalf("printed %s", raw)
	}
}

// WO-516@v2: say prints what it sent, not what the server sends back; inbox and listen print no time or state that a
// server makes long
func TestTalkPrintsNoFreeTextFromAServer(t *testing.T) {
	hostile, long := "x; touch pwned", strings.Repeat("touch pwned ", 9_000)
	message := olderMessage("good", "session-a", "agent/a", "agent/b", "")
	message["created_at"], message["expires_at"], message["state"] = long, long, long
	session := map[string]any{"session_id": "session-b", "participant_id": "agent/b"}
	for _, field := range []string{"delivery_mode", "session_status", "lease_expires_at", "registered_at", "last_seen_at"} {
		session[field] = long
	}
	bus := newOlderBus(t, session, message)
	bus.sent = map[string]any{"status": long, "message": map[string]any{
		"message_id": hostile, "sender_session_id": hostile, "sender_participant_id": hostile,
		"target_participant_id": hostile, "target_agent_id": strings.Repeat("a", 100_000),
	}}
	common := []string{"--server", bus.URL, "--insecure", "--session-id", "session-b"}
	raw, printed, err := runTalk(t, newSayCommand(), append(common, "--from", "agent/b", "--to", "agent/a", "hi")...)
	if err != nil || printed.Status != "queued" || len(raw) > 1024 || strings.Contains(raw, "touch") ||
		!strings.Contains(raw, `"message_id": "hbm-`) || !strings.Contains(raw, `"sender_session_id": "session-b"`) ||
		!strings.Contains(raw, `"sender_participant_id": "agent/b"`) ||
		!strings.Contains(raw, `"target_participant_id": "agent/a"`) {
		t.Errorf("say: err %v, printed %.600s", err, raw)
	}
	for name, command := range map[string]func() *cobra.Command{"listen": newListenCommand, "inbox": newInboxCommand} {
		args := common
		if name == "listen" {
			args = append(args, "--timeout", "0s")
		}
		raw, printed, err := runTalk(t, command(), args...)
		if err != nil || len(printed.Messages) != 1 || len(raw) > boardroomMaxReadBytes || strings.Contains(raw, "touch") {
			t.Errorf("%s: err %v, %d bytes: %.600s", name, err, len(raw), raw)
		}
	}
}
