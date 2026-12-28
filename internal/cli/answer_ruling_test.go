package cli

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// WO-481@v3: untracked files are left out only when the user hides them and git would too in this repository.
func TestAnswerHidesUntrackedOnlyWhenTheUserAndGitBothDo(t *testing.T) {
	for _, c := range []struct {
		user, repository string
		changed          bool
	}{
		{"", "", true}, {"", "no", true}, {"", "all", true},
		{"no", "", false}, {"no", "no", false}, {"no", "all", true}, {"no", "normal", true},
		{"all", "no", true}, {"false", "true", true},
	} {
		t.Run("user "+c.user+", repository "+c.repository, func(t *testing.T) {
			s := &sandbox{t: t, root: gitSandbox(t)}
			repo := s.repo()
			if c.user != "" {
				gitIn(t, s.root, "config", "--global", "status.showUntrackedFiles", c.user)
			}
			if c.repository != "" {
				gitIn(t, repo, "config", "status.showUntrackedFiles", c.repository)
			}
			put(t, repo+"/new.txt", "new\n")
			dirty, err := workTreeDirty(context.Background(), repo)
			if err != nil || dirty != c.changed {
				t.Errorf("dirty = %v, err = %v, want %v", dirty, err, c.changed)
			}
		})
	}
}

// WO-481@v3: the work tree that is compared belongs to the git directory of the folder asked about, or nothing is told.
func TestAnswerRefusesAWorkTreeOfAnotherRepository(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	asked, other := s.repo(), s.repo()
	put(t, asked+"/a.txt", "changed where nobody looks\n")
	gitIn(t, asked, "config", "core.worktree", other)
	if dirty, err := workTreeDirty(context.Background(), asked); !errors.Is(err, errWorkTreeElsewhere) {
		t.Errorf("dirty = %v, err = %v, want a refusal", dirty, err)
	}
}

// WO-481@v3: layouts in which the git directory is not a folder named .git beside the files are still answered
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
		"a submodule": s.withSubmodule("") + "/sm", "a folder below the top": repo + "/dir",
	}
	if runtime.GOOS != "windows" {
		through := s.dir() + "/through"
		if err := os.Symlink(repo, through); err != nil {
			t.Fatal(err)
		}
		layouts["a symbolic link in the path"] = through
	}
	for name, path := range layouts {
		if dirty, err := workTreeDirty(context.Background(), path); err != nil || dirty {
			t.Errorf("%s: dirty = %v, err = %v, want clean", name, dirty, err)
		}
	}
}

// WO-518@v3: a repository that brings a filter of its own is refused whether or not a tracked file needs it, so nothing
// that can change in the work tree while git reads decides which filter runs.
func TestAnswerRefusesARepositoryFilterNoFileNeeds(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	gitIn(t, repo, "config", "filter.idle.clean", "cat")
	var refusal *repositoryFilterError
	dirty, err := workTreeDirty(context.Background(), repo)
	if !errors.As(err, &refusal) || !slices.Equal(refusal.names, []string{"idle"}) {
		t.Errorf("dirty = %v, err = %v; want a refusal naming the filter", dirty, err)
	}
}

// WO-518@v3: the control: what `git lfs install` and then `git lfs install --local` leave is the user's own filter
func TestAnswerAcceptsARepositoryCopyOfTheUsersFilter(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	repo := s.repo()
	for _, where := range [][]string{{s.root, "--global"}, {repo, "--local"}} {
		gitIn(t, where[0], "config", where[1], "filter.kept.clean", "cat")
		gitIn(t, where[0], "config", where[1], "filter.kept.smudge", "cat")
		gitIn(t, where[0], "config", where[1], "filter.kept.required", "true")
	}
	agreesWithGit(t, repo)
}

// WO-481@v3: a result that is complete only after the time limit is not an answer, whichever reading came last
func TestResolveRepoStatusRefusesWhatFinishedLate(t *testing.T) {
	late := false
	resolver := gitRepoStatusResolver{
		timeLimit: 200 * time.Millisecond,
		dirty:     func(context.Context, string) (bool, error) { return false, nil },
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
