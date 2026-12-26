package docs

import (
	"os"
	"strings"
	"testing"
)

// WO-495@v1: the SSH guide says who can reach the forwarded port, next to the command that opens it
func TestTheSSHGuideSaysWhoCanReachThePort(t *testing.T) {
	data, err := os.ReadFile("guides/remote-ask-over-ssh.md")
	if err != nil {
		t.Fatal(err)
	}
	_, tunnel, _ := strings.Cut(string(data), "\n## 2. The tunnel")
	section, _, _ := strings.Cut(tunnel, "\n## ")
	if !strings.Contains(section, "ssh -N -R") {
		t.Fatal("control: the tunnel section no longer holds the ssh command")
	}
	flat := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(section, "**", "")), " "))
	for _, statement := range []string{
		"anyone with an account on the remote machine", "can reach this port", "without login", "nobody else uses",
	} {
		if !strings.Contains(flat, statement) {
			t.Errorf("next to the command the guide does not say %q", statement)
		}
	}
	all := strings.ToLower(strings.Join(strings.Fields(string(data)), " "))
	if strings.Contains(all, "only path in") {
		t.Error("the guide still says the tunnel is the only path in")
	}
}
