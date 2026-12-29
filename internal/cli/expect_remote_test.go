package cli

import (
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// WO-123: an expected remote that cannot be read is refused before anything is sent
func TestAnUnreadableExpectedRemoteIsRefused(t *testing.T) {
	for _, expected := range []string{"https://git.example.invalid/repo?copy", unreadableRemote} {
		command := newAskCommand()
		command.SetArgs([]string{"--server", "http://127.0.0.1:1", "--insecure", "--session-id", "s", "--from", "c",
			"--to", "a", "--type", "repo_status", "--repo", t.TempDir(), "--expect-remote", expected,
			"--known-answerers-file", t.TempDir() + "/known"})
		command.SetIn(strings.NewReader("state?"))
		command.SetOut(&strings.Builder{})
		command.SetErr(&strings.Builder{})
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--expect-remote") {
			t.Errorf("%s: %v", expected, err)
		}
	}
}

// WO-123: an expected remote given as nothing, or of which nothing is left to compare, matches nothing
func TestAnExpectedRemoteOfNothingNeverMatches(t *testing.T) {
	command := newAskCommand()
	command.SetArgs([]string{"--server", "http://127.0.0.1:1", "--insecure", "--session-id", "s", "--from", "c",
		"--to", "a", "--type", "repo_status", "--repo", t.TempDir(), "--expect-remote", "",
		"--known-answerers-file", t.TempDir() + "/known"})
	command.SetIn(strings.NewReader("state?"))
	command.SetOut(&strings.Builder{})
	command.SetErr(&strings.Builder{})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--expect-remote") {
		t.Errorf("given and empty: %v", err)
	}
	for _, pair := range [][2]string{{"https://", ".git"}, {"/", ".git"}, {".git", ".git/"}} {
		if check, err := verifyRepoStatusRemote(t.TempDir(), pair[0], pair[1]); check == askRemoteCheckMatch {
			t.Errorf("%q and %q: %s, %v", pair[0], pair[1], check, err)
		}
	}
}

// WO-519@v1: a name to check given as nothing is refused, not left unchecked
func TestAnExpectedParticipantOfNothingIsRefused(t *testing.T) {
	for _, command := range []*cobra.Command{newInboxCommand(), newListenCommand()} {
		command.SetArgs([]string{"--server", "http://127.0.0.1:1", "--insecure", "--session-id", "s", "--expect-participant", ""})
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--expect-participant") {
			t.Errorf("%s: %v", command.Name(), err)
		}
	}
}

// WO-519@v1: every name flag given as nothing is refused
func TestANameFlagOfNothingIsRefused(t *testing.T) {
	for flag, commands := range map[string][]*cobra.Command{"participant": {newInboxCommand(), newListenCommand()}} {
		for _, command := range commands {
			command.SetArgs([]string{"--server", "http://127.0.0.1:1", "--insecure", "--session-id", "s", "--" + flag, ""})
			command.SetOut(io.Discard)
			command.SetErr(io.Discard)
			if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--"+flag+" was given") {
				t.Errorf("%s --%s: %v", command.Name(), flag, err)
			}
		}
	}
}
