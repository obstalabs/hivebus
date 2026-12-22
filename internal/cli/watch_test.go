package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/internal/store"
)

// WO-25@v3: watch output can be piped line by line
func TestRunWatchPrintsStructuredJSONLines(t *testing.T) {
	t.Helper()

	client := handlerBackedClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		event1 := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
		event2 := `{"sequence":2,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_partial","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.partial","payload":{"chunk":"running smoke"},"reply_to":"msg_task","sent_at":"2026-04-17T00:00:00Z","idempotency_key":"idem_partial","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_partial","signed":false}}}`
		fmt.Fprintf(w, "id: 1\nevent: thread.created\ndata: %s\n\n", event1)
		fmt.Fprintf(w, "id: 2\nevent: task.result.partial\ndata: %s\n\n", event2)
	}))

	var out bytes.Buffer
	if err := runWatchWithClient(context.Background(), &out, client, "http://hivebus.test", "thr_123", "", ""); err != nil {
		t.Fatalf("runWatch() error = %v", err)
	}

	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("expected 2 json lines, got %d: %s", len(lines), out.String())
	}

	var event store.ThreadEvent
	if err := json.Unmarshal(lines[1], &event); err != nil {
		t.Fatalf("Unmarshal(line) error = %v", err)
	}
	if event.Envelope == nil || event.Envelope.MessageID != "msg_partial" {
		t.Fatalf("expected partial envelope, got %#v", event)
	}
}

// WO-206@v2: a worker token must surface the server's role refusal as an error, which main turns into a non-zero exit.
func TestRunWatchWithWorkerTokenShowsRoleRefusal(t *testing.T) {
	client := handlerBackedClient(newRuntimeAskHandler(t))

	var out bytes.Buffer
	err := runWatchWithClient(context.Background(), &out, client, "http://hivebus.test", "thr_123", "worker-secret", "")
	if err == nil {
		t.Fatal("runWatch() error = nil, want role refusal")
	}
	if want := `role "worker" cannot access this endpoint`; !strings.Contains(err.Error(), want) {
		t.Fatalf("runWatch() error = %q, want it to contain %q", err, want)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no output, got %q", out.String())
	}
}

// WO-206@v2: the flag help must tell users which token role watch needs.
func TestWatchTokenFlagHelpNamesOperatorToken(t *testing.T) {
	flag := newWatchCommand().Flags().Lookup("token")
	if flag == nil {
		t.Fatal("expected watch to have a --token flag")
	}
	if !strings.Contains(flag.Usage, "operator token") {
		t.Fatalf("--token help = %q, want it to name the operator token", flag.Usage)
	}
}
