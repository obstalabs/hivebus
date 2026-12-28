//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// WO-518@v1: a stop ends what git started, a hang-up leaves no files, and no repository holds `ask` up

// WO-518@v1: waits for a file that another process writes, and returns what it holds
func awaitFile(t *testing.T, path string) string {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil && strings.HasSuffix(string(data), "\n") {
			return strings.TrimSpace(string(data))
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not written", path)
		}
	}
}

// WO-518@v1: the time limit ends a user's filter with git, not git alone
func TestAnswerStopsAFilterWithGit(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo, started := s.repo(), s.dir()+"/pid"
	gitIn(t, s.root, "config", "--global", "filter.stuck.clean", "echo $$ > '"+started+"'; sleep 30; cat")
	put(t, repo+"/.gitattributes", "a.txt filter=stuck\n")
	touched(t, repo+"/a.txt")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := workTreeDirty(ctx, repo); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the time limit", err)
	}
	pid, err := strconv.Atoi(awaitFile(t, started))
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL) // the filter this test started
			t.Fatal("the filter runs on after the time limit")
		}
	}
}

// WO-518@v1: set for the child process of the next test
const hangupServerEnv, hangupRepoEnv = "HIVEBUS_TEST_HANGUP_SERVER", "HIVEBUS_TEST_HANGUP_REPO"

// WO-518@v1: run as a child of TestAnswerEndsOnAHangup: an answerer that a hang-up reaches while it answers
func TestAnswerHangupChild(t *testing.T) {
	server := os.Getenv(hangupServerEnv)
	if server == "" {
		t.Skip("a helper process of TestAnswerEndsOnAHangup")
	}
	err := runAnswer(context.Background(), io.Discard, os.Stderr, answerOptions{
		agentID: "answerer", installationID: "test", serverURL: server, repoPath: os.Getenv(hangupRepoEnv),
		insecure: true, pollInterval: time.Hour, heartbeatInterval: time.Hour, leaseDuration: time.Hour,
		answerTTL: time.Minute,
	}, answerRuntimeDeps{})
	if err != nil {
		t.Fatal(err)
	}
}

// WO-518@v1: a hang-up, as a closed terminal sends, ends `answer` as a stop does, and nothing stays in the temporary
// folder. Where the hang-up is ignored, as under nohup, `answer` goes on.
func TestAnswerEndsOnAHangup(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("this test ignores the hang-up, and so would the answerer it starts")
	}
	for name, ignored := range map[string]bool{"a hang-up ends it": false, "under nohup it goes on": true} {
		t.Run(name, func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			repo, started, temporary := s.repo(), s.dir()+"/started", s.dir()
			gitIn(t, s.root, "config", "--global", "filter.slow.clean", "echo $$ > '"+started+"'; sleep 20; cat")
			put(t, repo+"/.gitattributes", "a.txt filter=slow\n")
			touched(t, repo+"/a.txt")
			query := queuedQuery(t, "m1")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/inbox") {
					_ = json.NewEncoder(w).Encode(answerInboxResponse{Messages: []answerAgentMessageRecord{query}})
					return
				}
				_, _ = io.WriteString(w, `{}`)
			}))
			defer server.Close()

			arguments := []string{os.Args[0], "-test.run=^TestAnswerHangupChild$"}
			if ignored {
				arguments = append([]string{"sh", "-c", `trap "" HUP; exec "$0" "$@"`}, arguments...)
			}
			child := exec.Command(arguments[0], arguments[1:]...)
			child.Env = append(os.Environ(), hangupServerEnv+"="+server.URL, hangupRepoEnv+"="+repo, "TMPDIR="+temporary)
			var output bytes.Buffer
			child.Stdout, child.Stderr = &output, &output
			child.WaitDelay = 5 * time.Second
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			ended := make(chan error, 1)
			go func() { ended <- child.Wait() }()
			t.Cleanup(func() { _ = child.Process.Kill() })

			awaitFile(t, started)
			if err := child.Process.Signal(syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
			if ignored {
				select {
				case err := <-ended:
					t.Fatalf("answer ended on an ignored hang-up: %v:\n%s", err, output.String())
				case <-time.After(2 * time.Second):
				}
				if err := child.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case err := <-ended:
				if err != nil {
					t.Errorf("answer ended with %v:\n%s", err, output.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("answer did not end:\n%s", output.String())
			}
			if left, _ := filepath.Glob(temporary + "/hivebus-*"); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		})
	}
}

// WO-518@v1: a repository whose configuration includes a pipe holds the check of an answer up for a few seconds, not
// for ever
func TestAskDoesNotWaitOnAPreparedRepository(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo, pipe := s.repo(), s.dir()+"/pipe"
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "remote", "add", "origin", "https://example.invalid/x")
	if check, err := verifyRepoStatusRemote(repo, "", "https://example.invalid/x"); err != nil || check != "match" {
		t.Fatalf("control: check = %q, err = %v", check, err)
	}
	gitIn(t, repo, "config", "include.path", pipe)

	ended := make(chan error, 1)
	go func() {
		_, err := verifyRepoStatusRemote(repo, "", "https://example.invalid/x")
		ended <- err
	}()
	select {
	case err := <-ended:
		if err == nil || !strings.Contains(err.Error(), "in time") {
			t.Errorf("err = %v, want that the repository could not be read in time", err)
		}
	case <-time.After(10 * time.Second):
		if writer, err := os.OpenFile(pipe, os.O_WRONLY, 0); err == nil {
			_ = writer.Close() // lets the waiting git go
		}
		<-ended
		t.Fatal("still waiting after 10 s")
	}
}
