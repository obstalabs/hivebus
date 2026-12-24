package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// The upgrade to the sender identity rule runs once per database, and again when a database that ran with
// auth disabled is served with auth on. Whatever it takes away, it takes away in one transaction, after a
// copy of the database has been written beside it.

// WO-425@v4: the names the upgrade records and reads.
const (
	// WO-425@v4: closes a question that was open when the upgrade ran; the pending check reads it.
	eventKindClarificationClosed = "clarification.closed"

	// stateIdentityRule records that the reset has run or was never needed; stateAuthMode the mode last served.
	stateIdentityRule = "identity_rule"
	stateAuthMode     = "auth_mode"
	authModeOn        = "on"
	authModeOff       = "off"

	copySuffix       = ".before-0.4.0"
	maxCopies        = 1000
	upgradeReason    = "expired by the 0.4.0 upgrade"
	stateTableSchema = `CREATE TABLE IF NOT EXISTS store_state (key TEXT PRIMARY KEY, value TEXT NOT NULL)`
)

// ClarificationClosedEvent names a question the server closed without an answer.
// WO-425@v4: the server's own event, not an invented reply.
type ClarificationClosedEvent struct {
	MessageID string    `json:"message_id"`
	Reason    string    `json:"reason"`
	ClosedAt  time.Time `json:"closed_at"`
}

// UpgradeReport says what an upgrade did. It is empty when there was nothing to do.
// WO-425@v4: what the operator is told, in serve and embed.
type UpgradeReport struct {
	Copy           string
	Leases         int
	Sessions       int
	Approvals      int
	Messages       int
	Clarifications int
	// OutOfForm lists the IDs outside the form that queued messages and unfinished tasks were addressed to.
	OutOfForm []string
}

// String renders the report for a log, and is empty when nothing was reset.
// WO-425@v4: what the operator reads about the reset.
func (r UpgradeReport) String() string {
	if r.Copy == "" {
		return ""
	}
	var out strings.Builder
	fmt.Fprintf(&out, "hivebus reset what was granted before sender identity was enforced.\n")
	fmt.Fprintf(&out, "  copy of the database as it was: %s\n", r.Copy)
	fmt.Fprintf(&out, "  expired leases: %d (their tasks can be claimed again)\n", r.Leases)
	fmt.Fprintf(&out, "  sessions that must register again: %d\n", r.Sessions)
	fmt.Fprintf(&out, "  capability approvals to give again: %d\n", r.Approvals)
	fmt.Fprintf(&out, "  expired queued messages: %d\n", r.Messages)
	fmt.Fprintf(&out, "  closed open questions: %d\n", r.Clarifications)
	if len(r.OutOfForm) > 0 {
		fmt.Fprintf(&out, "  unfinished work addressed to IDs that are no longer valid, which nobody can receive: %q\n",
			r.OutOfForm)
	}
	return out.String()
}

// upgradeFault lets a test fail the upgrade after a named step.
var upgradeFault = func(string) error { return nil }

// commitUpgrade lets a test make the commit itself report a failure.
// WO-425@v4: a replaceable commit, for the failure test.
var commitUpgrade = (*sql.Tx).Commit

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// OpenForServing opens the store for a server: the upgrade first, then Open. A server calls this and not Open.
// When there is something to reset, log is told where the copy is before anything changes.
// WO-425@v4: the one way to a serving store, so that no listener opens on a database that was not upgraded.
func OpenForServing(
	ctx context.Context, path string, authDisabled bool, now time.Time, log io.Writer,
) (*Store, UpgradeReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	report, err := upgrade(ctx, path, authDisabled, now.UTC(), log)
	if err != nil {
		return nil, UpgradeReport{}, err
	}
	st, err := Open(path)
	if err != nil {
		if report.Copy != "" {
			err = fmt.Errorf("the upgrade was saved but the database did not open: %w; "+
				"to go back, start the previous version with --db %s", err, report.Copy)
		}
		return nil, report, err
	}
	return st, report, nil
}

