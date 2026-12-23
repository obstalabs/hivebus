package runtime

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-25@v3: how often a watch looks for new events
const watchPollInterval = 250 * time.Millisecond

// WO-407@v2: SSE event name emitted when the watch stream encounters an error after HTTP 200 headers are flushed.
const watchErrorEventName = "error"

// WO-407@v2: the only error text the watch route sends once a thread is involved
const watchErrorCode = "watch_stream_failed"

// WO-407@v2: mark pre-write event encoding errors so the handler emits an SSE error frame only when the connection is still writable.
type watchEncodeError struct {
	err error
}

// WO-407@v2: expose the underlying watch event encoding error message.
func (e watchEncodeError) Error() string {
	return e.err.Error()
}

// WO-407@v2: preserve error unwrapping for watch event encoding failures.
func (e watchEncodeError) Unwrap() error {
	return e.err
}

// WO-25@v3: streams thread events live and closes on the final result
func (s *server) handleWatchThread(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, errors.New("streaming is not supported"))
		return
	}

	threadID := r.PathValue("threadID")
	afterSequence, err := parseLastEventID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}

	if _, err := s.store.LoadThread(r.Context(), threadID); err != nil {
		switch {
		case errors.Is(err, store.ErrThreadNotFound):
			writeError(w, http.StatusNotFound, err)
		default:
			// WO-407@v2: a decode or validation error quotes the stored record, so only the code is sent
			writeError(w, http.StatusInternalServerError, errors.New(watchErrorCode))
		}
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	ticker := time.NewTicker(watchPollInterval)
	defer ticker.Stop()

	for {
		events, err := s.store.ListThreadEvents(r.Context(), threadID, afterSequence, 128)
		// WO-407@v2: emit an explicit SSE error event on any post-200 store failure instead of silently closing or writing raw HTTP JSON.
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			_ = writeWatchError(w)
			flusher.Flush()
			return
		}

		for _, event := range events {
			if err := writeWatchEvent(w, event); err != nil {
				// WO-407@v2: emit an SSE error event if event encoding fails before writing to the stream.
				var encodeErr watchEncodeError
				if errors.As(err, &encodeErr) && r.Context().Err() == nil {
					_ = writeWatchError(w)
					flusher.Flush()
				}
				return
			}
			flusher.Flush()
			afterSequence = event.Sequence
			if watchEventCloses(event) {
				return
			}
		}

		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
	}
}

// WO-25@v3: a reconnecting watcher resumes where it stopped
func parseLastEventID(r *http.Request) (int64, error) {
	value := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if value == "" {
		value = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}
	if value == "" {
		return 0, nil
	}

	lastEventID, err := strconv.ParseInt(value, 10, 64)
	if err != nil || lastEventID < 0 {
		return 0, errors.New("last-event-id must be a non-negative integer")
	}

	return lastEventID, nil
}

// WO-407@v2: buffer an SSE thread event frame before writing so encoding failures never leave a partial frame on the wire.
// WO-25@v3: writes one server-sent event with its sequence
func writeWatchEvent(w http.ResponseWriter, event store.ThreadEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return watchEncodeError{err: fmt.Errorf("marshal watch event: %w", err)}
	}

	var frame strings.Builder
	_, _ = fmt.Fprintf(&frame, "id: %d\n", event.Sequence)
	_, _ = fmt.Fprintf(&frame, "event: %s\n", sseEventName(event))
	for _, line := range strings.Split(string(payload), "\n") {
		_, _ = fmt.Fprintf(&frame, "data: %s\n", line)
	}
	frame.WriteString("\n")
	_, err = io.WriteString(w, frame.String())
	return err
}

// WO-407@v2: write an explicit SSE error frame after HTTP 200 so clients receive the failure before stream close.
// WO-407@v2: the frame carries the fixed code, never the failure's own text
func writeWatchError(w http.ResponseWriter) error {
	payload, marshalErr := json.Marshal(errorResponse{Error: watchErrorCode})
	if marshalErr != nil {
		return fmt.Errorf("marshal watch error: %w", marshalErr)
	}

	var frame strings.Builder
	_, _ = fmt.Fprintf(&frame, "event: %s\n", watchErrorEventName)
	for _, line := range strings.Split(string(payload), "\n") {
		_, _ = fmt.Fprintf(&frame, "data: %s\n", line)
	}
	frame.WriteString("\n")
	_, writeErr := io.WriteString(w, frame.String())
	return writeErr
}

// WO-25@v3: event names follow the message type
func sseEventName(event store.ThreadEvent) string {
	if event.Envelope != nil {
		return string(event.Envelope.Type)
	}
	return event.EventKind
}

// WO-25@v3: the final result ends the stream
func watchEventCloses(event store.ThreadEvent) bool {
	return event.Envelope != nil && event.Envelope.Type == model.MessageTypeTaskResultFinal
}
