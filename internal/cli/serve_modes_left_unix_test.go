//go:build unix

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-522@v1: what `serve` keeps private covers a database behind a link, a folder an earlier version left, and every
// form of --db it accepts.

// WO-522@v1: readableFile writes a file every user can read, whatever the umask
func readableFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

// WO-522@v1: SQLite keeps the side files beside the file a link points to
func TestServeTightensSideFilesOfALinkedDatabase(t *testing.T) {
	usualUmask(t)
	for name, linked := range map[string]bool{"through a link": true, "named directly": false} {
		t.Run(name, func(t *testing.T) {
			kept := t.TempDir()
			database := filepath.Join(kept, "bus.db")
			// an earlier version's server: the database is open, so its side files are on disk and stay there
			earlier, err := store.Open(database)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = earlier.Close() })
			files := []string{database, database + "-wal", database + "-shm"}
			for _, path := range files {
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatalf("control: %v", err)
				}
			}
			given := database
			if linked {
				given = filepath.Join(t.TempDir(), "link.db")
				if err := os.Symlink(database, given); err != nil {
					t.Skipf("no links here: %v", err)
				}
			}
			serveHere(t, false, "--db", given)
			for _, path := range files {
				if got := modeOf(t, path); got != 0o600 {
					t.Errorf("%s is %v, want 0600", filepath.Base(path), got)
				}
			}
		})
	}
}

// WO-522@v1: the folder an earlier version kept artifacts in is no longer read, and no longer readable by others
func TestServeTightensTheFolderAnEarlierVersionLeft(t *testing.T) {
	usualUmask(t)
	t.Chdir(t.TempDir())
	shard := filepath.Join(".hivebus", "artifacts", "ab")
	shared := filepath.Join(".hivebus", "artifacts", "cd")
	digest := "ab" + strings.Repeat("0", 62)
	readableFile(t, filepath.Join(shard, digest, "data"))
	readableFile(t, filepath.Join(shared, "cd"+strings.Repeat("0", 62), "data"))
	for path, mode := range map[string]os.FileMode{shard: 0o755, shared: 0o777} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}

	_, notes := serveHere(t, false, "--db", filepath.Join(t.TempDir(), "bus.db"))

	if got := modeOf(t, shard); got != 0o700 {
		t.Errorf("the old folder %s is %v, want 0700", shard, got)
	}
	// one others may write is only reported, as in the folder in use
	if got := modeOf(t, shared); got != 0o777 {
		t.Errorf("the folder others may write is %v, want 0777", got)
	}
	if text := notes.String(); !strings.Contains(text, "others may write") {
		t.Errorf("not told about the folder others may write: %q", text)
	}
}

