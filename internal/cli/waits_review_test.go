package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"slices"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// WO-538@v1: listen and ask sleep no longer than the time left, and ending the command ends the sleep
func TestAWaitSleepsNoLongerThanItsTimeoutAndStopsWhenCancelled(t *testing.T) {
	bus, _ := busWithStore(t)
	common := []string{"--server", bus, "--insecure", "--session-id", "session-w", "--poll-interval", "1h"}
	commands := map[string]func() (*cobra.Command, []string){
		"listen": func() (*cobra.Command, []string) {
			return newListenCommand(), append(slices.Clone(common), "--participant", "agent/b")
		},
		"ask": func() (*cobra.Command, []string) {
			return newAskCommand(), append(slices.Clone(common), "--from", "agent/b", "--to", "agent/a", "--type", "note",
				"--answer-public-key", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
		},
	}
	for name, build := range commands {
		command, args := build()
		if err := endsWithin(t, context.Background(), 8*time.Second, command, append(args, "--timeout", "1s")...); err != nil {
			t.Logf("%s: %v", name, err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		timer := time.AfterFunc(500*time.Millisecond, cancel)
		command, args = build()
		_ = endsWithin(t, ctx, 8*time.Second, command, append(args, "--timeout", "1h")...)
		timer.Stop()
		cancel()
	}
}
