package runtime

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-25@v3: events arrive in order and the stream ends
func TestWatchThreadStreamsOrderedEventsAndClosesOnFinal(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	handler := NewHandler(st, openTestArtifactStore(t), nil)

	thread := sampleThread()
	mustCreateThread(t, handler, thread)

	task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "worker.smokevm")
	mustAppendMessage(t, handler, thread.ThreadID, task, http.StatusAccepted)

	accepted := sampleAcceptedEnvelope(task, "worker.smokevm", "msg_accept", "idem_accept", task.SentAt.Add(1*time.Minute))
	claimBody := marshalJSON(t, workerClaimRequest{
		WorkerID:         "worker.smokevm",
		TaskMessageID:    task.MessageID,
		AcceptedEnvelope: accepted,
		LeaseSeconds:     300,
	})
	claimReq := httptest.NewRequest(http.MethodPost, "/v0/workers/claim", bytes.NewReader(claimBody))
	claimReq.Header.Set("Content-Type", "application/json")
	claimRec := httptest.NewRecorder()
	handler.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusAccepted {
		t.Fatalf("claim status = %d, body = %s", claimRec.Code, claimRec.Body.String())
	}

	var claimResp workerClaimResponse
	if err := json.Unmarshal(claimRec.Body.Bytes(), &claimResp); err != nil {
		t.Fatalf("Unmarshal(claim) error = %v", err)
	}

	partial := model.Envelope{
		MessageID:      "msg_partial",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{task.From},
		Type:           model.MessageTypeTaskResultPart,
		Payload:        []byte(`{"chunk":"running smoke"}`),
		ReplyTo:        task.MessageID,
		SentAt:         task.SentAt.Add(2 * time.Minute),
		IdempotencyKey: "idem_partial",
		Trace: model.Trace{
			CorrelationID: task.Trace.CorrelationID,
		},
		Security: model.Security{
			Scheme: "ed25519",
			Nonce:  "nonce_partial",
		},
	}
	partialBody := marshalJSON(t, leasePartialRequest{
		WorkerID:       "worker.smokevm",
		ResultEnvelope: partial,
	})
	partialReq := httptest.NewRequest(
		http.MethodPost,
		"/v0/workers/leases/"+claimResp.Lease.LeaseID+"/partial",
		bytes.NewReader(partialBody),
	)
	partialReq.Header.Set("Content-Type", "application/json")
	partialRec := httptest.NewRecorder()
	handler.ServeHTTP(partialRec, partialReq)
	if partialRec.Code != http.StatusAccepted {
		t.Fatalf("partial status = %d, body = %s", partialRec.Code, partialRec.Body.String())
	}

	final := sampleResultEnvelope(task, "worker.smokevm", "msg_final", "idem_final", task.SentAt.Add(3*time.Minute))
	completeBody := marshalJSON(t, leaseCompleteRequest{
		WorkerID:       "worker.smokevm",
		ResultEnvelope: final,
	})
	completeReq := httptest.NewRequest(
		http.MethodPost,
		"/v0/workers/leases/"+claimResp.Lease.LeaseID+"/complete",
		bytes.NewReader(completeBody),
	)
	completeReq.Header.Set("Content-Type", "application/json")
	completeRec := httptest.NewRecorder()
	handler.ServeHTTP(completeRec, completeReq)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("complete status = %d, body = %s", completeRec.Code, completeRec.Body.String())
	}

	events := mustCollectWatchEvents(t, handler, thread.ThreadID, "")
	if len(events) < 5 {
		t.Fatalf("expected at least 5 events, got %d", len(events))
	}
	if events[len(events)-2].Envelope == nil || events[len(events)-2].Envelope.Type != model.MessageTypeTaskResultPart {
		t.Fatalf("expected penultimate event to be partial result, got %#v", events[len(events)-2])
	}
	if events[len(events)-1].Envelope == nil || events[len(events)-1].Envelope.Type != model.MessageTypeTaskResultFinal {
		t.Fatalf("expected final event to close the stream, got %#v", events[len(events)-1])
	}
}

