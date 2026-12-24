package store

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-25@v3: replay order matches append order
func TestListThreadEventsReplaysInSequenceOrder(t *testing.T) {
	t.Helper()

	st, err := Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	request := sampleEnvelope(thread.ThreadID, "msg_task", "idem_task")
	request.To = []string{"worker.smokevm"} // WO-420@v2: only a named worker may claim.
	if err := st.AppendEnvelope(t.Context(), request); err != nil {
		t.Fatalf("AppendEnvelope(task) error = %v", err)
	}

	accepted := model.Envelope{
		MessageID:      "msg_accept",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{request.From},
		Type:           model.MessageTypeTaskAccepted,
		Payload:        []byte(`{"status":"accepted"}`),
		ReplyTo:        request.MessageID,
		SentAt:         request.SentAt.Add(1 * time.Minute),
		IdempotencyKey: "idem_accept",
		Trace: model.Trace{
			CorrelationID: request.Trace.CorrelationID,
		},
		Security: model.Security{
			Scheme: "ed25519",
			Nonce:  "nonce_accept",
		},
	}
	lease, err := st.ClaimTask(t.Context(), LocalCaller(), "worker.smokevm", request.MessageID, accepted, 5*time.Minute, request.SentAt.Add(1*time.Minute))
	if err != nil {
		t.Fatalf("ClaimTask() error = %v", err)
	}

	partial := model.Envelope{
		MessageID:      "msg_partial",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{request.From},
		Type:           model.MessageTypeTaskResultPart,
		Payload:        []byte(`{"chunk":"running smoke"}`),
		ReplyTo:        request.MessageID,
		SentAt:         request.SentAt.Add(2 * time.Minute),
		IdempotencyKey: "idem_partial",
		Trace: model.Trace{
			CorrelationID: request.Trace.CorrelationID,
		},
		Security: model.Security{
			Scheme: "ed25519",
			Nonce:  "nonce_partial",
		},
	}
	if err := st.AppendLeaseResultPart(t.Context(), LocalCaller(), lease.LeaseID, "worker.smokevm", partial, partial.SentAt); err != nil {
		t.Fatalf("AppendLeaseResultPart() error = %v", err)
	}

	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(events))
	}
	for i := 1; i < len(events); i++ {
		if events[i].Sequence <= events[i-1].Sequence {
			t.Fatalf("expected increasing sequences, got %#v then %#v", events[i-1], events[i])
		}
	}
	if events[4].Envelope == nil || events[4].Envelope.Type != model.MessageTypeTaskResultPart {
		t.Fatalf("expected partial result event, got %#v", events[4])
	}
}

// WO-25@v3: a resume returns only newer events
func TestListThreadEventsResumesAfterLastSequence(t *testing.T) {
	t.Helper()

	st, err := Open(filepath.Join(t.TempDir(), "hivebus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	first := sampleEnvelope(thread.ThreadID, "msg_1", "idem_1")
	second := sampleEnvelope(thread.ThreadID, "msg_2", "idem_2")
	second.SentAt = first.SentAt.Add(1 * time.Minute)
	if err := st.AppendEnvelope(t.Context(), first); err != nil {
		t.Fatalf("AppendEnvelope(first) error = %v", err)
	}
	if err := st.AppendEnvelope(t.Context(), second); err != nil {
		t.Fatalf("AppendEnvelope(second) error = %v", err)
	}

	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 2, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 resumed event, got %d", len(events))
	}
	if events[0].Envelope == nil || events[0].Envelope.MessageID != second.MessageID {
		t.Fatalf("expected second resumed envelope, got %#v", events[0])
	}
}

// WO-407@v2: reproduce thread.transitioned replay failure and verify resume cursors 0, 1, and 2.
func TestListThreadEventsDecodesCommittedTransitionAndResumeCursors(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	transitionAt := thread.UpdatedAt.Add(1 * time.Minute)
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusCollecting, transitionAt); err != nil {
		t.Fatalf("TransitionThread() error = %v", err)
	}

	fromZero, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=0) error = %v", err)
	}
	assertWatchEventSequences(t, fromZero, []int64{1, 2})
	if fromZero[0].EventKind != eventKindThreadCreated {
		t.Fatalf("fromZero[0].EventKind = %q, want %q", fromZero[0].EventKind, eventKindThreadCreated)
	}
	if fromZero[0].Thread == nil || fromZero[0].Thread.Status != model.ThreadStatusReported {
		t.Fatalf("fromZero[0].Thread = %#v, want reported thread", fromZero[0].Thread)
	}
	if fromZero[1].EventKind != eventKindThreadTransition {
		t.Fatalf("fromZero[1].EventKind = %q, want %q", fromZero[1].EventKind, eventKindThreadTransition)
	}
	if fromZero[1].Transition == nil || fromZero[1].Transition.Status != model.ThreadStatusCollecting || !fromZero[1].Transition.UpdatedAt.Equal(transitionAt) {
		t.Fatalf("fromZero[1].Transition = %#v, want collecting at %v", fromZero[1].Transition, transitionAt)
	}

	fromOne, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 1, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=1) error = %v", err)
	}
	assertWatchEventSequences(t, fromOne, []int64{2})
	if fromOne[0].EventKind != eventKindThreadTransition {
		t.Fatalf("fromOne[0].EventKind = %q, want %q", fromOne[0].EventKind, eventKindThreadTransition)
	}
	if fromOne[0].Transition == nil || fromOne[0].Transition.Status != model.ThreadStatusCollecting {
		t.Fatalf("fromOne[0].Transition = %#v, want collecting", fromOne[0].Transition)
	}

	fromTwo, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 2, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=2) error = %v", err)
	}
	assertWatchEventSequences(t, fromTwo, []int64{})
}

// WO-407@v2: verify promotion.pending decodes independently without leaking into verified envelopes or widening snapshot visibility.
func TestListThreadEventsDecodesPromotionPendingIndependently(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	pendingEnvelope := sampleEnvelope(thread.ThreadID, "msg_diag_pending", "idem_diag_pending")
	pendingEnvelope.Type = model.MessageTypeDiagnosisPropose
	pendingEnvelope.Trace.Verified = true
	pendingEnvelope.Trace.PromotionStatus = model.PromotionStatusPending
	record := PromotionPendingRecord{
		PendingMessageID: "pending_msg_diag_1",
		Envelope:         pendingEnvelope,
		Status:           model.PromotionStatusPending,
		UpdatedAt:        pendingEnvelope.SentAt,
	}
	if err := st.RecordPromotionPending(t.Context(), record); err != nil {
		t.Fatalf("RecordPromotionPending() error = %v", err)
	}

	snapshot, err := st.LoadThread(t.Context(), thread.ThreadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if len(snapshot.PendingPromotions) != 1 {
		t.Fatalf("expected 1 snapshot pending promotion, got %d", len(snapshot.PendingPromotions))
	}

	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 1, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 promotion.pending event, got %d", len(events))
	}
	if events[0].EventKind != eventKindPromotionPending {
		t.Fatalf("events[0].EventKind = %q, want %q", events[0].EventKind, eventKindPromotionPending)
	}
	if events[0].Envelope != nil {
		t.Fatalf("promotion.pending must not populate verified Envelope field, got %#v", events[0].Envelope)
	}
	// WO-407@v2: inverted under R2-NEW: watch replay never carries the record; only the snapshot read does.
	if events[0].PromotionPending != nil || events[0].PendingMessageID != record.PendingMessageID {
		t.Fatalf("expected promotion.pending with PendingMessageID only, got %#v", events[0])
	}
	wantJSON, err := json.Marshal(snapshot.PendingPromotions[0])
	if err != nil {
		t.Fatalf("json.Marshal(snapshot pending) error = %v", err)
	}
	gotJSON, err := json.Marshal(events[0])
	if err != nil {
		t.Fatalf("json.Marshal(event pending) error = %v", err)
	}
	if strings.Contains(string(gotJSON), string(wantJSON)) {
		t.Fatalf("promotion.pending JSON = %s, must not carry ThreadSnapshot.PendingPromotions entry %s", gotJSON, wantJSON)
	}
}

