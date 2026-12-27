package cli

import (
	"strings"
	"testing"
)

// WO-478@v2: every spelling git takes loses its user part, and addresses without one are unchanged
func TestWithoutUserPart(t *testing.T) {
	const s = remoteSecret
	cases := map[string]string{
		"https://someone:" + s + "@host/org/repo.git": "https://host/org/repo.git",
		"https://" + s + "@host/org/repo":             "https://host/org/repo",
		"ssh://git:" + s + "?x@host/org/repo":         "ssh://host/org/repo",
		"ssh://git:" + s + "#x@host:22/org/repo":      "ssh://host:22/org/repo",
		"https://u:" + s + "/pa#ss?wd@host/x":         "https://host/x",
		"https://u:" + s + "@middle@host/x":           "https://host/x",
		"https://host/x?access_token=" + s:            "https://host/x",
		"git@github.com:org/repo.git":                 "github.com:org/repo.git",
		"user:" + s + "@host:org/repo":                "host:org/repo",
		"https::" + s + "@host/x":                     "https::host/x",
		"https::user:" + s + "@host/x":                "https::host/x",
		"ssh::user:" + s + "@host/x":                  "ssh::host/x",
		"foo::user:" + s + "@host/x":                  "foo::host/x",
		"https::https://user:" + s + "@host/x":        "https::https://host/x",
		"fd::user:" + s + "@host":                     "fd::host",
		"ext::sh -c 'fetch " + s + "' %S":             "",
		"  https://" + s + "@host/x  ":                "https://host/x",

		"https://host/org/repo.git":   "https://host/org/repo.git",
		"https://[::1]:8443/org/repo": "https://[::1]:8443/org/repo",
		"host:org/repo":               "host:org/repo",
		"/srv/git/a@b/repo.git":       "/srv/git/a@b/repo.git",
		"./a@b":                       "./a@b",
		"~/a@b/repo":                  "~/a@b/repo",
		`C:\work\a@b\repo`:            `C:\work\a@b\repo`,
		"file:///srv/a@b/repo":        "file:///srv/a@b/repo",
		"":                            "",
	}
	for raw, want := range cases {
		got := withoutUserPart(raw)
		if got != want {
			t.Errorf("withoutUserPart(%q) = %q, want %q", raw, got, want)
		}
		if strings.Contains(got, s) {
			t.Errorf("withoutUserPart(%q) kept the secret: %q", raw, got)
		}
	}
}

// WO-478@v2: one repository matches itself however its user part is spelled
func TestRemoteCheckIgnoresUserParts(t *testing.T) {
	for _, pair := range [][2]string{
		{"git@host:org/repo.git", "host:org/repo.git"},
		{"https://u:" + remoteSecret + "@host/org/repo", "https://host/org/repo.git"},
		{"ssh://git@host/org/repo", "host:org/repo"},
		{"https::" + remoteSecret + "@host/x", "https::host/x"},
	} {
		for _, order := range [][2]string{pair, {pair[1], pair[0]}} {
			check, err := verifyRepoStatusRemote("", order[0], order[1])
			if err != nil || check != askRemoteCheckMatch {
				t.Errorf("expected %q, signed %q: %q, %v; want a match", order[0], order[1], check, err)
			}
		}
	}
	if check, err := verifyRepoStatusRemote("", "ext::sh -c one", "ext::sh -c two"); err == nil {
		t.Errorf("two different helper commands: %q, want a mismatch", check)
	}
}
