package runtime

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	artifactstore "github.com/obstalabs/hivebus/internal/artifact"
)

// WO-517@v1: a server with an artifact folder the test can look into, and one thread
func uploadServer(t *testing.T) (handler http.Handler, root, path string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "artifacts")
	artifacts, err := artifactstore.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	handler = NewHandler(openTestStore(t), artifacts, mustTestKeyStore(t))
	thread := sampleThread()
	mustCreateThreadWithAuth(t, handler, thread)
	return handler, root, "/v0/threads/" + thread.ThreadID + "/artifacts"
}

// WO-517@v1: one upload as a worker
func upload(t *testing.T, handler http.Handler, path string, request putArtifactRequest) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(marshalJSON(t, request)))
	req.Header.Set("Authorization", "Bearer worker-secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// WO-517@v1: the files under root
func storedFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// WO-517@v1: a refused upload writes nothing, so it cannot make a later artifact of the same bytes unreadable
func TestRefusedUploadLeavesNothingBehind(t *testing.T) {
	handler, root, path := uploadServer(t)
	body := base64.StdEncoding.EncodeToString([]byte("the report"))
	// the first is the one that would be kept and block the reads, so the order is fixed
	refused := []struct {
		name    string
		request putArtifactRequest
	}{
		{"no artifact ID, a content type that grows in JSON", putArtifactRequest{Name: "r", Kind: "log",
			BodyBase64: body, ContentType: "text/" + strings.Repeat("<", 180_000)}},
		{"no artifact ID", putArtifactRequest{Name: "r", Kind: "log", BodyBase64: body, ContentType: "text/plain"}},
		{"not a media type", putArtifactRequest{ArtifactID: "a", Name: "r", Kind: "log", BodyBase64: body,
			ContentType: "plain"}},
		{"a long content type", putArtifactRequest{ArtifactID: "a", Name: "r", Kind: "log", BodyBase64: body,
			ContentType: "text/" + strings.Repeat("a", 300)}},
	}
	for _, c := range refused {
		if rec := upload(t, handler, path, c.request); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", c.name, rec.Code)
		}
	}
	if files := storedFiles(t, root); len(files) != 0 {
		t.Errorf("refused uploads wrote %v", files)
	}

	rec := upload(t, handler, path, putArtifactRequest{ArtifactID: "honest", Name: "r", Kind: "log", BodyBase64: body})
	if rec.Code != http.StatusCreated {
		t.Fatalf("honest upload: status %d, %s", rec.Code, rec.Body.String())
	}
	var stored putArtifactResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &stored); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v0/artifacts/"+stored.Manifest.SHA256, nil)
	req.Header.Set("Authorization", "Bearer worker-secret")
	read := httptest.NewRecorder()
	handler.ServeHTTP(read, req)
	if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), body) {
		t.Errorf("read after the honest upload: status %d, %.200s", read.Code, read.Body.String())
	}
}

// WO-517@v1: an artifact ID that the thread already has is refused before its bytes are stored
func TestDuplicateArtifactIDStoresNothing(t *testing.T) {
	handler, root, path := uploadServer(t)
	request := putArtifactRequest{ArtifactID: "a", Name: "r", Kind: "log",
		BodyBase64: base64.StdEncoding.EncodeToString([]byte("first"))}
	if rec := upload(t, handler, path, request); rec.Code != http.StatusCreated {
		t.Fatalf("first upload: status %d, %s", rec.Code, rec.Body.String())
	}
	files := storedFiles(t, root)
	request.BodyBase64 = base64.StdEncoding.EncodeToString([]byte("second"))
	if rec := upload(t, handler, path, request); rec.Code != http.StatusConflict {
		t.Errorf("the same ID again: status %d, want 409", rec.Code)
	}
	if after := storedFiles(t, root); len(after) != len(files) {
		t.Errorf("the refused upload wrote files: %v", after)
	}
}

// WO-517@v2: the same bytes under an ID the thread does not have yet mend a stored copy that no longer matches them
func TestUploadUnderANewIDMendsADamagedCopy(t *testing.T) {
	handler, root, path := uploadServer(t)
	body := base64.StdEncoding.EncodeToString([]byte("the report"))
	request := putArtifactRequest{ArtifactID: "a", Name: "r", Kind: "log", BodyBase64: body}
	rec := upload(t, handler, path, request)
	var stored putArtifactResponse
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &stored) != nil {
		t.Fatalf("first upload: status %d, %s", rec.Code, rec.Body.String())
	}
	for _, file := range storedFiles(t, root) {
		if err := os.WriteFile(file, []byte("damaged"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v0/artifacts/"+stored.Manifest.SHA256, nil)
		req.Header.Set("Authorization", "Bearer worker-secret")
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		return out
	}
	if out := read(); out.Code == http.StatusOK {
		t.Fatalf("fixture: the damaged copy is still returned: %.200s", out.Body.String())
	}
	request.ArtifactID = "b"
	if rec := upload(t, handler, path, request); rec.Code != http.StatusCreated {
		t.Fatalf("upload under a new ID: status %d, %s", rec.Code, rec.Body.String())
	}
	if out := read(); out.Code != http.StatusOK || !strings.Contains(out.Body.String(), body) {
		t.Errorf("after the upload: status %d, %.200s", out.Code, out.Body.String())
	}
}
