package model

import (
	"strings"
	"testing"
)

// WO-483@v1: an ID every client can put into a request and get back unchanged.
func TestValidMessageID(t *testing.T) {
	good := []string{
		"a",
		"query-AbC_012-xyz",
		"answer-AbC_012",
		"msg_dispatch_1766800000000000000_000001",
		"hbm-sess-9f1c-claude-hivebus-20261227T010203.000000001",
		"a.b:c_d-e",
		"...",
		".hidden",
		strings.Repeat("a", 200),
	}
	for _, id := range good {
		if !ValidMessageID(id) {
			t.Errorf("ValidMessageID(%q) = false, want true", id)
		}
	}

	bad := []string{
		"", ".", "..",
		" a", "a ", "a b", "a\tb", "a\nb",
		"a/b", "a%b", "a?b", "a#b", "a\\b", "a;b", "a,b", "a@b", "a+b", `a"b`,
		"é", "a\x00b", "a\x1bb",
		strings.Repeat("a", 201),
	}
	for _, id := range bad {
		if ValidMessageID(id) {
			t.Errorf("ValidMessageID(%q) = true, want false", id)
		}
	}
}
