# `flowweaver`: Architecture, Engineering and Release Master Plan

> Enterprise reliability gateway for n8n and webhook-driven AI workflows: idempotency deduplication, LLM spend circuit breaker, Dead-Letter Queue (DLQ) replay, and HMAC human approvals.
> Target positioning: Enterprise AI Automation Architect, Go Backend Systems Engineer, n8n Infrastructure Specialist.
> Deployment model: Standalone **Go 1.27 binary + embedded Operations Console (`http://127.0.0.1:8090`) + exportable n8n Workflow Pack (`n8n/`) + Dockerfile/Compose**. **Vercel deployment omitted intentionally** (self-hosted stateful webhook/DLQ proxy infrastructure; verified live natively against real local Go daemon, SQLite WAL store, simulated downstream n8n webhook endpoints, and Playwright headless Chromium).

## 1. Executive Summary and Strategic Positioning

### 1.1 Real-World Business Problem
Companies build mission-critical automations in n8n (order processing, CRM sync, Stripe billing triggers, AI ticket triage), then hit three production reliability gaps when traffic scales:
1. **Duplicate webhook storms:** Payment providers or CRMs retry webhook deliveries during temporary slowness, causing n8n to charge customers, create invoices, or trigger LLM calls twice for the same `event_id`.
2. **Silent workflow failures with lost payloads:** When a downstream OpenAI/CRM endpoint returns `429` or `502`, failed n8n executions sit buried in execution logs without structured payload diffing, safe patching, or one-click batch replay.
3. **Runaway LLM retry loops & unauthenticated approval callbacks:** Infinite retry loops burn API spend in minutes, while unprotected resume-webhook URLs inside Slack/Telegram approvals lack cryptographic HMAC verification.

