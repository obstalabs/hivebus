package artifact

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-24: keeps artifact bytes on disk, addressed by digest
type Store struct {
	root string
}

// WO-24: digest, size and type recorded beside the bytes
type Manifest struct {
	SHA256      string `json:"sha256"`
	SizeBytes   int64  `json:"size_bytes"`
	ContentType string `json:"content_type"`
}

// WO-24: the bytes and type to store
type PutInput struct {
	ContentType string
	Body        []byte
}

// WO-24: creates the artifact directory if needed
func Open(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("artifact root is required")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create artifact root: %w", err)
	}

	return &Store{root: root}, nil
}

// WO-24: identical content is stored once
func (s *Store) Put(ctx context.Context, input PutInput) (Manifest, error) {
	if s == nil {
		return Manifest{}, errors.New("artifact store is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	digest := sha256.Sum256(input.Body)
	sha := hex.EncodeToString(digest[:])
	manifest := Manifest{
		SHA256:      sha,
		SizeBytes:   int64(len(input.Body)),
		ContentType: strings.TrimSpace(input.ContentType),
	}
	if manifest.ContentType == "" {
		manifest.ContentType = model.DefaultContentType(input.Body)
	}

	dir := s.digestDir(sha)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Manifest{}, fmt.Errorf("create digest dir: %w", err)
	}

	if err := writeIfMissing(ctx, s.dataPath(sha), input.Body, 0o644); err != nil {
		return Manifest{}, err
	}

	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return Manifest{}, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := writeIfMissing(ctx, s.manifestPath(sha), manifestBytes, 0o644); err != nil {
		return Manifest{}, err
	}

	return manifest, nil
}

// WO-24: returns bytes and manifest for a digest
func (s *Store) Get(ctx context.Context, digest string) (Manifest, []byte, error) {
	if s == nil {
		return Manifest{}, nil, errors.New("artifact store is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return Manifest{}, nil, err
	}
	if !model.IsSHA256Hex(digest) {
		return Manifest{}, nil, errors.New("artifact digest must be a 64-character lowercase hex digest")
	}

	manifestBytes, err := os.ReadFile(s.manifestPath(digest))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, nil, os.ErrNotExist
		}
		return Manifest{}, nil, fmt.Errorf("read manifest: %w", err)
	}

	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return Manifest{}, nil, fmt.Errorf("parse manifest: %w", err)
	}

	body, err := os.ReadFile(s.dataPath(digest))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, nil, os.ErrNotExist
		}
		return Manifest{}, nil, fmt.Errorf("read artifact body: %w", err)
	}

	return manifest, body, nil
}

// WO-24: threads refer to artifacts by digest, not by path
func URIForDigest(digest string) string {
	return "artifact://sha256/" + digest
}

// WO-24: spreads artifacts over subdirectories
func (s *Store) digestDir(digest string) string {
	return filepath.Join(s.root, digest[:2], digest)
}

// WO-24: where the bytes live
func (s *Store) dataPath(digest string) string {
	return filepath.Join(s.digestDir(digest), "data")
}

// WO-24: where the manifest lives
func (s *Store) manifestPath(digest string) string {
	return filepath.Join(s.digestDir(digest), "manifest.json")
}

// WO-365@v2: swapped in tests to fail the publishing step
var renameFile = os.Rename

// WO-365@v2: swapped in tests to fail the cleanup step
var removeFile = os.Remove

// WO-365@v2: swapped in tests to fail the write step
var writeFile = (*os.File).Write

// WO-24: skips the write when the file already exists
// WO-365@v2: a writer that loses the race returns success and leaves no temp file
func writeIfMissing(ctx context.Context, path string, data []byte, mode os.FileMode) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat artifact path: %w", err)
	}

	temp, err := writeTemp(path, data, mode)
	if err != nil {
		return err
	}
	// WO-365@v2: a lost race is success only once this writer's temp file is gone
	if err := renameFile(temp, path); err != nil {
		cleanupErr := removeTemp(temp)
		if cleanupErr == nil {
			// Another writer of the same digest may have published first.
			if _, statErr := os.Stat(path); statErr == nil {
				return nil
			}
		}
		return fmt.Errorf("rename artifact file: %w", errors.Join(err, cleanupErr))
	}

	return nil
}

// WO-365@v2: each writer fills its own temp file beside the target, so no writer can truncate or move another's
func writeTemp(path string, data []byte, mode os.FileMode) (string, error) {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("name temp artifact file: %w", err)
	}
	temp := path + "." + hex.EncodeToString(suffix[:]) + ".tmp"

	// Opened with mode rather than chmod afterwards, so the umask still applies.
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", fmt.Errorf("write temp artifact file: %w", err)
	}
	_, writeErr := writeFile(file, data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", fmt.Errorf("write temp artifact file: %w", errors.Join(err, removeTemp(temp)))
	}

	return temp, nil
}

// WO-365@v2: removes a writer's temp file; one that is already gone counts as removed
func removeTemp(temp string) error {
	if err := removeFile(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove temp artifact file: %w", err)
	}
	return nil
}
