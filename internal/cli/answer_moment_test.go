package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-95@v3: a repository whose checked out commit changes while it is read
func movingGit(onBranchFrom int) func(context.Context, string, ...string) (string, error) {
	commits := []string{strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40),
		strings.Repeat("d", 40)}
	var asked int
	return func(_ context.Context, repoPath string, args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "symbolic-ref -q HEAD": // detached until the question numbered onBranchFrom; 0 is never on a branch
			asked++
			if onBranchFrom > 0 && asked >= onBranchFrom {
				return "refs/heads/topic", nil
			}
			return "", exitOne()
		case "worktree list --porcelain": // nothing to read: the older way is taken
			return "", nil
		case "rev-parse --verify HEAD^{commit}":
			return commits[0], nil
		case "rev-parse --verify refs/heads/topic^{commit}":
			return commits[3], nil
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
	}
}

// WO-95: the error git ends with when there is nothing to report
func exitOne() error {
	return exec.Command("git", "config", "--file", os.DevNull, "--get", "no.such").Run()
}

// WO-95@v4: a detached HEAD that gains a branch meanwhile is read again, and after twice not at all
func TestAStatusOfAMovingHeadIsOfOneMoment(t *testing.T) {
	facts, err := gitRepoStatusResolver{runGit: movingGit(2)}.ResolveRepoStatus(context.Background(),
		repoStatusRequest{RepoPath: t.TempDir()})
	if err != nil || facts.Branch != "topic" || !strings.HasPrefix(facts.HeadFull, facts.HeadShort) {
		t.Errorf("one change: %v, %s %s %s", err, facts.HeadFull, facts.HeadShort, facts.Branch)
	}
	if facts, err := (gitRepoStatusResolver{runGit: func() func(context.Context, string, ...string) (string, error) {
		var asked int
		inner := movingGit(0)
		return func(ctx context.Context, repoPath string, args ...string) (string, error) {
			if args[0] == "symbolic-ref" {
				if asked++; asked%2 == 0 {
					return "refs/heads/topic", nil
				}
				return "", exitOne()
			}
			if args[len(args)-1] == "HEAD^{commit}" {
				return strings.Repeat("a", 40), nil
			}
			return inner(ctx, repoPath, args...)
		}
	}()}).ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: t.TempDir()}); !errors.Is(err, errRepositoryChanged) {
		t.Errorf("always changing: %v, answered %s on %s", err, facts.HeadShort, facts.Branch)
	}
}

// WO-95@v3: only a missing setting means there is no origin; a read that failed is no answer
func TestAnOriginThatCannotBeReadIsRefused(t *testing.T) {
	moving := movingGit(0)
	resolver := gitRepoStatusResolver{runGit: func(ctx context.Context, repoPath string, args ...string) (string, error) {
		if args[0] == "config" {
			return "", errTooMuchOutput
		}
		return moving(ctx, repoPath, args...)
	}}
	facts, err := resolver.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: t.TempDir()})
	if !errors.Is(err, errTooMuchOutput) {
		t.Errorf("err %v, remote %q", err, facts.Remote)
	}
}

// WO-95@v3: "link/.." is the folder above what the link points to, as the system reads it
func TestARepositoryPathIsResolvedBeforeItIsCleaned(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("Windows removes \"..\" by the text of the path itself")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"launch/project", "team/sub", "team/project"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "team", "sub"), filepath.Join(base, "launch", "link")); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "team", "project")
	for _, path := range []string{base + "/launch/link/../project", "link/../project"} {
		t.Chdir(filepath.Join(base, "launch"))
		if got, err := canonicalRepoPath(path); err != nil || got != want {
			t.Errorf("%s: %s, %v; want %s", path, got, err, want)
		}
	}
	// the artifact folder, also before it exists
	if got, err := physicalPath("link/../artifacts"); err != nil || got != filepath.Join(base, "team", "artifacts") {
		t.Errorf("artifacts: %s, %v", got, err)
	}
	if got, err := physicalPath("plain/artifacts"); err != nil || got != "plain/artifacts" {
		t.Errorf("a path without \"..\" changed: %s", got)
	}
}

// WO-95@v3: the answerer signs a refusal, and the asker shows it with its reason
func TestAskShowsASignedRefusalOfAStatusQuery(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := answerRunner{resolver: longFacts{}, privateKey: private, publicKey: public, logs: io.Discard,
		now: time.Now, random: rand.Reader, options: answerOptions{agentID: "a", answerTTL: time.Minute}}
	payload, err := json.Marshal(askQueryPayload{Question: "state?", QuestionType: "repo_status", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	query := model.Envelope{MessageID: "q", ThreadID: "t", From: "c", To: []string{"a"}, Type: model.MessageTypeQuery,
		Trace: model.Trace{CorrelationID: "c"}, Payload: payload}
	answer, refused, err := runner.buildAnswer(context.Background(), query, askQueryPayload{QuestionType: "repo_status"})
	if err != nil || !refused {
		t.Fatalf("refused %v, err %v", refused, err)
	}
	checked, err := validateLiveAskAnswerForRepo(query, answer, public, time.Now(), t.TempDir(), "")
	if err != nil || checked.BindingLevel != "" || checked.RemoteCheck != "" {
		t.Errorf("err %v, verification %+v", err, checked)
	}
}

// WO-95@v2: a refusal of a very long question type still fits an answer
func TestARefusalOfALongQuestionTypeIsBounded(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	runner := answerRunner{privateKey: private, publicKey: public, logs: io.Discard, now: time.Now,
		random: rand.Reader, options: answerOptions{agentID: "a", answerTTL: time.Minute}}
	query := model.Envelope{MessageID: "q", ThreadID: "t", From: "c", To: []string{"a"}, Type: model.MessageTypeQuery,
		Trace: model.Trace{CorrelationID: "c"}}
	long := strings.Repeat("<é", 3000)
	answer, refused, err := runner.buildAnswer(context.Background(), query, askQueryPayload{QuestionType: long})
	if err != nil || !refused || len(answer.Payload) > answerMaxPayloadBytes {
		t.Fatalf("refused %v, %d bytes, err %v", refused, len(answer.Payload), err)
	}
}
