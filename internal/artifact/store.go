package artifact

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-488@v2: limits on what is read back; the body limit holds for an upload too. It is the largest artifact size any
// edition declares (their own limits are not applied here, hivebus/WO-449), and a manifest is a few hundred bytes. Variables so tests can lower them.
var (
	maxBodyBytes     int64 = 1 << 30
	maxManifestBytes int64 = 1 << 20
)

// WO-517@v1: the most a content type may take. It is kept in the manifest, which is read back only up to a limit.
const maxContentTypeBytes = 256

// WO-488@v1: what the store will not use; none of these is the caller's mistake
var (
	errNotOrdinary = errors.New("artifact store holds a link or a special file where an ordinary one belongs")
	errTooLarge    = errors.New("stored artifact is larger than the store reads")
	errMismatch    = errors.New("stored artifact does not match its digest")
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
	// WO-487@v1: what is kept here is the user's alone
	if err := os.MkdirAll(root, 0o700); err != nil {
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

	manifest, err := Describe(input)
	if err != nil {
		return Manifest{}, err
	}
	sha := manifest.SHA256

	if err := os.MkdirAll(s.root, 0o700); err != nil { // WO-487@v1
		return Manifest{}, fmt.Errorf("create artifact root: %w", err)
	}
	// WO-488@v1: nothing is written through a link below the root
	if err := s.folders(sha, true); err != nil {
		return Manifest{}, fmt.Errorf("create digest dir: %w", err)
	}

	if err := writeIfMissing(ctx, s.dataPath(sha), input.Body, 0o600); err != nil { // WO-487@v1
		return Manifest{}, err
	}

	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return Manifest{}, fmt.Errorf("marshal manifest: %w", err)
	}
	if !hasManifestFor(s.manifestPath(sha), manifest) { // WO-517@v1
		if err := writeIfMissing(ctx, s.manifestPath(sha), manifestBytes, 0o600); err != nil { // WO-487@v1
			return Manifest{}, err
		}
	}

	return manifest, nil
}

// WO-517@v1: what Put stores for this input, or why it stores nothing for it. Writes nothing.
func Describe(input PutInput) (Manifest, error) {
	// WO-488@v2: what could never be read back is not taken
	if int64(len(input.Body)) > maxBodyBytes {
		return Manifest{}, fmt.Errorf("artifact must be at most %d bytes", maxBodyBytes)
	}
	digest := sha256.Sum256(input.Body)
	manifest := Manifest{
		SHA256:      hex.EncodeToString(digest[:]),
		SizeBytes:   int64(len(input.Body)),
		ContentType: strings.TrimSpace(input.ContentType),
	}
	if manifest.ContentType == "" {
		manifest.ContentType = model.DefaultContentType(input.Body)
	}
	if len(manifest.ContentType) > maxContentTypeBytes {
		return Manifest{}, fmt.Errorf("content_type must be at most %d bytes", maxContentTypeBytes)
	}
	return manifest, nil
}

// WO-517@v1: whether the manifest at path describes these bytes. It stays then, with the content type it has; one that
// does not, or that cannot be read, is replaced.
func hasManifestFor(path string, want Manifest) bool {
	data, err := readOrdinary(path, maxManifestBytes)
	if err != nil {
		return false
	}
	var found Manifest
	return json.Unmarshal(data, &found) == nil && found.SHA256 == want.SHA256 && found.SizeBytes == want.SizeBytes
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

	// WO-488@v1: the artifact is read from ordinary files in ordinary folders below the root
	if err := s.folders(digest, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, nil, os.ErrNotExist
		}
		return Manifest{}, nil, fmt.Errorf("read artifact folder: %w", err)
	}

	manifestBytes, err := readOrdinary(s.manifestPath(digest), maxManifestBytes)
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

	// WO-488@v1: the same care for the bytes, with their own limit
	body, err := readOrdinary(s.dataPath(digest), maxBodyBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Manifest{}, nil, os.ErrNotExist
		}
		return Manifest{}, nil, fmt.Errorf("read artifact body: %w", err)
	}

	// WO-488@v1: the bytes go out only if they are what was asked for, and the manifest only if it describes them
	// (this also closes hivebus/WO-249)
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != digest || manifest.SHA256 != digest || manifest.SizeBytes != int64(len(body)) {
		return Manifest{}, nil, errMismatch
	}

	return manifest, body, nil
}

// WO-488@v1: below the root only ordinary folders are followed; the root itself may be a link the operator made
func (s *Store) folders(digest string, create bool) error {
	for _, folder := range []string{filepath.Dir(s.digestDir(digest)), s.digestDir(digest)} {
		if create {
			if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, os.ErrExist) { // WO-487@v1
				return err
			}
		}
		info, err := os.Lstat(folder)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errNotOrdinary
		}
	}
	return nil
}

// WO-488@v1: reports whether an ordinary file is at path; anything else there is refused
func ordinaryFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	case !info.Mode().IsRegular():
		return false, errNotOrdinary
	}
	return true, nil
}

// WO-488@v1: reads an ordinary file of at most limit bytes
func readOrdinary(path string, limit int64) ([]byte, error) {
	found, err := ordinaryFile(path)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, os.ErrNotExist
	}
	// O_NONBLOCK: a pipe put there since the check holds nothing up
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotOrdinary
	}
	if info.Size() > limit {
		return nil, errTooLarge
	}
	// room for one read past the end, so a large body is not copied while the buffer grows
	data := bytes.NewBuffer(make([]byte, 0, info.Size()+bytes.MinRead))
	if _, err := data.ReadFrom(io.LimitReader(file, limit+1)); err != nil {
		return nil, err
	}
	if int64(data.Len()) > limit {
		return nil, errTooLarge
	}
	return data.Bytes(), nil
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
	// WO-488@v1: what is already there counts only if it is an ordinary file
	// WO-517@v1: that holds these bytes; any other ordinary file is replaced
	if holds, err := holdsBytes(path, data); err != nil {
		return fmt.Errorf("stat artifact path: %w", err)
	} else if holds {
		return nil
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
			// WO-488@v1: only an ordinary file counts
			if holds, holdErr := holdsBytes(path, data); holdErr == nil && holds { // WO-517@v1
				return nil
			}
		}
		return fmt.Errorf("rename artifact file: %w", errors.Join(err, cleanupErr))
	}

	return nil
}

// WO-517@v1: whether an ordinary file at path holds exactly data; false too when nothing is there
func holdsBytes(path string, data []byte) (bool, error) {
	found, err := readOrdinary(path, int64(len(data)))
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, errTooLarge):
		return false, nil
	case err != nil:
		return false, err
	}
	return bytes.Equal(found, data), nil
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
