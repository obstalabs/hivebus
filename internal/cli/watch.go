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
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/safetext"
	"github.com/obstalabs/hivebus/internal/store"
	"github.com/spf13/cobra"
)

// WO-407@v2: sentinel error returned when an SSE watch stream ends without a terminal close event.
var errWatchStreamIncomplete = errors.New("watch stream ended without terminal close event")

// WO-407@v2: sentinel error returned when an SSE watch stream ends mid-frame or mid-line without a blank-line terminator.
var errWatchStreamTruncated = errors.New("watch stream ended with truncated SSE frame")

// WO-407@v2: store event_kind value for appended envelope events, matching internal/store.
const watchEnvelopeEventKind = "envelope.appended"

// WO-407@v2: distinguish explicit server SSE error frames from transport EOF or caller cancellation.
type watchStreamError struct {
	message string
}

// WO-407@v2: format explicit SSE stream errors for CLI non-zero exit output.
func (e watchStreamError) Error() string {
	if strings.TrimSpace(e.message) == "" {
		return "watch stream error"
	}
	return "watch stream error: " + e.message
}

// WO-114: keep watch client injection owned by watch, not ask.
type watchHTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// WO-25@v3: follows one thread's events live
func newWatchCommand() *cobra.Command {
	var addr string
	var token string
	var lastEventID string

	cmd := &cobra.Command{
		Use:   "watch <thread-id>",
		Short: "Watch a live thread over SSE",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if token == "" {
				token = os.Getenv("HIVEBUS_TOKEN")
			}
			return runWatch(cmd.Context(), cmd.OutOrStdout(), addr, args[0], token, lastEventID)
		},
	}

	cmd.Flags().StringVar(&addr, "addr", "http://127.0.0.1:7081", "Hivebus base URL")
	// WO-206@v2: the server refuses worker tokens on watch, so the help names the role it needs.
	cmd.Flags().StringVar(&token, "token", "", "Bearer token for the Hivebus runtime; watch needs an operator token")
	cmd.Flags().StringVar(&lastEventID, "last-event-id", "", "Resume from a previously seen SSE event ID")

	return cmd
}

// WO-25@v3: follows a thread's events from the command line
func runWatch(
	ctx context.Context,
	out io.Writer,
	addr string,
	threadID string,
	token string,
	lastEventID string,
) error {
	return runWatchWithClient(ctx, out, plainClient, addr, threadID, token, lastEventID)
}

// WO-113: watching takes its HTTP client as an argument, so tests can inject
func runWatchWithClient(
	ctx context.Context,
	out io.Writer,
	client watchHTTPDoer,
	addr string,
	threadID string,
	token string,
	lastEventID string,
) error {
	// WO-407@v2: default nil command contexts to background so direct cobra execution stays valid.
	if ctx == nil {
		ctx = context.Background()
	}
	if client == nil {
		// WO-482@v1: the shared client refuses every redirect
		client = plainClient // WO-113: keep tests scoped without a mutable package-global client hook.
	}
	if strings.TrimSpace(threadID) == "" {
		return errors.New("thread id is required")
	}

	// WO-445@v1: connecting and the headers are limited; the stream stays open
	requestContext, cancel := context.WithCancel(ctx)
	defer cancel()
	headerLimit := time.AfterFunc(clientRequestLimit, cancel)
	defer headerLimit.Stop()

	req, err := http.NewRequestWithContext(
		requestContext,
		http.MethodGet,
		strings.TrimRight(addr, "/")+"/v0/threads/"+threadID+"/watch",
		nil,
	)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if strings.TrimSpace(lastEventID) != "" {
		req.Header.Set("Last-Event-ID", strings.TrimSpace(lastEventID))
	}

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() == nil && requestContext.Err() != nil {
			return fmt.Errorf("watch: the server did not answer within %s: %w", clientRequestLimit, err)
		}
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		var response struct {
			Error string `json:"error"`
		}
		// WO-445@v1: the limit keeps running over an error reply, and only so much of it is read
		decoder := json.NewDecoder(io.LimitReader(resp.Body, clientReplyLimit))
		if err := decoder.Decode(&response); err == nil && strings.TrimSpace(response.Error) != "" {
			return errors.New(response.Error)
		}
		return fmt.Errorf("watch request failed: %s", resp.Status)
	}
	headerLimit.Stop() // WO-445@v1: the stream has begun

	// WO-407@v2: return explicit server SSE errors directly, otherwise preserve caller context cancellation on early stop.
	if err := consumeSSE(out, resp.Body, threadID); err != nil {
		var streamErr watchStreamError
		if !errors.As(err, &streamErr) && ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}

