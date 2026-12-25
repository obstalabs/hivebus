package runtime

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-455@v2: long enough for every request to reach its write while the lock is held. Too short a wait could only let
// these tests pass on unrepaired code, never fail on repaired code.
const writersArriveAfter = 500 * time.Millisecond

// WO-455@v2: holds the database write lock, so that everything arriving meanwhile is waiting to write at once
func holdWriteLock(t *testing.T, path string) func() {
	t.Helper()

	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn() error = %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE error = %v", err)
	}

	release := sync.OnceFunc(func() {
		if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
			t.Errorf("COMMIT error = %v", err)
		}
		_ = conn.Close()
		_ = db.Close()
	})
	t.Cleanup(release)
	return release
}

// WO-455@v2: a handler over a database whose path the test knows
func newUploadHandler(t *testing.T) (http.Handler, *store.Store, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "hivebus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	artifacts, err := artifact.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatalf("artifact.Open() error = %v", err)
	}

	return NewHandler(st, artifacts, mustTestKeyStore(t)), st, path
}

// WO-455@v2: one request against the handler, safe to call from several goroutines
func serveAs(handler http.Handler, method string, target string, token string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// WO-455@v2: the body of one upload request
func uploadRequestBody(t *testing.T, artifactID string, content string) []byte {
	t.Helper()

	return marshalJSON(t, putArtifactRequest{
		ArtifactID: artifactID,
		Name:       "smoke.log",
		Kind:       "log",
		BodyBase64: base64.StdEncoding.EncodeToString([]byte(content)),
	})
}

// WO-455@v2: sends the uploads while the write lock is held, then lets them all write
func uploadAtOnce(t *testing.T, handler http.Handler, path string, threadID string, bodies [][]byte) []*httptest.ResponseRecorder {
	t.Helper()

	release := holdWriteLock(t, path)
	records := make([]*httptest.ResponseRecorder, len(bodies))
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			records[i] = serveAs(handler, http.MethodPost, "/v0/threads/"+threadID+"/artifacts", "worker-secret", bodies[i])
		}()
	}
	time.Sleep(writersArriveAfter)
	release()
	wg.Wait()
	return records
}

// WO-455@v2: the ids recorded on a thread, which fails the test when the thread cannot be read
func evidenceIDs(t *testing.T, st *store.Store, threadID string) map[string]int {
	t.Helper()

	snapshot, err := st.LoadThread(context.Background(), threadID)
	if err != nil {
		t.Fatalf("LoadThread(%s) error = %v", threadID, err)
	}
	ids := make(map[string]int)
	for _, recorded := range snapshot.Thread.Evidence {
		ids[recorded.ArtifactID]++
	}
	return ids
}

// WO-455@v2: uploads of one artifact id that arrive together: one is stored, the rest are refused as a later one is
func TestPutArtifactAtOnceStoresOneUploadPerID(t *testing.T) {
	cases := []struct {
		name    string
		content func(i int) string
	}{
		{name: "same content", content: func(int) string { return "smoke output" }},
		{name: "different content", content: func(i int) string { return fmt.Sprintf("smoke output %d", i) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, st, path := newUploadHandler(t)
			thread := sampleThread()
			mustCreateThreadWithAuth(t, handler, thread)

			bodies := make([][]byte, 8)
			for i := range bodies {
				bodies[i] = uploadRequestBody(t, "art_race", tc.content(i))
			}
			records := uploadAtOnce(t, handler, path, thread.ThreadID, bodies)

			winner := -1
			for i, rec := range records {
				switch {
				case rec.Code == http.StatusCreated && winner < 0:
					winner = i
				case rec.Code == http.StatusConflict && strings.Contains(rec.Body.String(), store.ErrDuplicateArtifactID.Error()):
				default:
					t.Errorf("upload %d status = %d, body = %s", i, rec.Code, rec.Body.String())
				}
			}
			if winner < 0 {
				t.Fatal("no upload was accepted")
			}
			if got := evidenceIDs(t, st, thread.ThreadID)["art_race"]; got != 1 {
				t.Fatalf("thread records art_race %d times", got)
			}

			var stored putArtifactResponse
			if err := json.Unmarshal(records[winner].Body.Bytes(), &stored); err != nil {
				t.Fatalf("Unmarshal(upload) error = %v", err)
			}
			got := serveAs(handler, http.MethodGet, "/v0/artifacts/"+stored.Manifest.SHA256, "operator-secret", nil)
			if got.Code != http.StatusOK {
				t.Fatalf("GET winner's file status = %d, body = %s", got.Code, got.Body.String())
			}
			var file getArtifactResponse
			if err := json.Unmarshal(got.Body.Bytes(), &file); err != nil {
				t.Fatalf("Unmarshal(file) error = %v", err)
			}
			if want := base64.StdEncoding.EncodeToString([]byte(tc.content(winner))); file.BodyBase64 != want {
				t.Fatalf("winner's file = %q, want %q", file.BodyBase64, want)
			}
		})
	}
}

