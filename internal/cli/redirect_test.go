package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// WO-482@v1: no command follows a redirect: the server it points to gets nothing, the error says what happened and
// the key is not printed. The redirect goes to another port of this host, where the key would be sent along.
func TestNoCommandFollowsARedirect(t *testing.T) {
	const marker = "made-up-marker"
	var reached atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(target.Close)
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}
	everything := httptest.NewServer(http.HandlerFunc(redirect))
	t.Cleanup(everything.Close)
	afterRegistering := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/register") {
			_, _ = io.WriteString(w, "{}")
			return
		}
		redirect(w, r)
	}))
	t.Cleanup(afterRegistering.Close)

	ctx := context.Background()
	talk := func(url string, more ...string) []string {
		return talkArgs(url, append([]string{"--operator-token", marker, "--worker-token", marker}, more...)...)
	}
	reading := func(url string, more ...string) []string {
		return talkArgs(url, append([]string{"--worker-token", marker}, more...)...)
	}
	runner := answerRunner{
		options:  answerOptions{agentID: "a", sessionID: "s", installationID: "i", leaseDuration: time.Minute},
		answered: map[string]struct{}{}, now: time.Now,
		transport: answerHTTPTransport{baseURL: everything.URL, operatorToken: marker, workerToken: marker},
	}
	for name, run := range map[string]func() error{
		"say, registering": func() error {
			return endsWithin(t, ctx, 5*time.Second, newSayCommand(), talk(everything.URL, "--from", "a", "--to", "b", "hi")...)
		},
		"say, sending": func() error {
			return endsWithin(t, ctx, 5*time.Second, newSayCommand(), talk(afterRegistering.URL, "--from", "a", "--to", "b", "hi")...)
		},
		"inbox": func() error { return endsWithin(t, ctx, 5*time.Second, newInboxCommand(), reading(everything.URL)...) },
		"listen": func() error {
			return endsWithin(t, ctx, 5*time.Second, newListenCommand(), reading(everything.URL, "--participant", "a")...)
		},
		"ask, registering": func() error {
			return endsWithin(t, ctx, 5*time.Second, newAskCommand(), talk(everything.URL, "--to", "b", "--from", "a", "--type", "note")...)
		},
		"ask, sending": func() error {
			return endsWithin(t, ctx, 5*time.Second, newAskCommand(), talk(afterRegistering.URL, "--to", "b", "--from", "a", "--type", "note")...)
		},
		"watch": func() error {
			return endsWithin(t, ctx, 5*time.Second, newWatchCommand(), "thread", "--addr", everything.URL, "--token", marker)
		},
		"answer, registering": func() error { return runner.register(ctx) },
		"answer, one poll":    func() error { return runner.pollOnce(ctx) },
		"answer, heartbeat":   func() error { return runner.heartbeat(ctx) },
	} {
		err := run()
		switch {
		case err == nil || !strings.Contains(err.Error(), "redirects are not followed"):
			t.Errorf("%s: %v, want the redirect refused and named", name, err)
		case strings.Contains(err.Error(), marker):
			t.Errorf("%s: the error prints the key: %v", name, err)
		}
	}
	if got := reached.Load(); got != 0 {
		t.Errorf("the server the redirects point to got %d requests", got)
	}
}
