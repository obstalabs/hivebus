package store

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-464@v2: a record that does not decode, does not validate, has no stored ID or is stored under another ID is passed
// over and gets one line naming it, with nothing from its content
func TestAPollPassesOverWhatItCannotOffer(t *testing.T) {
	st := openTestStore(t)
	notices := captureNotices(st)
	insertMessage(t, st, "thr_junk", "msg_text", "not json secret-looking")
	insertMessage(t, st, "thr_junk", "msg_junk", `{"type":"task.request","message_id":"msg_junk"}`)
	mustExec(t, st, `INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json)
		VALUES ('thr_junk', ?, '2026-04-15T08:00:00Z', CAST('not json, and no stored ID' AS BLOB))`,
		eventKindEnvelopeAppended)
	moved := seedTask(t, st, "thr_moved", "msg_moved", "worker.smokevm")
	mustExec(t, st, `UPDATE thread_events SET message_id = 'msg_elsewhere' WHERE message_id = ?`, moved.MessageID)
	blob := seedTask(t, st, "thr_blob", "msg_blob", "worker.smokevm")
	mustExec(t, st, `UPDATE thread_events SET message_id = CAST(message_id AS BLOB) WHERE message_id = ?`, blob.MessageID)
	seedTask(t, st, "thr_good", "msg_good", "worker.smokevm")

	requireOffer(t, st, "worker.smokevm", "msg_good")
	requireOffer(t, st, "worker.smokevm", "msg_good")

	want := []string{
		`hivebus: record 1 cannot be offered; poll passes over it`,
		`hivebus: record 2 cannot be offered; poll passes over it`,
		`hivebus: record 3 cannot be offered; poll passes over it`,
		`hivebus: record 5 cannot be offered; poll passes over it`,
		`hivebus: record 7 cannot be offered; poll passes over it`,
	}
	if got := notices(); !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

// WO-464@v2: a line holds the record number and a fixed reason: nothing a sender chose, however long
func TestAPassedOverLineHoldsNothingASenderChose(t *testing.T) {
	st := openTestStore(t)
	notices := captureNotices(st)
	long := "thr_" + strings.Repeat("sender-chose-this ", 4096)
	insertMessage(t, st, long, "msg_junk", "not json")
	seedTask(t, st, "thr_good", "msg_good", "worker.smokevm")

	requireOffer(t, st, "worker.smokevm", "msg_good")

	lines := notices()
	if len(lines) != 1 || len(lines[0]) > 100 || strings.Contains(lines[0], "sender-chose-this") {
		t.Fatalf("lines = %.200q (%d bytes), want one short line with no thread ID", lines, len(strings.Join(lines, "")))
	}
}

// WO-464@v2: a task whose ID has white space at either edge cannot be accepted, so a poll passes it over and says why
func TestATaskWithAPaddedIDIsPassedOver(t *testing.T) {
	st := openTestStore(t)
	notices := captureNotices(st)
	seedTask(t, st, "thr_left", " msg_left", "worker.smokevm")
	seedTask(t, st, "thr_right", "msg_right\t", "worker.smokevm")
	seedTask(t, st, "thr_good", "msg_good", "worker.smokevm")

	requireOffer(t, st, "worker.smokevm", "msg_good")
	requireOffer(t, st, "worker.smokevm", "msg_good")

	const why = "holds a message ID with white space at its edge, which no acceptance can name; poll passes over it"
	want := []string{
		`hivebus: record 2 ` + why,
		`hivebus: record 4 ` + why,
	}
	if got := notices(); !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}

// WO-464@v2: one line per record up to the limit, then one line saying there are more, and none of them twice
func TestPassedOverLinesStopAtTheLimit(t *testing.T) {
	st := openTestStore(t)
	st.reported.limit = 3
	notices := captureNotices(st)
	for i := range 5 {
		insertMessage(t, st, "thr_junk", fmt.Sprintf("msg_junk_%d", i), "not json")
	}
	seedTask(t, st, "thr_good", "msg_good", "worker.smokevm")

	requireOffer(t, st, "worker.smokevm", "msg_good")
	requireOffer(t, st, "worker.smokevm", "msg_good")

	got := notices()
	if len(got) != 4 || !strings.Contains(got[2], "record 3 ") || !strings.Contains(got[3], "more than 3 records") {
		t.Fatalf("lines = %q, want three records and one line saying there are more", got)
	}
}

// WO-464@v2: one poll keeps one record more than the limit and no more, however many it passes over
func TestAPollKeepsAtMostOneRecordOverTheLimit(t *testing.T) {
	passed := passedRecords{limit: 3}
	for sequence := range int64(10_000) {
		passed.add(sequence+1, cannotBeOffered)
	}
	if len(passed.records) != 4 || passed.records[3].sequence != 4 {
		t.Fatalf("kept %d records, want the first four", len(passed.records))
	}
}

// WO-464@v2: what a poll keeps for a record has a fixed size: no field can hold anything that was stored
func TestWhatAPollKeepsHasAFixedSize(t *testing.T) {
	record := reflect.TypeFor[passedRecord]()
	for i := range record.NumField() {
		switch record.Field(i).Type.Kind() {
		case reflect.Int64, reflect.Uint8:
		default:
			t.Errorf("passedRecord.%s is a %s; a poll holds up to 1,001 of these under the write lock",
				record.Field(i).Name, record.Field(i).Type)
		}
	}
}

// WO-464@v2: the line saying there are more comes after every record's line, also when polls write at the same time
func TestTheLineSayingThereAreMoreComesLast(t *testing.T) {
	st := openTestStore(t)
	st.reported.limit = 1
	notices := captureNotices(st)
	write := st.logf
	second := make(chan struct{})
	st.logf = func(format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "record 1 ") {
			go func() { // another poll finds no room while this one is still writing
				defer close(second)
				st.reportPassedOver([]passedRecord{{sequence: 2, why: cannotBeOffered}})
			}()
			select {
			case <-second:
			case <-time.After(100 * time.Millisecond):
			}
		}
		write(format, args...)
	}

	st.reportPassedOver([]passedRecord{{sequence: 1, why: cannotBeOffered}})
	<-second

	got := notices()
	if len(got) != 2 || !strings.Contains(got[0], "record 1 ") || !strings.Contains(got[1], "more than 1 records") {
		t.Fatalf("lines = %q, want the record's line first", got)
	}
}

