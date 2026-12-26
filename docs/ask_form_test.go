package docs

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// WO-490@v1: no document shows `ask` without --server or --offline
func TestNoDocumentShowsAskWithNowhereToSend(t *testing.T) {
	paths := []string{"../README.md"}
	if err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".md") {
			paths = append(paths, path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	fenced := regexp.MustCompile("(?ms)^[\t ]*```[a-z]*\n(.*?)^[\t ]*```")
	command := regexp.MustCompile(`(^|[|;&]\s*|\$\s*)(\./)?(bin/)?hivebus ask(\s|$)`)
	shown := 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, block := range fenced.FindAllStringSubmatch(string(data), -1) {
			joined := regexp.MustCompile(`\\\n\s*`).ReplaceAllString(block[1], " ")
			for _, line := range strings.Split(joined, "\n") {
				if !command.MatchString(strings.TrimSpace(line)) {
					continue
				}
				shown++
				if !strings.Contains(line, "--server") && !strings.Contains(line, "--offline") {
					t.Errorf("%s shows %q", path, strings.TrimSpace(line))
				}
			}
		}
	}
	if shown == 0 {
		t.Error("control: no document shows ask at all")
	}
}
