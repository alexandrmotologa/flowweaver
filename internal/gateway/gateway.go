package gateway

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/approval"
	"github.com/alexandrmotologa/flowweaver/internal/breaker"
	"github.com/alexandrmotologa/flowweaver/internal/dlq"
	"github.com/alexandrmotologa/flowweaver/internal/security"
	"github.com/alexandrmotologa/flowweaver/internal/simulator"
	"github.com/alexandrmotologa/flowweaver/internal/store"
	"github.com/alexandrmotologa/flowweaver/internal/ui"
)

type Config struct {
	HMACSecret        []byte
	AdminToken        string
	AllowLocalTargets bool
	RateLimitRPS      float64
	RateLimitBurst    float64
}

type Server struct {
	store       *store.Store
	breaker     *breaker.Manager
	approval    *approval.Manager
	dlq         *dlq.Replayer
	sim         *simulator.Receiver
	httpClient  *http.Client
	rateLimiter *security.RateLimiter
	cfg         Config
	startedAt   time.Time

	sseMu   sync.Mutex
	sseSubs map[chan store.EventRecord]struct{}
	mux     *http.ServeMux
}

func NewServer(st *store.Store, cfg Config) *Server {
	if len(cfg.HMACSecret) == 0 {
		cfg.HMACSecret = []byte("flowweaver-dev-insecure-default-change-me")
	}
	client := security.NewSafeHTTPClient(15*time.Second, cfg.AllowLocalTargets)
	br := breaker.NewManager(st)
	ap := approval.NewManager(cfg.HMACSecret, st)
	sim := simulator.NewReceiver(cfg.HMACSecret)

	srv := &Server{
		store:       st,
		breaker:     br,
		approval:    ap,
		sim:         sim,
		httpClient:  client,
		rateLimiter: security.NewRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
		cfg:         cfg,
		startedAt:   time.Now().UTC(),
		sseSubs:     make(map[chan store.EventRecord]struct{}),
		mux:         http.NewServeMux(),
	}
	srv.dlq = dlq.NewReplayer(st, br, client, cfg.HMACSecret, cfg.AllowLocalTargets, srv.publishSSE)
	srv.routes()
	return srv
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func (s *Server) Simulator() *simulator.Receiver {
	return s.sim
}

func (s *Server) DLQReplayer() *dlq.Replayer {
	return s.dlq
}

func (s *Server) publishSSE(evt store.EventRecord) {
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	for ch := range s.sseSubs {
		select {
		case ch <- evt:
		default:
		}
	}
}

func (s *Server) recordAndPublish(ctx context.Context, evt store.EventRecord, now time.Time) {
	id, err := s.store.AppendEvent(ctx, evt, now)
	if err == nil {
		evt.ID = id
		evt.CreatedAt = now.Unix()
		s.publishSSE(evt)
	}
}

func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.AdminToken == "" {
			next(w, r)
			return
		}
		tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if tok == "" {
			tok = strings.TrimSpace(r.Header.Get("X-FlowWeaver-Admin-Token"))
		}
		if len(tok) != len(s.cfg.AdminToken) || subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AdminToken)) != 1 {
			writeJSONError(w, http.StatusUnauthorized, "ADMIN_AUTH_REQUIRED", "valid FLOWWEAVER_ADMIN_TOKEN bearer token is required")
			return
		}
		next(w, r)
	}
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("POST /ingest/{slug}", s.handleIngest)

	s.mux.HandleFunc("GET /api/summary", s.handleSummary)
	s.mux.HandleFunc("GET /api/workflows", s.handleListWorkflows)
	s.mux.HandleFunc("POST /api/workflows", s.requireAdmin(s.handleUpsertWorkflow))
	s.mux.HandleFunc("DELETE /api/workflows/{slug}", s.requireAdmin(s.handleDeleteWorkflow))
	s.mux.HandleFunc("POST /api/workflows/{slug}/breaker", s.requireAdmin(s.handleForceBreaker))
	s.mux.HandleFunc("POST /api/spend/report", s.requireAdmin(s.handleReportSpend))

	s.mux.HandleFunc("GET /api/dlq", s.handleListDLQ)
	s.mux.HandleFunc("GET /api/dlq/{id}", s.handleGetDLQ)
	s.mux.HandleFunc("POST /api/dlq/{id}/patch", s.requireAdmin(s.handlePatchDLQ))
	s.mux.HandleFunc("POST /api/dlq/{id}/replay", s.requireAdmin(s.handleReplayDLQ))
	s.mux.HandleFunc("POST /api/dlq/{id}/dismiss", s.requireAdmin(s.handleDismissDLQ))
	s.mux.HandleFunc("POST /api/dlq/replay-batch", s.requireAdmin(s.handleReplayBatchDLQ))

	s.mux.HandleFunc("GET /api/approvals", s.handleListApprovals)
	s.mux.HandleFunc("GET /api/approvals/{id}/decide", s.handleDecideApproval)
	s.mux.HandleFunc("POST /api/approvals/{id}/decide", s.handleDecideApproval)

	s.mux.HandleFunc("GET /api/events", s.handleListEvents)
	s.mux.HandleFunc("GET /api/events/stream", s.handleEventStream)

	s.mux.HandleFunc("GET /api/sim/mode", s.handleGetSimMode)
	s.mux.HandleFunc("POST /api/sim/mode", s.requireAdmin(s.handleSetSimMode))
	s.mux.HandleFunc("POST /api/sim/trigger", s.requireAdmin(s.handleSimTrigger))

	s.mux.Handle("/sim/n8n/", s.sim)
	s.mux.Handle("/", ui.Handler())
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{
		"error":   code,
		"message": msg,
	})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func extractEventID(body []byte, r *http.Request, fallbackKey string) string {
	if h := strings.TrimSpace(r.Header.Get("X-Event-Id")); h != "" {
		return h
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err == nil {
		for _, k := range []string{"event_id", "id", "eventId"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	if len(fallbackKey) >= 12 {
		return "evt_" + fallbackKey[:12]
	}
	return "evt_" + fallbackKey
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":              "ok",
		"uptime_seconds":      int64(time.Since(s.startedAt).Seconds()),
		"sim_mode":            s.sim.Mode(),
		"allow_local_targets": s.cfg.AllowLocalTargets,
	})
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	started := time.Now()
	slug := r.PathValue("slug")

	if err := security.ValidateSlug(slug); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_SLUG", err.Error())
		return
	}

	if !s.rateLimiter.Allow(slug+":"+clientIP(r), now) {
		writeJSONError(w, http.StatusTooManyRequests, "RATE_LIMITED", "inbound rate limit exceeded for workflow")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, security.MaxInboundBodyBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body exceeds 512 KB limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "READ_BODY_ERROR", "failed to read request body")
		return
	}
	if len(bytes.TrimSpace(rawBody)) == 0 {
		writeJSONError(w, http.StatusBadRequest, "EMPTY_PAYLOAD", "request body cannot be empty")
		return
	}

	wf, err := s.store.GetWorkflow(r.Context(), slug)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "WORKFLOW_NOT_FOUND", "no workflow registered for slug")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}

	reqHash := security.HashPayload(slug, rawBody)
	idemKey := strings.TrimSpace(r.Header.Get("X-Idempotency-Key"))
	if len(idemKey) > 256 {
		writeJSONError(w, http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY", "X-Idempotency-Key exceeds 256 characters")
		return
	}
	if idemKey == "" {
		idemKey = reqHash
	}
	eventID := extractEventID(rawBody, r, idemKey)

	staleTimeout := wf.TimeoutMS/1000 + 30
	lockRes, err := s.store.AcquireIdempotencyLock(r.Context(), slug, idemKey, reqHash, wf.DedupTTLSeconds, staleTimeout, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "IDEMPOTENCY_ERROR", err.Error())
		return
	}

	switch lockRes.Outcome {
	case store.LockPayloadMismatch:
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      "PAYLOAD_MISMATCH",
			HTTPStatus:   http.StatusUnprocessableEntity,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       "idempotency key reused with a different canonical body hash",
		}, now)
		writeJSONError(w, http.StatusUnprocessableEntity, "IDEMPOTENCY_PAYLOAD_MISMATCH", "X-Idempotency-Key was already used with a different payload")
		return

	case store.LockInFlight:
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      "IN_FLIGHT_DEDUP",
			HTTPStatus:   http.StatusConflict,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       "concurrent identical request suppressed while initial execution is in flight",
		}, now)
		w.Header().Set("X-FlowWeaver-Dedup", "in-flight")
		writeJSONError(w, http.StatusConflict, "IN_FLIGHT_DEDUP", "identical request is currently executing")
		return

	case store.LockHit:
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      "DUPLICATE_SUPPRESSED",
			HTTPStatus:   lockRes.Existing.ResponseStatus,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       fmt.Sprintf("duplicate suppressed (hit #%d, $%.4f saved)", lockRes.Existing.DedupHits, float64(wf.EstimatedCostMicroUSD)/1_000_000),
		}, now)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-FlowWeaver-Dedup", "hit")
		w.Header().Set("X-FlowWeaver-Status", "DUPLICATE_SUPPRESSED")
		status := lockRes.Existing.ResponseStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(lockRes.Existing.ResponseBody))
		return
	}

	// LockAcquired: prepare redacted headers and evaluate circuit breaker + approvals.
	redacted := security.RedactHeaders(r.Header)
	headersBytes, _ := json.Marshal(redacted)
	headersJSON := string(headersBytes)

	dec, err := s.breaker.Evaluate(r.Context(), slug, wf.EstimatedCostMicroUSD, now)
	if err != nil {
		_ = s.store.ReleaseIdempotencyKey(r.Context(), slug, idemKey)
		writeJSONError(w, http.StatusInternalServerError, "BREAKER_ERROR", err.Error())
		return
	}
	if !dec.Allowed {
		dlqItem, err := s.store.CreateDLQEvent(r.Context(), store.DLQEvent{
			WorkflowSlug:    slug,
			IdemKey:         idemKey,
			EventID:         eventID,
			Status:          store.DLQHoldBudget,
			FailureReason:   "BUDGET_CIRCUIT_OPEN",
			LastError:       dec.Reason,
			OriginalPayload: string(rawBody),
			PatchedPayload:  string(rawBody),
			HeadersJSON:     headersJSON,
			AttemptCount:    0,
		}, now)
		if err != nil {
			_ = s.store.ReleaseIdempotencyKey(r.Context(), slug, idemKey)
			writeJSONError(w, http.StatusInternalServerError, "DLQ_ERROR", err.Error())
			return
		}
		respObj := map[string]any{
			"status":        "HOLD_BUDGET_EXCEEDED",
			"workflow":      slug,
			"event_id":      eventID,
			"dlq_id":        dlqItem.ID,
			"breaker_state": dec.State,
			"reason":        dec.Reason,
		}
		respBytes, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(r.Context(), slug, idemKey, store.IdemHeld, http.StatusAccepted, map[string]string{"X-FlowWeaver-Status": "HOLD_BUDGET_EXCEEDED"}, string(respBytes), now)

		outcome := "HELD_BUDGET"
		if dec.TrippedNow {
			s.recordAndPublish(r.Context(), store.EventRecord{
				WorkflowSlug: slug,
				EventID:      eventID,
				IdemKey:      idemKey,
				Outcome:      "BREAKER_TRIPPED",
				HTTPStatus:   http.StatusAccepted,
				LatencyMS:    time.Since(started).Milliseconds(),
				Detail:       dec.Reason,
			}, now)
		}
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      outcome,
			HTTPStatus:   http.StatusAccepted,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       fmt.Sprintf("webhook safely held in %s (%s)", dlqItem.ID, dec.Reason),
		}, now)

		w.Header().Set("X-FlowWeaver-Dedup", "miss")
		w.Header().Set("X-FlowWeaver-Status", "HOLD_BUDGET_EXCEEDED")
		writeJSON(w, http.StatusAccepted, respObj)
		return
	}

	// Check Human-in-the-Loop approval gate before claiming/completing any HALF_OPEN probe.
	payloadAmount := approval.ParsePayloadAmountMicroUSD(rawBody)
	needsApproval := wf.RequireHumanApproval || (wf.ApprovalThresholdMicroUSD > 0 && payloadAmount >= wf.ApprovalThresholdMicroUSD)
	if needsApproval {
		if dec.IsHalfOpenProbe {
			// Release probe lock without closing the breaker; real forward happens upon approval.
			_ = s.store.SetBreakerState(r.Context(), slug, store.BreakerHalfOpen, wf.BreakerOpenedAt, false, now)
		}
		reason := "workflow requires human approval"
		if !wf.RequireHumanApproval && payloadAmount >= wf.ApprovalThresholdMicroUSD {
			reason = fmt.Sprintf("payload amount $%.2f exceeds threshold $%.2f", float64(payloadAmount)/1_000_000, float64(wf.ApprovalThresholdMicroUSD)/1_000_000)
		}
		aprReq, err := s.store.CreateApprovalRequest(r.Context(), store.ApprovalRequest{
			WorkflowSlug:          slug,
			IdemKey:               idemKey,
			EventID:               eventID,
			Status:                store.ApprovalPending,
			Reason:                reason,
			PayloadJSON:           string(rawBody),
			HeadersJSON:           headersJSON,
			EstimatedCostMicroUSD: wf.EstimatedCostMicroUSD,
			ExpiresAt:             now.Add(24 * time.Hour).Unix(),
		}, now)
		if err != nil {
			_ = s.store.ReleaseIdempotencyKey(r.Context(), slug, idemKey)
			writeJSONError(w, http.StatusInternalServerError, "APPROVAL_ERROR", err.Error())
			return
		}
		s.approval.AttachTokens(aprReq)
		respObj := map[string]any{
			"status":      "AWAITING_APPROVAL",
			"workflow":    slug,
			"event_id":    eventID,
			"approval_id": aprReq.ID,
			"reason":      reason,
			"expires_at":  aprReq.ExpiresAt,
			"approve_url": fmt.Sprintf("/api/approvals/%s/decide?token=%s", aprReq.ID, aprReq.ApproveToken),
			"reject_url":  fmt.Sprintf("/api/approvals/%s/decide?token=%s", aprReq.ID, aprReq.RejectToken),
		}
		respBytes, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(r.Context(), slug, idemKey, store.IdemAwaitingApproval, http.StatusAccepted, map[string]string{"X-FlowWeaver-Status": "AWAITING_APPROVAL"}, string(respBytes), now)
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      "AWAITING_APPROVAL",
			HTTPStatus:   http.StatusAccepted,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       fmt.Sprintf("parked in approval queue %s (%s)", aprReq.ID, reason),
		}, now)

		w.Header().Set("X-FlowWeaver-Dedup", "miss")
		w.Header().Set("X-FlowWeaver-Status", "AWAITING_APPROVAL")
		writeJSON(w, http.StatusAccepted, respObj)
		return
	}

	// Forward live payload to downstream n8n target.
	status, respObj, err := s.forwardAndTrack(r.Context(), wf, idemKey, eventID, rawBody, headersJSON, dec.IsHalfOpenProbe, r.Header.Get("X-Sim-Fault"), "FORWARDED", now, started)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "FORWARD_FAILED", err.Error())
		return
	}
	w.Header().Set("X-FlowWeaver-Dedup", "miss")
	if status >= 200 && status < 300 {
		w.Header().Set("X-FlowWeaver-Status", "FORWARDED")
	} else {
		w.Header().Set("X-FlowWeaver-Status", "DLQ_CAPTURED")
	}
	writeJSON(w, status, respObj)
}

