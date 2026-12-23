package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	"github.com/obstalabs/hivebus/internal/store"
)

// WO-407@v2: a closing event ends the watch cleanly only when its id line equals its own sequence
func TestWatchTerminalCloseNeedsMatchingID(t *testing.T) {
	const threadID = "thr_close_id"
	at := time.Date(2026, 4, 15, 7, 0, 0, 0, time.UTC)
	envelope := model.Envelope{
		MessageID:      "msg_final",
		ThreadID:       threadID,
		From:           "worker.one",
		To:             []string{"collector.nullbot"},
		Type:           model.MessageTypeTaskResultFinal,
		Payload:        json.RawMessage(`{"ok":true}`),
		SentAt:         at,
		IdempotencyKey: "idem_final",
		Trace:          model.Trace{CorrelationID: threadID, SpanID: "span", Model: "test"},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce", Signature: "sig", Signed: true},
	}

	for name, tc := range map[string]struct {
		idLine   string
		sequence int64
		clean    bool
	}{
		"bare id after a match": {"id: 3\nid\n", 3, false},
		"matching":              {"id: 3\n", 3, true},
		"missing":               {"", 3, false},
		"mismatched":            {"id: 4\n", 3, false},
		"non-numeric":           {"id: three\n", 3, false},
		"zero":                  {"id: 0\n", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			payload, err := json.Marshal(store.ThreadEvent{
				Sequence:  tc.sequence,
				ThreadID:  threadID,
				EventKind: watchEnvelopeEventKind,
				Envelope:  &envelope,
			})
			if err != nil {
				t.Fatalf("Marshal() error = %v", err)
			}
			stream := tc.idLine + "event: task.result.final\ndata: " + string(payload) + "\n\n"

			err = consumeSSE(io.Discard, strings.NewReader(stream), threadID)
			if tc.clean && err != nil {
				t.Fatalf("consumeSSE() error = %v, want clean close", err)
			}
			if !tc.clean && (err == nil || !strings.Contains(err.Error(), "id line")) {
				t.Fatalf("consumeSSE() error = %v, want an id line refusal", err)
			}
		})
	}
}

// WO-407@v2: a field line without a colon has an empty value and replaces the earlier one
func TestWatchBareFieldLineReplacesTheValue(t *testing.T) {
	const threadID = "thr_bare_field"
	event := sampleValidTerminalWatchEvent(threadID)
	payload, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	head := "id: 3\nevent: task.result.final\ndata: " + string(payload) + "\n"

	if err := consumeSSE(io.Discard, strings.NewReader(head+"\n"), threadID); err != nil {
		t.Fatalf("consumeSSE() error = %v, want the unchanged frame to close", err)
	}
	for _, field := range []string{"id", "event", "data"} {
		if err := consumeSSE(io.Discard, strings.NewReader(head+field+"\n\n"), threadID); err == nil {
			t.Errorf("bare %q line: consumeSSE() error = nil, want a refused close", field)
		}
	}
}
