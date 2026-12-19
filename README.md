<p align="center">
  <img src="docs/images/logo.png?raw=true" alt="FlowWeaver Logo" width="130" style="border-radius: 24px;" />
</p>

<h1 align="center">FlowWeaver</h1>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.27-00ADD8?style=flat&logo=go&logoColor=white" alt="Go 1.27" />
  <img src="https://img.shields.io/badge/SQLite-WAL%20Mode-003B57?style=flat&logo=sqlite&logoColor=white" alt="SQLite WAL" />
  <img src="https://img.shields.io/badge/HMAC-SHA256-10B981?style=flat" alt="HMAC-SHA256" />
  <img src="https://img.shields.io/badge/n8n-Webhook%20Gateway-FF6D5A?style=flat&logo=n8n&logoColor=white" alt="n8n Compatible" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue?style=flat" alt="MIT License" /></a>
</p>

<p align="center">
  Self-hosted inbound webhook governance and reliability gateway for n8n and webhook-driven AI automations.
</p>

<p align="center">
  <img src="docs/images/flowweaver_demo.gif" alt="FlowWeaver Live Execution Demo" width="100%" />
</p>

FlowWeaver is a single Go 1.27 binary backed by SQLite in WAL mode with an embedded operations console. It sits in front of n8n webhooks to stop duplicate execution storms, cap runaway LLM spend with a sliding-window circuit breaker, hold high-risk executions behind single-use HMAC-SHA256 approval links, and capture failed payloads in an interactive Dead-Letter Queue (DLQ) for inline JSON patching and replay.

## Ecosystem Positioning

FlowWeaver fills a distinct layer among companion workflow and webhook tools with zero functional duplication:

