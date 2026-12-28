package cli

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-481@v2: `answer` describes a repository it has no reason to trust. Git runs what a repository's own
// configuration names (a file-system monitor, hooks, filters, a fetch for a missing object), so every call has the
// monitor and hooks off, no transport, and a small environment. Before git compares the work tree, the configuration
// is read: where a tracked file needs a filter that the repository defines or changes, the answer is refused. Then
// git itself says what differs, in the repository, so that it reads it as the user's own `git status` does.
// Someone who can change `.git` between that look and the call is not held back: they act with the user's rights.

// WO-481@v1: limits, so that a repository cannot make an answer take without end
const (
	// reading the repository for one answer, submodules included; under the answerer's lease of two minutes even
	// with a heartbeat not quite due when it starts
	answerRepositoryTimeLimit = 90 * time.Second
	// WO-518@v1: far above honest use, so that the time limit is what ends a walk
	submoduleDepthLimit   = 32
	submoduleNumberLimit  = 10_000
	dataFileSizeLimit     = 16 << 20  // ignore, attribute and sparse-checkout lists, .gitmodules
	indexFileSizeLimit    = 512 << 20 // the index, and the shared part of a split index
	gitSafeDirectoryLimit = 1000      // safe.directory entries taken from the caller's environment
	shownFilterNameLimit  = 100       // WO-518@v1: a longer filter name is not printed
	// WO-531@v1: a long-running filter's start, which says what it can do
	filterHandshakeLimit = 10 * time.Second
)

// WO-481@v2: what one git call may print about a repository before the answer is refused; a variable for tests
var gitOutputLimit = 64 << 20

// WO-481@v1: older versions lack calls used here
const minimumGitVersion = "2.26"

// WO-481@v1: why an answer is refused; fixed words, which hold nothing read from a file
var (
	errRepositoryUnreadable = errors.New("git cannot read this repository")
	errRepositoryOwner      = errors.New("git refuses this repository as another user's; add it to safe.directory")
	errRepositoryData       = errors.New("a file git needs from this repository is not a regular file of the expected size")
	errTooManySubmodules    = errors.New("the repository has more submodules than an answer looks at")
	errSubmodulesTooDeep    = errors.New("submodules are nested deeper than an answer looks")
	errGitTooOld            = errors.New("git " + minimumGitVersion + " or newer is needed")
	errTooMuchOutput        = errors.New("git says more about this repository than an answer reads")
	// WO-481@v3: what is compared would not be what was asked about
	errWorkTreeElsewhere = errors.New("this work tree belongs to another git directory (see core.worktree), " +
		"so whether files changed is not told")
)

// WO-481@v1: tracked files need a filter that only the repository defines, so `dirty` cannot be told without running it
type repositoryFilterError struct {
	names     []string
	otherwise bool // WO-531@v3: the user defines them too, and the repository sets them otherwise
}

// WO-481@v1: the names come from the repository, so they are quoted
// WO-518@v1: only plain ones are printed, in quotes a shell takes as text. The command is the user's to choose: one
// copied from the repository would run there what `answer` refused to run.
func (e *repositoryFilterError) Error() string {
	var shown []string
	for _, name := range e.names {
		if model.ValidName(name) && len(name) <= shownFilterNameLimit {
			shown = append(shown, "'"+name+"'")
		}
	}
	filter := "the content filter " + strings.Join(shown, ", ")
	switch {
	case len(shown) == 0:
		filter = "a content filter whose name is not shown"
	case len(shown) < len(e.names):
		filter += " and others whose names are not shown"
	}
	if e.otherwise { // WO-531@v3
		return "this repository's configuration sets " + filter + " otherwise than yours; answer does not run the " +
			"repository's, so whether files changed is not guessed"
	}
	return "this repository's configuration defines " + filter + ", which yours does not; answer does not run it, so " +
		"whether files changed is not guessed. To use it, define it in your global git configuration with your own " +
		"command, never one copied from this repository"
}

// WO-531@v1: one of the user's own filters failed, so what git compares without it would be a guess
type userFilterError struct{ name string }