func (s *Server) forwardAndTrack(
	ctx context.Context,
	wf *store.Workflow,
	idemKey, eventID string,
	rawBody []byte,
	headersJSON string,
	isHalfOpenProbe bool,
	simFaultHeader string,
	successOutcome string,
	now, started time.Time,
) (int, map[string]any, error) {
	if _, err := security.ValidateTargetURL(wf.TargetURL, s.cfg.AllowLocalTargets, security.DefaultLookupIP); err != nil {
		if isHalfOpenProbe {
			_ = s.breaker.CompleteProbe(ctx, wf.Slug, false, now)
		}
		_ = s.store.ReleaseIdempotencyKey(ctx, wf.Slug, idemKey)
		return 0, nil, err
	}

	ledgerID, err := s.store.RecordSpend(ctx, wf.Slug, eventID, wf.EstimatedCostMicroUSD, store.SpendReserved, "gateway_estimate", now)
	if err != nil {
		if isHalfOpenProbe {
			_ = s.breaker.CompleteProbe(ctx, wf.Slug, false, now)
		}
		_ = s.store.ReleaseIdempotencyKey(ctx, wf.Slug, idemKey)
		return 0, nil, err
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(wf.TimeoutMS)*time.Millisecond)
	defer cancel()

	fwdReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, wf.TargetURL, bytes.NewReader(rawBody))
	if err != nil {
		_ = s.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
		if isHalfOpenProbe {
			_ = s.breaker.CompleteProbe(ctx, wf.Slug, false, now)
		}
		_ = s.store.ReleaseIdempotencyKey(ctx, wf.Slug, idemKey)
		return 0, nil, err
	}

	fwdReq.Header.Set("Content-Type", "application/json")
	fwdReq.Header.Set("X-FlowWeaver-Sig", security.SignPayload(s.cfg.HMACSecret, now.Unix(), rawBody))
	fwdReq.Header.Set("X-FlowWeaver-Event-Id", eventID)
	fwdReq.Header.Set("X-FlowWeaver-Idempotency-Key", idemKey)
	fwdReq.Header.Set("X-FlowWeaver-Workflow", wf.Slug)
	for k, v := range security.ParseSafeHeadersJSON(headersJSON) {
		fwdReq.Header.Set(k, v)
	}
	if simFaultHeader != "" {
		fwdReq.Header.Set("X-Sim-Fault", simFaultHeader)
	}

	resp, err := s.httpClient.Do(fwdReq)
	latencyMS := time.Since(started).Milliseconds()

	if err != nil {
		_ = s.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
		if isHalfOpenProbe {
			_ = s.breaker.CompleteProbe(ctx, wf.Slug, false, time.Now().UTC())
		}
		dlqItem, _ := s.store.CreateDLQEvent(ctx, store.DLQEvent{
			WorkflowSlug:    wf.Slug,
			IdemKey:         idemKey,
			EventID:         eventID,
			Status:          store.DLQPending,
			FailureReason:   "DOWNSTREAM_TRANSPORT_ERROR",
			LastHTTPStatus:  0,
			LastError:       err.Error(),
			OriginalPayload: string(rawBody),
			PatchedPayload:  string(rawBody),
			HeadersJSON:     headersJSON,
			AttemptCount:    1,
		}, time.Now().UTC())
		dlqID := ""
		if dlqItem != nil {
			dlqID = dlqItem.ID
		}
		respObj := map[string]any{
			"status":   "DLQ_CAPTURED",
			"workflow": wf.Slug,
			"event_id": eventID,
			"dlq_id":   dlqID,
			"error":    err.Error(),
		}
		rb, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(ctx, wf.Slug, idemKey, store.IdemFailedDLQ, http.StatusBadGateway, map[string]string{"X-FlowWeaver-Status": "DLQ_CAPTURED"}, string(rb), time.Now().UTC())
		s.recordAndPublish(ctx, store.EventRecord{
			WorkflowSlug: wf.Slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      "DLQ_CAPTURED",
			HTTPStatus:   http.StatusBadGateway,
			LatencyMS:    latencyMS,
			Detail:       fmt.Sprintf("captured in DLQ %s (%v)", dlqID, err),
		}, time.Now().UTC())
		return http.StatusBadGateway, respObj, nil
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	respBodyStr := string(respBytes)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_ = s.store.UpdateSpendStatus(ctx, ledgerID, store.SpendCommitted, nil)
		if isHalfOpenProbe {
			_ = s.breaker.CompleteProbe(ctx, wf.Slug, true, time.Now().UTC())
		}
		var downstream any
		if json.Unmarshal(respBytes, &downstream) != nil {
			downstream = respBodyStr
		}
		respObj := map[string]any{
			"status":            "FORWARDED",
			"workflow":          wf.Slug,
			"event_id":          eventID,
			"idem_key":          idemKey,
			"downstream_status": resp.StatusCode,
			"downstream":        downstream,
		}
		rb, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(ctx, wf.Slug, idemKey, store.IdemSucceeded, http.StatusOK, map[string]string{"X-FlowWeaver-Status": "FORWARDED"}, string(rb), time.Now().UTC())
		if successOutcome == "" {
			successOutcome = "FORWARDED"
		}
		s.recordAndPublish(ctx, store.EventRecord{
			WorkflowSlug: wf.Slug,
			EventID:      eventID,
			IdemKey:      idemKey,
			Outcome:      successOutcome,
			HTTPStatus:   resp.StatusCode,
			LatencyMS:    latencyMS,
			CostMicroUSD: wf.EstimatedCostMicroUSD,
			Detail:       fmt.Sprintf("forwarded cleanly to n8n (%d in %dms)", resp.StatusCode, latencyMS),
		}, time.Now().UTC())
		return http.StatusOK, respObj, nil
	}

	// Downstream 4xx/5xx -> refund estimate and capture to DLQ.
	_ = s.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
	if isHalfOpenProbe {
		_ = s.breaker.CompleteProbe(ctx, wf.Slug, false, time.Now().UTC())
	}
	errMsg := fmt.Sprintf("downstream HTTP %d: %s", resp.StatusCode, respBodyStr)
	if len(errMsg) > 300 {
		errMsg = errMsg[:300] + "..."
	}
	dlqItem, _ := s.store.CreateDLQEvent(ctx, store.DLQEvent{
		WorkflowSlug:    wf.Slug,
		IdemKey:         idemKey,
		EventID:         eventID,
		Status:          store.DLQPending,
		FailureReason:   fmt.Sprintf("DOWNSTREAM_HTTP_%d", resp.StatusCode),
		LastHTTPStatus:  resp.StatusCode,
		LastError:       errMsg,
		OriginalPayload: string(rawBody),
		PatchedPayload:  string(rawBody),
		HeadersJSON:     headersJSON,
		AttemptCount:    1,
	}, time.Now().UTC())
	dlqID := ""
	if dlqItem != nil {
		dlqID = dlqItem.ID
	}
	respObj := map[string]any{
		"status":            "DLQ_CAPTURED",
		"workflow":          wf.Slug,
		"event_id":          eventID,
		"dlq_id":            dlqID,
		"downstream_status": resp.StatusCode,
		"error":             errMsg,
	}
	rb, _ := json.Marshal(respObj)
	_ = s.store.CompleteIdempotencyKey(ctx, wf.Slug, idemKey, store.IdemFailedDLQ, http.StatusBadGateway, map[string]string{"X-FlowWeaver-Status": "DLQ_CAPTURED"}, string(rb), time.Now().UTC())
	s.recordAndPublish(ctx, store.EventRecord{
		WorkflowSlug: wf.Slug,
		EventID:      eventID,
		IdemKey:      idemKey,
		Outcome:      "DLQ_CAPTURED",
		HTTPStatus:   resp.StatusCode,
		LatencyMS:    latencyMS,
		Detail:       fmt.Sprintf("captured in DLQ %s (%s)", dlqID, errMsg),
	}, time.Now().UTC())
	return http.StatusBadGateway, respObj, nil
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	summary, err := s.store.GetDashboardSummary(r.Context(), time.Now().UTC())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"summary":             summary,
		"sim_mode":            s.sim.Mode(),
		"sim_received_count":  s.sim.ReceivedCount(),
		"allow_local_targets": s.cfg.AllowLocalTargets,
		"admin_auth_required": s.cfg.AdminToken != "",
	})
}

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	wfs, err := s.store.ListWorkflows(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workflows": wfs})
}

