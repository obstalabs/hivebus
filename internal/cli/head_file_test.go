package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WO-95@v5: one read says both "detached" and which commit: a checkout made right after it changes nothing
func TestADetachedCommitIsTheOneHEADHeld(t *testing.T) {
	repo := t.TempDir()
	commitIn := func(args ...string) {
		gitIn(t, repo, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	commitIn("commit", "-q", "--allow-empty", "-m", "a")
	gitIn(t, repo, "checkout", "-q", "-b", "topic")
	commitIn("commit", "-q", "--allow-empty", "-m", "b")
	a, err := runGitCommand(context.Background(), repo, "rev-parse", "main")
	if err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "checkout", "-q", "--detach", "main")
	// after the read of HEAD, before every further question, the repository switches between "topic at B" and
	// "detached at A"; the question for the git directory, which comes before the read, is left alone
	var on bool
	facts, err := gitRepoStatusResolver{runGit: func(ctx context.Context, path string, args ...string) (string, error) {
		if strings.Join(args, " ") != "rev-parse --absolute-git-dir" {
			if on = !on; on {
				gitIn(t, repo, "checkout", "-q", "topic")
			} else {
				gitIn(t, repo, "checkout", "-q", "--detach", "main")
			}
		}
		return runGitCommand(ctx, path, args...)
	}}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
	if err != nil {
		t.Fatal(err)
	}
	if facts.Branch != "HEAD" || facts.HeadFull != strings.TrimSpace(a) {
		t.Errorf("stated %s at %s; HEAD was detached at A when it was read", facts.Branch, facts.HeadShort)
	}
}

// WO-95@v6: the forms left to git, while the folder switches after every question: what is stated was one true state
func TestAMovingHEADLeftToGitIsOfOneMoment(t *testing.T) {
	for name, options := range map[string][]string{"symbolic link": {"-c", "core.preferSymlinkRefs=true", "init", "-q", "-b", "main"},
		"reftable": {"init", "-q", "-b", "main", "--ref-format=reftable"}} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, linked worktree %v", name, linked), func(t *testing.T) {
				repo := t.TempDir()
				run := func(dir string, args ...string) {
					gitIn(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
						"-c", "core.hooksPath=" + os.DevNull, "-c", "core.preferSymlinkRefs=true"}, args...)...)
				}
				gitIn(t, repo, options...)
				run(repo, "commit", "-q", "--allow-empty", "-m", "a")
				run(repo, "branch", "topic")
				if linked {
					other := filepath.Join(t.TempDir(), "other")
					run(repo, "worktree", "add", "-q", "--detach", other, "main")
					repo = other
				} else {
					run(repo, "checkout", "-q", "--detach", "main")
				}
				a, err := runGitCommand(context.Background(), repo, "rev-parse", "HEAD")
				if err != nil {
					t.Fatal(err)
				}
				run(repo, "checkout", "-q", "topic")
				run(repo, "commit", "-q", "--allow-empty", "-m", "b")
				run(repo, "checkout", "-q", "--detach", strings.TrimSpace(a))
				// the switch falls after every question, starting from either side
				for _, start := range []bool{false, true} {
					run(repo, "checkout", "-q", "--detach", strings.TrimSpace(a))
					on := start
					facts, err := gitRepoStatusResolver{runGit: func(ctx context.Context, path string, args ...string) (string, error) {
						out, err := runGitCommand(ctx, path, args...)
						if on = !on; on {
							run(repo, "checkout", "-q", "topic")
						} else {
							run(repo, "checkout", "-q", "--detach", strings.TrimSpace(a))
						}
						return out, err
					}}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
					if err != nil {
						t.Fatal(err)
					}
					if atA := facts.HeadFull == strings.TrimSpace(a); atA != (facts.Branch == "HEAD") {
						t.Errorf("stated %s at %s, which HEAD never was", facts.Branch, facts.HeadShort)
					}
				}
			})
		}
	}
}

