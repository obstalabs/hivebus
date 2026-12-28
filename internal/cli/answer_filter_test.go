package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// WO-531@v1: a filter of the user's own that fails leaves `dirty` untold. git compares the file as it is then, so
// `answer` refuses and says which filter failed, instead of signing that guess.

// WO-531@v1: a repository whose a.txt goes through the filter "f". With filtered the commit holds what the filter
// gives, so git status calls the file unchanged; without it the commit holds the file as it is, so it is changed.
func filtered(t *testing.T, s *sandbox, command string, filtered bool) string {
	t.Helper()
	repo := s.repo()
	put(t, repo+"/.gitattributes", "*.up filter=up\na.txt filter=f\n")
	if filtered {
		gitIn(t, s.root, "config", "--global", "filter.f.clean", command)
		gitIn(t, repo, "add", "--renormalize", ".")
		gitIn(t, repo, "add", ".gitattributes")
		gitIn(t, repo, "commit", "-qm", "two")
	} else {
		gitIn(t, repo, "commit", "-qam", "two")
		gitIn(t, s.root, "config", "--global", "filter.f.clean", command)
	}
	touched(t, repo+"/a.txt")
	return repo
}

// WO-531@v1: git status with the caller's whole environment, the answer the refusal must not contradict. It writes
// no index: git compares times to the second, so a refreshed index would keep answer from reading the file again.
func changedByGit(t *testing.T, repo string) bool {
	t.Helper()
	return gitIn(t, repo, "--no-optional-locks", "status", "--porcelain", "--no-renames") != ""
}

// WO-531@v1: the refusal for the user's filter "f"
func refusedForFilter(t *testing.T, repo string) {
	t.Helper()
	dirty, err := workTreeDirty(context.Background(), repo)
	var failed *userFilterError
	if !errors.As(err, &failed) || failed.name != "f" {
		t.Errorf("dirty = %v, err = %v; want a refusal naming the filter", dirty, err)
	}
}

// WO-531@v1: answer says what git status says
func agreesWithGit(t *testing.T, repo string) {
	t.Helper()
	want := changedByGit(t, repo)
	dirty, err := workTreeDirty(context.Background(), repo)
	if err != nil || dirty != want {
		t.Errorf("dirty = %v, err = %v; git status says changed = %v", dirty, err, want)
	}
}

// WO-531@v1: a Python filter that imports a module beside its script, which Python 3.11 keeps from it under answer
func TestAnswerRefusesWhenAPythonFilterCannotImport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	if exec.Command("python3", "-c", "pass").Run() != nil {
		t.Skip("python3 is needed")
	}
	safePath := exec.Command("python3", "-c", "import sys; sys.exit(sys.version_info < (3, 11))").Run() == nil
	for _, unchanged := range []bool{true, false} {
		t.Run(fmt.Sprintf("git says unchanged %v", unchanged), func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			tools := s.dir()
			put(t, tools+"/clean.py", "import sys\nimport helper\nsys.stdout.write(helper.clean(sys.stdin.read()))\n")
			put(t, tools+"/helper.py", "def clean(text):\n    return text.upper()\n")
			repo := filtered(t, s, "python3 '"+tools+"/clean.py'", unchanged)
			if changedByGit(t, repo) == unchanged {
				t.Fatal("fixture: git status does not say what the case needs")
			}
			if safePath {
				refusedForFilter(t, repo)
			} else {
				agreesWithGit(t, repo) // an older Python searches the folder of the script
			}
		})
		t.Run(fmt.Sprintf("a script of its own, git says unchanged %v", unchanged), func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			tools := s.dir()
			put(t, tools+"/upper.py", "import sys\nsys.stdout.write(sys.stdin.read().upper())\n")
			agreesWithGit(t, filtered(t, s, "python3 '"+tools+"/upper.py'", unchanged))
		})
	}
}