// WO-407@v2: verify promotion.pending.resolved decodes independently with only pending_message_id and updated_at.
func TestListThreadEventsDecodesPromotionPendingResolvedIndependently(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	record := recordPendingPromotionForFinalizeTest(t, st, thread)
	verifiedDiagnosis := promotedDiagnosisEnvelope(
		thread.ThreadID,
		"msg_diag_verified",
		"idem_diag_verified",
		record.UpdatedAt.Add(1*time.Minute),
	)
	verifiedWorkOrder := promotedWorkOrderEnvelope(
		thread.ThreadID,
		"msg_wo_verified",
		"idem_wo_verified",
		record.UpdatedAt.Add(2*time.Minute),
	)
	resolvedAt := record.UpdatedAt.Add(3 * time.Minute)
	if err := st.FinalizePromotion(
		t.Context(),
		record.PendingMessageID,
		resolvedAt,
		verifiedDiagnosis,
		verifiedWorkOrder,
	); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}

	// Sequence 1=thread.created, 2=promotion.pending, 3=diagnosis, 4=work_order, 5=promotion.pending.resolved.
	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 4, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=4) error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 promotion.pending.resolved event, got %d", len(events))
	}
	if events[0].EventKind != eventKindPromotionPendingResolved {
		t.Fatalf("events[0].EventKind = %q, want %q", events[0].EventKind, eventKindPromotionPendingResolved)
	}
	if events[0].Envelope != nil {
		t.Fatalf("promotion.pending.resolved must not populate Envelope, got %#v", events[0].Envelope)
	}
	if events[0].PromotionPending != nil {
		t.Fatalf("promotion.pending.resolved must not populate PromotionPending, got %#v", events[0].PromotionPending)
	}
	// WO-407@v2: inverted under R2-NEW: the resolution object (with its updated_at) is never replayed; only the pending id is.
	if events[0].PromotionPendingResolved != nil {
		t.Fatalf("promotion.pending.resolved must not carry a resolution payload, got %#v", events[0].PromotionPendingResolved)
	}
	if events[0].PendingMessageID != record.PendingMessageID {
		t.Fatalf("PendingMessageID = %q, want %q", events[0].PendingMessageID, record.PendingMessageID)
	}

	raw, err := json.Marshal(events[0])
	if err != nil {
		t.Fatalf("json.Marshal(promotion.pending.resolved event) error = %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("json.Unmarshal(promotion.pending.resolved event) error = %v", err)
	}
	for _, forbiddenKey := range []string{"promotion_pending_resolved", "updated_at"} {
		if _, exists := fields[forbiddenKey]; exists {
			t.Fatalf("promotion.pending.resolved must omit %q (resolved at %v), got %s", forbiddenKey, resolvedAt, raw)
		}
	}
}

// WO-407@v2: fail-closed guard enumerating every eventKind* constant the store can write and verifying ListThreadEvents decodes each one.
func TestListThreadEventsDecodesEveryStoreEventKindConstant(t *testing.T) {
	t.Helper()

	discoveredKinds := discoverStoreEventKindConstants(t)
	expectedKinds := []string{
		eventKindArtifactRecorded,
		eventKindClarificationClosed,
		eventKindEnvelopeAppended,
		eventKindPromotionPending,
		eventKindPromotionPendingResolved,
		eventKindThreadCreated,
		eventKindThreadTransition,
		eventKindWorkerLease,
	}
	sort.Strings(expectedKinds)
	if strings.Join(discoveredKinds, ",") != strings.Join(expectedKinds, ",") {
		t.Fatalf("store eventKind* constants drifted: discovered %v, test covers %v", discoveredKinds, expectedKinds)
	}

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusCollecting, thread.UpdatedAt.Add(1*time.Minute)); err != nil {
		t.Fatalf("TransitionThread() error = %v", err)
	}

	digest := strings.Repeat("a", 64)
	artifact := model.Artifact{
		ArtifactID:  "art_watch_all",
		Name:        "watch.log",
		Kind:        "log",
		URI:         "artifact://sha256/" + digest,
		SHA256:      digest,
		SizeBytes:   12,
		ContentType: "text/plain",
	}
	if err := st.AppendArtifact(t.Context(), LocalCaller(), thread.ThreadID, artifact, formatTime(thread.UpdatedAt.Add(2*time.Minute))); err != nil {
		t.Fatalf("AppendArtifact() error = %v", err)
	}

	task := sampleEnvelope(thread.ThreadID, "msg_all_task", "idem_all_task")
	task.To = []string{"worker.smokevm"} // WO-420@v2: only a named worker may claim.
	task.SentAt = thread.UpdatedAt.Add(3 * time.Minute)
	if err := st.AppendEnvelope(t.Context(), task); err != nil {
		t.Fatalf("AppendEnvelope() error = %v", err)
	}

	accepted := model.Envelope{
		MessageID:      "msg_all_accept",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{task.From},
		Type:           model.MessageTypeTaskAccepted,
		Payload:        json.RawMessage(`{"status":"accepted"}`),
		ReplyTo:        task.MessageID,
		SentAt:         thread.UpdatedAt.Add(4 * time.Minute),
		IdempotencyKey: "idem_all_accept",
		Trace:          model.Trace{CorrelationID: task.Trace.CorrelationID},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_all_accept"},
	}
	if _, err := st.ClaimTask(t.Context(), LocalCaller(), "worker.smokevm", task.MessageID, accepted, 5*time.Minute, accepted.SentAt); err != nil {
		t.Fatalf("ClaimTask() error = %v", err)
	}

	pendingEnvelope := sampleEnvelope(thread.ThreadID, "msg_all_pending", "idem_all_pending")
	pendingEnvelope.Type = model.MessageTypeDiagnosisPropose
	pendingEnvelope.SentAt = thread.UpdatedAt.Add(5 * time.Minute)
	pendingEnvelope.Trace.Verified = true
	pendingEnvelope.Trace.PromotionStatus = model.PromotionStatusPending
	pendingRecord := PromotionPendingRecord{
		PendingMessageID: "pending_all_1",
		Envelope:         pendingEnvelope,
		Status:           model.PromotionStatusPending,
		UpdatedAt:        pendingEnvelope.SentAt,
	}
	if err := st.RecordPromotionPending(t.Context(), pendingRecord); err != nil {
		t.Fatalf("RecordPromotionPending() error = %v", err)
	}

	verifiedDiagnosis := promotedDiagnosisEnvelope(thread.ThreadID, "msg_all_diag", "idem_all_diag", thread.UpdatedAt.Add(6*time.Minute))
	verifiedWorkOrder := promotedWorkOrderEnvelope(thread.ThreadID, "msg_all_wo", "idem_all_wo", thread.UpdatedAt.Add(7*time.Minute))
	if err := st.FinalizePromotion(t.Context(), pendingRecord.PendingMessageID, thread.UpdatedAt.Add(8*time.Minute), verifiedDiagnosis, verifiedWorkOrder); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}

	// WO-407@v2: keep one unresolved pending promotion alongside the resolved one so R3 covers both replay shapes.
	unresolvedEnvelope := sampleEnvelope(thread.ThreadID, "msg_all_pending_open", "idem_all_pending_open")
	unresolvedEnvelope.Type = model.MessageTypeDiagnosisPropose
	unresolvedEnvelope.SentAt = thread.UpdatedAt.Add(8*time.Minute + 30*time.Second)
	unresolvedEnvelope.Trace.Verified = true
	unresolvedEnvelope.Trace.PromotionStatus = model.PromotionStatusPending
	unresolvedRecord := PromotionPendingRecord{
		PendingMessageID: "pending_all_open",
		Envelope:         unresolvedEnvelope,
		Status:           model.PromotionStatusPending,
		UpdatedAt:        unresolvedEnvelope.SentAt,
	}
	if err := st.RecordPromotionPending(t.Context(), unresolvedRecord); err != nil {
		t.Fatalf("RecordPromotionPending(unresolved) error = %v", err)
	}

	// WO-425@v4: the event the upgrade writes for a question nobody can answer any more.
	if _, err := st.db.ExecContext(t.Context(),
		`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		thread.ThreadID, eventKindClarificationClosed, formatTime(thread.UpdatedAt.Add(9*time.Minute)),
		[]byte(`{"message_id":"msg_all_question","reason":"closed","closed_at":"2026-01-01T00:00:00Z"}`)); err != nil {
		t.Fatalf("insert closed clarification error = %v", err)
	}

	// Verify each stored row independently so failures name the exact undecodable kind.
	rows, err := st.db.QueryContext(t.Context(), `SELECT sequence, event_kind FROM thread_events WHERE thread_id = ? ORDER BY sequence ASC`, thread.ThreadID)
	if err != nil {
		t.Fatalf("query thread_events error = %v", err)
	}
	type seqKind struct {
		seq  int64
		kind string
	}
	var seeded []seqKind
	for rows.Next() {
		var row seqKind
		if err := rows.Scan(&row.seq, &row.kind); err != nil {
			_ = rows.Close()
			t.Fatalf("scan thread_events error = %v", err)
		}
		seeded = append(seeded, row)
	}
	_ = rows.Close()

	seen := make(map[string]bool, len(discoveredKinds))
	var sawResolvedPending, sawUnresolvedPending bool
	for _, row := range seeded {
		events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, row.seq-1, 1)
		if err != nil {
			t.Errorf("ListThreadEvents() failed to decode event kind %q (sequence %d): %v", row.kind, row.seq, err)
			continue
		}
		if len(events) != 1 || events[0].EventKind != row.kind {
			t.Errorf("ListThreadEvents() for event kind %q returned %#v", row.kind, events)
			continue
		}
		assertDecodedPayloadForKind(t, events[0])
		if events[0].EventKind == eventKindPromotionPending {
			// WO-407@v2: inverted under R2-NEW: neither pending shape carries a record, so tell them apart by pending id.
			if events[0].PromotionPending == nil && events[0].PendingMessageID == unresolvedRecord.PendingMessageID {
				sawUnresolvedPending = true
			} else if events[0].PendingMessageID == pendingRecord.PendingMessageID {
				sawResolvedPending = true
			}
		}
		seen[row.kind] = true
	}

	if !sawResolvedPending || !sawUnresolvedPending {
		t.Errorf("expected both resolved (%v) and unresolved (%v) promotion.pending coverage in R3", sawResolvedPending, sawUnresolvedPending)
	}

	for _, kind := range discoveredKinds {
		if !seen[kind] {
			t.Errorf("event kind %q was not decoded by ListThreadEvents", kind)
		}
	}

	// Verify fail-closed rejection on an unknown event kind.
	if _, err := st.db.ExecContext(
		t.Context(),
		`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
		thread.ThreadID,
		"thread.unknown_kind",
		formatTime(thread.UpdatedAt.Add(9*time.Minute)),
		[]byte(`{}`),
	); err != nil {
		t.Fatalf("insert unknown event kind error = %v", err)
	}
	if _, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 64); err == nil || !strings.Contains(err.Error(), "thread.unknown_kind") {
		t.Fatalf("expected fail-closed error naming thread.unknown_kind, got %v", err)
	}
}