- [`n8n-nodes-guardrails`](https://github.com/alexandrmotologa/n8n-nodes-guardrails): In-workflow npm node for PII masking and prompt injection checks inside a single n8n step.
- [`n8n-enterprise-ai-pack`](https://github.com/alexandrmotologa/n8n-enterprise-ai-pack): Domain n8n workflow templates for AP matching, lead qualification, and RAG.
- [`n8nflow-guard`](https://github.com/alexandrmotologa/n8nflow-guard): Static Go CLI security linter for exported n8n workflow JSON files.
- [`swarmpulse`](https://github.com/alexandrmotologa/swarmpulse): Multi-agent observability trace scrubber in Go.
- [`idemgate`](https://github.com/alexandrmotologa/idemgate): Generic Java/Spring Boot HTTP idempotency sidecar using IETF Draft-04 with Redis or Caffeine.
- [`hookrelay`](https://github.com/alexandrmotologa/hookrelay): Outbound webhook delivery engine for publishing signed events to external customer endpoints.
- [`hook-trap`](https://github.com/alexandrmotologa/hook-trap): Local Python/FastAPI developer webhook catcher and request inspector.
- [`tokencircuit`](https://github.com/alexandrmotologa/tokencircuit): TypeScript/Fastify reverse proxy sitting in front of LLM provider APIs for failover and model downgrading.
- `flowweaver`: Inbound n8n webhook reliability proxy combining atomic SHA-256 idempotency, sliding-window USD spend breaking with zero-drop budget holds, cryptographic human approvals, interactive DLQ payload patch-and-replay, and importable n8n wrapper blueprints.

## Core Capabilities

- **Atomic Idempotency Guard**: Resolves `X-Idempotency-Key` or canonical SHA-256 body digests in SQLite WAL transactions. Suppresses duplicate retries (`X-FlowWeaver-Dedup: hit`), serializes concurrent identical arrivals (`409 Conflict`), and rejects reused keys with altered payloads (`422 Unprocessable Entity`).
- **Sliding-Window LLM Spend Circuit Breaker**: Tracks trailing 60-minute and 24-hour micro-dollar spend (`int64`) per workflow using rounded USD conversions. Reserves estimated cost before forwarding, refunds reservations on downstream errors, accepts actual token spend callbacks from n8n (`POST /api/spend/report`), and holds excess webhooks safely in `HOLD_BUDGET_EXCEEDED` instead of dropping them.
- **Dead-Letter Queue Patch and Replay**: Captures downstream errors (`4xx`, `5xx`, timeouts) and budget holds with redacted headers and original JSON. Operators can inspect line diffs, edit malformed fields with live JSON validation, save versioned patch snapshots, dismiss obsolete items, or replay individually and in bounded batches.
- **Single-Use HMAC-SHA256 Human Approvals**: Workflows marked `require_human_approval` (or payloads exceeding a configured USD threshold) pause in `AWAITING_APPROVAL` and issue time-bounded, constant-time verified, single-use nonce tokens. Approved executions still honor open spend circuit breakers before forwarding.
- **Anti-SSRF and Outbound Signing**: Blocks private, loopback, link-local, and cloud metadata IPs at URL validation, redirect, and TCP dial time (with `--allow-local-targets` for local n8n testing while still blocking `169.254.169.254`). Signs every forwarded delivery with `X-FlowWeaver-Sig` and propagates safe correlation headers (`X-Request-Id`, `X-Correlation-Id`, `Traceparent`).
- **Embedded Operations Console and Chaos Simulator**: Served directly from the binary at `http://127.0.0.1:8090` over a deadline-free SSE stream with live circuit-breaker gauges, workflow editor, DLQ diff inspector, approval queue, and a built-in fault-injectable n8n webhook receiver.

## Interface Gallery

| DLQ Inspector & Live JSON Diff | HMAC Approval Hold Queue |
| :---: | :---: |
| ![FlowWeaver DLQ Inspector](docs/images/flowweaver_dashboard.png) | ![FlowWeaver Approval Queue](docs/images/flowweaver_approvals.png) |

| Chaos Tester & Live Event Stream | Mobile Responsive Console (375px) |
| :---: | :---: |
| ![FlowWeaver Chaos Stream](docs/images/flowweaver_chaos_stream.png) | ![FlowWeaver Mobile View](docs/images/flowweaver_mobile.png) |

## Quick Start

### Run natively with Go

```bash
cp .env.example .env
go test ./...
go run ./cmd/flowweaver serve --allow-local-targets
```

Open `http://127.0.0.1:8090` in your browser.

### Optional Admin Token Protection

When exposing FlowWeaver beyond localhost (such as in Docker or LAN environments), set `FLOWWEAVER_ADMIN_TOKEN` in `.env`. Management endpoints (`POST/DELETE /api/workflows`, `POST /api/workflows/{slug}/breaker`, `POST /api/dlq/*`, `POST /api/sim/*`, `POST /api/spend/report`) will require `Authorization: Bearer <token>`, while `/ingest/{slug}` stays open for external webhooks and `/api/approvals/{id}/decide` verifies its own single-use HMAC token.

### CLI Subcommands

```bash
# Start the proxy and embedded web console
flowweaver serve --addr 127.0.0.1:8090 --db ./flowweaver.db --allow-local-targets

# Print workflow telemetry, breaker states, and dedup savings
flowweaver stats --db ./flowweaver.db

# Replay a specific DLQ item or all pending items from the CLI
flowweaver replay --db ./flowweaver.db --id <dlq-id> --allow-local-targets
flowweaver replay --db ./flowweaver.db --all-pending --allow-local-targets
```

### Run with Docker

```bash
docker compose up --build
```

## Importing the n8n Workflow Pack

The `n8n/` directory contains two ready-to-import workflows:

- `n8n/flowweaver-order-guard.json`: Receives forwarded webhooks with `rawBody: true`, verifies `X-FlowWeaver-Sig` (`t=...,v1=...`) against raw payload bytes using constant-time HMAC-SHA256, processes the order, and posts actual token spend back to `POST /api/spend/report`.
- `n8n/flowweaver-ai-dlq-recovery.json`: n8n Error Trigger workflow that captures failed executions and forwards structured failure context to FlowWeaver for operator inspection and replay.

## Documentation

- [Architecture](docs/ARCHITECTURE.md)
- [Reliability and Security Model](docs/RELIABILITY_MODEL.md)
- [Master Plan](MASTER_PLAN.md)

## License

[MIT](LICENSE)