// WO-425@v4: under one write lock: the copy, then schema, reset and the record of it, committed together.
func upgrade(
	ctx context.Context, path string, authDisabled bool, now time.Time, log io.Writer,
) (report UpgradeReport, err error) {
	// WO-437: every failure says what it left and how to go back.
	var copied string
	defer func() {
		if err != nil {
			report, err = UpgradeReport{}, upgradeFailure(err, copied)
		}
	}()

	if strings.TrimSpace(path) == "" {
		return report, errors.New("path is required")
	}
	_, err = os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return report, fmt.Errorf("create db dir: %w", err)
		}
	case err != nil:
		return report, fmt.Errorf("stat database: %w", err)
	}

	// _txlock: a transaction takes the write lock as it begins, so two servers cannot both reset.
	db, err := sql.Open(sqliteDriver,
		path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate")
	if err != nil {
		return report, fmt.Errorf("open sqlite: %w", err)
	}
	defer func() { _ = db.Close() }()

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return report, fmt.Errorf("lock the database for the upgrade: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	needed, err := resetNeeded(ctx, tx, authDisabled)
	if err != nil {
		return report, err
	}
	if needed {
		// on a second connection, which reads what is committed; nothing more can be while tx holds the lock
		if copied, err = copyDatabase(ctx, db, path); err != nil {
			return report, fmt.Errorf("the upgrade needs a copy of the database first and could not write it: %w", err)
		}
	}
	if needed {
		report.Copy = copied
		if _, err := fmt.Fprintf(log, "hivebus is upgrading the database. A copy of it as it is now: %s\n",
			copied); err != nil {
			return UpgradeReport{}, fmt.Errorf("cannot say where the copy is: %w", err)
		}
	}

	if err := applyUpgrade(ctx, tx, needed, authDisabled, now, &report, log); err != nil {
		return UpgradeReport{}, err
	}
	return report, nil
}

// WO-437
const copyMode fs.FileMode = 0o600

// errCommit marks a failure of the commit itself, after which the outcome is not certain.
// WO-425@v4: a failed commit keeps the copy.
var errCommit = errors.New("commit upgrade")

// how to go back when the database was not changed
const unchangedGoBack = "the database is as it was: to go back, start the previous version on it as before"

// WO-425@v4: says what a failed upgrade left behind. Before the commit the database is untouched, so the copy
// this start made is removed: a server restarted into the same failure would otherwise fill the disk with
// copies. A copy from an earlier start is never touched.
// WO-437: and how to go back to the previous version (design point 2).
func upgradeFailure(cause error, copied string) error {
	switch {
	case errors.Is(cause, errCommit) && copied != "":
		return fmt.Errorf("the upgrade may or may not have been committed: %w; "+
			"a copy of the database as it was before is at %s: to go back, start the previous version with --db %s",
			cause, copied, copied)
	case errors.Is(cause, errCommit):
		return fmt.Errorf("the upgrade may or may not have been committed: %w; "+
			"nothing was to be reset: to go back, start the previous version on the database as before", cause)
	case copied == "":
		return fmt.Errorf("upgrade failed and changed nothing: %w; %s", cause, unchangedGoBack)
	}
	if err := os.Remove(copied); err != nil {
		return fmt.Errorf("upgrade failed and changed nothing: %w; the copy made for this start is still at %s: %w; %s",
			cause, copied, err, unchangedGoBack)
	}
	return fmt.Errorf("upgrade failed and changed nothing: %w; the copy made for this start, %s, was removed; %s",
		cause, copied, unchangedGoBack)
}

// WO-425@v4: everything that changes the database, committed together or not at all.
func applyUpgrade(
	ctx context.Context, tx *sql.Tx, needed, authDisabled bool, now time.Time, report *UpgradeReport, log io.Writer,
) error {
	if err := migrate(ctx, tx); err != nil {
		return err
	}
	if err := upgradeFault("schema"); err != nil {
		return err
	}
	if needed {
		if err := reset(ctx, tx, now, report); err != nil {
			return err
		}
		// before the commit: the addressees nobody can reach are named this once
		if _, err := io.WriteString(log, report.String()); err != nil {
			return fmt.Errorf("cannot report what the upgrade resets: %w", err)
		}
	}

	mode := authModeOn
	if authDisabled {
		mode = authModeOff
	}
	for key, value := range map[string]string{stateIdentityRule: "1", stateAuthMode: mode} {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO store_state (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			key, value); err != nil {
			return fmt.Errorf("record store state: %w", err)
		}
	}
	if err := upgradeFault("record"); err != nil {
		return err
	}
	if err := commitUpgrade(tx); err != nil {
		return fmt.Errorf("%w: %w", errCommit, err)
	}
	return nil
}

// WO-425@v4: needed for a database that holds anything and was never reset, or ran open and is now served closed.
func resetNeeded(ctx context.Context, q querier, authDisabled bool) (bool, error) {
	exists := func(query string, args ...any) (bool, error) {
		var found bool
		if err := q.QueryRowContext(ctx, "SELECT EXISTS("+query+")", args...).Scan(&found); err != nil {
			return false, fmt.Errorf("read store state: %w", err)
		}
		return found, nil
	}
	table := func(name string) (bool, error) {
		return exists(`SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?`, name)
	}

	holds := false
	for _, name := range []string{
		"thread_events", "worker_leases", "agent_sessions", "agent_messages", "worker_capabilities",
	} {
		present, err := table(name)
		if err != nil {
			return false, err
		}
		if !present {
			continue
		}
		rows, err := exists("SELECT 1 FROM " + name)
		if err != nil {
			return false, err
		}
		holds = holds || rows
	}
	if !holds {
		return false, nil
	}

	recorded, err := table("store_state")
	if err != nil || !recorded {
		return !recorded, err
	}
	done, err := exists(`SELECT 1 FROM store_state WHERE key = ?`, stateIdentityRule)
	if err != nil || !done {
		return !done, err
	}
	open, err := exists(`SELECT 1 FROM store_state WHERE key = ? AND value = ?`, stateAuthMode, authModeOff)
	return open && !authDisabled, err
}

// WO-425@v4: SQLite's own copy, which includes what is still in the write-ahead log. An existing copy is never
// overwritten: the file is created here and only then filled.
// WO-437: always readable by its owner alone: a new file takes its directory's group, which the original's
// permissions say nothing about.
func copyDatabase(ctx context.Context, db *sql.DB, path string) (string, error) {
	var target string
	for n := 1; ; n++ {
		target = path + copySuffix
		if n > 1 {
			target = fmt.Sprintf("%s.%d", target, n)
		}
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, copyMode)
		if errors.Is(err, fs.ErrExist) && n < maxCopies {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("create %s: %w", target, err)
		}
		// past the umask
		err = errors.Join(file.Chmod(copyMode), file.Close())
		if err != nil {
			_ = os.Remove(target)
			return "", fmt.Errorf("create %s: %w", target, err)
		}
		break
	}

	err := upgradeFault("copy")
	if err == nil {
		_, err = db.ExecContext(ctx, `VACUUM INTO ?`, target)
	}
	if err == nil {
		err = syncFile(target)
	}
	if err == nil {
		err = syncDir(filepath.Dir(target))
	}
	if err != nil {
		// only the file made above, which holds part of a copy at most
		_ = os.Remove(target)
		return "", fmt.Errorf("write %s: %w", target, err)
	}
	return target, nil
}