// WO-25@v3: a resume skips events already seen
func TestWatchThreadResumesAfterLastEventID(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	handler := NewHandler(st, openTestArtifactStore(t), nil)

	thread := sampleThread()
	mustCreateThread(t, handler, thread)

	task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "worker.smokevm")
	mustAppendMessage(t, handler, thread.ThreadID, task, http.StatusAccepted)

	accepted := sampleAcceptedEnvelope(task, "worker.smokevm", "msg_accept", "idem_accept", task.SentAt.Add(1*time.Minute))
	claimBody := marshalJSON(t, workerClaimRequest{
		WorkerID:         "worker.smokevm",
		TaskMessageID:    task.MessageID,
		AcceptedEnvelope: accepted,
		LeaseSeconds:     300,
	})
	claimReq := httptest.NewRequest(http.MethodPost, "/v0/workers/claim", bytes.NewReader(claimBody))
	claimReq.Header.Set("Content-Type", "application/json")
	claimRec := httptest.NewRecorder()
	handler.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusAccepted {
		t.Fatalf("claim status = %d, body = %s", claimRec.Code, claimRec.Body.String())
	}

	var claimResp workerClaimResponse
	if err := json.Unmarshal(claimRec.Body.Bytes(), &claimResp); err != nil {
		t.Fatalf("Unmarshal(claim) error = %v", err)
	}

	partial := model.Envelope{
		MessageID:      "msg_partial",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{task.From},
		Type:           model.MessageTypeTaskResultPart,
		Payload:        []byte(`{"chunk":"running smoke"}`),
		ReplyTo:        task.MessageID,
		SentAt:         task.SentAt.Add(2 * time.Minute),
		IdempotencyKey: "idem_partial",
		Trace: model.Trace{
			CorrelationID: task.Trace.CorrelationID,
		},
		Security: model.Security{
			Scheme: "ed25519",
			Nonce:  "nonce_partial",
		},
	}
	if err := st.AppendLeaseResultPart(t.Context(), store.LocalCaller(), claimResp.Lease.LeaseID, "worker.smokevm", partial, partial.SentAt); err != nil {
		t.Fatalf("AppendLeaseResultPart() error = %v", err)
	}

	final := sampleResultEnvelope(task, "worker.smokevm", "msg_final", "idem_final", task.SentAt.Add(3*time.Minute))
	if _, err := st.CompleteLease(t.Context(), store.LocalCaller(), claimResp.Lease.LeaseID, "worker.smokevm", final, final.SentAt); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}

	allEvents, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 32)
	if err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	if len(allEvents) < 2 {
		t.Fatalf("expected seeded events, got %d", len(allEvents))
	}
	var resumeFrom int64
	for _, event := range allEvents {
		if event.Envelope != nil && event.Envelope.Type == model.MessageTypeTaskResultPart {
			resumeFrom = event.Sequence
			break
		}
	}
	if resumeFrom == 0 {
		t.Fatal("expected to find partial-result sequence")
	}

	events := mustCollectWatchEvents(t, handler, thread.ThreadID, jsonNumberString(resumeFrom))
	if len(events) != 1 {
		t.Fatalf("expected 1 resumed event, got %d", len(events))
	}
	if events[0].Envelope == nil || events[0].Envelope.Type != model.MessageTypeTaskResultFinal {
		t.Fatalf("expected resumed final result, got %#v", events[0])
	}
}

