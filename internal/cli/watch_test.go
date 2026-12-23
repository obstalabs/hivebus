package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/artifact"
	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/runtime"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-407@v2: end the mock SSE stream with a legitimate terminal close event while preserving all existing JSONL assertions.
// WO-25@v3: watch output can be piped line by line
func TestRunWatchPrintsStructuredJSONLines(t *testing.T) {
	t.Helper()

	client := handlerBackedClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		event1 := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
		event2 := `{"sequence":2,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_partial","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.partial","payload":{"chunk":"running smoke"},"reply_to":"msg_task","sent_at":"2026-04-17T00:00:00Z","idempotency_key":"idem_partial","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_partial","signed":false}}}`
		event3 := `{"sequence":3,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_final","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.final","payload":{"status":"ok"},"reply_to":"msg_task","sent_at":"2026-04-17T00:01:00Z","idempotency_key":"idem_final","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_final","signed":false}}}`
		fmt.Fprintf(w, "id: 1\nevent: thread.created\ndata: %s\n\n", event1)
		fmt.Fprintf(w, "id: 2\nevent: task.result.partial\ndata: %s\n\n", event2)
		fmt.Fprintf(w, "id: 3\nevent: task.result.final\ndata: %s\n\n", event3)
	}))

	var out bytes.Buffer
	if err := runWatchWithClient(context.Background(), &out, client, "http://hivebus.test", "thr_123", "", ""); err != nil {
		t.Fatalf("runWatch() error = %v", err)
	}

	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("expected 3 json lines, got %d: %s", len(lines), out.String())
	}

	var event store.ThreadEvent
	if err := json.Unmarshal(lines[1], &event); err != nil {
		t.Fatalf("Unmarshal(line) error = %v", err)
	}
	if event.Envelope == nil || event.Envelope.MessageID != "msg_partial" {
		t.Fatalf("expected partial envelope, got %#v", event)
	}

	var finalEvent store.ThreadEvent
	if err := json.Unmarshal(lines[2], &finalEvent); err != nil {
		t.Fatalf("Unmarshal(final line) error = %v", err)
	}
	if finalEvent.Envelope == nil || finalEvent.Envelope.Type != model.MessageTypeTaskResultFinal {
		t.Fatalf("expected final envelope, got %#v", finalEvent)
	}
}

// WO-407@v2: verify hivebus watch exits non-zero on missing terminal close or SSE error events and exits zero on final close.
func TestWatchCommandExitsNonZeroWithoutTerminalCloseAndZeroOnFinal(t *testing.T) {
	t.Helper()

	createdJSON := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
	partialJSON := `{"sequence":2,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_partial","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.partial","payload":{"chunk":"running smoke"},"reply_to":"msg_task","sent_at":"2026-04-17T00:00:00Z","idempotency_key":"idem_partial","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_partial","signed":false}}}`
	finalJSON := `{"sequence":3,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_final","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.final","payload":{"status":"ok"},"reply_to":"msg_task","sent_at":"2026-04-17T00:01:00Z","idempotency_key":"idem_final","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_final","signed":false}}}`

	cases := []struct {
		name          string
		handler       http.HandlerFunc
		wantErr       bool
		wantErrSubstr string
		wantLines     int
		wantLastType  model.MessageType
	}{
		{
			name: "silent_eof_after_partial_exits_nonzero",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "id: 1\nevent: thread.created\ndata: %s\n\n", createdJSON)
				_, _ = fmt.Fprintf(w, "id: 2\nevent: task.result.partial\ndata: %s\n\n", partialJSON)
			},
			wantErr:      true,
			wantLines:    2,
			wantLastType: model.MessageTypeTaskResultPart,
		},
		{
			name: "silent_eof_empty_stream_exits_nonzero",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			},
			wantErr:   true,
			wantLines: 0,
		},
		{
			name: "explicit_sse_error_event_exits_nonzero",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "id: 1\nevent: thread.created\ndata: %s\n\n", createdJSON)
				_, _ = fmt.Fprint(w, "event: error\ndata: {\"error\":\"unsupported event kind \\\"unknown.watch.kind\\\"\"}\n\n")
			},
			wantErr:       true,
			wantErrSubstr: `unsupported event kind "unknown.watch.kind"`,
			wantLines:     1,
		},
		{
			name: "legitimate_final_close_exits_zero",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "id: 1\nevent: thread.created\ndata: %s\n\n", createdJSON)
				_, _ = fmt.Fprintf(w, "id: 2\nevent: task.result.partial\ndata: %s\n\n", partialJSON)
				_, _ = fmt.Fprintf(w, "id: 3\nevent: task.result.final\ndata: %s\n\n", finalJSON)
			},
			wantErr:      false,
			wantLines:    3,
			wantLastType: model.MessageTypeTaskResultFinal,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			cmd := NewRootCommand()
			var out bytes.Buffer
			var errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"watch", "--addr", srv.URL, "thr_123"})

			err := cmd.ExecuteContext(t.Context())
			if tc.wantErr && err == nil {
				t.Fatalf("watch command returned nil error, want non-zero exit error (stdout=%s)", out.String())
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("watch command error = %v, want nil", err)
			}
			if tc.wantErrSubstr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErrSubstr)) {
				t.Fatalf("watch command error = %v, want substring %q", err, tc.wantErrSubstr)
			}

			trimmed := bytes.TrimSpace(out.Bytes())
			var lines [][]byte
			if len(trimmed) > 0 {
				lines = bytes.Split(trimmed, []byte("\n"))
			}
			if len(lines) != tc.wantLines {
				t.Fatalf("stdout line count = %d, want %d (stdout=%s)", len(lines), tc.wantLines, out.String())
			}
			if tc.wantLastType != "" {
				var last store.ThreadEvent
				if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil {
					t.Fatalf("Unmarshal(last line) error = %v", err)
				}
				if last.Envelope == nil || last.Envelope.Type != tc.wantLastType {
					t.Fatalf("last envelope type = %#v, want %q", last.Envelope, tc.wantLastType)
				}
			}
		})
	}
}

