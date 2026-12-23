package runtime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// WO-407@v2: a stored record that cannot be decoded reaches a watcher as a fixed code, never as its own text
func TestWatchThreadErrorNeverCarriesStoredText(t *testing.T) {
	const marker = "stored-record-marker"

	for name, when := range map[string]int{"before the stream opens": http.StatusInternalServerError, "after it opens": http.StatusOK} {
		t.Run(name, func(t *testing.T) {
			st, dbPath := openTestStoreWithPath(t)
			thread := sampleThread()
			mustSeedThread(t, st, thread)
			insert := func() {
				execWatchTestSQL(
					t,
					dbPath,
					`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
					thread.ThreadID,
					marker,
					time.Date(2026, 4, 15, 7, 5, 0, 0, time.UTC).Format(time.RFC3339Nano),
					`{}`,
				)
			}
			if when != http.StatusOK {
				insert()
			}

			srv := httptest.NewServer(NewHandler(st, openTestArtifactStore(t), nil))
			defer srv.Close()
			client := srv.Client()
			client.Timeout = 5 * time.Second
			resp, err := client.Get(srv.URL + "/v0/threads/" + thread.ThreadID + "/watch")
			if err != nil {
				t.Fatalf("GET watch error = %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != when {
				t.Fatalf("watch status = %d, want %d", resp.StatusCode, when)
			}
			if when == http.StatusOK {
				insert()
			}

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			if strings.Contains(string(body), marker) || !strings.Contains(string(body), watchErrorCode) {
				t.Fatalf("watch body = %s, want only the code %q", body, watchErrorCode)
			}
		})
	}
}
