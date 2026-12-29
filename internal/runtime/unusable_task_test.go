package runtime

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-464@v2: an artifact ID in both lists is refused and leaves nothing behind, so the thread ID stays usable
func TestIntakeRefusesAnArtifactListedTwice(t *testing.T) {
	handler, _, _ := newUploadHandler(t)
	thread := sampleThread()
	thread.ThreadID = "thr_twice"
	digest := strings.Repeat("0", 64)
	thread.Evidence = []model.Artifact{{
		ArtifactID: "art_x", Name: "seed.log", Kind: "log", URI: "artifact://sha256/" + digest,
		SHA256: digest, SizeBytes: 1, ContentType: "text/plain",
	}}
	task := sampleWorkerTask("thr_twice", "msg_twice", "idem_twice", "worker.smokevm")
	request := nullbotIntakeRequest{Thread: thread, Artifacts: thread.Evidence, InitialTask: task}

	rec := serveAs(handler, http.MethodPost, "/v0/intake/nullbot", "operator-secret", marshalJSON(t, request))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("intake with one ID in both lists = %d %s, want 400", rec.Code, rec.Body)
	}
	rec = serveAs(handler, http.MethodGet, "/v0/threads/thr_twice", "operator-secret", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("thread after the refused intake = %d, want 404: nothing may be stored", rec.Code)
	}

	request.Thread.Evidence = nil
	rec = serveAs(handler, http.MethodPost, "/v0/intake/nullbot", "operator-secret", marshalJSON(t, request))
	if rec.Code != http.StatusCreated {
		t.Fatalf("corrected intake = %d %s, want 201", rec.Code, rec.Body)
	}
}

// WO-464@v2: a task record that cannot be decoded, or does not validate, does not fail the polls behind it
func TestAnUnusableTaskRecordDoesNotFailThePoll(t *testing.T) {
	for name, payload := range map[string]string{
		"does not decode":   "not json",
		"does not validate": `{"type":"task.request","message_id":"msg_junk"}`,
	} {
		t.Run(name, func(t *testing.T) {
			handler, _, path := newUploadHandler(t)
			execOn(t, path, `INSERT INTO thread_events (thread_id, event_kind, message_id, event_at, payload_json)
				VALUES ('thr_junk', 'envelope.appended', 'msg_junk', '2026-04-15T07:00:00Z', CAST(? AS BLOB))`, payload)
			bus := newTaskBus(t, handler)
			bus.send(sampleWorkerTask("thr_good", "msg_good", "idem_good", "worker.smokevm"))

			bus.work("worker.smokevm")
			if !bus.completed["msg_good"] {
				t.Fatalf("the task behind the unusable record was not completed: %v", bus.log)
			}
		})
	}
}

// WO-464@v2: a claim looks a task up by its stored ID, so a task stored under another ID is not offered
func TestATaskStoredUnderAnotherIDDoesNotHoldUpItsWorker(t *testing.T) {
	handler, _, path := newUploadHandler(t)
	bus := newTaskBus(t, handler)
	bus.send(sampleWorkerTask("thr_moved", "msg_moved", "idem_moved", "worker.smokevm"))
	bus.send(sampleWorkerTask("thr_good", "msg_good", "idem_good", "worker.smokevm"))
	execOn(t, path, `UPDATE thread_events SET message_id = 'msg_elsewhere' WHERE message_id = ?`, "msg_moved")

	bus.work("worker.smokevm") // one round: the first offer must already be the healthy task
	if !bus.completed["msg_good"] {
		t.Fatalf("the task sent after the moved one was never completed: %v", bus.log)
	}
}

// WO-464@v2: a task whose ID has white space at its edge can never be accepted, so it does not hold up its worker
func TestATaskWithAPaddedIDDoesNotHoldUpItsWorker(t *testing.T) {
	handler, _, _ := newUploadHandler(t)
	bus := newTaskBus(t, handler)
	bus.send(sampleWorkerTask("thr_padded", " msg_padded ", "idem_padded", "worker.smokevm"))
	bus.send(sampleWorkerTask("thr_good", "msg_good", "idem_good", "worker.smokevm"))

	bus.work("worker.smokevm") // one round: the first offer must already be the healthy task
	if !bus.completed["msg_good"] {
		t.Fatalf("the task sent after the padded one was never completed: %v", bus.log)
	}
}

