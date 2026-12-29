package docs

import (
	"os"
	"strings"
	"testing"
)

// WO-491@v1: the agent guide, the README and the boardroom guide say what a message's sender is worth
func TestGuidesSaySendersAreUnverified(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	always := []string{"sender_verified", "not signed", "never permission", "who reads"}
	for name, guide := range map[string]struct {
		text string
		also []string
	}{
		"agent guide":     {Skill, []string{"print it raw"}},
		"README":          {read("../README.md"), nil},
		"boardroom guide": {read("guides/standalone-boardroom.md"), []string{"print it raw"}},
	} {
		flat := strings.ToLower(strings.Join(strings.Fields(guide.text), " "))
		for _, statement := range append(guide.also, always...) {
			if !strings.Contains(flat, statement) {
				t.Errorf("the %s does not say %q", name, statement)
			}
		}
	}
}