// WO-407@v2: verify each decoded watch event populates the typed field for its event kind.
func assertDecodedPayloadForKind(t *testing.T, event ThreadEvent) {
	t.Helper()

	switch event.EventKind {
	case eventKindThreadCreated:
		if event.Thread == nil {
			t.Errorf("event kind %q decoded with nil Thread", event.EventKind)
		}
	case eventKindThreadTransition:
		if event.Transition == nil {
			t.Errorf("event kind %q decoded with nil Transition", event.EventKind)
		}
	case eventKindEnvelopeAppended:
		if event.Envelope == nil {
			t.Errorf("event kind %q decoded with nil Envelope", event.EventKind)
		}
	case eventKindArtifactRecorded:
		if event.Artifact == nil {
			t.Errorf("event kind %q decoded with nil Artifact", event.EventKind)
		}
	case eventKindClarificationClosed:
		if event.ClarificationClosed == nil {
			t.Errorf("event kind %q decoded with nil ClarificationClosed", event.EventKind)
		}
	case eventKindWorkerLease:
		if event.LeaseReceipt == nil {
			t.Errorf("event kind %q decoded with nil LeaseReceipt", event.EventKind)
		}
	case eventKindPromotionPending:
		// WO-407@v2: promotion.pending carries either a full record (unresolved) or only PendingMessageID (resolved).
		if event.PromotionPending == nil && event.PendingMessageID == "" {
			t.Errorf("event kind %q decoded with neither PromotionPending nor PendingMessageID", event.EventKind)
		}
		if event.PromotionPending != nil && event.PendingMessageID != "" {
			t.Errorf("event kind %q must not populate both PromotionPending and PendingMessageID", event.EventKind)
		}
		// WO-407@v2: R2-NEW: watch replay never carries the pending record, resolved or not.
		if event.PromotionPending != nil {
			t.Errorf("event kind %q must not carry a PromotionPending record on watch replay", event.EventKind)
		}
	case eventKindPromotionPendingResolved:
		// WO-407@v2: inverted under R2-NEW: the resolution carries its pending id only, never the resolution payload.
		if event.PromotionPendingResolved != nil || event.PendingMessageID == "" {
			t.Errorf("event kind %q must carry PendingMessageID only, got %#v", event.EventKind, event)
		}
	default:
		t.Errorf("unexpected event kind %q in payload assertion", event.EventKind)
	}
}

// WO-407@v2: verify uncommitted and rolled-back thread transitions stay invisible to ListThreadEvents.
func TestListThreadEventsHidesUncommittedTransitionOnRollback(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	// An invalid transition must fail and leave no transition event visible.
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusDone, thread.UpdatedAt.Add(1*time.Minute)); err == nil {
		t.Fatal("expected invalid reported->done transition to fail")
	}
	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() after invalid transition error = %v", err)
	}
	assertWatchEventSequences(t, events, []int64{1})

	// An uncommitted write inside an open transaction must stay invisible both before and after rollback.
	tx, err := st.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("BeginTx() error = %v", err)
	}
	if err := insertThreadTransitionEventTx(t.Context(), tx, thread.ThreadID, ThreadTransitionEvent{
		Status:    model.ThreadStatusCollecting,
		UpdatedAt: thread.UpdatedAt.Add(2 * time.Minute),
	}); err != nil {
		_ = tx.Rollback()
		t.Fatalf("insertThreadTransitionEventTx() error = %v", err)
	}

	duringTx, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("ListThreadEvents() during uncommitted tx error = %v", err)
	}
	assertWatchEventSequences(t, duringTx, []int64{1})

	if err := tx.Rollback(); err != nil {
		t.Fatalf("tx.Rollback() error = %v", err)
	}

	afterRollback, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() after rollback error = %v", err)
	}
	assertWatchEventSequences(t, afterRollback, []int64{1})
}

