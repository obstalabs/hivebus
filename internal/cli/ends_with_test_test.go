package cli

import (
	"context"
	"flag"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

// WO-478@v3: set for the helper process of startEndingWithTheTest
const endsWithTheTestEnv = "HIVEBUS_TEST_ENDS_WITH_THE_TEST"

// WO-478@v3: a helper process of startEndingWithTheTest: it runs the program named after "--" and ends it once its own
// standard input closes, as it does when the test binary ends, also when that one is killed.
func TestEndsWithTheTest(t *testing.T) {
	if os.Getenv(endsWithTheTestEnv) == "" {
		t.Skip("a helper process of tests that run a server")
	}
	words := flag.Args()
	child := exec.Command(words[0], words[1:]...)
	child.Stdout, child.Stderr = os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = child.Process.Kill()
	_ = child.Wait()
}

// WO-478@v3: starts program so that it cannot outlive the test run; stop ends it and waits, and may be called twice
func startEndingWithTheTest(ctx context.Context, env []string, dir string, log io.Writer, program string,
	args ...string) (stop func(), err error) {
	helper := exec.CommandContext(ctx, os.Args[0],
		append([]string{"-test.run=^TestEndsWithTheTest$", "--", program}, args...)...)
	helper.Env = append(append([]string(nil), env...), endsWithTheTestEnv+"=1")
	helper.Dir, helper.Stdout, helper.Stderr = dir, log, log
	input, err := helper.StdinPipe()
	if err != nil {
		return nil, err
	}
	helper.Cancel, helper.WaitDelay = input.Close, 10*time.Second
	if err := helper.Start(); err != nil {
		return nil, err
	}
	return func() {
		_ = input.Close()
		_ = helper.Wait()
	}, nil
}
