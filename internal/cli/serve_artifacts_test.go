package cli

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/runtime"
)

// WO-488@v1: `serve` keeps artifacts beside its database, and hands out nothing a link in that folder points to,
// with login off and with a worker token.

type lockedBuffer struct {
	mu   sync.Mutex
	text strings.Builder
}

// WO-488@v1: the server writes here while the test reads
func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

// WO-488@v1: what was written so far
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// WO-488@v1: serveHere runs `serve` in this test on a free port; get asks it for an artifact.
func serveHere(t *testing.T, loginOn bool, args ...string) (get func(digest string) (int, string), notes *lockedBuffer) {
	t.Helper()
	for _, name := range []string{
		"WORKLEDGER_API_KEY", "WORKLEDGER_URL", "WORKLEDGER_HOST",
		"HIVEBUS_TOKENS_JSON", "HIVEBUS_TOKENS_FILE", "HIVEBUS_API_VERIFY_KEY",
	} {
		t.Setenv(name, "")
	}
	const worker = "test-worker"
	login := []string{"--auth-disabled"}
	if loginOn {
		tokens := filepath.Join(t.TempDir(), "tokens.json")
		entry := fmt.Sprintf(`[{"id":"w","key_hash":%q,"role":"worker"}]`, runtime.HashToken(worker))
		if err := os.WriteFile(tokens, []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		login = []string{"--tokens-file", tokens}
	}
	out, notes := &lockedBuffer{}, &lockedBuffer{}
	ctx, stop := context.WithCancel(context.Background())
	command := newServeCommand()
	command.SetArgs(append(append([]string{"--listen", "127.0.0.1:0"}, login...), args...))
	command.SetOut(out)
	command.SetErr(notes)
	done := make(chan error, 1)
	go func() { done <- command.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		stop()
		<-done
	})

	var address string
	for deadline := time.Now().Add(10 * time.Second); address == ""; time.Sleep(10 * time.Millisecond) {
		if _, rest, found := strings.Cut(out.String(), "listening on "); found {
			address = "http://" + strings.TrimSpace(rest)
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not start: %s", notes.String())
		}
	}
	return func(digest string) (int, string) {
		request, err := http.NewRequest(http.MethodGet, address+"/v0/artifacts/"+digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		if loginOn {
			request.Header.Set("Authorization", "Bearer "+worker)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(body)
	}, notes
}

// WO-488@v1: puts one artifact into a store in that folder
func putArtifact(t *testing.T, folder, body string) string {
	t.Helper()
	store, err := artifact.Open(folder)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := store.Put(context.Background(), artifact.PutInput{Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	return manifest.SHA256
}

// WO-488@v1: plant puts a folder into the current directory whose artifact links to a file elsewhere.
func plant(t *testing.T) (digest string, secretText string) {
	t.Helper()
	outside := filepath.Join(t.TempDir(), "private.txt")
	secretText = "the private file"
	if err := os.WriteFile(outside, []byte(secretText), 0o600); err != nil {
		t.Fatal(err)
	}
	digest = strings.Repeat("ab", 32)
	slot := filepath.Join(".hivebus", "artifacts", "ab", digest)
	if err := os.MkdirAll(slot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(slot, "manifest.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(slot, "data")); err != nil {
		t.Skipf("no links here: %v", err)
	}
	return digest, secretText
}

// WO-488@v1: serve hands out no file a link points to
func TestServeHandsOutNoFileALinkPointsTo(t *testing.T) {
	for _, loginOn := range []bool{false, true} {
		t.Chdir(t.TempDir())
		digest, text := plant(t)
		honest := putArtifact(t, filepath.Join(".hivebus", "artifacts"), "an honest artifact")
		get, _ := serveHere(t, loginOn)

		if status, body := get(digest); status == http.StatusOK ||
			strings.Contains(body, base64.StdEncoding.EncodeToString([]byte(text))) {
			t.Errorf("login %v: GET returned %d %s", loginOn, status, body)
		}
		// the defaults still find what was stored under them
		if status, body := get(honest); status != http.StatusOK ||
			!strings.Contains(body, base64.StdEncoding.EncodeToString([]byte("an honest artifact"))) {
			t.Errorf("login %v: control: GET returned %d %s", loginOn, status, body)
		}
	}
}

// WO-488@v1: serve keeps artifacts beside its database
func TestServeKeepsArtifactsBesideItsDatabase(t *testing.T) {
	t.Chdir(t.TempDir())
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	planted := putArtifact(t, filepath.Join(".hivebus", "artifacts"), "from the current folder")
	elsewhere := t.TempDir()
	beside := putArtifact(t, filepath.Join(elsewhere, "artifacts"), "beside the database")
	before := snapshot(t, here)

	get, notes := serveHere(t, true, "--db", filepath.Join(elsewhere, "bus.db"))
	if status, body := get(beside); status != http.StatusOK {
		t.Errorf("the artifact beside the database: %d %s", status, body)
	}
	if status, _ := get(planted); status != http.StatusNotFound {
		t.Errorf("an artifact in the current folder: status %d, want not found", status)
	}
	if after := snapshot(t, here); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("the current folder changed:\n%s", strings.Join(after, "\n"))
	}
	old := filepath.Join(here, ".hivebus", "artifacts")
	if !strings.Contains(notes.String(), strconv.Quote(old)) {
		t.Errorf("not told where the old folder is (%s): %q", old, notes.String())
	}
}

// WO-488@v1: The usual defaults and an explicit --artifacts-dir say nothing about an old folder.
func TestServeSaysNothingWhereNothingMoved(t *testing.T) {
	for name, args := range map[string][]string{
		"defaults":           nil,
		"the default db":     {"--db", filepath.Join(".hivebus", "events.db")},
		"an explicit folder": {"--db", "bus.db", "--artifacts-dir", "kept"},
	} {
		t.Chdir(t.TempDir())
		// the folder an earlier version used is there
		putArtifact(t, filepath.Join(".hivebus", "artifacts"), "stored before")
		_, notes := serveHere(t, false, args...)
		if text := notes.String(); strings.Contains(text, "artifacts") {
			t.Errorf("%s: %q", name, text)
		}
	}
}
