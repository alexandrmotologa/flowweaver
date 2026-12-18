package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("record not found")
)

const (
	BreakerClosed   = "CLOSED"
	BreakerOpen     = "OPEN"
	BreakerHalfOpen = "HALF_OPEN"

	IdemInFlight         = "IN_FLIGHT"
	IdemSucceeded        = "SUCCEEDED"
	IdemHeld             = "HELD"
	IdemAwaitingApproval = "AWAITING_APPROVAL"
	IdemFailedDLQ        = "FAILED_DLQ"

	SpendReserved  = "RESERVED"
	SpendCommitted = "COMMITTED"
	SpendRefunded  = "REFUNDED"

	DLQPending          = "PENDING"
	DLQHoldBudget       = "HOLD_BUDGET_EXCEEDED"
	DLQReplaying        = "REPLAYING"
	DLQResolved         = "RESOLVED"
	DLQRejected         = "REJECTED"
	ApprovalPending     = "AWAITING_APPROVAL"
	ApprovalApproved    = "APPROVED"
	ApprovalRejected    = "REJECTED"
	ApprovalExpired     = "EXPIRED"
	DefaultCooldownSecs = 60
)

type Workflow struct {
	Slug                      string `json:"slug"`
	Name                      string `json:"name"`
	TargetURL                 string `json:"target_url"`
	HourlyCapMicroUSD         int64  `json:"hourly_cap_micro_usd"`
	DailyCapMicroUSD          int64  `json:"daily_cap_micro_usd"`
	EstimatedCostMicroUSD     int64  `json:"estimated_cost_micro_usd"`
	RequireHumanApproval      bool   `json:"require_human_approval"`
	ApprovalThresholdMicroUSD int64  `json:"approval_threshold_micro_usd"`
	DedupTTLSeconds           int64  `json:"dedup_ttl_seconds"`
	TimeoutMS                 int64  `json:"timeout_ms"`
	BreakerState              string `json:"breaker_state"`
	BreakerOpenedAt           int64  `json:"breaker_opened_at"`
	BreakerCooldownSeconds    int64  `json:"breaker_cooldown_seconds"`
	HalfOpenProbeInFlight     bool   `json:"half_open_probe_in_flight"`
	CreatedAt                 int64  `json:"created_at"`
	UpdatedAt                 int64  `json:"updated_at"`
}

type WorkflowWithStats struct {
	Workflow
	HourlySpendMicroUSD   int64 `json:"hourly_spend_micro_usd"`
	DailySpendMicroUSD    int64 `json:"daily_spend_micro_usd"`
	DedupSuppressedCount  int64 `json:"dedup_suppressed_count"`
	DedupSavedMicroUSD    int64 `json:"dedup_saved_micro_usd"`
	PendingDLQCount       int64 `json:"pending_dlq_count"`
	HeldBudgetCount       int64 `json:"held_budget_count"`
	PendingApprovalsCount int64 `json:"pending_approvals_count"`
	TotalEventsCount      int64 `json:"total_events_count"`
}

type IdempotencyRecord struct {
	WorkflowSlug        string `json:"workflow_slug"`
	IdemKey             string `json:"idem_key"`
	RequestHash         string `json:"request_hash"`
	State               string `json:"state"`
	ResponseStatus      int    `json:"response_status"`
	ResponseHeadersJSON string `json:"response_headers_json"`
	ResponseBody        string `json:"response_body"`
	DedupHits           int64  `json:"dedup_hits"`
	ExpiresAt           int64  `json:"expires_at"`
	CreatedAt           int64  `json:"created_at"`
	UpdatedAt           int64  `json:"updated_at"`
}

type LockOutcome int

const (
	LockAcquired LockOutcome = iota
	LockInFlight
	LockHit
	LockPayloadMismatch
)

type LockResult struct {
	Outcome  LockOutcome
	Existing *IdempotencyRecord
}

type PatchSnapshot struct {
	Timestamp int64  `json:"timestamp"`
	Actor     string `json:"actor"`
	Payload   string `json:"payload"`
	Note      string `json:"note,omitempty"`
}

