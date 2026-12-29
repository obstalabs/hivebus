package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-108@v2: more than a batch of other messages waits before the answer; ask still finds it and acknowledges it
func TestAskGoesPastAFullInbox(t *testing.T) {
	bus, st := busWithStore(t)
	ctx := context.Background()
	for i := range store.InboxBatch + 3 {
		if _, err := st.QueueAgentMessage(ctx, store.AgentMessageInput{MessageID: fmt.Sprintf("old-%d", i),
			SenderSessionID: "z", SenderParticipantID: "z", TargetParticipantID: "c/d", Body: "earlier",
			TTL: time.Hour}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "--allow-empty", "-m", "one")
	running, stop := context.WithCancel(ctx)
	answer := newAnswerCommand()
	answer.SetArgs([]string{"--server", bus, "--insecure", "--agent", "a/b", "--session-id", "wl", "--repo", repo,
		"--project", "p", "--poll-interval", "50ms",
		"--signing-key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))})
	answer.SetOut(&strings.Builder{})
	answer.SetErr(&strings.Builder{})
	done := make(chan error, 1)
	go func() { done <- answer.ExecuteContext(running) }()
	defer func() {
		stop()
		<-done
	}()
	time.Sleep(time.Second)

	command := newAskCommand()
	command.SetArgs([]string{"--server", bus, "--insecure", "--session-id", "asker", "--from", "c/d", "--to", "a/b",
		"--type", "repo_status", "--repo", repo, "--known-answerers-file", t.TempDir() + "/known"})
	command.SetIn(strings.NewReader("state?"))
	var out strings.Builder
	command.SetOut(&out)
	command.SetErr(&strings.Builder{})
	if err := command.Execute(); err != nil || !strings.Contains(out.String(), `"response_status": "answered"`) {
		t.Fatalf("ask: %v, %s", err, out.String())
	}
	_, waiting, rest, err := st.PeekAgentInbox(ctx, "asker", time.Now().UTC(), 200)
	if err != nil || rest.More || len(waiting) != store.InboxBatch+3 {
		t.Errorf("after the answer: %v, %d waiting, want the %d earlier ones only", err, len(waiting), store.InboxBatch+3)
	}
}
