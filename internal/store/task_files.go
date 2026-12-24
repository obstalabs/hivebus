package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// The boundary for files is the task. Operator and local callers need no lease; a worker adds files to the
// task it holds, and reads that task's files, the operator's, and those the task request names.

// WO-423@v3: the lease a worker holds now, or nil.
func heldLeaseTx(ctx context.Context, tx *sql.Tx, workerID string, now time.Time) (*Lease, error) {
	lease, err := findActiveLeaseByWorkerTx(ctx, tx, workerID)
	if err != nil || lease == nil || !lease.LeasedUntil.After(now) {
		return nil, err
	}
	return lease, nil
}

// WO-423@v3: the lease under which a worker may add to a thread. It has to be the one the upload was admitted
// under, if it was: a lease that ended or was replaced is refused.
func uploadLeaseTx(ctx context.Context, tx *sql.Tx, caller Caller, threadID string, now time.Time) (*Lease, error) {
	lease, err := heldLeaseTx(ctx, tx, caller.id, now)
	if err != nil {
		return nil, err
	}
	if lease == nil || lease.ThreadID != threadID || (caller.uploadLease != "" && caller.uploadLease != lease.LeaseID) {
		return nil, ErrThreadNotFound
	}
	return lease, nil
}

// MayAddArtifact says whether the caller may add a file to a thread, and returns the caller bound to the
// lease that allows it. For a worker without one it answers ErrThreadNotFound, the same as for a thread that
// does not exist, and reads nothing of the thread.
// WO-423@v3: asked before the thread is read, and again before a byte is written.
func (s *Store) MayAddArtifact(ctx context.Context, caller Caller, threadID string, now time.Time) (Caller, error) {
	if err := caller.require(); err != nil {
		return Caller{}, err
	}
	if caller.kind != callerWorker {
		return caller, nil
	}
	// WO-433: reads only, so it does not queue behind a writer.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Caller{}, fmt.Errorf("begin file check: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	lease, err := uploadLeaseTx(ctx, tx, caller, threadID, now)
	if err != nil {
		return Caller{}, err
	}
	caller.uploadLease = lease.LeaseID
	return caller, nil
}

// MayReadArtifact says whether the caller may read a digest. A digest alone opens nothing: for a worker it
// answers os.ErrNotExist, as for unknown bytes, unless its task makes the file readable.
// It returns the content type of the record that admits the read, which is empty if that record names none.
// WO-423@v3: the read side of the task boundary.
// WO-435: the manifest beside the bytes is shared by every upload of them, so it says nothing to a reader.
func (s *Store) MayReadArtifact(ctx context.Context, caller Caller, digest string, now time.Time) (string, error) {
	if err := caller.require(); err != nil {
		return "", err
	}
	// WO-433: reads only, so it does not queue behind a writer.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("begin file check: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
	}()

	// bytes that nothing records are nobody's: an upload that was refused after its bytes were written
	if caller.kind != callerWorker {
		return recordedTx(ctx, tx, digest)
	}

	lease, err := heldLeaseTx(ctx, tx, caller.id, now)
	if err != nil {
		return "", err
	}
	if lease == nil {
		return "", os.ErrNotExist
	}

	// added under this task, or by an operator
	var contentType string
	err = tx.QueryRowContext(ctx, `
		SELECT content_type FROM artifact_uploads
		WHERE thread_id = ? AND sha256 = ? AND (uploader = '' OR task_message_id = ?)
		ORDER BY sequence DESC LIMIT 1
	`, lease.ThreadID, digest, lease.TaskMessageID).Scan(&contentType)
	switch {
	case err == nil:
		return contentType, nil
	case !errors.Is(err, sql.ErrNoRows):
		return "", fmt.Errorf("query file records: %w", err)
	}

	open, err := openByThreadTx(ctx, tx, lease.ThreadID, lease.TaskMessageID)
	if err != nil {
		return "", err
	}
	for _, file := range open {
		if file.digest == digest {
			return file.contentType, nil
		}
	}
	return "", os.ErrNotExist
}

// WO-423@v3: a digest is known if an upload, a file event or a thread's creation record names it.
// WO-435: the latest upload speaks for it, else the record it came with.
func recordedTx(ctx context.Context, tx *sql.Tx, digest string) (string, error) {
	var contentType string
	err := tx.QueryRowContext(ctx, `
		SELECT content_type FROM (
			SELECT 1 AS rank, sequence, content_type FROM artifact_uploads WHERE sha256 = ?1
			UNION ALL
			SELECT 2, sequence, COALESCE(CASE WHEN json_valid(CAST(payload_json AS TEXT))
				THEN json_extract(CAST(payload_json AS TEXT), '$.content_type') END, '')
			FROM thread_events WHERE event_kind = ?2 AND
				CASE WHEN json_valid(CAST(payload_json AS TEXT))
					THEN json_extract(CAST(payload_json AS TEXT), '$.sha256') END = ?1
			UNION ALL
			SELECT 3, event.sequence, COALESCE(json_extract(file.value, '$.content_type'), '')
			FROM thread_events AS event, json_each(
				CASE WHEN json_valid(CAST(event.payload_json AS TEXT)) THEN CAST(event.payload_json AS TEXT) ELSE '{}' END,
				'$.evidence') AS file
			WHERE event.event_kind = ?3 AND json_extract(file.value, '$.sha256') = ?1
		) ORDER BY rank, sequence DESC LIMIT 1
	`, digest, eventKindArtifactRecorded, eventKindThreadCreated).Scan(&contentType)
	if errors.Is(err, sql.ErrNoRows) {
		return "", os.ErrNotExist
	}
	if err != nil {
		return "", fmt.Errorf("query file records: %w", err)
	}
	return contentType, nil
}