// WO-425@v4: the copy is on disk before anything changes.
func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(file.Sync(), file.Close())
}

// WO-425@v4: the copy's name is on disk too. Windows cannot sync a directory, and some filesystems refuse to.
func syncDir(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	err = dir.Sync()
	if errors.Is(err, syscall.EINVAL) {
		err = nil
	}
	return errors.Join(err, dir.Close())
}

// WO-425@v4: takes away what was granted before the rule.
func reset(ctx context.Context, tx *sql.Tx, now time.Time, report *UpgradeReport) error {
	steps := []struct {
		name string
		run  func() error
	}{
		// before the queued messages are expired, so that their addressees are still named
		{"names", func() (err error) {
			report.OutOfForm, err = outOfFormAddressees(ctx, tx)
			return err
		}},
		{"leases", func() (err error) {
			report.Leases, err = expireAllLeasesTx(ctx, tx, now)
			return err
		}},
		{"sessions", func() (err error) {
			report.Sessions, err = changed(ctx, tx,
				`UPDATE agent_sessions SET session_status = ? WHERE session_status <> ?`,
				string(model.AgentSessionReplaced), string(model.AgentSessionReplaced))
			return err
		}},
		{"approvals", func() (err error) {
			report.Approvals, err = changed(ctx, tx, `
				UPDATE worker_capabilities
				SET trust_level = CASE WHEN trust_level <> ? THEN trust_level WHEN success_count >= ? THEN ? ELSE ? END,
					approved_by = '', approved_at = ''
				WHERE trust_level = ? OR approved_by <> ''`,
				string(model.CapabilityTrustTrusted), capabilityValidationSuccessThreshold,
				string(model.CapabilityTrustValidated), string(model.CapabilityTrustObserved),
				string(model.CapabilityTrustTrusted))
			return err
		}},
		{"messages", func() (err error) {
			report.Messages, err = expireAllQueuedMessagesTx(ctx, tx, now)
			return err
		}},
		{"questions", func() (err error) {
			report.Clarifications, err = closeOpenClarificationsTx(ctx, tx, now)
			return err
		}},
	}
	for _, step := range steps {
		if err := step.run(); err != nil {
			return fmt.Errorf("reset %s: %w", step.name, err)
		}
		if err := upgradeFault(step.name); err != nil {
			return err
		}
	}
	return nil
}