func (s *Server) handleUpsertWorkflow(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slug                   string  `json:"slug"`
		Name                   string  `json:"name"`
		TargetURL              string  `json:"target_url"`
		HourlyCapUSD           float64 `json:"hourly_cap_usd"`
		DailyCapUSD            float64 `json:"daily_cap_usd"`
		EstimatedCostUSD       float64 `json:"estimated_cost_usd"`
		RequireHumanApproval   bool    `json:"require_human_approval"`
		ApprovalThresholdUSD   float64 `json:"approval_threshold_usd"`
		DedupTTLSeconds        int64   `json:"dedup_ttl_seconds"`
		TimeoutMS              int64   `json:"timeout_ms"`
		BreakerCooldownSeconds int64   `json:"breaker_cooldown_seconds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid workflow JSON body")
		return
	}
	if err := security.ValidateSlug(in.Slug); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_SLUG", err.Error())
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		in.Name = in.Slug
	}
	if _, err := security.ValidateTargetURL(in.TargetURL, s.cfg.AllowLocalTargets, security.DefaultLookupIP); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_TARGET_URL", err.Error())
		return
	}

	hourlyMicro, err := security.USDToMicroUSD(in.HourlyCapUSD)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_HOURLY_CAP", err.Error())
		return
	}
	dailyMicro, err := security.USDToMicroUSD(in.DailyCapUSD)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_DAILY_CAP", err.Error())
		return
	}
	estMicro, err := security.USDToMicroUSD(in.EstimatedCostUSD)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_ESTIMATED_COST", err.Error())
		return
	}
	threshMicro, err := security.USDToMicroUSD(in.ApprovalThresholdUSD)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_APPROVAL_THRESHOLD", err.Error())
		return
	}
	if hourlyMicro <= 0 {
		hourlyMicro = 5_000_000
	}
	if dailyMicro <= 0 {
		dailyMicro = 25_000_000
	}
	if estMicro <= 0 {
		estMicro = 20_000
	}
	if dailyMicro < hourlyMicro {
		writeJSONError(w, http.StatusBadRequest, "INVALID_BUDGET_CAPS", "daily_cap_usd must be greater than or equal to hourly_cap_usd")
		return
	}
	if estMicro > hourlyMicro {
		writeJSONError(w, http.StatusBadRequest, "INVALID_BUDGET_CAPS", "estimated_cost_usd cannot exceed hourly_cap_usd")
		return
	}

	wf := store.Workflow{
		Slug:                      in.Slug,
		Name:                      strings.TrimSpace(in.Name),
		TargetURL:                 strings.TrimSpace(in.TargetURL),
		HourlyCapMicroUSD:         hourlyMicro,
		DailyCapMicroUSD:          dailyMicro,
		EstimatedCostMicroUSD:     estMicro,
		RequireHumanApproval:      in.RequireHumanApproval,
		ApprovalThresholdMicroUSD: threshMicro,
		DedupTTLSeconds:           in.DedupTTLSeconds,
		TimeoutMS:                 in.TimeoutMS,
		BreakerCooldownSeconds:    in.BreakerCooldownSeconds,
	}

	if err := s.store.UpsertWorkflow(r.Context(), wf, time.Now().UTC()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	saved, _ := s.store.GetWorkflow(r.Context(), wf.Slug)
	writeJSON(w, http.StatusOK, map[string]any{"workflow": saved})
}

func (s *Server) handleDeleteWorkflow(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if err := security.ValidateSlug(slug); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_SLUG", err.Error())
		return
	}
	if err := s.store.DeleteWorkflow(r.Context(), slug); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "WORKFLOW_NOT_FOUND", "workflow not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": slug})
}

func (s *Server) handleForceBreaker(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	var in struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid request body")
		return
	}
	now := time.Now().UTC()
	if err := s.breaker.ForceState(r.Context(), slug, strings.ToUpper(strings.TrimSpace(in.State)), now); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "WORKFLOW_NOT_FOUND", "workflow not found")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "INVALID_STATE", err.Error())
		return
	}
	outcome := "BREAKER_RESET"
	if strings.ToUpper(in.State) == store.BreakerOpen {
		outcome = "BREAKER_TRIPPED"
	}
	s.recordAndPublish(r.Context(), store.EventRecord{
		WorkflowSlug: slug,
		EventID:      "ops_manual",
		IdemKey:      "ops_manual",
		Outcome:      outcome,
		HTTPStatus:   http.StatusOK,
		Detail:       fmt.Sprintf("operator set breaker to %s", strings.ToUpper(in.State)),
	}, now)
	wf, _ := s.store.GetWorkflow(r.Context(), slug)
	writeJSON(w, http.StatusOK, map[string]any{"workflow": wf})
}

func (s *Server) handleReportSpend(w http.ResponseWriter, r *http.Request) {
	var in struct {
		WorkflowSlug       string  `json:"workflow_slug"`
		EventID            string  `json:"event_id"`
		ActualCostUSD      float64 `json:"actual_cost_usd"`
		ActualCostMicroUSD int64   `json:"actual_cost_micro_usd"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid spend callback JSON")
		return
	}
	if err := security.ValidateSlug(in.WorkflowSlug); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_SLUG", err.Error())
		return
	}
	micro := in.ActualCostMicroUSD
	if micro <= 0 && in.ActualCostUSD > 0 {
		converted, cerr := security.USDToMicroUSD(in.ActualCostUSD)
		if cerr != nil {
			writeJSONError(w, http.StatusBadRequest, "INVALID_COST", cerr.Error())
			return
		}
		micro = converted
	}
	if micro < 0 {
		writeJSONError(w, http.StatusBadRequest, "INVALID_COST", "cost must be non-negative")
		return
	}
	if err := s.store.AdjustSpendByEvent(r.Context(), in.WorkflowSlug, in.EventID, micro, time.Now().UTC()); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "recorded_micro_usd": micro})
}

