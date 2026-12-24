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
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// loadOldDatabase writes the v0.3.5 fixture to a new file and returns its path.
// WO-425@v4: tests upgrade a real old database, not a hand-built one.
func loadOldDatabase(t *testing.T) string {
	t.Helper()
	script, err := os.ReadFile("testdata/v035.sql")
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	path := filepath.Join(t.TempDir(), "hivebus.db")
	db := openRaw(t, path)
	if _, err := db.ExecContext(context.Background(), string(script)); err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	return path
}

// WO-425@v4: opens the file without the store, so nothing upgrades it.
func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open(sqliteDriver, path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// dump renders the schema and every row, so that two states can be compared whole.
// WO-425@v4: the whole database as text.
func dump(t *testing.T, path string) string {
	t.Helper()
	db := openRaw(t, path)
	defer func() { _ = db.Close() }()
	read := func(query string) [][]any {
		rows, err := db.QueryContext(context.Background(), query)
		if err != nil {
			t.Fatalf("Query(%s) error = %v", query, err)
		}
		defer func() { _ = rows.Close() }()
		names, err := rows.Columns()
		if err != nil {
			t.Fatalf("Columns() error = %v", err)
		}
		var all [][]any
		for rows.Next() {
			values := make([]any, len(names))
			pointers := make([]any, len(names))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatalf("Scan() error = %v", err)
			}
			all = append(all, values)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("Next() error = %v", err)
		}
		return all
	}

	var out strings.Builder
	for _, object := range read(`SELECT type, name, sql FROM sqlite_master ORDER BY name`) {
		fmt.Fprintln(&out, object...)
		if object[0] == "table" {
			for _, row := range read(fmt.Sprintf("SELECT * FROM %s ORDER BY rowid", object[1])) {
				fmt.Fprintln(&out, row...)
			}
		}
	}
	return out.String()
}

// WO-425@v4: finds the copies beside a database.
func copiesOf(t *testing.T, path string) []string {
	t.Helper()
	found, err := filepath.Glob(path + copySuffix + "*")
	if err != nil {
		t.Fatalf("Glob() error = %v", err)
	}
	return found
}

// WO-425@v4: a failure after any step leaves the database as it was, and the next start does the upgrade
func TestUpgradeFailureAtEachStepChangesNothing(t *testing.T) {
	failed := errors.New("the disk is full")
	for _, step := range []string{
		"copy", "schema", "names", "leases", "sessions", "approvals", "messages", "questions", "record",
	} {
		t.Run(step, func(t *testing.T) {
			path := loadOldDatabase(t)
			before := dump(t, path)
			reached := false
			upgradeFault = func(at string) error {
				if at != step {
					return nil
				}
				reached = true
				return failed
			}
			t.Cleanup(func() { upgradeFault = func(string) error { return nil } })

			st, _, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
			if !reached || !errors.Is(err, failed) || st != nil {
				t.Fatalf("OpenForServing() = %v, %v (step reached: %v)", st, err, reached)
			}
			if !strings.Contains(err.Error(), "changed nothing") {
				t.Errorf("error does not say the database is unchanged: %v", err)
			}
			if !strings.Contains(err.Error(), "previous version") {
				t.Errorf("error does not say how to go back: %v", err)
			}
			if got := dump(t, path); got != before {
				t.Errorf("the database changed:\n%s", got)
			}
			if copies := copiesOf(t, path); len(copies) != 0 {
				t.Errorf("a failed start left %v", copies)
			}

			upgradeFault = func(string) error { return nil }
			st, report, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
			if err != nil {
				t.Fatalf("second OpenForServing() error = %v", err)
			}
			defer func() { _ = st.Close() }()
			if report.Copy == "" || report.Sessions != 4 {
				t.Errorf("second start report = %+v", report)
			}
		})
	}
}

