//go:build unix

package artifact

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// WO-488@v1: a pipe in place of a file holds nothing up.
func TestStoreReadsNoPipe(t *testing.T) {
	store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "a pipe")
	if err := os.Remove(store.dataPath(digest)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(store.dataPath(digest), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		refused(t, "a pipe as the body", store, digest)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the read waits on the pipe")
	}
}