// WO-531@v1: the name is one of the user's own and is printed only if it is plain; nothing git printed is
func (e *userFilterError) Error() string {
	filter := "one of your content filters"
	if model.ValidName(e.name) && len(e.name) <= shownFilterNameLimit {
		filter = "your content filter '" + e.name + "'"
	}
	return filter + " failed, so whether files changed is not guessed: answer gives your filters only a few variables " +
		"of your shell and does not let Python search the folder of their script; see the ask and answer guide"
}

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
		// WO-518@v1: a user's filter written in Python does not load modules from the repository it runs in
		"PYTHONSAFEPATH=1",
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
func runGuardedGit(ctx context.Context, env []string, stdin []byte, dir string, args ...string) ([]byte, error) {
	output, _, err := runGuardedGitSaying(ctx, env, stdin, dir, args...)
	return output, err
}

// WO-531@v1: the same, with git's error output, which is searched for a filter's name and never passed on
func runGuardedGitSaying(ctx context.Context, env []string, stdin []byte, dir string, args ...string) (
	[]byte, []byte, error) {
	command := exec.CommandContext(ctx, "git", append([]string{
		"-C", dir,
		// WO-481@v2: empty, not "false": git before 2.36 takes the value as the name of a program
		"-c", "core.fsmonitor=",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "safe.bareRepository=explicit",
	}, args...)...)
	command.Env = env
	command.WaitDelay = time.Second // a child that keeps the pipes open does not keep the answer waiting
	// WO-518@v1: status is the call that runs the user's filters
	// WO-531@v1: and the handshake starts one of them
	if slices.Contains(args, "status") || args[len(args)-1] == filterHandshakeAlias {
		stopsWithItsChildren(command)
	}
	if stdin != nil {
		command.Stdin = bytes.NewReader(stdin)
	}
	stdout, stderr := boundedBuffer{limit: gitOutputLimit}, boundedBuffer{limit: gitOutputLimit}
	command.Stdout, command.Stderr = &stdout, &stderr

	err := command.Run()
	if errors.Is(err, exec.ErrWaitDelay) && command.ProcessState.Success() {
		err = nil // git finished; only a child of it still held the pipe
	}
	switch {
	case ctx.Err() != nil:
		return nil, nil, fmt.Errorf("git %s: %w", args[0], ctx.Err())
	case stdout.over || stderr.over: // WO-481@v2
		return nil, nil, errTooMuchOutput
	case err == nil:
		return stdout.kept.Bytes(), stderr.kept.Bytes(), nil
	case bytes.Contains(stderr.kept.Bytes(), []byte("dubious ownership")):
		return nil, nil, errRepositoryOwner
	default:
		return stdout.kept.Bytes(), stderr.kept.Bytes(), fmt.Errorf("%w (git %s: %w)", errRepositoryUnreadable, args[0], err)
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
	output, err := runGuardedGit(ctx, env, nil, repoPath, args...)
	return string(output), sayIfGitTooOld(ctx, env, err)
}

// WO-481@v1: an unreadable repository and a git too old for the call look alike; this tells them apart
func sayIfGitTooOld(ctx context.Context, env []string, err error) error {
	if errors.Is(err, errRepositoryUnreadable) && gitTooOld(ctx, env) {
		return errGitTooOld
	}
	return err
}

// WO-481@v1: whether the work tree differs from its commit, as `git status` would say, without running anything the
// repository names. An error means it cannot be told, and `dirty` is then not guessed.
func workTreeDirty(ctx context.Context, dir string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, answerRepositoryTimeLimit)
	defer cancel()

	reader := newWorkTreeReader()
	dirty, err := reader.dirty(ctx, dir, 0, false)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err() // WO-481@v2: what was read past the deadline is not an answer
	}
	return dirty, sayIfGitTooOld(ctx, reader.env, err)
}

// WO-481@v1: one walk over a work tree and its submodules
type workTreeReader struct {
	env                     []string
	maxDepth, maxSubmodules int
	submodules              int
}