// WO-206@v2: pin the role watch requires, through the real handler with a key store.
func TestWatchThreadRequiresOperatorRole(t *testing.T) {
	handler, threadID, leaseID := newClosedWatchThreadWithAuth(t)
	watchPath := "/v0/threads/" + threadID + "/watch"

	t.Run("worker token is refused without event data", func(t *testing.T) {
		rec := getWithBearerToken(t, handler, watchPath, "worker-secret")
		body := rec.Body.String()
		if rec.Code != http.StatusForbidden {
			t.Errorf("worker watch status = %d, want %d", rec.Code, http.StatusForbidden)
		}
		if contentType := rec.Header().Get("Content-Type"); strings.HasPrefix(contentType, "text/event-stream") {
			t.Errorf("worker watch content type = %q, want no event stream", contentType)
		}
		for _, eventData := range []string{"data:", "event:", "msg_task", "msg_final", leaseID} {
			if strings.Contains(body, eventData) {
				t.Errorf("worker watch body contains event data %q", eventData)
			}
		}
	})

	t.Run("operator token gets the stream", func(t *testing.T) {
		rec := getWithBearerToken(t, handler, watchPath, "operator-secret")
		if rec.Code != http.StatusOK {
			t.Fatalf("operator watch status = %d, body = %s", rec.Code, rec.Body.String())
		}
		var events []store.ThreadEvent
		if err := readSSEEvents(rec.Body, &events); err != nil {
			t.Fatalf("readSSEEvents() error = %v", err)
		}
		if len(events) == 0 {
			t.Fatal("expected operator to receive events")
		}
		last := events[len(events)-1]
		if last.Envelope == nil || last.Envelope.Type != model.MessageTypeTaskResultFinal {
			t.Fatalf("expected final event to close the stream, got %#v", last)
		}
	})

	t.Run("missing token is unauthorized", func(t *testing.T) {
		rec := getWithBearerToken(t, handler, watchPath, "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("missing token watch status = %d, want %d", rec.Code, http.StatusUnauthorized)
		}
	})
}

// WO-206@v2: watch mirrors the thread read, so both must refuse a worker identically and cannot drift apart.
func TestWatchThreadAndGetThreadAnswerWorkerTheSame(t *testing.T) {
	handler, threadID, _ := newClosedWatchThreadWithAuth(t)
	threadPath := "/v0/threads/" + threadID

	getRec := getWithBearerToken(t, handler, threadPath, "worker-secret")
	watchRec := getWithBearerToken(t, handler, threadPath+"/watch", "worker-secret")

	if getRec.Code != http.StatusForbidden {
		t.Errorf("worker thread read status = %d, want %d", getRec.Code, http.StatusForbidden)
	}
	if watchRec.Code != getRec.Code {
		t.Errorf("worker watch status = %d, thread read status = %d, want the same", watchRec.Code, getRec.Code)
	}
	if !bytes.Equal(watchRec.Body.Bytes(), getRec.Body.Bytes()) {
		t.Error("worker watch body differs from thread read body, want the same")
	}
}

// WO-206@v2: seed a completed thread so a permitted watch ends by itself and holds lease data to check for.
func newClosedWatchThreadWithAuth(t *testing.T) (http.Handler, string, string) {
	t.Helper()

	st := openTestStore(t)
	handler := NewHandler(st, openTestArtifactStore(t), mustTestKeyStore(t))

	thread := sampleThread()
	mustCreateThreadWithAuth(t, handler, thread)
	task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "worker.smokevm")
	mustAppendMessageWithAuth(t, handler, thread.ThreadID, task, http.StatusAccepted)

	claimReq := httptest.NewRequest(http.MethodPost, "/v0/workers/claim", bytes.NewReader(marshalJSON(t, workerClaimRequest{
		WorkerID:         "worker.smokevm",
		TaskMessageID:    task.MessageID,
		AcceptedEnvelope: sampleAcceptedEnvelope(task, "worker.smokevm", "msg_accept", "idem_accept", task.SentAt.Add(1*time.Minute)),
		LeaseSeconds:     300,
	})))
	claimReq.Header.Set("Content-Type", "application/json")
	claimReq.Header.Set("Authorization", "Bearer worker-secret")
	claimRec := httptest.NewRecorder()
	handler.ServeHTTP(claimRec, claimReq)
	if claimRec.Code != http.StatusAccepted {
		t.Fatalf("claim status = %d, body = %s", claimRec.Code, claimRec.Body.String())
	}
	var claimResp workerClaimResponse
	if err := json.Unmarshal(claimRec.Body.Bytes(), &claimResp); err != nil {
		t.Fatalf("Unmarshal(claim) error = %v", err)
	}
	if claimResp.Lease.LeaseID == "" {
		t.Fatal("expected claim to return a lease id")
	}

	final := sampleResultEnvelope(task, "worker.smokevm", "msg_final", "idem_final", task.SentAt.Add(2*time.Minute))
	if _, err := st.CompleteLease(t.Context(), store.LocalCaller(), claimResp.Lease.LeaseID, "worker.smokevm", final, final.SentAt); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}

	return handler, thread.ThreadID, claimResp.Lease.LeaseID
}

