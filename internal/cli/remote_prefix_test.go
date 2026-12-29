package cli

import (
	"strings"
	"testing"
	"time"
)

// WO-478@v2: a long run of helper prefixes is read in time that grows with its length, not with its square
func TestManyHelperPrefixesAreReadQuickly(t *testing.T) {
	address := strings.Repeat("a::", 400_000) + "host:org/repo"
	started := time.Now()
	if got := withoutUserPart(address); got != address {
		t.Errorf("%d bytes of %d came back", len(got), len(address))
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("took %s", took)
	}
}
