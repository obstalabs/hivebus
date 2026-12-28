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
	// WO-520@v1: a host with perhaps a port: a name, an IPv4 address or an IPv6 one in brackets
	remoteHost = regexp.MustCompile(`^(?:[\p{L}\p{N}._\-]+|\[[\p{L}\p{N}:.%]+\])(?::[0-9]*)?$`)
	// WO-520@v1: a name that reads as a host: with a dot, "localhost" or an address in brackets, with perhaps a port
	remoteNamedHost = regexp.MustCompile(
		`^(?:localhost|\[[\p{L}\p{N}:.%]+\]|[\p{L}\p{N}_\-]*\.[\p{L}\p{N}._\-]*)(?::[0-9]*)?$`)
	// WO-520@v1: a host that cannot be "user:password": a name without a port, or "localhost" or an IP address
	remoteClearHost = regexp.MustCompile(`^(?:(?:localhost|\[[\p{L}\p{N}:.%]+\]|[0-9]+(?:\.[0-9]+){3})(?::[0-9]*)?|` +
		`[\p{L}\p{N}_\-]*\.[\p{L}\p{N}._\-]*)$`)
	// WO-520@v1: what git takes for the part before "://"
	remoteScheme = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9+.\-]*$`)
	remoteDigits = regexp.MustCompile(`^[0-9]*$`)
)

// WO-520@v1: stands for an address whose user part cannot be told from the rest; it matches no address
const unreadableRemote = "(unreadable address)"

// WO-478@v2: a remote address without its user part, so that a password or token kept in it never goes into an
// answer, a log or a thread. Every spelling git takes is covered: URLs, user@host:path and transport::address.
// A password holding "/", "?" or "#" goes with the user part; a query goes too. A helper that runs a command has no
// address to keep, and nothing of it is returned.
// WO-520@v1: the user part stands before the host, so an "@" in a path stays; git takes any number of slashes after
// "://". Where the two cannot be told apart, nothing is guessed.
func withoutUserPart(raw string) string {
	value := strings.TrimSpace(raw)
	// WO-520@v3: the prefixes are counted and cut off once; joining them one by one took the square of their length
	taken := 0
	for prefix := remoteHelperPrefix.FindString(value); prefix != ""; prefix = remoteHelperPrefix.FindString(value[taken:]) {
		taken += len(prefix)
	}
	helpers, value := value[:taken], value[taken:]
	if helpers != "" && strings.ContainsAny(value, " \t\n") {
		return ""
	}

	scheme, rest, isURL := strings.Cut(value, "://")
	if !isURL || !remoteScheme.MatchString(scheme) {
		// WO-520@v2: a leading "." or "~" makes a path only as git reads it, with no ":" before the first "/"
		head, _ := splitAtPath(value)
		dotPath := (strings.HasPrefix(value, ".") || strings.HasPrefix(value, "~")) && !strings.Contains(head, ":")
		if strings.HasPrefix(value, "/") || dotPath ||
			remoteDrivePath.MatchString(value) {
			return helpers + value
		}
		without := withoutScpUser
		if helpers != "" {
			without = withoutAuthorityUser // the helper reads it: curl takes user:password@host/path
		}
		kept, clear := without(value)
		if !clear {
			return unreadableRemote
		}
		return helpers + kept
	}
	// WO-520@v3: after "?" or "#" in these, host, path and user part are read in more than one way, so none is guessed
	switch strings.ToLower(scheme) {
	case "http", "https", "ssh", "file", "git", "git+ssh", "ssh+git":
		if strings.ContainsAny(rest, "?#") {
			return unreadableRemote
		}
	}
	if strings.EqualFold(scheme, "file") && strings.HasPrefix(rest, "/") { // no host, so no user part: file:///path
		return helpers + value
	}
	if strings.Contains(rest, "@") {
		rest = strings.TrimLeft(rest, "/") // WO-520@v1
	}
	kept, clear := withoutAuthorityUser(rest)
	if !clear {
		return unreadableRemote
	}
	return helpers + scheme + "://" + kept
}

// WO-520@v1: host and path without the user part before the host, and without query or fragment
func withoutAuthorityUser(text string) (string, bool) {
	head, path := splitAtPath(text)
	// "?" or "#" after a host starts the query, and an "@" in a query ends no user part
	if cut := strings.IndexAny(head, "?#"); cut >= 0 && strings.Contains(head[cut:], "@") {
		switch before := head[:cut]; {
		case remoteClearHost.MatchString(before):
			return before, true
		// WO-520@v2: also behind a user part, where the "@" further on would name another host
		case remoteNamedHost.MatchString(before[strings.LastIndex(before, "@")+1:]):
			return "", false
		}
	}
	at := strings.LastIndex(head, "@")
	head = head[at+1:]
	switch {
	case at >= 0:
		// an "@" in the path too: clear only after a name that reads as a host
		if beforeQuery, _ := splitAtQuery(path); strings.Contains(beforeQuery, "@") && !remoteNamedHost.MatchString(head) {
			return "", false
		}
	case strings.Contains(path, "@") && !remoteClearHost.MatchString(head):
		// A user name, ":" and the start of a password holding "/", or nothing clear: digits could be a port.
		name, rest, found := strings.Cut(head, ":")
		if !found || strings.HasPrefix(head, "[") || remoteNamedHost.MatchString(name) || remoteDigits.MatchString(rest) {
			return "", false
		}
		head, path = splitAtPath(text[strings.LastIndex(text, "@")+1:])
		at = 0
	}
	if host, query := splitAtQuery(head); query != "" {
		head, path = host, ""
	}
	if at >= 0 && !remoteHost.MatchString(head) {
		return "", false
	}
	path, _ = splitAtQuery(path)
	return head + path, true
}

// WO-520@v1: what stands before the first "/", and the rest
func splitAtPath(text string) (string, string) {
	if slash := strings.IndexByte(text, '/'); slash >= 0 {
		return text[:slash], text[slash:]
	}
	return text, ""
}

// WO-520@v1: what stands before a query or a fragment, and the rest
func splitAtQuery(text string) (string, string) {
	if mark := strings.IndexAny(text, "?#"); mark >= 0 {
		return text[:mark], text[mark:]
	}
	return text, ""
}

// WO-520@v1: user@host:path without its user part
func withoutScpUser(value string) (string, bool) {
	head, _ := splitAtPath(value)
	if at := strings.LastIndex(head, "@"); at >= 0 {
		// git reads host.example:x@other:path as a path on host.example
		if name, _, found := strings.Cut(head[:at], ":"); found && remoteNamedHost.MatchString(name) {
			return "", false
		}
		value = value[at+1:]
		head, _ = splitAtPath(value)
	}
	at := strings.LastIndex(value, "@")
	if at < 0 || !strings.Contains(value, ":") {
		return value, true // without ":" git reads no server, so this is a place on disk
	}
	// an "@" after the first "/" belongs to a path only behind a name that reads as a host
	// (and with no "@host:path" further on, which would be the end of a user part)
	name, _, _ := strings.Cut(head, ":")
	if remoteNamedHost.MatchString(name) && !strings.Contains(value[strings.Index(value, "@"):], ":") {
		return value, true
	}
	return "", false
}
