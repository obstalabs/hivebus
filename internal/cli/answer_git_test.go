package cli

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// WO-481@v4: `answer` runs nothing a repository's own configuration names. These are the guards on its git calls.

// WO-481@v1: gitSandbox gives git a home of its own.
func gitSandbox(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	for _, name := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
		"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_SYSTEM", "XDG_CONFIG_HOME",
	} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
	home := filepath.Join(root, "home")
	mustMkdir(t, home)
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, setting := range [][2]string{
		{"user.name", "t"},
		{"user.email", "t@example.invalid"},
		{"init.defaultBranch", "main"},
		{"protocol.file.allow", "always"},
	} {
		gitIn(t, root, "config", "--global", setting[0], setting[1])
	}
	return root
}

// WO-481@v1: runs git in a folder and returns what it printed
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
	return strings.TrimRight(string(output), "\n")
}

// WO-481@v1: makes a folder and its parents
func mustMkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// WO-481@v1: writes a file, making its folder
func put(t *testing.T, path, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// WO-481@v1: touched gives a file an old time, so that git must compare its content.
func touched(t *testing.T, path string) {
	t.Helper()
	old := time.Unix(1_000_000_000, 0)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// WO-481@v1: removes a file or folder
func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

type sandbox struct {
	t    *testing.T
	root string
	n    int
}

// WO-481@v1: a new empty folder inside the sandbox
func (s *sandbox) dir() string {
	s.n++
	dir := filepath.Join(s.root, "f"+strings.Repeat("x", s.n))
	mustMkdir(s.t, dir)
	return dir
}

// WO-481@v1: repo has one commit with plain files
func (s *sandbox) repo() string {
	repo := filepath.Join(s.dir(), "repo")
	gitIn(s.t, s.root, "init", "-q", repo)
	put(s.t, repo+"/a.txt", "hello\n")
	put(s.t, repo+"/dir/c.txt", "sea\n")
	gitIn(s.t, repo, "add", "-A")
	gitIn(s.t, repo, "commit", "-qm", "one")
	return repo
}

// WO-481@v1: a repository with a submodule
func (s *sandbox) withSubmodule() string {
	sub, repo := s.repo(), s.repo()
	gitIn(s.t, repo, "submodule", "--quiet", "add", "file://"+sub, "sm")
	gitIn(s.t, repo, "commit", "-qm", "sm")
	return repo
}

// WO-481@v4: what `answer` says of the repository at path
func describeRepository(path string) (repoStatusFacts, error) {
	return gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: path})
}

