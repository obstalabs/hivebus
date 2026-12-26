package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// WO-440: a bus with two queued messages whose second acknowledgement fails
func failingAckBus() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/inbox"):
			_, _ = io.WriteString(w, `{"status":"ok","messages":[`+
				`{"message":{"message_id":"m1","body":"first"}},{"message":{"message_id":"m2","body":"second"}}]}`)
		case strings.HasSuffix(r.URL.Path, "/m1/deliver"):
			_, _ = io.WriteString(w, `{"status":"delivered"}`)
		default:
			http.Error(w, "disk full", http.StatusInternalServerError)
		}
	}))
}

// WO-440: what was read is printed even when an acknowledgement fails, and the command still fails
func TestBoardroomKeepsMessagesWhenAnAckFails(t *testing.T) {
	commands := map[string]struct {
		command *cobra.Command
		status  string
		extra   []string
	}{
		"inbox":  {command: newInboxCommand(), status: "ok"},
		"listen": {command: newListenCommand(), status: "message", extra: []string{"--timeout", "0s"}},
	}
	for name, tc := range commands {
		bus := failingAckBus()
		args := []string{"--server", bus.URL, "--session-id", "s-1", "--insecure", "--ack"}
		tc.command.SetArgs(append(args, tc.extra...))
		var out bytes.Buffer
		tc.command.SetOut(&out)
		tc.command.SetErr(io.Discard)
		err := tc.command.Execute()
		bus.Close()

		if err == nil {
			t.Errorf("%s: error = nil, want the failed acknowledgement", name)
		}
		var printed boardroomListenOutput
		if decodeErr := json.Unmarshal(out.Bytes(), &printed); decodeErr != nil {
			t.Errorf("%s: printed %q: %v", name, out.String(), decodeErr)
			continue
		}
		if printed.Status != tc.status || len(printed.Messages) != 2 {
			t.Errorf("%s: status %q with %d messages, want %q with 2", name, printed.Status, len(printed.Messages), tc.status)
		}
		if len(printed.Delivered) != 1 || printed.Delivered[0] != "m1" {
			t.Errorf("%s: delivered = %v, want [m1]", name, printed.Delivered)
		}
		if !strings.Contains(printed.Error, "status 500") {
			t.Errorf("%s: printed error = %q, want the failure", name, printed.Error)
		}
	}
}
