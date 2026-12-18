package dlq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/alexandrmotologa/flowweaver/internal/breaker"
	"github.com/alexandrmotologa/flowweaver/internal/security"
	"github.com/alexandrmotologa/flowweaver/internal/store"
)

var (
	ErrInvalidPatchJSON = errors.New("patched payload must be valid JSON")
	ErrAlreadyResolved  = errors.New("DLQ event is already resolved")
)

type ReplayResult struct {
	DLQID      string `json:"dlq_id"`
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status"`
	LatencyMS  int64  `json:"latency_ms"`
	Error      string `json:"error,omitempty"`
	Body       string `json:"body,omitempty"`
}

type BatchReplayResult struct {
	Total     int            `json:"total"`
	Succeeded int            `json:"succeeded"`
	Failed    int            `json:"failed"`
	Blocked   int            `json:"blocked"`
	Results   []ReplayResult `json:"results"`
}

type Replayer struct {
	store             *store.Store
	breaker           *breaker.Manager
	httpClient        *http.Client
	hmacSecret        []byte
	allowLocalTargets bool
	onEvent           func(store.EventRecord)
}

func NewReplayer(st *store.Store, br *breaker.Manager, client *http.Client, hmacSecret []byte, allowLocalTargets bool, onEvent func(store.EventRecord)) *Replayer {
	cp := make([]byte, len(hmacSecret))
	copy(cp, hmacSecret)
	return &Replayer{
		store:             st,
		breaker:           br,
		httpClient:        client,
		hmacSecret:        cp,
		allowLocalTargets: allowLocalTargets,
		onEvent:           onEvent,
	}
}

func (r *Replayer) emit(evt store.EventRecord) {
	if r.onEvent != nil {
		r.onEvent(evt)
	}
}

// ValidateJSON ensures a payload string is well-formed JSON before saving to the DLQ.
func ValidateJSON(raw string) error {
	if !json.Valid([]byte(raw)) {
		return ErrInvalidPatchJSON
	}
	return nil
}

// PatchAndSave validates and persists an operator-edited JSON payload with version history.
func (r *Replayer) PatchAndSave(ctx context.Context, id, patchedPayload, actor, note string) (*store.DLQEvent, error) {
	if err := ValidateJSON(patchedPayload); err != nil {
		return nil, err
	}
	return r.store.PatchDLQPayload(ctx, id, patchedPayload, actor, note, time.Now().UTC())
}

