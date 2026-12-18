package approval

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/store"
)

func TestApprovalSingleUseNonceAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Unix(1735000000, 0)
	if err := st.UpsertWorkflow(ctx, store.Workflow{
		Slug:                 "refunds",
		Name:                 "Refunds",
		TargetURL:            "https://example.com/refunds",
		RequireHumanApproval: true,
	}, now); err != nil {
		t.Fatal(err)
	}

	req, err := st.CreateApprovalRequest(ctx, store.ApprovalRequest{
		WorkflowSlug:          "refunds",
		IdemKey:               "k1",
		EventID:               "evt_1",
		Reason:                "high_value",
		PayloadJSON:           `{"amount_usd":950}`,
		EstimatedCostMicroUSD: 30_000,
		ExpiresAt:             now.Add(15 * time.Minute).Unix(),
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	mgr := NewManager([]byte("test-hmac-secret-32-bytes-long!!"), st)
	approveTok, err := mgr.GenerateToken(req, ActionApprove)
	if err != nil {
		t.Fatal(err)
	}

	// Tampered token fails
	if _, _, err := mgr.VerifyAndConsume(ctx, approveTok+"tamper", "alice", now); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken, got %v", err)
	}

	// Expired check fails
	if _, _, err := mgr.VerifyAndConsume(ctx, approveTok, "alice", now.Add(20*time.Minute)); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expected ErrExpiredToken, got %v", err)
	}

	// Create a second fresh request to test single-use consumption
	req2, err := st.CreateApprovalRequest(ctx, store.ApprovalRequest{
		WorkflowSlug: "refunds",
		IdemKey:      "k2",
		EventID:      "evt_2",
		Reason:       "high_value",
		PayloadJSON:  `{"amount_usd":1200}`,
		ExpiresAt:    now.Add(15 * time.Minute).Unix(),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	tok2, err := mgr.GenerateToken(req2, ActionApprove)
	if err != nil {
		t.Fatal(err)
	}

	updated, action, err := mgr.VerifyAndConsume(ctx, tok2, "alice", now.Add(time.Minute))
	if err != nil || action != ActionApprove || updated.Status != store.ApprovalApproved {
		t.Fatalf("expected approval success, got updated=%+v action=%s err=%v", updated, action, err)
	}

	// Second use of the exact same token must fail with ErrAlreadyConsumed
	if _, _, err := mgr.VerifyAndConsume(ctx, tok2, "bob", now.Add(2*time.Minute)); !errors.Is(err, ErrAlreadyConsumed) {
		t.Fatalf("expected ErrAlreadyConsumed on replay, got %v", err)
	}
}
