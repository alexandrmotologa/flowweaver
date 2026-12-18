package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestIdempotencyLockLifecycleAndMismatch(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "idem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Unix(1735000000, 0)
	if err := st.UpsertWorkflow(ctx, Workflow{
		Slug:      "orders",
		Name:      "Orders",
		TargetURL: "https://example.com/hook",
	}, now); err != nil {
		t.Fatal(err)
	}

	// Acquire initial lock
	res1, err := st.AcquireIdempotencyLock(ctx, "orders", "evt_991", "hash_abc", 3600, 30, now)
	if err != nil || res1.Outcome != LockAcquired {
		t.Fatalf("expected LockAcquired, got %+v err=%v", res1, err)
	}

	// Concurrent arrival gets LockInFlight
	res2, err := st.AcquireIdempotencyLock(ctx, "orders", "evt_991", "hash_abc", 3600, 30, now.Add(2*time.Second))
	if err != nil || res2.Outcome != LockInFlight {
		t.Fatalf("expected LockInFlight, got %+v err=%v", res2, err)
	}

	// Mismatched payload hash gets LockPayloadMismatch
	res3, err := st.AcquireIdempotencyLock(ctx, "orders", "evt_991", "hash_different", 3600, 30, now.Add(3*time.Second))
	if err != nil || res3.Outcome != LockPayloadMismatch {
		t.Fatalf("expected LockPayloadMismatch, got %+v err=%v", res3, err)
	}

	// Complete lock
	if err := st.CompleteIdempotencyKey(ctx, "orders", "evt_991", IdemSucceeded, 200, map[string]string{"Content-Type": "application/json"}, `{"ok":true}`, now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Subsequent retry gets LockHit with cached body
	res4, err := st.AcquireIdempotencyLock(ctx, "orders", "evt_991", "hash_abc", 3600, 30, now.Add(10*time.Second))
	if err != nil || res4.Outcome != LockHit || res4.Existing.ResponseBody != `{"ok":true}` || res4.Existing.DedupHits != 1 {
		t.Fatalf("expected LockHit with cached response, got %+v err=%v", res4, err)
	}

	// After TTL expires, key is cleanly re-acquired
	res5, err := st.AcquireIdempotencyLock(ctx, "orders", "evt_991", "hash_new", 3600, 30, now.Add(3601*time.Second))
	if err != nil || res5.Outcome != LockAcquired {
		t.Fatalf("expected LockAcquired after expiry, got %+v err=%v", res5, err)
	}
}

func TestDismissDLQAndDeleteWorkflow(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "del.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Unix(1735000000, 0)
	if err := st.UpsertWorkflow(ctx, Workflow{Slug: "wf-del", Name: "Del", TargetURL: "https://example.com"}, now); err != nil {
		t.Fatal(err)
	}
	dlqItem, err := st.CreateDLQEvent(ctx, DLQEvent{
		WorkflowSlug:    "wf-del",
		IdemKey:         "k1",
		EventID:         "e1",
		Status:          DLQPending,
		FailureReason:   "ERR",
		OriginalPayload: `{}`,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	if err := st.DismissDLQEvent(ctx, dlqItem.ID, now); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetDLQEvent(ctx, dlqItem.ID)
	if err != nil || got.Status != DLQRejected {
		t.Fatalf("expected REJECTED after dismiss, got %+v err=%v", got, err)
	}

	if err := st.DeleteWorkflow(ctx, "wf-del"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetWorkflow(ctx, "wf-del"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
