//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"syscall"
)

// WO-22: turns termination signals into context cancellation
func signalNotify(parent context.Context, signals ...os.Signal) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, signals...)
}

// WO-22: the server stops cleanly on interrupt or terminate
func signalNotifyContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}

	return signalNotify(ctx, os.Interrupt, syscall.SIGTERM)
}

// WO-518@v1: `answer` keeps files in the temporary directory, so a hang-up, as a closed terminal sends, ends it as a
// stop does. Where the hang-up is ignored, as under nohup, it stays ignored: asking for it would end that.
// WO-518@v2: a quit, as Ctrl-\ sends, ends it too: the user's filters run in their own process group and would go on
func answerSignalContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	for _, ending := range []os.Signal{syscall.SIGHUP, syscall.SIGQUIT} {
		if !signal.Ignored(ending) {
			signals = append(signals, ending)
		}
	}

	return signalNotify(ctx, signals...)
}
