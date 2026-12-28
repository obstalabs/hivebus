package cli

import (
	"context"
	"strings"
	"testing"
)

// WO-520@v1: what is reported for an address that cannot be read clearly
const unclearAddress = "(unreadable address)"

// WO-520@v1: git takes any number of slashes after "://", and none of them keeps a user part
func TestWithoutUserPartWithExtraSlashes(t *testing.T) {
	for _, scheme := range []string{"http", "https", "ssh", "git"} {
		for _, slashes := range []string{"//", "///", "////"} {
			raw := scheme + ":" + slashes + "user:" + remoteSecret + "@host.example/x"
			if got := withoutUserPart(raw); got != scheme+"://host.example/x" {
				t.Errorf("withoutUserPart(%q) = %q", raw, got)
			}
		}
	}
}

// WO-520@v1: an "@" in a path does not end a user part, and such an address is not the server named after it
func TestAtInAPathIsNoUserPart(t *testing.T) {
	cases := map[string]string{
		"https://evil.example/x@github.com/org/repo":        "https://evil.example/x@github.com/org/repo",
		"https://10.0.0.1:8443/a@b":                         "https://10.0.0.1:8443/a@b",
		"https://[::1]:8443/a@b":                            "https://[::1]:8443/a@b",
		"http://localhost:8080/a@b":                         "http://localhost:8080/a@b",
		"http://localhost/a@b":                              "http://localhost/a@b",
		"file://localhost/a@b":                              "file://localhost/a@b",
		"ssh://git@host.example:2222/home/a@b/repo":         "ssh://host.example:2222/home/a@b/repo",
		"https://u:" + remoteSecret + "@host.example/a@b":   "https://host.example/a@b",
		"https://host.example/x?y=a@b":                      unreadableRemote,
		"https://evil.example?@github.com/org/repo":         unreadableRemote,
		"https://evil.example#@github.com/org/repo":         unreadableRemote,
		"evil.example/x@github.com/org/repo":                "evil.example/x@github.com/org/repo",
		"evil/x@github.com/org/repo":                        "evil/x@github.com/org/repo",
		"evil.example:dir/x@github.com/org/repo":            "evil.example:dir/x@github.com/org/repo",
		"host.example:org/a@b":                              "host.example:org/a@b",
		"git@host.example:org/a@b":                          "host.example:org/a@b",
		"https::https://evil.example/x@github.com/org/repo": "https::https://evil.example/x@github.com/org/repo",
	}
	for raw, want := range cases {
		if got := withoutUserPart(raw); got != want {
			t.Errorf("withoutUserPart(%q) = %q, want %q", raw, got, want)
		}
		if !strings.Contains(raw, "github.com") {
			continue
		}
		for _, expected := range []string{"https://github.com/org/repo", "git@github.com:org/repo"} {
			if check, _ := verifyRepoStatusRemote("", expected, raw); check == askRemoteCheckMatch {
				t.Errorf("%q matches %q", raw, expected)
			}
		}
	}
}

// WO-520@v1: where the user part cannot be told from the rest, nothing is guessed and nothing matches
func TestUnclearAddressIsNotGuessed(t *testing.T) {
	for _, raw := range []string{
		"https://" + remoteSecret + "/pa@github.com/org/repo",
		"https://u:12/" + remoteSecret + "@host.example/x",
		"https://john.doe:12/" + remoteSecret + "@host.example/x",
		"https://john.doe:12?" + remoteSecret + "@host.example/x",
		"https://john.doe:" + remoteSecret + "/pa@host.example/x",
		"https://u:" + remoteSecret + "@rest/pa@host.example/x",
		"https://host.example:8443/a@b",
		"https://evil.example:x/@github.com/org/repo",
		"evil.example:x@github.com:org/repo",
		"evil.example:x@github.com/org/repo",
		"evil.example:dir/x@github.com:org/repo",
		"alias:org/a@b",
		"user:" + remoteSecret + "/pa@host.example:org/repo",
		remoteSecret + "/pa@host.example:org/repo",
		"ht tp://u:" + remoteSecret + "@host.example/x",
	} {
		if got := withoutUserPart(raw); got != unclearAddress {
			t.Errorf("withoutUserPart(%q) = %q, want %q", raw, got, unclearAddress)
		}
		for _, expected := range []string{"https://github.com/org/repo", "git@github.com:org/repo", raw} {
			check, err := verifyRepoStatusRemote("", expected, raw)
			if check == askRemoteCheckMatch || err == nil || strings.Contains(err.Error(), remoteSecret) {
				t.Errorf("expected %q, signed %q: %q, %v", expected, raw, check, err)
			}
		}
	}
}

