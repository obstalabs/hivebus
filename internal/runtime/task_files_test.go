package runtime

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
)

// WO-423@v3: a worker adds and reads files of the task it holds, plus the operator's.
func TestTaskFiles(t *testing.T) {
	const a, b, c = "w/a", "w/b", "w/c"
	thread, other := sampleThread(), sampleThread()
	other.ThreadID = "thr_other"
	digest := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return hex.EncodeToString(sum[:])
	}
	evidence := func(id, body string) model.Artifact {
		return model.Artifact{ArtifactID: id, Name: id, Kind: "log", URI: artifactstore.URIForDigest(digest(body)),
			SHA256: digest(body), SizeBytes: int64(len(body)), ContentType: "text/plain"}
	}
	thread.Evidence = []model.Artifact{evidence("at-creation", "attached at creation")}

	st, path := openTestStoreWithPath(t)
	root := filepath.Join(t.TempDir(), "files")
	files, err := artifactstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"attached at creation", "named by the task", "from before"} {
		if _, err := files.Put(t.Context(), artifactstore.PutInput{Body: []byte(body)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, th := range []model.Thread{thread, other} {
		if _, err := st.AppendThread(t.Context(), th); err != nil {
			t.Fatal(err)
		}
	}
	task := func(id, to string, names ...string) {
		t.Helper()
		if err := st.AppendEnvelope(t.Context(), model.Envelope{
			MessageID: id, ThreadID: thread.ThreadID, From: "collector", To: []string{to},
			Type: model.MessageTypeTaskRequest, Payload: json.RawMessage(`{"issue":"x"}`), ArtifactIDs: names,
			SentAt: time.Now().UTC(), IdempotencyKey: "idem-" + id, Trace: model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-" + id},
		}); err != nil {
			t.Fatal(err)
		}
	}
	var entries []TokenEntry
	for id, role := range map[string]Role{a: RoleWorker, b: RoleWorker, c: RoleWorker, "op": RoleOperator} {
		entry := TokenEntry{ID: id, Role: role}
		entry.KeyHash = HashToken("as " + id)
		entries = append(entries, entry)
	}
	handler := NewHandler(st, files, testKeys(t, entries...))
	do := func(method, url, as string, body []byte) (int, string) {
		t.Helper()
		request := httptest.NewRequest(method, url, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer as "+as)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}
	put := func(as, threadID, id, body string) (int, string) {
		data := marshalJSON(t, putArtifactRequest{
			ArtifactID: id, Name: id, Kind: "log", BodyBase64: base64.StdEncoding.EncodeToString([]byte(body)),
		})
		return do(http.MethodPost, "/v0/threads/"+threadID+"/artifacts", as, data)
	}
	added := func(as, id, body string) {
		t.Helper()
		if code, reply := put(as, thread.ThreadID, id, body); code != http.StatusCreated {
			t.Fatalf("%s adds %s = %d %s", as, id, code, reply)
		}
	}
	reads := func(as, body string, want bool) {
		t.Helper()
		code, reply := do(http.MethodGet, "/v0/artifacts/"+digest(body), as, nil)
		if want && code != http.StatusOK {
			t.Errorf("%s reads %q = %d %s", as, body, code, reply)
		}
		unknownCode, unknown := do(http.MethodGet, "/v0/artifacts/"+digest("nothing"), as, nil)
		if !want && (code != http.StatusNotFound || code != unknownCode || reply != unknown) {
			t.Errorf("%s reads %q = %d %s, want as unknown", as, body, code, reply)
		}
	}
	claim := func(as, taskID string) {
		t.Helper()
		accepted := model.Envelope{
			MessageID: "accept-" + as[2:] + taskID, ThreadID: thread.ThreadID, From: as, To: []string{"collector"},
			Type: model.MessageTypeTaskAccepted, Payload: json.RawMessage(`{}`), ReplyTo: taskID,
			SentAt: time.Now().UTC(), IdempotencyKey: "idem-accept-" + as[2:] + taskID,
			Trace:    model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-accept-" + as[2:] + taskID},
		}
		data := marshalJSON(t, map[string]any{"worker_id": as, "task_message_id": taskID, "accepted_envelope": accepted})
		if code, reply := do(http.MethodPost, "/v0/workers/claim", as, data); code != http.StatusAccepted {
			t.Fatalf("claim = %d %s", code, reply)
		}
	}
	execute := func(query string, args ...any) {
		t.Helper()
		db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	blobs := func() int {
		t.Helper()
		n := 0
		if err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// with no lease there is one answer, given before the thread or the body is looked at
	before := blobs()
	unknownCode, unknown := put(a, "thr_none", "x", "no lease")
	for name, got := range map[string]func() (int, string){
		"a known thread": func() (int, string) { return put(a, thread.ThreadID, "x", "no lease") },
		"an unread body": func() (int, string) {
			return do(http.MethodPost, "/v0/threads/"+thread.ThreadID+"/artifacts", a, []byte("{"))
		},
		"a broken thread": func() (int, string) { return put(a, "thr_broken", "x", "no lease") },
	} {
		if name == "a broken thread" {
			execute(`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
				"thr_broken", "thread.created", "2026-01-01T00:00:00Z", []byte("not json"))
		}
		if code, reply := got(); code != http.StatusNotFound || code != unknownCode || reply != unknown {
			t.Errorf("%s = %d %s, want as unknown: %d %s", name, code, reply, unknownCode, unknown)
		}
	}
	if blobs() != before {
		t.Errorf("a refused upload wrote a file")
	}

	task("task-a", a, "named")
	task("task-b", b)
	claim(a, "task-a")
	claim(b, "task-b")
	added("op", "named", "named by the task")
	added("op", "from-operator", "from the operator")
	added(a, "from-a", "found by a")
	added(b, "from-b", "found by b")

	reads(a, "found by a", true)
	reads(a, "from the operator", true)
	reads(a, "attached at creation", true)
	reads(a, "found by b", false)
	reads(b, "found by b", true)
	reads(b, "found by a", false)
	reads(c, "from the operator", false)
	reads(c, "attached at creation", false)
	if code, reply := put(a, other.ThreadID, "elsewhere", "elsewhere"); code != http.StatusNotFound {
		t.Errorf("another thread = %d %s", code, reply)
	}

	// a file recorded before uploads named a task or an uploader
	old := marshalJSON(t, evidence("old", "from before"))
	execute(`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		thread.ThreadID, "artifact.recorded", "2026-05-01T00:00:00Z", old)
	reads(a, "from before", false)
	reads("op", "from before", true)

	// the lease ends: the next holder of the task reads its files, the former one does not
	execute(`UPDATE worker_leases SET leased_until = ? WHERE worker_id = ?`, "2026-01-01T00:00:00Z", a)
	reads(a, "found by a", false)
	reads(a, "from the operator", false)
	if code, reply := put(a, thread.ThreadID, "late", "late"); code != http.StatusNotFound {
		t.Errorf("after the lease = %d %s", code, reply)
	}
	execute(`UPDATE worker_leases SET status = 'expired' WHERE worker_id = ?`, a)
	task("task-c", c)
	// to hand task-a to another worker, address it to them
	execute(`UPDATE thread_events SET payload_json = replace(payload_json, ?, ?) WHERE message_id = 'task-a'`,
		`"to":["w/a"]`, `"to":["w/c"]`)
	claim(c, "task-a")
	reads(c, "found by a", true)
	reads(c, "found by b", false)
}
