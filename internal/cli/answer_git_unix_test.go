//go:build unix

package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// WO-481@v1: a file taken over as data is a regular file of a bounded size; a pipe or a device holds nothing up and
// nothing in a file reaches the error.
func TestAnswerRefusesDataFilesThatAreNotOrdinary(t *testing.T) {
	s := &sandbox{t: t, root: gitSandbox(t)}
	pipe := func(path string) {
		remove(t, path)
		mustMkdir(t, filepath.Dir(path))
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const marker = "a-line-that-must-not-appear"

	cases := map[string]func() string{
		"a pipe as info/exclude": func() string {
			r := s.repo()
			pipe(r + "/.git/info/exclude")
			return r
		},
		"a pipe as .gitmodules": func() string {
			r := s.repo()
			pipe(r + "/.gitmodules")
			return r
		},
		"a device as the excludes file": func() string {
			r := s.repo()
			gitIn(t, r, "config", "core.excludesfile", "/dev/zero")
			return r
		},
		"an oversized attributes file": func() string {
			r := s.repo()
			put(t, r+"/.git/info/attributes", "# "+marker+"\n")
			if err := os.Truncate(r+"/.git/info/attributes", dataFileSizeLimit+1); err != nil {
				t.Fatal(err)
			}
			return r
		},
		"a pipe as a shared index": func() string {
			r := s.repo()
			gitIn(t, r, "update-index", "--split-index")
			// WO-518@v1: only the shared part the index names is read
			pipe(gitIn(t, r, "rev-parse", "--path-format=absolute", "--shared-index-path"))
			return r
		},
	}
	for name, build := range cases {
		path := build()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		started := time.Now()
		_, err := workTreeDirty(ctx, path)
		cancel()
		if !errors.Is(err, errRepositoryData) {
			t.Errorf("%s: err = %v, want the data refusal", name, err)
		}
		if err != nil && strings.Contains(err.Error(), marker) {
			t.Errorf("%s: the error quotes the file: %v", name, err)
		}
		if took := time.Since(started); took > 15*time.Second {
			t.Errorf("%s: took %v", name, took)
		}
	}
}