// WO-407@v2: parse SSE frames, fail on explicit error events, and require a terminal close event before exiting zero.
// WO-25@v3: prints each streamed event as one JSON line
func consumeSSE(out io.Writer, body io.Reader, watchedThreadID string) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	// WO-407@v2: require newline-terminated SSE lines so mid-line EOF fails closed as a truncated frame.
	scanner.Split(scanSSELine)

	var eventName string
	var frameID string
	var dataLines []string
	var frameBytes int // WO-445@v2: bytes of the lines of the current event
	var hasPendingFrame bool
	var sawTerminalClose bool

	flush := func() error {
		hasPendingFrame = false
		// WO-407@v2: an id line counts for its own frame only
		currentID := frameID
		frameID = ""
		if len(dataLines) == 0 && eventName == "" {
			return nil
		}

		currentEvent := eventName
		rawData := strings.Join(dataLines, "\n")
		eventName = ""
		dataLines = dataLines[:0]

		if currentEvent == "error" {
			return parseWatchStreamError(rawData)
		}
		if rawData == "" {
			return nil
		}

		var event store.ThreadEvent
		if err := json.Unmarshal([]byte(rawData), &event); err != nil {
			return err
		}

		// WO-407@v2: validate candidate terminal close events before emitting output or accepting stream completion.
		isTerminal := isTerminalWatchEvent(event)
		if isTerminal {
			if err := validateTerminalWatchEvent(currentEvent, event, watchedThreadID); err != nil {
				return err
			}
			// WO-407@v2: a close whose resume cursor is absent or wrong is not a clean end
			if event.Sequence <= 0 || currentID != strconv.FormatInt(event.Sequence, 10) {
				return watchStreamError{message: "invalid terminal watch event: id line does not match the event sequence"}
			}
		}

		encoded, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if _, err := out.Write(safetext.JSON(encoded)); err != nil { // WO-485@v1
			return err
		}
		if _, err := io.WriteString(out, "\n"); err != nil {
			return err
		}

		sawTerminalClose = isTerminal
		return nil
	}

	for scanner.Scan() {
		raw := scanner.Text()
		line := strings.TrimSuffix(raw, "\r") // WO-445@v3: no part of the line, though it counts
		if line == "" {
			frameBytes = 0 // WO-445@v2: the size starts again with each event
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		// WO-445@v2: one event has a largest size, as every reply does; every line of it counts, whatever it holds
		frameBytes += len(raw) + 1
		if int64(frameBytes) > clientReplyLimit {
			return fmt.Errorf("watch: an event is larger than %d bytes", clientReplyLimit)
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		// WO-407@v2: track unterminated non-comment SSE lines so EOF before a blank line discards the frame and errors.
		hasPendingFrame = true
		// WO-407@v2: a line without a colon names a field with an empty value, which replaces the earlier one
		field, value, hasColon := strings.Cut(line, ":")
		// The SSE grammar allows one space after the colon; names and ids are otherwise kept verbatim.
		value = strings.TrimPrefix(value, " ")
		switch field {
		// WO-407@v2: keep the frame's id
		case "id":
			frameID = value
		// WO-407@v2: capture SSE event names so error frames are handled separately from thread events.
		case "event":
			eventName = value
		case "data":
			if !hasColon {
				dataLines = dataLines[:0]
				continue
			}
			dataLines = append(dataLines, strings.TrimSpace(value))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	// WO-407@v2: discard any frame cut off before its terminating blank line and fail closed.
	if hasPendingFrame {
		return errWatchStreamTruncated
	}
	// WO-407@v2: fail closed when EOF is reached without a terminal close event.
	if !sawTerminalClose {
		return errWatchStreamIncomplete
	}

	return nil
}

// WO-407@v2: split SSE lines on LF (stripping optional CR) and fail closed when EOF arrives mid-line without a line terminator.
func scanSSELine(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil // WO-445@v3: with its \r, which counts
	}
	if atEOF {
		return 0, nil, errWatchStreamTruncated
	}
	return 0, nil, nil
}

// WO-407@v2: match the runtime watch terminal close rule so only task.result.final closes a stream cleanly.
func isTerminalWatchEvent(event store.ThreadEvent) bool {
	return event.Envelope != nil && event.Envelope.Type == model.MessageTypeTaskResultFinal
}

// WO-407@v2: reject candidate task.result.final frames whose SSE event name, event_kind, envelope fields, or thread_id fail terminal close checks.
func validateTerminalWatchEvent(eventName string, event store.ThreadEvent, watchedThreadID string) error {
	if event.Envelope == nil {
		return watchStreamError{message: "invalid terminal watch event: missing envelope"}
	}
	expectedEventName := string(event.Envelope.Type)
	if eventName != expectedEventName {
		return watchStreamError{
			message: fmt.Sprintf(
				"invalid terminal watch event: SSE event name %q does not match %q",
				eventName,
				expectedEventName,
			),
		}
	}
	if event.EventKind != watchEnvelopeEventKind {
		return watchStreamError{
			message: fmt.Sprintf(
				"invalid terminal watch event: event_kind %q does not match %q",
				event.EventKind,
				watchEnvelopeEventKind,
			),
		}
	}
	if err := event.Envelope.Validate(); err != nil {
		return watchStreamError{
			message: fmt.Sprintf("invalid terminal watch event: envelope validation failed: %v", err),
		}
	}
	if event.Envelope.ThreadID != watchedThreadID {
		return watchStreamError{
			message: fmt.Sprintf(
				"invalid terminal watch event: envelope thread_id %q does not match watched thread %q",
				event.Envelope.ThreadID,
				watchedThreadID,
			),
		}
	}
	if event.ThreadID != watchedThreadID {
		return watchStreamError{
			message: fmt.Sprintf(
				"invalid terminal watch event: event thread_id %q does not match watched thread %q",
				event.ThreadID,
				watchedThreadID,
			),
		}
	}
	return nil
}

// WO-407@v2: extract a structured or raw error message from an explicit SSE error frame.
func parseWatchStreamError(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return watchStreamError{}
	}

	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err == nil && strings.TrimSpace(payload.Error) != "" {
		return watchStreamError{message: strings.TrimSpace(payload.Error)}
	}
	return watchStreamError{message: trimmed}
}