// WO-531@v1: a filter that needs a variable of the user's shell, which answer does not pass on
func TestAnswerRefusesWhenAFilterNeedsAVariable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	const command = `test -n "$HB_TEST_SETTING" && tr a-z A-Z`
	for _, unchanged := range []bool{true, false} {
		for _, required := range []string{"", "false"} { // the user's own `required = false` does not allow a guess
			t.Run(fmt.Sprintf("git says unchanged %v, required %q", unchanged, required), func(t *testing.T) {
				s := &sandbox{t: t, root: gitSandbox(t)}
				t.Setenv("HB_TEST_SETTING", "set")
				if required != "" {
					gitIn(t, s.root, "config", "--global", "filter.f.required", required)
				}
				repo := filtered(t, s, command, unchanged)
				if changedByGit(t, repo) == unchanged {
					t.Fatal("fixture: git status does not say what the case needs")
				}
				refusedForFilter(t, repo)
			})
		}
	}
}

// WO-531@v1: a long-running filter that offers capability and, asked to clean a file, says it failed
func longRunningFilter(t *testing.T, s *sandbox, capability string) string {
	t.Helper()
	packet := func(line string) string { return fmt.Sprintf(`%04x%s\n`, len(line)+5, line) }
	script := s.dir() + "/filter.sh"
	text := "#!/bin/sh\nprintf '" + packet("git-filter-server") + packet("version=2") + "0000'\n" +
		"printf '" + packet("capability="+capability) + "0000'\n"
	if capability == "clean" {
		text += "printf '" + packet("status=error") + "0000'\n"
	}
	put(t, script, text+"exec cat >/dev/null\n")
	if err := os.Chmod(script, 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

// WO-531@v1: a long-running filter that fails is refused; one that offers no clean, a smudge filter and a filter set to
// nothing are left as git leaves them
func TestAnswerRefusesOnlyForAFilterThatShouldClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell scripts")
	}
	for name, test := range map[string]struct {
		settings func(t *testing.T, s *sandbox) map[string]string
		refused  bool
	}{
		"long-running filter that fails": {func(t *testing.T, s *sandbox) map[string]string {
			return map[string]string{"filter.f.process": longRunningFilter(t, s, "clean")}
		}, true},
		// git carries on without it, so the guess would be the same as with no filter at all
		"long-running filter that is not there": {func(*testing.T, *sandbox) map[string]string {
			return map[string]string{"filter.f.process": "/no/such/program"}
		}, true},
		"long-running filter without clean that the user requires": {func(t *testing.T, s *sandbox) map[string]string {
			return map[string]string{"filter.f.process": longRunningFilter(t, s, "smudge"), "filter.f.required": "true"}
		}, true},
		"long-running filter that only smudges": {func(t *testing.T, s *sandbox) map[string]string {
			return map[string]string{"filter.f.process": longRunningFilter(t, s, "smudge")}
		}, false},
		"long-running smudge filter beside a clean command": {func(t *testing.T, s *sandbox) map[string]string {
			return map[string]string{"filter.f.process": longRunningFilter(t, s, "smudge"), "filter.f.clean": "exit 1"}
		}, false},
		"smudge command only": {func(*testing.T, *sandbox) map[string]string {
			return map[string]string{"filter.f.smudge": "exit 1"}
		}, false},
		"clean command set to nothing": {func(*testing.T, *sandbox) map[string]string {
			return map[string]string{"filter.f.clean": ""}
		}, false},
		// WO-531@v2: git takes a process setting, even an empty one, instead of the clean command
		"clean command beside a process set to nothing": {func(*testing.T, *sandbox) map[string]string {
			return map[string]string{"filter.f.clean": "exit 1", "filter.f.process": ""}
		}, false},
	} {
		for _, edited := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, edited %v", name, edited), func(t *testing.T) {
				s := &sandbox{t: t, root: gitSandbox(t)}
				repo := s.repo()
				put(t, repo+"/.gitattributes", "*.up filter=up\na.txt filter=f\n")
				gitIn(t, repo, "commit", "-qam", "two")
				for key, value := range test.settings(t, s) {
					gitIn(t, s.root, "config", "--global", key, value)
				}
				if edited {
					put(t, repo+"/a.txt", "howdy\n") // the size of "hello": git has to read the file, through its filter
				}
				touched(t, repo+"/a.txt")
				if test.refused {
					refusedForFilter(t, repo)
				} else {
					agreesWithGit(t, repo)
				}
			})
		}
	}
}

