// Package safetext shows text from other parties without letting it act on a terminal or a log.
package safetext

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// WO-485@v1: whether a terminal acts on a character or shows nothing for it: controls, format characters, line and
// paragraph separators, variation selectors and the other invisible code points.
func hidden(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Variation_Selector,
		unicode.Other_Default_Ignorable_Code_Point)
}

// Line returns s as one line with nothing hidden: each hidden character, line breaks and tabs included, becomes an
// escape, and a byte that is not UTF-8 is written as \xHH. Other text is unchanged.
// WO-485@v1: text from another party stays on one visible line
func Line(s string) string {
	return escape(s, false)
}

// JSON escapes, in encoded JSON, the hidden characters encoding/json writes as they are. The decoded values do not
// change. Line breaks and tabs stay: they are the indentation, and encoded strings never hold them.
// WO-485@v1: hidden characters are escaped without changing any value
func JSON(data []byte) []byte {
	return []byte(escape(string(data), true))
}

// WO-485@v1: the one escaping, for a line of text or for encoded JSON
func escape(s string, asJSON bool) string {
	var shown strings.Builder
	shown.Grow(len(s))
	for at := 0; at < len(s); {
		r, size := utf8.DecodeRuneInString(s[at:])
		switch {
		case r == utf8.RuneError && size == 1 && asJSON:
			shown.WriteString(`\ufffd`) // what a decoder makes of such a byte
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&shown, `\x%02x`, s[at])
		case !hidden(r) || asJSON && (r == '\n' || r == '\t'):
			shown.WriteRune(r)
		case r == '\n':
			shown.WriteString(`\n`)
		case r == '\r':
			shown.WriteString(`\r`)
		case r == '\t':
			shown.WriteString(`\t`)
		case r > 0xFFFF:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&shown, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&shown, `\u%04x`, r)
		}
		at += size
	}
	return shown.String()
}