// WO-95@v5: a HEAD that is a symbolic link, and the reftable format, keep working
func TestOtherFormsOfHEAD(t *testing.T) {
	for name, options := range map[string][]string{"symbolic link": {"-c", "core.preferSymlinkRefs=true", "init", "-q", "-b", "main"},
		"reftable": {"init", "-q", "-b", "main", "--ref-format=reftable"}} {
		t.Run(name, func(t *testing.T) {
			repo := t.TempDir()
			gitIn(t, repo, options...)
			gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "--allow-empty", "-m", "a")
			if name == "symbolic link" {
				gitIn(t, repo, "-c", "core.preferSymlinkRefs=true", "symbolic-ref", "HEAD", "refs/heads/main")
				if info, err := os.Lstat(filepath.Join(repo, ".git", "HEAD")); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Skip("this git or system makes no symbolic link")
				}
			}
			for _, want := range []string{"main", "HEAD"} {
				facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
				if err != nil || facts.Branch != want || !strings.HasPrefix(facts.HeadFull, facts.HeadShort) {
					t.Errorf("want %s: %v, %+v", want, err, facts)
				}
				gitIn(t, repo, "checkout", "-q", "--detach")
			}
		})
	}
}

// WO-478@v2: one reading of one setting on both sides; an unreadable address is called that, and never matches
func TestBothSidesReadTheOriginAlike(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	for _, origin := range []string{"ext::sh -c command %S", "   ", "host:org/repo"} {
		gitIn(t, repo, "config", "remote.origin.url", origin)
		raw, err := runGitCommand(context.Background(), repo, "config", "--get", "remote.origin.url")
		if err != nil {
			t.Fatal(err)
		}
		asked, err := addressedRepoOrigin(context.Background(), repo)
		if err != nil || (asked == unreadableRemote) == (origin == "host:org/repo") {
			t.Errorf("%q: asker reads %q, %v", raw, asked, err)
		}
		check, err := verifyRepoStatusRemote(repo, "", asked)
		if origin != "host:org/repo" && (check == askRemoteCheckMatch || err == nil || !strings.Contains(err.Error(), "cannot be read")) {
			t.Errorf("%q: %s, %v", origin, check, err)
		}
	}
}

// WO-95@v7: HEAD replaced by a symbolic link between the look and the opening is not read through the link
func TestAHEADReplacedWhileItIsOpenedIsLeftToGit(t *testing.T) {
	gitDir := t.TempDir()
	head, other := filepath.Join(gitDir, "HEAD"), filepath.Join(gitDir, "topic")
	if err := os.WriteFile(head, []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(strings.Repeat("b", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	open := openHeadFile
	t.Cleanup(func() { openHeadFile = open })
	openHeadFile = func(path string) (*os.File, error) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, path); err != nil {
			t.Skip("this system makes no symbolic link")
		}
		return open(path)
	}
	if ref, commit, ok := headFile(gitDir); ok {
		t.Errorf("read %q %q through the link", ref, commit)
	}
}

// WO-95@v7: a branch name is stated as git stores it, also one that ends in a no-break space
func TestABranchNameIsNotTrimmed(t *testing.T) {
	name := "topic\u00a0"
	for label, options := range map[string][]string{"files": nil, "reftable": {"--ref-format=reftable"}} {
		t.Run(label, func(t *testing.T) {
			repo := t.TempDir()
			gitIn(t, repo, append([]string{"init", "-q", "-b", name}, options...)...)
			gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "--allow-empty", "-m", "a")
			facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
			if err != nil || facts.Branch != name {
				t.Errorf("want %q: %v, %q", name, err, facts.Branch)
			}
		})
	}
}

// WO-95@v8: a linked worktree whose name ends in a no-break space is not answered with its neighbour's facts
func TestAWorktreeNameIsNotTrimmed(t *testing.T) {
	repo, base := t.TempDir(), t.TempDir()
	run := func(dir string, args ...string) {
		gitIn(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	run(repo, "commit", "-q", "--allow-empty", "-m", "a")
	run(repo, "worktree", "add", "-q", "-b", "plain", filepath.Join(base, "topic"))
	other := filepath.Join(base, "topic\u00a0")
	run(repo, "worktree", "add", "-q", "-b", "spaced", other)
	run(other, "commit", "-q", "--allow-empty", "-m", "b")
	// asked from a folder inside it: spaces at the end of the path itself are cut, as in 0.3.6
	inside := filepath.Join(other, "sub")
	if err := os.Mkdir(inside, 0o700); err != nil {
		t.Fatal(err)
	}
	facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: inside})
	if err != nil || facts.Branch != "spaced" {
		t.Errorf("want spaced: %v, stated %q", err, facts.Branch)
	}
}
