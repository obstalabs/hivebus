package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// WO-488@v1: an artifact is read only from ordinary files in ordinary folders below the root, and only if its bytes
// match the digest asked for; nothing is written through a link. The root itself may be a link the operator made.

// WO-488@v1: a store holding one artifact
func stored(t *testing.T, root string, body string) (*Store, string) {
	t.Helper()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := store.Put(context.Background(), PutInput{ContentType: "text/plain", Body: []byte(body)})
	if err != nil {
		t.Fatal(err)
	}
	if _, got, err := store.Get(context.Background(), manifest.SHA256); err != nil || string(got) != body {
		t.Fatalf("control: Get = %q, %v", got, err)
	}
	return store, manifest.SHA256
}

// WO-488@v1: the read must fail and return no bytes
func refused(t *testing.T, what string, store *Store, digest string) {
	t.Helper()
	if _, body, err := store.Get(context.Background(), digest); err == nil {
		t.Errorf("%s: returned %d bytes, starting %q", what, len(body), body[:min(len(body), 40)])
	}
}

// WO-488@v1: a link, or a skip where the system has none
func linkTo(t *testing.T, target, name string) {
	t.Helper()
	if err := os.Symlink(target, name); err != nil {
		t.Skipf("no links here: %v", err)
	}
}

// WO-488@v1: moved puts the item at path outside the store and leaves a link to it, so the content still matches.
func moved(t *testing.T, path string) {
	t.Helper()
	outside := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(path, outside); err != nil {
		t.Fatal(err)
	}
	linkTo(t, outside, path)
}

// WO-488@v1: store reads through no link below its root
func TestStoreReadsThroughNoLinkBelowItsRoot(t *testing.T) {
	for name, place := range map[string]func(*Store, string) string{
		"the prefix folder": func(s *Store, d string) string { return filepath.Dir(s.digestDir(d)) },
		"the digest folder": func(s *Store, d string) string { return s.digestDir(d) },
		"the body":          func(s *Store, d string) string { return s.dataPath(d) },
		"the manifest":      func(s *Store, d string) string { return s.manifestPath(d) },
	} {
		store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "one")
		moved(t, place(store, digest))
		refused(t, name+" is a link", store, digest)
	}

	// a link that hands out some other file
	outside := filepath.Join(t.TempDir(), "private")
	if err := os.WriteFile(outside, []byte("not an artifact"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "two")
	if err := os.Remove(store.dataPath(digest)); err != nil {
		t.Fatal(err)
	}
	linkTo(t, outside, store.dataPath(digest))
	refused(t, "the body links to another file", store, digest)

	// the operator's own link to the store still works
	real, link := filepath.Join(t.TempDir(), "real"), filepath.Join(t.TempDir(), "link")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	linkTo(t, real, link)
	stored(t, link, "three")
}

// WO-488@v1: store returns only what matches the digest
func TestStoreReturnsOnlyWhatMatchesTheDigest(t *testing.T) {
	store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "as stored")
	// the same length, so only the comparison of the bytes can tell
	if err := os.WriteFile(store.dataPath(digest), []byte("as altred"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused(t, "altered body", store, digest)
}

// WO-488@v1: store returns no manifest that does not describe the bytes
func TestStoreReturnsNoManifestThatDoesNotDescribeTheBytes(t *testing.T) {
	for name, manifest := range map[string]string{
		"an empty manifest": `{}`,
		"another digest":    `{"sha256":"` + strings.Repeat("ab", 32) + `","size_bytes":9,"content_type":"text/plain"}`,
		"another size":      `{"sha256":"%s","size_bytes":8,"content_type":"text/plain"}`,
	} {
		store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "described")
		text := strings.Replace(manifest, "%s", digest, 1)
		if err := os.WriteFile(store.manifestPath(digest), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		refused(t, name, store, digest)
	}
}

// WO-488@v1: store reads only bounded ordinary files
func TestStoreReadsOnlyBoundedOrdinaryFiles(t *testing.T) {
	body, manifest := maxBodyBytes, maxManifestBytes
	t.Cleanup(func() { maxBodyBytes, maxManifestBytes = body, manifest })
	store, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), "sixteen bytes ok")

	maxBodyBytes = 16
	if _, _, err := store.Get(context.Background(), digest); err != nil {
		t.Errorf("control: a body of exactly the limit: %v", err)
	}
	maxBodyBytes = 15
	refused(t, "a body over the limit", store, digest)
	maxBodyBytes = body

	info, err := os.Stat(store.manifestPath(digest))
	if err != nil {
		t.Fatal(err)
	}
	maxManifestBytes = info.Size()
	if _, _, err := store.Get(context.Background(), digest); err != nil {
		t.Errorf("control: a manifest of exactly the limit: %v", err)
	}
	maxManifestBytes = info.Size() - 1
	refused(t, "a manifest over the limit", store, digest)
	maxManifestBytes = manifest

	if err := os.Remove(store.dataPath(digest)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(store.dataPath(digest), 0o755); err != nil {
		t.Fatal(err)
	}
	refused(t, "a folder as the body", store, digest)
}

// WO-488@v1: store writes through no link
func TestStoreWritesThroughNoLink(t *testing.T) {
	root := filepath.Join(t.TempDir(), "artifacts")
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	const body = "stored elsewhere?"
	_, digest := stored(t, filepath.Join(t.TempDir(), "probe"), body)
	outside := t.TempDir()
	linkTo(t, outside, filepath.Join(root, digest[:2]))

	if _, err := store.Put(context.Background(), PutInput{Body: []byte(body)}); err == nil {
		t.Error("stored through a linked folder")
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("written outside the store: %v, %v", entries, err)
	}

	// a link where the bytes belong is not counted as the artifact being there
	elsewhere, digest := stored(t, filepath.Join(t.TempDir(), "artifacts"), body)
	moved(t, elsewhere.dataPath(digest))
	if _, err := elsewhere.Put(context.Background(), PutInput{Body: []byte(body)}); err == nil {
		t.Error("reported as stored, with a link in place of the file")
	}
}
