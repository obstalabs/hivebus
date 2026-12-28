package cli

import (
	"strings"
	"testing"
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
