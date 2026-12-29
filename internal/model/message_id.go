package model

// WO-483@v1: a reader acknowledges a message by putting its ID into a request path. These are the IDs every released
// client can put there and get back unchanged.

// WO-483@v1: NeuroRouter accepts IDs up to this length, and composes its own up to 161.
const MaxMessageIDLength = 200

// WO-483@v1: letters, digits and . _ : - only, at most MaxMessageIDLength of them, and neither "." nor "..", which
// a server reads as a step in the path.
func ValidMessageID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > MaxMessageIDLength {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}
