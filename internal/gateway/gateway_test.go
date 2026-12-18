package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/store"
)

func setupTestServer(t *testing.T) (*Server, *httptest.Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway_test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := NewServer(st, Config{
		HMACSecret:        []byte("integration-test-secret-32-bytes!"),
		AllowLocalTargets: true,
		RateLimitRPS:      200,
		RateLimitBurst:    200,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	if err := st.SeedDefaultWorkflows(context.Background(), ts.URL, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return srv, ts, st
}

func TestGatewayEndToEndFlows(t *testing.T) {
	_, ts, st := setupTestServer(t)

	// 1. Idempotency deduplication & payload mismatch (422)
	body1 := `{"event_id":"evt_991","customer":"acme","amount_usd":50,"currency":"USD"}`
	req1, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/stripe-order-sync", strings.NewReader(body1))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("X-Idempotency-Key", "evt_991")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK || resp1.Header.Get("X-FlowWeaver-Dedup") != "miss" {
		t.Fatalf("expected 200 miss on first call, got %d dedup=%s", resp1.StatusCode, resp1.Header.Get("X-FlowWeaver-Dedup"))
	}

	// Duplicate with reordered JSON keys -> suppressed
	body1Reordered := `{"currency":"USD","amount_usd":50,"customer":"acme","event_id":"evt_991"}`
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/stripe-order-sync", strings.NewReader(body1Reordered))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("X-Idempotency-Key", "evt_991")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || resp2.Header.Get("X-FlowWeaver-Dedup") != "hit" {
		t.Fatalf("expected 200 hit on duplicate, got %d dedup=%s", resp2.StatusCode, resp2.Header.Get("X-FlowWeaver-Dedup"))
	}

	// Same key with different payload -> 422
	req3, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/stripe-order-sync", strings.NewReader(`{"event_id":"evt_991","amount_usd":999}`))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("X-Idempotency-Key", "evt_991")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on payload mismatch, got %d", resp3.StatusCode)
	}

	// 2. Spend Circuit Breaker trips cleanly on 4th call ($0.15 cap, $0.05/run) & holds payload
	for i := 1; i <= 4; i++ {
		p := `{"event_id":"ai_` + string(rune('0'+i)) + `","prompt":"triage"}`
		r, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/ai-ticket-triage", strings.NewReader(p))
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if i <= 3 && res.StatusCode != http.StatusOK {
			t.Fatalf("expected ai run %d to succeed, got %d", i, res.StatusCode)
		}
		if i == 4 && res.StatusCode != http.StatusAccepted {
			t.Fatalf("expected ai run 4 to be held with 202, got %d", res.StatusCode)
		}
	}

	// 3. Invalid currency -> captured in DLQ -> patched -> replayed to 200 OK
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/stripe-order-sync", strings.NewReader(`{"event_id":"evt_bad","amount_usd":42,"currency":"INVALID"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	var badBody map[string]any
	_ = json.NewDecoder(badResp.Body).Decode(&badBody)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 DLQ_CAPTURED, got %d", badResp.StatusCode)
	}
	dlqID, _ := badBody["dlq_id"].(string)
	if dlqID == "" {
		t.Fatalf("expected dlq_id in response, got %+v", badBody)
	}

	patchBody, _ := json.Marshal(map[string]any{
		"patched_payload": `{"event_id":"evt_bad","amount_usd":42,"currency":"USD"}`,
		"note":            "fixed currency code",
	})
	replayResp, err := http.Post(ts.URL+"/api/dlq/"+dlqID+"/replay", "application/json", bytes.NewReader(patchBody))
	if err != nil {
		t.Fatal(err)
	}
	var replayOut struct {
		Result struct {
			Status     string `json:"status"`
			HTTPStatus int    `json:"http_status"`
		} `json:"result"`
	}
	_ = json.NewDecoder(replayResp.Body).Decode(&replayOut)
	replayResp.Body.Close()
	if replayOut.Result.Status != "RESOLVED" || replayOut.Result.HTTPStatus != http.StatusOK {
		t.Fatalf("expected RESOLVED 200 from DLQ replay, got %+v", replayOut)
	}

	// 4. Human approval flow -> single-use HMAC link
	aprReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/ingest/high-value-refund", strings.NewReader(`{"event_id":"evt_ref_1","amount_usd":1500,"currency":"USD"}`))
	aprReq.Header.Set("Content-Type", "application/json")
	aprResp, err := http.DefaultClient.Do(aprReq)
	if err != nil {
		t.Fatal(err)
	}
	var aprBody map[string]any
	_ = json.NewDecoder(aprResp.Body).Decode(&aprBody)
	aprResp.Body.Close()
	if aprResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 AWAITING_APPROVAL, got %d", aprResp.StatusCode)
	}
	approveURL, _ := aprBody["approve_url"].(string)
	if approveURL == "" {
		t.Fatalf("expected approve_url in response, got %+v", aprBody)
	}

	decideResp, err := http.Post(ts.URL+approveURL, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	decideResp.Body.Close()
	if decideResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on approval decide, got %d", decideResp.StatusCode)
	}

	// Second click of the exact same approval link -> 409 Conflict
	decideAgain, err := http.Post(ts.URL+approveURL, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	decideAgain.Body.Close()
	if decideAgain.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on approval replay, got %d", decideAgain.StatusCode)
	}

	// Check summary reflects 1 dedup hit on stripe-order-sync
	sum, err := st.GetDashboardSummary(context.Background(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if sum.DedupSuppressedTotal < 1 {
		t.Fatalf("expected at least 1 dedup hit in summary, got %d", sum.DedupSuppressedTotal)
	}

	// Verify only 1 APPROVED_FORWARDED event was emitted for evt_ref_1 (no duplicate FORWARDED row)
	events, err := st.ListEvents(context.Background(), "high-value-refund", 20)
	if err != nil {
		t.Fatal(err)
	}
	approvedCount := 0
	forwardedCount := 0
	for _, ev := range events {
		if ev.EventID == "evt_ref_1" {
			if ev.Outcome == "APPROVED_FORWARDED" {
				approvedCount++
			}
			if ev.Outcome == "FORWARDED" {
				forwardedCount++
			}
		}
	}
	if approvedCount != 1 || forwardedCount != 0 {
		t.Fatalf("expected 1 APPROVED_FORWARDED and 0 FORWARDED events, got approved=%d forwarded=%d", approvedCount, forwardedCount)
	}
}

func TestGatewayAdminTokenBudgetValidationAndApprovalBreakerGuard(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "admin_test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	srv := NewServer(st, Config{
		HMACSecret:        []byte("admin-test-secret-32-bytes-long!"),
		AdminToken:        "secret-admin-tok",
		AllowLocalTargets: true,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Unauthenticated admin mutation -> 401
	unauthResp, err := http.Post(ts.URL+"/api/workflows", "application/json", strings.NewReader(`{"slug":"x","name":"X","target_url":"`+ts.URL+`/sim/n8n/x"}`))
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without admin token, got %d", unauthResp.StatusCode)
	}

	// Invalid budget cap (daily < hourly) -> 400
	badReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/workflows", strings.NewReader(`{"slug":"bad-cap","name":"Bad","target_url":"`+ts.URL+`/sim/n8n/bad","hourly_cap_usd":5,"daily_cap_usd":2,"estimated_cost_usd":0.1}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set("Authorization", "Bearer secret-admin-tok")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for daily < hourly, got %d", badResp.StatusCode)
	}

	// Valid workflow with human approval
	goodReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/workflows", strings.NewReader(`{"slug":"guarded-wf","name":"Guarded","target_url":"`+ts.URL+`/sim/n8n/guarded","hourly_cap_usd":1,"daily_cap_usd":5,"estimated_cost_usd":0.1,"require_human_approval":true}`))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set("Authorization", "Bearer secret-admin-tok")
	goodResp, err := http.DefaultClient.Do(goodReq)
	if err != nil {
		t.Fatal(err)
	}
	goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 creating workflow, got %d", goodResp.StatusCode)
	}

	// Queue approval
	inResp, err := http.Post(ts.URL+"/ingest/guarded-wf", "application/json", strings.NewReader(`{"event_id":"evt_guard_1","amount_usd":100}`))
	if err != nil {
		t.Fatal(err)
	}
	var aprBody map[string]any
	_ = json.NewDecoder(inResp.Body).Decode(&aprBody)
	inResp.Body.Close()
	approveURL, _ := aprBody["approve_url"].(string)

	// Trip breaker to OPEN before approval is clicked
	tripReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/workflows/guarded-wf/breaker", strings.NewReader(`{"state":"OPEN"}`))
	tripReq.Header.Set("Content-Type", "application/json")
	tripReq.Header.Set("Authorization", "Bearer secret-admin-tok")
	tripResp, err := http.DefaultClient.Do(tripReq)
	if err != nil {
		t.Fatal(err)
	}
	tripResp.Body.Close()

	// Approving while OPEN must hold in HOLD_BUDGET_EXCEEDED (202), not bypass breaker
	decResp, err := http.Post(ts.URL+approveURL, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	decResp.Body.Close()
	if decResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 HOLD_BUDGET_EXCEEDED when approving while breaker OPEN, got %d", decResp.StatusCode)
	}
}
