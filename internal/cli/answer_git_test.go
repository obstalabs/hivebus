package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// WO-481@v1: `answer` runs nothing a repository's own configuration names, and says `dirty` as git does for an honest
// repository. Every attack has a control: plain `git status`, as `answer` ran it before, does run the planted command.

// WO-481@v1: gitSandbox gives git a home of its own, with one filter in the user's global configuration.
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
		{"filter.up.clean", "tr a-z A-Z"},
		{"filter.up.smudge", "tr A-Z a-z"},
		{"filter.up.required", "true"},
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

// WO-481@v1: repo has one commit with plain files and one that the user's global filter handles.
func (s *sandbox) repo(initArgs ...string) string {
	repo := filepath.Join(s.dir(), "repo")
	gitIn(s.t, s.root, append(append([]string{"init", "-q"}, initArgs...), repo)...)
	put(s.t, repo+"/a.txt", "hello\n")
	put(s.t, repo+"/dir/c.txt", "sea\n")
	put(s.t, repo+"/.gitattributes", "*.up filter=up\n")
	put(s.t, repo+"/b.up", "lower\n")
	gitIn(s.t, repo, "add", "-A")
	gitIn(s.t, repo, "commit", "-qm", "one")
	return repo
}

// WO-481@v1: a repository with a submodule and the given ignore setting
func (s *sandbox) withSubmodule(ignore string) string {
	sub, repo := s.repo(), s.repo()
	gitIn(s.t, repo, "submodule", "--quiet", "add", "file://"+sub, "sm")
	if ignore != "" {
		gitIn(s.t, repo, "config", "-f", ".gitmodules", "submodule.sm.ignore", ignore)
	}
	gitIn(s.t, repo, "add", "-A")
	gitIn(s.t, repo, "commit", "-qm", "sm")
	return repo
}

// WO-481@v1: commits inside the submodule, so the outer tree differs
func (s *sandbox) moveSubmodule(repo string) {
	put(s.t, repo+"/sm/a.txt", "moved\n")
	gitIn(s.t, repo+"/sm", "commit", "-qam", "moved")
}

// WO-481@v2: what `answer` says of the repository at path
func describeRepository(t *testing.T, path string) (bool, error) {
	t.Helper()
	facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: path})
	return facts.Dirty, err
}

