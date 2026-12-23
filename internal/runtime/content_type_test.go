package runtime

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
)

// WO-435: what a reader is told of a file comes from the record that admits it, never from another upload of
// the same bytes, refused or not.
func TestContentTypeComesFromTheAdmittingRecord(t *testing.T) {
	const a, b = "w/a", "w/b"
	thread := sampleThread()
	digest := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return hex.EncodeToString(sum[:])
	}
	thread.Evidence = []model.Artifact{{
		ArtifactID: "at-creation", Name: "at-creation", Kind: "log", URI: artifactstore.URIForDigest(digest("given")),
		SHA256: digest("given"), SizeBytes: 5, ContentType: "text/given",
	}}
	st, _ := openTestStoreWithPath(t)
	files, err := artifactstore.Open(filepath.Join(t.TempDir(), "files"))
	if err != nil {
		t.Fatal(err)
	}
	// the manifest on disk says something else than the thread does
	if _, err := files.Put(t.Context(), artifactstore.PutInput{Body: []byte("given"), ContentType: "text/disk"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatal(err)
	}
	var entries []TokenEntry
	for id, role := range map[string]Role{a: RoleWorker, b: RoleWorker, "op": RoleOperator} {
		entries = append(entries, TokenEntry{ID: id, Role: role, KeyHash: HashToken("as " + id)})
	}
	handler := NewHandler(st, files, testKeys(t, entries...))
	do := func(method, url, as string, body []byte) (int, []byte) {
		t.Helper()
		request := httptest.NewRequest(method, url, bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer as "+as)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.Bytes()
	}
	for _, worker := range []string{a, b} {
		task := "task-" + worker[2:]
		if err := st.AppendEnvelope(t.Context(), model.Envelope{
			MessageID: task, ThreadID: thread.ThreadID, From: "collector", To: []string{worker},
			Type: model.MessageTypeTaskRequest, Payload: json.RawMessage(`{"issue":"x"}`),
			SentAt: time.Now().UTC(), IdempotencyKey: "idem-" + task, Trace: model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-" + task},
		}); err != nil {
			t.Fatal(err)
		}
		accepted := model.Envelope{
			MessageID: "accept-" + task, ThreadID: thread.ThreadID, From: worker, To: []string{"collector"},
			Type: model.MessageTypeTaskAccepted, Payload: json.RawMessage(`{}`), ReplyTo: task,
			SentAt: time.Now().UTC(), IdempotencyKey: "idem-accept-" + task, Trace: model.Trace{CorrelationID: "c"},
			Security: model.Security{Scheme: "ed25519", Nonce: "n-accept-" + task},
		}
		data := marshalJSON(t, map[string]any{"worker_id": worker, "task_message_id": task, "accepted_envelope": accepted})
		if code, reply := do(http.MethodPost, "/v0/workers/claim", worker, data); code != http.StatusAccepted {
			t.Fatalf("claim = %d %s", code, reply)
		}
	}
	put := func(as, id, body, contentType string) int {
		t.Helper()
		code, reply := do(http.MethodPost, "/v0/threads/"+thread.ThreadID+"/artifacts", as,
			marshalJSON(t, putArtifactRequest{
				ArtifactID: id, Name: id, Kind: "log", ContentType: contentType,
				BodyBase64: base64.StdEncoding.EncodeToString([]byte(body)),
			}))
		if code == http.StatusCreated {
			var got putArtifactResponse
			if err := json.Unmarshal(reply, &got); err != nil || got.Manifest.ContentType != contentType {
				t.Errorf("%s adds %s: reply says %q, want its own %q", as, id, got.Manifest.ContentType, contentType)
			}
		}
		return code
	}
	reads := func(as, body, want string) {
		t.Helper()
		code, reply := do(http.MethodGet, "/v0/artifacts/"+digest(body), as, nil)
		var got getArtifactResponse
		if err := json.Unmarshal(reply, &got); err != nil || code != http.StatusOK || got.Manifest.ContentType != want {
			t.Errorf("%s reads %q = %d %q, want %q", as, body, code, got.Manifest.ContentType, want)
		}
	}

	for _, upload := range []struct{ as, id, body, contentType string }{
		{a, "from-a", "same", "text/a"},
		{b, "from-b", "same", "text/b"},
		{b, "given-again", "given", "text/b"},
	} {
		if code := put(upload.as, upload.id, upload.body, upload.contentType); code != http.StatusCreated {
			t.Fatalf("%s adds %s = %d", upload.as, upload.id, code)
		}
	}
	reads(a, "same", "text/a")
	reads(b, "same", "text/b")
	reads(a, "given", "text/given")
	reads(b, "given", "text/b")

	if code := put(a, "", "refused first", "bogus"); code == http.StatusCreated {
		t.Fatalf("an upload with no artifact ID was stored")
	}
	if code := put("op", "after", "refused first", "text/op"); code != http.StatusCreated {
		t.Fatalf("operator adds = %d", code)
	}
	reads("op", "refused first", "text/op")
}
