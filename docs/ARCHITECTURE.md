# FlowWeaver Architecture

FlowWeaver is a self-hosted Go 1.27 proxy and operations console that sits between external webhook senders and downstream n8n workflows. It stores all operational state in a local SQLite database configured in WAL mode and embeds its web console directly inside the compiled binary.

## Request Lifecycle

1. An external sender (Stripe, CRM, Telegram, or an internal caller) sends `POST /ingest/:workflowSlug` with an optional `X-Idempotency-Key` header.
2. The gateway validates the workflow slug against `^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]?$`, enforces the 512 KB request body limit, and applies per-workflow token-bucket rate limiting.
3. The idempotency engine normalizes JSON keys recursively (or hashes raw bytes for non-JSON payloads) to produce a SHA-256 request digest. Under a single SQLite transaction, it either acquires an `IN_FLIGHT` lock, returns `409 Conflict` if an identical request is currently running, returns `422 Unprocessable Entity` if the same key carries a different payload hash, or replays the cached response if the key previously succeeded.
4. The spend circuit breaker evaluates the workflow's trailing 60-minute and 24-hour USD spend in micro-dollars (`int64`). If projected spend exceeds either cap, the breaker transitions to `OPEN` and parks the payload in `dlq_events` with status `HOLD_BUDGET_EXCEEDED` (HTTP `202 Accepted`) instead of dropping the webhook.
5. If the workflow requires human sign-off (`require_human_approval` or payload amount above threshold), FlowWeaver stores the request in `approval_requests`, generates time-bounded HMAC-SHA256 tokens for approve and reject actions, and returns HTTP `202 Accepted`. When approved, the gateway re-evaluates the spend circuit breaker before forwarding.
6. Otherwise, FlowWeaver reserves estimated spend in `spend_ledger`, checks the downstream URL against the anti-SSRF validator at configuration, redirect, and TCP dial time, signs the outbound body with `X-FlowWeaver-Sig` (`t=<unix>,v1=<hex>`), propagates safe correlation headers (`X-Request-Id`, `X-Correlation-Id`, `Traceparent`, `Tracestate`), and forwards the payload to n8n.
7. On `2xx` response from n8n, FlowWeaver commits the spend entry, caches the response on the idempotency record, and publishes an update to the deadline-free SSE stream (`GET /api/events/stream`). On `4xx`/`5xx` or network failure, FlowWeaver refunds the estimated reservation and writes the failed payload to `dlq_events` for inspection, JSON patching, dismissal, or replay.
8. When `FLOWWEAVER_ADMIN_TOKEN` is configured, administrative mutation endpoints require `Authorization: Bearer <token>` verified in constant time.

## Storage Layout

SQLite WAL (`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;`) stores six core tables:

- `workflows`: Workflow definitions, downstream target URLs, hourly/daily spend caps, approval flags, and breaker state (`CLOSED`, `OPEN`, `HALF_OPEN`).
- `idempotency_keys`: Composite `(workflow_slug, idem_key)` lock records, canonical SHA-256 digests, cached HTTP responses, hit counters, and TTL expiration timestamps.
- `spend_ledger`: Micro-dollar (`int64`) append-only cost entries (`RESERVED`, `COMMITTED`, `REFUNDED`) queried over trailing 1-hour and 24-hour windows.
- `dlq_events`: Captured failures and budget-held events with original JSON, operator-patched JSON, versioned patch history, redacted headers, and attempt counters.
- `approval_requests`: Pending human-in-the-loop approvals with single-use nonces, expiration timestamps, and decision audit metadata.
- `event_stream`: Chronological telemetry feed powering the operations console and SSE stream.
