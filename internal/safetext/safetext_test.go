package safetext

import (
	"encoding/json"
	"testing"
	"unicode"
)

// Characters a terminal acts on or that show nothing: a control, C1, direction, zero-width, tag, variation
// selector, Hangul filler, line separator.
const hostile = "\x1b\u009b\u202e\u200b\U000E0061\U000E0101\u3164\u034f\u2028"

// WO-485@v1: line shows every hidden character
func TestLineShowsEveryHiddenCharacter(t *testing.T) {
	cases := map[string]string{
		"plain text: zoë, 日本, ✓": "plain text: zoë, 日本, ✓",
		"a\nb\rc\td":             `a\nb\rc\td`,
		"\x1b[2J":                `\u001b[2J`,
		"\u009b\u202e":           `\u009b\u202e`,
		"\U000E0061":             `\udb40\udc61`,
		"a\x9bb\xffc":            `a\x9bb\xffc`,
		"\u007f":                 `\u007f`,
	}
	for in, want := range cases {
		if got := Line(in); got != want {
			t.Errorf("Line(%q) = %q, want %q", in, got, want)
		}
	}
	for _, r := range Line(hostile) {
		if r != '\\' && hidden(r) {
			t.Errorf("Line left %U", r)
		}
	}
}

// WO-485@v1: JSON keeps the decoded value and leaves nothing hidden in the bytes; indentation stays.
func TestJSONKeepsTheValue(t *testing.T) {
	value := map[string]string{"body": "x" + hostile + "y\n\tz", "plain": "zoë ✓"}
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	shown := JSON(append(encoded, '\n'))
	for _, r := range string(shown) {
		if r != '\n' && r != '\t' && hidden(r) {
			t.Errorf("JSON left %U", r)
		}
	}
	var decoded map[string]string
	if err := json.Unmarshal(shown, &decoded); err != nil {
		t.Fatalf("not JSON any more: %v\n%s", err, shown)
	}
	if decoded["body"] != value["body"] || decoded["plain"] != value["plain"] {
		t.Errorf("decoded %q, want %q", decoded, value)
	}
	// Bytes that are not UTF-8, which a passed-through value may hold, decode as they did.
	raw := []byte("{\"a\":\"x\x9by\"}")
	var before, after map[string]string
	if err := json.Unmarshal(raw, &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(JSON(raw), &after); err != nil || after["a"] != before["a"] {
		t.Errorf("invalid bytes: %q, %v; want %q", after["a"], err, before["a"])
	}
}

// WO-485@v1: Every format, control and invisible character is hidden; printable text is not.
func TestHiddenCoversTheTables(t *testing.T) {
	for _, table := range []*unicode.RangeTable{unicode.Cc, unicode.Cf, unicode.Variation_Selector,
		unicode.Other_Default_Ignorable_Code_Point} {
		for r := rune(0); r <= unicode.MaxRune; r++ {
			if unicode.Is(table, r) && !hidden(r) {
				t.Fatalf("%U is not hidden", r)
			}
		}
	}
	for _, r := range "abc XYZ 0-9 .,:;!?'\"()[]{}<>/\\|_+=*&^%$#@~` é ü ñ 中 ✓ €" {
		if hidden(r) {
			t.Errorf("%U is hidden", r)
		}
	}
}