// WO-481@v1: planted is a script that records that it ran, and what it could see of the caller's environment.
func planted(t *testing.T, s *sandbox, tag string, filters bool) (script, marker string) {
	t.Helper()
	dir := s.dir()
	script, marker = dir+"/run.sh", dir+"/ran"
	end := "cat" // a filter passes its input on
	if !filters {
		end = "exit 1" // a stand-in for upload-pack must not wait for input
	}
	put(t, script, "#!/bin/sh\necho "+tag+" \"${CALLER_ONLY:-none}\" >> '"+marker+"'\n"+end+"\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	return script, marker
}

// WO-481@v1: what the planted script recorded, empty if it never ran
func ran(marker string) string {
	data, _ := os.ReadFile(marker)
	return string(data)
}

// WO-481@v1: trap turns a repository into one whose git would fetch the missing object by running a command.
func trap(t *testing.T, repo, script, object string) {
	t.Helper()
	for _, setting := range [][2]string{
		{"core.repositoryformatversion", "1"},
		{"extensions.partialClone", "origin"},
		{"remote.origin.promisor", "true"},
		{"remote.origin.url", repo},
		{"remote.origin.uploadpack", script},
	} {
		gitIn(t, repo, "config", setting[0], setting[1])
	}
	oid := gitIn(t, repo, "rev-parse", object)
	remove(t, filepath.Join(repo, ".git", "objects", oid[:2], oid[2:]))
}

// WO-481@v4: answer runs nothing the repository names. Every case has a control: plain `git status` does run it.
func TestAnswerRunsNothingTheRepositoryNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted commands are shell scripts")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	filterAt := func(repo, script string, config ...string) {
		gitIn(t, repo, append(config, "filter.z.clean", script)...)
		put(t, repo+"/.gitattributes", "a.txt filter=z\n")
		touched(t, repo+"/a.txt")
	}
	cases := []struct {
		name  string
		build func(script string) string
	}{
		{"file-system monitor", func(script string) string {
			r := s.repo()
			gitIn(t, r, "config", "core.fsmonitor", script)
			return r
		}},
		{"hook", func(script string) string {
			r := s.repo()
			body, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			put(t, r+"/.git/hooks/post-index-change", string(body))
			if err := os.Chmod(r+"/.git/hooks/post-index-change", 0o755); err != nil {
				t.Fatal(err)
			}
			touched(t, r+"/a.txt")
			return r
		}},
		{"filter", func(script string) string {
			r := s.repo()
			filterAt(r, script, "config")
			return r
		}},
		{"filter in a submodule", func(script string) string {
			r := s.withSubmodule()
			filterAt(r+"/sm", script, "config")
			return r
		}},
		{"monitor in a submodule", func(script string) string {
			r := s.withSubmodule()
			gitIn(t, r+"/sm", "config", "core.fsmonitor", script)
			return r
		}},
		{"fetch of a missing tree", func(script string) string {
			r := s.repo()
			trap(t, r, script, "HEAD^{tree}")
			remove(t, r+"/.git/index")
			return r
		}},
		{"fetch of a missing commit", func(script string) string {
			r := s.repo()
			trap(t, r, script, "HEAD")
			return r
		}},
	}

	for _, tc := range cases {
		script, marker := planted(t, s, "planted", !strings.HasPrefix(tc.name, "fetch"))
		path := tc.build(script)
		remove(t, marker)

		control := exec.Command("git", "-C", path, "status", "--porcelain")
		_ = control.Run()
		if ran(marker) == "" {
			t.Errorf("%s: fixture: plain git status ran nothing", tc.name)
			continue
		}

		path = tc.build(script) // the control may have repaired what made git run it
		remove(t, marker)
		_, _ = describeRepository(path) // refused or answered: what matters is what ran
		if got := ran(marker); got != "" {
			t.Errorf("%s: a command the repository named ran: %q", tc.name, got)
		}
	}
}

// WO-481@v4: git gets a small environment, and a relative place of the user's configuration is taken from the folder
// `answer` was started in.
func TestAnswerGivesGitASmallEnvironment(t *testing.T) {
	gitSandbox(t)
	t.Setenv("CALLER_ONLY", "seen")
	t.Setenv("GIT_CONFIG_GLOBAL", "settings")
	wanted, err := filepath.Abs("settings")
	if err != nil {
		t.Fatal(err)
	}
	env := guardedGitEnvironment()
	for _, entry := range env {
		if strings.HasPrefix(entry, "CALLER_ONLY=") {
			t.Errorf("git is given %q", entry)
		}
	}
	for _, entry := range []string{"GIT_CONFIG_GLOBAL=" + wanted, "GIT_ALLOW_PROTOCOL=", "GIT_NO_LAZY_FETCH=1"} {
		if !slices.Contains(env, entry) {
			t.Errorf("git is not given %q", entry)
		}
	}
}

// WO-481@v1: Without the newer variable that forbids fetching, as on an older git, the calls on the repository still fetch nothing.
func TestAnswerFetchesNothingWithoutTheNewerVariable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted commands are shell scripts")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	script, marker := planted(t, s, "upload-pack", false)
	r := s.repo()
	trap(t, r, script, "HEAD^{tree}")
	remove(t, r+"/.git/index")

	env := slices.DeleteFunc(guardedGitEnvironment(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_NO_LAZY_FETCH=")
	})
	if _, err := runGuardedGit(context.Background(), env, r, "cat-file", "-p", "HEAD^{tree}"); err == nil {
		t.Fatal("fixture: git read a tree that is not there")
	}
	if got := ran(marker); got != "" {
		t.Fatalf("a fetch ran %q", got)
	}
}

// WO-481@v1: answer keeps only safe directories from the environment
func TestAnswerKeepsOnlySafeDirectoriesFromTheEnvironment(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	owned := func() error {
		env := append(guardedGitEnvironment(), "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
		_, err := runGuardedGit(context.Background(), env, repo, "rev-parse", "HEAD")
		return err
	}
	if err := owned(); !errors.Is(err, errRepositoryOwner) {
		t.Fatalf("err = %v, want the owner refusal", err)
	}

	t.Setenv("GIT_CONFIG_COUNT", "3")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "from the environment")
	t.Setenv("GIT_CONFIG_KEY_1", "safe.directory")
	t.Setenv("GIT_CONFIG_VALUE_1", "/elsewhere")
	t.Setenv("GIT_CONFIG_KEY_2", "safe.Directory")
	t.Setenv("GIT_CONFIG_VALUE_2", "*")

	want := []string{
		"GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=/elsewhere",
		"GIT_CONFIG_KEY_1=safe.directory", "GIT_CONFIG_VALUE_1=*", "GIT_CONFIG_COUNT=2",
	}
	if got := callerSafeDirectories(); !slices.Equal(got, want) {
		t.Fatalf("kept %q, want %q", got, want)
	}
	if err := owned(); err != nil {
		t.Fatalf("with safe.directory in the environment: %v", err)
	}
}

