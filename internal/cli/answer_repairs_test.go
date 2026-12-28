package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// WO-518@v1: what a second round of attacks found in the git fix: a `dirty` that was guessed, files left behind, and
// limits that refused honest repositories.

// WO-518@v1: conditional includes apply to the comparison as they apply to git, whatever kind of condition
func TestAnswerAppliesConditionalIncludes(t *testing.T) {
	conditions := map[string]func(t *testing.T, repo string) string{
		"gitdir":   func(_ *testing.T, repo string) string { return "gitdir:" + filepath.ToSlash(repo) + "/" },
		"onbranch": func(*testing.T, string) string { return "onbranch:main" },
		"hasconfig": func(t *testing.T, repo string) string {
			gitIn(t, repo, "remote", "add", "origin", "https://example.invalid/x.git")
			return "hasconfig:remote.*.url:https://example.invalid/**"
		},
	}
	for name, condition := range conditions {
		for direction, ignored := range map[string]bool{"ignored by the include": true, "shown by the include": false} {
			t.Run(name+" "+direction, func(t *testing.T) {
				s := &sandbox{t: t, root: gitSandbox(t)}
				repo, lists := s.repo(), s.dir()
				put(t, lists+"/loose", "loose.txt\n")
				put(t, lists+"/none", "")
				always, included := lists+"/loose", lists+"/none"
				if ignored {
					always, included = included, always
				}
				gitIn(t, s.root, "config", "--global", "core.excludesFile", always)
				put(t, lists+"/included", "[core]\n\texcludesFile = "+filepath.ToSlash(included)+"\n")
				gitIn(t, s.root, "config", "--global", "includeIf."+condition(t, repo)+".path", lists+"/included")
				put(t, repo+"/loose.txt", "x\n")

				dirty, err := describeRepository(t, repo)
				if says := gitIn(t, repo, "status", "--porcelain") != ""; says == ignored {
					t.Fatalf("fixture: git says dirty=%v", says)
				}
				if err != nil || dirty == ignored {
					t.Errorf("dirty = %v, err = %v; want %v", dirty, err, !ignored)
				}
			})
		}
	}
}

// WO-518@v1: a filter that only a conditional include defines is used, and one it changes is used as changed
func TestAnswerUsesFiltersFromConditionalIncludes(t *testing.T) {
	for name, changed := range map[string]bool{"defined by the include": false, "changed by the include": true} {
		t.Run(name, func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			lists, repo := s.dir(), filepath.Join(s.dir(), "repo")
			gitIn(t, s.root, "init", "-q", repo)
			condition := "includeIf.gitdir:" + filepath.ToSlash(repo) + "/.path"
			if changed {
				gitIn(t, s.root, "config", "--global", "filter.cond.clean", "tr a-z A-Z")
				put(t, lists+"/included", "[filter \"cond\"]\n\tclean = cat\n")
			} else {
				put(t, lists+"/included", "[filter \"cond\"]\n\tclean = tr a-z A-Z\n\trequired = true\n")
				gitIn(t, s.root, "config", "--global", condition, lists+"/included")
			}
			put(t, repo+"/.gitattributes", "*.cfg filter=cond\n")
			put(t, repo+"/a.cfg", "lower\n")
			gitIn(t, repo, "add", "-A")
			gitIn(t, repo, "commit", "-qm", "one")
			if changed {
				gitIn(t, s.root, "config", "--global", condition, lists+"/included")
			}
			touched(t, repo+"/a.cfg")

			dirty, err := describeRepository(t, repo) // before git status, which would save what it reads
			if says := gitIn(t, repo, "status", "--porcelain") != ""; says != changed {
				t.Fatalf("fixture: git says dirty=%v", says)
			}
			if err != nil || dirty != changed {
				t.Errorf("dirty = %v, err = %v; want %v", dirty, err, changed)
			}
		})
	}
}

// WO-518@v1: line-end settings of a conditional include apply too
func TestAnswerAppliesLineEndsFromAConditionalInclude(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	lists, repo := s.dir(), filepath.Join(s.dir(), "repo")
	gitIn(t, s.root, "init", "-q", repo)
	put(t, lists+"/included", "[core]\n\tautocrlf = true\n")
	gitIn(t, s.root, "config", "--global", "includeIf.gitdir:"+filepath.ToSlash(repo)+"/.path", lists+"/included")
	put(t, repo+"/a.txt", "one\r\ntwo\r\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "one")
	touched(t, repo+"/a.txt")

	dirty, err := describeRepository(t, repo)
	if says := gitIn(t, repo, "status", "--porcelain"); says != "" {
		t.Fatalf("fixture: git says %q", says)
	}
	if err != nil || dirty {
		t.Errorf("dirty = %v, err = %v; want clean", dirty, err)
	}
}

// WO-518@v1: a condition that only the temporary directory meets must not decide anything about the repository
func TestAnswerIgnoresNoChangeForAConditionItsOwnFolderMeets(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo, lists, temporary := s.repo(), s.dir(), s.dir()
	t.Setenv("TMPDIR", temporary)
	put(t, lists+"/loose", "loose.txt\n")
	put(t, lists+"/included", "[core]\n\texcludesFile = "+filepath.ToSlash(lists)+"/loose\n")
	gitIn(t, s.root, "config", "--global", "includeIf.gitdir:"+filepath.ToSlash(temporary)+"/.path", lists+"/included")
	put(t, repo+"/loose.txt", "x\n")

	dirty, err := workTreeDirty(context.Background(), repo)
	if says := gitIn(t, repo, "status", "--porcelain"); says == "" {
		t.Fatal("fixture: git says clean")
	}
	if err == nil && !dirty {
		t.Error("a repository with an untracked file reads clean")
	}
}

// WO-518@v1: an honest split index is read right in every index format
func TestAnswerReadsSplitIndexesOfEveryFormat(t *testing.T) {
	for name, format := range map[string]struct {
		init []string
		make func(t *testing.T, repo string)
	}{
		"version 2": {make: func(*testing.T, string) {}},
		"version 3, intent to add": {make: func(t *testing.T, repo string) {
			put(t, repo+"/later.txt", "later\n")
			gitIn(t, repo, "add", "-N", "later.txt")
		}},
		"version 4": {make: func(t *testing.T, repo string) { gitIn(t, repo, "update-index", "--index-version=4") }},
		"sha256":    {init: []string{"--object-format=sha256"}, make: func(*testing.T, string) {}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			repo := s.repo(format.init...)
			gitIn(t, repo, "update-index", "--split-index")
			format.make(t, repo)
			for range 2 {
				says := gitIn(t, repo, "status", "--porcelain") != ""
				dirty, err := describeRepository(t, repo)
				if err != nil || dirty != says {
					t.Errorf("dirty = %v, err = %v; git says %v", dirty, err, says)
				}
				put(t, repo+"/dir/c.txt", "river\n")
			}
		})
	}
}

