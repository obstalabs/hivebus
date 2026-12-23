package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

const (
	// WO-433: enough callers at once for two of them to meet inside a transaction on any machine.
	concurrentCallers = 8
	concurrentRounds  = 15
)

// WO-433: runs every caller at once and reports each distinct failure with its count
func atOnce(t *testing.T, rounds int, call func(caller, round int) error) {
	t.Helper()
	start := make(chan struct{})
	var mu sync.Mutex
	var wg sync.WaitGroup
	failed := map[string]int{}
	for caller := range concurrentCallers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for round := range rounds {
				if err := call(caller, round); err != nil {
					mu.Lock()
					failed[err.Error()]++
					mu.Unlock()
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	for message, count := range failed {
		t.Errorf("%d of %d calls failed: %s", count, concurrentCallers*rounds, message)
	}
}

// WO-433: a session that stays live for the whole test
func liveSession(caller int, at time.Time) model.AgentSessionPayload {
	return sampleAgentSessionPayload(fmt.Sprintf("sess_%d", caller), fmt.Sprintf("agent.%d", caller), at.Add(time.Hour))
}

// WO-433: registration reads who holds the session, then writes
func TestConcurrentRegister(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 4, 18, 2, 0, 0, 0, time.UTC)
	// a database adds one column at its first registration, outside any transaction; that is not this test
	if err := st.ensureAgentSessionAnswerPublicKeyColumn(t.Context()); err != nil {
		t.Fatalf("ensureAgentSessionAnswerPublicKeyColumn() error = %v", err)
	}
	atOnce(t, concurrentRounds, func(caller, _ int) error {
		_, err := st.RegisterAgentSession(context.Background(), LocalCaller(), liveSession(caller, now),
			model.MessageTypeAgentSessionRegistered, now)
		return err
	})
}

// WO-433: so does a heartbeat
func TestConcurrentHeartbeat(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 4, 18, 2, 0, 0, 0, time.UTC)
	for caller := range concurrentCallers {
		if _, err := st.RegisterAgentSession(t.Context(), LocalCaller(), liveSession(caller, now),
			model.MessageTypeAgentSessionRegistered, now); err != nil {
			t.Fatalf("RegisterAgentSession() error = %v", err)
		}
	}
	atOnce(t, concurrentRounds, func(caller, _ int) error {
		_, err := st.RegisterAgentSession(context.Background(), LocalCaller(), liveSession(caller, now),
			model.MessageTypeAgentSessionHeartbeat, now)
		return err
	})
}

// WO-433: one task and one worker per caller, with what is needed to claim and finish it
type concurrentJob struct {
	worker  string
	request model.Envelope
	lease   Lease
	now     time.Time
}

// WO-433: each caller gets its own thread and task, so only the database is shared
func concurrentJobs(t *testing.T, st *Store) []concurrentJob {
	t.Helper()
	jobs := make([]concurrentJob, concurrentCallers)
	for i := range jobs {
		thread := sampleThread()
		thread.ThreadID = fmt.Sprintf("thread_%d", i)
		if _, err := st.AppendThread(t.Context(), thread); err != nil {
			t.Fatalf("AppendThread() error = %v", err)
		}
		worker := fmt.Sprintf("worker.%d", i)
		request := sampleWorkerTask(thread.ThreadID, fmt.Sprintf("msg_task_%d", i), fmt.Sprintf("idem_task_%d", i), worker)
		if err := st.AppendEnvelope(t.Context(), request); err != nil {
			t.Fatalf("AppendEnvelope() error = %v", err)
		}
		jobs[i] = concurrentJob{worker: worker, request: request, now: request.SentAt.Add(time.Minute)}
	}
	return jobs
}

// WO-433: claims one job
func (job concurrentJob) claim(st *Store, i int) (Lease, error) {
	accepted := sampleAcceptedEnvelope(job.request, job.worker,
		fmt.Sprintf("msg_accepted_%d", i), fmt.Sprintf("idem_accepted_%d", i), job.now)
	return st.ClaimTask(context.Background(), LocalCaller(), job.worker, job.request.MessageID, accepted,
		time.Hour, job.now)
}

