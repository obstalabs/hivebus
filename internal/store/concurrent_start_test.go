package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-434: long enough for every caller to reach its schema change or write while the lock is held
const callersArriveAfter = 500 * time.Millisecond

// WO-434: holds the database write lock, so that everything arriving meanwhile is waiting to write at once
func holdStoreWriteLock(t *testing.T, path string) func() {
	t.Helper()

	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("Conn() error = %v", err)
	}
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatalf("BEGIN IMMEDIATE error = %v", err)
	}

	release := sync.OnceFunc(func() {
		if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
			t.Errorf("COMMIT error = %v", err)
		}
		_ = conn.Close()
		_ = db.Close()
	})
	t.Cleanup(release)
	return release
}

// WO-434: opens a store that the test closes
func openStoreAt(t *testing.T, path string) *Store {
	t.Helper()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() {
		_ = st.Close()
	})
	return st
}

// WO-434: reports whether the sessions table has the answer key column
func hasAnswerKeyColumn(t *testing.T, st *Store) bool {
	t.Helper()

	var count int
	err := st.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM pragma_table_info('agent_sessions') WHERE name = 'answer_public_key'`).Scan(&count)
	if err != nil {
		t.Fatalf("inspect agent_sessions: %v", err)
	}
	return count == 1
}

// WO-434: a database as an earlier release left it, without the answer key column
func databaseWithoutAnswerKeyColumn(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "hivebus.db")
	st := openStoreAt(t, path)
	if hasAnswerKeyColumn(t, st) {
		if _, err := st.db.ExecContext(context.Background(),
			`ALTER TABLE agent_sessions DROP COLUMN answer_public_key`); err != nil {
			t.Fatalf("drop answer_public_key: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	return path
}

// WO-434: registers agents while the write lock is held, then lets them all write
func registerAtOnce(t *testing.T, st *Store, path string) {
	t.Helper()

	const agents = 8
	now := time.Now().UTC()
	release := holdStoreWriteLock(t, path)
	errs := make(chan error, agents)
	for i := range agents {
		go func() {
			_, err := st.RegisterAgentSession(context.Background(),
				sampleAgentSessionPayload(fmt.Sprintf("sess_%d", i), fmt.Sprintf("agent_%d", i), now.Add(time.Minute)),
				model.MessageTypeAgentSessionRegistered, now)
			errs <- err
		}()
	}
	time.Sleep(callersArriveAfter)
	release()

	for range agents {
		if err := <-errs; err != nil {
			t.Errorf("RegisterAgentSession() error = %v", err)
		}
	}
}

// WO-434: agents that register at the same moment against a new database are all accepted
func TestRegisterAtOnceOnNewDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hivebus.db")
	registerAtOnce(t, openStoreAt(t, path), path)
}

// WO-434: the same on a database from before the answer key column
func TestRegisterAtOnceOnDatabaseFromBeforeTheColumn(t *testing.T) {
	path := databaseWithoutAnswerKeyColumn(t)
	registerAtOnce(t, openStoreAt(t, path), path)
}

// WO-434: two servers starting together on an old database both come up, with the column added
func TestOpenAtOnceOnDatabaseFromBeforeTheColumn(t *testing.T) {
	path := databaseWithoutAnswerKeyColumn(t)

	release := holdStoreWriteLock(t, path)
	type opened struct {
		st  *Store
		err error
	}
	results := make(chan opened, 2)
	for range 2 {
		go func() {
			st, err := Open(path)
			results <- opened{st: st, err: err}
		}()
	}
	time.Sleep(callersArriveAfter)
	release()

	for range 2 {
		result := <-results
		if result.err != nil {
			t.Errorf("Open() error = %v", result.err)
			continue
		}
		if !hasAnswerKeyColumn(t, result.st) {
			t.Error("answer_public_key is missing after Open()")
		}
		_ = result.st.Close()
	}
}