// WO-425@v4: a server that is restarted into the same failure must not fill the disk with copies
func TestUpgradeFailuresLeaveNoCopies(t *testing.T) {
	path := loadOldDatabase(t)
	older := path + copySuffix
	if err := os.WriteFile(older, []byte("from an earlier start"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	failed := errors.New("the disk is full")
	upgradeFault = func(at string) error {
		if at == "messages" {
			return failed
		}
		return nil
	}
	t.Cleanup(func() { upgradeFault = func(string) error { return nil } })

	for range 3 {
		_, _, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
		if !errors.Is(err, failed) || !strings.Contains(err.Error(), "removed") {
			t.Fatalf("OpenForServing() error = %v", err)
		}
	}
	if got := copiesOf(t, path); len(got) != 1 || got[0] != older {
		t.Errorf("copies after three failed starts = %v, want only the older one", got)
	}
	if kept, err := os.ReadFile(older); err != nil || string(kept) != "from an earlier start" {
		t.Errorf("older copy = %q, %v", kept, err)
	}
}

// WO-425@v4: a commit that reports a failure may still have happened, so its copy stays
func TestUpgradeKeepsTheCopyWhenTheCommitFails(t *testing.T) {
	path := loadOldDatabase(t)
	older := path + copySuffix
	if err := os.WriteFile(older, []byte("from an earlier start"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	failed := errors.New("input/output error")
	real := commitUpgrade
	commitUpgrade = func(*sql.Tx) error { return failed }
	t.Cleanup(func() { commitUpgrade = real })

	_, _, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	kept := older + ".2"
	if !errors.Is(err, failed) || !strings.Contains(err.Error(), kept) ||
		strings.Contains(err.Error(), "changed nothing") {
		t.Fatalf("OpenForServing() error = %v, want it to name %s and not claim the database is unchanged", err, kept)
	}
	if !strings.Contains(err.Error(), "previous version with --db "+kept) {
		t.Errorf("error does not say how to go back: %v", err)
	}
	if got := copiesOf(t, path); len(got) != 2 {
		t.Errorf("copies = %v, want the older one and this start's", got)
	}
}

// WO-425@v4: the copy includes what is still in the write-ahead log, and never replaces a file that is there
func TestUpgradeCopy(t *testing.T) {
	path := loadOldDatabase(t)
	writer := openRaw(t, path)
	writer.SetMaxOpenConns(1)
	for _, statement := range []string{
		`PRAGMA wal_autocheckpoint = 0`,
		`UPDATE agent_sessions SET host_alias = 'only-in-the-log' WHERE session_id = 'ses_online'`,
	} {
		if _, err := writer.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("Exec(%s) error = %v", statement, err)
		}
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatalf("no write-ahead log to test with: %v", err)
	}
	if err := os.WriteFile(path+copySuffix, []byte("someone's file"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	st, report, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err != nil {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	defer func() { _ = st.Close() }()

	if report.Copy != path+copySuffix+".2" {
		t.Errorf("copy = %s, want a second name", report.Copy)
	}
	if kept, err := os.ReadFile(path + copySuffix); err != nil || string(kept) != "someone's file" {
		t.Errorf("the file that was there = %q, %v", kept, err)
	}
	var alias string
	if err := openRaw(t, report.Copy).QueryRowContext(context.Background(),
		`SELECT host_alias FROM agent_sessions WHERE session_id = 'ses_online'`).Scan(&alias); err != nil ||
		alias != "only-in-the-log" {
		t.Errorf("copy holds %q, %v", alias, err)
	}
}

// WO-425@v4: nothing can be written between the copy and the reset, so the copy misses nothing
func TestUpgradeCopiesUnderTheWriteLock(t *testing.T) {
	path := loadOldDatabase(t)
	writer := openRaw(t, path)
	writer.SetMaxOpenConns(1)
	if _, err := writer.ExecContext(context.Background(), `PRAGMA busy_timeout = 0`); err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
	var written error
	tried := false
	upgradeFault = func(at string) error {
		if at == "copy" {
			tried = true
			_, written = writer.ExecContext(context.Background(), `UPDATE agent_sessions SET host_alias = 'late'`)
		}
		return nil
	}
	t.Cleanup(func() { upgradeFault = func(string) error { return nil } })

	st, _, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err != nil {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	defer func() { _ = st.Close() }()
	if !tried || written == nil {
		t.Errorf("a write while the copy was taken succeeded (tried: %v)", tried)
	}
}

// WO-425@v4: an answer is matched as the pending check matches it, spaces around reply_to and all
func TestUpgradeLeavesAnAnsweredQuestionAlone(t *testing.T) {
	path := loadOldDatabase(t)
	db := openRaw(t, path)
	var thread string
	var payload []byte
	if err := db.QueryRowContext(context.Background(), `SELECT thread_id, payload_json FROM thread_events
		WHERE json_extract(CAST(payload_json AS TEXT), '$.type') = 'clarification.request'`).
		Scan(&thread, &payload); err != nil {
		t.Fatalf("find the question: %v", err)
	}
	var question model.Envelope
	if err := json.Unmarshal(payload, &question); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	answer := question
	answer.MessageID, answer.IdempotencyKey = "msg_answer", "answer"
	answer.From, answer.To = "operator", []string{question.From}
	answer.Type, answer.Deadline = model.MessageTypeClarifyResponse, nil
	answer.ReplyTo = "  " + question.MessageID + "\n"
	answer.Payload = json.RawMessage(`{"answer":"that one","round":1,"authorization":{` +
		`"sender_participant_id":"operator","participant_membership":"thread_participant",` +
		`"requested_scope":"task","request_class":"clarification_response","approval_state":"approved"}}`)
	stored, err := json.Marshal(answer)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO thread_events
		(thread_id, event_kind, message_id, event_at, payload_json) VALUES (?, ?, ?, ?, ?)`,
		thread, eventKindEnvelopeAppended, answer.MessageID, "2026-01-01T00:00:00Z", stored); err != nil {
		t.Fatalf("insert the answer: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	st, report, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err != nil {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	defer func() { _ = st.Close() }()
	if report.Clarifications != 0 {
		t.Errorf("closed %d answered questions", report.Clarifications)
	}
	snapshot, err := st.LoadThread(context.Background(), thread)
	if err != nil {
		t.Fatalf("LoadThread() error = %v", err)
	}
	if pending, err := snapshot.Thread.PendingClarification(snapshot.pendingCheckEnvelopes(), time.Now()); err != nil ||
		pending != nil {
		t.Errorf("pending check = %v, %v, want none and no error", pending, err)
	}
}

// onceLog takes the first write and refuses the rest.
type onceLog struct{ writes int }

// WO-425@v4: a log that fails after the first write.
func (l *onceLog) Write(p []byte) (int, error) {
	l.writes++
	if l.writes > 1 {
		return 0, fs.ErrPermission
	}
	return len(p), nil
}

// WO-425@v4: the addressees are told once, so a reset that cannot tell them does not happen
func TestUpgradeThatCannotReportChangesNothing(t *testing.T) {
	path := loadOldDatabase(t)
	before := dump(t, path)
	st, _, err := OpenForServing(context.Background(), path, false, time.Now(), &onceLog{})
	if st != nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("OpenForServing() = %v, %v", st, err)
	}
	if got := dump(t, path); got != before {
		t.Errorf("the database changed:\n%s", got)
	}
}

// WO-425@v4: the report names the copy, what was reset, and the addressees nobody can reach any more
func TestUpgradeReport(t *testing.T) {
	path := loadOldDatabase(t)
	st, report, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err != nil {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	defer func() { _ = st.Close() }()

	text := report.String()
	for _, want := range []string{
		report.Copy, "expired leases: 2", "register again: 4", "approvals to give again: 1",
		"queued messages: 2", "open questions: 1", `"bad name"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("report lacks %q:\n%s", want, text)
		}
	}
	if (UpgradeReport{}).String() != "" {
		t.Errorf("an empty report has text")
	}
}

// WO-425@v4: without a copy nothing is changed, and the error says so
func TestUpgradeWithoutRoomForACopy(t *testing.T) {
	path := loadOldDatabase(t)
	before := dump(t, path)
	upgradeFault = func(at string) error {
		if at == "copy" {
			return fs.ErrPermission
		}
		return nil
	}
	t.Cleanup(func() { upgradeFault = func(string) error { return nil } })

	_, _, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "changed nothing") || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	if got := dump(t, path); got != before {
		t.Errorf("the database changed:\n%s", got)
	}
}

// WO-425@v4: servers open the store through the upgrade only; a second caller of Open would skip it
func TestOnlyOpenForServingOpensAServingStore(t *testing.T) {
	direct := regexp.MustCompile(`store\.Open\(`)
	for _, root := range []string{"../../cmd", "../../embed", "../../internal", "../../conformance"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if direct.Match(source) {
				t.Errorf("%s calls store.Open; a server must call store.OpenForServing", path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDir(%s) error = %v", root, err)
		}
	}
}

// WO-437: a failure before the database is even opened says how to go back too
func TestUpgradeSaysHowToGoBackFromTheStart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := OpenForServing(context.Background(), filepath.Join(file, "bus.db"), false, time.Now(), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "previous version") {
		t.Errorf("OpenForServing() = %v, want it to say how to go back", err)
	}
}

// WO-437: the copy holds everything the database held, so it is private whatever the original is
func TestUpgradeCopyIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits")
	}
	path := loadOldDatabase(t)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	st, report, err := OpenForServing(context.Background(), path, false, time.Now(), io.Discard)
	if err != nil {
		t.Fatalf("OpenForServing() error = %v", err)
	}
	defer func() { _ = st.Close() }()
	info, err := os.Stat(report.Copy)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("copy = %v, %v, want mode 0600", info, err)
	}
}
