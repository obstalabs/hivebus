//go:build unix

package runtime

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
)

// WO-423@v3: a read in flight when the lease ends returns nothing. The stored bytes are replaced by a named
// pipe, so the server waits inside the read, past its first check, until the test has ended the lease.
func TestTaskFileReadOutlastingTheLease(t *testing.T) {
	const worker = "w/a"
	bus := newFileBus(t, worker)
	bus.claim(worker, "task-1")
	if code, reply := bus.do(http.MethodPost, "/v0/threads/"+bus.thread+"/artifacts", worker,
		bytes.NewReader(bus.upload("own", "held bytes"))); code != http.StatusCreated {
		t.Fatalf("upload = %d %s", code, reply)
	}
	manifest, err := bus.files.Put(t.Context(), artifactstore.PutInput{Body: []byte("held bytes")})
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(bus.root, manifest.SHA256[:2], manifest.SHA256, "data")
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(data, 0o600); err != nil {
		t.Fatal(err)
	}

	done := make(chan int)
	go func() {
		code, _ := bus.do(http.MethodGet, "/v0/artifacts/"+manifest.SHA256, worker, nil)
		done <- code
	}()
	// opening for write returns once the server has opened the pipe to read it
	opened := make(chan *os.File, 1)
	go func() {
		pipe, err := os.OpenFile(data, os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
		}
		opened <- pipe
	}()
	var pipe *os.File
	select {
	case pipe = <-opened:
	case code := <-done:
		// let the writer above return before failing
		reader, err := os.OpenFile(data, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_ = (<-opened).Close()
			_ = reader.Close()
		}
		t.Fatalf("answered %d without reading the file", code)
	}
	bus.execute(`UPDATE worker_leases SET leased_until = ?`, "2026-01-01T00:00:00Z")
	if _, err := pipe.WriteString("held bytes"); err != nil {
		t.Error(err)
	}
	if err := pipe.Close(); err != nil {
		t.Error(err)
	}
	if code := <-done; code != http.StatusNotFound {
		t.Errorf("read across the end of the lease = %d, want as unknown", code)
	}
}
