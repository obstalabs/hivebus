package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-407@v2: expose only the pending_message_id and updated_at already persisted for promotion resolution replay.
type PromotionPendingResolution struct {
	PendingMessageID string    `json:"pending_message_id"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// WO-407@v2: carry typed payloads for all stored thread_events kinds without widening promotion visibility.
// WO-25@v3: one replayable thread event with its sequence
type ThreadEvent struct {
	Sequence                 int64                       `json:"sequence"`
	ThreadID                 string                      `json:"thread_id"`
	EventKind                string                      `json:"event_kind"`
	EventAt                  time.Time                   `json:"event_at"`
	Envelope                 *model.Envelope             `json:"envelope,omitempty"`
	Thread                   *model.Thread               `json:"thread,omitempty"`
	Transition               *ThreadTransitionEvent      `json:"transition,omitempty"` // WO-407@v2: status transition payload for thread.transitioned replay
	Artifact                 *model.Artifact             `json:"artifact,omitempty"`
	LeaseReceipt             *LeaseReceipt               `json:"lease_receipt,omitempty"`
	ClarificationClosed      *ClarificationClosedEvent   `json:"clarification_closed,omitempty"`       // WO-425@v4: a question the server closed
	PromotionPending         *PromotionPendingRecord     `json:"promotion_pending,omitempty"`          // WO-407@v2: matches ThreadSnapshot.PendingPromotions diagnostic lane
	PendingMessageID         string                      `json:"pending_message_id,omitempty"`         // WO-407@v2: carries pending id on resolved promotion.pending replay when record payload is omitted
	PromotionPendingResolved *PromotionPendingResolution `json:"promotion_pending_resolved,omitempty"` // WO-407@v2: resolution marker with pending_message_id and updated_at only
}

// WO-407@v2: single payload decoder shared by snapshot replay and watch replay to prevent event-kind drift.
func decodeThreadEventPayload(event *ThreadEvent, payload []byte) error {
	switch event.EventKind {
	case eventKindThreadCreated:
		var thread model.Thread
		if err := json.Unmarshal(payload, &thread); err != nil {
			return fmt.Errorf("unmarshal thread event: %w", err)
		}
		if err := thread.Validate(); err != nil {
			return fmt.Errorf("invalid thread event: %w", err)
		}
		event.Thread = &thread
	case eventKindThreadTransition:
		var transition ThreadTransitionEvent
		if err := json.Unmarshal(payload, &transition); err != nil {
			return fmt.Errorf("unmarshal thread transition event: %w", err)
		}
		if err := transition.Validate(); err != nil {
			return fmt.Errorf("invalid thread transition event: %w", err)
		}
		event.Transition = &transition
	case eventKindEnvelopeAppended:
		var envelope model.Envelope
		if err := json.Unmarshal(payload, &envelope); err != nil {
			return fmt.Errorf("unmarshal envelope event: %w", err)
		}
		if err := envelope.Validate(); err != nil {
			return fmt.Errorf("invalid envelope event: %w", err)
		}
		event.Envelope = &envelope
	case eventKindClarificationClosed:
		var closed ClarificationClosedEvent
		if err := json.Unmarshal(payload, &closed); err != nil {
			return fmt.Errorf("unmarshal closed clarification event: %w", err)
		}
		if closed.MessageID == "" {
			return errors.New("closed clarification event names no message")
		}
		event.ClarificationClosed = &closed
	case eventKindArtifactRecorded:
		var artifact model.Artifact
		if err := json.Unmarshal(payload, &artifact); err != nil {
			return fmt.Errorf("unmarshal artifact event: %w", err)
		}
		if err := artifact.Validate(); err != nil {
			return fmt.Errorf("invalid artifact event: %w", err)
		}
		event.Artifact = &artifact
	case eventKindWorkerLease:
		var receipt LeaseReceipt
		if err := json.Unmarshal(payload, &receipt); err != nil {
			return fmt.Errorf("unmarshal lease receipt event: %w", err)
		}
		event.LeaseReceipt = &receipt
	case eventKindPromotionPending:
		var record PromotionPendingRecord
		if err := json.Unmarshal(payload, &record); err != nil {
			return fmt.Errorf("unmarshal pending promotion event: %w", err)
		}
		if err := record.Validate(); err != nil {
			return fmt.Errorf("invalid pending promotion event: %w", err)
		}
		event.PromotionPending = &record
	case eventKindPromotionPendingResolved:
		var resolution promotionPendingResolution
		if err := json.Unmarshal(payload, &resolution); err != nil {
			return fmt.Errorf("unmarshal pending promotion resolution event: %w", err)
		}
		if err := resolution.Validate(); err != nil {
			return fmt.Errorf("invalid pending promotion resolution event: %w", err)
		}
		resolved := PromotionPendingResolution(resolution)
		event.PromotionPendingResolved = &resolved
	default:
		return fmt.Errorf("unsupported event kind %q", event.EventKind)
	}

	return nil
}

// WO-25@v3: watchers resume after a sequence and get events in order
func (s *Store) ListThreadEvents(
	ctx context.Context,
	threadID string,
	afterSequence int64,
	limit int,
) ([]ThreadEvent, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("store is not initialized")
	}
	if strings.TrimSpace(threadID) == "" {
		return nil, errors.New("thread_id is required")
	}
	if afterSequence < 0 {
		return nil, errors.New("after_sequence must be zero or positive")
	}
	if limit <= 0 {
		limit = 128
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT sequence, event_kind, event_at, payload_json
		FROM thread_events
		WHERE thread_id = ? AND sequence > ?
		ORDER BY sequence ASC
		LIMIT ?
	`, threadID, afterSequence, limit)
	if err != nil {
		return nil, fmt.Errorf("query thread events: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	events := make([]ThreadEvent, 0, limit)
	for rows.Next() {
		var event ThreadEvent
		var eventAt string
		var payload []byte
		if err := rows.Scan(&event.Sequence, &event.EventKind, &eventAt, &payload); err != nil {
			return nil, fmt.Errorf("scan thread event: %w", err)
		}
		event.ThreadID = threadID
		event.EventAt = parseTime(eventAt)

		// WO-407@v2: decode via shared thread event decoder so watch replay handles every stored event kind.
		if err := decodeThreadEventPayload(&event, payload); err != nil {
			return nil, err
		}

		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate thread events: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close thread events: %w", err)
	}

	// WO-407@v2: watch replay never delivers a promotion record payload to any caller; only the snapshot read carries it.
	for i := range events {
		omitPromotionEventPayload(&events[i])
	}

	if len(events) == 0 {
		if _, err := s.LoadThread(ctx, threadID); err != nil {
			return nil, err
		}
	}

	return events, nil
}

// WO-407@v2: reduce a watch-path promotion event to kind, sequence and identifiers; the event stays so resume cursors remain continuous.
func omitPromotionEventPayload(event *ThreadEvent) {
	switch event.EventKind {
	case eventKindPromotionPending:
		if event.PromotionPending != nil {
			event.PendingMessageID = event.PromotionPending.PendingMessageID
		}
		event.PromotionPending = nil
	case eventKindPromotionPendingResolved:
		if event.PromotionPendingResolved != nil {
			event.PendingMessageID = event.PromotionPendingResolved.PendingMessageID
		}
		event.PromotionPendingResolved = nil
	}
}