// ReplayOne forwards a DLQ entry's patched_payload to the configured n8n target URL.
func (r *Replayer) ReplayOne(ctx context.Context, id string, bypassBreaker bool) (*ReplayResult, error) {
	now := time.Now().UTC()
	evt, err := r.store.GetDLQEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	if evt.Status == store.DLQResolved {
		return nil, ErrAlreadyResolved
	}

	wf, err := r.store.GetWorkflow(ctx, evt.WorkflowSlug)
	if err != nil {
		return nil, err
	}

	if _, err := security.ValidateTargetURL(wf.TargetURL, r.allowLocalTargets, security.DefaultLookupIP); err != nil {
		return &ReplayResult{DLQID: id, Status: "SSRF_BLOCKED", Error: err.Error()}, err
	}

	var isHalfOpenProbe bool
	if !bypassBreaker {
		dec, err := r.breaker.Evaluate(ctx, wf.Slug, wf.EstimatedCostMicroUSD, now)
		if err != nil {
			return nil, err
		}
		if !dec.Allowed {
			return &ReplayResult{
				DLQID:  id,
				Status: "BLOCKED_BY_BREAKER",
				Error:  dec.Reason,
			}, nil
		}
		isHalfOpenProbe = dec.IsHalfOpenProbe
	}

	ledgerID, err := r.store.RecordSpend(ctx, wf.Slug, evt.EventID, wf.EstimatedCostMicroUSD, store.SpendReserved, "dlq_replay", now)
	if err != nil {
		if isHalfOpenProbe {
			_ = r.breaker.CompleteProbe(ctx, wf.Slug, false, now)
		}
		return nil, err
	}

	payloadBytes := []byte(evt.PatchedPayload)
	if len(payloadBytes) == 0 {
		payloadBytes = []byte(evt.OriginalPayload)
	}

	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(wf.TimeoutMS)*time.Millisecond)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, wf.TargetURL, bytes.NewReader(payloadBytes))
	if err != nil {
		_ = r.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
		if isHalfOpenProbe {
			_ = r.breaker.CompleteProbe(ctx, wf.Slug, false, now)
		}
		return nil, err
	}

	sig := security.SignPayload(r.hmacSecret, now.Unix(), payloadBytes)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-FlowWeaver-Sig", sig)
	req.Header.Set("X-FlowWeaver-Event-Id", evt.EventID)
	req.Header.Set("X-FlowWeaver-Idempotency-Key", evt.IdemKey)
	req.Header.Set("X-FlowWeaver-Workflow", wf.Slug)
	req.Header.Set("X-FlowWeaver-Replay", "true")
	req.Header.Set("X-FlowWeaver-Attempt", strconv.Itoa(evt.AttemptCount+1))
	for k, v := range security.ParseSafeHeadersJSON(evt.HeadersJSON) {
		req.Header.Set(k, v)
	}

	started := time.Now()
	resp, err := r.httpClient.Do(req)
	latencyMS := time.Since(started).Milliseconds()

	if err != nil {
		_ = r.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
		_ = r.store.UpdateDLQAttempt(ctx, id, store.DLQPending, 0, err.Error(), false, time.Now().UTC())
		if isHalfOpenProbe {
			_ = r.breaker.CompleteProbe(ctx, wf.Slug, false, time.Now().UTC())
		}
		ev := store.EventRecord{
			WorkflowSlug: wf.Slug,
			EventID:      evt.EventID,
			IdemKey:      evt.IdemKey,
			Outcome:      "DLQ_REPLAY_FAILED",
			HTTPStatus:   0,
			LatencyMS:    latencyMS,
			CostMicroUSD: 0,
			Detail:       fmt.Sprintf("replay %s transport error: %v", id, err),
		}
		_, _ = r.store.AppendEvent(ctx, ev, time.Now().UTC())
		r.emit(ev)
		return &ReplayResult{DLQID: id, Status: "FAILED", LatencyMS: latencyMS, Error: err.Error()}, nil
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	respBody := string(respBytes)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_ = r.store.UpdateSpendStatus(ctx, ledgerID, store.SpendCommitted, nil)
		_ = r.store.UpdateDLQAttempt(ctx, id, store.DLQResolved, resp.StatusCode, "", true, time.Now().UTC())
		_ = r.store.CompleteIdempotencyKey(ctx, wf.Slug, evt.IdemKey, store.IdemSucceeded, resp.StatusCode, map[string]string{"Content-Type": "application/json"}, respBody, time.Now().UTC())
		if isHalfOpenProbe {
			_ = r.breaker.CompleteProbe(ctx, wf.Slug, true, time.Now().UTC())
		}
		ev := store.EventRecord{
			WorkflowSlug: wf.Slug,
			EventID:      evt.EventID,
			IdemKey:      evt.IdemKey,
			Outcome:      "DLQ_REPLAYED",
			HTTPStatus:   resp.StatusCode,
			LatencyMS:    latencyMS,
			CostMicroUSD: wf.EstimatedCostMicroUSD,
			Detail:       fmt.Sprintf("replayed %s cleanly to %d", id, resp.StatusCode),
		}
		_, _ = r.store.AppendEvent(ctx, ev, time.Now().UTC())
		r.emit(ev)
		return &ReplayResult{
			DLQID:      id,
			Status:     "RESOLVED",
			HTTPStatus: resp.StatusCode,
			LatencyMS:  latencyMS,
			Body:       respBody,
		}, nil
	}

	// Downstream error again
	_ = r.store.UpdateSpendStatus(ctx, ledgerID, store.SpendRefunded, nil)
	errMsg := fmt.Sprintf("downstream returned HTTP %d: %s", resp.StatusCode, truncateStr(respBody, 240))
	_ = r.store.UpdateDLQAttempt(ctx, id, store.DLQPending, resp.StatusCode, errMsg, false, time.Now().UTC())
	if isHalfOpenProbe {
		_ = r.breaker.CompleteProbe(ctx, wf.Slug, false, time.Now().UTC())
	}
	ev := store.EventRecord{
		WorkflowSlug: wf.Slug,
		EventID:      evt.EventID,
		IdemKey:      evt.IdemKey,
		Outcome:      "DLQ_REPLAY_FAILED",
		HTTPStatus:   resp.StatusCode,
		LatencyMS:    latencyMS,
		CostMicroUSD: 0,
		Detail:       errMsg,
	}
	_, _ = r.store.AppendEvent(ctx, ev, time.Now().UTC())
	r.emit(ev)
	return &ReplayResult{
		DLQID:      id,
		Status:     "FAILED",
		HTTPStatus: resp.StatusCode,
		LatencyMS:  latencyMS,
		Error:      errMsg,
		Body:       respBody,
	}, nil
}

// ReplayBatch replays multiple DLQ entries with bounded concurrency (4 workers).
func (r *Replayer) ReplayBatch(ctx context.Context, ids []string, statusFilter string, bypassBreaker bool) (*BatchReplayResult, error) {
	if len(ids) == 0 {
		if statusFilter == "" {
			statusFilter = store.DLQPending
		}
		items, err := r.store.ListDLQEvents(ctx, statusFilter, "", 50)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			ids = append(ids, it.ID)
		}
	}

	res := &BatchReplayResult{
		Total:   len(ids),
		Results: make([]ReplayResult, len(ids)),
	}
	if len(ids) == 0 {
		return res, nil
	}

	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	var mu sync.Mutex

	for i, id := range ids {
		wg.Add(1)
		go func(idx int, dlqID string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			rr, err := r.ReplayOne(ctx, dlqID, bypassBreaker)
			if err != nil && rr == nil {
				rr = &ReplayResult{DLQID: dlqID, Status: "ERROR", Error: err.Error()}
			}
			mu.Lock()
			res.Results[idx] = *rr
			switch rr.Status {
			case "RESOLVED":
				res.Succeeded++
			case "BLOCKED_BY_BREAKER":
				res.Blocked++
			default:
				res.Failed++
			}
			mu.Unlock()
		}(i, id)
	}
	wg.Wait()
	return res, nil
}

func truncateStr(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