### 1.2 Ecosystem Positioning (0% Overlap)
Clear functional boundaries across companion workflow, webhook, and AI reliability repositories:
- [`n8n-nodes-guardrails`](https://github.com/alexandrmotologa/n8n-nodes-guardrails): In-workflow npm node package handling PII masking and prompt injection checks inside an individual n8n execution step.
- [`n8n-enterprise-ai-pack`](https://github.com/alexandrmotologa/n8n-enterprise-ai-pack): Domain workflow blueprints for AP 3-way invoice matching, B2B lead qualification, and pgvector RAG inside n8n.
- [`n8nflow-guard`](https://github.com/alexandrmotologa/n8nflow-guard): Static Go CLI linter and SAST scanner for exported n8n workflow JSON files with SARIF output.
- [`swarmpulse`](https://github.com/alexandrmotologa/swarmpulse): Observability trace scrubber for multi-agent execution telemetry.
- [`idemgate`](https://github.com/alexandrmotologa/idemgate): Generic Java/Spring Boot HTTP idempotency sidecar implementing IETF Draft-04 for arbitrary REST services backed by Redis/Caffeine.
- [`hookrelay`](https://github.com/alexandrmotologa/hookrelay): Outbound webhook delivery engine (replaces Svix/Hookdeck) where internal apps publish events and `hookrelay` signs and delivers them to external customer endpoints.
- [`hook-trap`](https://github.com/alexandrmotologa/hook-trap): Local Python/FastAPI developer webhook catcher and WebSocket request inspector for local tunnel-free testing.
- [`tokencircuit`](https://github.com/alexandrmotologa/tokencircuit): TypeScript/Fastify reverse proxy sitting in front of LLM provider APIs (`/v1/chat/completions`, `/v1/messages`) for cross-provider failover and model downgrading.
- `flowweaver` (this project): An inbound **n8n Webhook Governance & Reliability Proxy** written in Go 1.27 with SQLite WAL persistence. It sits directly between external webhook senders (Stripe, CRM, Telegram) and downstream n8n workflows, combining atomic SHA-256 idempotency locking, a per-workflow sliding-window LLM spend circuit breaker that holds over-budget webhooks instead of dropping them, an interactive Dead-Letter Queue (DLQ) JSON patch-and-replay console, single-use HMAC-SHA256 human approval links, and ready-to-import n8n wrapper templates.

### 1.3 Portfolio, GitHub and LinkedIn Positioning
- GitHub metadata coupling (14 topics across 4 dimensions):
  - Primary Domain: `workflow-reliability`, `n8n-enterprise`, `webhook-gateway`, `ai-governance`
  - Protocols / Formats: `hmac-sha256`, `n8n-workflows`, `rest-api`, `json-schema`
  - Engineering Patterns: `idempotency`, `dead-letter-queue`, `circuit-breaker`, `human-in-the-loop`
  - Stack / Category: `go`, `sqlite`, `docker` (we pick 14: `workflow-reliability`, `n8n-enterprise`, `webhook-gateway`, `ai-governance`, `hmac-sha256`, `n8n-workflows`, `rest-api`, `json-schema`, `idempotency`, `dead-letter-queue`, `circuit-breaker`, `human-in-the-loop`, `go`, `sqlite`)
- 60-second demo hook: Fire duplicate webhook requests (`evt_991`) into **flowweaver** and watch the Go gateway process the first while returning `DUPLICATE_SUPPRESSED` (`0` wasted downstream/LLM runs) for the second; trip the **Hourly LLM Spend Circuit Breaker** cleanly while preserving excess events in `HOLD_BUDGET_EXCEEDED`; inject a downstream `503` failure to land an execution in the **DLQ Inspector**, patch one invalid field in the JSON payload, trigger an **HMAC-signed Human Approval**, and replay it to `200 OK`.

## 2. System Architecture

```
+-----------------------------------------------------------------------+
|       External Event Ingress (Stripe / CRM / Telegram -> n8n)         |
|   HTTP POST /ingest/:workflowSlug  +  X-Idempotency-Key Header        |
+-----------------------------------------------------------------------+
                                   |
                                   v
+-----------------------------------------------------------------------+
|             Go 1.27 Reliability Proxy Core (internal/)                |
|                                                                       |
|  +-----------------------------+     +-----------------------------+  |
|  | Idempotency & Replay Guard  |---->| Sliding Spend Circuit Break |  |
|  | - SQLite WAL key lock       |     | - Tracks hourly/daily USD   |  |
|  | - Canonical body SHA-256    |     | - Trips OPEN on budget cap  |  |
|  | - Dedups concurrent storms  |     | - Fails fast or holds queue |  |
|  +-----------------------------+     +-----------------------------+  |
|                                                    |                  |
|                                                    v                  |
|  +-----------------------------------------------------------------+  |
|  |     Downstream Forwarder, HMAC Signer & Dead-Letter Queue       |  |
|  |  - Anti-SSRF target validation + configurable timeout           |  |
|  |  - Failed runs captured in `dlq_events` w/ diff & patch replay  |  |
|  |  - High-risk workflows paused for HMAC-signed Human Sign-Off    |  |
|  +-----------------------------------------------------------------+  |
+-------------------------------------|---------------------------------+
                                      |
             +------------------------+------------------------+
             v                                                 v
+-------------------------------+         +-----------------------------+
|  n8n Downstream Workflows     |         |  Embedded Go Ops Console    |
|  - Verified `X-FlowWeaver-Sig`|         |  - Live Circuit Gauge       |
|  - Exportable JSON templates  |         |  - DLQ Diff & Replay Button |
|    (`n8n/*.json`)             |         |  - Signed Approval Queue    |
+-------------------------------+         +-----------------------------+
```

## 3. Mathematical, Algorithmic and Security Rules

### 3.1 Idempotency State Machine & Edge Cases
Each inbound event resolves an idempotency key `K`: either explicit `X-Idempotency-Key` header or deterministic `sha256(workflowSlug + ":" + canonicalJsonBody)` inside configurable deduplication TTL (default `24h`).
- Canonical JSON hashing recursively sorts object keys and strips insignificant whitespace before hashing so `{"b":2,"a":1}` and `{"a": 1, "b": 2}` map to the same digest. Non-JSON payloads hash raw bytes.
- Key enters `IN_FLIGHT` under an atomic SQLite transaction before forwarding; concurrent identical arrivals receive `409 Conflict` (`IN_FLIGHT_DEDUP`) without double execution.
- Reusing an existing `X-Idempotency-Key` with a different canonical body hash returns `422 Unprocessable Entity` (`IDEMPOTENCY_PAYLOAD_MISMATCH`).
- Expired keys (`expires_at <= now`) are purged and replaced atomically when a new event arrives with the same key. Stale `IN_FLIGHT` locks older than `timeout_ms + 30s` can be recovered safely instead of locking a key indefinitely after a crash.
- Completed key transitions to `SUCCEEDED` storing original status/body so retries return the cached response identically (`X-FlowWeaver-Dedup: hit`) and increment `dedup_hits`.

### 3.2 Sliding-Window LLM Cost Circuit Breaker
- Maintains exact micro-cent ledger (`int64`, `1 USD = 100,000,000 microcents` or `1,000,000` micro-dollars; let us standardize on `1 USD = 1,000,000 microUSD` (`1 microUSD = $0.000001`, i.e., micro-dollars) so `int64` holds up to `$9.2e12` with zero floating-point rounding drift) per workflow across trailing `60-minute` (`hourlyCap`) and `24-hour` (`dailyCap`) sliding windows.
- Budget reservation & refund: before forwarding, FlowWeaver reserves `estimated_cost` in `spend_ledger` (`RESERVED`). On `2xx` completion it marks `COMMITTED` (or adjusts to actual spend when n8n reports real token cost via `POST /api/spend/report`). On `5xx`/timeout failure routed to DLQ, the reservation transitions to `REFUNDED` so failed deliveries do not permanently lock budget.
- Breaker states: `CLOSED` -> `OPEN` (when projected + trailing spend exceeds cap, blocking automatic forwarding while preserving incoming payloads safely in `dlq_events` as `HOLD_BUDGET_EXCEEDED` with HTTP `202 Accepted` instead of dropping customer webhooks!) -> `HALF_OPEN` (automatic cooldown transition or manual probe allowing 1 in-flight test execution; `2xx` closes the breaker, failure re-opens it).

### 3.3 Cryptographic HMAC-SHA256 Approval Links & Dead-Letter Replay
- Workflows flagged `requireHumanApproval: true` (or payloads whose `amount_usd` / `estimated_cost_usd` exceeds `approval_threshold`) park in `AWAITING_APPROVAL` and generate time-bounded HMAC-SHA256 signed action tokens (`id|workflowSlug|action|nonce|expiresAt`), verified via `crypto/hmac` constant-time equality (`hmac.Equal`), with a single-use nonce atomically burned in SQLite on use.
- Reusing an already consumed approval token returns `409 Conflict` (`APPROVAL_ALREADY_CONSUMED`); an expired token returns `410 Gone` (`APPROVAL_EXPIRED`).
- DLQ entries support **Patch-and-Replay**: operator edits malformed JSON fields in the console, saves a versioned override snapshot in `patch_history_json`, and replays deterministically with an incremented `attemptCount`. Batch replay enforces bounded concurrency (`4` workers) and respects open circuit breakers unless explicitly forced.

### 3.4 Security & Validation Guardrails
- Anti-SSRF validation blocks forwarding targets on private/loopback/link-local/CGNAT/metadata CIDRs (`127.0.0.0/8`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `169.254.0.0/16`, `100.64.0.0/10`, `::1`, `fe80::/10`, `fc00::/7`) at both URL registration and TCP dial time (preventing DNS rebinding) unless explicit `--allow-local-targets` flag is set for local n8n/test receivers (which still blocks cloud metadata `169.254.169.254`).
- Inbound request bodies capped at `512 KB`; strict workflow slug sanitization (`^[a-z0-9][a-z0-9-]{0,62}[a-z0-9]?$`).
- Per-workflow/IP token-bucket rate limiting protects gateway memory during webhook floods.
- All secrets (`FLOWWEAVER_HMAC_SECRET`, webhook auth headers) stay strictly in `.env` / environment variables; sensitive headers (`Authorization`, `X-Api-Key`, `X-Stripe-Signature`, `Cookie`, etc.) are masked as `[REDACTED]` before storing in SQLite audit tables or rendering in UI payloads.
- Outbound deliveries include `X-FlowWeaver-Sig: t=<unix>,v1=<hex_hmac_sha256>` computed over `<unix>.<rawBody>` so n8n workflows can verify authenticity before executing.

## 4. Core Workflows, Human Gates and Visual Identity

### 4.1 Differentiated Visual Identity (Anti-Template Rule)
- **Design Genre & Palette:** *Dark Mission-Control Telemetry Console* (embedded inside the Go binary, zero heavy frontend build required): Deep Obsidian (`#090D16`), Panel Slate (`#111827`), Hairline Zinc (`#1F2937`), Signal Lime (`#22C55E` for Healthy/Deduped), Circuit Amber (`#F59E0B` for Held/Approvals), Breaker Crimson (`#EF4444` for DLQ/Open Breaker), and `IBM Plex Mono` (`tabular-nums`).
- **Distinct Home (`/`) Architecture:** Opens directly with a **Live Workflow Topology & Circuit-Breaker Status Bar (`CLOSED | HALF_OPEN | OPEN` gauges + Dedup Savings Counter)** above a **3-Tab Operational Workbench (`Dead-Letter Queue & Replay` | `Approval Hold Queue` | `Live Event Stream & Chaos Tester`)**, plus built-in **Webhook Traffic Simulator** so any evaluator testing the Go binary locally can trigger duplicates, `503` drops, spend trips, and recoveries in 1 click without needing external Stripe/n8n servers running.

## 5. UX, Accessibility and Verification Targets

- **Language:** Clean English-only UI (`EN`) across Go CLI flags and Embedded Web Console.
- **No Mockups:** Real HTTP requests through the compiled Go 1.27 server, real SQLite WAL database persistence across restarts, real cryptographic HMAC verification (`crypto/hmac`), and real downstream HTTP target receiver (supporting instant `200`, `503`, or latency injection).
- **Responsive & WCAG 2.1 AA:** Embedded console verified via Playwright across `320px` to `1920px` (`0` overflow, `white-space: nowrap; flex-shrink: 0` on controls) + `accesslumens` (`0` Critical/Serious issues).
- **Release Distribution:** Omit Vercel deploy; publish Go source + n8n templates + Dockerfile/Compose on GitHub, with real Dark Ops Console screenshots and Go CLI demo GIF (`docs/images/flowweaver_demo.gif`).

## 6. Directory Structure

```text
flowweaver/
├── cmd/flowweaver/main.go                   # CLI runner (`serve`, `replay`, `stats`, `--allow-local-targets`)
├── internal/
│   ├── gateway/                             # HTTP ingest, idempotency lock & downstream forwarder
│   ├── breaker/                             # Sliding-window USD spend circuit breaker
│   ├── dlq/                                 # Dead-Letter Queue storage, JSON patching & replay worker
│   ├── approval/                            # Single-use HMAC-SHA256 human approval tokens
│   ├── security/                            # Anti-SSRF validator, header secret redactor
│   ├── store/                               # SQLite WAL engine & migrations
│   └── ui/                                  # Embedded Dark Mission-Control HTML/CSS/JS assets
├── n8n/
│   ├── flowweaver-order-guard.json          # Exportable n8n workflow with HMAC verify + callback
│   └── flowweaver-ai-dlq-recovery.json      # Exportable n8n DLQ error-handler workflow
├── docs/
│   ├── ARCHITECTURE.md
│   ├── RELIABILITY_MODEL.md
│   └── images/
├── go.mod
├── Dockerfile
├── docker-compose.yml
├── .env.example
├── LICENSE
├── README.md
└── MASTER_PLAN.md
```

## 7. Implementation and Verification Roadmap

1. **Phase 1: Go Core Engines (`internal/gateway/`, `internal/breaker/`, `internal/approval/`, `internal/security/`)**
   - Implement atomic SQLite idempotency locking, sliding-window circuit breaker, single-use HMAC approval token verification, anti-SSRF validator, and `go test ./...`.
2. **Phase 2: DLQ Replay Worker, Built-in Target Simulator & n8n Pack (`internal/dlq/`, `n8n/`)**
   - Build `/ingest/:slug`, `/api/dlq/:id/replay`, `/api/approvals/:id/decide`, `/api/workflows`, built-in fault-injectable n8n simulator endpoint, and real importable n8n JSON blueprints.
3. **Phase 3: Embedded Dark Ops Web Console (`internal/ui/`)**
   - Build responsive Dark Mission-Control console with live circuit-breaker gauges, side-by-side JSON payload patch editor, approval decision cards, and 1-click chaos traffic tester.
4. **Phase 4: Real Verification, Branding, Media & Portfolio Sync**
   - Run `go test ./...` + `go vet ./...`, launch live local server, verify duplicate suppression + breaker trip + HMAC approval + DLQ replay via Playwright across `320px..1920px` + `accesslumens`, capture logo, screenshots, and demo GIF (`docs/images/flowweaver_demo.gif`), and update README.