// WO-481@v1: a walk with the standard limits
func newWorkTreeReader() *workTreeReader {
	return &workTreeReader{env: guardedGitEnvironment(), maxDepth: submoduleDepthLimit, maxSubmodules: submoduleNumberLimit}
}

// WO-481@v1: where one work tree keeps what a comparison needs
type workTreePaths struct {
	top, gitDir, index, objects, exclude, attributes, sparse, head string
}

// WO-481@v1: compares one work tree, then each submodule it has checked out; git is never allowed into one itself
func (r *workTreeReader) dirty(ctx context.Context, dir string, depth int, ignoreUntracked bool) (bool, error) {
	paths, err := r.locate(ctx, dir)
	if err != nil {
		return false, err
	}
	if err := r.sameRepository(ctx, paths); err != nil { // WO-481@v3: every later call runs at the top
		return false, err
	}
	config, err := r.configuration(ctx, paths.top)
	if err != nil {
		return false, err
	}
	// WO-481@v2: before git reads them
	if err := r.refuseUnusableFiles(ctx, paths, config); err != nil {
		return false, err
	}
	if err := refuseRepositoryFilters(config); err != nil {
		return false, err
	}
	submodules, err := r.submoduleSettings(ctx, paths.top, config)
	if err != nil {
		return false, err
	}
	gitlinks, err := r.gitlinks(ctx, r.env, paths.top)
	if err != nil {
		return false, err
	}
	linked := make(map[string]bool, len(gitlinks))
	for _, name := range gitlinks {
		linked[name] = true
	}

	// --ignore-submodules=dirty on the command line outranks every setting, so git stays out of each submodule
	status := []string{"status", "--porcelain", "-z", "--no-renames", "--ignore-submodules=dirty",
		"--untracked-files=" + untrackedFiles(config, ignoreUntracked)}
	changes, err := r.statusWithFilters(ctx, r.env, paths.top, config, status) // WO-531@v1
	if err != nil {
		return false, err
	}
	for _, change := range nulRecords(changes) {
		// `ignore = all` hides a submodule's change that is not staged; it says nothing about files
		if len(change) > 3 && change[0] == ' ' && linked[change[3:]] && submodules.ignore(change[3:]) == "all" {
			continue
		}
		return true, nil
	}

	for _, name := range gitlinks {
		if ctx.Err() != nil {
			return false, ctx.Err() // WO-481@v2: the scan is held to the deadline too
		}
		ignore := submodules.ignore(name)
		if ignore == "all" || ignore == "dirty" {
			continue
		}
		sub := filepath.Join(paths.top, filepath.FromSlash(name))
		if relative, err := filepath.Rel(paths.top, sub); err != nil || !filepath.IsLocal(relative) {
			return false, errRepositoryUnreadable
		}
		if _, err := os.Lstat(filepath.Join(sub, ".git")); errors.Is(err, fs.ErrNotExist) {
			continue // not checked out
		}
		if depth >= r.maxDepth {
			return false, errSubmodulesTooDeep
		}
		if r.submodules++; r.submodules > r.maxSubmodules {
			return false, errTooManySubmodules
		}
		dirty, err := r.dirty(ctx, sub, depth+1, ignore == "untracked")
		if err != nil || dirty {
			return dirty, err
		}
	}

	return false, nil
}

// WO-481@v3: untracked files are left out only when the user hides them and git would too in this repository, so a
// repository cannot hide them and one that shows them is not overruled
func untrackedFiles(config gitSettings, ignored bool) string {
	user, _ := config.ofUser("status.showuntrackedfiles")
	applied, _, _ := config.effective("status.showuntrackedfiles")
	switch {
	case ignored || hidesUntracked(user) && hidesUntracked(applied):
		return "no"
	case strings.EqualFold(user, "all"):
		return "all"
	}
	return "normal"
}

// WO-481@v3: the values of status.showUntrackedFiles that git reads as "show none"
func hidesUntracked(value string) bool {
	switch strings.ToLower(value) {
	case "no", "false", "off", "0":
		return true
	}
	return false
}

