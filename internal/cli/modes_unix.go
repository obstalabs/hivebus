//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// WO-487@v1: the database and artifacts hold what agents say to each other, so other users of the computer get no
// access. keepPrivate takes others' access from database files an earlier version left readable, and says what it
// leaves as it is.
// WO-522@v4: it runs once the database has opened, so nothing is changed for a --db that is not one.
func keepPrivate(dbPath string, artifactFolders ...string) []string {
	var notes []string
	// WO-522@v4: SQLite keeps the side files beside the file a link points to, and only those are its own
	beside := dbPath
	if info, err := os.Lstat(dbPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, err := filepath.EvalSymlinks(dbPath); err == nil {
			beside = target
		}
	}
	// WO-522@v4: a regular file only, never a folder or a device
	var files []string
	if info, err := os.Stat(dbPath); err == nil && info.Mode().IsRegular() {
		files = append(files, dbPath)
	}
	// WO-522@v3: SQLite makes no link there, so one is not its side file and what it points to is not ours to change
	for _, path := range []string{beside + "-wal", beside + "-shm", beside + "-journal"} {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
			files = append(files, path)
		}
	}
	for _, path := range files {
		if note := tighten(path); note != "" {
			notes = append(notes, note)
		}
	}
	// WO-522@v5: a folder is only reported: changing what a path leads to can change what is not the bus's own
	for _, folder := range artifactFolders {
		info, err := os.Stat(folder)
		if err == nil && info.IsDir() && info.Mode().Perm()&0o077 != 0 {
			notes = append(notes, fmt.Sprintf("note: others can use the artifact folder %q (mode %04o), which is "+
				"not changed; if that is not meant, run chmod go= on it", folder, info.Mode().Perm()))
		}
	}
	return notes
}

// WO-487@v1: takes group and others' access from one file of this user. One others may write may be shared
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
