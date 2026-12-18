package breaker

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/store"
)

func TestSlidingWindowSpendAndHalfOpenRecovery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Unix(1735000000, 0)
	err = st.UpsertWorkflow(ctx, store.Workflow{
		Slug:                   "ai-triage",
		Name:                   "AI Triage",
		TargetURL:              "https://example.com/hook",
		HourlyCapMicroUSD:      100_000, // $0.10
		DailyCapMicroUSD:       500_000, // $0.50
		EstimatedCostMicroUSD:  50_000,  // $0.05
		BreakerCooldownSeconds: 30,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(st)

	// Run 1 ($0.05) -> allowed
	d1, err := mgr.Evaluate(ctx, "ai-triage", 50_000, now)
	if err != nil || !d1.Allowed || d1.State != store.BreakerClosed {
		t.Fatalf("expected run 1 allowed, got %+v err=%v", d1, err)
	}
	if _, err := st.RecordSpend(ctx, "ai-triage", "e1", 50_000, store.SpendCommitted, "test", now); err != nil {
		t.Fatal(err)
	}

	// Run 2 ($0.05, total $0.10) -> allowed
	d2, err := mgr.Evaluate(ctx, "ai-triage", 50_000, now.Add(5*time.Second))
	if err != nil || !d2.Allowed {
		t.Fatalf("expected run 2 allowed, got %+v err=%v", d2, err)
	}
	if _, err := st.RecordSpend(ctx, "ai-triage", "e2", 50_000, store.SpendCommitted, "test", now.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Run 3 ($0.05, projected $0.15 > $0.10) -> trips OPEN
	d3, err := mgr.Evaluate(ctx, "ai-triage", 50_000, now.Add(10*time.Second))
	if err != nil || d3.Allowed || !d3.TrippedNow || d3.State != store.BreakerOpen {
		t.Fatalf("expected run 3 to trip OPEN, got %+v err=%v", d3, err)
	}

	// After 1h + 1s, hourly window has cleared AND cooldown elapsed -> HALF_OPEN probe admitted
	later := now.Add(61 * time.Minute)
	d4, err := mgr.Evaluate(ctx, "ai-triage", 50_000, later)
	if err != nil || !d4.Allowed || !d4.IsHalfOpenProbe || d4.State != store.BreakerHalfOpen {
		t.Fatalf("expected HALF_OPEN probe after window+cooldown, got %+v err=%v", d4, err)
	}

	// Concurrent request while probe in flight is blocked
	d5, err := mgr.Evaluate(ctx, "ai-triage", 50_000, later.Add(time.Second))
	if err != nil || d5.Allowed {
		t.Fatalf("expected concurrent request blocked while HALF_OPEN probe in flight, got %+v", d5)
	}

	// Probe completes -> breaker returns CLOSED
	if err := mgr.CompleteProbe(ctx, "ai-triage", true, later.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	wf, err := st.GetWorkflow(ctx, "ai-triage")
	if err != nil || wf.BreakerState != store.BreakerClosed {
		t.Fatalf("expected CLOSED after probe success, got %+v", wf)
	}
}