// WO-520@v1: a password that holds "/" still goes with the user part
func TestAPasswordHoldingASlashIsStillRemoved(t *testing.T) {
	cases := map[string]string{
		"https://u:" + remoteSecret + "/pa@host.example/x":   "https://host.example/x",
		"https:///u:" + remoteSecret + "/pa@host.example/x":  "https://host.example/x",
		"https://u:12?" + remoteSecret + "@host.example/x":   unreadableRemote,
		"https::user:" + remoteSecret + "/pa@host.example/x": "https::host.example/x",
		"user:" + remoteSecret + "@host.example:org/repo":    "host.example:org/repo",
		"user:" + remoteSecret + "@host:org/repo://x":        "host:org/repo://x",
	}
	for raw, want := range cases {
		if got := withoutUserPart(raw); got != want {
			t.Errorf("withoutUserPart(%q) = %q, want %q", raw, got, want)
		}
	}
}

// WO-520@v1: every combination of spelling, user part, password shape, host and path, none of which shows
func TestNoSpellingShowsThePassword(t *testing.T) {
	const s = remoteSecret
	check := func(raw string) {
		if got := withoutUserPart(raw); strings.Contains(got, s) {
			t.Errorf("withoutUserPart(%q) = %q", raw, got)
		}
	}
	users := []string{"", "u:", "john.doe:"}
	paths := []string{"", "/x", "/a@b", "/x?y=1"}
	for _, prefix := range []string{
		"https://", "https:///", "https:////", "ssh://", "https::https://", "https::https:///", "https::",
	} {
		for _, password := range []string{s, s + "/pa", "12/" + s, "pa/" + s, s + "?x", "12?" + s, s + "#x", "12#" + s, s + "@x"} {
			for _, host := range []string{"host.example", "host", "host.example:8443", "localhost:8080", "10.0.0.1"} {
				for _, user := range users {
					for _, path := range paths {
						check(prefix + user + password + "@" + host + path)
					}
				}
			}
		}
	}
	// user@host:path: git has no password there, and one written anyway is not shown either
	for _, password := range []string{s, s + "@x", s + "?x", s + "#x", s + "/pa", "12/" + s} {
		for _, host := range []string{"host.example", "host"} {
			for _, user := range users[1:] {
				for _, path := range []string{"org/repo", "org/a@b"} {
					check(user + password + "@" + host + ":" + path)
				}
			}
		}
	}
}

// WO-520@v1: what is printed is left as it is when read a second time
func TestReadingAnAddressTwiceChangesNothing(t *testing.T) {
	for _, raw := range []string{
		"https://u:" + remoteSecret + "@host.example/a@b",
		"https://evil.example?@github.com/org/repo",
		"evil/x@github.com/org/repo",
		"alias:org/a@b",
		"https::user@host.example/x",
		"ssh:////u@host.example:22/x",
	} {
		once := withoutUserPart(raw)
		if twice := withoutUserPart(once); twice != once {
			t.Errorf("%q: %q, then %q", raw, once, twice)
		}
	}
}

// WO-520@v1: neither the answer nor what ask prints holds a password, however many slashes the address has
func TestAnswerAndAskKeepNoPasswordWithExtraSlashes(t *testing.T) {
	for _, slashes := range []string{"//", "///", "////"} {
		address := "https:" + slashes + "user:" + remoteSecret + "@host.example/x"
		repo := t.TempDir()
		runGitTestCommand(t, repo, "init", "-q")
		runGitTestCommand(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q",
			"--allow-empty", "-m", "first")
		runGitTestCommand(t, repo, "config", "remote.origin.url", address)

		facts, err := gitRepoStatusResolver{}.ResolveRepoStatus(context.Background(), repoStatusRequest{RepoPath: repo})
		if err != nil {
			t.Fatalf("%s: %v", slashes, err)
		}
		if facts.Remote != "https://host.example/x" {
			t.Errorf("%s: the answer's remote is %q", slashes, facts.Remote)
		}
		if printed := printedExchange(t, `{"remote":"`+address+`"}`); strings.Contains(printed, remoteSecret) {
			t.Errorf("%s: ask printed the password:\n%s", slashes, printed)
		}
	}
}