// WO-407@v2: stand up an in-process real runtime watch server backed by a real SQLite store for CLI end-to-end tests.
func startWatchRuntimeServer(t *testing.T) (*store.Store, *httptest.Server) {
	t.Helper()

	st, err := store.Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})

	artifacts, err := artifact.Open(filepath.Join(t.TempDir(), "artifacts"))
	if err != nil {
		t.Fatalf("artifact.Open() error = %v", err)
	}

	srv := httptest.NewServer(runtime.NewHandler(st, artifacts, nil))
	t.Cleanup(srv.Close)
	return st, srv
}

// WO-407@v2: build a deterministic reported thread fixture for end-to-end CLI watch tests.
func sampleWatchThread() model.Thread {
	now := time.Date(2026, 4, 15, 7, 0, 0, 0, time.UTC)
	return model.Thread{
		ThreadID:     "thr_watch_cli",
		Title:        "Live thread watch replay",
		Status:       model.ThreadStatusReported,
		CustomerTier: model.TierPro,
		Source:       "nullbot",
		Participants: []model.Participant{
			{
				ID:          "collector.nullbot",
				Type:        model.ParticipantTypeService,
				Kind:        model.ParticipantCollector,
				DisplayName: "Nullbot Collector",
				Visibility:  model.ParticipantVisibilityThread,
				Service: &model.ServiceParticipant{
					ServiceName: "nullbot",
				},
			},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// WO-407@v2: run `hivebus watch` against a live server with a cursor until expected lines arrive and one poll window stays quiet.
func collectCLIWatchEventsUntilIdle(
	t *testing.T,
	serverURL string,
	threadID string,
	lastEventID string,
	wantCount int,
) []store.ThreadEvent {
	t.Helper()

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd := NewRootCommand()
	var errOut bytes.Buffer
	cmd.SetOut(pw)
	cmd.SetErr(&errOut)
	args := []string{"watch", "--addr", serverURL}
	if lastEventID != "" {
		args = append(args, "--last-event-id", lastEventID)
	}
	args = append(args, threadID)
	cmd.SetArgs(args)

	cmdDone := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		_ = pw.Close()
		cmdDone <- err
	}()

	type lineResult struct {
		line string
		err  error
	}
	linesCh := make(chan lineResult, 16)
	go func() {
		defer close(linesCh)
		scanner := bufio.NewScanner(pr)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			linesCh <- lineResult{line: scanner.Text()}
		}
		if err := scanner.Err(); err != nil {
			linesCh <- lineResult{err: err}
		}
	}()

	var events []store.ThreadEvent
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()

	for len(events) < wantCount {
		select {
		case res, ok := <-linesCh:
			if !ok {
				cmdErr := <-cmdDone
				t.Fatalf("watch CLI ended early after %d events (want %d): err=%v", len(events), wantCount, cmdErr)
			}
			if res.err != nil {
				t.Fatalf("read CLI watch line error = %v", res.err)
			}
			var ev store.ThreadEvent
			if err := json.Unmarshal([]byte(res.line), &ev); err != nil {
				t.Fatalf("Unmarshal(CLI watch line %q) error = %v", res.line, err)
			}
			events = append(events, ev)
		case <-deadline.C:
			cancel()
			_ = pr.Close()
			t.Fatalf("timed out waiting for %d CLI watch events (got %d)", wantCount, len(events))
		}
	}

	idle := time.NewTimer(350 * time.Millisecond)
	defer idle.Stop()
	select {
	case res, ok := <-linesCh:
		if ok {
			if res.err != nil {
				t.Fatalf("unexpected CLI watch read error during idle window: %v", res.err)
			}
			t.Fatalf("unexpected extra CLI watch line during idle window: %s", res.line)
		}
	case <-idle.C:
	}

	cancel()
	for range linesCh {
	}
	_ = pr.Close()

	cmdErr := <-cmdDone
	if !errors.Is(cmdErr, context.Canceled) {
		t.Fatalf("canceled watch CLI error = %v, want context.Canceled", cmdErr)
	}
	return events
}

// WO-407@v2: assert exact ordered sequence numbers printed by hivebus watch.
func assertCLIWatchSequences(t *testing.T, events []store.ThreadEvent, want []int64) {
	t.Helper()

	if len(events) != len(want) {
		got := make([]int64, len(events))
		for i, ev := range events {
			got[i] = ev.Sequence
		}
		t.Fatalf("CLI watch sequences = %v, want %v", got, want)
	}
	for i := range want {
		if events[i].Sequence != want[i] {
			t.Fatalf("events[%d].Sequence = %d, want %d", i, events[i].Sequence, want[i])
		}
	}
}

// WO-407@v2: verify a committed reported->collecting transition reaches live `hivebus watch` as seq 2 and resume cursors 0, 1, 2 return [1,2], [2], [].
func TestWatchCommandStreamsCommittedTransitionAndResumeCursors(t *testing.T) {
	t.Helper()

	st, srv := startWatchRuntimeServer(t)
	thread := sampleWatchThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	// Start a live `hivebus watch` command before committing the transition.
	pr, pw := io.Pipe()
	liveCtx, liveCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer liveCancel()

	cmd := NewRootCommand()
	var errOut bytes.Buffer
	cmd.SetOut(pw)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"watch", "--addr", srv.URL, thread.ThreadID})

	cmdDone := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(liveCtx)
		_ = pw.Close()
		cmdDone <- err
	}()

	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	if !scanner.Scan() {
		t.Fatalf("expected initial thread.created line, scanner err=%v, cmd err=%v", scanner.Err(), <-cmdDone)
	}
	var first store.ThreadEvent
	if err := json.Unmarshal(scanner.Bytes(), &first); err != nil {
		t.Fatalf("Unmarshal(first line) error = %v", err)
	}
	if first.Sequence != 1 || first.EventKind != "thread.created" {
		t.Fatalf("first event = %#v, want sequence=1 thread.created", first)
	}

	transitionAt := thread.UpdatedAt.Add(1 * time.Minute)
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusCollecting, transitionAt); err != nil {
		t.Fatalf("TransitionThread() error = %v", err)
	}

	if !scanner.Scan() {
		t.Fatalf("expected live thread.transitioned line, scanner err=%v, cmd err=%v", scanner.Err(), <-cmdDone)
	}
	var second store.ThreadEvent
	if err := json.Unmarshal(scanner.Bytes(), &second); err != nil {
		t.Fatalf("Unmarshal(second line) error = %v", err)
	}
	if second.Sequence != 2 || second.EventKind != "thread.transitioned" {
		t.Fatalf("second event = %#v, want sequence=2 thread.transitioned", second)
	}
	if second.Transition == nil || second.Transition.Status != model.ThreadStatusCollecting || !second.Transition.UpdatedAt.Equal(transitionAt) {
		t.Fatalf("second.Transition = %#v, want collecting at %v", second.Transition, transitionAt)
	}

	liveCancel()
	_ = pr.Close()
	if cmdErr := <-cmdDone; !errors.Is(cmdErr, context.Canceled) {
		t.Fatalf("live watch command error after cancel = %v, want context.Canceled", cmdErr)
	}

	// Verify resume cursors 0, 1, and 2 through `hivebus watch --last-event-id`.
	fromZero := collectCLIWatchEventsUntilIdle(t, srv.URL, thread.ThreadID, "0", 2)
	assertCLIWatchSequences(t, fromZero, []int64{1, 2})
	if fromZero[1].Transition == nil || fromZero[1].Transition.Status != model.ThreadStatusCollecting {
		t.Fatalf("fromZero[1].Transition = %#v, want collecting", fromZero[1].Transition)
	}

	fromOne := collectCLIWatchEventsUntilIdle(t, srv.URL, thread.ThreadID, "1", 1)
	assertCLIWatchSequences(t, fromOne, []int64{2})
	if fromOne[0].Transition == nil || fromOne[0].Transition.Status != model.ThreadStatusCollecting {
		t.Fatalf("fromOne[0].Transition = %#v, want collecting", fromOne[0].Transition)
	}

	fromTwo := collectCLIWatchEventsUntilIdle(t, srv.URL, thread.ThreadID, "2", 0)
	assertCLIWatchSequences(t, fromTwo, []int64{})

	// Complete a task on the thread and verify `hivebus watch` exits 0 on the legitimate final close.
	task := model.Envelope{
		MessageID:      "msg_watch_task",
		ThreadID:       thread.ThreadID,
		From:           "collector.nullbot",
		To:             []string{"worker.smokevm"},
		Type:           model.MessageTypeTaskRequest,
		Payload:        json.RawMessage(`{"worker_id":"worker.smokevm","action":"smoke"}`),
		SentAt:         transitionAt.Add(1 * time.Minute),
		IdempotencyKey: "idem_watch_task",
		Trace:          model.Trace{CorrelationID: "corr_watch"},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_watch_task"},
	}
	if err := st.AppendEnvelope(t.Context(), task); err != nil {
		t.Fatalf("AppendEnvelope(task) error = %v", err)
	}
	accepted := model.Envelope{
		MessageID:      "msg_watch_accept",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{task.From},
		Type:           model.MessageTypeTaskAccepted,
		Payload:        json.RawMessage(`{"status":"accepted"}`),
		ReplyTo:        task.MessageID,
		SentAt:         task.SentAt.Add(1 * time.Minute),
		IdempotencyKey: "idem_watch_accept",
		Trace:          model.Trace{CorrelationID: "corr_watch"},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_watch_accept"},
	}
	lease, err := st.ClaimTask(t.Context(), store.LocalCaller(), "worker.smokevm", task.MessageID, accepted, 5*time.Minute, accepted.SentAt)
	if err != nil {
		t.Fatalf("ClaimTask() error = %v", err)
	}
	final := model.Envelope{
		MessageID:      "msg_watch_final",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{task.From},
		Type:           model.MessageTypeTaskResultFinal,
		Payload:        json.RawMessage(`{"status":"ok"}`),
		ReplyTo:        task.MessageID,
		SentAt:         accepted.SentAt.Add(1 * time.Minute),
		IdempotencyKey: "idem_watch_final",
		Trace:          model.Trace{CorrelationID: "corr_watch"},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_watch_final"},
	}
	if _, err := st.CompleteLease(t.Context(), store.LocalCaller(), lease.LeaseID, "worker.smokevm", final, final.SentAt); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}

	finalCmd := NewRootCommand()
	var finalOut bytes.Buffer
	var finalErrOut bytes.Buffer
	finalCmd.SetOut(&finalOut)
	finalCmd.SetErr(&finalErrOut)
	finalCmd.SetArgs([]string{"watch", "--addr", srv.URL, "--last-event-id", "2", thread.ThreadID})
	if err := finalCmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("watch command on legitimate final close error = %v, want nil", err)
	}
	finalLines := bytes.Split(bytes.TrimSpace(finalOut.Bytes()), []byte("\n"))
	if len(finalLines) == 0 {
		t.Fatal("expected events on final close watch, got none")
	}
	var lastEvent store.ThreadEvent
	if err := json.Unmarshal(finalLines[len(finalLines)-1], &lastEvent); err != nil {
		t.Fatalf("Unmarshal(last event) error = %v", err)
	}
	if lastEvent.Envelope == nil || lastEvent.Envelope.Type != model.MessageTypeTaskResultFinal {
		t.Fatalf("last event = %#v, want task.result.final", lastEvent)
	}
}