// WO-455@v2: the refusal goes by the id alone, so different ids arriving together are all stored
func TestPutArtifactAtOnceStoresDifferentIDs(t *testing.T) {
	handler, st, path := newUploadHandler(t)
	thread := sampleThread()
	mustCreateThreadWithAuth(t, handler, thread)

	bodies := make([][]byte, 6)
	for i := range bodies {
		bodies[i] = uploadRequestBody(t, fmt.Sprintf("art_%d", i), "smoke output")
	}
	for i, rec := range uploadAtOnce(t, handler, path, thread.ThreadID, bodies) {
		if rec.Code != http.StatusCreated {
			t.Errorf("upload %d status = %d, body = %s", i, rec.Code, rec.Body.String())
		}
	}
	if got := evidenceIDs(t, st, thread.ThreadID); len(got) != len(bodies) {
		t.Fatalf("thread records %v", got)
	}
}

// WO-455@v2: an id that came with the thread, at creation or at intake, is refused to a later upload
func TestPutArtifactRefusesIDTheThreadArrivedWith(t *testing.T) {
	handler, st, _ := newUploadHandler(t)
	evidence := func(artifactID string) []model.Artifact {
		digest := strings.Repeat("0", 64)
		return []model.Artifact{{
			ArtifactID: artifactID, Name: "seed.log", Kind: "log", URI: "artifact://sha256/" + digest,
			SHA256: digest, SizeBytes: 1, ContentType: "text/plain",
		}}
	}

	created := sampleThread()
	created.Evidence = evidence("art_created")
	mustCreateThreadWithAuth(t, handler, created)

	taken := sampleThread()
	taken.ThreadID = "thr_intake"
	intake := serveAs(handler, http.MethodPost, "/v0/intake/nullbot", "operator-secret", marshalJSON(t, nullbotIntakeRequest{
		Thread:      taken,
		Artifacts:   evidence("art_intake"),
		InitialTask: sampleEnvelope(taken.ThreadID, "msg_intake", "idem_intake"),
	}))
	if intake.Code != http.StatusCreated {
		t.Fatalf("intake status = %d, body = %s", intake.Code, intake.Body.String())
	}

	for threadID, artifactID := range map[string]string{created.ThreadID: "art_created", taken.ThreadID: "art_intake"} {
		rec := serveAs(handler, http.MethodPost, "/v0/threads/"+threadID+"/artifacts", "worker-secret",
			uploadRequestBody(t, artifactID, "smoke output"))
		if rec.Code != http.StatusConflict {
			t.Errorf("upload of %s status = %d, body = %s", artifactID, rec.Code, rec.Body.String())
		}
		if got := evidenceIDs(t, st, threadID)[artifactID]; got != 1 {
			t.Errorf("thread %s records %s %d times", threadID, artifactID, got)
		}
	}
}