// WO-206@v2: send the same GET with each caller's token; an empty token sends no Authorization header.
func getWithBearerToken(t *testing.T, handler http.Handler, path string, token string) *httptest.ResponseRecorder {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// WO-25@v3: collects a whole stream for assertions
func mustCollectWatchEvents(t *testing.T, handler http.Handler, threadID string, lastEventID string) []store.ThreadEvent {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/v0/threads/"+threadID+"/watch", nil)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	resp := rec.Result()
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watch status = %d", resp.StatusCode)
	}

	var events []store.ThreadEvent
	if err := readSSEEvents(resp.Body, &events); err != nil {
		t.Fatalf("readSSEEvents() error = %v", err)
	}

	return events
}

// WO-25@v3: formats a sequence for the resume header
func jsonNumberString(value int64) string {
	return strconv.FormatInt(value, 10)
}

// WO-25@v3: parses the event stream in tests
func readSSEEvents(body io.Reader, target *[]store.ThreadEvent) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var lines []string
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		var event store.ThreadEvent
		if err := json.Unmarshal([]byte(strings.Join(lines, "\n")), &event); err != nil {
			return err
		}
		*target = append(*target, event)
		lines = lines[:0]
		return nil
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			lines = append(lines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}

	return flush()
}

// WO-407@v2: capture individual SSE fields and any unframed lines so tests can verify explicit SSE error framing.
type rawSSEFrame struct {
	id       string
	event    string
	data     string
	rawLines []string
}