// WO-407@v2: verify a post-200 runtime store error surfaces as a non-zero exit in `hivebus watch` without printing a bogus event.
func TestWatchCommandExitsNonZeroOnRealRuntimePost200StoreFailure(t *testing.T) {
	t.Helper()

	st, srv := startWatchRuntimeServer(t)
	thread := sampleWatchThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	pr, pw := io.Pipe()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cmd := NewRootCommand()
	var errOut bytes.Buffer
	cmd.SetOut(pw)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"watch", "--addr", srv.URL, thread.ThreadID})

	cmdDone := make(chan error, 1)
	go func() {
		err := cmd.ExecuteContext(ctx)
		_ = pw.Close()
		cmdDone <- err
	}()

	scanner := bufio.NewScanner(pr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	if !scanner.Scan() {
		t.Fatalf("expected initial thread.created line before closing store, scanner err=%v, cmd err=%v", scanner.Err(), <-cmdDone)
	}
	var first store.ThreadEvent
	if err := json.Unmarshal(scanner.Bytes(), &first); err != nil {
		t.Fatalf("Unmarshal(first line) error = %v", err)
	}
	if first.Sequence != 1 || first.EventKind != "thread.created" {
		t.Fatalf("first event = %#v, want sequence=1 thread.created", first)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("st.Close() error = %v", err)
	}

	if scanner.Scan() {
		t.Fatalf("expected no bogus JSONL line after SSE error event, got %s", scanner.Text())
	}
	_ = pr.Close()

	cmdErr := <-cmdDone
	if cmdErr == nil {
		t.Fatal("watch command exited 0 after post-200 runtime store failure, want non-zero error")
	}
	if !strings.Contains(cmdErr.Error(), "watch stream error:") {
		t.Fatalf("watch command error = %v, want explicit watch stream error", cmdErr)
	}
}

