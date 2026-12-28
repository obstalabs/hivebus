package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// WO-481@v2: `answer` asks git in the repository itself. These are the ways a repository could choose a program, or
// make `dirty` say something git would not, that only that way of asking is open to.

// WO-481@v2: git with the given input, its output trimmed
func gitFed(t *testing.T, dir, input string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	command.Stdin = strings.NewReader(input)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(output))
}

// WO-481@v2: a tree that holds one .gitattributes file, for attr.tree
func attributeTree(t *testing.T, repo, lines string) string {
	t.Helper()
	blob := gitFed(t, repo, lines, "hash-object", "-w", "--stdin")
	return gitFed(t, repo, "100644 blob "+blob+"\t.gitattributes\n", "mktree")
}

// WO-481@v2: each way of choosing a filter that `check-attr` has to see as `status` does; each control runs the script
func TestAnswerStartsNoFilterChosenIndirectly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted commands are shell scripts")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	filtered := func(repo, script, kind string) {
		gitIn(t, repo, "config", "filter.z."+kind, script)
		touched(t, repo+"/a.txt")
	}
	viaTree := func(kind string) func(string) string {
		return func(script string) string {
			r := s.repo()
			gitIn(t, r, "config", "attr.tree", attributeTree(t, r, "a.txt filter=z\n"))
			filtered(r, script, kind)
			return r
		}
	}
	cases := map[string]func(script string) string{
		"attr.tree, a clean command":   viaTree("clean"),
		"attr.tree, a process command": viaTree("process"),
		"attributes only in the index": func(script string) string {
			r := s.repo()
			put(t, r+"/.gitattributes", "a.txt filter=z\n")
			gitIn(t, r, "add", ".gitattributes")
			remove(t, r+"/.gitattributes")
			filtered(r, script, "clean")
			return r
		},
		"a macro attribute": func(script string) string {
			r := s.repo()
			put(t, r+"/.gitattributes", "[attr]m filter=z\na.txt m\n")
			filtered(r, script, "clean")
			return r
		},
		"an attributes file the repository names": func(script string) string {
			r := s.repo()
			put(t, r+"/.git/more-attributes", "a.txt filter=z\n")
			gitIn(t, r, "config", "core.attributesFile", r+"/.git/more-attributes")
			filtered(r, script, "clean")
			return r
		},
		"a filter named set": func(script string) string {
			r := s.repo()
			put(t, r+"/.gitattributes", "a.txt filter=set\n")
			gitIn(t, r, "config", "filter.set.clean", script)
			touched(t, r+"/a.txt")
			return r
		},
		"attr.tree in a submodule": func(script string) string {
			r := s.withSubmodule("")
			gitIn(t, r+"/sm", "config", "attr.tree", attributeTree(t, r+"/sm", "a.txt filter=z\n"))
			filtered(r+"/sm", script, "clean")
			return r
		},
		"the index hook with a stale index": func(script string) string {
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
		},
	}
	for name, build := range cases {
		script, marker := planted(t, s, "chosen", true)
		repo := build(script)
		remove(t, marker) // the fixture's own git calls
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err := workTreeDirty(ctx, repo)
		cancel()
		if got := ran(marker); got != "" {
			t.Errorf("%s: answer ran %q (err %v)", name, got, err)
		}
		control, controlMarker := planted(t, s, "control", true)
		repo = build(control)
		remove(t, controlMarker)
		gitIn(t, repo, "status", "--porcelain")
		if ran(controlMarker) == "" {
			t.Errorf("%s: fixture: git status does not run it either", name)
		}
	}
}