// WO-464@v2: polls that pass over the same records at the same time write each line once
func TestPollsAtTheSameTimeWriteEachLineOnce(t *testing.T) {
	st := openTestStore(t)
	notices := captureNotices(st)
	passed := []passedRecord{{sequence: 1, why: cannotBeOffered}, {sequence: 2, why: paddedTaskID}}

	var together sync.WaitGroup
	for range 8 {
		together.Add(1)
		go func() {
			defer together.Done()
			st.reportPassedOver(passed)
		}()
	}
	together.Wait()

	want := []string{
		"hivebus: record 1 cannot be offered; poll passes over it",
		"hivebus: record 2 holds a message ID with white space at its edge, which no acceptance can name; poll passes over it",
	}
	got := notices()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want each record's line once", got)
	}
}

// WO-464@v2: a thread with one task for one worker
func seedTask(t *testing.T, st *Store, threadID string, messageID string, workerID string) model.Envelope {
	t.Helper()

	thread := sampleThread()
	thread.ThreadID = threadID
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}
	task := sampleWorkerTask(threadID, messageID, "idem_"+messageID, workerID)
	if err := st.AppendEnvelope(t.Context(), task); err != nil {
		t.Fatalf("AppendEnvelope() error = %v", err)
	}

	return task
}

// WO-464@v2: what a poll offers this worker
func requireOffer(t *testing.T, st *Store, workerID string, messageID string) {
	t.Helper()

	poll, err := st.PollTask(t.Context(), workerID, nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("PollTask() error = %v", err)
	}
	offered := ""
	if poll.Task != nil {
		offered = poll.Task.Envelope.MessageID
	}
	if offered != messageID {
		t.Fatalf("PollTask(%s) offers %q, want %q", workerID, offered, messageID)
	}
}

// WO-464@v2: writes a message record under a stored ID, past every check, as a fault would
func insertMessage(t *testing.T, st *Store, threadID string, messageID string, payload string) {
	t.Helper()

	mustExec(t, st, `INSERT INTO thread_events (thread_id, event_kind, message_id, event_at, payload_json)
		VALUES (?, ?, ?, '2026-04-15T08:00:00Z', ?)`, threadID, eventKindEnvelopeAppended, messageID, []byte(payload))
}

// WO-464@v2: a statement on the store's own database
func mustExec(t *testing.T, st *Store, statement string, args ...any) {
	t.Helper()

	if _, err := st.db.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
}

// WO-464@v2: collects the lines the store would write to the server's error output
func captureNotices(st *Store) func() []string {
	var mu sync.Mutex
	var lines []string
	st.logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(lines)
	}
}
