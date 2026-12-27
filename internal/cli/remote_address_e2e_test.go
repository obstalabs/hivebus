package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// WO-478@v2: stands for a password or token kept in a remote address
const remoteSecret = "sentinel-zebra-quartz"

// WO-478@v2: waits until a throwaway server answers a request
func waitForURL(t *testing.T, url string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		response, err := http.Get(url)
		if err == nil {
			_ = response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no answer from %s: %v", url, err)
		}
	}
}

// WO-478@v2: a real server, answerer and asker: the secret in the remote address reaches none of them
func TestAnswerNeverSendsTheUserPartOfARemote(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTestCommand(t, repo, "init", "-q")
	runGitTestCommand(t, repo, "config", "user.email", "test@example.com")
	runGitTestCommand(t, repo, "config", "user.name", "Test User")
	runGitTestCommand(t, repo, "commit", "-q", "--allow-empty", "-m", "initial")
	runGitTestCommand(t, repo, "remote", "add", "origin", "https://someone:"+remoteSecret+"@example.invalid/org/repo.git")

	binary := filepath.Join(dir, "hivebus")
	if out, err := exec.Command("go", "build", "-o", binary, "../../cmd/hivebus").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	server := "http://" + address
	env := []string{"HOME=" + dir, "PATH=" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_NOSYSTEM=1"}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	var serverLog, answerLog bytes.Buffer
	start := func(log *bytes.Buffer, args ...string) func() {
		// WO-478@v3: the server and the answerer end with this test run, also when it is killed
		stop, err := startEndingWithTheTest(ctx, env, dir, log, binary, args...)
		if err != nil {
			t.Fatal(err)
		}
		return stop
	}
	stopServer := start(&serverLog, "serve", "--auth-disabled", "--listen", address,
		"--db", filepath.Join(dir, "bus.db"), "--artifacts-dir", filepath.Join(dir, "artifacts"))
	defer stopServer()
	waitForURL(t, server+"/healthz")
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	stopAnswer := start(&answerLog, "answer", "--server", server, "--insecure", "--agent", "t/answer",
		"--session-id", "answer-1", "--signing-key", base64.StdEncoding.EncodeToString(seed),
		"--repo", repo, "--project", "probe")
	defer stopAnswer()
	waitForURL(t, server+"/v0/agents/sessions/answer-1/inbox")

	ask := exec.CommandContext(ctx, binary, "ask", "--server", server, "--insecure", "--to", "t/answer", "--from", "t/asker",
		"--type", "repo_status", "--repo", repo, "--session-id", "asker-1", "--timeout", "30s")
	ask.Env, ask.Dir, ask.Stdin = env, dir, strings.NewReader("what is HEAD?\n")
	printed, err := ask.CombinedOutput()
	if err != nil {
		t.Fatalf("ask: %v\n%s", err, printed)
	}
	for _, want := range []string{`"response_status": "answered"`, `"remote_check": "match"`, "example.invalid/org/repo.git"} {
		if !bytes.Contains(printed, []byte(want)) {
			t.Fatalf("ask output lacks %s:\n%s", want, printed)
		}
	}
	stopAnswer()
	stopServer()

	if bytes.Contains(printed, []byte(remoteSecret)) {
		t.Errorf("the asker printed the secret:\n%s", printed)
	}
	if strings.Contains(answerLog.String()+serverLog.String(), remoteSecret) {
		t.Error("the answerer or the server logged the secret")
	}
	files, err := filepath.Glob(filepath.Join(dir, "bus.db*"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no database files: %v %v", files, err)
	}
	artifacts, err := filepath.Glob(filepath.Join(dir, "artifacts", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range append(files, artifacts...) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if bytes.Contains(data, []byte(remoteSecret)) {
			t.Errorf("%s holds the secret", filepath.Base(path))
		}
	}
}

// WO-478@v2: a mismatch is reported without either user part
func TestRemoteMismatchErrorHidesUserParts(t *testing.T) {
	_, err := verifyRepoStatusRemote("", "https://someone:"+remoteSecret+"@example.invalid/org/repo",
		"https://other:"+remoteSecret+"@example.invalid/org/other")
	if err == nil || strings.Contains(err.Error(), remoteSecret) {
		t.Fatalf("error = %v, want a mismatch that does not quote the secret", err)
	}
}
