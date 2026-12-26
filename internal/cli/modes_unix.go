//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// WO-487@v1: the database and artifacts hold what agents say to each other, so other users of the computer get no
// access. keepPrivate takes others' access from what an earlier version left readable, and says what it leaves as it
// is. It runs before the database is opened, so SQLite's side files take the database's mode.
func keepPrivate(dbPath, artifactsDir string) []string {
	var notes []string
	paths := []string{dbPath, dbPath + "-wal", dbPath + "-shm", dbPath + "-journal"}
	// WO-487@v1: the folders artifacts are kept in; the store follows no link below its root, so none is followed here
	shards, _ := os.ReadDir(artifactsDir)
	for _, shard := range shards {
		if shard.IsDir() && len(shard.Name()) == 2 {
			paths = append(paths, filepath.Join(artifactsDir, shard.Name()))
		}
	}
	for _, path := range paths {
		if note := tighten(path); note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

// WO-487@v1: takes group and others' access from one file or folder of this user. One others may write may be shared
// on purpose, and one of another user cannot be changed: both are only reported.
func tighten(path string) string {
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 == 0 {
		return ""
	}
	mode := info.Mode().Perm()
	owner, known := info.Sys().(*syscall.Stat_t)
	switch {
	case !known || int(owner.Uid) != os.Geteuid():
		return fmt.Sprintf("note: %q belongs to another user and others can use it (mode %04o)", path, mode)
	case mode&0o022 != 0:
		return fmt.Sprintf("note: others may write %q (mode %04o); if that is not meant, run chmod go= on it", path, mode)
	}
	if err := os.Chmod(path, info.Mode()&^0o077); err != nil {
		return fmt.Sprintf("note: others can read %q and it cannot be changed: %v", path, err)
	}
	return ""
}