// WO-481@v2: the cases where rebuilding git's view in another folder had `answer` say other than `git status`
func TestAnswerSaysWhatGitStatusSays(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	gitIn(t, s.root, "config", "--global", "filter.f.clean", "tr a-z A-Z")
	cases := map[string]func() string{
		"attr.tree names a filter the work tree does not": func() string {
			r := s.repo()
			gitIn(t, r, "config", "attr.tree", attributeTree(t, r, "a.txt filter=f\n"))
			touched(t, r+"/a.txt")
			return r
		},
		"HEAD has a replace ref": func() string {
			r := s.repo()
			first := gitIn(t, r, "rev-parse", "HEAD")
			put(t, r+"/a.txt", "other\n")
			gitIn(t, r, "commit", "-qam", "two")
			second := gitIn(t, r, "rev-parse", "HEAD")
			put(t, r+"/a.txt", "hello\n")
			gitIn(t, r, "add", "-A")
			gitIn(t, r, "replace", second, first)
			return r
		},
		"the temporary folder is inside the checkout": func() string {
			r := s.repo()
			mustMkdir(t, r+"/tmp")
			t.Setenv("TMPDIR", r+"/tmp")
			return r
		},
		"a driver of yours named unspecified that no file uses": func() string {
			r := s.repo()
			gitIn(t, s.root, "config", "--global", "filter.unspecified.clean", "cat")
			return r
		},
		"an empty command only the repository has": func() string {
			r := s.repo()
			gitIn(t, r, "config", "filter.e.clean", "")
			put(t, r+"/.gitattributes", "a.txt filter=e\n")
			return r
		},
	}
	for name, build := range cases {
		repo := build()
		dirty, err := workTreeDirty(context.Background(), repo)
		if want := changedByGit(t, repo); err != nil || dirty != want {
			t.Errorf("%s: dirty = %v, err = %v; git status says %v", name, dirty, err, want)
		}
	}

	// a filter of yours that changes is seen by the next answer, since nothing is kept between them
	gitIn(t, s.root, "config", "--global", "filter.k.clean", "cat")
	repo := s.repo()
	put(t, repo+"/.gitattributes", "a.txt filter=k\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "two")
	if answerDirty(t, repo) {
		t.Fatal("fixture: a clean repository reads dirty")
	}
	gitIn(t, s.root, "config", "--global", "filter.k.clean", "tr a-z A-Z")
	touched(t, repo+"/a.txt")
	if !answerDirty(t, repo) {
		t.Error("after your filter changed, the file it now cleans otherwise reads clean")
	}
}

// WO-481@v2: a relative place of the user's configuration is taken from where `answer` runs, not from the repository
func TestAnswerReadsNoConfigurationFromTheRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted command is a shell command")
	}
	for _, variable := range []string{"GIT_CONFIG_GLOBAL", "XDG_CONFIG_HOME"} {
		s := &sandbox{t: t, root: gitSandbox(t)}
		repo, marker := s.repo(), s.dir()+"/ran"
		planted := "[filter \"f\"]\n\tclean = touch '" + marker + "'; cat\n"
		put(t, repo+"/cfg", planted)
		put(t, repo+"/cfg.d/git/config", planted)
		put(t, repo+"/.gitattributes", "a.txt filter=f\n")
		gitIn(t, repo, "add", "-A")
		gitIn(t, repo, "commit", "-qm", "two")
		touched(t, repo+"/a.txt")
		if variable == "XDG_CONFIG_HOME" {
			t.Setenv("GIT_CONFIG_GLOBAL", "")
			if err := os.Unsetenv("GIT_CONFIG_GLOBAL"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", s.dir())
			t.Setenv(variable, "cfg.d")
		} else {
			t.Setenv(variable, "cfg")
		}
		_, _ = workTreeDirty(context.Background(), repo)
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s relative: the repository's command ran", variable)
		}
	}
}

// WO-481@v2: a list the repository keeps or names, or a shared index, that is no ordinary file is refused before git
// opens it: a device has no line end, and git would read it into memory
func TestAnswerRefusesADeviceWhereGitReadsAList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("there is no /dev/zero")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	linked := func(path string) string {
		repo := s.repo()
		remove(t, repo+path)
		mustMkdir(t, repo+"/.git/info")
		if err := os.Symlink("/dev/zero", repo+path); err != nil {
			t.Fatal(err)
		}
		return repo
	}
	named := func(key string) string {
		repo := s.repo()
		gitIn(t, repo, "config", key, "/dev/zero")
		return repo
	}
	for name, repo := range map[string]string{
		"info/exclude":         linked("/.git/info/exclude"),
		"info/attributes":      linked("/.git/info/attributes"),
		"info/sparse-checkout": linked("/.git/info/sparse-checkout"),
		"core.attributesFile":  named("core.attributesFile"),
		"core.excludesFile":    named("core.excludesFile"),
		"a shared index":       linked("/.git/sharedindex." + strings.Repeat("0", 40)),
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err := workTreeDirty(ctx, repo)
		cancel()
		if !errors.Is(err, errRepositoryData) {
			t.Errorf("%s as a device: err = %v, want the data refusal", name, err)
		}
	}
}

// WO-481@v2: either barrier alone stops a fetch for a missing object; this is the variable, the transport left open
func TestAnswerFetchesNothingWithTheNewerVariableAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the planted commands are shell scripts")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	if olderGitVersion(gitIn(t, s.root, "version"), "2.45") {
		t.Skip("git before 2.45 does not know GIT_NO_LAZY_FETCH")
	}
	script, marker := planted(t, s, "upload-pack", false)
	r := s.repo()
	trap(t, r, script, "HEAD^{tree}")
	remove(t, r+"/.git/index")

	env := slices.DeleteFunc(guardedGitEnvironment(), func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_ALLOW_PROTOCOL=")
	})
	if _, err := runGuardedGit(context.Background(), env, nil, r, "status", "--porcelain"); err == nil {
		t.Fatal("fixture: status read a tree that is not there")
	}
	if got := ran(marker); got != "" {
		t.Fatalf("a fetch ran %q", got)
	}
}

// WO-481@v2: what git prints about a repository is read up to a limit, and a success past the deadline is none
func TestAnswerReadsNoMoreThanItsLimits(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	for name := range strings.SplitSeq("b c d e f g h i", " ") {
		put(t, repo+"/untracked-"+name+strings.Repeat("x", 100), "x")
	}
	was := gitOutputLimit
	t.Cleanup(func() { gitOutputLimit = was })
	gitOutputLimit = 512
	if _, err := workTreeDirty(context.Background(), repo); !errors.Is(err, errTooMuchOutput) {
		t.Errorf("err = %v, want the refusal of too much output", err)
	}
	gitOutputLimit = was

	over, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	if _, err := workTreeDirty(over, repo); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v after the deadline, want it refused", err)
	}
}
