package runtime

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-423@v3: a server with one thread, a token per ID and a way to change the database under it.
type fileBus struct {
	t       *testing.T
	handler http.Handler
	store   *store.Store
	files   *artifactstore.Store
	root    string
	db      *sql.DB
	thread  string
}

// WO-423@v3: opens the bus with the named workers and an operator.
func newFileBus(t *testing.T, workers ...string) *fileBus {
	t.Helper()
	st, path := openTestStoreWithPath(t)
	root := filepath.Join(t.TempDir(), "files")
	files, err := artifactstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatal(err)
	}
	var entries []TokenEntry
	for _, id := range append([]string{"op"}, workers...) {
		entry := TokenEntry{ID: id, Role: RoleWorker}
		if id == "op" {
			entry.Role = RoleOperator
		}
		entry.KeyHash = HashToken("as " + id)
		entries = append(entries, entry)
	}
	return &fileBus{t: t, store: st, handler: NewHandler(st, files, testKeys(t, entries...)), files: files, root: root, db: db,
		thread: thread.ThreadID}
}

// WO-423@v3: a request as one ID; the body may be a reader that does something while it is read.
func (b *fileBus) do(method, url, as string, body io.Reader) (int, string) {
	request := httptest.NewRequest(method, url, body)
	request.Header.Set("Authorization", "Bearer as "+as)
	recorder := httptest.NewRecorder()
	b.handler.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.String()
}

// WO-423@v3: a task for one worker, naming files.
func (b *fileBus) claim(worker, task string, names ...string) {
	b.t.Helper()
	envelope := func(id, from, to string, kind model.MessageType) model.Envelope {
		return model.Envelope{
			MessageID: id, ThreadID: b.thread, From: from, To: []string{to}, Type: kind,
			Payload: json.RawMessage(`{}`), SentAt: time.Now().UTC(), IdempotencyKey: "idem-" + id,
			Trace: model.Trace{CorrelationID: "c"}, Security: model.Security{Scheme: "ed25519", Nonce: "n-" + id},
		}
	}
	request := envelope(task, "collector", worker, model.MessageTypeTaskRequest)
	request.ArtifactIDs = names
	if code, reply := b.do(http.MethodPost, "/v0/threads/"+b.thread+"/messages", "op",
		bytes.NewReader(marshalJSON(b.t, request))); code != http.StatusAccepted {
		b.t.Fatalf("task = %d %s", code, reply)
	}
	accepted := envelope("accept-"+task, worker, "collector", model.MessageTypeTaskAccepted)
	accepted.ReplyTo = task
	if code, reply := b.do(http.MethodPost, "/v0/workers/claim", worker, bytes.NewReader(marshalJSON(b.t,
		map[string]any{"worker_id": worker, "task_message_id": task, "accepted_envelope": accepted},
	))); code != http.StatusAccepted {
		b.t.Fatalf("claim = %d %s", code, reply)
	}
}

// WO-423@v3: the upload request for a body.
func (b *fileBus) upload(id, body string) []byte {
	return marshalJSON(b.t, putArtifactRequest{
		ArtifactID: id, Name: id, Kind: "log", BodyBase64: base64.StdEncoding.EncodeToString([]byte(body)),
	})
}

// WO-423@v3: whether an ID may read some bytes.
func (b *fileBus) read(as, body string) int {
	manifest, err := b.files.Put(b.t.Context(), artifactstore.PutInput{Body: []byte(body)})
	if err != nil {
		b.t.Fatal(err)
	}
	code, _ := b.do(http.MethodGet, "/v0/artifacts/"+manifest.SHA256, as, nil)
	return code
}

// WO-423@v3: changes the database behind the server.
func (b *fileBus) execute(query string, args ...any) {
	if _, err := b.db.ExecContext(b.t.Context(), query, args...); err != nil {
		b.t.Error(err)
	}
}

// WO-423@v3: a body that changes something when the server first reads it.
type whileRead struct {
	io.Reader
	then func()
	once sync.Once
}