// WO-481@v2: the lists the repository keeps or names are ordinary files of a bounded size, and so are the index and
// its shared parts. git reads them itself, and a device in their place could fill the memory or never end. What the
// user's own configuration names is left to git.
func (r *workTreeReader) refuseUnusableFiles(ctx context.Context, paths workTreePaths, config gitSettings) error {
	lists := []string{paths.exclude, paths.attributes, paths.sparse}
	for _, key := range []string{"core.excludesfile", "core.attributesfile"} {
		if _, fromRepository, found := config.effective(key); found && fromRepository {
			named, err := r.namedFile(ctx, paths.top, key)
			if err != nil {
				return err
			}
			if named != "" {
				lists = append(lists, filepath.FromSlash(named))
			}
		}
	}
	for _, list := range lists {
		if !usableFile(list, dataFileSizeLimit) {
			return errRepositoryData
		}
	}
	entries, err := os.ReadDir(paths.gitDir)
	if err != nil {
		return errRepositoryUnreadable
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "sharedindex.") &&
			!usableFile(filepath.Join(paths.gitDir, entry.Name()), indexFileSizeLimit) {
			return errRepositoryData
		}
	}
	return nil
}

// WO-481@v2: whether git may be left to open it: nothing there, or an ordinary file under the limit, links followed
func usableFile(path string, limit int64) bool {
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return true
	}
	return err == nil && info.Mode().IsRegular() && info.Size() <= limit
}

// WO-481@v1: the paths the index records as submodules
func (r *workTreeReader) gitlinks(ctx context.Context, env []string, top string) ([]string, error) {
	staged, err := runGuardedGit(ctx, env, nil, top, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	seen := map[string]bool{} // WO-481@v2: a path in conflict is listed once per stage
	for _, entry := range nulRecords(staged) {
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		if _, path, found := strings.Cut(entry, "\t"); found && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// WO-481@v1: asks git where things are; it reads refs and configuration and runs nothing
func (r *workTreeReader) locate(ctx context.Context, dir string) (workTreePaths, error) {
	output, err := runGuardedGit(ctx, r.env, nil, dir, "rev-parse", "--show-toplevel", "--git-dir",
		"--git-path", "index", "--git-path", "objects", "--git-path", "info/exclude",
		"--git-path", "info/attributes", "--git-path", "info/sparse-checkout", "HEAD")
	if err != nil {
		return workTreePaths{}, err
	}
	lines := strings.Split(strings.TrimRight(string(output), "\n"), "\n")
	if len(lines) != 8 {
		return workTreePaths{}, errRepositoryUnreadable // a path with a line break in it
	}
	for i := range 7 {
		if !filepath.IsAbs(lines[i]) {
			lines[i] = filepath.Join(dir, lines[i])
		}
	}
	paths := workTreePaths{
		top: filepath.Clean(lines[0]), gitDir: lines[1], index: lines[2], objects: lines[3], exclude: lines[4],
		attributes: lines[5], sparse: lines[6], head: lines[7],
	}
	if _, err := hex.DecodeString(paths.head); err != nil || (len(paths.head) != 40 && len(paths.head) != 64) {
		return workTreePaths{}, errRepositoryUnreadable
	}
	if info, err := os.Stat(paths.index); err == nil && (!info.Mode().IsRegular() || info.Size() > indexFileSizeLimit) {
		return workTreePaths{}, errRepositoryData
	}
	if info, err := os.Stat(paths.objects); err != nil || !info.IsDir() {
		return workTreePaths{}, errRepositoryData
	}

	return paths, nil
}

// WO-481@v3: the work tree is compared by git run at its top, which finds a git directory again from there. With
// core.worktree set, that can be another repository than the one asked about, so the two are compared as files.
func (r *workTreeReader) sameRepository(ctx context.Context, paths workTreePaths) error {
	output, err := runGuardedGit(ctx, r.env, nil, paths.top, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	asked, askedErr := os.Stat(paths.gitDir)
	found, foundErr := os.Stat(strings.TrimRight(string(output), "\n"))
	if askedErr != nil || foundErr != nil || !os.SameFile(asked, found) {
		return errWorkTreeElsewhere
	}
	return nil
}

// WO-481@v1: one setting as git reports it, with the file level it comes from
type gitSetting struct{ scope, key, value string }

// WO-481@v1: every setting git sees for this work tree, in the order it applies them
type gitSettings []gitSetting

// WO-481@v1: the value that applies, and whether the repository set it
func (s gitSettings) effective(key string) (value string, fromRepository bool, found bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i].key == key {
			return s[i].value, s[i].fromRepository(), true
		}
	}
	return "", false, false
}

// WO-518@v1: whether the repository set it, and not the user
func (s gitSetting) fromRepository() bool { return s.scope == "local" || s.scope == "worktree" }

// WO-518@v1: the value the user's own configuration gives, whatever the repository says
func (s gitSettings) ofUser(key string) (string, bool) {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i].key == key && !s[i].fromRepository() {
			return s[i].value, true
		}
	}
	return "", false
}

