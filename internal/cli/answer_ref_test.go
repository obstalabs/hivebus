package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WO-95@v4: main at A; topic at B; a checkout goes there and back while it is read. A branch is never signed with a
// commit it did not have.
func TestABranchIsSignedWithItsOwnCommit(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	facts, err := gitRepoStatusResolver{runGit: func(_ context.Context, repoPath string, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "rev-parse HEAD", "rev-parse --verify HEAD^{commit}", "rev-parse --verify refs/heads/main^{commit}":
			return a, nil
		case "rev-parse --verify refs/heads/topic^{commit}":
			return b, nil
		case "branch --show-current":
			return "topic", nil
		case "symbolic-ref -q HEAD":
			return "refs/heads/topic", nil
		case "worktree list --porcelain": // nothing to read: the older way is taken
			return "", nil
		case "config --get remote.origin.url":
			return "host:org/repo", nil
		case "rev-parse --absolute-git-dir":
			return filepath.Join(repoPath, ".git"), nil
		case "rev-parse --is-inside-work-tree":
			return "true", nil
		case "rev-parse --git-common-dir":
			return ".git", nil
		}
		if len(args) == 3 && args[1] == "--short" {
			return args[2][:7], nil
		}
		return "", errors.New("unexpected " + strings.Join(args, " "))
	}}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if facts.Branch != "topic" || facts.HeadFull != b || facts.HeadShort != b[:7] {
		t.Errorf("signed %s at %s (%s)", facts.Branch, facts.HeadFull[:7], facts.HeadShort)
	}
}

// WO-95@v4: a detached commit has no branch; a repository without a commit is refused
func TestADetachedAndAnUnbornHead(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	if _, err := (gitRepoStatusResolver{}).ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo}); err == nil {
		t.Error("a repository without a commit was described")
	}
	gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "--allow-empty", "-m", "one")
	for _, want := range []string{"main", "HEAD"} {
		facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
		if err != nil || facts.Branch != want || !strings.HasPrefix(facts.HeadFull, facts.HeadShort) || facts.HeadShort == "" {
			t.Errorf("want %s: %v, %+v", want, err, facts)
		}
		gitIn(t, repo, "checkout", "-q", "--detach")
	}
}

// WO-478@v2: a configured origin of which nothing can be kept is unreadable, not absent
func TestAConfiguredOriginIsNeverSignedAsAbsent(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "--allow-empty", "-m", "one")
	for _, origin := range []string{"ext::sh -c command %S", "https://", "  ", ""} {
		gitIn(t, repo, "config", "remote.origin.url", origin)
		facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
		want := unreadableRemote
		if origin == "" { // only a setting that is missing or empty is no origin
			want = ""
		}
		if err != nil || (facts.Remote == "") != (want == "") || strings.Contains(facts.Remote, "command") {
			t.Errorf("%q: %v, signed %q", origin, err, facts.Remote)
		}
	}
}

// WO-95@v4: a path the system would refuse is refused; no part of it is dropped to make another path of it
func TestABrokenPathNamesNoOtherCheckout(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("Windows removes \"..\" by the text of the path itself")
	}
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "launch", "project"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "removed", "worktree"), filepath.Join(base, "launch", "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "launch", "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{"link/../project", "file/../project", "missing/../project", "link", "missing"} {
		path := base + "/launch/" + broken
		if got, err := canonicalRepoPath(path); err == nil {
			t.Errorf("--repo %s: read %s", broken, got)
		}
	}
	// WO-95@v7: "file/." needs the file to be a folder; nothing of it may be dropped
	for _, broken := range []string{"link/../artifacts", "file/../artifacts", "missing/../artifacts", "project/../file/."} {
		if got, err := physicalPath(base + "/launch/" + broken); err == nil {
			t.Errorf("--artifacts-dir %s: used %s", broken, got)
		}
	}
}

// WO-95@v4: a reply that holds more than a refusal is judged as a status
func TestARefusalHoldsNothingButARefusal(t *testing.T) {
	refusal := `"unsupported_query_class":"repo_status_unavailable","question_type":"repo_status","read_only":true`
	if !isRefusalPayload([]byte(`{` + refusal + `}`)) {
		t.Error("a refusal is not taken for one")
	}
	for _, added := range []string{`"branch":"main"`, `"Branch":"main"`, `"head":{"full":"a"}`, `"remote":"host:org/repo"`} {
		if isRefusalPayload([]byte(`{` + refusal + `,` + added + `}`)) {
			t.Errorf("taken for a refusal with %s", added)
		}
	}
}