// WO-423@v3: runs the change, then reads on.
func (w *whileRead) Read(p []byte) (int, error) {
	w.once.Do(w.then)
	return w.Reader.Read(p)
}

// WO-423@v3: the lease that let an upload in is the one it is recorded under.
func TestTaskFilesAtTheBoundary(t *testing.T) {
	const a, b = "w/a", "w/b"
	blobs := func(bus *fileBus) int {
		n := 0
		if err := filepath.WalkDir(bus.root, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	ends := func(bus *fileBus) func() {
		return func() { bus.execute(`UPDATE worker_leases SET leased_until = ?`, "2026-01-01T00:00:00Z") }
	}
	for name, during := range map[string]func(*fileBus) func(){
		"the lease ends": ends,
		"the lease is replaced": func(bus *fileBus) func() {
			return func() {
				ends(bus)()
				bus.claim(a, "task-2")
			}
		},
	} {
		t.Run(name+" while the body is read", func(t *testing.T) {
			bus := newFileBus(t, a)
			bus.claim(a, "task-1")
			before := blobs(bus)
			body := &whileRead{Reader: bytes.NewReader(bus.upload("late", "late bytes")), then: during(bus)}
			if code, reply := bus.do(http.MethodPost, "/v0/threads/"+bus.thread+"/artifacts", a, body); code != http.StatusNotFound {
				t.Errorf("upload = %d %s", code, reply)
			}
			if blobs(bus) != before {
				t.Errorf("a file was written after the lease")
			}
		})
	}

	t.Run("a lease on another thread", func(t *testing.T) {
		bus := newFileBus(t, a)
		bus.claim(a, "task-1")
		bus.execute(`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
			"thr_broken", "thread.created", "2026-01-01T00:00:00Z", []byte("not json"))
		before := blobs(bus)
		unknownCode, unknown := bus.do(http.MethodPost, "/v0/threads/thr_none/artifacts", a,
			bytes.NewReader(bus.upload("x", "elsewhere")))
		code, reply := bus.do(http.MethodPost, "/v0/threads/thr_broken/artifacts", a,
			bytes.NewReader(bus.upload("x", "elsewhere")))
		if code != http.StatusNotFound || code != unknownCode || reply != unknown {
			t.Errorf("another thread = %d %s, want as unknown: %d %s", code, reply, unknownCode, unknown)
		}
		if blobs(bus) != before {
			t.Errorf("a refused upload wrote a file")
		}
	})

	t.Run("a task names a file", func(t *testing.T) {
		bus := newFileBus(t, a, b)
		bus.claim(b, "task-b")
		if code, reply := bus.do(http.MethodPost, "/v0/threads/"+bus.thread+"/artifacts", b,
			bytes.NewReader(bus.upload("from-b", "found by b"))); code != http.StatusCreated {
			t.Fatalf("upload = %d %s", code, reply)
		}
		// recorded before uploads named a task, and not attached at creation
		old := artifactstore.PutInput{Body: []byte("from before")}
		manifest, err := bus.files.Put(t.Context(), old)
		if err != nil {
			t.Fatal(err)
		}
		bus.execute(`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
			bus.thread, "artifact.recorded", "2026-05-01T00:00:00Z", marshalJSON(t, model.Artifact{
				ArtifactID: "old", Name: "old", Kind: "log", URI: artifactstore.URIForDigest(manifest.SHA256),
				SHA256: manifest.SHA256, SizeBytes: manifest.SizeBytes, ContentType: manifest.ContentType,
			}))
		bus.claim(a, "task-a", "from-b", "old", "later", "op-later")
		if code := bus.read(a, "found by b"); code != http.StatusOK {
			t.Errorf("a named upload = %d", code)
		}
		if code := bus.read(a, "from before"); code != http.StatusNotFound {
			t.Errorf("a named old file = %d, want as unknown", code)
		}
		if code := bus.read("op", "from before"); code != http.StatusOK {
			t.Errorf("the operator reads an old file = %d", code)
		}
		// named before it existed: another worker's later upload stays closed, an operator's is open anyway
		for _, added := range []struct{ as, id, body string }{
			{b, "later", "added by b afterwards"}, {"op", "op-later", "added by the operator afterwards"},
		} {
			if code, reply := bus.do(http.MethodPost, "/v0/threads/"+bus.thread+"/artifacts", added.as,
				bytes.NewReader(bus.upload(added.id, added.body))); code != http.StatusCreated {
				t.Fatalf("upload = %d %s", code, reply)
			}
		}
		if code := bus.read(a, "added by b afterwards"); code != http.StatusNotFound {
			t.Errorf("an upload after the request that names it = %d, want as unknown", code)
		}
		if code := bus.read(a, "added by the operator afterwards"); code != http.StatusOK {
			t.Errorf("an operator file added after the request = %d", code)
		}
		// bytes with no record are nobody's
		if code := bus.read("op", "left over"); code != http.StatusNotFound {
			t.Errorf("the operator reads a leftover = %d", code)
		}
	})

	t.Run("another thread and intake", func(t *testing.T) {
		bus := newFileBus(t, a)
		bus.claim(a, "task-a")
		thread := sampleThread()
		thread.ThreadID = "thr_other"
		if code, reply := bus.do(http.MethodPost, "/v0/threads", "op", bytes.NewReader(marshalJSON(t, thread))); code != http.StatusCreated {
			t.Fatalf("thread = %d %s", code, reply)
		}
		if code, reply := bus.do(http.MethodPost, "/v0/threads/thr_other/artifacts", "op",
			bytes.NewReader(bus.upload("theirs", "another thread"))); code != http.StatusCreated {
			t.Fatalf("upload = %d %s", code, reply)
		}
		if code := bus.read(a, "another thread"); code != http.StatusNotFound {
			t.Errorf("an operator file of another thread = %d, want as unknown", code)
		}

		// what intake writes beside the thread is attached at its creation
		manifest, err := bus.files.Put(t.Context(), artifactstore.PutInput{Body: []byte("from intake")})
		if err != nil {
			t.Fatal(err)
		}
		intake := sampleThread()
		intake.ThreadID = "thr_intake"
		task := model.Envelope{
			MessageID: "task-intake", ThreadID: intake.ThreadID, From: intake.Participants[0].ID, To: []string{b},
			Type: model.MessageTypeTaskRequest, Payload: json.RawMessage(`{}`), SentAt: intake.CreatedAt,
			IdempotencyKey: "idem-intake", Trace: model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-intake"},
		}
		if _, err := bus.store.CreateIntake(t.Context(), intake, []model.Artifact{{
			ArtifactID: "seen", Name: "seen", Kind: "log", URI: artifactstore.URIForDigest(manifest.SHA256),
			SHA256: manifest.SHA256, SizeBytes: manifest.SizeBytes, ContentType: manifest.ContentType,
		}}, task); err != nil {
			t.Fatal(err)
		}
		bus.execute(`UPDATE worker_leases SET thread_id = ?, task_message_id = ?`, intake.ThreadID, task.MessageID)
		if code := bus.read(a, "from intake"); code != http.StatusOK {
			t.Errorf("an intake file = %d", code)
		}
	})

	t.Run("uploads at the same time", func(t *testing.T) {
		var workers []string
		for i := range 8 {
			workers = append(workers, fmt.Sprintf("w/%d", i))
		}
		bus := newFileBus(t, workers...)
		for _, worker := range workers {
			bus.claim(worker, "task-"+worker[2:])
		}
		var group sync.WaitGroup
		for _, worker := range workers {
			group.Add(1)
			go func() {
				defer group.Done()
				for i := range 10 {
					id := fmt.Sprintf("f-%s-%d", worker[2:], i)
					if code, reply := bus.do(http.MethodPost, "/v0/threads/"+bus.thread+"/artifacts", worker,
						bytes.NewReader(bus.upload(id, id))); code != http.StatusCreated {
						t.Errorf("%s = %d %s", id, code, reply)
						return
					}
				}
			}()
		}
		group.Wait()
	})
}