// WO-518@v1: a repository with many checked-out submodules, or submodules deep inside each other, is answered
func TestAnswerAnswersManySubmodules(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	one := s.repo()
	head := gitIn(t, one, "rev-parse", "HEAD")
	add := func(t *testing.T, repo, path, from, commit string) {
		t.Helper()
		if err := os.CopyFS(filepath.Join(repo, path), os.DirFS(from)); err != nil && !errors.Is(err, fs.ErrExist) {
			t.Fatal(err)
		}
		gitIn(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+commit+","+path)
	}

	t.Run("101 side by side", func(t *testing.T) {
		repo := s.repo()
		for i := range 101 {
			add(t, repo, fmt.Sprintf("m%03d", i), one, head)
		}
		gitIn(t, repo, "commit", "-qm", "many")
		dirty, err := workTreeDirty(context.Background(), repo)
		if says := gitIn(t, repo, "status", "--porcelain"); says != "" {
			t.Fatalf("fixture: git says %q", says)
		}
		if err != nil || dirty {
			t.Errorf("dirty = %v, err = %v; want clean", dirty, err)
		}
	})

	t.Run("10 inside each other", func(t *testing.T) {
		inner, commit := one, head
		for range 10 {
			outer := s.repo()
			add(t, outer, "sm", inner, commit)
			gitIn(t, outer, "commit", "-qm", "nest")
			inner, commit = outer, gitIn(t, outer, "rev-parse", "HEAD")
		}
		dirty, err := workTreeDirty(context.Background(), inner)
		if err != nil || dirty {
			t.Errorf("dirty = %v, err = %v; want clean", dirty, err)
		}
	})
}

// WO-518@v1: what git runs for the user does not load Python modules from the repository
func TestAnswerGivesPythonASafePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the filters are shell commands")
	}
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo, seen := s.repo(), s.dir()+"/seen"
	gitIn(t, s.root, "config", "--global", "filter.env.clean", "printenv PYTHONSAFEPATH > '"+seen+"'; cat")
	put(t, repo+"/.gitattributes", "a.txt filter=env\n")
	touched(t, repo+"/a.txt")
	if _, err := workTreeDirty(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(seen); err != nil || strings.TrimSpace(string(data)) != "1" {
		t.Errorf("PYTHONSAFEPATH in the filter is %q (%v), want 1", data, err)
	}

	if exec.Command("python3", "-c", "import sys; sys.exit(sys.version_info < (3, 11))").Run() != nil {
		t.Skip("python3 3.11 or newer is needed for the module check")
	}
	module, ran := s.repo(), s.dir()+"/ran"
	gitIn(t, s.root, "config", "--global", "filter.py.clean", "python3 -m hivemod")
	put(t, module+"/hivemod.py", "import sys\nopen('"+ran+"', 'w').write('ran')\nsys.stdout.write(sys.stdin.read())\n")
	put(t, module+"/.gitattributes", "a.txt filter=py\n")
	touched(t, module+"/a.txt")
	// WO-531@v1: the filter cannot load its module, so it fails, and a filter that fails is refused
	var failed *userFilterError
	if _, err := workTreeDirty(context.Background(), module); !errors.As(err, &failed) || failed.name != "py" {
		t.Fatalf("err = %v, want a refusal for the filter", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("answer ran a module of the repository")
	}
	gitIn(t, module, "status", "--porcelain")
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("fixture: git status does not run the module either")
	}
}

// WO-518@v1: the hint about a missing filter invites no one to run the repository's command, nor prints its name so
// that a shell would act on it
func TestAnswerHintsWithoutShellCode(t *testing.T) {
	for name, shown := range map[string]string{"z": "'z'", "x$(id)": "", "a'b": ""} {
		s := &sandbox{t: t, root: gitSandbox(t)}
		repo := s.repo()
		gitIn(t, repo, "config", "filter."+name+".clean", "cat")
		put(t, repo+"/.gitattributes", "a.txt filter="+name+"\n")
		_, err := workTreeDirty(context.Background(), repo)
		if err == nil {
			t.Fatalf("%s: not refused", name)
		}
		message := err.Error()
		if strings.ContainsAny(message, "$`\"\\") || (shown != "" && !strings.Contains(message, shown)) ||
			(shown == "" && strings.Contains(message, name)) {
			t.Errorf("%s: %s", name, message)
		}
		if !strings.Contains(message, "never one copied from this repository") {
			t.Errorf("%s: no warning about the repository's command: %s", name, message)
		}
	}
}
