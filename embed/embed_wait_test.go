package embed_test

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

// WO-407@v2: a server that never answers cannot hold a test request past its deadline
func TestUnixClientGivesUpOnAStalledServer(t *testing.T) {
	socket := filepath.Join(shortSocketRoot(t), "stall.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	// Accepts into the backlog and never reads or writes.
	t.Cleanup(func() { _ = ln.Close() })

	done := make(chan error, 1)
	client := newUnixHTTPClient(t, socket)
	ctx := embedRequestContext(t)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/", nil)
		if err != nil {
			done <- err
			return
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("request to a stalled server succeeded")
		}
	case <-time.After(2 * embedRequestTimeout):
		t.Fatal("request is still waiting past its deadline")
	}
}