// WO-407@v2: verify multi-page replay past the 128-event default page size returns all events in order with no duplicates.
func TestListThreadEventsMultiPageReplayOver128WithoutDuplicates(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	const envelopeCount = 135
	for i := 1; i <= envelopeCount; i++ {
		id := strconv.Itoa(i)
		env := sampleEnvelope(thread.ThreadID, "msg_page_"+id, "idem_page_"+id)
		env.SentAt = thread.CreatedAt.Add(time.Duration(i) * time.Second)
		if err := st.AppendEnvelope(t.Context(), env); err != nil {
			t.Fatalf("AppendEnvelope(%d) error = %v", i, err)
		}
	}

	var collected []ThreadEvent
	seenSeq := make(map[int64]bool, envelopeCount+1)
	var cursor int64
	pages := 0
	for {
		page, err := st.ListThreadEvents(t.Context(), thread.ThreadID, cursor, 0)
		if err != nil {
			t.Fatalf("ListThreadEvents(after=%d) error = %v", cursor, err)
		}
		if len(page) == 0 {
			break
		}
		pages++
		for _, ev := range page {
			if seenSeq[ev.Sequence] {
				t.Fatalf("duplicate sequence %d returned across pages", ev.Sequence)
			}
			if ev.Sequence <= cursor {
				t.Fatalf("non-increasing sequence %d after cursor %d", ev.Sequence, cursor)
			}
			seenSeq[ev.Sequence] = true
			cursor = ev.Sequence
			collected = append(collected, ev)
		}
	}

	if pages != 2 {
		t.Fatalf("expected 2 non-empty pages for %d events at default limit 128, got %d", envelopeCount+1, pages)
	}
	if len(collected) != envelopeCount+1 {
		t.Fatalf("collected %d events, want %d", len(collected), envelopeCount+1)
	}
	if collected[0].EventKind != eventKindThreadCreated {
		t.Fatalf("collected[0].EventKind = %q, want %q", collected[0].EventKind, eventKindThreadCreated)
	}
	for i := 1; i <= envelopeCount; i++ {
		wantID := "msg_page_" + strconv.Itoa(i)
		if collected[i].Envelope == nil || collected[i].Envelope.MessageID != wantID {
			t.Fatalf("collected[%d].Envelope = %#v, want message_id %q", i, collected[i].Envelope, wantID)
		}
	}
}

// WO-407@v2: verify ordered partial results and resume without duplicates across small pages.
func TestListThreadEventsOrderedPartialResultsAndResumeNoDuplicates(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	request := sampleEnvelope(thread.ThreadID, "msg_ord_task", "idem_ord_task")
	request.To = []string{"worker.smokevm"} // WO-420@v2: only a named worker may claim.
	if err := st.AppendEnvelope(t.Context(), request); err != nil {
		t.Fatalf("AppendEnvelope(task) error = %v", err)
	}

	accepted := model.Envelope{
		MessageID:      "msg_ord_accept",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{request.From},
		Type:           model.MessageTypeTaskAccepted,
		Payload:        json.RawMessage(`{"status":"accepted"}`),
		ReplyTo:        request.MessageID,
		SentAt:         request.SentAt.Add(1 * time.Minute),
		IdempotencyKey: "idem_ord_accept",
		Trace:          model.Trace{CorrelationID: request.Trace.CorrelationID},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_ord_accept"},
	}
	lease, err := st.ClaimTask(t.Context(), LocalCaller(), "worker.smokevm", request.MessageID, accepted, 5*time.Minute, accepted.SentAt)
	if err != nil {
		t.Fatalf("ClaimTask() error = %v", err)
	}

	wantPartials := []string{"msg_ord_part_1", "msg_ord_part_2", "msg_ord_part_3"}
	for i, msgID := range wantPartials {
		partial := model.Envelope{
			MessageID:      msgID,
			ThreadID:       thread.ThreadID,
			From:           "worker.smokevm",
			To:             []string{request.From},
			Type:           model.MessageTypeTaskResultPart,
			Payload:        json.RawMessage(`{"chunk":"step ` + strconv.Itoa(i+1) + `"}`),
			ReplyTo:        request.MessageID,
			SentAt:         request.SentAt.Add(time.Duration(i+2) * time.Minute),
			IdempotencyKey: "idem_" + msgID,
			Trace:          model.Trace{CorrelationID: request.Trace.CorrelationID},
			Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_" + msgID},
		}
		if err := st.AppendLeaseResultPart(t.Context(), LocalCaller(), lease.LeaseID, "worker.smokevm", partial, partial.SentAt); err != nil {
			t.Fatalf("AppendLeaseResultPart(%s) error = %v", msgID, err)
		}
	}

	final := model.Envelope{
		MessageID:      "msg_ord_final",
		ThreadID:       thread.ThreadID,
		From:           "worker.smokevm",
		To:             []string{request.From},
		Type:           model.MessageTypeTaskResultFinal,
		Payload:        json.RawMessage(`{"status":"done"}`),
		ReplyTo:        request.MessageID,
		SentAt:         request.SentAt.Add(5 * time.Minute),
		IdempotencyKey: "idem_ord_final",
		Trace:          model.Trace{CorrelationID: request.Trace.CorrelationID},
		Security:       model.Security{Scheme: "ed25519", Nonce: "nonce_ord_final"},
	}
	if _, err := st.CompleteLease(t.Context(), LocalCaller(), lease.LeaseID, "worker.smokevm", final, final.SentAt); err != nil {
		t.Fatalf("CompleteLease() error = %v", err)
	}

	var all []ThreadEvent
	seenSeq := make(map[int64]bool)
	var cursor int64
	for {
		page, err := st.ListThreadEvents(t.Context(), thread.ThreadID, cursor, 2)
		if err != nil {
			t.Fatalf("ListThreadEvents(after=%d) error = %v", cursor, err)
		}
		if len(page) == 0 {
			break
		}
		for _, ev := range page {
			if seenSeq[ev.Sequence] {
				t.Fatalf("duplicate sequence %d on paged resume", ev.Sequence)
			}
			if ev.Sequence <= cursor {
				t.Fatalf("out-of-order sequence %d after %d", ev.Sequence, cursor)
			}
			seenSeq[ev.Sequence] = true
			cursor = ev.Sequence
			all = append(all, ev)
		}
	}

	var gotPartials []string
	var partial2Seq int64
	var finalSeq int64
	for _, ev := range all {
		if ev.Envelope == nil {
			continue
		}
		switch ev.Envelope.Type {
		case model.MessageTypeTaskResultPart:
			gotPartials = append(gotPartials, ev.Envelope.MessageID)
			if ev.Envelope.MessageID == "msg_ord_part_2" {
				partial2Seq = ev.Sequence
			}
		case model.MessageTypeTaskResultFinal:
			finalSeq = ev.Sequence
		}
	}
	if strings.Join(gotPartials, ",") != strings.Join(wantPartials, ",") {
		t.Fatalf("partial results order = %v, want %v", gotPartials, wantPartials)
	}
	if partial2Seq == 0 || finalSeq <= partial2Seq {
		t.Fatalf("expected final sequence (%d) after partial2 sequence (%d)", finalSeq, partial2Seq)
	}

	resumed, err := st.ListThreadEvents(t.Context(), thread.ThreadID, partial2Seq, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=partial2Seq) error = %v", err)
	}
	if len(resumed) == 0 {
		t.Fatal("expected resumed events after partial2")
	}
	if resumed[0].Envelope == nil || resumed[0].Envelope.MessageID != "msg_ord_part_3" {
		t.Fatalf("first resumed event = %#v, want msg_ord_part_3 without duplicating msg_ord_part_2", resumed[0])
	}
	for _, ev := range resumed {
		if ev.Sequence <= partial2Seq {
			t.Fatalf("resumed event %d must be strictly greater than cursor %d", ev.Sequence, partial2Seq)
		}
	}
}

// WO-407@v2: assert exact sequence ordering returned by ListThreadEvents.
func assertWatchEventSequences(t *testing.T, events []ThreadEvent, want []int64) {
	t.Helper()

	if len(events) != len(want) {
		got := make([]int64, len(events))
		for i, ev := range events {
			got[i] = ev.Sequence
		}
		t.Fatalf("event sequences = %v, want %v", got, want)
	}
	for i, wantSeq := range want {
		if events[i].Sequence != wantSeq {
			t.Fatalf("events[%d].Sequence = %d, want %d", i, events[i].Sequence, wantSeq)
		}
	}
}

