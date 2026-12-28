//go:build unix

package cli

import (
	"context"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// WO-518@v2: git runs the user's filters in a process group of their own, so a terminal's Ctrl-\ reaches only `answer`;
// it ends the call and, with it, the filters, as Ctrl-C does
func TestAnswerEndsOnAQuitSignal(t *testing.T) {
	if signal.Ignored(syscall.SIGQUIT) {
		t.Skip("the quit signal is ignored here, and answer leaves it ignored")
	}
	ctx, stop := answerSignalContext(context.Background())
	defer stop()
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the quit signal did not end the context")
	}
}
