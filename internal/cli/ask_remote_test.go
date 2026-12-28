package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-489@v1: `ask` compares the remote as it is written, which is what `answer` reports, and prints no user part of
// any remote address.

// WO-489@v1: A rewrite rule changes what git would connect to, not what is written; `answer` reports what is written.
func TestAskReadsTheRemoteAsAnswerDoes(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "gitconfig")
	rule := "[url \"https://someone:" + remoteSecret + "@example.invalid/\"]\n\tinsteadOf = gh:\n"
	if err := os.WriteFile(config, []byte(rule), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTestCommand(t, repo, "init", "-q")
	runGitTestCommand(t, repo, "remote", "add", "origin", "gh:org/repo.git")
	// set after the helper above, which points the global settings at nothing
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	origin, err := addressedRepoOrigin(context.Background(), repo)
	if err != nil || origin != "gh:org/repo.git" {
		t.Errorf("origin = %q, %v; want it as written", origin, err)
	}
	check, err := verifyRepoStatusRemote(repo, "", "gh:org/repo.git")
	if err != nil || check != askRemoteCheckMatch {
		t.Errorf("an honest answer: %q, %v", check, err)
	}
	// control: another repository is still refused, and quoted without any user part
	_, err = verifyRepoStatusRemote(repo, "", "https://other:"+remoteSecret+"@example.invalid/org/other")
	if err == nil || strings.Contains(err.Error(), remoteSecret) {
		t.Errorf("another repository: %v", err)
	}
}

// WO-489@v1: what ask prints for an answer with this payload
func printedExchange(t *testing.T, payload string) string {
	t.Helper()
	var out bytes.Buffer
	exchange := askExchange{ResponseStatus: "answered", Answer: model.Envelope{MessageID: "a", Payload: json.RawMessage(payload)}}
	if err := writeAskJSON(&out, exchange); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// WO-489@v1: An answerer of an earlier version reports the address as configured; `ask` prints it without the user part.
func TestAskPrintsNoUserPartOfTheAnswersRemote(t *testing.T) {
	for _, key := range []string{"remote", "Remote"} {
		printed := printedExchange(t, `{"`+key+`":"https://someone:`+remoteSecret+
			`@example.invalid/org/repo.git","git_dir_ino":18446744073709551615,"branch":"main"}`)
		if strings.Contains(printed, remoteSecret) {
			t.Errorf("%s: printed the secret:\n%s", key, printed)
		}
		for _, want := range []string{
			`"https://example.invalid/org/repo.git"`, `18446744073709551615`, `"main"`, `"answer_redacted": true`,
		} {
			if !strings.Contains(printed, want) {
				t.Errorf("%s: output lacks %s:\n%s", key, want, printed)
			}
		}
	}
}

// WO-489@v1: Nothing else about the output changes.
func TestAskPrintsOtherAnswersAsTheyAre(t *testing.T) {
	for _, payload := range []string{
		`{"remote":"https://example.invalid/org/repo.git","branch":"main"}`,
		`{"remote":"git-host:org/repo","branch":"main"}`,
		`{"remote":""}`,
		`{"answer":"yes","answered_by":"someone@example.invalid"}`,
		`["remote"]`,
		`null`,
	} {
		var want bytes.Buffer
		encoder := json.NewEncoder(&want)
		encoder.SetIndent("", "  ")
		exchange := askExchange{ResponseStatus: "answered", Answer: model.Envelope{MessageID: "a", Payload: json.RawMessage(payload)}}
		if err := encoder.Encode(exchange); err != nil {
			t.Fatal(err)
		}
		if got := printedExchange(t, payload); got != want.String() {
			t.Errorf("%s: output changed:\n%s", payload, got)
		}
	}
}
