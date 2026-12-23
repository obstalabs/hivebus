package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/obstalabs/hivebus/internal/model"
)

// WO-439: an approval lapses after the window without use, and only an operator brings it back
func TestLapsedApproval(t *testing.T) {
	const worker, tool = "worker.smokevm", "go-testing"
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return start.Add(time.Duration(n) * 24 * time.Hour) }
	profile := capabilityProfileForTool(tool)

	setup := func(t *testing.T) (*Store, func(time.Time), func(time.Time), func(time.Time) bool) {
		st := openTestStore(t)
		run := func(do func(ctx context.Context) error) {
			t.Helper()
			if err := do(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		observe := func(at time.Time) {
			run(func(ctx context.Context) error {
				tx, err := st.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				if err := upsertDiscoveredCapabilityTx(ctx, tx, worker, profile, tool, false, at); err != nil {
					return err
				}
				return tx.Commit()
			})
		}
		approve := func(at time.Time) {
			run(func(ctx context.Context) error {
				_, err := st.ApproveDiscoveredCapability(ctx, worker, profile.ID, "operator", at)
				return err
			})
		}
		counts := func(at time.Time) bool {
			var held []string
			run(func(ctx context.Context) error {
				tx, err := st.db.BeginTx(ctx, nil)
				if err != nil {
					return err
				}
				defer func() { _ = tx.Rollback() }()
				held, err = trustedCapabilitiesTx(ctx, tx, worker, at)
				return err
			})
			return slices.Contains(held, profile.ID)
		}
		return st, observe, approve, counts
	}

	t.Run("the worker's own result does not bring it back", func(t *testing.T) {
		st, observe, approve, counts := setup(t)
		observe(day(0))
		approve(day(0))
		observe(day(31))
		if counts(day(31)) {
			t.Errorf("a lapsed approval counts again after the worker's own result")
		}
		records, err := st.ListDiscoveredCapabilities(t.Context(), worker, day(31))
		if err != nil || len(records) != 1 {
			t.Fatalf("ListDiscoveredCapabilities() = %v, %v", records, err)
		}
		if got := records[0]; got.TrustLevel != model.CapabilityTrustObserved || got.ApprovedBy != "" || got.ApprovedAt != nil {
			t.Errorf("record = %s approved by %q at %v, want what its own counts give", got.TrustLevel, got.ApprovedBy, got.ApprovedAt)
		}
	})

	t.Run("use before it lapses keeps it", func(t *testing.T) {
		_, observe, approve, counts := setup(t)
		observe(day(0))
		approve(day(0))
		observe(day(20))
		if !counts(day(45)) {
			t.Errorf("an approval used within the window no longer counts")
		}
	})

	t.Run("a result under a new approval keeps it", func(t *testing.T) {
		_, observe, approve, counts := setup(t)
		observe(day(0))
		approve(day(40))
		observe(day(41))
		if !counts(day(42)) {
			t.Errorf("an observation took away an approval just given")
		}
	})

	t.Run("a new approval counts from when it is given", func(t *testing.T) {
		st, observe, approve, counts := setup(t)
		observe(day(0))
		approve(day(40))
		if !counts(day(41)) {
			t.Errorf("an approval just given to an old observation does not count")
		}
		records, err := st.ListDiscoveredCapabilities(t.Context(), worker, day(41))
		if err != nil || len(records) != 1 || records[0].Decayed {
			t.Errorf("listed = %v, %v, want it not lapsed", records, err)
		}
		if counts(day(71)) {
			t.Errorf("an approval unused for the window still counts")
		}
	})
}