func (s *Server) handleListDLQ(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	wf := r.URL.Query().Get("workflow")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.ListDLQEvents(r.Context(), status, wf, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	if items == nil {
		items = []store.DLQEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleGetDLQ(w http.ResponseWriter, r *http.Request) {
	item, err := s.store.GetDLQEvent(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "DLQ item not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": item})
}

func (s *Server) handlePatchDLQ(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		PatchedPayload string `json:"patched_payload"`
		Actor          string `json:"actor"`
		Note           string `json:"note"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, security.MaxInboundBodyBytes)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid patch request JSON")
		return
	}
	updated, err := s.dlq.PatchAndSave(r.Context(), id, in.PatchedPayload, in.Actor, in.Note)
	if err != nil {
		if errors.Is(err, dlq.ErrInvalidPatchJSON) {
			writeJSONError(w, http.StatusBadRequest, "INVALID_PATCH_JSON", err.Error())
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "DLQ item not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"item": updated})
}

func (s *Server) handleReplayDLQ(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		BypassBreaker  bool   `json:"bypass_breaker"`
		PatchedPayload string `json:"patched_payload"`
		Note           string `json:"note"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, security.MaxInboundBodyBytes)).Decode(&in)
	}
	if strings.TrimSpace(in.PatchedPayload) != "" {
		if _, err := s.dlq.PatchAndSave(r.Context(), id, in.PatchedPayload, "operator", in.Note); err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSONError(w, status, "PATCH_FAILED", err.Error())
			return
		}
	}

	res, err := s.dlq.ReplayOne(r.Context(), id, in.BypassBreaker)
	if err != nil && res == nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		} else if errors.Is(err, dlq.ErrAlreadyResolved) {
			status = http.StatusConflict
		}
		writeJSONError(w, status, "REPLAY_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res})
}

