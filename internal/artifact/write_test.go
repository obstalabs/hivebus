package artifact

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// WO-365@v2: no temp file may remain beside the targets
func assertOnlyEntries(t *testing.T, dir string, want ...string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if len(got) != len(want) {
		t.Fatalf("directory holds %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("directory holds %v, want %v", got, want)
		}
	}
}

// WO-365@v2: another writer's temp file does not stop a write
func TestWriteIfMissingDoesNotShareATempName(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "blob")
	// Stands for another writer's temp file under the one name every writer used.
	if err := os.Mkdir(target+".tmp", 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}

	if err := writeIfMissing(context.Background(), target, []byte("data"), 0o644); err != nil {
		t.Fatalf("writeIfMissing() error = %v", err)
	}

	got, err := os.ReadFile(target)
	if err != nil || string(got) != "data" {
		t.Fatalf("ReadFile() = %q, %v", got, err)
	}
	assertOnlyEntries(t, dir, "blob", "blob.tmp")
}

// WO-365@v2: concurrent writers all succeed, and a reader never sees anything but the whole file
func TestWriteIfMissingConcurrentWritersOfOneTarget(t *testing.T) {
	const (
		rounds  = 20
		writers = 8
		size    = 4 << 20
	)
	data := bytes.Repeat([]byte("x"), size)

	for round := 0; round < rounds; round++ {
		dir := t.TempDir()
		target := filepath.Join(dir, "blob")
		start := make(chan struct{})
		written := make(chan struct{})
		read := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := writeIfMissing(context.Background(), target, data, 0o644); err != nil {
					t.Errorf("round %d: writeIfMissing() error = %v", round, err)
				}
			}()
		}
		go func() {
			defer close(read)
			<-start
			for last := false; !last; {
				select {
				case <-written:
					last = true
				default:
				}
				got, err := os.ReadFile(target)
				if err == nil && !bytes.Equal(got, data) {
					t.Errorf("round %d: target is visible partly written: %d of %d bytes", round, len(got), size)
					return
				}
			}
		}()
		close(start)
		wg.Wait()
		close(written)
		<-read
		if t.Failed() {
			return
		}
		assertOnlyEntries(t, dir, "blob")
	}
}

// WO-365@v2: a failed publish leaves no temp file, and a lost race is success
func TestWriteIfMissingRenameFailure(t *testing.T) {
	restore := renameFile
	t.Cleanup(func() { renameFile = restore })
	refused := errors.New("rename refused")

	t.Run("target still absent", func(t *testing.T) {
		renameFile = func(string, string) error { return refused }
		dir := t.TempDir()

		err := writeIfMissing(context.Background(), filepath.Join(dir, "blob"), []byte("data"), 0o644)
		if !errors.Is(err, refused) {
			t.Fatalf("writeIfMissing() error = %v, want %v", err, refused)
		}
		assertOnlyEntries(t, dir)
	})

	t.Run("another writer got there first", func(t *testing.T) {
		renameFile = func(_, newPath string) error {
			if err := os.WriteFile(newPath, []byte("data"), 0o644); err != nil {
				return err
			}
			return refused
		}
		dir := t.TempDir()

		if err := writeIfMissing(context.Background(), filepath.Join(dir, "blob"), []byte("data"), 0o644); err != nil {
			t.Fatalf("writeIfMissing() error = %v", err)
		}
		assertOnlyEntries(t, dir, "blob")
	})
}

// WO-365@v2: a temp file that cannot be removed is reported with the cause, never counted as success
func TestWriteIfMissingCleanupFailure(t *testing.T) {
	restoreRename, restoreRemove, restoreWrite := renameFile, removeFile, writeFile
	t.Cleanup(func() { renameFile, removeFile, writeFile = restoreRename, restoreRemove, restoreWrite })
	cause := errors.New("cause")
	stuck := errors.New("remove refused")

	for name, inject := range map[string]func(){
		"write fails": func() {
			writeFile = func(*os.File, []byte) (int, error) { return 0, cause }
		},
		"rename fails, target absent": func() {
			renameFile = func(string, string) error { return cause }
		},
		"rename fails, another writer got there": func() {
			renameFile = func(_, newPath string) error {
				if err := os.WriteFile(newPath, []byte("data"), 0o644); err != nil {
					return err
				}
				return cause
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			renameFile, writeFile = restoreRename, restoreWrite
			removeFile = func(string) error { return stuck }
			inject()

			err := writeIfMissing(context.Background(), filepath.Join(t.TempDir(), "blob"), []byte("data"), 0o644)
			if !errors.Is(err, cause) || !errors.Is(err, stuck) {
				t.Fatalf("writeIfMissing() error = %v, want the cause joined with the cleanup failure", err)
			}
		})
	}

	t.Run("temp already gone counts as removed", func(t *testing.T) {
		removeFile, writeFile = restoreRemove, restoreWrite
		renameFile = func(oldPath, newPath string) error {
			if err := os.Rename(oldPath, newPath); err != nil {
				return err
			}
			return cause
		}

		if err := writeIfMissing(context.Background(), filepath.Join(t.TempDir(), "blob"), []byte("data"), 0o644); err != nil {
			t.Fatalf("writeIfMissing() error = %v", err)
		}
	})
}
