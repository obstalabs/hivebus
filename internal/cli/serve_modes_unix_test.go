//go:build unix

package cli

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/obstalabs/hivebus/internal/artifact"
)

// WO-487@v1: what `serve` creates is for its user alone. A database an earlier version left readable is made private,
// one others may write is only reported, and a shared folder keeps its mode.

// WO-487@v1: usualUmask sets the usual umask for one test, so that modes come from what serve asks for.
func usualUmask(t *testing.T) {
	t.Helper()
	was := syscall.Umask(0o022)
	t.Cleanup(func() { syscall.Umask(was) })
}

// WO-487@v1: openToOthers lists the entries below root that give group or others any access.
func openToOthers(t *testing.T, root string) []string {
	t.Helper()
	var open []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o077 != 0 {
			open = append(open, strings.TrimPrefix(path, root)+" "+info.Mode().Perm().String())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return open
}

// WO-487@v1: modeOf is the permission bits of one path.
func modeOf(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// WO-487@v1: serve creates only private files
func TestServeCreatesOnlyPrivateFiles(t *testing.T) {
	usualUmask(t)
	shared := t.TempDir()
	if err := os.Chmod(shared, 0o777); err != nil { // a folder like /tmp
		t.Fatal(err)
	}
	folder := filepath.Join(shared, "made", "here")
	serveHere(t, false, "--db", filepath.Join(folder, "bus.db"))
	artifacts, err := artifact.Open(filepath.Join(folder, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := artifacts.Put(context.Background(), artifact.PutInput{ContentType: "text/plain", Body: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bus.db", "bus.db-wal", "bus.db-shm"} {
		if _, err := os.Stat(filepath.Join(folder, name)); err != nil {
			t.Errorf("control: %v", err)
		}
	}
	if open := openToOthers(t, shared); len(open) != 0 {
		t.Errorf("open to others: %v", open)
	}
	if got := modeOf(t, shared); got != 0o777 {
		t.Errorf("the shared folder is %v now, want it as it was", got)
	}
}

// WO-487@v1: serve tightens what an earlier version left open
func TestServeTightensWhatAnEarlierVersionLeftOpen(t *testing.T) {
	usualUmask(t)
	for name, test := range map[string]struct {
		mode, want fs.FileMode
		note       bool
	}{
		"readable by all":   {0o644, 0o600, false},
		"readable by group": {0o640, 0o600, false},
		"writable by all":   {0o666, 0o666, true},
		"private":           {0o600, 0o600, false},
	} {
		t.Run(name, func(t *testing.T) {
			folder := t.TempDir()
			files := []string{filepath.Join(folder, "bus.db"), filepath.Join(folder, "bus.db-wal")}
			shard := filepath.Join(folder, "artifacts", "ab")
			digest := filepath.Join(shard, "ab"+strings.Repeat("0", 62))
			if err := os.MkdirAll(digest, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, path := range append(files, filepath.Join(digest, "data")) {
				if err := os.WriteFile(path, nil, test.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, test.mode); err != nil {
					t.Fatal(err)
				}
			}
			_, notes := serveHere(t, false, "--db", files[0])
			for _, path := range files {
				if got := modeOf(t, path); got != test.want {
					t.Errorf("%s is %v, want %v", filepath.Base(path), got, test.want)
				}
			}
			if got := modeOf(t, shard); got != 0o755 {
				t.Errorf("the artifact folder %s is %v, want it left as it was", filepath.Base(shard), got)
			}
			if !strings.Contains(notes.String(), "chmod go=") {
				t.Errorf("not told about the artifact folder: %q", notes.String())
			}
			if warned := strings.Contains(notes.String(), "others may write"); warned != test.note {
				t.Errorf("notes %q, want a warning: %v", notes.String(), test.note)
			}
		})
	}
}

// WO-522@v5: the database is made private also when the artifact store does not open
func TestServeTightensTheDatabaseWhenArtifactsFail(t *testing.T) {
	usualUmask(t)
	folder := t.TempDir()
	db, plain := filepath.Join(folder, "bus.db"), filepath.Join(folder, "plain")
	for _, path := range []string{db, plain} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	command := newServeCommand()
	command.SetArgs([]string{"--auth-disabled", "--listen", "127.0.0.1:0", "--db", db, "--artifacts-dir", plain})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	if err := command.Execute(); err == nil {
		t.Fatal("serve started with a file as its artifacts folder")
	}
	if got := modeOf(t, db); got != 0o600 {
		t.Errorf("the database is %v, want 0600", got)
	}
}
