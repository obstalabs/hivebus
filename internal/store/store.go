package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
	_ "modernc.org/sqlite"
)

// WO-22: names the storage driver and the thread event kinds
const (
	sqliteDriver              = "sqlite"
	eventKindThreadCreated    = "thread.created"
	eventKindThreadTransition = "thread.transitioned"
	eventKindEnvelopeAppended = "envelope.appended"
)

// WO-22: callers map missing and duplicate records to clear responses
var (
	ErrThreadNotFound          = errors.New("thread not found")
	ErrDuplicateThread         = errors.New("thread already exists")
	ErrDuplicateMessage        = errors.New("message already exists")
	ErrDuplicateIdempotencyKey = errors.New("idempotency key already exists")
)

// WO-22: the append-only SQLite event log behind every thread
type Store struct {
	db *sql.DB
}

// WO-22: a thread as replayed from its events
type ThreadSnapshot struct {
	Thread            model.Thread             `json:"thread"`
	Envelopes         []model.Envelope         `json:"envelopes"`
	PendingPromotions []PromotionPendingRecord `json:"pending_promotions,omitempty"` // WO-54: diagnostic promotion lane kept out of verified recovery state
	LeaseReceipts     []LeaseReceipt           `json:"lease_receipts,omitempty"`
	// WO-425@v4: questions the server closed without an answer; their requests stay in Envelopes.
	ClosedClarifications []string `json:"closed_clarifications,omitempty"`
}

// WO-425@v4: the envelopes the pending check reads: without the questions the server closed.
func (s ThreadSnapshot) pendingCheckEnvelopes() []model.Envelope {
	if len(s.ClosedClarifications) == 0 {
		return s.Envelopes
	}
	open := make([]model.Envelope, 0, len(s.Envelopes))
	for _, envelope := range s.Envelopes {
		if !slices.Contains(s.ClosedClarifications, envelope.MessageID) {
			open = append(open, envelope)
		}
	}
	return open
}

// WO-22: opens or creates the database and its schema without setup
func Open(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("path is required")
	}

	dir := filepath.Dir(path)
	if dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create db dir: %w", err)
		}
	}

	// WO-433: a transaction takes the write lock as it begins. Nearly all of them read and then write, and one
	// that started as a reader is refused outright, without waiting, when another has written since. Those
	// that only read say so with sql.TxOptions.ReadOnly and take no lock.
	db, err := sql.Open(
		sqliteDriver,
		path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate",
	)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	if err := migrate(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{db: db}, nil
}

// WO-22: releases the database handle
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// WO-22: health checks need proof the database answers
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("store is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	return s.db.PingContext(ctx)
}

