package dlq

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/breaker"
	"github.com/alexandrmotologa/flowweaver/internal/simulator"
	"github.com/alexandrmotologa/flowweaver/internal/store"
)

func TestDLQPatchAndBatchReplay(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "dlq.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	secret := []byte("dlq-test-secret")
	sim := simulator.NewReceiver(secret)
	ts := httptest.NewServer(sim)
	defer ts.Close()

	now := time.Now().UTC()
	if err := st.UpsertWorkflow(ctx, store.Workflow{
		Slug:                  "orders",
		Name:                  "Orders",
		TargetURL:             ts.URL + "/sim/n8n/orders",
		HourlyCapMicroUSD:     1_000_000,
		DailyCapMicroUSD:      5_000_000,
		EstimatedCostMicroUSD: 10_000,
		TimeoutMS:             5000,
	}, now); err != nil {
		t.Fatal(err)
	}

	item, err := st.CreateDLQEvent(ctx, store.DLQEvent{
		WorkflowSlug:    "orders",
		IdemKey:         "k1",
		EventID:         "e1",
		Status:          store.DLQPending,
		FailureReason:   "DOWNSTREAM_HTTP_422",
		LastHTTPStatus:  422,
		OriginalPayload: `{"event_id":"e1","currency":"INVALID"}`,
		PatchedPayload:  `{"event_id":"e1","currency":"INVALID"}`,
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	br := breaker.NewManager(st)
	rep := NewReplayer(st, br, http.DefaultClient, secret, true, nil)

	if _, err := rep.PatchAndSave(ctx, item.ID, "{bad-json", "op", "broken"); err == nil {
		t.Fatal("expected error for invalid JSON patch")
	}

	updated, err := rep.PatchAndSave(ctx, item.ID, `{"event_id":"e1","currency":"USD"}`, "op", "fixed currency")
	if err != nil || updated.PatchedPayload != `{"event_id":"e1","currency":"USD"}` {
		t.Fatalf("expected patched payload saved, got %+v err=%v", updated, err)
	}

	batch, err := rep.ReplayBatch(ctx, []string{item.ID}, "", false)
	if err != nil || batch.Succeeded != 1 || batch.Failed != 0 {
		t.Fatalf("expected 1 succeeded replay in batch, got %+v err=%v", batch, err)
	}
}
