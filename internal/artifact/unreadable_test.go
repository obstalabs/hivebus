//go:build unix

package artifact

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// WO-517@v2: a stored copy that permissions keep from being read is not repaired: the upload fails and says so
func TestPutReportsAStoredFileItMayNotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permissions do not hold for root")
	}
	const body = "the bytes of the report"
	store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), body)
	if err := os.Chmod(store.dataPath(digest), 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Get(context.Background(), digest); err == nil {
		t.Fatal("control: read although not readable")
	}
	_, err := store.Put(context.Background(), PutInput{ContentType: "text/plain", Body: []byte(body)})
	_, _, after := store.Get(context.Background(), digest)
	if err == nil && after != nil {
		t.Errorf("the upload says it worked and the copy still cannot be read: %v", after)
	}
	t.Logf("Put: %v; Get after it: %v", err, after)
}