// WO-518@v1: the filter and the variable a key names, if it is one that changes what `status` compares
func filterSetting(key string) (name, variable string, ok bool) {
	rest, found := strings.CutPrefix(key, "filter.")
	last := strings.LastIndexByte(rest, '.')
	if !found || last < 0 {
		return "", "", false
	}
	name, variable = rest[:last], rest[last+1:]
	return name, variable, variable == "clean" || variable == "process" || variable == "required"
}

// WO-481@v1: reads the configuration once; reading it runs nothing it names
func (r *workTreeReader) configuration(ctx context.Context, top string) (gitSettings, error) {
	output, err := runGuardedGit(ctx, r.env, nil, top, "config", "--list", "--show-scope", "--includes", "-z")
	if err != nil {
		return nil, err
	}
	return parseGitSettings(output), nil
}

// WO-518@v1: the settings `git config --list --show-scope -z` prints
func parseGitSettings(output []byte) gitSettings {
	records := nulRecords(output)
	settings := make(gitSettings, 0, len(records)/2)
	for i := 0; i+1 < len(records); i += 2 {
		key, value, found := strings.Cut(records[i+1], "\n")
		if !found {
			value = "true" // a key with no "=" means true
		}
		settings = append(settings, gitSetting{scope: records[i], key: key, value: value})
	}
	return settings
}

// WO-481@v1: the file a setting names, as git itself would look for it
func (r *workTreeReader) namedFile(ctx context.Context, top string, key string) (string, error) {
	output, err := runGuardedGit(ctx, r.env, nil, top, "config", "--type=path", "--get", key)
	if err != nil {
		return "", err
	}
	path := strings.TrimSuffix(string(output), "\n")
	if path != "" && !filepath.IsAbs(path) {
		path = filepath.Join(top, path)
	}
	return filepath.ToSlash(path), nil
}

// WO-481@v1: a file taken over as data is a regular file under a size limit, opened so that a pipe or a device cannot
// hold the answer up. Its content never reaches an answer or a log.
func readDataFile(path string, limit int64) ([]byte, bool, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errRepositoryData
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false, errRepositoryData
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, false, errRepositoryData
	}
	return data, true, nil
}