// WO-531@v1: a filter from a conditional include is required too, and a name that is not plain is not printed
func TestAnswerRequiresAFilterWhereverAndHoweverItIsNamed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	t.Run("through a conditional include", func(t *testing.T) {
		s := &sandbox{t: t, root: gitSandbox(t)}
		repo := s.repo()
		put(t, repo+"/.gitattributes", "*.up filter=up\na.txt filter=f\n")
		gitIn(t, repo, "commit", "-qam", "two")
		included := s.dir() + "/included"
		put(t, included, "[filter \"f\"]\n\tclean = exit 1\n")
		gitIn(t, s.root, "config", "--global", "includeIf.gitdir:"+repo+"/.git.path", included)
		touched(t, repo+"/a.txt")
		refusedForFilter(t, repo)
	})
	t.Run("an odd name", func(t *testing.T) {
		s := &sandbox{t: t, root: gitSandbox(t)}
		repo := s.repo()
		const name = `a"b=c`
		put(t, repo+"/.gitattributes", "*.up filter=up\na.txt filter="+name+"\n")
		gitIn(t, repo, "commit", "-qam", "two")
		gitIn(t, s.root, "config", "--global", "filter."+name+".clean", "exit 1")
		touched(t, repo+"/a.txt")
		_, err := workTreeDirty(context.Background(), repo)
		var failed *userFilterError
		if !errors.As(err, &failed) || failed.name != name || strings.Contains(err.Error(), name) {
			t.Errorf("err = %v; want a refusal for the filter that does not print its name", err)
		}
	})
}

// WO-531@v3: a filter of the user's that the repository sets otherwise: git status runs the repository's, `answer` never
// does, so it refuses rather than signing what the user's own gives
func TestAnswerRefusesAFilterTheRepositorySetsOtherwise(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	local := func(key, value string) func(*testing.T, *sandbox, string) {
		return func(t *testing.T, _ *sandbox, repo string) { gitIn(t, repo, "config", key, value) }
	}
	for name, test := range map[string]struct {
		set     func(*testing.T, *sandbox, string)
		refused bool
	}{
		"control: nothing in the repository": {func(*testing.T, *sandbox, string) {}, false},
		"another clean command":              {local("filter.f.clean", "cat"), true},
		"an empty clean command":             {local("filter.f.clean", ""), true},
		"an empty process beside it":         {local("filter.f.process", ""), true},
		"the same clean command":             {local("filter.f.clean", "tr a-z A-Z"), false},
		"a filter no tracked file uses":      {local("filter.nobody.clean", "cat"), true},
		"worktree scope": {func(t *testing.T, _ *sandbox, repo string) {
			gitIn(t, repo, "config", "extensions.worktreeConfig", "true")
			gitIn(t, repo, "config", "--worktree", "filter.f.clean", "cat")
		}, true},
		"a file the repository includes": {func(t *testing.T, s *sandbox, repo string) {
			included := s.dir() + "/more"
			put(t, included, "[filter \"f\"]\n\tclean = cat\n")
			gitIn(t, repo, "config", "include.path", included)
		}, true},
		"the user's own again after it": {func(t *testing.T, s *sandbox, repo string) {
			included := s.dir() + "/more"
			put(t, included, "[filter \"f\"]\n\tclean = tr a-z A-Z\n")
			gitIn(t, repo, "config", "filter.f.clean", "cat")
			gitIn(t, repo, "config", "include.path", included)
		}, false},
	} {
		for _, commitFiltered := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, filtered in the commit %v", name, commitFiltered), func(t *testing.T) {
				s := &sandbox{t: t, root: gitSandbox(t)}
				gitIn(t, s.root, "config", "--global", "filter.nobody.clean", "tr a-z A-Z")
				repo := filtered(t, s, "tr a-z A-Z", commitFiltered)
				test.set(t, s, repo)
				if !test.refused {
					agreesWithGit(t, repo)
					return
				}
				dirty, err := workTreeDirty(context.Background(), repo)
				var refusal *repositoryFilterError
				named := "f"
				if name == "a filter no tracked file uses" {
					named = "nobody" // WO-518@v3: refused though no file needs it
				}
				if !errors.As(err, &refusal) || !slices.Equal(refusal.names, []string{named}) {
					t.Errorf("dirty = %v, err = %v; want a refusal naming the filter", dirty, err)
				}
			})
		}
	}
}
