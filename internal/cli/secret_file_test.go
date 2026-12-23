package cli

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// WO-436: every command that takes a token or a key as an argument also takes it from a file
func TestEverySecretFlagHasAFileForm(t *testing.T) {
	seen := 0
	var walk func(cmd *cobra.Command)
	walk = func(cmd *cobra.Command) {
		cmd.Flags().VisitAll(func(flag *pflag.Flag) {
			name := flag.Name
			if name != "token" && !strings.HasSuffix(name, "-token") && name != "signing-key" {
				return
			}
			seen++
			if cmd.Flags().Lookup(name+"-file") == nil {
				t.Errorf("%s has --%s and no --%s-file", cmd.Name(), name, name)
			}
		})
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(NewRootCommand())
	if seen != 10 {
		t.Errorf("found %d secret flags, want 10: cover a new one here", seen)
	}
}

// WO-436: a token file is read, and refused when it is ambiguous, open to others or empty
func TestTokenFile(t *testing.T) {
	var sent string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"status":"ok","messages":[]}`))
	}))
	defer server.Close()

	file := func(mode os.FileMode, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inbox := func(args ...string) error {
		sent = ""
		cmd := newInboxCommand()
		cmd.SetArgs(append([]string{"--server", server.URL, "--session-id", "s"}, args...))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return cmd.Execute()
	}

	if err := inbox("--worker-token-file", file(0o600, "from-the-file\n")); err != nil || sent != "Bearer from-the-file" {
		t.Errorf("inbox = %v, sent %q", err, sent)
	}
	refused := map[string]struct {
		args []string
		says string
	}{
		"both given": {[]string{"--worker-token", "x", "--worker-token-file", file(0o600, "y")}, "not both"},
		"empty":      {[]string{"--worker-token-file", file(0o600, " \n")}, "is empty"},
		"missing":    {[]string{"--worker-token-file", filepath.Join(t.TempDir(), "none")}, notFound(t)},
		"no name":    {[]string{"--worker-token-file", ""}, "needs a path"},
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{"group": 0o640, "others": 0o604} {
			refused[name] = struct {
				args []string
				says string
			}{[]string{"--worker-token-file", file(mode, "secret-value")}, "chmod 600"}
		}
	}
	for name, c := range refused {
		err := inbox(c.args...)
		if err == nil || !strings.Contains(err.Error(), c.says) || sent != "" {
			t.Errorf("%s: inbox = %v, sent %q, want a refusal saying %q", name, err, sent, c.says)
		}
		if err != nil && strings.Contains(err.Error(), "secret-value") {
			t.Errorf("%s: the refusal shows the token: %v", name, err)
		}
	}
}

// WO-436: what this system calls a file that is not there
func notFound(t *testing.T) string {
	t.Helper()
	_, err := os.Open(filepath.Join(t.TempDir(), "none"))
	var failed *fs.PathError
	if !errors.As(err, &failed) {
		t.Fatalf("Open() = %v", err)
	}
	return failed.Err.Error()
}
