# Proposal

> **Approved** by the author on 2026-12-08 ("Accept as drafted"), before the AI design
> review (task 1.1). Written by Claude Code on 2026-12-08 from the
> brief's Bonus 1 ("API throttling"), ADR-0027 (which defers per-key rate limiting here),
> the coordinator's request path, the M4 SLIs and alerts (ADRs 0025, 0026, 0030) and the M5
> benchmark. The decisions are in ADRs 0045–0047, all **Accepted**. No code until this change
> is committed (CLAUDE.md, rule 1).

## Why

Since M4 every client has an API key with a name, but nothing limits what one key can
send: one script with 64 `curl` loops is enough to drive the coordinator's latency up and
make M5's autoscaler add a replica set, and an agent that loops on writes (ADR-0027's
risk) has no ceiling. The brief's Bonus 1 asks for usage quotas per client, enforced on the
server and respected on the client, and for extra credit, per-client quotas and a client
that stays within its quota while horizontally scaled.

## What Changes

- **Per-key quotas, token bucket.** A key in the keys file may carry
  `"quota": {"rate": r, "burst": b}`; the coordinator keeps a token bucket per key name and
  refuses a request when the bucket is empty. The four algorithms the brief names are
  compared in ADR-0045; keys without a quota stay unlimited (`ops`, `probe`, `ops-agent`).
  `mcp` and `mcp-delete` get 20 requests/s; two demo keys, `tenant-a` (100/s) and
  `tenant-b` (400/s), are added. Reloaded with the keys file, no restart. ADR-0045,
  ADR-0046.
- **429 Too Many Requests** with `Retry-After` (whole seconds) and the exact wait in the
  body (`retryAfterMs`), answered before routing, so nothing was applied and the request
  can be repeated. Every answer to a limited key carries `KV-Quota-Limit`,
  `KV-Quota-Burst` and `KV-Quota-Instances`. ADR-0046.
- **Enforced at the coordinator only**, after the key and scope checks; 401 and 403 cost no
  token. Replicas don't see keys and get no quota logic. How quotas would hold with several
  coordinators is decided but not built (there is one). ADR-0046.
- **Metrics and an alert.** Throttled requests are `kv_requests_total{code="429"}` with
  their principal; new gauges `kv_quota_rate`, `kv_quota_burst`,
  `kv_quota_client_instances`; a throttled-share recording rule; alert `ClientThrottled`
  (info); a "Quotas" row on the dashboard; a runbook entry. Throttled requests are logged
  once per key per 10 s. ADR-0046.
- **The availability SLI leaves out 429s** (and so does the budget alerts' traffic guard),
  so a flooding client can't dilute a real outage below the burn-rate thresholds; the p99
  recording rules ignore requests with no shard. Supersedes in part ADR-0025 and ADR-0030.
- **Clients.** Every client retries a 429 after the advertised wait plus jitter, at most 3
  times. `kvbench` gets a per-process token bucket, `kv.ratelimit=auto|<n>|off`: in `auto`
  each instance sends a random `KV-Client-Instance` ID, the coordinator counts the
  instances of each key seen in the last 10 s, and each instance paces at
  `0.9 × limit / instances`. `kvmcp` reports a 429 as the outcome `throttled`.
  `local-load.sh` stays unpaced, as the demo's client that ignores its quota. ADR-0047.
- **Demonstrated and measured** locally first (noisy neighbour, a client scaled from 2 to 4
  instances, quota reload, unit tests), then in one AWS lab session, including the
  limiter's cost on the coordinator. Results in `docs/bonus1/`.

## Capabilities

### New Capabilities

- `api-throttling`: per-key quotas in the keys file, the token bucket at the coordinator,
  the 429 answer and its headers, client instance counting, throttling metrics, alert, log
  aggregation, and the SLI that leaves out 429s.
- `client-rate-limiting`: what every client does with a 429, `kvbench`'s pacing modes, a
  horizontally scaled client staying within its quota, and `kvmcp`'s `throttled` outcome.

### Modified Capabilities

None in `openspec/specs/`. The availability SLI and the latency recording rules belong to
M4's `observability` capability, which is not archived yet (it lives in
`changes/m4-monitoring`); where this change alters them it is written as requirements of
`api-throttling`, as M5 did for M2–M4 behaviour.

## Non-Goals

- Capacity units per operation (a write costing more than a read), daily or monthly
  quotas, billing.
- A limit on the store as a whole, or load shedding in the replicas: overload stays the
  autoscaler's job (ADR-0032).
- Limits per source address for unauthenticated requests.
- A second coordinator, and a quota shared between coordinators (designed in ADR-0046, not
  built).
- Demand-weighted shares between a client's instances (ADR-0047's accepted downside).
- Changing quotas through an API.

## Impact

- Code: new `internal/quota` (bucket, limiter, instance table); `internal/auth` (the
  `quota` field and its validation); `internal/coordinator` (`observe`: the quota step, 429,
  headers, gauges, aggregated log line); `bench/capstonekv` (`kv.ratelimit`, 429 retry,
  summary line); `cmd/kvmcp` (`throttled` outcome, retry); `scripts/new-api-keys.sh`,
  `scripts/local-load.sh`; `api/openapi.yaml` (429, headers).
- Monitoring: `monitoring/rules.yml` and `rules_test.yml` (SLI without 429, `shard!=""` on
  p99, throttled ratio, `ClientThrottled`), the dashboard's "Quotas" row,
  `docs/m4/runbook.md` (`ClientThrottled`).
- Infra: none. The quotas travel in the existing `velmakina-kv/api-keys` secret.
- Depends on M5 (`m5-production`, PR #7): built on its coordinator and keys; merges after it.
- AWS: one lab session of ≈ 2 hours with the two base replica sets (no scaling), run by
  the author: ≈ $1–2 by M5 session 4's rates (an hour of load moves ≈ $0.4 of data between
  AZs). ≈ $13.4 of the credit was left on 2026-12-08, with a runway to about 2026-12-17
  (`docs/m5/cost.md`), so the session has to happen before then.
