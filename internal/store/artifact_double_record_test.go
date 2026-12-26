package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-455@v2: a database that already holds a damaged thread still opens, and its other threads still take uploads
func TestOpenDatabaseHoldingADoubleRecordedArtifact(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hivebus.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	damaged := sampleThread()
	healthy := sampleThread()
	healthy.ThreadID = "thr_healthy"
	for _, thread := range []model.Thread{damaged, healthy} {
		if _, err := st.AppendThread(ctx, thread); err != nil {
			t.Fatalf("AppendThread() error = %v", err)
		}
	}
	recorded := model.Artifact{
		ArtifactID: "art_twice", Name: "smoke.log", Kind: "log", URI: "artifact://sha256/" + strings.Repeat("0", 64),
		SHA256: strings.Repeat("0", 64), SizeBytes: 1, ContentType: "text/plain",
	}
	payload, err := json.Marshal(recorded)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	for range 2 {
		if _, err := st.db.ExecContext(ctx,
			`INSERT INTO thread_events (thread_id, event_kind, event_at, payload_json) VALUES (?, ?, ?, ?)`,
			damaged.ThreadID, eventKindArtifactRecorded, formatTime(time.Now()), payload); err != nil {
			t.Fatalf("insert artifact event: %v", err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() of the damaged database: %v", err)
	}
	t.Cleanup(func() {
		_ = reopened.Close()
	})
	if _, err := reopened.LoadThread(ctx, damaged.ThreadID); err == nil || !strings.Contains(err.Error(), "duplicate artifact event") {
		t.Fatalf("LoadThread(damaged) error = %v, want the duplicate artifact error", err)
	}
	recorded.ArtifactID = "art_other"
	if err := reopened.AppendArtifact(ctx, damaged.ThreadID, recorded, formatTime(time.Now())); err == nil {
		t.Fatal("AppendArtifact(damaged) succeeded on a thread that cannot be read")
	}
	if err := reopened.AppendArtifact(ctx, healthy.ThreadID, recorded, formatTime(time.Now())); err != nil {
		t.Fatalf("AppendArtifact(healthy) error = %v", err)
	}
	snapshot, err := reopened.LoadThread(ctx, healthy.ThreadID)
	if err != nil || len(snapshot.Thread.Evidence) != 1 {
		t.Fatalf("LoadThread(healthy) = %d evidence, error %v", len(snapshot.Thread.Evidence), err)
	}
}
