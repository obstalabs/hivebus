package embed_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/obstalabs/hivebus/embed"
)

// oldBus is a directory holding a database written by the released v0.3.5 binary.
type oldBus struct {
	t    *testing.T
	root string
	db   *sql.DB
}

// WO-425@v4: loads the v0.3.5 database; its leases and messages are pushed far ahead so that they stay live
func newOldBus(t *testing.T) *oldBus {
	t.Helper()
	root := shortSocketRoot(t)
	script, err := os.ReadFile("../internal/store/testdata/v035.sql")
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	path := filepath.Join(root, "hivebus.db")
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	bus := &oldBus{t: t, root: root, db: db}
	bus.execute(string(script))
	bus.execute(`UPDATE worker_leases SET leased_until = '2099-01-01T00:00:00Z' WHERE status = 'active'`)
	bus.execute(`UPDATE agent_messages SET expires_at = '2099-01-01T00:00:00Z' WHERE state = 'queued'`)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return bus
}

// WO-425@v4: writes a row the way the old version left it.
func (bus *oldBus) execute(statement string, args ...any) {
	bus.t.Helper()
	if _, err := bus.db.ExecContext(context.Background(), statement, args...); err != nil {
		bus.t.Fatalf("Exec() error = %v", err)
	}
}

// WO-425@v4: reads rows back as text.
func queryText(t *testing.T, db *sql.DB, query string) string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("Query(%s) error = %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("Scan() error = %v", err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("Next() error = %v", err)
	}
	return strings.Join(values, ",")
}

// everything the upgrade may change, as text
// WO-425@v4: lets a test show that a refused start changed nothing.
func (bus *oldBus) state() string {
	bus.t.Helper()
	var all []string
	for _, query := range []string{
		`SELECT lease_id || ' ' || status || ' ' || leased_until FROM worker_leases ORDER BY 1`,
		`SELECT session_id || ' ' || session_status FROM agent_sessions ORDER BY 1`,
		`SELECT worker_id || ' ' || trust_level || ' ' || approved_by FROM worker_capabilities ORDER BY 1`,
		`SELECT message_id || ' ' || state FROM agent_messages ORDER BY 1`,
		`SELECT sequence || ' ' || event_kind FROM thread_events ORDER BY sequence`,
	} {
		all = append(all, queryText(bus.t, bus.db, query))
	}
	return strings.Join(all, "\n")
}

