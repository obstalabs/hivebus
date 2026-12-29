package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// WO-481@v4: `answer` describes a repository it has no reason to trust. Git can run what a repository's own
// configuration names (a file-system monitor, hooks, a fetch for a missing object), so every call has the monitor and
// hooks off, no transport, and a small environment. The calls only read names: what commit, branch, remote and
// directory. Whether files changed is not asked, because telling it runs the filters a file needs.

// WO-481@v1: limits, so that a repository cannot make an answer take without end
const (
	// reading the repository for one answer; under the answerer's lease of two minutes even with a heartbeat not
	// quite due when it starts
	answerRepositoryTimeLimit = 90 * time.Second
	gitSafeDirectoryLimit     = 1000 // safe.directory entries taken from the caller's environment
)

// WO-481@v2: what one git call may print about a repository before the answer is refused; a variable for tests
var gitOutputLimit = 64 << 20

// WO-481@v4: older versions lack `branch --show-current`
const minimumGitVersion = "2.22"

// WO-481@v1: why an answer is refused; fixed words, which hold nothing read from a file
var (
	errRepositoryUnreadable = errors.New("git cannot read this repository")
	errRepositoryOwner      = errors.New("git refuses this repository as another user's; add it to safe.directory")
	errGitTooOld            = errors.New("git " + minimumGitVersion + " or newer is needed")
	errTooMuchOutput        = errors.New("git says more about this repository than an answer reads")
	errRepositoryChanged    = errors.New("the repository changed while it was read")
)

// WO-481@v1: what git is given from the caller's environment: where the user's own configuration is and what a
// program needs to run at all
var gitEnvironmentKept = []string{
	"PATH", "HOME", "XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
	"TMPDIR", "TMP", "TEMP", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA",
	"PROGRAMFILES", "SYSTEMDRIVE", "SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT",
}

// WO-481@v1: the environment every git call of `answer` gets. No transport is allowed, so nothing can be fetched.
func guardedGitEnvironment() []string {
	env := []string{
		"LC_ALL=C", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=", "GIT_TERMINAL_PROMPT=0",
	}
	for _, name := range gitEnvironmentKept {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+fromStartFolder(name, value))
		}
	}
	return append(env, callerSafeDirectories()...)
}

// WO-481@v2: git runs in the repository, so a relative place of the user's configuration would be a file of the
// repository's, whose commands would then be the user's. It is taken from the folder `answer` was started in.
func fromStartFolder(name, value string) string {
	switch name {
	case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "HOME", "XDG_CONFIG_HOME":
		if value != "" && !filepath.IsAbs(value) {
			if absolute, err := filepath.Abs(value); err == nil {
				return absolute
			}
		}
	}
	return value
}

// WO-481@v1: CI passes safe.directory to git through the environment. It comes from the caller and not from the
// repository, so those entries are kept, and nothing else from there.
func callerSafeDirectories() []string {
	count, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil || count <= 0 {
		return nil
	}
	var kept []string
	for i := range min(count, gitSafeDirectoryLimit) {
		if !strings.EqualFold(os.Getenv("GIT_CONFIG_KEY_"+strconv.Itoa(i)), "safe.directory") {
			continue
		}
		n := strconv.Itoa(len(kept) / 2)
		kept = append(kept, "GIT_CONFIG_KEY_"+n+"=safe.directory",
			"GIT_CONFIG_VALUE_"+n+"="+os.Getenv("GIT_CONFIG_VALUE_"+strconv.Itoa(i)))
	}
	if len(kept) == 0 {
		return nil
	}
	return append(kept, "GIT_CONFIG_COUNT="+strconv.Itoa(len(kept)/2))
}

// WO-481@v1: one git call with the settings no call on an untrusted repository runs without. An error carries what
// git was asked and how it ended, never what it printed, which can quote the repository's files.
func runGuardedGit(ctx context.Context, env []string, dir string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", append([]string{
		"-C", dir,
		// WO-481@v2: empty, not "false": git before 2.36 takes the value as the name of a program
		"-c", "core.fsmonitor=",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "safe.bareRepository=explicit",
	}, args...)...)
	command.Env = env
	command.WaitDelay = time.Second // a child that keeps the pipes open does not keep the answer waiting
	stdout, stderr := boundedBuffer{limit: gitOutputLimit}, boundedBuffer{limit: gitOutputLimit}
	command.Stdout, command.Stderr = &stdout, &stderr

	err := command.Run()
	if errors.Is(err, exec.ErrWaitDelay) && command.ProcessState.Success() {
		err = nil // git finished; only a child of it still held the pipe
	}
	switch {
	case ctx.Err() != nil:
		return nil, fmt.Errorf("git %s: %w", args[0], ctx.Err())
	case stdout.over || stderr.over: // WO-481@v2
		return nil, errTooMuchOutput
	case err == nil:
		return stdout.kept.Bytes(), nil
	case bytes.Contains(stderr.kept.Bytes(), []byte("dubious ownership")):
		return nil, errRepositoryOwner
	default:
		return stdout.kept.Bytes(), fmt.Errorf("%w (git %s: %w)", errRepositoryUnreadable, args[0], err)
	}
}

// WO-481@v2: keeps up to limit bytes and then fails the write, which ends the pipe git writes into
type boundedBuffer struct {
	kept  bytes.Buffer // not embedded: its ReadFrom would be used instead of Write
	limit int
	over  bool
}

// WO-481@v2: nothing past the limit is kept
func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.kept.Len()+len(p) > b.limit {
		b.over = true
		return 0, errTooMuchOutput
	}
	return b.kept.Write(p)
}

// WO-481@v1: the git calls of `answer` that read facts from the repository itself
func runAnswerGit(ctx context.Context, repoPath string, args ...string) (string, error) {
	env := guardedGitEnvironment()
	output, err := runGuardedGit(ctx, env, repoPath, args...)
	return string(output), sayIfGitTooOld(ctx, env, err)
}

// WO-481@v1: an unreadable repository and a git too old for the call look alike; this tells them apart
func sayIfGitTooOld(ctx context.Context, env []string, err error) error {
	if errors.Is(err, errRepositoryUnreadable) && gitTooOld(ctx, env) {
		return errGitTooOld
	}
	return err
}

// WO-481@v1: after a failed call, says whether the installed git is simply too old for it
func gitTooOld(ctx context.Context, env []string) bool {
	output, err := runGuardedGit(ctx, env, ".", "version")
	return err == nil && olderGitVersion(string(output), minimumGitVersion)
}

// WO-481@v1: compares the version `git version` prints with the oldest one that works
func olderGitVersion(printed string, minimum string) bool {
	fields := strings.Fields(printed)
	if len(fields) < 3 {
		return false
	}
	have, want := versionNumbers(fields[2]), versionNumbers(minimum)
	return have[0] < want[0] || (have[0] == want[0] && have[1] < want[1])
}

// WO-481@v1: the first two numbers of a version
func versionNumbers(version string) [2]int {
	var numbers [2]int
	for i, part := range strings.SplitN(version, ".", 3) {
		if i < 2 {
			numbers[i], _ = strconv.Atoi(part)
		}
	}
	return numbers
}