// WO-407@v2: parse non-test store source files so any new eventKind* constant is automatically checked by R3.
func discoverStoreEventKindConstants(t *testing.T) []string {
	t.Helper()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("os.ReadDir(.) error = %v", err)
	}

	fset := token.NewFileSet()
	found := make(map[string]struct{})
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parser.ParseFile(%q) error = %v", name, err)
		}
		// WO-407@v2: delegate per-file extraction to shared helper so constant discovery can be unit-tested in memory.
		fileKinds, err := extractEventKindConstantsFromFile(name, file)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range fileKinds {
			found[kind] = struct{}{}
		}
	}

	kinds := make([]string, 0, len(found))
	for kind := range found {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	return kinds
}

// WO-407@v2: extract eventKind* constant values from a parsed Go file, failing closed on implicit or non-string-literal declarations.
func extractEventKindConstantsFromFile(filename string, file *ast.File) ([]string, error) {
	var kinds []string
	var walkErr error
	ast.Inspect(file, func(n ast.Node) bool {
		if walkErr != nil {
			return false
		}
		gen, ok := n.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			return true
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, "eventKind") {
					continue
				}
				// WO-407@v2: never skip implicit constant declarations; require an explicit string literal for every eventKind*.
				if i >= len(vs.Values) {
					walkErr = fmt.Errorf("constant %s in %s has no explicit string literal value", ident.Name, filename)
					return false
				}
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					walkErr = fmt.Errorf("constant %s in %s is not a string literal", ident.Name, filename)
					return false
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					walkErr = fmt.Errorf("unquote %s in %s: %w", ident.Name, filename, err)
					return false
				}
				kinds = append(kinds, val)
			}
		}
		return false
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return kinds, nil
}

// WO-407@v2: build a pending promotion fixture with distinctive sentinels to prove resolved payloads are omitted on watch replay.
func samplePendingPromotionWithSentinels(
	thread model.Thread,
	pendingMessageID string,
	sentinelTag string,
	at time.Time,
) PromotionPendingRecord {
	env := sampleEnvelope(thread.ThreadID, "msg_"+sentinelTag, "idem_"+sentinelTag)
	env.Type = model.MessageTypeDiagnosisPropose
	env.SentAt = at
	env.Payload = json.RawMessage(`{"summary":"payload-sentinel-` + sentinelTag + `"}`)
	env.Security.Nonce = "nonce_" + sentinelTag
	env.Trace.Verified = true
	env.Trace.PromotionStatus = model.PromotionStatusFailed

	return PromotionPendingRecord{
		PendingMessageID: pendingMessageID,
		Envelope:         env,
		Status:           model.PromotionStatusFailed,
		FailureReason:    "failure-reason-sentinel-" + sentinelTag,
		UpdatedAt:        at,
	}
}

// WO-407@v2: verify resolved promotion.pending replay omits the record payload across cursor 0 and pre-pending cursors while keeping sequences continuous.
func TestListThreadEventsOmitsResolvedPromotionPayloadAcrossCursors(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	const sentinelTag = "resolved_only_secret"
	record := samplePendingPromotionWithSentinels(
		thread,
		"pending_resolved_cursor_1",
		sentinelTag,
		thread.CreatedAt.Add(1*time.Minute),
	)
	if err := st.RecordPromotionPending(t.Context(), record); err != nil {
		t.Fatalf("RecordPromotionPending() error = %v", err)
	}

	// WO-407@v2: inverted under R2-NEW: before resolution, cursors 0 and 1 replay the unresolved pending event with its id only.
	for _, after := range []int64{0, 1} {
		beforeEvents, err := st.ListThreadEvents(t.Context(), thread.ThreadID, after, 16)
		if err != nil {
			t.Fatalf("ListThreadEvents(before resolve, after=%d) error = %v", after, err)
		}
		var pendingEv *ThreadEvent
		for i := range beforeEvents {
			if beforeEvents[i].EventKind == eventKindPromotionPending {
				pendingEv = &beforeEvents[i]
				break
			}
		}
		if pendingEv == nil || pendingEv.PromotionPending != nil {
			t.Fatalf("unresolved promotion.pending at after=%d must omit the record, got %#v", after, pendingEv)
		}
		if pendingEv.PendingMessageID != record.PendingMessageID {
			t.Fatalf("unresolved promotion.pending at after=%d PendingMessageID = %q, want %q", after, pendingEv.PendingMessageID, record.PendingMessageID)
		}
	}

	verifiedDiagnosis := promotedDiagnosisEnvelope(
		thread.ThreadID,
		"msg_verified_diag_cursor",
		"idem_verified_diag_cursor",
		record.UpdatedAt.Add(1*time.Minute),
	)
	verifiedWorkOrder := promotedWorkOrderEnvelope(
		thread.ThreadID,
		"msg_verified_wo_cursor",
		"idem_verified_wo_cursor",
		record.UpdatedAt.Add(2*time.Minute),
	)
	resolvedAt := record.UpdatedAt.Add(3 * time.Minute)
	if err := st.FinalizePromotion(
		t.Context(),
		record.PendingMessageID,
		resolvedAt,
		verifiedDiagnosis,
		verifiedWorkOrder,
	); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}

	// Snapshot read (GET /v0/threads/{id} path) must no longer list the resolved pending promotion.
	snapshot, err := st.LoadThread(t.Context(), thread.ThreadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if len(snapshot.PendingPromotions) != 0 {
		t.Fatalf("expected snapshot to drop resolved pending promotion, got %#v", snapshot.PendingPromotions)
	}

	// Replay from cursor 0 after resolution: sequence numbers remain continuous [1,2,3,4,5].
	fromZero, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=0) error = %v", err)
	}
	assertWatchEventSequences(t, fromZero, []int64{1, 2, 3, 4, 5})

	pendingEv := fromZero[1]
	if pendingEv.EventKind != eventKindPromotionPending {
		t.Fatalf("fromZero[1].EventKind = %q, want %q", pendingEv.EventKind, eventKindPromotionPending)
	}
	if pendingEv.Sequence != 2 || pendingEv.ThreadID != thread.ThreadID {
		t.Fatalf("resolved promotion.pending identity = (seq=%d, thread=%q), want (2, %q)", pendingEv.Sequence, pendingEv.ThreadID, thread.ThreadID)
	}
	if pendingEv.PendingMessageID != record.PendingMessageID {
		t.Fatalf("resolved promotion.pending PendingMessageID = %q, want %q", pendingEv.PendingMessageID, record.PendingMessageID)
	}
	if pendingEv.PromotionPending != nil || pendingEv.Envelope != nil {
		t.Fatalf("resolved promotion.pending must omit record payload, got PromotionPending=%#v Envelope=%#v", pendingEv.PromotionPending, pendingEv.Envelope)
	}

	// WO-407@v2: inverted under R2-NEW: promotion.pending.resolved carries its pending id only; all other kinds keep their stable JSON surface.
	resolvedEv := fromZero[4]
	if resolvedEv.EventKind != eventKindPromotionPendingResolved || resolvedEv.PromotionPendingResolved != nil {
		t.Fatalf("expected promotion.pending.resolved at seq 5 without resolution payload, got %#v", resolvedEv)
	}
	if resolvedEv.PendingMessageID != record.PendingMessageID {
		t.Fatalf("promotion.pending.resolved PendingMessageID = %q, want %q", resolvedEv.PendingMessageID, record.PendingMessageID)
	}
	for _, idx := range []int{0, 2, 3} {
		rawOther, err := json.Marshal(fromZero[idx])
		if err != nil {
			t.Fatalf("json.Marshal(fromZero[%d]) error = %v", idx, err)
		}
		var obj map[string]any
		if err := json.Unmarshal(rawOther, &obj); err != nil {
			t.Fatalf("json.Unmarshal(fromZero[%d]) error = %v", idx, err)
		}
		if _, hasTopID := obj["pending_message_id"]; hasTopID {
			t.Fatalf("event kind %q must not emit top-level pending_message_id, got %s", fromZero[idx].EventKind, rawOther)
		}
	}

	// Serialize all replayed events and verify zero distinctive values from the resolved pending record leak.
	allJSON, err := json.Marshal(fromZero)
	if err != nil {
		t.Fatalf("json.Marshal(fromZero) error = %v", err)
	}
	allText := string(allJSON)
	for _, forbidden := range []string{
		"msg_" + sentinelTag,
		"idem_" + sentinelTag,
		"nonce_" + sentinelTag,
		"payload-sentinel-" + sentinelTag,
		"failure-reason-sentinel-" + sentinelTag,
	} {
		if strings.Contains(allText, forbidden) {
			t.Fatalf("replayed JSON leaked resolved pending sentinel %q: %s", forbidden, allText)
		}
	}

	pendingJSON, err := json.Marshal(pendingEv)
	if err != nil {
		t.Fatalf("json.Marshal(pendingEv) error = %v", err)
	}
	var pendingFields map[string]any
	if err := json.Unmarshal(pendingJSON, &pendingFields); err != nil {
		t.Fatalf("json.Unmarshal(pendingEv) error = %v", err)
	}
	if pendingFields["event_kind"] != eventKindPromotionPending || pendingFields["pending_message_id"] != record.PendingMessageID {
		t.Fatalf("resolved promotion.pending JSON missing expected identity fields: %s", pendingJSON)
	}
	for _, forbiddenKey := range []string{"promotion_pending", "envelope", "status", "failure_reason"} {
		if _, exists := pendingFields[forbiddenKey]; exists {
			t.Fatalf("resolved promotion.pending JSON must omit %q, got %s", forbiddenKey, pendingJSON)
		}
	}

	// Replaying from cursor 1 (just before the pending event), both full page and limit=1, must match cursor 0 identically.
	for _, limit := range []int{16, 1} {
		fromOne, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 1, limit)
		if err != nil {
			t.Fatalf("ListThreadEvents(after=1, limit=%d) error = %v", limit, err)
		}
		if len(fromOne) == 0 {
			t.Fatalf("expected events from after=1 limit=%d", limit)
		}
		gotJSON, err := json.Marshal(fromOne[0])
		if err != nil {
			t.Fatalf("json.Marshal(fromOne[0]) error = %v", err)
		}
		if string(gotJSON) != string(pendingJSON) {
			t.Fatalf("after=1 limit=%d returned %s, want identical %s", limit, gotJSON, pendingJSON)
		}
	}
}