type DLQEvent struct {
	ID               string `json:"id"`
	WorkflowSlug     string `json:"workflow_slug"`
	IdemKey          string `json:"idem_key"`
	EventID          string `json:"event_id"`
	Status           string `json:"status"`
	FailureReason    string `json:"failure_reason"`
	LastHTTPStatus   int    `json:"last_http_status"`
	LastError        string `json:"last_error"`
	OriginalPayload  string `json:"original_payload"`
	PatchedPayload   string `json:"patched_payload"`
	PatchHistoryJSON string `json:"patch_history_json"`
	HeadersJSON      string `json:"headers_json"`
	AttemptCount     int    `json:"attempt_count"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
	ResolvedAt       int64  `json:"resolved_at"`
}

type ApprovalRequest struct {
	ID                    string `json:"id"`
	WorkflowSlug          string `json:"workflow_slug"`
	IdemKey               string `json:"idem_key"`
	EventID               string `json:"event_id"`
	Status                string `json:"status"`
	Reason                string `json:"reason"`
	PayloadJSON           string `json:"payload_json"`
	HeadersJSON           string `json:"headers_json"`
	EstimatedCostMicroUSD int64  `json:"estimated_cost_micro_usd"`
	Nonce                 string `json:"-"`
	ExpiresAt             int64  `json:"expires_at"`
	DecidedBy             string `json:"decided_by"`
	DecidedAt             int64  `json:"decided_at"`
	CreatedAt             int64  `json:"created_at"`
	ApproveToken          string `json:"approve_token,omitempty"`
	RejectToken           string `json:"reject_token,omitempty"`
}

type EventRecord struct {
	ID           int64  `json:"id"`
	WorkflowSlug string `json:"workflow_slug"`
	EventID      string `json:"event_id"`
	IdemKey      string `json:"idem_key"`
	Outcome      string `json:"outcome"`
	HTTPStatus   int    `json:"http_status"`
	LatencyMS    int64  `json:"latency_ms"`
	CostMicroUSD int64  `json:"cost_micro_usd"`
	Detail       string `json:"detail"`
	CreatedAt    int64  `json:"created_at"`
}

type GlobalSummary struct {
	TotalWorkflows        int64               `json:"total_workflows"`
	OpenBreakers          int64               `json:"open_breakers"`
	HalfOpenBreakers      int64               `json:"half_open_breakers"`
	DedupSuppressedTotal  int64               `json:"dedup_suppressed_total"`
	DedupSavedMicroUSD    int64               `json:"dedup_saved_micro_usd"`
	HourlySpendMicroUSD   int64               `json:"hourly_spend_micro_usd"`
	DailySpendMicroUSD    int64               `json:"daily_spend_micro_usd"`
	PendingDLQTotal       int64               `json:"pending_dlq_total"`
	HeldBudgetTotal       int64               `json:"held_budget_total"`
	PendingApprovalsTotal int64               `json:"pending_approvals_total"`
	Workflows             []WorkflowWithStats `json:"workflows"`
}

type Store struct {
	db *sql.DB
}

// NewRandomHex generates a cryptographically random lowercase hex string of byteLen*2 characters.
func NewRandomHex(byteLen int) (string, error) {
	b := make([]byte, byteLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Open opens a SQLite database configured in WAL mode and runs schema migrations.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Serialize SQLite writes in-process to prevent SQLITE_BUSY under concurrent traffic.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("apply pragma %q: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate sqlite: %w", err)
	}
	return s, nil
}

// Close closes the underlying database connection.
func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	schema := `
	CREATE TABLE IF NOT EXISTS workflows (
		slug TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		target_url TEXT NOT NULL,
		hourly_cap_micro_usd INTEGER NOT NULL DEFAULT 5000000,
		daily_cap_micro_usd INTEGER NOT NULL DEFAULT 25000000,
		estimated_cost_micro_usd INTEGER NOT NULL DEFAULT 20000,
		require_human_approval INTEGER NOT NULL DEFAULT 0,
		approval_threshold_micro_usd INTEGER NOT NULL DEFAULT 0,
		dedup_ttl_seconds INTEGER NOT NULL DEFAULT 86400,
		timeout_ms INTEGER NOT NULL DEFAULT 10000,
		breaker_state TEXT NOT NULL DEFAULT 'CLOSED',
		breaker_opened_at INTEGER NOT NULL DEFAULT 0,
		breaker_cooldown_seconds INTEGER NOT NULL DEFAULT 60,
		half_open_probe_in_flight INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL
	);

	CREATE TABLE IF NOT EXISTS idempotency_keys (
		workflow_slug TEXT NOT NULL,
		idem_key TEXT NOT NULL,
		request_hash TEXT NOT NULL,
		state TEXT NOT NULL,
		response_status INTEGER NOT NULL DEFAULT 0,
		response_headers_json TEXT NOT NULL DEFAULT '{}',
		response_body TEXT NOT NULL DEFAULT '',
		dedup_hits INTEGER NOT NULL DEFAULT 0,
		expires_at INTEGER NOT NULL,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (workflow_slug, idem_key),
		FOREIGN KEY (workflow_slug) REFERENCES workflows(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_idem_expires ON idempotency_keys(expires_at);

	CREATE TABLE IF NOT EXISTS spend_ledger (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workflow_slug TEXT NOT NULL,
		event_id TEXT NOT NULL,
		cost_micro_usd INTEGER NOT NULL,
		status TEXT NOT NULL,
		source TEXT NOT NULL DEFAULT 'gateway_estimate',
		created_at INTEGER NOT NULL,
		FOREIGN KEY (workflow_slug) REFERENCES workflows(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_spend_wf_time ON spend_ledger(workflow_slug, created_at);

	CREATE TABLE IF NOT EXISTS dlq_events (
		id TEXT PRIMARY KEY,
		workflow_slug TEXT NOT NULL,
		idem_key TEXT NOT NULL,
		event_id TEXT NOT NULL,
		status TEXT NOT NULL,
		failure_reason TEXT NOT NULL,
		last_http_status INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		original_payload TEXT NOT NULL,
		patched_payload TEXT NOT NULL,
		patch_history_json TEXT NOT NULL DEFAULT '[]',
		headers_json TEXT NOT NULL DEFAULT '{}',
		attempt_count INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		updated_at INTEGER NOT NULL,
		resolved_at INTEGER NOT NULL DEFAULT 0,
		FOREIGN KEY (workflow_slug) REFERENCES workflows(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_dlq_status ON dlq_events(status, updated_at DESC);

	CREATE TABLE IF NOT EXISTS approval_requests (
		id TEXT PRIMARY KEY,
		workflow_slug TEXT NOT NULL,
		idem_key TEXT NOT NULL,
		event_id TEXT NOT NULL,
		status TEXT NOT NULL,
		reason TEXT NOT NULL,
		payload_json TEXT NOT NULL,
		headers_json TEXT NOT NULL DEFAULT '{}',
		estimated_cost_micro_usd INTEGER NOT NULL DEFAULT 0,
		nonce TEXT NOT NULL,
		expires_at INTEGER NOT NULL,
		decided_by TEXT NOT NULL DEFAULT '',
		decided_at INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL,
		FOREIGN KEY (workflow_slug) REFERENCES workflows(slug) ON DELETE CASCADE
	);
	CREATE INDEX IF NOT EXISTS idx_approval_status ON approval_requests(status, created_at DESC);

	CREATE TABLE IF NOT EXISTS event_stream (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		workflow_slug TEXT NOT NULL,
		event_id TEXT NOT NULL,
		idem_key TEXT NOT NULL,
		outcome TEXT NOT NULL,
		http_status INTEGER NOT NULL DEFAULT 0,
		latency_ms INTEGER NOT NULL DEFAULT 0,
		cost_micro_usd INTEGER NOT NULL DEFAULT 0,
		detail TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);
	CREATE INDEX IF NOT EXISTS idx_events_time ON event_stream(id DESC);
	`
	_, err := s.db.Exec(schema)
	return err
}

// SeedDefaultWorkflows inserts realistic initial workflows only when the workflows table is empty.
func (s *Store) SeedDefaultWorkflows(ctx context.Context, baseSimURL string, now time.Time) error {
	var count int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflows").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	base := strings.TrimRight(baseSimURL, "/")
	seeds := []Workflow{
		{
			Slug:                      "stripe-order-sync",
			Name:                      "Stripe Order Sync -> n8n",
			TargetURL:                 base + "/sim/n8n/orders",
			HourlyCapMicroUSD:         5_000_000,  // $5.00 / hr
			DailyCapMicroUSD:          25_000_000, // $25.00 / day
			EstimatedCostMicroUSD:     20_000,     // $0.02 / run
			RequireHumanApproval:      false,
			ApprovalThresholdMicroUSD: 500_000_000, // $500+
			DedupTTLSeconds:           86400,
			TimeoutMS:                 8000,
			BreakerState:              BreakerClosed,
			BreakerCooldownSeconds:    60,
		},
		{
			Slug:                      "ai-ticket-triage",
			Name:                      "AI Ticket Triage -> n8n",
			TargetURL:                 base + "/sim/n8n/ai-triage",
			HourlyCapMicroUSD:         150_000,   // $0.15 / hr (trips cleanly after 3 runs at $0.05)
			DailyCapMicroUSD:          1_500_000, // $1.50 / day
			EstimatedCostMicroUSD:     50_000,    // $0.05 / run
			RequireHumanApproval:      false,
			ApprovalThresholdMicroUSD: 0,
			DedupTTLSeconds:           86400,
			TimeoutMS:                 8000,
			BreakerState:              BreakerClosed,
			BreakerCooldownSeconds:    60,
		},
		{
			Slug:                      "high-value-refund",
			Name:                      "High-Value Refund Approval",
			TargetURL:                 base + "/sim/n8n/refunds",
			HourlyCapMicroUSD:         10_000_000, // $10.00 / hr
			DailyCapMicroUSD:          50_000_000, // $50.00 / day
			EstimatedCostMicroUSD:     30_000,     // $0.03 / run
			RequireHumanApproval:      true,
			ApprovalThresholdMicroUSD: 0,
			DedupTTLSeconds:           86400,
			TimeoutMS:                 8000,
			BreakerState:              BreakerClosed,
			BreakerCooldownSeconds:    60,
		},
	}

	for _, wf := range seeds {
		if err := s.UpsertWorkflow(ctx, wf, now); err != nil {
			return err
		}
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpsertWorkflow creates or updates a workflow definition while preserving current breaker state on update unless reset.
func (s *Store) UpsertWorkflow(ctx context.Context, wf Workflow, now time.Time) error {
	ts := now.Unix()
	if wf.DedupTTLSeconds <= 0 {
		wf.DedupTTLSeconds = 86400
	}
	if wf.TimeoutMS <= 0 {
		wf.TimeoutMS = 10000
	}
	if wf.BreakerCooldownSeconds <= 0 {
		wf.BreakerCooldownSeconds = DefaultCooldownSecs
	}
	if wf.BreakerState == "" {
		wf.BreakerState = BreakerClosed
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO workflows (
			slug, name, target_url, hourly_cap_micro_usd, daily_cap_micro_usd,
			estimated_cost_micro_usd, require_human_approval, approval_threshold_micro_usd,
			dedup_ttl_seconds, timeout_ms, breaker_state, breaker_opened_at,
			breaker_cooldown_seconds, half_open_probe_in_flight, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(slug) DO UPDATE SET
			name = excluded.name,
			target_url = excluded.target_url,
			hourly_cap_micro_usd = excluded.hourly_cap_micro_usd,
			daily_cap_micro_usd = excluded.daily_cap_micro_usd,
			estimated_cost_micro_usd = excluded.estimated_cost_micro_usd,
			require_human_approval = excluded.require_human_approval,
			approval_threshold_micro_usd = excluded.approval_threshold_micro_usd,
			dedup_ttl_seconds = excluded.dedup_ttl_seconds,
			timeout_ms = excluded.timeout_ms,
			breaker_cooldown_seconds = excluded.breaker_cooldown_seconds,
			updated_at = excluded.updated_at
	`, wf.Slug, wf.Name, wf.TargetURL, wf.HourlyCapMicroUSD, wf.DailyCapMicroUSD,
		wf.EstimatedCostMicroUSD, boolToInt(wf.RequireHumanApproval), wf.ApprovalThresholdMicroUSD,
		wf.DedupTTLSeconds, wf.TimeoutMS, wf.BreakerState, wf.BreakerOpenedAt,
		wf.BreakerCooldownSeconds, boolToInt(wf.HalfOpenProbeInFlight), ts, ts)
	return err
}

func scanWorkflow(row interface{ Scan(...any) error }) (*Workflow, error) {
	var wf Workflow
	var reqApproval, probeInFlight int
	err := row.Scan(
		&wf.Slug, &wf.Name, &wf.TargetURL, &wf.HourlyCapMicroUSD, &wf.DailyCapMicroUSD,
		&wf.EstimatedCostMicroUSD, &reqApproval, &wf.ApprovalThresholdMicroUSD,
		&wf.DedupTTLSeconds, &wf.TimeoutMS, &wf.BreakerState, &wf.BreakerOpenedAt,
		&wf.BreakerCooldownSeconds, &probeInFlight, &wf.CreatedAt, &wf.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	wf.RequireHumanApproval = reqApproval == 1
	wf.HalfOpenProbeInFlight = probeInFlight == 1
	return &wf, nil
}

const workflowSelectCols = `
	slug, name, target_url, hourly_cap_micro_usd, daily_cap_micro_usd,
	estimated_cost_micro_usd, require_human_approval, approval_threshold_micro_usd,
	dedup_ttl_seconds, timeout_ms, breaker_state, breaker_opened_at,
	breaker_cooldown_seconds, half_open_probe_in_flight, created_at, updated_at
`

// GetWorkflow retrieves a workflow by slug.
func (s *Store) GetWorkflow(ctx context.Context, slug string) (*Workflow, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+workflowSelectCols+" FROM workflows WHERE slug = ?", slug)
	return scanWorkflow(row)
}

// ListWorkflows retrieves all configured workflows ordered by creation time and slug.
func (s *Store) ListWorkflows(ctx context.Context) ([]Workflow, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+workflowSelectCols+" FROM workflows ORDER BY created_at ASC, slug ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Workflow
	for rows.Next() {
		wf, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *wf)
	}
	return out, rows.Err()
}

// SetBreakerState updates a workflow's circuit breaker state and timestamps.
func (s *Store) SetBreakerState(ctx context.Context, slug, state string, openedAt int64, probeInFlight bool, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE workflows
		SET breaker_state = ?, breaker_opened_at = ?, half_open_probe_in_flight = ?, updated_at = ?
		WHERE slug = ?
	`, state, openedAt, boolToInt(probeInFlight), now.Unix(), slug)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteWorkflow deletes a workflow and its cascaded records by slug.
func (s *Store) DeleteWorkflow(ctx context.Context, slug string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM workflows WHERE slug = ?`, slug)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// AcquireIdempotencyLock atomically claims an idempotency key or returns a cached/in-flight/mismatch result.
func (s *Store) AcquireIdempotencyLock(ctx context.Context, workflowSlug, idemKey, requestHash string, ttlSeconds, staleTimeoutSeconds int64, now time.Time) (*LockResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	ts := now.Unix()
	var rec IdempotencyRecord
	err = tx.QueryRowContext(ctx, `
		SELECT workflow_slug, idem_key, request_hash, state, response_status,
		       response_headers_json, response_body, dedup_hits, expires_at, created_at, updated_at
		FROM idempotency_keys
		WHERE workflow_slug = ? AND idem_key = ?
	`, workflowSlug, idemKey).Scan(
		&rec.WorkflowSlug, &rec.IdemKey, &rec.RequestHash, &rec.State, &rec.ResponseStatus,
		&rec.ResponseHeadersJSON, &rec.ResponseBody, &rec.DedupHits, &rec.ExpiresAt,
		&rec.CreatedAt, &rec.UpdatedAt,
	)

	if errors.Is(err, sql.ErrNoRows) || (err == nil && rec.ExpiresAt <= ts) {
		expiresAt := ts + ttlSeconds
		_, err = tx.ExecContext(ctx, `
			INSERT INTO idempotency_keys (
				workflow_slug, idem_key, request_hash, state, response_status,
				response_headers_json, response_body, dedup_hits, expires_at, created_at, updated_at
			) VALUES (?, ?, ?, ?, 0, '{}', '', 0, ?, ?, ?)
			ON CONFLICT(workflow_slug, idem_key) DO UPDATE SET
				request_hash = excluded.request_hash,
				state = excluded.state,
				response_status = 0,
				response_headers_json = '{}',
				response_body = '',
				dedup_hits = 0,
				expires_at = excluded.expires_at,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at
		`, workflowSlug, idemKey, requestHash, IdemInFlight, expiresAt, ts, ts)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &LockResult{Outcome: LockAcquired}, nil
	}
	if err != nil {
		return nil, err
	}

	if rec.RequestHash != requestHash {
		return &LockResult{Outcome: LockPayloadMismatch, Existing: &rec}, nil
	}

	if rec.State == IdemInFlight {
		if staleTimeoutSeconds > 0 && ts-rec.UpdatedAt > staleTimeoutSeconds {
			_, err = tx.ExecContext(ctx, `
				UPDATE idempotency_keys SET updated_at = ? WHERE workflow_slug = ? AND idem_key = ?
			`, ts, workflowSlug, idemKey)
			if err != nil {
				return nil, err
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &LockResult{Outcome: LockAcquired}, nil
		}
		return &LockResult{Outcome: LockInFlight, Existing: &rec}, nil
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE idempotency_keys SET dedup_hits = dedup_hits + 1, updated_at = ?
		WHERE workflow_slug = ? AND idem_key = ?
	`, ts, workflowSlug, idemKey)
	if err != nil {
		return nil, err
	}
	rec.DedupHits++
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &LockResult{Outcome: LockHit, Existing: &rec}, nil
}

// CompleteIdempotencyKey updates an idempotency record with final state and cached HTTP response.
func (s *Store) CompleteIdempotencyKey(ctx context.Context, workflowSlug, idemKey, state string, respStatus int, respHeaders map[string]string, respBody string, now time.Time) error {
	hb, _ := json.Marshal(respHeaders)
	_, err := s.db.ExecContext(ctx, `
		UPDATE idempotency_keys
		SET state = ?, response_status = ?, response_headers_json = ?, response_body = ?, updated_at = ?
		WHERE workflow_slug = ? AND idem_key = ?
	`, state, respStatus, string(hb), respBody, now.Unix(), workflowSlug, idemKey)
	return err
}

// ReleaseIdempotencyKey deletes an in-flight idempotency key (used only on internal error before processing).
func (s *Store) ReleaseIdempotencyKey(ctx context.Context, workflowSlug, idemKey string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM idempotency_keys WHERE workflow_slug = ? AND idem_key = ? AND state = ?`, workflowSlug, idemKey, IdemInFlight)
	return err
}

// RecordSpend reserves or records micro-dollar spend for a workflow.
func (s *Store) RecordSpend(ctx context.Context, workflowSlug, eventID string, costMicroUSD int64, status, source string, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO spend_ledger (workflow_slug, event_id, cost_micro_usd, status, source, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, workflowSlug, eventID, costMicroUSD, status, source, now.Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateSpendStatus updates an existing ledger entry (for example RESERVED -> COMMITTED or REFUNDED).
func (s *Store) UpdateSpendStatus(ctx context.Context, ledgerID int64, status string, costMicroUSD *int64) error {
	if costMicroUSD != nil {
		_, err := s.db.ExecContext(ctx, `UPDATE spend_ledger SET status = ?, cost_micro_usd = ? WHERE id = ?`, status, *costMicroUSD, ledgerID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE spend_ledger SET status = ? WHERE id = ?`, status, ledgerID)
	return err
}

// AdjustSpendByEvent updates or inserts real spend reported by n8n callback for a given workflow and event_id.
func (s *Store) AdjustSpendByEvent(ctx context.Context, workflowSlug, eventID string, actualMicroUSD int64, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE spend_ledger
		SET cost_micro_usd = ?, status = ?, source = 'n8n_callback'
		WHERE id = (
			SELECT id FROM spend_ledger
			WHERE workflow_slug = ? AND event_id = ?
			ORDER BY id DESC LIMIT 1
		)
	`, actualMicroUSD, SpendCommitted, workflowSlug, eventID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_, err = s.RecordSpend(ctx, workflowSlug, eventID, actualMicroUSD, SpendCommitted, "n8n_callback", now)
		return err
	}
	return nil
}

// GetTrailingSpend returns total RESERVED+COMMITTED micro-dollars in trailing 1-hour and 24-hour windows.
func (s *Store) GetTrailingSpend(ctx context.Context, workflowSlug string, now time.Time) (hourly int64, daily int64, err error) {
	ts := now.Unix()
	hourCutoff := ts - 3600
	dayCutoff := ts - 86400
	err = s.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN created_at >= ? THEN cost_micro_usd ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN created_at >= ? THEN cost_micro_usd ELSE 0 END), 0)
		FROM spend_ledger
		WHERE workflow_slug = ? AND status IN ('RESERVED', 'COMMITTED') AND created_at >= ?
	`, hourCutoff, dayCutoff, workflowSlug, dayCutoff).Scan(&hourly, &daily)
	return
}

// CreateDLQEvent stores a failed or budget-held webhook payload for inspection and replay.
func (s *Store) CreateDLQEvent(ctx context.Context, evt DLQEvent, now time.Time) (*DLQEvent, error) {
	if evt.ID == "" {
		id, err := NewRandomHex(12)
		if err != nil {
			return nil, err
		}
		evt.ID = "dlq_" + id
	}
	ts := now.Unix()
	evt.CreatedAt = ts
	evt.UpdatedAt = ts
	if evt.PatchedPayload == "" {
		evt.PatchedPayload = evt.OriginalPayload
	}
	if evt.PatchHistoryJSON == "" {
		evt.PatchHistoryJSON = "[]"
	}
	if evt.HeadersJSON == "" {
		evt.HeadersJSON = "{}"
	}
	if evt.AttemptCount <= 0 {
		evt.AttemptCount = 1
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO dlq_events (
			id, workflow_slug, idem_key, event_id, status, failure_reason,
			last_http_status, last_error, original_payload, patched_payload,
			patch_history_json, headers_json, attempt_count, created_at, updated_at, resolved_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, evt.ID, evt.WorkflowSlug, evt.IdemKey, evt.EventID, evt.Status, evt.FailureReason,
		evt.LastHTTPStatus, evt.LastError, evt.OriginalPayload, evt.PatchedPayload,
		evt.PatchHistoryJSON, evt.HeadersJSON, evt.AttemptCount, evt.CreatedAt, evt.UpdatedAt, evt.ResolvedAt)
	if err != nil {
		return nil, err
	}
	return &evt, nil
}

func scanDLQ(row interface{ Scan(...any) error }) (*DLQEvent, error) {
	var e DLQEvent
	err := row.Scan(
		&e.ID, &e.WorkflowSlug, &e.IdemKey, &e.EventID, &e.Status, &e.FailureReason,
		&e.LastHTTPStatus, &e.LastError, &e.OriginalPayload, &e.PatchedPayload,
		&e.PatchHistoryJSON, &e.HeadersJSON, &e.AttemptCount, &e.CreatedAt, &e.UpdatedAt, &e.ResolvedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &e, nil
}

const dlqSelectCols = `
	id, workflow_slug, idem_key, event_id, status, failure_reason,
	last_http_status, last_error, original_payload, patched_payload,
	patch_history_json, headers_json, attempt_count, created_at, updated_at, resolved_at
`

// GetDLQEvent fetches a DLQ record by ID.
func (s *Store) GetDLQEvent(ctx context.Context, id string) (*DLQEvent, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+dlqSelectCols+" FROM dlq_events WHERE id = ?", id)
	return scanDLQ(row)
}

// ListDLQEvents lists DLQ items filtered optionally by status and workflow slug.
func (s *Store) ListDLQEvents(ctx context.Context, status, workflowSlug string, limit int) ([]DLQEvent, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	var clauses []string
	var args []any
	if status != "" && status != "ALL" {
		clauses = append(clauses, "status = ?")
		args = append(args, status)
	}
	if workflowSlug != "" && workflowSlug != "ALL" {
		clauses = append(clauses, "workflow_slug = ?")
		args = append(args, workflowSlug)
	}
	query := "SELECT " + dlqSelectCols + " FROM dlq_events"
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY updated_at DESC, created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DLQEvent
	for rows.Next() {
		e, err := scanDLQ(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// PatchDLQPayload saves an operator-edited JSON payload and appends a versioned snapshot to patch_history_json.
func (s *Store) PatchDLQPayload(ctx context.Context, id, patchedPayload, actor, note string, now time.Time) (*DLQEvent, error) {
	existing, err := s.GetDLQEvent(ctx, id)
	if err != nil {
		return nil, err
	}
	var history []PatchSnapshot
	_ = json.Unmarshal([]byte(existing.PatchHistoryJSON), &history)
	if actor == "" {
		actor = "operator"
	}
	history = append(history, PatchSnapshot{
		Timestamp: now.Unix(),
		Actor:     actor,
		Payload:   patchedPayload,
		Note:      note,
	})
	hb, _ := json.Marshal(history)

	_, err = s.db.ExecContext(ctx, `
		UPDATE dlq_events
		SET patched_payload = ?, patch_history_json = ?, updated_at = ?
		WHERE id = ?
	`, patchedPayload, string(hb), now.Unix(), id)
	if err != nil {
		return nil, err
	}
	return s.GetDLQEvent(ctx, id)
}

// UpdateDLQAttempt updates status, attempt count, and error fields after a replay attempt.
func (s *Store) UpdateDLQAttempt(ctx context.Context, id, status string, httpStatus int, lastError string, resolved bool, now time.Time) error {
	ts := now.Unix()
	resolvedAt := int64(0)
	if resolved {
		resolvedAt = ts
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE dlq_events
		SET status = ?, last_http_status = ?, last_error = ?, attempt_count = attempt_count + 1,
		    updated_at = ?, resolved_at = CASE WHEN ? > 0 THEN ? ELSE resolved_at END
		WHERE id = ?
	`, status, httpStatus, lastError, ts, resolvedAt, resolvedAt, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DismissDLQEvent marks a pending or held DLQ entry as REJECTED so operators can retire obsolete items.
func (s *Store) DismissDLQEvent(ctx context.Context, id string, now time.Time) error {
	ts := now.Unix()
	res, err := s.db.ExecContext(ctx, `
		UPDATE dlq_events
		SET status = ?, updated_at = ?, resolved_at = ?
		WHERE id = ? AND status IN (?, ?)
	`, DLQRejected, ts, ts, id, DLQPending, DLQHoldBudget)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, gerr := s.GetDLQEvent(ctx, id); gerr != nil {
			return gerr
		}
		return errors.New("only PENDING or HOLD_BUDGET_EXCEEDED DLQ items can be dismissed")
	}
	return nil
}

// CreateApprovalRequest inserts a new human-in-the-loop approval hold record with a cryptographic nonce.
func (s *Store) CreateApprovalRequest(ctx context.Context, req ApprovalRequest, now time.Time) (*ApprovalRequest, error) {
	if req.ID == "" {
		id, err := NewRandomHex(12)
		if err != nil {
			return nil, err
		}
		req.ID = "apr_" + id
	}
	if req.Nonce == "" {
		n, err := NewRandomHex(16)
		if err != nil {
			return nil, err
		}
		req.Nonce = n
	}
	ts := now.Unix()
	req.CreatedAt = ts
	if req.Status == "" {
		req.Status = ApprovalPending
	}
	if req.HeadersJSON == "" {
		req.HeadersJSON = "{}"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO approval_requests (
			id, workflow_slug, idem_key, event_id, status, reason, payload_json,
			headers_json, estimated_cost_micro_usd, nonce, expires_at, decided_by, decided_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?)
	`, req.ID, req.WorkflowSlug, req.IdemKey, req.EventID, req.Status, req.Reason, req.PayloadJSON,
		req.HeadersJSON, req.EstimatedCostMicroUSD, req.Nonce, req.ExpiresAt, req.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &req, nil
}

const approvalSelectCols = `
	id, workflow_slug, idem_key, event_id, status, reason, payload_json,
	headers_json, estimated_cost_micro_usd, nonce, expires_at, decided_by, decided_at, created_at
`

func scanApproval(row interface{ Scan(...any) error }) (*ApprovalRequest, error) {
	var a ApprovalRequest
	err := row.Scan(
		&a.ID, &a.WorkflowSlug, &a.IdemKey, &a.EventID, &a.Status, &a.Reason,
		&a.PayloadJSON, &a.HeadersJSON, &a.EstimatedCostMicroUSD, &a.Nonce,
		&a.ExpiresAt, &a.DecidedBy, &a.DecidedAt, &a.CreatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &a, nil
}

// GetApprovalRequest returns an approval request by ID.
func (s *Store) GetApprovalRequest(ctx context.Context, id string) (*ApprovalRequest, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+approvalSelectCols+" FROM approval_requests WHERE id = ?", id)
	return scanApproval(row)
}

// ListApprovalRequests lists approval requests filtered optionally by status.
func (s *Store) ListApprovalRequests(ctx context.Context, status string, limit int) ([]ApprovalRequest, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	query := "SELECT " + approvalSelectCols + " FROM approval_requests"
	var args []any
	if status != "" && status != "ALL" {
		query += " WHERE status = ?"
		args = append(args, status)
	}
	query += " ORDER BY created_at DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ApprovalRequest
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ConsumeApprovalNonce atomically transitions an AWAITING_APPROVAL request if nonce matches and not expired.
func (s *Store) ConsumeApprovalNonce(ctx context.Context, id, nonce, newStatus, decidedBy string, now time.Time) (bool, error) {
	ts := now.Unix()
	res, err := s.db.ExecContext(ctx, `
		UPDATE approval_requests
		SET status = ?, decided_by = ?, decided_at = ?, nonce = 'CONSUMED:' || nonce
		WHERE id = ? AND status = ? AND nonce = ? AND expires_at > ?
	`, newStatus, decidedBy, ts, id, ApprovalPending, nonce, ts)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// MarkApprovalExpired marks an expired approval request as EXPIRED.
func (s *Store) MarkApprovalExpired(ctx context.Context, id string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE approval_requests SET status = ?, decided_at = ?
		WHERE id = ? AND status = ? AND expires_at <= ?
	`, ApprovalExpired, now.Unix(), id, ApprovalPending, now.Unix())
	return err
}

// AppendEvent records an entry in event_stream for live telemetry.
func (s *Store) AppendEvent(ctx context.Context, evt EventRecord, now time.Time) (int64, error) {
	evt.CreatedAt = now.Unix()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO event_stream (
			workflow_slug, event_id, idem_key, outcome, http_status, latency_ms, cost_micro_usd, detail, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, evt.WorkflowSlug, evt.EventID, evt.IdemKey, evt.Outcome, evt.HTTPStatus, evt.LatencyMS, evt.CostMicroUSD, evt.Detail, evt.CreatedAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListEvents returns recent event_stream entries ordered newest first.
func (s *Store) ListEvents(ctx context.Context, workflowSlug string, limit int) ([]EventRecord, error) {
	if limit <= 0 || limit > 250 {
		limit = 80
	}
	query := `SELECT id, workflow_slug, event_id, idem_key, outcome, http_status, latency_ms, cost_micro_usd, detail, created_at FROM event_stream`
	var args []any
	if workflowSlug != "" && workflowSlug != "ALL" {
		query += " WHERE workflow_slug = ?"
		args = append(args, workflowSlug)
	}
	query += " ORDER BY id DESC LIMIT ?"
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EventRecord
	for rows.Next() {
		var e EventRecord
		if err := rows.Scan(&e.ID, &e.WorkflowSlug, &e.EventID, &e.IdemKey, &e.Outcome, &e.HTTPStatus, &e.LatencyMS, &e.CostMicroUSD, &e.Detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetDashboardSummary computes real-time aggregate and per-workflow telemetry from SQLite.
func (s *Store) GetDashboardSummary(ctx context.Context, now time.Time) (*GlobalSummary, error) {
	wfs, err := s.ListWorkflows(ctx)
	if err != nil {
		return nil, err
	}

	summary := &GlobalSummary{
		TotalWorkflows: int64(len(wfs)),
		Workflows:      make([]WorkflowWithStats, 0, len(wfs)),
	}

	for _, wf := range wfs {
		hourly, daily, err := s.GetTrailingSpend(ctx, wf.Slug, now)
		if err != nil {
			return nil, err
		}
		var dedupHits int64
		if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(dedup_hits), 0) FROM idempotency_keys WHERE workflow_slug = ?`, wf.Slug).Scan(&dedupHits); err != nil {
			return nil, err
		}
		var pendingDLQ, heldBudget int64
		if err := s.db.QueryRowContext(ctx, `
			SELECT
				COALESCE(SUM(CASE WHEN status = 'PENDING' THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN status = 'HOLD_BUDGET_EXCEEDED' THEN 1 ELSE 0 END), 0)
			FROM dlq_events WHERE workflow_slug = ?
		`, wf.Slug).Scan(&pendingDLQ, &heldBudget); err != nil {
			return nil, err
		}
		var pendingApprovals int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approval_requests WHERE workflow_slug = ? AND status = 'AWAITING_APPROVAL'`, wf.Slug).Scan(&pendingApprovals); err != nil {
			return nil, err
		}
		var totalEvents int64
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM event_stream WHERE workflow_slug = ?`, wf.Slug).Scan(&totalEvents); err != nil {
			return nil, err
		}

		saved := dedupHits * wf.EstimatedCostMicroUSD
		item := WorkflowWithStats{
			Workflow:              wf,
			HourlySpendMicroUSD:   hourly,
			DailySpendMicroUSD:    daily,
			DedupSuppressedCount:  dedupHits,
			DedupSavedMicroUSD:    saved,
			PendingDLQCount:       pendingDLQ,
			HeldBudgetCount:       heldBudget,
			PendingApprovalsCount: pendingApprovals,
			TotalEventsCount:      totalEvents,
		}
		summary.Workflows = append(summary.Workflows, item)

		if wf.BreakerState == BreakerOpen {
			summary.OpenBreakers++
		} else if wf.BreakerState == BreakerHalfOpen {
			summary.HalfOpenBreakers++
		}
		summary.DedupSuppressedTotal += dedupHits
		summary.DedupSavedMicroUSD += saved
		summary.HourlySpendMicroUSD += hourly
		summary.DailySpendMicroUSD += daily
		summary.PendingDLQTotal += pendingDLQ
		summary.HeldBudgetTotal += heldBudget
		summary.PendingApprovalsTotal += pendingApprovals
	}

	return summary, nil
}