// WO-425@v4: counts what one reset statement changed, for the report.
func changed(ctx context.Context, tx *sql.Tx, statement string, args ...any) (int, error) {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	return int(count), err
}

// WO-425@v4: collects one text column.
func column(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// WO-425@v4: every active lease ends, whatever its deadline, with the receipt an expiry always leaves.
func expireAllLeasesTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	ids, err := column(ctx, tx, `SELECT lease_id FROM worker_leases WHERE status = ?`, string(LeaseStatusActive))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		lease, err := loadLeaseTx(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if err := expireLeaseTx(ctx, tx, lease, now); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// WO-425@v4: every queued message is expired, with the event a sender reads.
func expireAllQueuedMessagesTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	ids, err := column(ctx, tx, `SELECT message_id FROM agent_messages WHERE state = ?`,
		string(model.DeliveryReceiptQueued))
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := expireAgentMessageTx(ctx, tx, id, upgradeReason, now); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// WO-425@v4: every unanswered question is closed by an event of its own. Every lease has just expired, so none
// of them has a holder to receive an answer.
func closeOpenClarificationsTx(ctx context.Context, tx *sql.Tx, now time.Time) (int, error) {
	open, err := openClarificationsTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	for _, question := range open {
		payload, err := json.Marshal(ClarificationClosedEvent{MessageID: question.messageID, Reason: upgradeReason,
			ClosedAt: now})
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
			question.threadID, eventKindClarificationClosed, formatTime(now), payload); err != nil {
			return 0, err
		}
	}
	return len(open), nil
}

type openClarification struct{ threadID, messageID string }

// WO-425@v4: the questions nothing answers. reply_to is trimmed as the pending check trims it: an earlier
// version stored an answer whose reply_to had spaces around it, and that question is answered.
func openClarificationsTx(ctx context.Context, tx *sql.Tx) ([]openClarification, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT thread_id, payload_json FROM thread_events
		WHERE event_kind = ? AND json_extract(CAST(payload_json AS TEXT), '$.type') IN (?, ?)
		ORDER BY sequence`,
		eventKindEnvelopeAppended,
		string(model.MessageTypeClarifyRequest), string(model.MessageTypeClarifyResponse))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var asked []openClarification
	answered := map[openClarification]bool{}
	for rows.Next() {
		var threadID string
		var payload []byte
		if err := rows.Scan(&threadID, &payload); err != nil {
			return nil, err
		}
		var envelope model.Envelope
		if err := json.Unmarshal(payload, &envelope); err != nil {
			return nil, fmt.Errorf("thread %q holds an unreadable clarification: %w", threadID, err)
		}
		if envelope.Type == model.MessageTypeClarifyRequest {
			asked = append(asked, openClarification{threadID, envelope.MessageID})
		} else {
			answered[openClarification{threadID, strings.TrimSpace(envelope.ReplyTo)}] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// only a database that was never upgraded, or ran open since, can hold closures already
	closed, err := column(ctx, tx,
		`SELECT json_extract(CAST(payload_json AS TEXT), '$.message_id') FROM thread_events WHERE event_kind = ?`,
		eventKindClarificationClosed)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(asked, func(question openClarification) bool {
		return answered[question] || slices.Contains(closed, question.messageID)
	}), nil
}