// WO-407@v2: build a complete valid terminal close ThreadEvent for watch frame and terminal validation tests.
func sampleValidTerminalWatchEvent(threadID string) store.ThreadEvent {
	sentAt := time.Date(2026, 4, 17, 0, 1, 0, 0, time.UTC)
	return store.ThreadEvent{
		Sequence:  3,
		ThreadID:  threadID,
		EventKind: "envelope.appended",
		EventAt:   sentAt,
		Envelope: &model.Envelope{
			MessageID:      "msg_final",
			ThreadID:       threadID,
			From:           "worker.smokevm",
			To:             []string{"collector.nullbot"},
			Type:           model.MessageTypeTaskResultFinal,
			Payload:        json.RawMessage(`{"status":"ok"}`),
			ReplyTo:        "msg_task",
			SentAt:         sentAt,
			IdempotencyKey: "idem_final",
			Trace: model.Trace{
				CorrelationID: "corr_123",
				Verified:      true,
			},
			Security: model.Security{
				Scheme: "ed25519",
				Nonce:  "nonce_final",
				Signed: false,
			},
		},
	}
}

// WO-407@v2: marshal a store.ThreadEvent fixture to single-line JSON for mock SSE responses.
func marshalWatchEventJSON(t *testing.T, ev store.ThreadEvent) string {
	t.Helper()

	encoded, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("json.Marshal(ThreadEvent) error = %v", err)
	}
	return string(encoded)
}