// WO-435: a file a task may open, with the content type its own record gives it.
type openFile struct {
	digest      string
	contentType string
}

// WO-423@v3: the digests attached when a thread was created, which is all that is known of files from before
// uploads were recorded, and the files the task request names. A name opens a recorded upload only, and only
// one that stands before the request in the thread: an older file that was not attached at creation, and
// whatever is later uploaded under a named ID, stay closed.
func openByThreadTx(ctx context.Context, tx *sql.Tx, threadID, taskMessageID string) ([]openFile, error) {
	open, named, err := creationFilesTx(ctx, tx, threadID, taskMessageID)
	if err != nil {
		return nil, err
	}
	for _, id := range named {
		var file openFile
		err := tx.QueryRowContext(ctx, `
			SELECT sha256, content_type FROM artifact_uploads WHERE thread_id = ? AND artifact_id = ?
		`, threadID, id).Scan(&file.digest, &file.contentType)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return nil, fmt.Errorf("query named file: %w", err)
		default:
			open = append(open, file)
		}
	}
	return open, nil
}

// WO-423@v3: from the thread's events, the digests attached at creation, and of the IDs the task request names
// those whose file the thread already held when the request was written.
func creationFilesTx(
	ctx context.Context, tx *sql.Tx, threadID, taskMessageID string,
) (open []openFile, named []string, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT event_kind, event_at, payload_json FROM thread_events WHERE thread_id = ? ORDER BY sequence ASC
	`, threadID)
	if err != nil {
		return nil, nil, fmt.Errorf("query thread files: %w", err)
	}
	defer func() {
		_ = rows.Close()
	}()

	createdAt, creating := "", false
	held := map[string]bool{}
	for rows.Next() {
		var kind, at string
		var payload []byte
		if err := rows.Scan(&kind, &at, &payload); err != nil {
			return nil, nil, fmt.Errorf("scan thread files: %w", err)
		}
		switch kind {
		case eventKindThreadCreated:
			var thread model.Thread
			if err := json.Unmarshal(payload, &thread); err != nil {
				return nil, nil, fmt.Errorf("unmarshal thread: %w", err)
			}
			for _, file := range thread.Evidence {
				open = append(open, openFile{file.SHA256, file.ContentType})
			}
			createdAt, creating = at, true
		case eventKindArtifactRecorded:
			// intake writes these with the thread, under its time; a later upload carries its own
			creating = creating && at == createdAt
			var file model.Artifact
			if err := json.Unmarshal(payload, &file); err != nil {
				return nil, nil, fmt.Errorf("unmarshal file: %w", err)
			}
			held[file.ArtifactID] = true
			if creating {
				open = append(open, openFile{file.SHA256, file.ContentType})
			}
		default:
			creating = false
			if kind != eventKindEnvelopeAppended {
				continue
			}
			var envelope model.Envelope
			if err := json.Unmarshal(payload, &envelope); err != nil {
				return nil, nil, fmt.Errorf("unmarshal message: %w", err)
			}
			if envelope.MessageID == taskMessageID && envelope.Type == model.MessageTypeTaskRequest {
				// by the order of the thread's events, not by any clock
				for _, id := range envelope.ArtifactIDs {
					if held[id] {
						named = append(named, id)
					}
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate thread files: %w", err)
	}
	return open, named, nil
}

// WO-423@v3: records who added a file and under which task, in the transaction that records the file. An
// operator's record names neither.
func recordUploadTx(
	ctx context.Context, tx *sql.Tx, caller Caller, threadID string, artifact model.Artifact, now time.Time,
) error {
	task, uploader := "", ""
	if caller.kind == callerWorker {
		// checked again here: the lease may have ended while the bytes were written
		lease, err := uploadLeaseTx(ctx, tx, caller, threadID, now)
		if err != nil {
			return err
		}
		task, uploader = lease.TaskMessageID, caller.id
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO artifact_uploads (thread_id, task_message_id, uploader, artifact_id, sha256, content_type)
		VALUES (?, ?, ?, ?, ?, ?)
	`, threadID, task, uploader, artifact.ArtifactID, artifact.SHA256, artifact.ContentType); err != nil {
		return fmt.Errorf("insert file record: %w", err)
	}
	return nil
}