// WO-407@v2: read one SSE frame at a time from a live streaming HTTP response.
func readNextSSEFrame(scanner *bufio.Scanner) (rawSSEFrame, bool, error) {
	var frame rawSSEFrame
	var dataLines []string
	var sawField bool

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if sawField {
				frame.data = strings.Join(dataLines, "\n")
				return frame, true, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		sawField = true
		switch {
		case strings.HasPrefix(line, "id:"):
			frame.id = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			frame.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		default:
			frame.rawLines = append(frame.rawLines, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return rawSSEFrame{}, false, err
	}
	if sawField {
		frame.data = strings.Join(dataLines, "\n")
		return frame, true, nil
	}
	return rawSSEFrame{}, false, nil
}

// WO-407@v2: open a test store and return its SQLite file path for post-200 failure injection tests.
func openTestStoreWithPath(t *testing.T) (*store.Store, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "hivebus.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st, path
}

// WO-407@v2: execute a raw SQL mutation against the test SQLite file to inject mid-stream store failures.
func execWatchTestSQL(t *testing.T, dbPath string, query string, args ...any) {
	t.Helper()

	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() {
		_ = rawDB.Close()
	}()

	if _, err := rawDB.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("ExecContext() error = %v", err)
	}
}

// WO-407@v2: verify any store error after SSE HTTP 200 emits an explicit SSE error frame before closing.
func TestWatchThreadEmitsSSEErrorOnStoreFailureAfterHeadersFlushed(t *testing.T) {
	t.Helper()

	cases := []struct {
		name        string
		injectError func(t *testing.T, st *store.Store, dbPath string, threadID string)
	}{
		{
			name: "closed_store",
			injectError: func(t *testing.T, st *store.Store, _ string, _ string) {
				t.Helper()
				if err := st.Close(); err != nil {
					t.Fatalf("st.Close() error = %v", err)
				}
			},
		},
		{
			name: "unsupported_event_kind",
			injectError: func(t *testing.T, _ *store.Store, dbPath string, threadID string) {
				t.Helper()
				execWatchTestSQL(
					t,
					dbPath,
					`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
					threadID,
					"unknown.watch.kind",
					time.Date(2026, 4, 15, 7, 5, 0, 0, time.UTC).Format(time.RFC3339Nano),
					`{}`,
				)
			},
		},
		{
			name: "thread_deleted_mid_stream",
			injectError: func(t *testing.T, _ *store.Store, dbPath string, threadID string) {
				t.Helper()
				execWatchTestSQL(t, dbPath, `DELETE FROM thread_events WHERE thread_id = ?`, threadID)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, dbPath := openTestStoreWithPath(t)
			thread := sampleThread()
			mustSeedThread(t, st, thread)

			srv := httptest.NewServer(NewHandler(st, openTestArtifactStore(t), nil))
			defer srv.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v0/threads/"+thread.ThreadID+"/watch", nil)
			if err != nil {
				t.Fatalf("NewRequestWithContext() error = %v", err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("Do(watch) error = %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusOK {
				t.Fatalf("watch status = %d, want 200", resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
				t.Fatalf("Content-Type = %q, want text/event-stream", ct)
			}

			scanner := bufio.NewScanner(resp.Body)
			scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

			first, ok, err := readNextSSEFrame(scanner)
			if err != nil || !ok {
				t.Fatalf("read first SSE frame: ok=%v err=%v", ok, err)
			}
			if first.event != "thread.created" || first.id != "1" {
				t.Fatalf("first frame = %#v, want id=1 event=thread.created", first)
			}

			tc.injectError(t, st, dbPath, thread.ThreadID)

			errFrame, ok, err := readNextSSEFrame(scanner)
			if err != nil {
				t.Fatalf("read error SSE frame error = %v", err)
			}
			if !ok {
				t.Fatalf("watch stream closed silently after store failure; expected explicit SSE error event")
			}
			if len(errFrame.rawLines) > 0 {
				t.Fatalf("expected SSE-framed error event, got unframed raw lines %q", errFrame.rawLines)
			}
			if errFrame.event != "error" {
				t.Fatalf("error frame event = %q, want %q (frame=%#v)", errFrame.event, "error", errFrame)
			}
			if errFrame.id != "" {
				t.Fatalf("error frame must not set SSE id, got %q", errFrame.id)
			}

			var errResp errorResponse
			if err := json.Unmarshal([]byte(errFrame.data), &errResp); err != nil {
				t.Fatalf("Unmarshal(error frame data %q) error = %v", errFrame.data, err)
			}
			// WO-407@v2: whatever failed, the frame says only the fixed code
			if errResp.Error != watchErrorCode {
				t.Fatalf("error frame message = %q, want %q", errResp.Error, watchErrorCode)
			}

			extra, more, err := readNextSSEFrame(scanner)
			if err != nil {
				t.Fatalf("read trailing frame error = %v", err)
			}
			if more {
				t.Fatalf("expected stream to close after error event, got extra frame %#v", extra)
			}
		})
	}
}

// WO-407@v2: collect live SSE thread events for a cursor until idle across a poll interval to assert exact delivery without duplicates.
func collectLiveWatchEventsUntilIdle(
	t *testing.T,
	srv *httptest.Server,
	threadID string,
	lastEventID string,
	wantCount int,
) []store.ThreadEvent {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v0/threads/"+threadID+"/watch", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do(watch last_event_id=%q) error = %v", lastEventID, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("watch status = %d, want 200", resp.StatusCode)
	}

	type frameResult struct {
		frame rawSSEFrame
		err   error
	}
	ch := make(chan frameResult, 32)
	go func() {
		defer close(ch)
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for {
			frame, ok, scanErr := readNextSSEFrame(scanner)
			if scanErr != nil {
				ch <- frameResult{err: scanErr}
				return
			}
			if !ok {
				return
			}
			ch <- frameResult{frame: frame}
		}
	}()

	var events []store.ThreadEvent
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()

	for len(events) < wantCount {
		select {
		case res, ok := <-ch:
			if !ok {
				t.Fatalf("watch stream closed early with %d events, want %d", len(events), wantCount)
			}
			if res.err != nil {
				t.Fatalf("read live watch frame error = %v", res.err)
			}
			if res.frame.event == watchErrorEventName {
				t.Fatalf("unexpected SSE error frame: %s", res.frame.data)
			}
			var ev store.ThreadEvent
			if err := json.Unmarshal([]byte(res.frame.data), &ev); err != nil {
				t.Fatalf("Unmarshal(watch frame) error = %v", err)
			}
			events = append(events, ev)
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d events (got %d)", wantCount, len(events))
		}
	}

	idle := time.NewTimer(watchPollInterval + 100*time.Millisecond)
	defer idle.Stop()
	select {
	case res, ok := <-ch:
		if ok {
			if res.err != nil {
				t.Fatalf("unexpected read error during idle window: %v", res.err)
			}
			t.Fatalf("unexpected extra SSE frame during idle window: %#v", res.frame)
		}
	case <-idle.C:
	}

	cancel()
	for range ch {
	}

	return events
}

// WO-407@v2: assert an exact ordered sequence slice for watch replay checks.
func assertRuntimeWatchSequences(t *testing.T, events []store.ThreadEvent, want []int64) {
	t.Helper()

	if len(events) != len(want) {
		got := make([]int64, len(events))
		for i, ev := range events {
			got[i] = ev.Sequence
		}
		t.Fatalf("watch sequences = %v, want %v", got, want)
	}
	for i := range want {
		if events[i].Sequence != want[i] {
			t.Fatalf("events[%d].Sequence = %d, want %d", i, events[i].Sequence, want[i])
		}
	}
}

// WO-407@v2: verify a committed reported->collecting transition reaches a live runtime watcher as seq 2 and cursors 0, 1, 2 return [1,2], [2], [].
func TestWatchThreadStreamsCommittedTransitionAndResumeCursors(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	mustSeedThread(t, st, thread)

	srv := httptest.NewServer(NewHandler(st, openTestArtifactStore(t), nil))
	defer srv.Close()

	liveCtx, liveCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer liveCancel()

	req, err := http.NewRequestWithContext(liveCtx, http.MethodGet, srv.URL+"/v0/threads/"+thread.ThreadID+"/watch", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext() error = %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do(live watch) error = %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("live watch status = %d, want 200", resp.StatusCode)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	firstFrame, ok, err := readNextSSEFrame(scanner)
	if err != nil || !ok {
		t.Fatalf("read first live frame: ok=%v err=%v", ok, err)
	}
	if firstFrame.id != "1" || firstFrame.event != "thread.created" {
		t.Fatalf("first live frame = %#v, want id=1 event=thread.created", firstFrame)
	}

	transitionAt := thread.UpdatedAt.Add(1 * time.Minute)
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusCollecting, transitionAt); err != nil {
		t.Fatalf("TransitionThread() error = %v", err)
	}

	secondFrame, ok, err := readNextSSEFrame(scanner)
	if err != nil || !ok {
		t.Fatalf("read second live frame: ok=%v err=%v", ok, err)
	}
	if secondFrame.id != "2" || secondFrame.event != "thread.transitioned" {
		t.Fatalf("second live frame = %#v, want id=2 event=thread.transitioned", secondFrame)
	}
	var transitioned store.ThreadEvent
	if err := json.Unmarshal([]byte(secondFrame.data), &transitioned); err != nil {
		t.Fatalf("Unmarshal(transition frame) error = %v", err)
	}
	if transitioned.Sequence != 2 || transitioned.EventKind != "thread.transitioned" {
		t.Fatalf("transitioned event = %#v, want sequence=2 event_kind=thread.transitioned", transitioned)
	}
	if transitioned.Transition == nil || transitioned.Transition.Status != model.ThreadStatusCollecting || !transitioned.Transition.UpdatedAt.Equal(transitionAt) {
		t.Fatalf("transitioned payload = %#v, want collecting at %v", transitioned.Transition, transitionAt)
	}

	liveCancel()
	_ = resp.Body.Close()

	fromZero := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "0", 2)
	assertRuntimeWatchSequences(t, fromZero, []int64{1, 2})
	if fromZero[1].Transition == nil || fromZero[1].Transition.Status != model.ThreadStatusCollecting {
		t.Fatalf("fromZero[1].Transition = %#v, want collecting", fromZero[1].Transition)
	}

	fromOne := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "1", 1)
	assertRuntimeWatchSequences(t, fromOne, []int64{2})
	if fromOne[0].Transition == nil || fromOne[0].Transition.Status != model.ThreadStatusCollecting {
		t.Fatalf("fromOne[0].Transition = %#v, want collecting", fromOne[0].Transition)
	}

	fromTwo := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "2", 0)
	assertRuntimeWatchSequences(t, fromTwo, []int64{})
}

// WO-407@v2: verify uncommitted and rolled-back thread transitions stay invisible through the standalone HTTP runtime watch stream.
func TestWatchThreadHidesUncommittedTransitionOnRollback(t *testing.T) {
	t.Helper()

	st, dbPath := openTestStoreWithPath(t)
	thread := sampleThread()
	mustSeedThread(t, st, thread)

	srv := httptest.NewServer(NewHandler(st, openTestArtifactStore(t), nil))
	defer srv.Close()

	// Invalid reported->done transition must fail and remain invisible.
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusDone, thread.UpdatedAt.Add(1*time.Minute)); err == nil {
		t.Fatal("expected invalid reported->done transition to fail")
	}
	afterInvalid := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "0", 1)
	assertRuntimeWatchSequences(t, afterInvalid, []int64{1})

	// Hold an uncommitted transition inside a separate SQLite write transaction and verify runtime watch does not see it.
	rawDB, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	tx, err := rawDB.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx() error = %v", err)
	}
	transitionAt := thread.UpdatedAt.Add(2 * time.Minute)
	payload, err := json.Marshal(store.ThreadTransitionEvent{
		Status:    model.ThreadStatusCollecting,
		UpdatedAt: transitionAt,
	})
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("Marshal(transition) error = %v", err)
	}
	if _, err := tx.ExecContext(
		t.Context(),
		`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		thread.ThreadID,
		"thread.transitioned",
		transitionAt.Format(time.RFC3339Nano),
		payload,
	); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insert uncommitted transition error = %v", err)
	}

	duringTx := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "0", 1)
	assertRuntimeWatchSequences(t, duringTx, []int64{1})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx.Rollback() error = %v", err)
	}

	afterRollback := collectLiveWatchEventsUntilIdle(t, srv, thread.ThreadID, "0", 1)
	assertRuntimeWatchSequences(t, afterRollback, []int64{1})
}

// WO-407@v2: verify standalone runtime watch replays more than 128 events across pages with ordered partial results and no duplicates on resume.
func TestWatchThreadMultiPageReplayOver128AndOrderedPartialsNoDuplicateOnResume(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	handler := NewHandler(st, openTestArtifactStore(t), nil)

	thread := sampleThread()
	mustCreateThread(t, handler, thread)

	task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", "worker.smokevm")
	mustAppendMessage(t, handler, thread.ThreadID, task, http.StatusAccepted)

	accepted := sampleAcceptedEnvelope(task, "worker.smokevm", "msg_accept", "idem_accept", task.SentAt.Add(1*time.Second))
	lease, err := st.ClaimTask(t.Context(), store.LocalCaller(), "worker.smokevm", task.MessageID, accepted, 5*time.Minute, accepted.SentAt)
	if err != nil {
		t.Fatalf("ClaimTask() error = %v", err)
	}

	const partialCount = 130
	for i := 1; i <= partialCount; i++ {
		idx := strconv.Itoa(i)
		partial := model.Envelope{
			MessageID:      "msg_partial_" + idx,
			ThreadID:       thread.ThreadID,
			From:           "worker.smokevm",
			To:             []string{task.From},
			Type:           model.MessageTypeTaskResultPart,
			Payload:        []byte(fmt.Sprintf(`{"chunk":%d}`, i)),
			ReplyTo:        task.MessageID,
			SentAt:         accepted.SentAt.Add(time.Duration(i) * time.Second),
			IdempotencyKey: "idem_partial_" + idx,
			Trace: model.Trace{
				CorrelationID: task.Trace.CorrelationID,
			},
			Security: model.Security{
				Scheme: "ed25519",
				Nonce:  "nonce_partial_" + idx,
			},
		}
		if err := st.AppendLeaseResultPart(t.Context(), store.LocalCaller(), lease.LeaseID, "worker.smokevm", partial, partial.SentAt); err != nil {
			t.Fatalf("AppendLeaseResultPart(%d) error = %v", i, err)
		}
	}

	final := sampleResultEnvelope(
		task,
		"worker.smokevm",
		"msg_final",
		"idem_final",
		accepted.SentAt.Add(time.Duration(partialCount+1)*time.Second),
	)
	if _, err := st.CompleteLease(t.Context(), store.LocalCaller(), lease.LeaseID, "worker.smokevm", final, final.SentAt); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}

	// Expected sequence layout: 1 thread.created, 2 task request, 3 lease receipt, 4 task.accepted, 5..134 partials (130), 135 task.result.final.
	const wantTotal = 4 + partialCount + 1
	allEvents := mustCollectWatchEvents(t, handler, thread.ThreadID, "")
	if len(allEvents) != wantTotal {
		t.Fatalf("collected %d events across pages, want %d", len(allEvents), wantTotal)
	}

	seen := make(map[int64]bool, wantTotal)
	partIdx := 0
	for i, ev := range allEvents {
		wantSeq := int64(i + 1)
		if ev.Sequence != wantSeq {
			t.Fatalf("allEvents[%d].Sequence = %d, want %d", i, ev.Sequence, wantSeq)
		}
		if seen[ev.Sequence] {
			t.Fatalf("duplicate sequence %d in multi-page replay", ev.Sequence)
		}
		seen[ev.Sequence] = true
		if ev.Envelope != nil && ev.Envelope.Type == model.MessageTypeTaskResultPart {
			partIdx++
			wantID := "msg_partial_" + strconv.Itoa(partIdx)
			if ev.Envelope.MessageID != wantID {
				t.Fatalf("partial %d message_id = %q, want %q", partIdx, ev.Envelope.MessageID, wantID)
			}
		}
	}
	if partIdx != partialCount {
		t.Fatalf("partial count = %d, want %d", partIdx, partialCount)
	}
	if allEvents[len(allEvents)-1].Envelope == nil || allEvents[len(allEvents)-1].Envelope.Type != model.MessageTypeTaskResultFinal {
		t.Fatalf("last event = %#v, want task.result.final", allEvents[len(allEvents)-1])
	}

	// Resume from the page boundary (128) and from mid-first-page (60) without duplicates.
	for _, cursor := range []int64{128, 60} {
		resumed := mustCollectWatchEvents(t, handler, thread.ThreadID, jsonNumberString(cursor))
		wantLen := wantTotal - int(cursor)
		if len(resumed) != wantLen {
			t.Fatalf("resume(after=%d) count = %d, want %d", cursor, len(resumed), wantLen)
		}
		resumedSeen := make(map[int64]bool, len(resumed))
		for i, ev := range resumed {
			wantSeq := cursor + int64(i+1)
			if ev.Sequence != wantSeq {
				t.Fatalf("resume(after=%d)[%d].Sequence = %d, want %d", cursor, i, ev.Sequence, wantSeq)
			}
			if resumedSeen[ev.Sequence] {
				t.Fatalf("duplicate sequence %d on resume(after=%d)", ev.Sequence, cursor)
			}
			resumedSeen[ev.Sequence] = true
		}
		if resumed[len(resumed)-1].Envelope == nil || resumed[len(resumed)-1].Envelope.Type != model.MessageTypeTaskResultFinal {
			t.Fatalf("resume(after=%d) last event = %#v, want task.result.final", cursor, resumed[len(resumed)-1])
		}
	}
}