// WO-531@v1: the user's own filters that clean, by their process or clean setting; a smudge filter does not change what
// is compared, and a setting of nothing switches a filter off
func usersCleaningFilters(config gitSettings) []string {
	var names []string
	for _, setting := range config {
		name, variable, ok := filterSetting(setting.key)
		if !ok || variable == "required" || setting.fromRepository() || slices.Contains(names, name) {
			continue
		}
		process, hasProcess := config.ofUser("filter." + name + ".process")
		clean, _ := config.ofUser("filter." + name + ".clean")
		// WO-531@v2: git uses a process setting, even an empty one, in place of the clean command
		if process != "" || !hasProcess && clean != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// WO-531@v1: runs status with each of the user's cleaning filters required. git would otherwise take a file as it is
// when its filter fails, and say nothing: `dirty` would be a guess. A long-running filter that does not offer to clean
// is left as it was, since requiring it would end a status that git completes.
func (r *workTreeReader) statusWithFilters(ctx context.Context, env []string, top string, config gitSettings,
	args []string) ([]byte, error) {
	filters := usersCleaningFilters(config)
	required := slices.Clone(filters)
	for {
		output, said, err := runRequiring(ctx, env, top, required, args)
		if err == nil || ctx.Err() != nil {
			return output, err
		}
		failed := slices.IndexFunc(filters, func(name string) bool {
			return bytes.Contains(said, []byte("clean filter '"+name+"' failed"))
		})
		if failed < 0 {
			return nil, err
		}
		name := filters[failed]
		process, _ := config.ofUser("filter." + name + ".process")
		if process == "" || !slices.Contains(required, name) || !r.offersNoClean(ctx, env, top, process) {
			return nil, &userFilterError{name: name}
		}
		required = slices.DeleteFunc(required, func(other string) bool { return other == name })
	}
}

// WO-531@v4: runs git with these filters required. The command line outranks the user's own `required = false`. It
// splits a setting at its first "=", so a name that holds one is given through the environment, which git reads
// from 2.31 on.
func runRequiring(ctx context.Context, env []string, top string, names, args []string) ([]byte, []byte, error) {
	var options, odd []string
	for _, name := range names {
		if strings.Contains(name, "=") {
			odd = append(odd, name)
			continue
		}
		options = append(options, "-c", "filter."+name+".required=true")
	}
	if len(odd) > 0 {
		version, err := runGuardedGit(ctx, env, nil, top, "version")
		if err != nil {
			return nil, nil, err
		}
		if olderGitVersion(string(version), "2.31") {
			return nil, nil, &userFilterError{name: odd[0]}
		}
		env = withRequired(env, odd)
	}
	return runGuardedGitSaying(ctx, env, nil, top, append(options, args...)...)
}

// WO-531@v4: adds each filter's requirement after whatever settings the environment already carries
func withRequired(env []string, names []string) []string {
	count := 0
	out := make([]string, 0, len(env)+2*len(names)+1)
	for _, entry := range env {
		if number, found := strings.CutPrefix(entry, "GIT_CONFIG_COUNT="); found {
			count, _ = strconv.Atoi(number)
			continue
		}
		out = append(out, entry)
	}
	for _, name := range names {
		n := strconv.Itoa(count)
		out = append(out, "GIT_CONFIG_KEY_"+n+"=filter."+name+".required", "GIT_CONFIG_VALUE_"+n+"=true")
		count++
	}
	return append(out, "GIT_CONFIG_COUNT="+strconv.Itoa(count))
}

// WO-531@v1: the name git runs the handshake under, through its own shell, as it runs the filter itself
const filterHandshakeAlias = "hivebus-handshake"

// WO-531@v1: what git says to a long-running filter before any file: its name and version, then what it can use
const filterHello = "0016git-filter-client\n000eversion=2\n00000015capability=clean\n0016capability=smudge\n" +
	"0015capability=delay\n0000"

// WO-531@v1: whether a long-running filter of the user's completes its start and does not offer to clean. A filter that
// does not complete it stays required.
func (r *workTreeReader) offersNoClean(ctx context.Context, env []string, top, command string) bool {
	ctx, cancel := context.WithTimeout(ctx, filterHandshakeLimit)
	defer cancel()
	output, _, _ := runGuardedGitSaying(ctx, env, []byte(filterHello), top,
		"-c", "alias."+filterHandshakeAlias+"=!"+command, filterHandshakeAlias)
	return welcomedWithoutClean(output)
}

// WO-531@v1: reads the filter's side of the start: its name and version, a flush, what it offers, a flush
func welcomedWithoutClean(output []byte) bool {
	var packets []string // "" is a flush
	for len(output) >= 4 {
		size, err := strconv.ParseUint(string(output[:4]), 16, 16)
		switch {
		case err != nil || (size > 0 && size < 4) || int(size) > len(output):
			return false
		case size == 0:
			packets, output = append(packets, ""), output[4:]
		default:
			packets, output = append(packets, strings.TrimSuffix(string(output[4:size]), "\n")), output[size:]
		}
	}
	if len(packets) < 4 || packets[0] != "git-filter-server" || packets[1] != "version=2" || packets[2] != "" {
		return false
	}
	offered := packets[3:]
	end := slices.Index(offered, "")
	return end >= 0 && !slices.Contains(offered[:end], "capability=clean")
}

// WO-481@v1: a filter the user's own configuration defines is used; one of the repository's is never run
// WO-531@v3: the same holds for a filter of the user's whose clean or process command git applies otherwise in the
// repository, an empty one included
// WO-518@v3: such a repository is refused whether or not a tracked file needs the filter. Which filter a file needs is
// read from the work tree, which can change before git reads it again.
func refuseRepositoryFilters(config gitSettings) error {
	own, users := map[string]bool{}, map[string]bool{}
	for _, setting := range config {
		name, variable, ok := filterSetting(setting.key)
		switch {
		case !ok || variable == "required":
		case !setting.fromRepository():
			users[name] = true
		case setting.value != "": // WO-481@v2: an empty command of the repository's runs nothing
			own[name] = true
		}
	}
	otherwise := map[string]bool{}
	for name := range users {
		delete(own, name)
		for _, variable := range []string{"clean", "process"} {
			applied, _, set := config.effective("filter." + name + "." + variable)
			mine, defined := config.ofUser("filter." + name + "." + variable)
			if set != defined || applied != mine {
				otherwise[name] = true // WO-531@v3
			}
		}
	}
	if len(own) > 0 {
		return &repositoryFilterError{names: slices.Sorted(maps.Keys(own))}
	}
	if len(otherwise) > 0 {
		return &repositoryFilterError{names: slices.Sorted(maps.Keys(otherwise)), otherwise: true}
	}
	return nil
}

// WO-481@v1: how each submodule asks to be looked at: its `ignore` setting, from the configuration or .gitmodules
type submoduleIgnores struct {
	names       map[string]string // path to name, from .gitmodules
	fromModules map[string]string // name to setting, from .gitmodules
	config      gitSettings
}

// WO-481@v1: the setting that applies to the submodule at path, as git orders them
func (s submoduleIgnores) ignore(path string) string {
	name := s.names[path]
	if name != "" {
		if value, _, found := s.config.effective("submodule." + name + ".ignore"); found {
			return value
		}
		if value, found := s.fromModules[name]; found {
			return value
		}
	}
	value, _, _ := s.config.effective("diff.ignoresubmodules")
	return value
}

// WO-481@v1: reads .gitmodules as data; git parses it from its input and opens no file for it
func (r *workTreeReader) submoduleSettings(ctx context.Context, top string, config gitSettings) (submoduleIgnores, error) {
	settings := submoduleIgnores{names: map[string]string{}, fromModules: map[string]string{}, config: config}
	data, found, err := readDataFile(filepath.Join(top, ".gitmodules"), dataFileSizeLimit)
	if err != nil || !found {
		return settings, err
	}
	output, err := runGuardedGit(ctx, r.env, data, top, "config", "--file", "-", "--list", "-z")
	if err != nil {
		return settings, err
	}
	for _, record := range nulRecords(output) {
		key, value, _ := strings.Cut(record, "\n")
		rest, found := strings.CutPrefix(key, "submodule.")
		if !found {
			continue
		}
		if name, found := strings.CutSuffix(rest, ".path"); found {
			settings.names[value] = name
		}
		if name, found := strings.CutSuffix(rest, ".ignore"); found {
			settings.fromModules[name] = value
		}
	}
	return settings, nil
}

// WO-481@v1: the fields of git's NUL-separated output
func nulRecords(output []byte) []string {
	if len(output) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
}

// WO-481@v1: after a failed call, says whether the installed git is simply too old for it
func gitTooOld(ctx context.Context, env []string) bool {
	output, err := runGuardedGit(ctx, env, nil, ".", "version")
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
