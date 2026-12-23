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

// WO-24: artifact metadata is part of the thread's event stream
const eventKindArtifactRecorded = "artifact.recorded"

// WO-24: an artifact id may appear once in a thread
var ErrDuplicateArtifactID = errors.New("artifact already exists in thread")

// WO-24: ties stored artifact metadata to its thread for replay
// WO-413: refuses a call that names no caller.
func (s *Store) AppendArtifact(ctx context.Context, caller Caller, threadID string, artifact model.Artifact, at string) error {
	if err := caller.require(); err != nil {
		return err
	}
	if strings.TrimSpace(threadID) == "" {
		return errors.New("thread_id is required")
	}
	if err := artifact.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// WO-423: one transaction, so the lease still holds when the record is written.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin artifact transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	// The write lock first: a transaction that reads and then writes is refused if another one committed in
	// between, and uploads from several workers do exactly that.
	if _, err := tx.ExecContext(ctx, `UPDATE artifact_uploads SET sequence = sequence WHERE 0`); err != nil {
		return fmt.Errorf("lock artifact records: %w", err)
	}
	// the clock is read once the lock is held, not when the upload arrived
	if err := recordUploadTx(ctx, tx, caller, threadID, artifact, time.Now().UTC()); err != nil {
		return err
	}
	snapshot, err := loadThreadSnapshotTx(ctx, tx, threadID)
	if err != nil {
		return err
	}
	for _, existing := range snapshot.Thread.Evidence {
		if existing.ArtifactID == artifact.ArtifactID {
			return ErrDuplicateArtifactID
		}
	}

	payload, err := json.Marshal(artifact)
	if err != nil {
		return fmt.Errorf("marshal artifact: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json)
		VALUES (?, ?, ?, ?)
	`,
		threadID,
		eventKindArtifactRecorded,
		at,
		payload,
	); err != nil {
		return fmt.Errorf("insert artifact event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit artifact: %w", err)
	}

	return nil
}