// WO-407@v2: verify a promotion.pending event whose resolution lies beyond the 128-event page boundary still has its payload omitted on page 1.
func TestListThreadEventsOmitsResolvedPromotionAcrossPageBoundary(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	const sentinelTag = "cross_page_secret"
	record := samplePendingPromotionWithSentinels(
		thread,
		"pending_cross_page_1",
		sentinelTag,
		thread.CreatedAt.Add(1*time.Second),
	)
	if err := st.RecordPromotionPending(t.Context(), record); err != nil {
		t.Fatalf("RecordPromotionPending() error = %v", err)
	}

	// Append 135 envelopes so the later FinalizePromotion sits beyond the 128-event default page boundary.
	const fillerCount = 135
	for i := 1; i <= fillerCount; i++ {
		id := strconv.Itoa(i)
		env := sampleEnvelope(thread.ThreadID, "msg_fill_"+id, "idem_fill_"+id)
		env.SentAt = thread.CreatedAt.Add(time.Duration(i+1) * time.Second)
		if err := st.AppendEnvelope(t.Context(), env); err != nil {
			t.Fatalf("AppendEnvelope(%d) error = %v", i, err)
		}
	}

	baseAt := thread.CreatedAt.Add(time.Duration(fillerCount+10) * time.Second)
	verifiedDiagnosis := promotedDiagnosisEnvelope(thread.ThreadID, "msg_cp_diag", "idem_cp_diag", baseAt)
	verifiedWorkOrder := promotedWorkOrderEnvelope(thread.ThreadID, "msg_cp_wo", "idem_cp_wo", baseAt.Add(1*time.Second))
	if err := st.FinalizePromotion(
		t.Context(),
		record.PendingMessageID,
		baseAt.Add(2*time.Second),
		verifiedDiagnosis,
		verifiedWorkOrder,
	); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}

	snapshot, err := st.LoadThread(t.Context(), thread.ThreadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if len(snapshot.PendingPromotions) != 0 {
		t.Fatalf("expected snapshot to drop cross-page resolved pending promotion, got %#v", snapshot.PendingPromotions)
	}

	// Page 1 (default limit 128) covers sequences 1..128 while promotion.pending.resolved is at sequence 140.
	page1, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 0)
	if err != nil {
		t.Fatalf("ListThreadEvents(page 1) error = %v", err)
	}
	if len(page1) != 128 {
		t.Fatalf("len(page1) = %d, want 128", len(page1))
	}
	pendingEv := page1[1]
	if pendingEv.Sequence != 2 || pendingEv.EventKind != eventKindPromotionPending {
		t.Fatalf("page1[1] = (seq=%d, kind=%q), want (2, %q)", pendingEv.Sequence, pendingEv.EventKind, eventKindPromotionPending)
	}
	if pendingEv.PendingMessageID != record.PendingMessageID {
		t.Fatalf("page1[1].PendingMessageID = %q, want %q", pendingEv.PendingMessageID, record.PendingMessageID)
	}
	if pendingEv.PromotionPending != nil {
		t.Fatalf("cross-page resolved promotion.pending must omit payload on page 1, got %#v", pendingEv.PromotionPending)
	}

	page1JSON, err := json.Marshal(page1)
	if err != nil {
		t.Fatalf("json.Marshal(page1) error = %v", err)
	}
	for _, forbidden := range []string{
		"msg_" + sentinelTag,
		"payload-sentinel-" + sentinelTag,
		"failure-reason-sentinel-" + sentinelTag,
	} {
		if strings.Contains(string(page1JSON), forbidden) {
			t.Fatalf("page 1 JSON leaked cross-page resolved pending sentinel %q", forbidden)
		}
	}

	// Page 2 resumes cleanly from 128 and ends with promotion.pending.resolved at sequence 140.
	page2, err := st.ListThreadEvents(t.Context(), thread.ThreadID, page1[len(page1)-1].Sequence, 0)
	if err != nil {
		t.Fatalf("ListThreadEvents(page 2) error = %v", err)
	}
	if len(page2) != 12 {
		t.Fatalf("len(page2) = %d, want 12 (sequences 129..140)", len(page2))
	}
	last := page2[len(page2)-1]
	// WO-407@v2: inverted under R2-NEW: the resolution event carries its pending id only, never the resolution payload.
	if last.Sequence != 140 || last.EventKind != eventKindPromotionPendingResolved || last.PromotionPendingResolved != nil || last.PendingMessageID != record.PendingMessageID {
		t.Fatalf("unexpected resolution event at end of page 2: %#v", last)
	}
}

