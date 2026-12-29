package artifact

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WO-517@v1: the next upload of the right bytes repairs a stored file that is damaged or too large to read
func TestPutRepairsAFileThatDoesNotFit(t *testing.T) {
	const body = "the bytes of the report"
	damages := map[string]struct {
		path func(*Store, string) string
		data string
	}{
		"data emptied":                  {(*Store).dataPath, ""},
		"data of the same length":       {(*Store).dataPath, strings.Repeat("x", len(body))},
		"data longer than the artifact": {(*Store).dataPath, body + body},
		"manifest that is not JSON":     {(*Store).manifestPath, "{"},
		"manifest of another size":      {(*Store).manifestPath, `{"sha256":"%s","size_bytes":1,"content_type":"text/plain"}`},
		"manifest over the read limit": {(*Store).manifestPath,
			`{"sha256":"%s","size_bytes":23,"content_type":"text/` + strings.Repeat("a", 1<<20) + `"}`},
	}
	for name, damage := range damages {
		store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), body)
		data := strings.ReplaceAll(damage.data, "%s", digest)
		if err := os.WriteFile(damage.path(store, digest), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Get(context.Background(), digest); err == nil {
			t.Fatalf("%s: read although damaged", name) // the control: the damage is one a read sees
		}
		if _, err := store.Put(context.Background(), PutInput{ContentType: "text/plain", Body: []byte(body)}); err != nil {
			t.Errorf("%s: Put() error = %v", name, err)
			continue
		}
		if _, got, err := store.Get(context.Background(), digest); err != nil || !bytes.Equal(got, []byte(body)) {
			t.Errorf("%s: after the upload, read %q, %v", name, got, err)
		}
	}
}

// WO-517@v1: a file that fits is left as it is, so the first upload's type stays
func TestPutKeepsAFileThatFits(t *testing.T) {
	root := filepath.Join(t.TempDir(), "artifacts")
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.Put(context.Background(), PutInput{ContentType: "text/plain", Body: []byte("same")})
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(store.dataPath(first.SHA256))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), PutInput{ContentType: "text/html", Body: []byte("same")}); err != nil {
		t.Fatal(err)
	}
	manifest, _, err := store.Get(context.Background(), first.SHA256)
	if err != nil || manifest.ContentType != "text/plain" {
		t.Errorf("manifest = %+v, %v; want the first type kept", manifest, err)
	}
	if after, err := os.Stat(store.dataPath(first.SHA256)); err != nil || !os.SameFile(before, after) {
		t.Errorf("the data file was written again: %v", err)
	}
}

// WO-517@v1: a content type over the limit is refused before anything is written
func TestPutRefusesALongContentType(t *testing.T) {
	root := filepath.Join(t.TempDir(), "artifacts")
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	long := "text/" + strings.Repeat("a", 252) // 257 bytes
	if _, err := store.Put(context.Background(), PutInput{ContentType: long, Body: []byte("x")}); err == nil {
		t.Error("Put() stored a content type of 257 bytes")
	}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			t.Errorf("written for a refused upload: %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), PutInput{ContentType: long[:256], Body: []byte("x")}); err != nil {
		t.Errorf("Put() of 256 bytes error = %v", err)
	}
}
