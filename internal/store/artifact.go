package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-24: artifact metadata is part of the thread's event stream
const eventKindArtifactRecorded = "artifact.recorded"

// WO-24: an artifact id may appear once in a thread
var ErrDuplicateArtifactID = errors.New("artifact already exists in thread")

// WO-24: ties stored artifact metadata to its thread for replay
// WO-455@v2: an artifact id is recorded once per thread, also when uploads of it arrive together
func (s *Store) AppendArtifact(ctx context.Context, threadID string, artifact model.Artifact, at string) error {
	if strings.TrimSpace(threadID) == "" {
		return errors.New("thread_id is required")
	}
	if err := artifact.Validate(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// WO-455@v2: read before the replay, so that the replay has seen every event up to this one.
	var replayedThrough int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(sequence), 0) FROM thread_events WHERE thread_id = ?`, threadID,
	).Scan(&replayedThrough); err != nil {
		return fmt.Errorf("read thread position: %w", err)
	}

	snapshot, err := s.LoadThread(ctx, threadID)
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

	// WO-455@v2: one statement looks and inserts, so no other upload can come between the two. Events are only ever
	// added, so an id the replay did not see can only be in a later event, and the write lock is never held while
	// the thread's history is read. payload_json holds JSON text in a blob, hence the cast.
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json)
		SELECT ?, ?, ?, ?
		WHERE NOT EXISTS (
			SELECT 1 FROM thread_events
			WHERE thread_id = ? AND sequence > ? AND event_kind = ?
				AND json_extract(CAST(payload_json AS TEXT), '$.artifact_id') = ?
		)
	`,
		threadID, eventKindArtifactRecorded, at, payload,
		threadID, replayedThrough, eventKindArtifactRecorded, artifact.ArtifactID,
	)
	if err != nil {
		return fmt.Errorf("insert artifact event: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("insert artifact event: %w", err)
	}
	if inserted == 0 {
		return ErrDuplicateArtifactID
	}

	return nil
}
