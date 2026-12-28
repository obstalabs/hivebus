//go:build unix

package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// WO-488@v3: a link in place of the bytes is refused even when what it points to is exactly what was asked for, so only
// the refusal of links stands between the two
func TestServeFollowsNoLinkToMatchingBytes(t *testing.T) {
	t.Chdir(t.TempDir())
	const body = "the report"
	folder := filepath.Join(".hivebus", "artifacts")
	digest := putArtifact(t, folder, body)
	data := filepath.Join(folder, digest[:2], digest, "data")
	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(outside, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	get, _ := serveHere(t, false)
	if status, reply := get(digest); status != http.StatusOK {
		t.Fatalf("control: status %d: %s", status, reply)
	}
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, data); err != nil {
		t.Skipf("no links here: %v", err)
	}
	if status, _ := get(digest); status == http.StatusOK {
		t.Error("served through a link")
	}
}
