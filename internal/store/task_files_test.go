package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-423@v3: the lease is checked again when the record is written, whatever was checked before.
func TestAppendArtifactChecksTheLeaseAgain(t *testing.T) {
	const worker = "worker-a"
	for name, change := range map[string]string{
		// over by now, but not yet at the time the upload arrived
		"ended":    `UPDATE worker_leases SET leased_until = ?`,
		"replaced": `UPDATE worker_leases SET lease_id = 'another'`,
		"moved":    `UPDATE worker_leases SET thread_id = 'another'`,
	} {
		t.Run(name, func(t *testing.T) {
			st := openTestStore(t)
			ctx := context.Background()
			thread := sampleThread()
			if _, err := st.AppendThread(ctx, thread); err != nil {
				t.Fatal(err)
			}
			task := sampleWorkerTask(thread.ThreadID, "msg_task", "idem_task", worker)
			if err := st.AppendEnvelope(ctx, task); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			accepted := sampleAcceptedEnvelope(task, worker, "msg_accepted", "idem_accepted", now)
			if _, err := st.ClaimTask(ctx, WorkerCaller(worker), worker, task.MessageID, accepted, time.Hour, now); err != nil {
				t.Fatal(err)
			}
			bound, err := st.MayAddArtifact(ctx, WorkerCaller(worker), thread.ThreadID, now)
			if err != nil {
				t.Fatal(err)
			}
			var args []any
			if strings.Contains(change, "?") {
				args = []any{formatTime(now.Add(-time.Minute))}
			}
			if _, err := st.db.ExecContext(ctx, change, args...); err != nil {
				t.Fatal(err)
			}
			artifact := model.Artifact{
				ArtifactID: "art_1", Name: "log", Kind: "log", URI: "artifact://sha256/abc",
				SHA256: strings.Repeat("a", 64), SizeBytes: 1, ContentType: "text/plain",
			}
			// the clock read under the write lock decides, not the time the upload arrived
			arrived := formatTime(now.Add(-time.Hour))
			if err := st.AppendArtifact(ctx, bound, thread.ThreadID, artifact, arrived); !errors.Is(err, ErrThreadNotFound) {
				t.Errorf("AppendArtifact() = %v, want ErrThreadNotFound", err)
			}
		})
	}
}
