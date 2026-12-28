//go:build unix

package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// WO-522@v4: access is narrowed only on regular files that are the database's, and only once it has opened.
func TestServeNarrowsOnlyWhatIsItsDatabase(t *testing.T) {
	for _, name := range []string{
		"WORKLEDGER_API_KEY", "WORKLEDGER_URL", "WORKLEDGER_HOST",
		"HIVEBUS_TOKENS_JSON", "HIVEBUS_TOKENS_FILE", "HIVEBUS_API_VERIFY_KEY",
	} {
		t.Setenv(name, "")
	}
	usualUmask(t)
	refused := func(t *testing.T, given string) {
		t.Helper()
		ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		command := newServeCommand()
		out := &lockedBuffer{}
		command.SetOut(out)
		command.SetErr(out)
		command.SetArgs([]string{"--listen", "127.0.0.1:0", "--auth-disabled", "--db", given})
		if err := command.ExecuteContext(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("control: serve --db %s started (%v), want it to fail", given, err)
		}
	}

	t.Run("a folder", func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "project")
		if err := os.Mkdir(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		refused(t, folder)
		if got := modeOf(t, folder); got != 0o755 {
			t.Errorf("the folder is %v, want 0755", got)
		}
	})
	t.Run("a file that is no database", func(t *testing.T) {
		notes := filepath.Join(t.TempDir(), "notes.txt")
		readableFile(t, notes)
		if err := os.WriteFile(notes, []byte("shopping: bread, and nothing SQLite reads as its own\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		refused(t, notes)
		if got := modeOf(t, notes); got != 0o644 {
			t.Errorf("the file is %v, want 0644", got)
		}
	})
	t.Run("files named like side files beside a link", func(t *testing.T) {
		database, link := filepath.Join(t.TempDir(), "bus.db"), filepath.Join(t.TempDir(), "link.db")
		readableFile(t, database)
		if err := os.Truncate(database, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(database, link); err != nil {
			t.Skipf("no links here: %v", err)
		}
		others := []string{link + "-wal", link + "-shm", link + "-journal"}
		for _, path := range others {
			readableFile(t, path)
		}
		serveHere(t, false, "--db", link)
		if got := modeOf(t, database); got != 0o600 {
			t.Errorf("the database is %v, want 0600", got)
		}
		for _, path := range others {
			if got := modeOf(t, path); got != 0o644 {
				t.Errorf("%s is %v, want 0644", filepath.Base(path), got)
			}
		}
	})
}