func (s *Server) handleReplayBatchDLQ(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs           []string `json:"ids"`
		Status        string   `json:"status"`
		BypassBreaker bool     `json:"bypass_breaker"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&in)
	}
	batch, err := s.dlq.ReplayBatch(r.Context(), in.IDs, in.Status, in.BypassBreaker)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "BATCH_REPLAY_ERROR", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batch": batch})
}

func (s *Server) handleDismissDLQ(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	now := time.Now().UTC()
	evt, err := s.store.GetDLQEvent(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "DLQ item not found")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	if err := s.store.DismissDLQEvent(r.Context(), id, now); err != nil {
		writeJSONError(w, http.StatusConflict, "DISMISS_ERROR", err.Error())
		return
	}
	_ = s.store.CompleteIdempotencyKey(r.Context(), evt.WorkflowSlug, evt.IdemKey, store.IdemHeld, http.StatusGone, map[string]string{"X-FlowWeaver-Status": "DLQ_DISMISSED"}, `{"status":"DLQ_DISMISSED"}`, now)
	s.recordAndPublish(r.Context(), store.EventRecord{
		WorkflowSlug: evt.WorkflowSlug,
		EventID:      evt.EventID,
		IdemKey:      evt.IdemKey,
		Outcome:      "REJECTED",
		HTTPStatus:   http.StatusOK,
		Detail:       fmt.Sprintf("operator dismissed DLQ item %s", id),
	}, now)
	updated, _ := s.store.GetDLQEvent(r.Context(), id)
	writeJSON(w, http.StatusOK, map[string]any{"item": updated})
}

func (s *Server) handleListApprovals(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := s.store.ListApprovalRequests(r.Context(), status, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	if items == nil {
		items = []store.ApprovalRequest{}
	}
	for i := range items {
		s.approval.AttachTokens(&items[i])
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleDecideApproval(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	started := time.Now()
	id := r.PathValue("id")
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	decidedBy := strings.TrimSpace(r.URL.Query().Get("decided_by"))

	if token == "" && r.Method == http.MethodPost {
		var in struct {
			Token     string `json:"token"`
			DecidedBy string `json:"decided_by"`
		}
		_ = json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&in)
		token = strings.TrimSpace(in.Token)
		if decidedBy == "" {
			decidedBy = strings.TrimSpace(in.DecidedBy)
		}
	}

	if token == "" {
		writeJSONError(w, http.StatusUnauthorized, "MISSING_TOKEN", "signed approval token is required")
		return
	}

	updated, action, err := s.approval.VerifyAndConsume(r.Context(), token, decidedBy, now)
	if err != nil {
		switch {
		case errors.Is(err, approval.ErrInvalidToken) || errors.Is(err, approval.ErrInvalidAction):
			writeJSONError(w, http.StatusUnauthorized, "INVALID_APPROVAL_TOKEN", err.Error())
		case errors.Is(err, approval.ErrExpiredToken):
			writeJSONError(w, http.StatusGone, "APPROVAL_EXPIRED", err.Error())
		case errors.Is(err, approval.ErrAlreadyConsumed):
			writeJSONError(w, http.StatusConflict, "APPROVAL_ALREADY_CONSUMED", err.Error())
		case errors.Is(err, store.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "NOT_FOUND", "approval request not found")
		default:
			writeJSONError(w, http.StatusInternalServerError, "APPROVAL_ERROR", err.Error())
		}
		return
	}
	if updated.ID != id {
		writeJSONError(w, http.StatusUnauthorized, "TOKEN_ID_MISMATCH", "token does not match requested approval id")
		return
	}

	if action == approval.ActionReject {
		respObj := map[string]any{
			"status":      "REJECTED",
			"approval_id": updated.ID,
			"workflow":    updated.WorkflowSlug,
			"event_id":    updated.EventID,
			"decided_by":  updated.DecidedBy,
		}
		rb, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(r.Context(), updated.WorkflowSlug, updated.IdemKey, store.IdemHeld, http.StatusForbidden, map[string]string{"X-FlowWeaver-Status": "REJECTED"}, string(rb), now)
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: updated.WorkflowSlug,
			EventID:      updated.EventID,
			IdemKey:      updated.IdemKey,
			Outcome:      "REJECTED",
			HTTPStatus:   http.StatusOK,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       fmt.Sprintf("human rejected %s by %s", updated.ID, updated.DecidedBy),
		}, now)
		writeJSON(w, http.StatusOK, map[string]any{"approval": updated, "action": action})
		return
	}

	wf, err := s.store.GetWorkflow(r.Context(), updated.WorkflowSlug)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}

	dec, err := s.breaker.Evaluate(r.Context(), wf.Slug, wf.EstimatedCostMicroUSD, now)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "BREAKER_ERROR", err.Error())
		return
	}
	if !dec.Allowed {
		dlqItem, _ := s.store.CreateDLQEvent(r.Context(), store.DLQEvent{
			WorkflowSlug:    wf.Slug,
			IdemKey:         updated.IdemKey,
			EventID:         updated.EventID,
			Status:          store.DLQHoldBudget,
			FailureReason:   "BUDGET_CIRCUIT_OPEN",
			LastError:       dec.Reason,
			OriginalPayload: updated.PayloadJSON,
			PatchedPayload:  updated.PayloadJSON,
			HeadersJSON:     updated.HeadersJSON,
			AttemptCount:    0,
		}, now)
		dlqID := ""
		if dlqItem != nil {
			dlqID = dlqItem.ID
		}
		respObj := map[string]any{
			"status":        "HOLD_BUDGET_EXCEEDED",
			"workflow":      wf.Slug,
			"event_id":      updated.EventID,
			"dlq_id":        dlqID,
			"breaker_state": dec.State,
			"reason":        dec.Reason,
		}
		rb, _ := json.Marshal(respObj)
		_ = s.store.CompleteIdempotencyKey(r.Context(), wf.Slug, updated.IdemKey, store.IdemHeld, http.StatusAccepted, map[string]string{"X-FlowWeaver-Status": "HOLD_BUDGET_EXCEEDED"}, string(rb), now)
		s.recordAndPublish(r.Context(), store.EventRecord{
			WorkflowSlug: wf.Slug,
			EventID:      updated.EventID,
			IdemKey:      updated.IdemKey,
			Outcome:      "HELD_BUDGET",
			HTTPStatus:   http.StatusAccepted,
			LatencyMS:    time.Since(started).Milliseconds(),
			Detail:       fmt.Sprintf("approved %s held in %s (%s)", updated.ID, dlqID, dec.Reason),
		}, now)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"approval":   updated,
			"action":     action,
			"forwarding": respObj,
		})
		return
	}

	_, fwdObj, fwdErr := s.forwardAndTrack(r.Context(), wf, updated.IdemKey, updated.EventID, []byte(updated.PayloadJSON), updated.HeadersJSON, dec.IsHalfOpenProbe, "", "APPROVED_FORWARDED", now, started)
	if fwdErr != nil {
		writeJSONError(w, http.StatusBadGateway, "FORWARD_FAILED", fwdErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approval":   updated,
		"action":     action,
		"forwarding": fwdObj,
	})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	wf := r.URL.Query().Get("workflow")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.store.ListEvents(r.Context(), wf, limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "DB_ERROR", err.Error())
		return
	}
	if events == nil {
		events = []store.EventRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleEventStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSONError(w, http.StatusInternalServerError, "STREAM_UNSUPPORTED", "streaming unsupported")
		return
	}
	// Clear per-request write deadline so SSE stays connected beyond http.Server.WriteTimeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	s.sseMu.Lock()
	if len(s.sseSubs) >= 64 {
		s.sseMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "TOO_MANY_STREAMS", "SSE subscriber limit reached")
		return
	}
	ch := make(chan store.EventRecord, 32)
	s.sseSubs[ch] = struct{}{}
	s.sseMu.Unlock()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	defer func() {
		s.sseMu.Lock()
		delete(s.sseSubs, ch)
		s.sseMu.Unlock()
	}()

	_, _ = fmt.Fprintf(w, "event: ready\ndata: {\"status\":\"connected\"}\n\n")
	flusher.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			_, _ = fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		case evt := <-ch:
			b, err := json.Marshal(evt)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "event: telemetry\ndata: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (s *Server) handleGetSimMode(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"mode":           s.sim.Mode(),
		"received_count": s.sim.ReceivedCount(),
	})
}

func (s *Server) handleSetSimMode(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid mode JSON")
		return
	}
	if !s.sim.SetMode(strings.TrimSpace(in.Mode)) {
		writeJSONError(w, http.StatusBadRequest, "INVALID_MODE", "mode must be healthy, fail_503, rate_limit_429, or slow_timeout")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"mode": s.sim.Mode()})
}

// handleSimTrigger invokes the real ingest pipeline via internal HTTP request/recorder so operators can test scenarios in 1 click.
func (s *Server) handleSimTrigger(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Scenario     string `json:"scenario"`
		WorkflowSlug string `json:"workflow_slug"`
		IdemKey      string `json:"idem_key"`
		Payload      string `json:"payload"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, security.MaxInboundBodyBytes)).Decode(&in); err != nil {
		writeJSONError(w, http.StatusBadRequest, "INVALID_JSON", "invalid simulator trigger JSON")
		return
	}

	type simCall struct {
		slug    string
		idemKey string
		body    string
		fault   string
	}

	var calls []simCall
	nonceSuffix, _ := store.NewRandomHex(3)

	switch in.Scenario {
	case "duplicate_storm":
		slug := in.WorkflowSlug
		if slug == "" {
			slug = "stripe-order-sync"
		}
		key := in.IdemKey
		if key == "" {
			key = "evt_storm_" + nonceSuffix
		}
		payload := fmt.Sprintf(`{"event_id":"%s","customer":"acme-corp","amount_usd":129.00,"currency":"USD"}`, key)
		for i := 0; i < 4; i++ {
			calls = append(calls, simCall{slug: slug, idemKey: key, body: payload})
		}

	case "bad_currency_dlq":
		key := "evt_badcur_" + nonceSuffix
		calls = append(calls, simCall{
			slug:    "stripe-order-sync",
			idemKey: key,
			body:    fmt.Sprintf(`{"event_id":"%s","customer":"globex","amount_usd":240.00,"currency":"INVALID"}`, key),
		})

	case "fail_503_dlq":
		slug := in.WorkflowSlug
		if slug == "" {
			slug = "stripe-order-sync"
		}
		key := "evt_503_" + nonceSuffix
		calls = append(calls, simCall{
			slug:    slug,
			idemKey: key,
			body:    fmt.Sprintf(`{"event_id":"%s","customer":"initech","amount_usd":89.50,"currency":"USD"}`, key),
			fault:   simulator.ModeFail503,
		})

	case "trip_breaker":
		for i := 1; i <= 4; i++ {
			key := fmt.Sprintf("evt_ai_%s_%d", nonceSuffix, i)
			calls = append(calls, simCall{
				slug:    "ai-ticket-triage",
				idemKey: key,
				body:    fmt.Sprintf(`{"event_id":"%s","ticket_id":"T-%d","priority":"high","summary":"Invoice mismatch on renewal"}`, key, 100+i),
			})
		}

	case "high_value_approval":
		key := "evt_refund_" + nonceSuffix
		calls = append(calls, simCall{
			slug:    "high-value-refund",
			idemKey: key,
			body:    fmt.Sprintf(`{"event_id":"%s","order_id":"ORD-8841","amount_usd":1450.00,"currency":"USD","reason":"enterprise_contract_adjustment"}`, key),
		})

	case "custom":
		slug := in.WorkflowSlug
		if slug == "" {
			slug = "stripe-order-sync"
		}
		if strings.TrimSpace(in.Payload) == "" {
			in.Payload = fmt.Sprintf(`{"event_id":"evt_custom_%s","amount_usd":49.00,"currency":"USD"}`, nonceSuffix)
		}
		calls = append(calls, simCall{slug: slug, idemKey: in.IdemKey, body: in.Payload})

	default: // "unique"
		slug := in.WorkflowSlug
		if slug == "" {
			slug = "stripe-order-sync"
		}
		key := "evt_uniq_" + nonceSuffix
		calls = append(calls, simCall{
			slug:    slug,
			idemKey: key,
			body:    fmt.Sprintf(`{"event_id":"%s","customer":"stark-ind","amount_usd":75.00,"currency":"USD"}`, key),
		})
	}

	results := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/ingest/"+c.slug, strings.NewReader(c.body))
		if err != nil {
			continue
		}
		req.SetPathValue("slug", c.slug)
		req.RemoteAddr = "127.0.0.1:1"
		req.Header.Set("Content-Type", "application/json")
		if c.idemKey != "" {
			req.Header.Set("X-Idempotency-Key", c.idemKey)
		}
		if c.fault != "" {
			req.Header.Set("X-Sim-Fault", c.fault)
		}
		rec := newResponseCapture()
		s.handleIngest(rec, req)
		var parsed any
		_ = json.Unmarshal(rec.body.Bytes(), &parsed)
		results = append(results, map[string]any{
			"status_code": rec.status,
			"dedup":       rec.header.Get("X-FlowWeaver-Dedup"),
			"fw_status":   rec.header.Get("X-FlowWeaver-Status"),
			"body":        parsed,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"scenario": in.Scenario,
		"calls":    len(results),
		"results":  results,
	})
}

type responseCapture struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func newResponseCapture() *responseCapture {
	return &responseCapture{
		header: make(http.Header),
		status: http.StatusOK,
	}
}

func (rc *responseCapture) Header() http.Header         { return rc.header }
func (rc *responseCapture) WriteHeader(code int)        { rc.status = code }
func (rc *responseCapture) Write(b []byte) (int, error) { return rc.body.Write(b) }
