package cli

import (
	"regexp"
	"strings"
)

var (
	// WO-478@v2: "transport::" in front of an address names a git remote helper.
	remoteHelperPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*::`)
	// WO-478@v2: a Windows drive path, which is a place on disk and not a remote with a user.
	remoteDrivePath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// WO-478@v2: a remote address without its user part, so that a password or token kept in it never goes into an
// answer, a log or a thread. Every spelling git takes is covered: URLs, user@host:path and transport::address.
// The last "@" ends the user part, so a password holding "/", "?" or "#" goes with it; a query goes too. A helper
// that runs a command has no address to keep, and nothing of it is returned.
func withoutUserPart(raw string) string {
	value := strings.TrimSpace(raw)
	helpers := ""
	for prefix := remoteHelperPrefix.FindString(value); prefix != ""; prefix = remoteHelperPrefix.FindString(value) {
		helpers += prefix
		value = value[len(prefix):]
	}
	if helpers != "" && strings.ContainsAny(value, " \t\n") {
		return ""
	}

	scheme, rest, isURL := strings.Cut(value, "://")
	if !isURL {
		if strings.HasPrefix(value, "/") || strings.HasPrefix(value, ".") || strings.HasPrefix(value, "~") ||
			remoteDrivePath.MatchString(value) {
			return helpers + value
		}
		return helpers + value[strings.LastIndex(value, "@")+1:]
	}
	if strings.HasPrefix(rest, "/") { // no host, so no user part: file:///path
		return helpers + value
	}
	rest = rest[strings.LastIndex(rest, "@")+1:]
	if end := strings.IndexAny(rest, "?#"); end >= 0 {
		rest = rest[:end]
	}
	return helpers + scheme + "://" + rest
}