// WO-22: a thread begins with one created event
func (s *Store) AppendThread(ctx context.Context, thread model.Thread) (ThreadSnapshot, error) {
	if err := thread.Validate(); err != nil {
		return ThreadSnapshot{}, err
	}
	// WO-414: refused here, where it would be stored.
	if err := validateThreadIDs(thread); err != nil {
		return ThreadSnapshot{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	payload, err := json.Marshal(thread)
	if err != nil {
		return ThreadSnapshot{}, fmt.Errorf("marshal thread: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json)
		VALUES (?, ?, ?, ?)
	`,
		thread.ThreadID,
		eventKindThreadCreated,
		formatTime(thread.CreatedAt),
		payload,
	)
	if err != nil {
		return ThreadSnapshot{}, mapInsertError(err)
	}

	return ThreadSnapshot{Thread: thread}, nil
}

// WO-22: validates and appends one message to a thread
func (s *Store) AppendEnvelope(ctx context.Context, envelope model.Envelope) error {
	if err := envelope.Validate(); err != nil {
		return err
	}
	// WO-414: refused here, where it would be stored.
	if err := validateEnvelopeIDs(envelope); err != nil {
		return err
	}
	// WO-64: direct append must not mint legacy or promotion-passed recovery truth.
	if err := ValidateThreadAppendEnvelope(envelope); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if _, err := s.LoadThread(ctx, envelope.ThreadID); err != nil {
		return err
	}
	if exists, err := s.eventExists(ctx, "message_id = ?", envelope.MessageID); err != nil {
		return err
	} else if exists {
		return ErrDuplicateMessage
	}
	if exists, err := s.eventExists(
		ctx,
		"thread_id = ? AND idempotency_key = ?",
		envelope.ThreadID,
		envelope.IdempotencyKey,
	); err != nil {
		return err
	} else if exists {
		return ErrDuplicateIdempotencyKey
	}

	payload, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("marshal envelope: %w", err)
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO thread_events (thread_id, event_kind, message_id, idempotency_key, event_at, payload_json)
		VALUES (?, ?, ?, ?, ?, ?)
	`,
		envelope.ThreadID,
		eventKindEnvelopeAppended,
		envelope.MessageID,
		envelope.IdempotencyKey,
		formatTime(envelope.SentAt),
		payload,
	)
	if err != nil {
		return mapInsertError(err)
	}

	return nil
}

// WO-22: replay rebuilds thread state from stored events only
func (s *Store) LoadThread(ctx context.Context, threadID string) (ThreadSnapshot, error) {
	if s == nil || s.db == nil {
		return ThreadSnapshot{}, errors.New("store is not initialized")
	}
	if strings.TrimSpace(threadID) == "" {
		return ThreadSnapshot{}, errors.New("thread_id is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	rows, err := s.db.QueryContext(ctx, `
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

// WO-22: one decoder rebuilds snapshots for plain and transactional reads
func loadThreadSnapshotRows(
	rows *sql.Rows,
	threadID string,
) (ThreadSnapshot, error) {
	var snapshot ThreadSnapshot
	pendingByID := make(map[string]PromotionPendingRecord)
	pendingOrder := make([]string, 0)
	foundThread := false
	for rows.Next() {
		var eventKind string
		var payload []byte
		if err := rows.Scan(&eventKind, &payload); err != nil {
			return ThreadSnapshot{}, fmt.Errorf("scan thread event: %w", err)
		}

		// WO-407@v2: preserve duplicate thread.created error before payload decoding.
		if eventKind == eventKindThreadCreated && foundThread {
			return ThreadSnapshot{}, errors.New("thread replay contains duplicate thread.created event")
		}
		// WO-407@v2: decode via shared thread event decoder so snapshot and watch replay stay aligned.
		decoded := ThreadEvent{EventKind: eventKind}
		if err := decodeThreadEventPayload(&decoded, payload); err != nil {
			return ThreadSnapshot{}, err
		}

		switch eventKind {
		case eventKindThreadCreated:
			snapshot.Thread = *decoded.Thread
			foundThread = true
		case eventKindThreadTransition:
			if !foundThread {
				return ThreadSnapshot{}, errors.New("thread transition seen before thread.created event")
			}
			if err := snapshot.Thread.Transition(decoded.Transition.Status, decoded.Transition.UpdatedAt); err != nil {
				return ThreadSnapshot{}, fmt.Errorf("apply thread transition event: %w", err)
			}
		case eventKindEnvelopeAppended:
			if decoded.Envelope.ThreadID != threadID {
				return ThreadSnapshot{}, errors.New("envelope thread_id does not match replay target")
			}
			snapshot.Envelopes = append(snapshot.Envelopes, *decoded.Envelope)
		case eventKindPromotionPending:
			if decoded.PromotionPending.Envelope.ThreadID != threadID {
				return ThreadSnapshot{}, errors.New("pending promotion thread_id does not match replay target")
			}
			if _, exists := pendingByID[decoded.PromotionPending.PendingMessageID]; !exists {
				pendingOrder = append(pendingOrder, decoded.PromotionPending.PendingMessageID)
			}
			pendingByID[decoded.PromotionPending.PendingMessageID] = *decoded.PromotionPending
		case eventKindPromotionPendingResolved:
			delete(pendingByID, decoded.PromotionPendingResolved.PendingMessageID)
		case eventKindWorkerLease:
			if decoded.LeaseReceipt.ThreadID != threadID {
				return ThreadSnapshot{}, errors.New("lease receipt thread_id does not match replay target")
			}
			snapshot.LeaseReceipts = append(snapshot.LeaseReceipts, *decoded.LeaseReceipt)
		case eventKindClarificationClosed:
			snapshot.ClosedClarifications = append(snapshot.ClosedClarifications, decoded.ClarificationClosed.MessageID)
		case eventKindArtifactRecorded:
			for _, existing := range snapshot.Thread.Evidence {
				if existing.ArtifactID == decoded.Artifact.ArtifactID {
					return ThreadSnapshot{}, fmt.Errorf("duplicate artifact event %q", decoded.Artifact.ArtifactID)
				}
			}
			snapshot.Thread.Evidence = append(snapshot.Thread.Evidence, *decoded.Artifact)
		}
	}

	if err := rows.Err(); err != nil {
		return ThreadSnapshot{}, fmt.Errorf("iterate thread events: %w", err)
	}

	if !foundThread {
		return ThreadSnapshot{}, ErrThreadNotFound
	}
	for _, pendingMessageID := range pendingOrder {
		record, exists := pendingByID[pendingMessageID]
		if !exists {
			continue
		}
		snapshot.PendingPromotions = append(snapshot.PendingPromotions, record)
	}

	return snapshot, nil
}

// WO-22: creates missing tables and indexes on open
func migrate(ctx context.Context, db execer) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS thread_events (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			thread_id TEXT NOT NULL,
			event_kind TEXT NOT NULL,
			message_id TEXT,
			idempotency_key TEXT,
			event_at TEXT NOT NULL,
			payload_json BLOB NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS thread_events_thread_created_unique
			ON thread_events(thread_id, event_kind)
			WHERE event_kind = 'thread.created'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS thread_events_message_id_unique
			ON thread_events(message_id)
			WHERE message_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS thread_events_idempotency_unique
			ON thread_events(thread_id, idempotency_key)
			WHERE idempotency_key IS NOT NULL AND idempotency_key <> ''`,
		`CREATE INDEX IF NOT EXISTS thread_events_thread_sequence_idx
			ON thread_events(thread_id, sequence)`,
		// WO-425@v4: what the store has been through; see upgrade.go.
		stateTableSchema,
		`CREATE TABLE IF NOT EXISTS worker_leases (
			lease_id TEXT PRIMARY KEY,
			thread_id TEXT NOT NULL,
			task_message_id TEXT NOT NULL,
			accepted_message_id TEXT NOT NULL,
			worker_id TEXT NOT NULL,
			claimed_at TEXT NOT NULL,
			leased_until TEXT NOT NULL,
			status TEXT NOT NULL,
			result_message_id TEXT,
			completed_at TEXT
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS worker_leases_active_task_unique
			ON worker_leases(task_message_id)
			WHERE status = 'active'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS worker_leases_active_worker_unique
			ON worker_leases(worker_id)
			WHERE status = 'active'`,
		`CREATE UNIQUE INDEX IF NOT EXISTS worker_leases_completed_task_unique
			ON worker_leases(task_message_id)
			WHERE status = 'completed'`,
		`CREATE TABLE IF NOT EXISTS agent_sessions (
			agent_id TEXT NOT NULL,
			installation_id TEXT NOT NULL,
			session_id TEXT PRIMARY KEY,
			participant_id TEXT NOT NULL,
			capabilities_json TEXT NOT NULL,
			roles_json TEXT NOT NULL DEFAULT '',
			delivery_mode TEXT NOT NULL,
			session_status TEXT NOT NULL,
			lease_expires_at TEXT NOT NULL,
			host_alias TEXT NOT NULL,
			replaces_session_id TEXT NOT NULL,
			registered_at TEXT NOT NULL,
			last_seen_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS agent_sessions_participant_status_idx
			ON agent_sessions(participant_id, session_status, lease_expires_at, last_seen_at)`,
		`CREATE TABLE IF NOT EXISTS agent_channels (
			channel_id TEXT PRIMARY KEY,
			display_name TEXT NOT NULL,
			description TEXT NOT NULL,
			restricted INTEGER NOT NULL,
			allowed_participants TEXT NOT NULL,
			allowed_agents TEXT NOT NULL,
			allowed_roles TEXT NOT NULL,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		)`,
		// WO-423@v3: who added a file, and under which task; both empty for an operator.
		`CREATE TABLE IF NOT EXISTS artifact_uploads (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			thread_id TEXT NOT NULL,
			task_message_id TEXT NOT NULL,
			uploader TEXT NOT NULL,
			artifact_id TEXT NOT NULL,
			sha256 TEXT NOT NULL,
			content_type TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS artifact_uploads_thread_digest_idx
			ON artifact_uploads(thread_id, sha256)`,
		`CREATE TABLE IF NOT EXISTS agent_messages (
			message_id TEXT PRIMARY KEY,
			sender_session_id TEXT NOT NULL,
			sender_participant_id TEXT NOT NULL,
			target_participant_id TEXT NOT NULL,
			target_agent_id TEXT NOT NULL,
			target_answer_public_key TEXT NOT NULL DEFAULT '',
			target_handle TEXT NOT NULL DEFAULT '',
			target_repository TEXT NOT NULL DEFAULT '',
			resolved_target_participant_id TEXT NOT NULL DEFAULT '',
			resolved_target_session_id TEXT NOT NULL DEFAULT '',
			resolution_mode TEXT NOT NULL DEFAULT '',
			ignored_target_participant_id TEXT NOT NULL DEFAULT '',
			channel_id TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL,
			created_at TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			state TEXT NOT NULL,
			delivered_session_id TEXT NOT NULL,
			delivered_at TEXT NOT NULL,
			reason TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS agent_messages_target_state_created_idx
			ON agent_messages(target_participant_id, state, created_at)`,
		`CREATE TABLE IF NOT EXISTS agent_message_events (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			message_id TEXT NOT NULL,
			event_at TEXT NOT NULL,
			state TEXT NOT NULL,
			target_session_id TEXT NOT NULL,
			reason TEXT NOT NULL,
			expires_at TEXT NOT NULL,
			queue_position INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS agent_message_events_message_sequence_idx
			ON agent_message_events(message_id, sequence)`,
		`CREATE TABLE IF NOT EXISTS capability_observations (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			worker_id TEXT NOT NULL,
			thread_id TEXT NOT NULL,
			lease_id TEXT NOT NULL,
			task_message_id TEXT NOT NULL,
			result_message_id TEXT NOT NULL,
			capability_id TEXT NOT NULL,
			tool_name TEXT NOT NULL,
			success INTEGER NOT NULL,
			observed_at TEXT NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS capability_observations_lease_capability_unique
			ON capability_observations(lease_id, capability_id)`,
		`CREATE INDEX IF NOT EXISTS capability_observations_worker_observed_idx
			ON capability_observations(worker_id, observed_at DESC)`,
		`CREATE TABLE IF NOT EXISTS worker_capabilities (
			worker_id TEXT NOT NULL,
			capability_id TEXT NOT NULL,
			requirements_text TEXT NOT NULL,
			risk_level TEXT NOT NULL,
			trust_level TEXT NOT NULL,
			observation_count INTEGER NOT NULL,
			success_count INTEGER NOT NULL,
			first_observed_at TEXT NOT NULL,
			last_observed_at TEXT NOT NULL,
			approved_by TEXT NOT NULL,
			approved_at TEXT NOT NULL,
			last_observed_tool TEXT NOT NULL,
			PRIMARY KEY(worker_id, capability_id)
		)`,
		`CREATE INDEX IF NOT EXISTS worker_capabilities_worker_trust_idx
			ON worker_capabilities(worker_id, trust_level, last_observed_at)`,
	}

	for _, statement := range statements {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("migrate sqlite store: %w", err)
		}
	}

	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_sessions ADD COLUMN roles_json TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_messages ADD COLUMN channel_id TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	// WO-434: every column is made here, before anything listens; adding one on first use let two first
	// callers both add it.
	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_sessions ADD COLUMN answer_public_key TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	// WO-161: queued inbox reloads must preserve the target session answer key.
	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_messages ADD COLUMN target_answer_public_key TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	// WO-175: durable handle-resolution provenance must survive message reloads.
	for _, column := range agentMessageResolutionColumns {
		if err := execIgnoreDuplicateColumn(ctx, db, fmt.Sprintf(`
			ALTER TABLE agent_messages ADD COLUMN %s TEXT NOT NULL DEFAULT ''
		`, column)); err != nil {
			return err
		}
	}
	// WO-174: stable logical handle + repository scope enable server-side
	// handle->freshest-live-participant resolution at send time (ARP-style).
	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_sessions ADD COLUMN handle TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	if err := execIgnoreDuplicateColumn(ctx, db, `
		ALTER TABLE agent_sessions ADD COLUMN repository TEXT NOT NULL DEFAULT ''
	`); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `
		CREATE INDEX IF NOT EXISTS agent_sessions_handle_idx
			ON agent_sessions(handle, repository, session_status, lease_expires_at, last_seen_at)
	`); err != nil {
		return fmt.Errorf("migrate sqlite store: %w", err)
	}

	return nil
}

// WO-22: timestamps are stored in UTC with nanoseconds
func formatTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}

// WO-22: uniqueness violations become named duplicate errors
func mapInsertError(err error) error {
	if err == nil {
		return nil
	}

	message := err.Error()
	switch {
	case strings.Contains(message, "thread_events.thread_id, thread_events.event_kind"):
		return ErrDuplicateThread
	case strings.Contains(message, "thread_events.message_id"):
		return ErrDuplicateMessage
	case strings.Contains(message, "thread_events.thread_id, thread_events.idempotency_key"):
		return ErrDuplicateIdempotencyKey
	default:
		return err
	}
}

// WO-21: re-running a column migration is harmless
func execIgnoreDuplicateColumn(ctx context.Context, db execer, statement string) error {
	if _, err := db.ExecContext(ctx, statement); err != nil {
		if strings.Contains(err.Error(), "duplicate column name") {
			return nil
		}
		return fmt.Errorf("migrate sqlite store: %w", err)
	}
	return nil
}

// WO-22: reports whether a matching event is already stored
func (s *Store) eventExists(ctx context.Context, predicate string, args ...any) (bool, error) {
	query := "SELECT 1 FROM thread_events WHERE " + predicate + " LIMIT 1"

	row := s.db.QueryRowContext(ctx, query, args...)
	var marker int
	if err := row.Scan(&marker); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("query event existence: %w", err)
	}

	return true, nil
}