// WO-407@v2: execute `hivebus watch` against a mock SSE handler and return stdout lines plus the command error.
func executeWatchAgainstHandler(t *testing.T, threadID string, handler http.HandlerFunc) ([][]byte, string, error) {
	t.Helper()

	srv := httptest.NewServer(handler)
	defer srv.Close()

	cmd := NewRootCommand()
	var out bytes.Buffer
	var errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"watch", "--addr", srv.URL, threadID})

	err := cmd.ExecuteContext(t.Context())
	trimmed := bytes.TrimSpace(out.Bytes())
	var lines [][]byte
	if len(trimmed) > 0 {
		lines = bytes.Split(trimmed, []byte("\n"))
	}
	return lines, out.String(), err
}

// WO-407@v2: verify truncated final SSE frames (missing blank-line delimiter or cut mid-line) are discarded and exit non-zero.
func TestWatchCommandRejectsTruncatedFrames(t *testing.T) {
	t.Helper()

	const watchedThread = "thr_123"
	createdJSON := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
	validFinal := sampleValidTerminalWatchEvent(watchedThread)
	if err := validFinal.Envelope.Validate(); err != nil {
		t.Fatalf("sampleValidTerminalWatchEvent().Envelope.Validate() error = %v", err)
	}
	finalJSON := marshalWatchEventJSON(t, validFinal)

	cases := []struct {
		name          string
		body          string
		wantErrSubstr string
		wantLines     int
	}{
		{
			name: "complete_terminal_frame_missing_blank_line_delimiter",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n",
				createdJSON,
				finalJSON,
			),
			wantErrSubstr: "truncated",
			wantLines:     1,
		},
		{
			name: "complete_terminal_frame_cut_before_trailing_newline",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s",
				createdJSON,
				finalJSON,
			),
			wantErrSubstr: "truncated",
			wantLines:     1,
		},
		{
			name: "terminal_frame_cut_mid_line",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s",
				createdJSON,
				finalJSON[:len(finalJSON)/2],
			),
			wantErrSubstr: "truncated",
			wantLines:     1,
		},
		{
			name: "crlf_terminal_frame_cut_mid_delimiter",
			body: fmt.Sprintf(
				"id: 3\r\nevent: task.result.final\r\ndata: %s\r\n\r",
				finalJSON,
			),
			wantErrSubstr: "truncated",
			wantLines:     0,
		},
		{
			name: "truncated_trailing_frame_after_valid_terminal_close",
			body: fmt.Sprintf(
				"id: 3\nevent: task.result.final\ndata: %s\n\nid: 4\nevent: thread.transitioned\n",
				finalJSON,
			),
			wantErrSubstr: "truncated",
			wantLines:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			})
			if err == nil {
				t.Fatalf("watch command exited 0 on truncated SSE frame, want non-zero error (stdout=%s)", rawOut)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("watch command error = %v, want substring %q", err, tc.wantErrSubstr)
			}
			if len(lines) != tc.wantLines {
				t.Fatalf("stdout line count = %d, want %d (truncated frame must be discarded; stdout=%s)", len(lines), tc.wantLines, rawOut)
			}
		})
	}
}