// WO-522@v2: a link planted where an earlier version kept artifacts changes nothing it points to
func TestServeFollowsNoLinkToTheEarlierFolder(t *testing.T) {
	usualUmask(t)
	for _, linked := range []string{".hivebus", filepath.Join(".hivebus", "artifacts")} {
		t.Run(linked, func(t *testing.T) {
			outside := t.TempDir()
			shard := filepath.Join(outside, "ab")
			if linked == ".hivebus" {
				shard = filepath.Join(outside, "artifacts", "ab")
			}
			readableFile(t, filepath.Join(shard, "data"))
			if err := os.Chmod(shard, 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			if linked != ".hivebus" {
				if err := os.Mkdir(".hivebus", 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(outside, linked); err != nil {
				t.Skipf("no links here: %v", err)
			}
			serveHere(t, false, "--db", filepath.Join(t.TempDir(), "bus.db"))
			if got := modeOf(t, shard); got != 0o755 {
				t.Errorf("the folder behind the link is %v, want it left at 0755", got)
			}
		})
	}
}

// WO-522@v2: with --artifacts-dir the earlier folder is made private too, without a note about it
func TestServeTightensTheEarlierFolderWhicheverFolderIsInUse(t *testing.T) {
	usualUmask(t)
	t.Chdir(t.TempDir())
	shard := filepath.Join(".hivebus", "artifacts", "ab")
	readableFile(t, filepath.Join(shard, "ab"+strings.Repeat("0", 62), "data"))
	if err := os.Chmod(shard, 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(t.TempDir(), "kept")
	_, notes := serveHere(t, false, "--db", filepath.Join(t.TempDir(), "bus.db"), "--artifacts-dir", kept)
	if got := modeOf(t, shard); got != 0o700 {
		t.Errorf("the earlier folder %s is %v, want 0700", shard, got)
	}
	if text := notes.String(); strings.Contains(text, "artifacts") {
		t.Errorf("a note about a folder the user replaced: %q", text)
	}
}

// WO-522@v1: SQLite reads "file:" and "?" as more than a name, and what it makes from them is not kept private
func TestServeRefusesADatabaseNameReadAsMoreThanAName(t *testing.T) {
	for _, name := range []string{
		"WORKLEDGER_API_KEY", "WORKLEDGER_URL", "WORKLEDGER_HOST",
		"HIVEBUS_TOKENS_JSON", "HIVEBUS_TOKENS_FILE", "HIVEBUS_API_VERIFY_KEY",
	} {
		t.Setenv(name, "")
	}
	usualUmask(t)
	for _, form := range []string{"file:%s", "file://%s", "%s?mode=rwc", "%s?"} {
		started := t.TempDir()
		t.Chdir(started) // a "file:" name taken as a path would make folders here
		folder := t.TempDir()
		given := strings.Replace(form, "%s", filepath.Join(folder, "bus.db"), 1)
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		command := newServeCommand()
		out := &lockedBuffer{}
		command.SetOut(out)
		command.SetErr(out)
		command.SetArgs([]string{"--listen", "127.0.0.1:0", "--auth-disabled", "--db", given})
		err := command.ExecuteContext(ctx)
		stop()
		if err == nil || !strings.Contains(err.Error(), "--db") {
			t.Errorf("--db %q: %v, want it refused", form, err)
		}
		if open := openToOthers(t, folder); len(open) != 0 {
			t.Errorf("--db %q left open to others: %v", form, open)
		}
		for _, where := range []string{folder, started} {
			if entries, _ := os.ReadDir(where); len(entries) != 0 {
				t.Errorf("--db %q made %d entries, want none", form, len(entries))
			}
		}
	}
}

// WO-522@v3: a side file that is a link is left alone, and so is a folder whose two-letter name is not a shard's
func TestServeChangesNoModeOfWhatOnlyLooksLikeItsOwn(t *testing.T) {
	usualUmask(t)
	dir := t.TempDir()
	unrelated := filepath.Join(dir, "unrelated")
	if err := os.WriteFile(unrelated, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "artifacts")
	other, shard := filepath.Join(folder, "ui"), filepath.Join(folder, "0f")
	for _, made := range []string{other, shard} {
		if err := os.MkdirAll(made, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	db := filepath.Join(dir, "bus.db")
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Symlink(unrelated, db+suffix); err != nil {
			t.Fatal(err)
		}
	}
	keepPrivate(db, folder)
	for path, want := range map[string]os.FileMode{unrelated: 0o644, other: 0o755, shard: 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %04o, want %04o", filepath.Base(path), got, want)
		}
	}
}

// WO-522@v3: a database in memory keeps nothing, and the event log is promised to be a file
func TestServeRefusesADatabaseInMemory(t *testing.T) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	t.Chdir(t.TempDir())
	command := newServeCommand()
	out := &lockedBuffer{}
	command.SetOut(out)
	command.SetErr(out)
	command.SetArgs([]string{"--listen", "127.0.0.1:0", "--auth-disabled", "--db", ":memory:"})
	if err := command.ExecuteContext(ctx); err == nil || !strings.Contains(err.Error(), "--db") {
		t.Errorf("--db :memory: gave %v, want it refused", err)
	}
}
