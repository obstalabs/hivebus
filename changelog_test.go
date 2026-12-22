package hivebus_test

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// WO-216@v3: each shape is one kind of line the changelog may hold; anything else is a slip.
var (
	// WO-216@v3: a version heading is what the release step looks its notes up by.
	versionLine = regexp.MustCompile(`^## \[(Unreleased\]|\d+\.\d+\.\d+\] - \d{4}-\d{2}-\d{2})$`)
	// WO-216@v3: only the Keep a Changelog categories, so a typo does not start a new one.
	categoryLine = regexp.MustCompile(`^### (Added|Changed|Deprecated|Removed|Fixed|Security)$`)
	// WO-216@v3: an entry opens with plain text or code, not with other markup.
	entryLine = regexp.MustCompile("^- [\\p{L}\\d`]")
	// WO-216@v3: exactly two spaces keep a wrapped line inside its entry.
	continuationLine = regexp.MustCompile("^  [\\p{L}\\d`]")
	// WO-216@v3: the citation closes the entry, so every change traces to a work order.
	citationEnd = regexp.MustCompile(` \(hivebus/WO-\d+(, hivebus/WO-\d+)*\)$`)
)

// WO-216@v3: returns the first offending line and why, or 0; over a string, so cases need no files.
func changelogProblem(text string) (int, string) {
	// WO-216@v3: the open entry and its first line; 0 means no entry is open.
	start, entry := 0, ""
	// WO-216@v3: the added newline gives a blank last line, which closes the last entry.
	for i, line := range strings.Split(text+"\n", "\n") {
		switch {
		case i == 0 && line == "# Changelog", i > 0 && line == "":
		case versionLine.MatchString(line), categoryLine.MatchString(line), entryLine.MatchString(line):
		case start != 0 && continuationLine.MatchString(line):
			// WO-216@v3: joined with one space, so a citation may wrap.
			entry += line[1:]
			continue
		default:
			return i + 1, "not a title, blank, version, category, entry or continuation line"
		}
		// WO-216@v3: any other line ends the entry, which is when its citation is due.
		if start != 0 && !citationEnd.MatchString(entry) {
			return start, "entry does not end with (hivebus/WO-N)"
		}
		start = 0
		if entryLine.MatchString(line) {
			start, entry = i+1, line
		}
	}
	return 0, ""
}

// WO-216@v3: one case per refusal, so loosening the rule turns a named case red.
func TestChangelogRule(t *testing.T) {
	// WO-216@v3: bodies follow this valid opening, so their first line is line 6.
	const head = "# Changelog\n\n## [Unreleased]\n\n### Added\n"
	// WO-216@v3: want is the offending line; 0 means the text is accepted.
	cases := []struct {
		name, text string
		want       int
	}{
		{"accepted", head + "\n- Add x (hivebus/WO-1)\n- `y` wraps\n  2 lines (hivebus/WO-2, hivebus/WO-3)\n\n## [1.2.3] - 2026-01-02\n", 0},
		{"citation wraps", head + "- Add x (hivebus/WO-1,\n  hivebus/WO-2)\n", 0},
		{"bad title", "# Changes\n", 1},
		{"undated version", "# Changelog\n\n## [1.2.3]\n", 3},
		{"text after unreleased", "# Changelog\n\n## [Unreleased] soon\n", 3},
		{"unknown heading", "# Changelog\n\n### Improved\n", 3},
		{"star bullet", head + "* Add x (hivebus/WO-1)\n", 6},
		{"plus bullet", head + "+ Add x (hivebus/WO-1)\n", 6},
		{"nested bullet", head + "- Add x\n  - y (hivebus/WO-1)\n", 7},
		{"four-space indent", head + "- Add x\n    y (hivebus/WO-1)\n", 7},
		{"continuation without entry", head + "  y (hivebus/WO-1)\n", 6},
		{"entry opens with markup", head + "- **x** (hivebus/WO-1)\n", 6},
		{"continuation opens with markup", head + "- Add x\n  > y (hivebus/WO-1)\n", 7},
		{"code fence", head + "```\n", 6},
		{"html comment", head + "<!-- x -->\n", 6},
		{"uncited entry", head + "- Add x\n- Add y (hivebus/WO-1)\n", 6},
		{"uncited last entry", head + "- Add x (hivebus/WO-1)\n- Add y", 7},
		{"citation not at the end", head + "- Add x (hivebus/WO-1) and y\n", 6},
	}
	for _, tc := range cases {
		// WO-216@v3: the line number is asserted because it is what the author acts on.
		t.Run(tc.name, func(t *testing.T) {
			if got, why := changelogProblem(tc.text); got != tc.want {
				t.Errorf("line = %d (%s), want %d", got, why, tc.want)
			}
		})
	}
}

// WO-216@v3: holds the real file to the rule wherever `make test` runs.
func TestChangelogFile(t *testing.T) {
	text, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	if line, why := changelogProblem(string(text)); line != 0 {
		t.Errorf("CHANGELOG.md:%d: %s", line, why)
	}
}