// WO-481@v1: answer describes honest repositories as git does
func TestAnswerDescribesHonestRepositoriesAsGitDoes(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	linked := func() string {
		repo := s.repo()
		tree := repo + "-w"
		gitIn(t, repo, "worktree", "add", "-q", tree, "-b", "side")
		return tree
	}
	partial := func() string {
		origin := s.repo()
		gitIn(t, origin, "config", "uploadpack.allowFilter", "true")
		clone := origin + "-partial"
		gitIn(t, s.root, "clone", "-q", "--filter=blob:none", "file://"+origin, clone)
		return clone
	}
	edit := func(repo, name, content string) string {
		put(t, filepath.Join(repo, name), content)
		return repo
	}

	cases := []struct {
		name  string
		build func() string
		want  bool
		// differs marks a case where the answer deliberately differs from plain `git status`
		differs bool
	}{
		{name: "clean", build: func() string { return s.repo() }},
		{name: "changed", build: func() string { return edit(s.repo(), "a.txt", "other\n") }, want: true},
		{name: "added", want: true, build: func() string {
			r := edit(s.repo(), "new.txt", "n\n")
			gitIn(t, r, "add", "new.txt")
			return r
		}},
		{name: "untracked", build: func() string { return edit(s.repo(), "loose.txt", "n\n") }, want: true},
		{name: "deleted", want: true, build: func() string {
			r := s.repo()
			remove(t, r+"/a.txt")
			return r
		}},
		{name: "renamed", want: true, build: func() string {
			r := s.repo()
			gitIn(t, r, "mv", "a.txt", "z.txt")
			return r
		}},
		{name: "a name outside ASCII", want: true, build: func() string { return edit(s.repo(), "né é.txt", "n\n") }},
		{name: "started in a subfolder", want: true, build: func() string { return edit(s.repo(), "a.txt", "x\n") + "/dir" }},
		{name: "global filter, clean", build: func() string {
			r := s.repo()
			touched(t, r+"/b.up")
			return r
		}},
		{name: "global filter, changed", build: func() string { return edit(s.repo(), "b.up", "changed\n") }, want: true},
		{name: "info/exclude", build: func() string {
			r := edit(s.repo(), ".git/info/exclude", "ignored.txt\n")
			return edit(r, "ignored.txt", "x\n")
		}},
		{name: "the repository's own excludes file", build: func() string {
			r := edit(s.repo(), ".myignore", "skip.txt\n")
			gitIn(t, r, "add", ".myignore")
			gitIn(t, r, "commit", "-qm", "i")
			gitIn(t, r, "config", "core.excludesfile", r+"/.myignore")
			return edit(r, "skip.txt", "x\n")
		}},
		{name: "the repository's own attributes file", build: func() string {
			r := s.repo()
			put(t, r+".attributes", "u.txt filter=up\n")
			gitIn(t, r, "config", "core.attributesfile", r+".attributes")
			put(t, r+"/u.txt", "low\n")
			gitIn(t, r, "add", "u.txt")
			gitIn(t, r, "commit", "-qm", "u")
			touched(t, r+"/u.txt")
			return r
		}},
		{name: "linked worktree, clean", build: linked},
		{name: "linked worktree, changed", build: func() string { return edit(linked(), "a.txt", "other\n") }, want: true},
		{name: "sha-256, clean", build: func() string { return s.repo("--object-format=sha256") }},
		{name: "sha-256, changed", want: true, build: func() string {
			return edit(s.repo("--object-format=sha256"), "a.txt", "other\n")
		}},
		{name: "split index", build: func() string {
			r := s.repo()
			gitIn(t, r, "config", "core.splitIndex", "true")
			gitIn(t, r, "update-index", "--split-index")
			return r
		}},
		{name: "sparse checkout", build: func() string {
			r := s.repo()
			gitIn(t, r, "sparse-checkout", "set", "--cone", "dir")
			return r
		}},
		{name: "shallow clone", build: func() string {
			origin := edit(s.repo(), "a.txt", "two\n")
			gitIn(t, origin, "commit", "-qam", "two")
			clone := origin + "-shallow"
			gitIn(t, s.root, "clone", "-q", "--depth=1", "file://"+origin, clone)
			return clone
		}},
		{name: "partial clone, clean", build: partial},
		{name: "partial clone, changed", build: func() string { return edit(partial(), "a.txt", "other\n") }, want: true},
		{name: "shared clone", build: func() string {
			origin := s.repo()
			gitIn(t, s.root, "clone", "-q", "--shared", origin, origin+"-shared")
			return origin + "-shared"
		}},
		{name: "autocrlf", build: func() string {
			r := s.repo()
			gitIn(t, r, "config", "core.autocrlf", "true")
			remove(t, r+"/a.txt")
			gitIn(t, r, "checkout", "-q", "a.txt")
			touched(t, r+"/a.txt")
			return r
		}},
		{name: "filemode off", build: func() string {
			r := s.repo()
			gitIn(t, r, "config", "core.filemode", "false")
			if err := os.Chmod(r+"/a.txt", 0o755); err != nil {
				t.Fatal(err)
			}
			return r
		}},
		{name: "submodule, clean", build: func() string { return s.withSubmodule("") }},
		{name: "submodule moved", want: true, build: func() string {
			r := s.withSubmodule("")
			s.moveSubmodule(r)
			return r
		}},
		{name: "submodule, content changed", want: true, build: func() string {
			return edit(s.withSubmodule(""), "sm/a.txt", "x\n")
		}},
		{name: "submodule, untracked file", want: true, build: func() string {
			return edit(s.withSubmodule(""), "sm/loose", "x\n")
		}},
		{name: "nested submodule, content changed", want: true, build: func() string {
			inner, middle, r := s.repo(), s.repo(), s.repo()
			gitIn(t, middle, "submodule", "--quiet", "add", "file://"+inner, "in")
			gitIn(t, middle, "commit", "-qm", "in")
			gitIn(t, r, "submodule", "--quiet", "add", "file://"+middle, "mid")
			gitIn(t, r, "commit", "-qm", "mid")
			gitIn(t, r, "submodule", "--quiet", "update", "--init", "--recursive")
			return edit(r, "mid/in/a.txt", "deep\n")
		}},
		{name: "repository inside a repository", want: true, build: func() string {
			r := s.repo()
			gitIn(t, s.root, "init", "-q", r+"/old")
			put(t, r+"/old/f", "1\n")
			gitIn(t, r+"/old", "add", "f")
			gitIn(t, r+"/old", "commit", "-qm", "f")
			gitIn(t, r, "add", "old")
			gitIn(t, r, "commit", "-qm", "old")
			return edit(r, "old/f", "2\n")
		}},
		{name: "ignore=all, moved", build: func() string {
			r := s.withSubmodule("all")
			s.moveSubmodule(r)
			return r
		}},
		{name: "ignore=all, moved and staged", want: true, build: func() string {
			r := s.withSubmodule("all")
			s.moveSubmodule(r)
			gitIn(t, r, "add", "-f", "sm")
			return r
		}},
		{name: "ignore=all, folder removed", build: func() string {
			r := s.withSubmodule("all")
			remove(t, r+"/sm")
			return r
		}},
		{name: "ignore=dirty, content changed", build: func() string {
			return edit(s.withSubmodule("dirty"), "sm/a.txt", "x\n")
		}},
		{name: "ignore=dirty, moved", want: true, build: func() string {
			r := s.withSubmodule("dirty")
			s.moveSubmodule(r)
			return r
		}},
		{name: "ignore=untracked, untracked file", build: func() string {
			return edit(s.withSubmodule("untracked"), "sm/loose", "x\n")
		}},
		{name: "ignore=untracked, content changed", want: true, build: func() string {
			return edit(s.withSubmodule("untracked"), "sm/a.txt", "x\n")
		}},
		{name: "diff.ignoreSubmodules=all, moved", build: func() string {
			r := s.withSubmodule("")
			gitIn(t, r, "config", "diff.ignoreSubmodules", "all")
			s.moveSubmodule(r)
			return r
		}},
		// an ignore setting is about submodules; it hides no change to a file
		{name: "diff.ignoreSubmodules=all, a file changed", want: true, build: func() string {
			r := s.repo()
			gitIn(t, r, "config", "diff.ignoreSubmodules", "all")
			return edit(r, "a.txt", "other\n")
		}},
		{name: "ignore=all submodule, a file changed", want: true, build: func() string {
			return edit(s.withSubmodule("all"), "a.txt", "other\n")
		}},
		// deliberately different from plain git: the repository's own setting does not hide untracked files
		{name: "the repository hides untracked files", want: true, differs: true, build: func() string {
			r := s.repo()
			gitIn(t, r, "config", "status.showUntrackedFiles", "no")
			return edit(r, "loose.txt", "n\n")
		}},
	}

	for _, tc := range cases {
		path := tc.build()
		plain := gitIn(t, path, "status", "--porcelain") != ""
		if (plain == tc.want) == tc.differs {
			t.Errorf("%s: fixture: plain git says dirty=%v", tc.name, plain)
		}
		dirty, err := describeRepository(t, path)
		if err != nil || dirty != tc.want {
			t.Errorf("%s: dirty = %v, err = %v; want dirty = %v", tc.name, dirty, err, tc.want)
		}
	}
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

// WO-481@v1: answer runs nothing the repository names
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
	const (
		saysClean = iota
		saysDirty
		refusesForAFilter
		refuses
	)

	cases := []struct {
		name  string
		build func(script string) string
		want  int
	}{
		{name: "file-system monitor", want: saysClean, build: func(script string) string {
			r := s.repo()
			gitIn(t, r, "config", "core.fsmonitor", script)
			return r
		}},
		{name: "hook", want: saysClean, build: func(script string) string {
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
		{name: "filter", want: refusesForAFilter, build: func(script string) string {
			r := s.repo()
			filterAt(r, script, "config")
			return r
		}},
		{name: "filter from an included file", want: refusesForAFilter, build: func(script string) string {
			r := s.repo()
			put(t, r+"/.git/more", "[filter \"z\"]\nclean="+script+"\n")
			gitIn(t, r, "config", "include.path", "more")
			put(t, r+"/.gitattributes", "a.txt filter=z\n")
			touched(t, r+"/a.txt")
			return r
		}},
		{name: "filter in the worktree configuration", want: refusesForAFilter, build: func(script string) string {
			r := s.repo()
			gitIn(t, r, "config", "extensions.worktreeConfig", "true")
			filterAt(r, script, "config", "--worktree")
			return r
		}},
		{name: "filter in a submodule", want: refusesForAFilter, build: func(script string) string {
			r := s.withSubmodule("")
			filterAt(r+"/sm", script, "config")
			return r
		}},
		{name: "monitor in a submodule", want: saysClean, build: func(script string) string {
			r := s.withSubmodule("")
			gitIn(t, r+"/sm", "config", "core.fsmonitor", script)
			return r
		}},
		{name: "monitor in a submodule that .gitmodules only in the index says to enter", want: saysDirty,
			build: func(script string) string {
				r := s.withSubmodule("none")
				gitIn(t, r, "config", "diff.ignoreSubmodules", "dirty")
				gitIn(t, r+"/sm", "config", "core.fsmonitor", script)
				remove(t, r+"/.gitmodules")
				return r
			}},
		{name: "fetch of a missing tree", want: refuses, build: func(script string) string {
			r := s.repo()
			trap(t, r, script, "HEAD^{tree}")
			remove(t, r+"/.git/index")
			return r
		}},
		{name: "fetch of missing attributes", want: saysDirty, build: func(script string) string {
			r := s.repo()
			trap(t, r, script, "HEAD:.gitattributes")
			remove(t, r+"/.gitattributes")
			touched(t, r+"/a.txt")
			return r
		}},
		{name: "a folder laid out as a repository", want: refuses, build: func(script string) string {
			origin := s.repo()
			tools := origin + "/tools"
			if err := os.CopyFS(tools+"/refs", os.DirFS(origin+"/.git/refs")); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"HEAD", "index"} {
				data, err := os.ReadFile(origin + "/.git/" + name)
				if err != nil {
					t.Fatal(err)
				}
				put(t, tools+"/"+name, string(data))
			}
			if err := os.CopyFS(tools+"/objects", os.DirFS(origin+"/.git/objects")); err != nil {
				t.Fatal(err)
			}
			put(t, tools+"/config", "[core]\nrepositoryformatversion=0\nbare=false\nworktree=.\n[filter \"z\"]\nclean="+script+"\n")
			put(t, tools+"/.gitattributes", "a.txt filter=z\n")
			put(t, tools+"/a.txt", "HELLO\n") // the size the index records, so that git must read it
			return tools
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
		dirty, err := describeRepository(t, path)
		if got := ran(marker); got != "" {
			t.Errorf("%s: a command the repository named ran: %q", tc.name, got)
		}
		var filterError *repositoryFilterError
		switch tc.want {
		case saysClean, saysDirty:
			if err != nil || dirty != (tc.want == saysDirty) {
				t.Errorf("%s: dirty = %v, err = %v", tc.name, dirty, err)
			}
		case refusesForAFilter:
			if !errors.As(err, &filterError) || !slices.Equal(filterError.names, []string{"z"}) {
				t.Errorf("%s: err = %v, want a refusal naming the filter", tc.name, err)
			}
		case refuses:
			if !errors.Is(err, errRepositoryUnreadable) {
				t.Errorf("%s: err = %v, want a refusal", tc.name, err)
			}
		}
	}
}

// WO-481@v1: The user's own filter is trusted and runs, but without whatever else the caller's environment holds.
func TestAnswerGivesGitASmallEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted commands are shell scripts")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	script, marker := planted(t, s, "users-own", true)
	gitIn(t, s.root, "config", "--global", "filter.spy.clean", script)
	t.Setenv("CALLER_ONLY", "seen")

	build := func() string {
		r := s.repo()
		put(t, r+"/.gitattributes", "a.txt filter=spy\n")
		touched(t, r+"/a.txt")
		return r
	}
	control := exec.Command("git", "-C", build(), "status", "--porcelain")
	_ = control.Run()
	if !strings.Contains(ran(marker), "users-own seen") {
		t.Fatalf("fixture: plain git ran %q", ran(marker))
	}
	path := build()
	remove(t, marker)
	if _, err := describeRepository(t, path); err != nil {
		t.Fatal(err)
	}
	if got := ran(marker); !strings.Contains(got, "users-own none") || strings.Contains(got, "seen") {
		t.Fatalf("the filter saw %q, want it run without the caller's variable", got)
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
	if _, err := runGuardedGit(context.Background(), env, nil, r, "status", "--porcelain"); err == nil {
		t.Fatal("fixture: status read a tree that is not there")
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
		_, err := runGuardedGit(context.Background(), env, nil, repo, "rev-parse", "HEAD")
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

// WO-481@v1: answer limits submodules
func TestAnswerLimitsSubmodules(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.withSubmodule("")

	for name, reader := range map[string]struct {
		change func(*workTreeReader)
		want   error
	}{
		"number": {change: func(r *workTreeReader) { r.maxSubmodules = 0 }, want: errTooManySubmodules},
		"depth":  {change: func(r *workTreeReader) { r.maxDepth = 0 }, want: errSubmodulesTooDeep},
		"within": {change: func(*workTreeReader) {}},
	} {
		limited := newWorkTreeReader()
		reader.change(limited)
		if _, err := limited.dirty(context.Background(), repo, 0, false); !errors.Is(err, reader.want) {
			t.Errorf("%s: err = %v, want %v", name, err, reader.want)
		}
	}
}

// WO-481@v1: answer removes its temporary directory
func TestAnswerRemovesItsTemporaryDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the slow filter is a shell command")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	clean, refused, slow := s.repo(), s.repo(), s.repo()
	gitIn(t, refused, "config", "filter.z.clean", "cat")
	put(t, refused+"/.gitattributes", "a.txt filter=z\n")
	gitIn(t, s.root, "config", "--global", "filter.slow.clean", "sleep 5")
	put(t, slow+"/.gitattributes", "a.txt filter=slow\n")
	touched(t, slow+"/a.txt")

	temporary := s.dir()
	t.Setenv("TMPDIR", temporary)
	left := func(after string) {
		entries, err := os.ReadDir(temporary)
		if err != nil || len(entries) != 0 {
			t.Fatalf("after %s: %d entries left, %v", after, len(entries), err)
		}
	}

	if _, err := workTreeDirty(context.Background(), clean); err != nil {
		t.Fatal(err)
	}
	left("an answer")
	if _, err := workTreeDirty(context.Background(), refused); err == nil {
		t.Fatal("want a refusal")
	}
	left("a refusal")
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := workTreeDirty(ctx, slow); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the time limit", err)
	}
	if took := time.Since(started); took > 4*time.Second {
		t.Fatalf("the time limit took %v to hold", took)
	}
	left("a time limit")
}

// WO-481@v1: older git version
func TestOlderGitVersion(t *testing.T) {
	for printed, older := range map[string]bool{
		"git version 2.25.1\n":                 true,
		"git version 1.8.3.1\n":                true,
		"git version 2.26.0\n":                 false,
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
