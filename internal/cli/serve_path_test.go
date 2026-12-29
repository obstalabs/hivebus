package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// WO-488@v1: "link/.." in --db is read as the system reads it, for the database and the folder next to it alike
func TestTheArtifactsFolderIsNextToTheDatabaseThatIsOpened(t *testing.T) {
	if os.PathSeparator != '/' {
		t.Skip("Windows removes \"..\" by the text of the path itself")
	}
	base := t.TempDir()
	for _, dir := range []string{"launch", "team/sub"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(base, "team", "sub"), filepath.Join(base, "launch", "link")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	command := newServeCommand()
	command.SetArgs([]string{"--auth-disabled", "--listen", "127.0.0.1:0", "--db", base + "/launch/link/../events.db"})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	if err := command.ExecuteContext(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"events.db", "artifacts"} {
		if _, err := os.Stat(filepath.Join(base, "team", name)); err != nil {
			t.Error(err)
		}
		if _, err := os.Stat(filepath.Join(base, "launch", name)); err == nil {
			t.Errorf("%s was made in the folder that only the text names", name)
		}
	}
}