// WO-433: claim, renew and completion each read the lease or task before writing
func TestConcurrentClaimRenewAndComplete(t *testing.T) {
	st := openTestStore(t)
	jobs := concurrentJobs(t, st)

	t.Run("claim", func(t *testing.T) {
		atOnce(t, 1, func(i, _ int) error {
			lease, err := jobs[i].claim(st, i)
			jobs[i].lease = lease
			return err
		})
	})
	if t.Failed() {
		// the later paths need every lease, so take the missing ones one at a time
		for i := range jobs {
			if jobs[i].lease.LeaseID != "" {
				continue
			}
			lease, err := jobs[i].claim(st, i)
			if err != nil {
				t.Fatalf("ClaimTask() error = %v", err)
			}
			jobs[i].lease = lease
		}
	}
	t.Run("renew", func(t *testing.T) {
		atOnce(t, concurrentRounds, func(i, _ int) error {
			_, err := st.RenewLease(context.Background(), LocalCaller(), jobs[i].lease.LeaseID, jobs[i].worker,
				time.Hour, jobs[i].now)
			return err
		})
	})
	t.Run("complete", func(t *testing.T) {
		atOnce(t, 1, func(i, _ int) error {
			result := sampleResultEnvelope(jobs[i].request, jobs[i].worker,
				fmt.Sprintf("msg_result_%d", i), fmt.Sprintf("idem_result_%d", i), jobs[i].now)
			_, err := st.CompleteLease(context.Background(), LocalCaller(), jobs[i].lease.LeaseID, jobs[i].worker,
				result, jobs[i].now)
			return err
		})
	})
}

// WO-433: delivery reads the session and the message before writing
func TestConcurrentDelivery(t *testing.T) {
	st := openTestStore(t)
	now := time.Date(2026, 4, 18, 2, 0, 0, 0, time.UTC)
	for caller := range concurrentCallers {
		if _, err := st.RegisterAgentSession(t.Context(), LocalCaller(), liveSession(caller, now),
			model.MessageTypeAgentSessionRegistered, now); err != nil {
			t.Fatalf("RegisterAgentSession() error = %v", err)
		}
		for round := range concurrentRounds {
			if _, err := st.QueueAgentMessage(t.Context(), AgentMessageInput{
				MessageID:           fmt.Sprintf("msg_%d_%d", caller, round),
				SenderSessionID:     "sess_sender",
				SenderParticipantID: "agent.sender",
				TargetParticipantID: fmt.Sprintf("agent.%d", caller),
				Body:                "please run the tests",
				TTL:                 time.Hour,
			}, now); err != nil {
				t.Fatalf("QueueAgentMessage() error = %v", err)
			}
		}
	}
	atOnce(t, concurrentRounds, func(caller, round int) error {
		_, err := st.DeliverAgentMessage(context.Background(), LocalCaller(),
			fmt.Sprintf("msg_%d_%d", caller, round), fmt.Sprintf("sess_%d", caller), now.Add(time.Minute))
		return err
	})
}

// WO-433: a second user of the database, holding the write lock until released
func holdWriteLock(t *testing.T, path string) (release func()) {
	t.Helper()
	db, err := sql.Open(sqliteDriver, path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx() error = %v", err)
	}
	return func() {
		if err := tx.Rollback(); err != nil {
			t.Errorf("Rollback() error = %v", err)
		}
	}
}

// WO-433: a store whose file a second connection can open
func openStoreAt(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hivebus.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

// WO-433: the file checks only read, so a writer at work does not hold them up
func TestFileChecksDoNotWaitForTheWriteLock(t *testing.T) {
	st, path := openStoreAt(t)
	release := holdWriteLock(t, path)
	defer release()

	now := time.Now().UTC()
	if _, err := st.MayReadArtifact(t.Context(), OperatorCaller(), "0123", now); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("MayReadArtifact() error = %v, want the answer for a file that is not there", err)
	}
	if _, err := st.MayAddArtifact(t.Context(), WorkerCaller("worker.1"), "thread_1", now); !errors.Is(err, ErrThreadNotFound) {
		t.Errorf("MayAddArtifact() error = %v, want the answer for a worker with no lease", err)
	}
}

// WO-433: a caller that gives up while waiting for the lock leaves nothing held
func TestCancelledWaiterLeavesNoLock(t *testing.T) {
	st, path := openStoreAt(t)
	thread := sampleThread()
	if _, err := st.AppendThread(t.Context(), thread); err != nil {
		t.Fatalf("AppendThread() error = %v", err)
	}
	release := holdWriteLock(t, path)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		_, err := st.TransitionThread(ctx, thread.ThreadID, model.ThreadStatusCollecting, time.Now().UTC())
		ended <- err
	}()
	// the call takes a connection when it begins its transaction
	for st.db.Stats().InUse == 0 {
		runtime.Gosched()
	}
	cancel()
	release()
	if err := <-ended; err == nil {
		t.Error("TransitionThread() succeeded after its caller gave up")
	}
	// the same transition is still open, so nothing of the abandoned one was written
	if _, err := st.TransitionThread(t.Context(), thread.ThreadID, model.ThreadStatusCollecting, time.Now().UTC()); err != nil {
		t.Errorf("TransitionThread() afterwards error = %v", err)
	}

	// no wait at all: a lock left behind would refuse this at once
	db, err := sql.Open(sqliteDriver, path+"?_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatalf("the write lock is still held: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}
}