// WO-481@v3: layouts in which the git directory is not a folder named .git beside the files are answered
func TestAnswerReadsEveryOrdinaryLayout(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	linked := s.dir() + "/linked"
	gitIn(t, repo, "worktree", "add", "-q", linked)
	separate := s.dir() + "/work"
	gitIn(t, s.root, "init", "-q", "--separate-git-dir", s.dir()+"/store", separate)
	put(t, separate+"/a.txt", "one\n")
	gitIn(t, separate, "add", "a.txt")
	gitIn(t, separate, "commit", "-qm", "one")
	layouts := map[string]string{
		"a linked worktree": linked, "a separate git directory": separate,
		"a submodule": s.withSubmodule() + "/sm", "a folder below the top": repo + "/dir",
	}
	if runtime.GOOS != "windows" {
		through := s.dir() + "/through"
		if err := os.Symlink(repo, through); err != nil {
			t.Fatal(err)
		}
		layouts["a symbolic link in the path"] = through
	}
	for name, path := range layouts {
		if facts, err := describeRepository(path); err != nil || len(facts.HeadFull) != 40 {
			t.Errorf("%s: head = %q, err = %v", name, facts.HeadFull, err)
		}
	}
}

// WO-481@v3: a result that is complete only after the time limit is not an answer, whichever reading came last
func TestResolveRepoStatusRefusesWhatFinishedLate(t *testing.T) {
	late := false
	resolver := gitRepoStatusResolver{
		timeLimit: 200 * time.Millisecond,
		runGit: func(ctx context.Context, _ string, args ...string) (string, error) {
			line := strings.Join(args, " ")
			switch {
			case strings.Contains(line, "--is-inside-work-tree"):
				return "true\n", nil
			case strings.Contains(line, "--git-common-dir"):
				if late {
					<-ctx.Done() // the last reading succeeds, after the limit
				}
				return ".git\n", nil
			case strings.Contains(line, "--absolute-git-dir"):
				return t.TempDir() + "\n", nil
			}
			return "main\n", nil
		},
	}
	request := repoStatusRequest{RepoPath: t.TempDir()}
	if _, err := resolver.ResolveRepoStatus(context.Background(), request); err != nil {
		t.Fatalf("the control: %v", err)
	}
	late = true
	if _, err := resolver.ResolveRepoStatus(context.Background(), request); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the time limit", err)
	}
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
		entries = append(entries, fmt.Sprintf("%s %v %d %d %x", relative, info.Mode(), info.Size(), written, sum[:8]))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// WO-481@v4: answer writes nothing into the repository
func TestAnswerWritesNothingIntoTheRepository(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	for name, repo := range map[string]string{"plain": s.repo(), "submodule": s.withSubmodule()} {
		touched(t, repo+"/a.txt") // `git status` would refresh the index for this
		before := snapshot(t, repo)
		if _, err := describeRepository(repo); err != nil {
			t.Fatal(err)
		}
		if after := snapshot(t, repo); !slices.Equal(before, after) {
			t.Errorf("%s: the repository was written:\n%s\n---\n%s", name,
				strings.Join(before, "\n"), strings.Join(after, "\n"))
		}
	}
}

// WO-481@v1: older git version
func TestOlderGitVersion(t *testing.T) {
	for printed, older := range map[string]bool{
		"git version 2.21.0\n":                 true,
		"git version 1.8.3.1\n":                true,
		"git version 2.22.0\n":                 false,
		"git version 2.54.0 (Apple Git-157)\n": false,
		"git version 3.0.0\n":                  false,
		"git version 2.45.1.windows.1\n":       false,
		"something else":                       false,
	} {
		if got := olderGitVersion(printed, minimumGitVersion); got != older {
			t.Errorf("olderGitVersion(%q) = %v, want %v", printed, got, older)
		}
	}
}