// WO-464@v2: changes the database the way a fault or a repair by hand would
func execOn(t *testing.T, path string, statement string, args ...any) {
	t.Helper()

	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() {
		_ = db.Close()
	}()
	if _, err := db.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatalf("Exec() error = %v", err)
	}
}

// WO-464@v2: sends tasks and works them over HTTP, as a worker client would
type taskBus struct {
	t         *testing.T
	handler   http.Handler
	tasks     map[string]model.Envelope
	completed map[string]bool
	steps     int
	log       []string
}

// WO-464@v2: an empty bus over the handler under test
func newTaskBus(t *testing.T, handler http.Handler) *taskBus {
	return &taskBus{t: t, handler: handler, tasks: map[string]model.Envelope{}, completed: map[string]bool{}}
}

// WO-464@v2: a new thread with its one task
func (b *taskBus) send(task model.Envelope) {
	b.t.Helper()

	thread := sampleThread()
	thread.ThreadID = task.ThreadID
	rec := serveAs(b.handler, http.MethodPost, "/v0/threads", "operator-secret", marshalJSON(b.t, thread))
	if rec.Code != http.StatusCreated {
		b.t.Fatalf("create thread = %d %s", rec.Code, rec.Body)
	}
	rec = serveAs(b.handler, http.MethodPost, "/v0/threads/"+task.ThreadID+"/messages", "operator-secret",
		marshalJSON(b.t, task))
	if rec.Code != http.StatusAccepted {
		b.t.Fatalf("append task = %d %s", rec.Code, rec.Body)
	}
	b.tasks[task.MessageID] = task
}

// WO-464@v2: one round of a worker: poll, claim what is offered, complete what was claimed. A poll that fails, or
// whose answer cannot be read, ends the test.
func (b *taskBus) work(workerID string) {
	b.t.Helper()

	rec := serveAs(b.handler, http.MethodPost, "/v0/workers/poll", "worker-secret",
		marshalJSON(b.t, workerPollRequest{WorkerID: workerID}))
	if rec.Code != http.StatusOK {
		b.t.Fatalf("poll by %s = %d %s", workerID, rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	var polled workerPollResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &polled); err != nil {
		b.t.Fatalf("poll reply: %v", err)
	}
	if polled.Task == nil {
		return
	}
	taskID := polled.Task.Envelope.MessageID

	b.steps++
	suffix := strings.Repeat("x", b.steps)
	task := b.tasks[taskID]
	accepted := sampleAcceptedEnvelope(task, workerID, taskID+"_acc_"+suffix, taskID+"_acc_idem_"+suffix,
		task.SentAt.Add(time.Minute))
	rec = serveAs(b.handler, http.MethodPost, "/v0/workers/claim", "worker-secret", marshalJSON(b.t,
		workerClaimRequest{WorkerID: workerID, TaskMessageID: taskID, AcceptedEnvelope: accepted}))
	var claimed struct {
		Lease struct {
			LeaseID string `json:"lease_id"`
		} `json:"lease"`
	}
	if rec.Code != http.StatusAccepted {
		b.log = append(b.log, workerID+" claim "+taskID+" refused: "+strings.TrimSpace(rec.Body.String()))
		return
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &claimed); err != nil {
		b.t.Fatalf("claim reply: %v", err)
	}

	result := sampleResultEnvelope(task, workerID, taskID+"_res_"+suffix, taskID+"_res_idem_"+suffix,
		task.SentAt.Add(2*time.Minute))
	rec = serveAs(b.handler, http.MethodPost, "/v0/workers/leases/"+claimed.Lease.LeaseID+"/complete", "worker-secret",
		marshalJSON(b.t, leaseCompleteRequest{WorkerID: workerID, ResultEnvelope: result}))
	if rec.Code != http.StatusOK {
		b.log = append(b.log, workerID+" complete "+taskID+" failed: "+strings.TrimSpace(rec.Body.String()))
		return
	}
	b.completed[taskID] = true
}
