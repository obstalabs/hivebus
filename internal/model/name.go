package model

// WO-516@v1: agents copy the names of participants, agents, sessions and channels into commands, so a name holds only
// letters, digits and . _ - / : @, none of which a shell reads as more than text, and starts with a letter or digit, so
// that no command reads it as an option. Released clients and NeuroRouter create names of this form.

// NameRule says what a name may hold, for refusals.
// WO-516@v1: said wherever a name is refused
const NameRule = "use A-Z a-z 0-9 . _ - / : @, starting with a letter or digit"

// ValidName reports whether a name keeps the rule. Its length is bounded where it is stored.
// WO-516@v1: the one rule for what is stored and for what is printed
func ValidName(name string) bool {
	for i := range len(name) {
		switch c := name[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case i > 0 && (c == '.' || c == '_' || c == '-' || c == '/' || c == ':' || c == '@'):
		default:
			return false
		}
	}
	return name != ""
}