// WO-407@v2: verify candidate task.result.final frames failing SSE event name, event_kind, envelope Validate(), or watched thread_id checks exit non-zero.
func TestWatchCommandRejectsInvalidTerminalClosePayloads(t *testing.T) {
	t.Helper()

	const watchedThread = "thr_123"
	createdJSON := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`

	validFinal := sampleValidTerminalWatchEvent(watchedThread)
	if err := validFinal.Envelope.Validate(); err != nil {
		t.Fatalf("sampleValidTerminalWatchEvent().Envelope.Validate() error = %v", err)
	}
	validFinalJSON := marshalWatchEventJSON(t, validFinal)

	wrongEventKind := sampleValidTerminalWatchEvent(watchedThread)
	wrongEventKind.EventKind = "thread.created"
	wrongEventKindJSON := marshalWatchEventJSON(t, wrongEventKind)

	clearedRequiredFields := sampleValidTerminalWatchEvent(watchedThread)
	clearedRequiredFields.Envelope.MessageID = ""
	clearedRequiredFields.Envelope.From = ""
	clearedRequiredFields.Envelope.IdempotencyKey = ""
	clearedRequiredFields.Envelope.Security.Nonce = ""
	if err := clearedRequiredFields.Envelope.Validate(); err == nil {
		t.Fatal("expected clearedRequiredFields envelope to fail Validate()")
	}
	clearedRequiredFieldsJSON := marshalWatchEventJSON(t, clearedRequiredFields)

	minimalTypeOnlyJSON := `{"sequence":3,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"type":"task.result.final"}}`

	otherThreadBoth := sampleValidTerminalWatchEvent("thr_other")
	if err := otherThreadBoth.Envelope.Validate(); err != nil {
		t.Fatalf("otherThreadBoth.Envelope.Validate() error = %v", err)
	}
	otherThreadBothJSON := marshalWatchEventJSON(t, otherThreadBoth)

	otherThreadEnvelopeOnly := sampleValidTerminalWatchEvent(watchedThread)
	otherThreadEnvelopeOnly.Envelope.ThreadID = "thr_other"
	if err := otherThreadEnvelopeOnly.Envelope.Validate(); err != nil {
		t.Fatalf("otherThreadEnvelopeOnly.Envelope.Validate() error = %v", err)
	}
	otherThreadEnvelopeOnlyJSON := marshalWatchEventJSON(t, otherThreadEnvelopeOnly)

	otherThreadEventOnly := sampleValidTerminalWatchEvent(watchedThread)
	otherThreadEventOnly.ThreadID = "thr_other"
	otherThreadEventOnlyJSON := marshalWatchEventJSON(t, otherThreadEventOnly)

	cases := []struct {
		name          string
		body          string
		wantErrSubstr string
		wantLines     int
	}{
		{
			name: "wrong_sse_event_name_thread_created",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: thread.created\ndata: %s\n\n",
				createdJSON,
				validFinalJSON,
			),
			wantErrSubstr: "SSE event name",
			wantLines:     1,
		},
		{
			name: "wrong_sse_event_name_task_result_partial",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.partial\ndata: %s\n\n",
				createdJSON,
				validFinalJSON,
			),
			wantErrSubstr: "SSE event name",
			wantLines:     1,
		},
		{
			name: "missing_sse_event_name",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\ndata: %s\n\n",
				createdJSON,
				validFinalJSON,
			),
			wantErrSubstr: "SSE event name",
			wantLines:     1,
		},
		{
			name: "wrong_store_event_kind",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				wrongEventKindJSON,
			),
			wantErrSubstr: "event_kind",
			wantLines:     1,
		},
		{
			name: "envelope_fails_validate_cleared_required_fields",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				clearedRequiredFieldsJSON,
			),
			wantErrSubstr: "envelope validation",
			wantLines:     1,
		},
		{
			name: "envelope_fails_validate_only_type_present",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				minimalTypeOnlyJSON,
			),
			wantErrSubstr: "envelope validation",
			wantLines:     1,
		},
		{
			name: "different_thread_id_event_and_envelope",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				otherThreadBothJSON,
			),
			wantErrSubstr: "thread_id",
			wantLines:     1,
		},
		{
			name: "different_thread_id_envelope_only",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				otherThreadEnvelopeOnlyJSON,
			),
			wantErrSubstr: "envelope thread_id",
			wantLines:     1,
		},
		{
			name: "different_thread_id_event_wrapper_only",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				otherThreadEventOnlyJSON,
			),
			wantErrSubstr: "event thread_id",
			wantLines:     1,
		},
		{
			name: "invalid_terminal_candidate_before_valid_close_is_not_ignored",
			body: fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 2\nevent: thread.created\ndata: %s\n\nid: 3\nevent: task.result.final\ndata: %s\n\n",
				createdJSON,
				validFinalJSON,
				validFinalJSON,
			),
			wantErrSubstr: "SSE event name",
			wantLines:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.body)
			})
			if err == nil {
				t.Fatalf("watch command exited 0 on invalid terminal close, want non-zero error (stdout=%s)", rawOut)
			}
			if !strings.Contains(err.Error(), tc.wantErrSubstr) {
				t.Fatalf("watch command error = %v, want substring %q", err, tc.wantErrSubstr)
			}
			if len(lines) != tc.wantLines {
				t.Fatalf("stdout line count = %d, want %d (stdout=%s)", len(lines), tc.wantLines, rawOut)
			}
		})
	}
}

// WO-407@v2: verify a valid terminal close exits 0 while preserving comment lines, multi-line data, CRLF framing, and non-candidate frames.
func TestWatchCommandValidTerminalCloseAndPreservedSSEFraming(t *testing.T) {
	t.Helper()

	const watchedThread = "thr_123"
	createdJSON := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
	partialJSON := `{"sequence":2,"thread_id":"thr_123","event_kind":"envelope.appended","envelope":{"message_id":"msg_partial","thread_id":"thr_123","from":"worker.smokevm","to":["collector.nullbot"],"type":"task.result.partial","payload":{"chunk":"running smoke"},"reply_to":"msg_task","sent_at":"2026-04-17T00:00:00Z","idempotency_key":"idem_partial","trace":{"correlation_id":"corr_123","verified":true},"security":{"scheme":"ed25519","nonce":"nonce_partial","signed":false}}}`
	validFinal := sampleValidTerminalWatchEvent(watchedThread)
	finalJSON := marshalWatchEventJSON(t, validFinal)

	splitAt := strings.Index(finalJSON, `,"envelope":`)
	if splitAt < 0 {
		t.Fatalf("expected envelope field in %s", finalJSON)
	}
	finalLine1 := finalJSON[:splitAt+1]
	finalLine2 := finalJSON[splitAt+1:]

	t.Run("comments_and_multiline_data_valid_close", func(t *testing.T) {
		body := fmt.Sprintf(
			": keepalive\n\nid: 1\nevent: thread.created\ndata: %s\n\nid: 2\nevent: task.result.partial\ndata: %s\n\nid: 3\n: mid-frame comment\nevent: task.result.final\ndata: %s\ndata: %s\n\n: stream done\n",
			createdJSON,
			partialJSON,
			finalLine1,
			finalLine2,
		)
		lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, body)
		})
		if err != nil {
			t.Fatalf("watch command error = %v, want nil (stdout=%s)", err, rawOut)
		}
		if len(lines) != 3 {
			t.Fatalf("stdout line count = %d, want 3 (stdout=%s)", len(lines), rawOut)
		}
		var last store.ThreadEvent
		if err := json.Unmarshal(lines[2], &last); err != nil {
			t.Fatalf("Unmarshal(last line) error = %v", err)
		}
		if last.Envelope == nil || last.Envelope.Type != model.MessageTypeTaskResultFinal || last.Envelope.ThreadID != watchedThread {
			t.Fatalf("last event = %#v, want valid task.result.final for %s", last, watchedThread)
		}
	})

	t.Run("crlf_delimited_valid_close", func(t *testing.T) {
		body := fmt.Sprintf(
			"id: 1\r\nevent: thread.created\r\ndata: %s\r\n\r\nid: 3\r\nevent: task.result.final\r\ndata: %s\r\n\r\n",
			createdJSON,
			finalJSON,
		)
		lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, body)
		})
		if err != nil {
			t.Fatalf("watch command error = %v, want nil (stdout=%s)", err, rawOut)
		}
		if len(lines) != 2 {
			t.Fatalf("stdout line count = %d, want 2 (stdout=%s)", len(lines), rawOut)
		}
	})
}

// WO-407@v2: verify terminal close SSE event names are compared verbatim after stripping at most one optional leading space.
func TestWatchCommandExactTerminalEventName(t *testing.T) {
	const watchedThread = "thr_123"
	createdJSON := `{"sequence":1,"thread_id":"thr_123","event_kind":"thread.created"}`
	validFinal := sampleValidTerminalWatchEvent(watchedThread)
	if err := validFinal.Envelope.Validate(); err != nil {
		t.Fatalf("sampleValidTerminalWatchEvent().Envelope.Validate() error = %v", err)
	}
	finalJSON := marshalWatchEventJSON(t, validFinal)

	rejectCases := []struct {
		name      string
		eventLine string
	}{
		{
			name:      "trailing_space",
			eventLine: "event: task.result.final ",
		},
		{
			name:      "trailing_tab",
			eventLine: "event: task.result.final\t",
		},
		{
			name:      "two_leading_spaces",
			eventLine: "event:  task.result.final",
		},
		{
			name:      "leading_tab",
			eventLine: "event:\ttask.result.final",
		},
	}

	for _, tc := range rejectCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\n%s\ndata: %s\n\n",
				createdJSON,
				tc.eventLine,
				finalJSON,
			)
			lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			})
			if err == nil {
				t.Fatalf("watch command exited 0 for %q, want non-zero stream error (stdout=%s)", tc.eventLine, rawOut)
			}
			if !strings.Contains(err.Error(), "watch stream error:") || !strings.Contains(err.Error(), "SSE event name") {
				t.Fatalf("watch command error = %v, want watch stream error mentioning SSE event name", err)
			}
			if len(lines) != 1 {
				t.Fatalf("stdout line count = %d, want 1 (rejected terminal frame must not be emitted; stdout=%s)", len(lines), rawOut)
			}
		})
	}

	acceptCases := []struct {
		name      string
		eventLine string
	}{
		{
			name:      "one_leading_space",
			eventLine: "event: task.result.final",
		},
		{
			name:      "no_leading_space",
			eventLine: "event:task.result.final",
		},
	}

	for _, tc := range acceptCases {
		t.Run("accept_"+tc.name, func(t *testing.T) {
			body := fmt.Sprintf(
				"id: 1\nevent: thread.created\ndata: %s\n\nid: 3\n%s\ndata: %s\n\n",
				createdJSON,
				tc.eventLine,
				finalJSON,
			)
			lines, rawOut, err := executeWatchAgainstHandler(t, watchedThread, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, body)
			})
			if err != nil {
				t.Fatalf("watch command error = %v for %q, want nil (stdout=%s)", err, tc.eventLine, rawOut)
			}
			if len(lines) != 2 {
				t.Fatalf("stdout line count = %d, want 2 (stdout=%s)", len(lines), rawOut)
			}
			var last store.ThreadEvent
			if err := json.Unmarshal(lines[1], &last); err != nil {
				t.Fatalf("Unmarshal(last line) error = %v", err)
			}
			if last.Envelope == nil || last.Envelope.Type != model.MessageTypeTaskResultFinal || last.Envelope.ThreadID != watchedThread {
				t.Fatalf("last event = %#v, want valid task.result.final for %s", last, watchedThread)
			}
		})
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
