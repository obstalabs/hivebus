package model

import (
	"strings"
	"testing"
)

// WO-516@v1: every form of name that released clients and NeuroRouter create passes; nothing a shell or a command line
// would read as more than a name does.
func TestValidName(t *testing.T) {
	released := []string{
		// hivebus v0.3.4 and v0.3.6: defaults, generated session IDs and the names in their guides
		"hivebus/asker", "user", "local", "answer-AbC_d-9xY0", "workledger/agent", "worker/remote",
		"architect/session", "architect/operator", "me/agent", "workledger/wl-repo", "wl-1", "remote-1",
		"operator-asker-1", "asker-1", "b1", "a1",
		// NeuroRouter: agent, session, participant and channel IDs
		"claude-code/hivebus", "architect/hivebus", "operator/hivebus", "nr-launch-0f3a2c-000001",
		"architect-20060102T150405.000000000Z", "operator-20060102T150405.000000000Z",
		"nr-session-0123456789abcdef", "selftest-session-1", "nr-participant-0123456789abcdef", "hivebus.asks",
		"hivebus.boardroom", "hivebus.directives", "hivebus.direct.YQ-_.Yg",
		// what the rule allows besides
		"agent/reviewer-3f9a", "a:b@c.example", "7", strings.Repeat("a", 300),
	}
	for _, name := range released {
		if !ValidName(name) {
			t.Errorf("%q refused", name)
		}
	}

	for _, name := range []string{
		"", " ", "a b", " a", "a ", "-a", "--server", ".a", "/a", "_a", "@a", ":a",
		"a'b", `a"b`, "a$b", "a(b)", "a`b`", "a;b", "a|b", "a&b", "a<b", "a>b", `a\b`, "a*b", "a?b", "a[b]",
		"a{b}", "a#b", "a~b", "a=b", "a!b", "a%b", "a^b", "a+b", "a,b", "a\nb", "a\tb", "é", "a\x00b",
	} {
		if ValidName(name) {
			t.Errorf("%q accepted", name)
		}
	}
}
