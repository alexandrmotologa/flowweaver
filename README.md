# FlowWeaver

Self-hosted inbound webhook governance and reliability gateway for n8n and webhook-driven AI automations.

FlowWeaver is a single Go 1.27 binary backed by SQLite in WAL mode with an embedded operations console. It sits in front of n8n webhooks to stop duplicate execution storms, cap runaway LLM spend with a sliding-window circuit breaker, hold high-risk executions behind single-use HMAC-SHA256 approval links, and capture failed payloads in an interactive Dead-Letter Queue (DLQ) for inline JSON patching and replay.

## Ecosystem Positioning

FlowWeaver fills a distinct layer among workflow and webhook tools:

- `n8n-nodes-guardrails`: In-workflow npm node for PII masking and prompt injection checks inside a single n8n step.
- `n8n-enterprise-ai-pack`: Domain n8n workflow templates for AP matching, lead qualification, and RAG.
- `n8nflow-guard`: Static Go CLI security linter for exported n8n workflow JSON files.
- `swarmpulse`: Multi-agent observability trace scrubber in Go.
- `idemgate`: Generic Java/Spring Boot HTTP idempotency sidecar using IETF Draft-04 with Redis or Caffeine.
- `hookrelay`: Outbound webhook delivery engine for publishing signed events to external customer endpoints.
- `hook-trap`: Local Python/FastAPI developer webhook catcher and request inspector.
- `tokencircuit`: TypeScript/Fastify reverse proxy sitting in front of LLM provider APIs for failover and model downgrading.
- `flowweaver`: Inbound n8n webhook reliability proxy combining atomic SHA-256 idempotency, sliding-window USD spend breaking with zero-drop budget holds, cryptographic human approvals, interactive DLQ payload patch-and-replay, and importable n8n wrapper blueprints.

## Core Capabilities

- **Atomic Idempotency Guard**: Resolves `X-Idempotency-Key` or canonical SHA-256 body digests in SQLite WAL transactions. Suppresses duplicate retries (`X-FlowWeaver-Dedup: hit`), serializes concurrent identical arrivals (`409 Conflict`), and rejects reused keys with altered payloads (`422 Unprocessable Entity`).
- **Sliding-Window LLM Spend Circuit Breaker**: Tracks trailing 60-minute and 24-hour micro-dollar spend per workflow. Reserves estimated cost before forwarding, refunds reservations on downstream `5xx`/timeouts, accepts actual token spend callbacks from n8n (`POST /api/spend/report`), and holds excess webhooks safely in `HOLD_BUDGET_EXCEEDED` instead of dropping them.
- **Dead-Letter Queue Patch and Replay**: Captures downstream errors (`4xx`, `5xx`, timeouts) with redacted headers and original JSON. Operators can inspect, edit malformed fields with live JSON validation, save versioned patch snapshots, and replay individually or in bounded batches.
- **Single-Use HMAC-SHA256 Human Approvals**: Workflows marked `require_human_approval` (or payloads exceeding a configured USD threshold) pause in `AWAITING_APPROVAL` and issue time-bounded, constant-time verified, single-use nonce tokens.
- **Anti-SSRF and Outbound Signing**: Blocks private, loopback, link-local, and cloud metadata IPs at URL validation and TCP dial time (with `--allow-local-targets` for local n8n testing while still blocking `169.254.169.254`). Signs every forwarded delivery with `X-FlowWeaver-Sig`.
- **Embedded Operations Console and Chaos Simulator**: Served directly from the binary at `http://127.0.0.1:8090` with live circuit-breaker gauges, DLQ JSON editor, approval queue, live SSE event stream, and a built-in fault-injectable n8n webhook receiver.

## Quick Start

### Run natively with Go

```bash
cp .env.example .env
go test ./...
go run ./cmd/flowweaver serve --allow-local-targets
```

Open `http://127.0.0.1:8090` in your browser.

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

- `n8n/flowweaver-order-guard.json`: Receives forwarded webhooks from FlowWeaver, verifies the `X-FlowWeaver-Sig` (`t=...,v1=...`) header using constant-time HMAC-SHA256, processes the order, and posts real token spend back to `POST /api/spend/report`.
- `n8n/flowweaver-ai-dlq-recovery.json`: n8n Error Trigger workflow that captures failed executions and forwards structured failure context to FlowWeaver for operator inspection and replay.

## Documentation

- [Architecture](docs/ARCHITECTURE.md)
- [Reliability and Security Model](docs/RELIABILITY_MODEL.md)
- [Master Plan](MASTER_PLAN.md)

## License

[MIT](LICENSE)
