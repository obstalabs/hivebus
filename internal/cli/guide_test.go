package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// WO-476: the binary prints the guide file, and the help names the command
func TestGuideCommandPrintsTheGuide(t *testing.T) {
	file, err := os.ReadFile("../../docs/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{"guide": string(file), "--help": "guide"} {
		root := NewRootCommand()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{args})
		if err := root.Execute(); err != nil {
			t.Fatalf("hivebus %s: %v", args, err)
		}
		if args == "guide" && out.String() != want {
			t.Errorf("hivebus guide printed %d bytes, want the %d bytes of docs/SKILL.md", out.Len(), len(want))
		}
		if args == "--help" && !strings.Contains(out.String(), "  "+want+" ") {
			t.Errorf("hivebus --help does not list the %s command:\n%s", want, out.String())
		}
	}
}