// serves the database once over a fresh socket and runs use while it is up
// WO-425@v4: starts an embedded server on the old database.
func (bus *oldBus) serve(cfg embed.LocalConfig, use func(do func(method, path, bearer, body string) int)) {
	bus.t.Helper()
	sock := filepath.Join(bus.root, "hb.sock")
	_ = os.Remove(sock)
	srv, err := embed.ServeLocal(context.Background(), unixListener(bus.t, sock), cfg)
	if err != nil {
		bus.t.Fatalf("ServeLocal: %v", err)
	}
	defer func() {
		if err := srv.Shutdown(context.Background()); err != nil {
			bus.t.Errorf("Shutdown: %v", err)
		}
	}()
	if use == nil {
		return
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}}
	use(func(method, path, bearer, body string) int {
		req, err := http.NewRequestWithContext(context.Background(), method, "http://unix"+path, strings.NewReader(body))
		if err != nil {
			bus.t.Fatalf("NewRequest() error = %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req)
		if err != nil {
			bus.t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		reply, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			bus.t.Logf("%s %s = %d %s", method, path, resp.StatusCode, reply)
		}
		return resp.StatusCode
	})
}

// WO-425@v4: the config for a start with auth disabled.
func (bus *oldBus) authOff() embed.LocalConfig { return newConfig(bus.t, bus.root) }

// each name is a worker ID and its own token
// WO-425@v4: the config for a start with worker tokens.
func (bus *oldBus) authOn(workers ...string) embed.LocalConfig {
	bus.t.Helper()
	entries := []map[string]string{}
	for _, id := range workers {
		hash := sha256.Sum256([]byte(id))
		entries = append(entries, map[string]string{"id": id, "role": "worker", "key_hash": hex.EncodeToString(hash[:])})
	}
	data, err := json.Marshal(entries)
	if err != nil {
		bus.t.Fatalf("Marshal() error = %v", err)
	}
	tokens := filepath.Join(bus.root, "tokens.json")
	if err := os.WriteFile(tokens, data, 0o600); err != nil {
		bus.t.Fatalf("WriteFile() error = %v", err)
	}
	cfg := newConfig(bus.t, bus.root)
	cfg.AuthDisabled = false
	cfg.TokensFile = tokens
	return cfg
}

// WO-425@v4: finds the database copies an upgrade wrote.
func (bus *oldBus) copies() []string {
	bus.t.Helper()
	found, err := filepath.Glob(filepath.Join(bus.root, "hivebus.db.before-*"))
	if err != nil {
		bus.t.Fatalf("Glob() error = %v", err)
	}
	return found
}

// WO-425@v4: nothing written before the upgrade carries authority after it, and a copy holds it as it was
func TestUpgradeTakesOldAuthorityAway(t *testing.T) {
	bus := newOldBus(t)
	before := bus.state()
	bus.serve(bus.authOn(), nil)

	for name, check := range map[string]struct{ query, want string }{
		"active leases":       {`SELECT COUNT(*) FROM worker_leases WHERE status = 'active'`, "0"},
		"expired leases":      {`SELECT COUNT(*) FROM worker_leases WHERE status = 'expired'`, "3"},
		"completed leases":    {`SELECT COUNT(*) FROM worker_leases WHERE status = 'completed'`, "3"},
		"live sessions":       {`SELECT COUNT(*) FROM agent_sessions WHERE session_status <> 'replaced'`, "0"},
		"sessions kept":       {`SELECT COUNT(*) FROM agent_sessions`, "5"},
		"approval":            {`SELECT trust_level || '/' || approved_by FROM worker_capabilities`, "validated/"},
		"queued":              {`SELECT COUNT(*) FROM agent_messages WHERE state = 'queued'`, "0"},
		"delivered":           {`SELECT state FROM agent_messages WHERE message_id = 'am_delivered'`, "delivered"},
		"expiry is receipted": {`SELECT COUNT(*) FROM agent_message_events WHERE state = 'expired'`, "2"},
		"closed questions":    {`SELECT COUNT(*) FROM thread_events WHERE event_kind = 'clarification.closed'`, "1"},
	} {
		if got := queryText(t, bus.db, check.query); got != check.want {
			t.Errorf("%s = %s, want %s", name, got, check.want)
		}
	}

	copies := bus.copies()
	if len(copies) != 1 {
		t.Fatalf("copies = %v, want one", copies)
	}
	info, err := os.Stat(copies[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("copy mode = %v, %v, want 0600", info.Mode(), err)
	}
	kept, err := sql.Open("sqlite", copies[0])
	if err != nil {
		t.Fatalf("Open(copy) error = %v", err)
	}
	defer func() { _ = kept.Close() }()
	original := (&oldBus{t: t, db: kept}).state()
	if original != before {
		t.Errorf("the copy differs from the database before the upgrade:\n%s\nwant\n%s", original, before)
	}

	// a second start changes nothing and writes no second copy
	after := bus.state()
	bus.serve(bus.authOn(), nil)
	if got := bus.state(); got != after {
		t.Errorf("a second start changed the database:\n%s\nwant\n%s", got, after)
	}
	if got := bus.copies(); len(got) != 1 {
		t.Errorf("copies after a second start = %v", got)
	}
}

// WO-425@v4: a task whose question was pending can be claimed again, and no old session returns by heartbeat
func TestUpgradeFreesTasksAndSessions(t *testing.T) {
	bus := newOldBus(t)
	cfg := bus.authOn("worker-asking", "p-online")
	thread := queryText(t, bus.db, `SELECT thread_id FROM worker_leases WHERE worker_id = 'worker-asking'`)
	task := queryText(t, bus.db, `SELECT task_message_id FROM worker_leases WHERE worker_id = 'worker-asking'`)

	bus.serve(cfg, func(do func(method, path, bearer, body string) int) {
		accepted := fmt.Sprintf(`{"worker_id":"worker-asking","task_message_id":%q,"accepted_envelope":`+
			`{"message_id":"msg_again","thread_id":%q,"from":"worker-asking","to":["operator"],`+
			`"type":"task.accepted","reply_to":%q,"payload":{"status":"accepted"},`+
			`"sent_at":"2026-01-01T00:00:00Z","idempotency_key":"again","trace":{"correlation_id":"again"},`+
			`"security":{"scheme":"none","nonce":"n","signed":false}}}`, task, thread, task)
		if code := do(http.MethodPost, "/v0/workers/claim", "worker-asking", accepted); code != http.StatusAccepted {
			t.Errorf("claim of the task that had a question = %d", code)
		}
		lease := queryText(t, bus.db,
			`SELECT lease_id FROM worker_leases WHERE worker_id = 'worker-asking' AND status = 'active'`)
		final := fmt.Sprintf(`{"worker_id":"worker-asking","result_envelope":`+
			`{"message_id":"msg_done","thread_id":%q,"from":"worker-asking","to":["operator"],`+
			`"type":"task.result.final","reply_to":%q,"payload":{"status":"completed","summary":"done"},`+
			`"sent_at":"2026-01-01T00:00:00Z","idempotency_key":"done","trace":{"correlation_id":"done"},`+
			`"security":{"scheme":"none","nonce":"n2","signed":false}}}`, thread, task)
		if code := do(http.MethodPost, "/v0/workers/leases/"+lease+"/complete", "worker-asking", final); code >= 300 {
			t.Errorf("completing the task that had a question = %d", code)
		}
		beat := `{"agent_id":"agent-online","installation_id":"inst","session_id":"ses_online",` +
			`"participant_id":"p-online","delivery_mode":"queued_delivery","session_status":"online",` +
			`"lease_expires_at":"2099-01-01T00:00:00Z"}`
		if code := do(http.MethodPost, "/v0/agents/sessions/heartbeat", "p-online", beat); code < 400 {
			t.Errorf("heartbeat of an old session = %d, want refused", code)
		}
	})
	if got := queryText(t, bus.db,
		`SELECT session_status FROM agent_sessions WHERE session_id = 'ses_online'`); got != "replaced" {
		t.Errorf("old session = %s", got)
	}
}

// WO-425@v4: the new holder may ask its own question, which an unclosed old one would refuse
func TestUpgradeLetsANewQuestionBeAsked(t *testing.T) {
	bus := newOldBus(t)
	thread := queryText(t, bus.db, `SELECT thread_id FROM worker_leases WHERE worker_id = 'worker-asking'`)
	task := queryText(t, bus.db, `SELECT task_message_id FROM worker_leases WHERE worker_id = 'worker-asking'`)
	bus.serve(bus.authOn("worker-asking"), func(do func(method, path, bearer, body string) int) {
		accepted := fmt.Sprintf(`{"worker_id":"worker-asking","task_message_id":%q,"accepted_envelope":`+
			`{"message_id":"msg_again","thread_id":%q,"from":"worker-asking","to":["operator"],`+
			`"type":"task.accepted","reply_to":%q,"payload":{"status":"accepted"},`+
			`"sent_at":"2026-01-01T00:00:00Z","idempotency_key":"again","trace":{"correlation_id":"again"},`+
			`"security":{"scheme":"none","nonce":"n","signed":false}}}`, task, thread, task)
		if code := do(http.MethodPost, "/v0/workers/claim", "worker-asking", accepted); code != http.StatusAccepted {
			t.Fatalf("claim = %d", code)
		}
		lease := queryText(t, bus.db,
			`SELECT lease_id FROM worker_leases WHERE worker_id = 'worker-asking' AND status = 'active'`)
		question := fmt.Sprintf(`{"worker_id":"worker-asking","request_envelope":`+
			`{"message_id":"msg_ask","thread_id":%q,"from":"worker-asking","to":["operator"],`+
			`"type":"clarification.request","reply_to":%q,"deadline":"2099-01-01T00:00:00Z",`+
			`"payload":{"question":"still?","round":1},`+
			`"sent_at":"2026-01-01T00:00:00Z","idempotency_key":"ask","trace":{"correlation_id":"ask"},`+
			`"security":{"scheme":"none","nonce":"n3","signed":false}}}`, thread, task)
		if code := do(http.MethodPost, "/v0/workers/leases/"+lease+"/clarifications/request",
			"worker-asking", question); code >= 300 {
			t.Errorf("a new question after the upgrade = %d", code)
		}
	})
}

type refusingLog struct{}

// WO-425@v4: a log that cannot be written to.
func (refusingLog) Write([]byte) (int, error) { return 0, errors.New("nowhere to write") }

// WO-425@v4: the copy's path is told before anything changes; if it cannot be told, nothing does
func TestUpgradeSaysWhereTheCopyIsFirst(t *testing.T) {
	bus := newOldBus(t)
	before := bus.state()
	cfg := bus.authOn()
	cfg.Log = refusingLog{}
	if srv, err := embed.ServeLocal(context.Background(), unixListener(t, filepath.Join(bus.root, "hb.sock")),
		cfg); err == nil {
		_ = srv.Shutdown(context.Background())
		t.Fatal("ServeLocal started without being able to say where the copy is")
	}
	if got := bus.state(); got != before {
		t.Errorf("the database changed:\n%s", got)
	}

	var said strings.Builder
	cfg.Log = &said
	bus.serve(cfg, nil)
	copies := bus.copies()
	if !strings.Contains(said.String(), copies[len(copies)-1]) || !strings.Contains(said.String(), `"bad name"`) {
		t.Errorf("log = %q, want the copy %v and the unreachable addressee", said.String(), copies)
	}
}

// WO-425@v4: a database that ran with auth disabled is reset again when auth comes on
func TestUpgradeAgainWhenAuthComesOn(t *testing.T) {
	bus := newOldBus(t)
	bus.serve(bus.authOff(), nil)
	first := bus.copies()
	regrant := func() {
		bus.execute(`UPDATE worker_capabilities SET trust_level = 'trusted', approved_by = 'anyone'`)
		bus.execute(`UPDATE agent_sessions SET session_status = 'online' WHERE session_id = 'ses_online'`)
	}
	approved := func() string {
		return queryText(t, bus.db, `SELECT trust_level || '/' || approved_by FROM worker_capabilities`)
	}

	regrant()
	bus.serve(bus.authOff(), nil)
	if got := approved(); got != "trusted/anyone" || len(bus.copies()) != 1 {
		t.Errorf("auth off again = %s, copies %v, want untouched", got, bus.copies())
	}

	bus.serve(bus.authOn(), nil)
	if got := approved(); got != "validated/" {
		t.Errorf("approval after auth came on = %s, want lowered", got)
	}
	if got := queryText(t, bus.db,
		`SELECT session_status FROM agent_sessions WHERE session_id = 'ses_online'`); got != "replaced" {
		t.Errorf("session after auth came on = %s", got)
	}
	if got := bus.copies(); len(first) != 1 || len(got) != 2 {
		t.Errorf("copies = %v after %v, want a second one beside the first", got, first)
	}

	// auth on after auth on changes nothing
	regrant()
	bus.serve(bus.authOn(), nil)
	if got := approved(); got != "trusted/anyone" {
		t.Errorf("a later start with auth on = %s, want untouched", got)
	}
}

// WO-425@v4: a new database has nothing to reset and gets no copy
func TestUpgradeWritesNoCopyForANewDatabase(t *testing.T) {
	bus := &oldBus{t: t, root: shortSocketRoot(t)}
	bus.serve(bus.authOn(), nil)
	bus.serve(bus.authOn(), nil)
	if got := bus.copies(); len(got) != 0 {
		t.Errorf("copies = %v, want none", got)
	}
}
