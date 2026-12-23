package cli

import (
	"strings"
	"testing"
)

// WO-426: the person who hands answer an operator token is told what it admits
func TestAnswerHelpSaysWhatItsOperatorTokenAdmits(t *testing.T) {
	long := strings.Join(strings.Fields(newAnswerCommand().Long), " ")
	for _, want := range []string{"admitted to everything on the server", "trust with that token"} {
		if !strings.Contains(long, want) {
			t.Errorf("answer help does not say %q", want)
		}
	}
}
