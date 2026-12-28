package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// WO-481@v1: the index file of a repository
func indexPath(repo string) string { return filepath.Join(repo, ".git", "index") }

// WO-481@v2: what `answer` says of the work tree
func answerDirty(t *testing.T, repo string) bool {
	t.Helper()
	dirty, err := workTreeDirty(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	return dirty
}

// WO-481@v1: stale gives every file another time, as a restore or a copy of a repository does.
func stale(t *testing.T, repo string) {
	t.Helper()
	when := time.Unix(1_100_000_000, 0).Add(time.Duration(staleCount.next()) * time.Hour)
	err := filepath.WalkDir(repo, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || (entry.IsDir() && entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if entry.Type().IsRegular() && entry.Name() != ".git" {
			return os.Chtimes(path, when, when)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

var staleCount counter

type counter struct {
	mu sync.Mutex
	n  int
}

// WO-481@v1: the next number, for concurrent use
func (c *counter) next() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return c.n
}

// WO-481@v1: snapshot is every file of a repository with its mode, size, time and content.
func snapshot(t *testing.T, root string) []string {
	t.Helper()
	var entries []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		sum := [sha256.Size]byte{}
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum = sha256.Sum256(data)
		}
		relative, err := filepath.Rel(root, path)
		written := info.ModTime().UnixNano()
		// WO-481@v2: git sets the time of the shared index it reads, whoever asks; its content stays
		if strings.HasPrefix(entry.Name(), "sharedindex.") {
			written = 0
		}
		entries = append(entries, fmt.Sprintf("%s %v %d %d %x", relative, info.Mode(), info.Size(), written, sum[:8]))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// WO-481@v1: answer writes nothing into the repository
func TestAnswerWritesNothingIntoTheRepository(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	split := s.repo()
	gitIn(t, split, "config", "core.splitIndex", "true")
	gitIn(t, split, "update-index", "--split-index")
	for name, repo := range map[string]string{"plain": s.repo(), "split index": split, "submodule": s.withSubmodule("")} {
		for range 2 {
			stale(t, repo)
			before := snapshot(t, repo)
			if answerDirty(t, repo) {
				t.Errorf("%s: a file whose time changed reads dirty", name)
			}
			answerDirty(t, repo)
			if after := snapshot(t, repo); !slices.Equal(before, after) {
				t.Errorf("%s: the repository was written:\n%s\n---\n%s", name,
					strings.Join(before, "\n"), strings.Join(after, "\n"))
			}
		}
	}
}

// WO-481@v1: answer sees what changed between two answers
func TestAnswerSeesWhatChangedBetweenTwoAnswers(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	gitIn(t, repo, "branch", "other")

	step := func(what string, want bool) {
		t.Helper()
		if got := answerDirty(t, repo); got != want {
			t.Errorf("after %s: dirty = %v, want %v", what, got, want)
		}
	}
	step("nothing", false)
	put(t, repo+"/a.txt", "changed\n")
	step("a change", true)
	gitIn(t, repo, "add", "a.txt")
	step("staging it", true)
	gitIn(t, repo, "commit", "-qm", "two")
	step("the commit", false)
	gitIn(t, repo, "checkout", "-q", "other")
	step("a checkout", false)
	put(t, repo+"/dir/c.txt", "SEA\n")
	step("a change after the checkout", true)
	gitIn(t, repo, "checkout", "-q", "dir/c.txt")
	step("restoring it", false)
	gitIn(t, repo, "reset", "-q", "--soft", "main")
	step("moving the branch under the index", true)
}

// WO-481@v1: A file changed in the instant the index was written, to the same size: only the index's own time says to read it.
func TestAnswerSeesAChangeMadeInTheInstantOfTheIndex(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	gitIn(t, repo, "config", "core.trustctime", "false")
	written := time.Unix(1_200_000_000, 0)
	setTime := func(path string) {
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}
	setTime(repo + "/a.txt")
	gitIn(t, repo, "add", "a.txt")
	put(t, repo+"/a.txt", "HELLO\n")
	setTime(repo + "/a.txt")
	setTime(indexPath(repo))
	if gitIn(t, repo, "--no-optional-locks", "status", "--porcelain") == "" {
		t.Fatal("fixture: git does not see the change either")
	}

	for i := range 3 {
		if !answerDirty(t, repo) {
			t.Fatalf("answer %d does not see the change", i+1)
		}
	}
}

// WO-481@v1: answer sees a change made after an answer within the second
func TestAnswerSeesAChangeMadeAfterAnAnswerWithinTheSecond(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
	put(t, repo+"/a.txt", "abcde\n")
	gitIn(t, repo, "commit", "-qam", "same second")
	if answerDirty(t, repo) {
		t.Fatal("fixture: dirty before the change")
	}
	put(t, repo+"/a.txt", "ABCDE\n")
	if !answerDirty(t, repo) {
		t.Fatal("the change is not seen")
	}
}