// WO-407@v2: verify only the resolved pending promotion is omitted when a thread has both resolved and unresolved pending promotions.
func TestListThreadEventsOmitsOnlyResolvedPendingWhenMultipleExist(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}

	resolvedRec := samplePendingPromotionWithSentinels(
		thread,
		"pending_multi_resolved",
		"multi_resolved_secret",
		thread.CreatedAt.Add(1*time.Minute),
	)
	unresolvedRec := samplePendingPromotionWithSentinels(
		thread,
		"pending_multi_unresolved",
		"multi_unresolved_visible",
		thread.CreatedAt.Add(2*time.Minute),
	)
	if err := st.RecordPromotionPending(t.Context(), resolvedRec); err != nil {
		t.Fatalf("RecordPromotionPending(resolved) error = %v", err)
	}
	if err := st.RecordPromotionPending(t.Context(), unresolvedRec); err != nil {
		t.Fatalf("RecordPromotionPending(unresolved) error = %v", err)
	}

	verifiedDiagnosis := promotedDiagnosisEnvelope(thread.ThreadID, "msg_multi_diag", "idem_multi_diag", thread.CreatedAt.Add(3*time.Minute))
	verifiedWorkOrder := promotedWorkOrderEnvelope(thread.ThreadID, "msg_multi_wo", "idem_multi_wo", thread.CreatedAt.Add(4*time.Minute))
	if err := st.FinalizePromotion(
		t.Context(),
		resolvedRec.PendingMessageID,
		thread.CreatedAt.Add(5*time.Minute),
		verifiedDiagnosis,
		verifiedWorkOrder,
	); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}

	snapshot, err := st.LoadThread(t.Context(), thread.ThreadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if len(snapshot.PendingPromotions) != 1 || snapshot.PendingPromotions[0].PendingMessageID != unresolvedRec.PendingMessageID {
		t.Fatalf("snapshot.PendingPromotions = %#v, want only %q", snapshot.PendingPromotions, unresolvedRec.PendingMessageID)
	}
	wantUnresolvedJSON, err := json.Marshal(snapshot.PendingPromotions[0])
	if err != nil {
		t.Fatalf("json.Marshal(snapshot unresolved) error = %v", err)
	}

	// Check cursor 0 (sees both) and cursor 2 (starts right before the unresolved pending event).
	fromZero, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=0) error = %v", err)
	}
	assertWatchEventSequences(t, fromZero, []int64{1, 2, 3, 4, 5, 6})

	if fromZero[1].PromotionPending != nil || fromZero[1].PendingMessageID != resolvedRec.PendingMessageID {
		t.Fatalf("resolved pending at seq 2 = %#v, want omitted payload with PendingMessageID=%q", fromZero[1], resolvedRec.PendingMessageID)
	}
	// WO-407@v2: inverted under R2-NEW: the unresolved pending event also replays with its id only; the full record stays in the snapshot.
	if fromZero[2].PromotionPending != nil || fromZero[2].PendingMessageID != unresolvedRec.PendingMessageID {
		t.Fatalf("unresolved pending at seq 3 = %#v, want omitted payload with PendingMessageID=%q", fromZero[2], unresolvedRec.PendingMessageID)
	}
	gotUnresolvedJSON, err := json.Marshal(fromZero[2])
	if err != nil {
		t.Fatalf("json.Marshal(fromZero[2]) error = %v", err)
	}
	if strings.Contains(string(gotUnresolvedJSON), string(wantUnresolvedJSON)) {
		t.Fatalf("unresolved pending JSON = %s, must not carry snapshot record %s", gotUnresolvedJSON, wantUnresolvedJSON)
	}

	allJSON, err := json.Marshal(fromZero)
	if err != nil {
		t.Fatalf("json.Marshal(fromZero) error = %v", err)
	}
	if strings.Contains(string(allJSON), "multi_resolved_secret") {
		t.Fatalf("replayed JSON leaked resolved pending sentinel: %s", allJSON)
	}
	if strings.Contains(string(allJSON), "multi_unresolved_visible") {
		t.Fatalf("replayed JSON leaked unresolved pending payload: %s", allJSON)
	}

	fromTwo, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 2, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=2) error = %v", err)
	}
	if len(fromTwo) == 0 || fromTwo[0].Sequence != 3 || fromTwo[0].PromotionPending != nil {
		t.Fatalf("unresolved pending from cursor 2 must omit the record, got %#v", fromTwo)
	}
	gotFromTwoJSON, err := json.Marshal(fromTwo[0])
	if err != nil {
		t.Fatalf("json.Marshal(fromTwo[0]) error = %v", err)
	}
	if string(gotFromTwoJSON) != string(gotUnresolvedJSON) {
		t.Fatalf("unresolved pending from cursor 2 = %s, want identical to cursor 0 %s", gotFromTwoJSON, gotUnresolvedJSON)
	}
}

// WO-407@v2: verify the R3 constant-discovery walker fails and names any eventKind* constant without an explicit string literal.
func TestExtractEventKindConstantsFailsOnImplicitAndNonLiteralDeclarations(t *testing.T) {
	t.Helper()

	cases := []struct {
		name      string
		src       string
		wantConst string
	}{
		{
			name: "implicit_repeat",
			src: `package store
const (
	eventKindExplicit = "thread.explicit"
	eventKindImplicit
)
`,
			wantConst: "eventKindImplicit",
		},
		{
			name: "iota_expression",
			src: `package store
const (
	eventKindIota = iota
)
`,
			wantConst: "eventKindIota",
		},
		{
			name: "identifier_reference",
			src: `package store
const (
	otherKind      = "thread.other"
	eventKindAlias = otherKind
)
`,
			wantConst: "eventKindAlias",
		},
		{
			name: "binary_expression",
			src: `package store
const (
	eventKindExpr = "thread." + "expr"
)
`,
			wantConst: "eventKindExpr",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			file, err := parser.ParseFile(fset, "synthetic.go", tc.src, 0)
			if err != nil {
				t.Fatalf("parser.ParseFile() error = %v", err)
			}
			kinds, err := extractEventKindConstantsFromFile("synthetic.go", file)
			if err == nil {
				t.Fatalf("expected error naming %s, got nil (kinds=%v)", tc.wantConst, kinds)
			}
			if !strings.Contains(err.Error(), tc.wantConst) {
				t.Fatalf("error %q must name offending constant %q", err.Error(), tc.wantConst)
			}
		})
	}

	t.Run("explicit_string_literals_only", func(t *testing.T) {
		src := `package store
const (
	eventKindAlpha = "thread.alpha"
	eventKindBeta  = "thread.beta"
	unrelatedConst = iota
)
`
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "synthetic.go", src, 0)
		if err != nil {
			t.Fatalf("parser.ParseFile() error = %v", err)
		}
		kinds, err := extractEventKindConstantsFromFile("synthetic.go", file)
		if err != nil {
			t.Fatalf("extractEventKindConstantsFromFile() error = %v", err)
		}
		sort.Strings(kinds)
		if strings.Join(kinds, ",") != "thread.alpha,thread.beta" {
			t.Fatalf("kinds = %v, want [thread.alpha thread.beta]", kinds)
		}
	})
}

// WO-407@v2: the only JSON keys a replayed promotion event may carry: the fields every event carries plus the pending message id.
var promotionWatchEventAllowedKeys = []string{"event_at", "event_kind", "pending_message_id", "sequence", "thread_id"}

