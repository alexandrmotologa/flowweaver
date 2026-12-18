# FlowWeaver Reliability and Security Model

## Idempotency State Machine

Every inbound webhook resolves a key `K`:

- If `X-Idempotency-Key` is provided, `K` uses that header value (trimmed, max 256 bytes).
- Otherwise, `K` is computed as `sha256(workflowSlug + ":" + canonicalPayload)`.

Canonicalization parses valid JSON objects and re-encodes keys in lexicographical order without insignificant whitespace. Array element order is preserved. Non-JSON payloads are hashed verbatim.

State transitions inside `idempotency_keys`:

- New or expired (`expires_at <= now`) key: inserted or replaced with `state = IN_FLIGHT`.
- Existing `IN_FLIGHT` key within timeout: returns `409 Conflict` with `IN_FLIGHT_DEDUP`. If the lock is older than `timeout_ms + 30s`, a new request can reclaim it.
- Existing key with mismatched `request_hash`: returns `422 Unprocessable Entity` with `IDEMPOTENCY_PAYLOAD_MISMATCH`.
- Existing `SUCCEEDED` key within TTL: returns the stored HTTP status and body with `X-FlowWeaver-Dedup: hit` and increments `dedup_hits`.

## Sliding-Window Spend Circuit Breaker

All monetary values use integer micro-dollars (`1 USD = 1,000,000 microUSD`) to avoid floating-point drift.

1. Before forwarding, the breaker sums `RESERVED` and `COMMITTED` rows in `spend_ledger` for `created_at >= now - 3600` (hourly) and `created_at >= now - 86400` (daily).
2. If `trailing + estimatedCost > cap` while `CLOSED`, the breaker opens (`breaker_state = OPEN`, `breaker_opened_at = now`).
3. While `OPEN`, if `now >= breaker_opened_at + breaker_cooldown_seconds`, the gateway moves to `HALF_OPEN` and admits one probe request (`half_open_probe_in_flight = true`).
4. If the probe receives `2xx`, the breaker returns to `CLOSED`. If it fails or hits budget, the breaker returns to `OPEN`.
5. Workflows that stay `OPEN` hold inbound webhooks in `dlq_events` (`status = HOLD_BUDGET_EXCEEDED`) so customer events are retained for batch replay once budget resets or caps increase.

## Cryptographic Approval Tokens

Approval tokens sign the canonical string:

`id + "|" + workflowSlug + "|" + action + "|" + nonce + "|" + expiresAtUnix`

Verification checks:

1. Recomputed HMAC-SHA256 matches the presented signature using `hmac.Equal`.
2. `expiresAtUnix > now` (otherwise HTTP `410 Gone`).
3. Atomic SQLite update `WHERE id = ? AND status = 'AWAITING_APPROVAL' AND nonce = ? AND expires_at > ?` affects exactly one row (otherwise HTTP `409 Conflict` if already used).

## Anti-SSRF and Secret Hygiene

- Target URLs must use `http` or `https`.
- DNS resolution and dial-time IP checks block loopback (`127.0.0.0/8`, `::1`), RFC1918 (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), link-local and cloud metadata (`169.254.0.0/16`, `fe80::/10`), CGNAT (`100.64.0.0/10`), and unspecified/multicast addresses.
- Passing `--allow-local-targets` permits loopback and private network targets for local n8n instances and the built-in simulator, while continuing to block `169.254.169.254` metadata addresses.
- Inbound headers matching sensitive names (`Authorization`, `X-Api-Key`, `X-Stripe-Signature`, `Cookie`, `Set-Cookie`, `Proxy-Authorization`, or names containing `secret`, `token`, `key`, `password`) are masked as `[REDACTED]` before SQLite persistence and UI display.
