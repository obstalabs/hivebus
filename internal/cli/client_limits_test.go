package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// WO-445@v1: no client call without a limit: a silent server holds up no command past it, a reply has a largest size,
// and `watch` limits only connecting and the headers.

// WO-445@v1: clientLimits lowers the client's limits for one test.
func clientLimits(t *testing.T, request, floor time.Duration, reply int64) {
	t.Helper()
	wasRequest, wasFloor, wasReply := clientRequestLimit, clientCallFloor, clientReplyLimit
	clientRequestLimit, clientCallFloor, clientReplyLimit = request, floor, reply
	t.Cleanup(func() { clientRequestLimit, clientCallFloor, clientReplyLimit = wasRequest, wasFloor, wasReply })
}

// WO-445@v1: stallingServer answers requests whose path ends in one of answered with body, and never answers the others.
func stallingServer(t *testing.T, body string, answered ...string) string {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, suffix := range answered {
			if strings.HasSuffix(r.URL.Path, suffix) {
				_, _ = io.WriteString(w, body)
				return
			}
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // runs first
	return server.URL
}

// WO-445@v1: endsWithin runs a command and reports its error; it fails the test if the command runs longer than bound.
func endsWithin(t *testing.T, ctx context.Context, bound time.Duration, command *cobra.Command, args ...string) error {
	t.Helper()
	command.SetArgs(args)
	command.SetIn(strings.NewReader("a question"))
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() { done <- command.ExecuteContext(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(bound):
		t.Errorf("%s: still running after %v", strings.Join(args, " "), bound)
		return nil
	}
}

// WO-445@v1: the flags that point a command at the test server
func talkArgs(url string, more ...string) []string {
	return append([]string{"--server", url, "--insecure", "--session-id", "s"}, more...)
}

// WO-445@v1: no command waits past its limit on a silent server
func TestNoCommandWaitsPastItsLimitOnASilentServer(t *testing.T) {
	clientLimits(t, 300*time.Millisecond, 100*time.Millisecond, clientReplyLimit)
	silent := stallingServer(t, "{}")
	registered := stallingServer(t, "{}", "/register")
	ctx := context.Background()

	for name, run := range map[string]func() error{
		"say, registering": func() error {
			return endsWithin(t, ctx, 5*time.Second, newSayCommand(), talkArgs(silent, "--from", "a", "--to", "b", "hi")...)
		},
		"say, sending": func() error {
			return endsWithin(t, ctx, 5*time.Second, newSayCommand(), talkArgs(registered, "--from", "a", "--to", "b", "hi")...)
		},
		"inbox": func() error { return endsWithin(t, ctx, 5*time.Second, newInboxCommand(), talkArgs(silent)...) },
		"listen": func() error {
			return endsWithin(t, ctx, 5*time.Second, newListenCommand(), talkArgs(silent, "--participant", "a")...)
		},
		"ask, registering": func() error {
			return endsWithin(t, ctx, 5*time.Second, newAskCommand(), talkArgs(silent, "--to", "b", "--from", "a", "--type", "note")...)
		},
		"ask, sending": func() error {
			return endsWithin(t, ctx, 5*time.Second, newAskCommand(), talkArgs(registered, "--to", "b", "--from", "a", "--type", "note")...)
		},
		"watch": func() error { return endsWithin(t, ctx, 5*time.Second, newWatchCommand(), "thread", "--addr", silent) },
	} {
		if err := run(); err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	runner := answerRunner{
		options:   answerOptions{agentID: "a", sessionID: "s", installationID: "i", leaseDuration: time.Minute},
		transport: answerHTTPTransport{baseURL: silent}, answered: map[string]struct{}{}, now: time.Now,
	}
	for name, call := range map[string]func() error{
		"answer, registering": func() error { return runner.register(ctx) },
		"answer, one poll":    func() error { return runner.pollOnce(ctx) },
		"answer, heartbeat":   func() error { return runner.heartbeat(ctx) },
	} {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: no error", name)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("%s: still waiting after 5s", name)
		}
	}
}

// WO-445@v1: With --timeout 0 the calls still have time to be made.
func TestAZeroTimeoutStillMakesItsCalls(t *testing.T) {
	server := stallingServer(t, `{"status":"ok","session":{"session_id":"session-a","participant_id":"a"},"messages":[]}`,
		"/register", "/inbox")
	err := endsWithin(t, context.Background(), 5*time.Second, newListenCommand(),
		talkArgs(server, "--timeout", "0s", "--participant", "a")...)
	if err != nil {
		t.Errorf("listen --timeout 0s = %v", err)
	}
}

// WO-445@v1: A short --timeout holds, whatever the request limit is.
func TestTimeoutHoldsOnASilentServer(t *testing.T) {
	clientLimits(t, time.Minute, 100*time.Millisecond, clientReplyLimit)
	silent := stallingServer(t, "{}")
	ctx := context.Background()
	_ = endsWithin(t, ctx, 4*time.Second, newListenCommand(), talkArgs(silent, "--timeout", "1s")...)
	_ = endsWithin(t, ctx, 4*time.Second, newListenCommand(), talkArgs(silent, "--timeout", "1s", "--participant", "a")...)
	_ = endsWithin(t, ctx, 4*time.Second, newAskCommand(),
		talkArgs(silent, "--to", "b", "--from", "a", "--type", "note", "--timeout", "1s")...)
}

// WO-445@v1: Ending the command ends the call it waits on.
func TestCommandContextEndsAWaitingCall(t *testing.T) {
	clientLimits(t, time.Minute, time.Minute, clientReplyLimit)
	silent := stallingServer(t, "{}")
	for name, args := range map[string]struct {
		command *cobra.Command
		args    []string
	}{
		"inbox": {newInboxCommand(), talkArgs(silent)},
		"ask":   {newAskCommand(), talkArgs(silent, "--to", "b", "--from", "a", "--type", "note")},
		"watch": {newWatchCommand(), []string{"thread", "--addr", silent}},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		if err := endsWithin(t, ctx, 5*time.Second, args.command, args.args...); err == nil {
			t.Errorf("%s: no error", name)
		}
		cancel()
	}
}

// WO-445@v1: replies have a largest size
func TestRepliesHaveALargestSize(t *testing.T) {
	clientLimits(t, time.Minute, time.Second, 1024)
	large := stallingServer(t, `{"status":"ok","padding":"`+strings.Repeat("x", 2048)+`"}`,
		"/register", "/inbox", "/send")
	ctx := context.Background()
	for name, err := range map[string]error{
		"say":    endsWithin(t, ctx, 5*time.Second, newSayCommand(), talkArgs(large, "--from", "a", "--to", "b", "hi")...),
		"inbox":  endsWithin(t, ctx, 5*time.Second, newInboxCommand(), talkArgs(large)...),
		"ask":    endsWithin(t, ctx, 5*time.Second, newAskCommand(), talkArgs(large, "--to", "b", "--from", "a", "--type", "note")...),
		"answer": (&answerRunner{transport: answerHTTPTransport{baseURL: large}, now: time.Now}).register(ctx),
	} {
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Errorf("%s: %v, want the reply refused for its size", name, err)
		}
	}
}

// WO-445@v1: One event of the watch stream has a largest size too, however many lines it has, empty ones included.
func TestWatchRefusesAnEndlessEvent(t *testing.T) {
	clientLimits(t, time.Minute, time.Second, 1024)
	for name, line := range map[string]string{"long lines": "data: " + strings.Repeat("x", 100), "empty lines": "data:",
		"other fields": "id: " + strings.Repeat("x", 100), "bare data": "data: " + strings.Repeat("x", 100) + "\ndata"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 2000 {
				_, _ = io.WriteString(w, line+"\n")
			}
		}))
		t.Cleanup(server.Close)
		err := endsWithin(t, context.Background(), 5*time.Second, newWatchCommand(), "thread", "--addr", server.URL)
		if err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Errorf("watch with %s = %v, want the event refused for its size", name, err)
		}
	}
}

// WO-445@v1: The watch stream may be quiet for longer than the limit; only connecting and the headers are limited.
func TestWatchStreamOutlivesTheLimit(t *testing.T) {
	clientLimits(t, 300*time.Millisecond, 100*time.Millisecond, clientReplyLimit)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(time.Second)
		_, _ = io.WriteString(w, "event: error\ndata: {\"error\":\"said after a second\"}\n\n")
	}))
	t.Cleanup(server.Close)
	err := endsWithin(t, context.Background(), 5*time.Second, newWatchCommand(), "thread", "--addr", server.URL)
	if err == nil || !strings.HasSuffix(err.Error(), ": said after a second") {
		t.Errorf("watch = %v, want the event sent after the limit", err)
	}
}
