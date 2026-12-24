package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-26: clarification errors: already pending, no longer pending, deadline passed
var (
	ErrClarificationPending = errors.New("clarification is already pending")
	ErrClarificationStale   = errors.New("clarification is no longer pending")
	ErrClarificationExpired = errors.New("clarification deadline has expired")
)

// WO-26: a worker pauses its task with one pending question
// WO-413@v2: refuses a call that names no caller.
func (s *Store) AppendClarificationRequest(
	ctx context.Context,
	caller Caller,
	leaseID string,
	workerID string,
	request model.Envelope,
	now time.Time,
) error {
	if err := caller.require(); err != nil {
		return err
	}
	if strings.TrimSpace(leaseID) == "" {
		return errors.New("lease_id is required")
	}
	if strings.TrimSpace(workerID) == "" {
		return errors.New("worker_id is required")
	}
	// WO-416@v2: a worker token names only itself.
	if !caller.actsFor(workerID) {
		return ErrNotCallerParticipant
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin clarification request transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	if err := expireStaleLeasesTx(ctx, tx, now); err != nil {
		return err
	}

	lease, err := loadLeaseTx(ctx, tx, leaseID)
	if err != nil {
		return err
	}
	// WO-416@v2: another worker's lease answers like an unknown one, before its state.
	if lease.WorkerID != workerID {
		return ErrLeaseNotFound
	}
	switch lease.Status {
	case LeaseStatusExpired:
		return ErrLeaseExpired
	case LeaseStatusCompleted:
		return ErrLeaseFinalized
	case LeaseStatusActive:
	default:
		return fmt.Errorf("unsupported lease status %q", lease.Status)
	}

	taskRequest, err := loadTaskEnvelopeTx(ctx, tx, lease.TaskMessageID)
	if err != nil {
		return err
	}
	// WO-422@v2: before it is checked or stored.
	if err := caller.stampEnvelope(&request); err != nil {
		return err
	}
	if err := caller.stampClarification(&request, taskRequest); err != nil {
		return err
	}
	if err := request.ValidateClarificationRequest(taskRequest); err != nil {
		return err
	}
	if request.From != workerID {
		return errors.New("clarification.request from must match worker_id")
	}
	// WO-438: a question that has already run out could never be answered, and would hold its task.
	if !request.Deadline.After(now) {
		return errors.New("invalid clarification.request: deadline must be in the future")
	}

	snapshot, err := loadThreadSnapshotTx(ctx, tx, lease.ThreadID)
	if err != nil {
		return err
	}
	// WO-438: only this task's own question is in the way.
	open, err := snapshot.Thread.HasPendingClarification(lease.TaskMessageID, snapshot.pendingCheckEnvelopes(), now)
	if err != nil {
		return err
	}
	if open {
		return ErrClarificationPending
	}

	if err := insertEnvelopeEventTx(ctx, tx, request); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit clarification request: %w", err)
	}

	return nil
}

// WO-26: only a current, unexpired reply resolves the question
func (s *Store) AppendClarificationResponse(
	ctx context.Context,
	threadID string,
	response model.Envelope,
	now time.Time,
) error {
	if strings.TrimSpace(threadID) == "" {
		return errors.New("thread_id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin clarification response transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	snapshot, err := loadThreadSnapshotTx(ctx, tx, threadID)
	if err != nil {
		return err
	}
	pending, err := snapshot.Thread.PendingClarifications(snapshot.pendingCheckEnvelopes(), now)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return ErrClarificationStale
	}
	// WO-438: the reply says which question it answers.
	at := slices.IndexFunc(pending, func(open model.PendingClarification) bool {
		return open.Request.MessageID == strings.TrimSpace(response.ReplyTo)
	})
	if at < 0 && len(pending) > 1 {
		return errors.New("clarification.response reply_to must match a pending clarification.request")
	}
	// with one question open, a reply to something else is told what is wrong with it
	state := pending[max(at, 0)]
	if err := response.ValidateClarificationResponse(state.TaskRequest, state.Request); err != nil {
		return err
	}
	if state.Expired {
		return ErrClarificationExpired
	}
	if strings.TrimSpace(response.ThreadID) != threadID {
		return errors.New("clarification.response thread_id must match request path")
	}

	if err := insertEnvelopeEventTx(ctx, tx, response); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit clarification response: %w", err)
	}

	return nil
}

// WO-26: loads a thread snapshot inside a transaction
func loadThreadSnapshotTx(ctx context.Context, tx *sql.Tx, threadID string) (ThreadSnapshot, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT event_kind, payload_json
		FROM thread_events
		WHERE thread_id = ?
		ORDER BY sequence ASC
	`, threadID)
	if err != nil {
		return ThreadSnapshot{}, fmt.Errorf("query thread events: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	return loadThreadSnapshotRows(rows, threadID)
}
