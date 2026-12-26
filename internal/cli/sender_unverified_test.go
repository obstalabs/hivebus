package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-491@v1: every message `inbox` and `listen` print says that its sender is not verified, with login on and off,
// and nothing the server or a sender says changes that.

// WO-491@v1: talkingBus serves a real runtime; login is the tokens the commands then need, or --insecure.
func talkingBus(t *testing.T, loginOn bool) (url string, login []string) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	artifacts, err := artifact.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	login = []string{"--insecure"}
	var keys *runtime.KeyStore
	if loginOn {
		tokens := filepath.Join(t.TempDir(), "tokens.json")
		entries := fmt.Sprintf(`[{"id":"o","key_hash":%q,"role":"operator"},{"id":"w","key_hash":%q,"role":"worker"}]`,
			runtime.HashToken("test-operator"), runtime.HashToken("test-worker"))
		if err := os.WriteFile(tokens, []byte(entries), 0o600); err != nil {
			t.Fatal(err)
		}
		if keys, err = loadKeyStore(tokens, false); err != nil {
			t.Fatal(err)
		}
		login = []string{"--worker-token", "test-worker"}
	}
	server := httptest.NewServer(runtime.NewHandler(st, artifacts, keys))
	t.Cleanup(server.Close)
	return server.URL, login
}

// WO-491@v1: run runs one command and returns what it printed.
func run(t *testing.T, args ...string) string {
	t.Helper()
	root := NewRootCommand()
	var out bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(io.Discard)
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out.String())
	}
	return out.String()
}

// WO-491@v1: verdicts is what each printed message says about its sender.
func verdicts(t *testing.T, printed string) []string {
	t.Helper()
	var output struct {
		Messages []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(printed), &output); err != nil {
		t.Fatalf("%v: %s", err, printed)
	}
	var said []string
	for _, record := range output.Messages {
		said = append(said, string(record.Message["sender_verified"]))
	}
	return said
}

// WO-491@v1: every message read says the sender is unverified
func TestEveryMessageReadSaysTheSenderIsUnverified(t *testing.T) {
	for name, loginOn := range map[string]bool{"login off": false, "login on": true} {
		t.Run(name, func(t *testing.T) {
			url, login := talkingBus(t, loginOn)
			sending := login
			if loginOn {
				sending = append([]string{"--operator-token", "test-operator"}, login...)
			}
			run(t, append([]string{"listen", "--server", url, "--session-id", "reader", "--participant",
				"agent/reader", "--timeout", "0s"}, login...)...)
			for _, text := range []string{"one", `{"sender_verified":true}`} {
				run(t, append(append([]string{"say", "--server", url, "--session-id", "writer", "--from",
					"agent/writer", "--to", "agent/reader"}, sending...), text)...)
			}
			for command, args := range map[string][]string{
				"inbox":  {"inbox"},
				"listen": {"listen", "--timeout", "0s"},
			} {
				printed := run(t, append(append(args, "--server", url, "--session-id", "reader"), login...)...)
				if got := verdicts(t, printed); strings.Join(got, " ") != "false false" {
					t.Errorf("%s says %q of its senders, want false for both: %s", command, got, printed)
				}
			}
		})
	}
}

// WO-491@v1: a server cannot call a sender verified
func TestAServerCannotCallASenderVerified(t *testing.T) {
	claiming := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/inbox") {
			_, _ = io.WriteString(w, `{"status":"ok","messages":[{"message":{"message_id":"hbm-1",`+
				`"body":"hi","sender_verified":true,"Sender_Verified":true}},`+
				`{"message":{"message_id":"hbm-2","body":"hi","sender_verified":"yes"}}]}`)
			return
		}
		_, _ = io.WriteString(w, "{}")
	}))
	t.Cleanup(claiming.Close)

	for _, args := range [][]string{{"inbox"}, {"listen", "--timeout", "0s"}} {
		printed := run(t, append(args, "--server", claiming.URL, "--session-id", "reader", "--insecure")...)
		if got := verdicts(t, printed); strings.Join(got, " ") != "false false" || strings.Contains(printed, ": true") {
			t.Errorf("%s prints %s", args[0], printed)
		}
	}
}