// WO-407@v2: assert a replayed promotion event carries its kind, sequence and identifiers only, and none of the record's distinctive values.
func assertPromotionWatchEventIdentifiersOnly(
	t *testing.T,
	event ThreadEvent,
	wantKind string,
	wantSequence int64,
	wantThreadID string,
	wantPendingID string,
	forbidden []string,
) {
	t.Helper()

	raw, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("json.Marshal(%s seq %d) error = %v", wantKind, wantSequence, err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("json.Unmarshal(%s seq %d) error = %v", wantKind, wantSequence, err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if strings.Join(keys, ",") != strings.Join(promotionWatchEventAllowedKeys, ",") {
		t.Fatalf("%s seq %d JSON keys = %v, want identifiers only %v: %s", wantKind, wantSequence, keys, promotionWatchEventAllowedKeys, raw)
	}
	if fields["event_kind"] != wantKind {
		t.Fatalf("event_kind = %v, want %q: %s", fields["event_kind"], wantKind, raw)
	}
	if fields["sequence"] != float64(wantSequence) {
		t.Fatalf("sequence = %v, want %d: %s", fields["sequence"], wantSequence, raw)
	}
	if fields["thread_id"] != wantThreadID {
		t.Fatalf("thread_id = %v, want %q: %s", fields["thread_id"], wantThreadID, raw)
	}
	if fields["pending_message_id"] != wantPendingID {
		t.Fatalf("pending_message_id = %v, want %q: %s", fields["pending_message_id"], wantPendingID, raw)
	}
	for _, value := range forbidden {
		if strings.Contains(string(raw), value) {
			t.Fatalf("%s seq %d JSON leaked promotion record value %q: %s", wantKind, wantSequence, value, raw)
		}
	}
}

// WO-407@v2: distinctive values a sentinel pending promotion fixture writes into its record.
func pendingPromotionSentinelValues(sentinelTag string) []string {
	return []string{
		"msg_" + sentinelTag,
		"idem_" + sentinelTag,
		"nonce_" + sentinelTag,
		"payload-sentinel-" + sentinelTag,
		"failure-reason-sentinel-" + sentinelTag,
	}
}

// WO-407@v2: seed created(1), two promotion.pending rows for ONE pending id (2, 3), verified diagnosis (4), work order (5) and promotion.pending.resolved (6).
func seedDuplicatePendingPromotionThread(t *testing.T, st *Store) (model.Thread, PromotionPendingRecord, PromotionPendingRecord) {
	t.Helper()

	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}
	const pendingID = "pending_dup_watch"
	first := samplePendingPromotionWithSentinels(thread, pendingID, "dup_first_secret", thread.CreatedAt.Add(1*time.Minute))
	second := samplePendingPromotionWithSentinels(thread, pendingID, "dup_second_secret", thread.CreatedAt.Add(2*time.Minute))
	if err := st.RecordPromotionPending(t.Context(), first); err != nil {
		t.Fatalf("RecordPromotionPending(first) error = %v", err)
	}
	if err := st.RecordPromotionPending(t.Context(), second); err != nil {
		t.Fatalf("RecordPromotionPending(second) error = %v", err)
	}

	return thread, first, second
}

// WO-407@v2: R2-NEW, an unresolved promotion.pending replays with kind, sequence and identifiers only, from every cursor that reaches it.
func TestListThreadEventsPromotionPendingReplaysIdentifiersOnly(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}
	const sentinelTag = "unresolved_pending_secret"
	record := samplePendingPromotionWithSentinels(thread, "pending_unresolved_ids", sentinelTag, thread.CreatedAt.Add(1*time.Minute))
	if err := st.RecordPromotionPending(t.Context(), record); err != nil {
		t.Fatalf("RecordPromotionPending() error = %v", err)
	}

	for _, after := range []int64{0, 1} {
		events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, after, 16)
		if err != nil {
			t.Fatalf("ListThreadEvents(after=%d) error = %v", after, err)
		}
		pending := events[len(events)-1]
		assertPromotionWatchEventIdentifiersOnly(t, pending, eventKindPromotionPending, 2, thread.ThreadID, record.PendingMessageID, pendingPromotionSentinelValues(sentinelTag))
		if pending.PromotionPending != nil {
			t.Fatalf("after=%d promotion.pending carried a record payload: %#v", after, pending.PromotionPending)
		}
	}
}

// WO-407@v2: R2-NEW, two promotion.pending rows for one pending id both replay without any record payload (superseded and latest alike).
func TestListThreadEventsDuplicatePendingIDReplaysWithoutPayload(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread, first, second := seedDuplicatePendingPromotionThread(t, st)

	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	assertWatchEventSequences(t, events, []int64{1, 2, 3})
	forbidden := append(pendingPromotionSentinelValues("dup_first_secret"), pendingPromotionSentinelValues("dup_second_secret")...)
	assertPromotionWatchEventIdentifiersOnly(t, events[1], eventKindPromotionPending, 2, thread.ThreadID, first.PendingMessageID, forbidden)
	assertPromotionWatchEventIdentifiersOnly(t, events[2], eventKindPromotionPending, 3, thread.ThreadID, second.PendingMessageID, forbidden)
}

// WO-407@v2: R2-NEW, promotion.pending.resolved replays with kind, sequence and identifiers only (no updated_at, no resolution object).
func TestListThreadEventsPromotionPendingResolvedReplaysIdentifiersOnly(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread, first, _ := seedDuplicatePendingPromotionThread(t, st)
	finalizeDuplicatePendingPromotion(t, st, thread, first.PendingMessageID)

	events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 5, 16)
	if err != nil {
		t.Fatalf("ListThreadEvents(after=5) error = %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 promotion.pending.resolved event, got %#v", events)
	}
	assertPromotionWatchEventIdentifiersOnly(t, events[0], eventKindPromotionPendingResolved, 6, thread.ThreadID, first.PendingMessageID, nil)
	if events[0].PromotionPendingResolved != nil {
		t.Fatalf("promotion.pending.resolved carried a resolution payload: %#v", events[0].PromotionPendingResolved)
	}
}

// WO-407@v2: resolve the duplicated pending id with verified diagnosis (seq 4) and work order (seq 5); resolution lands at seq 6.
func finalizeDuplicatePendingPromotion(t *testing.T, st *Store, thread model.Thread, pendingID string) {
	t.Helper()

	verifiedDiagnosis := promotedDiagnosisEnvelope(thread.ThreadID, "msg_dup_diag", "idem_dup_diag", thread.CreatedAt.Add(3*time.Minute))
	verifiedWorkOrder := promotedWorkOrderEnvelope(thread.ThreadID, "msg_dup_wo", "idem_dup_wo", thread.CreatedAt.Add(4*time.Minute))
	if err := st.FinalizePromotion(t.Context(), pendingID, thread.CreatedAt.Add(5*time.Minute), verifiedDiagnosis, verifiedWorkOrder); err != nil {
		t.Fatalf("FinalizePromotion() error = %v", err)
	}
}

// WO-407@v2: R2-NEW keeps promotion events in the stream: sequences stay continuous and a resume from every cursor returns the exact tail.
func TestListThreadEventsPromotionReplayKeepsCursorsContinuous(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread, first, _ := seedDuplicatePendingPromotionThread(t, st)
	finalizeDuplicatePendingPromotion(t, st, thread, first.PendingMessageID)

	const lastSequence = 6
	for after := int64(0); after <= lastSequence; after++ {
		events, err := st.ListThreadEvents(t.Context(), thread.ThreadID, after, 16)
		if err != nil {
			t.Fatalf("ListThreadEvents(after=%d) error = %v", after, err)
		}
		want := make([]int64, 0, lastSequence)
		for seq := after + 1; seq <= lastSequence; seq++ {
			want = append(want, seq)
		}
		assertWatchEventSequences(t, events, want)
		for _, event := range events {
			if event.EventKind == eventKindPromotionPending || event.EventKind == eventKindPromotionPendingResolved {
				assertPromotionWatchEventIdentifiersOnly(t, event, event.EventKind, event.Sequence, thread.ThreadID, first.PendingMessageID, nil)
			}
		}
	}
}

// WO-407@v2: guard the operator-only snapshot read: the watch omission must never strip the full pending record from LoadThread.
func TestLoadThreadKeepsFullPendingPromotionRecordAfterWatchOmission(t *testing.T) {
	t.Helper()

	st := openTestStore(t)
	thread, _, second := seedDuplicatePendingPromotionThread(t, st)

	if _, err := st.ListThreadEvents(t.Context(), thread.ThreadID, 0, 16); err != nil {
		t.Fatalf("ListThreadEvents() error = %v", err)
	}
	snapshot, err := st.LoadThread(t.Context(), thread.ThreadID)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if len(snapshot.PendingPromotions) != 1 {
		t.Fatalf("expected the latest pending record only, got %#v", snapshot.PendingPromotions)
	}
	got := snapshot.PendingPromotions[0]
	if got.PendingMessageID != second.PendingMessageID ||
		got.Status != second.Status ||
		got.FailureReason != second.FailureReason ||
		got.Envelope.MessageID != second.Envelope.MessageID ||
		!got.UpdatedAt.Equal(second.UpdatedAt) {
		t.Fatalf("snapshot pending record = %#v, want full latest record %#v", got, second)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal(snapshot pending) error = %v", err)
	}
	for _, value := range pendingPromotionSentinelValues("dup_second_secret") {
		if !strings.Contains(string(raw), value) {
			t.Fatalf("snapshot pending record lost %q: %s", value, raw)
		}
	}
}
