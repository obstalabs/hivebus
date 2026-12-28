package cli

import (
	"strings"
	"testing"
)

// WO-520@v2: a leading dot does not make name@host:path a place on disk, and a file address shows no query
func TestADotNameOrAFileQueryIsNotShown(t *testing.T) {
	const marker = "planted-marker"
	for _, remote := range []string{
		"." + marker + "@host.example:project/repo.git",
		"~" + marker + "@host.example:project/repo.git",
		"file:///srv/repo.git?q=" + marker,
		"file:///srv/repo.git#" + marker,
	} {
		if shown := withoutUserPart(remote); strings.Contains(shown, marker) {
			t.Errorf("%q is shown as %q", remote, shown)
		}
	}
	for _, kept := range []string{"./dir/a@b:c", "../x/repo.git", "~/x/repo.git", ".", "file:///srv/a@b/repo.git"} {
		if shown := withoutUserPart(kept); shown != kept {
			t.Errorf("%q is shown as %q, want it unchanged", kept, shown)
		}
	}
}

// WO-520@v2: an e-mail address in a query names no host
func TestAQueryNamesNoHost(t *testing.T) {
	for _, remote := range []string{
		"https://who@host.example/o/r.git?mail=x@other.example/z",
		"https://who@host.example?mail=x@other.example/z",
		"https://who@host.example#x@other.example/z",
		"ssh://who@host.example:22?mail=x@other.example/z",
	} {
		shown := withoutUserPart(remote)
		if shown != unreadableRemote && (!strings.Contains(shown, "host.example") || strings.Contains(shown, "other.example")) {
			t.Errorf("%q is shown as %q", remote, shown)
		}
	}
}
