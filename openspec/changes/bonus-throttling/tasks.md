# Tasks

> Group 1 is the spec gate: no code until 1.5 is done. AWS writes (deploys, secrets,
> deletes) are run by the author; Claude Code runs local tests and read-only checks. Every
> generated line is explained to the author before it is committed, and every agent
> interaction gets a row in `AGENT_WORKLOG.md`.

## 1. Spec gate

- [ ] 1.1 AI design review of this change and ADRs 0045–0047 from a fresh session with no project context; transcript and verdicts in `docs/bonus1/ai-review.md`; ADRs, design and specs revised per the verdicts the author confirms
- [x] 1.2 Author reviews proposal, design, specs and ADRs 0045–0047 and sets them to `Accepted` in chat (done 2026-12-08, "Accept as drafted", before 1.1; what 1.1 changes goes in new ADRs); ADR-0025 and ADR-0030 get "Superseded in part by ADR-0046" lines (texts unchanged); ADR-0027's "throttling is Bonus 1" gets a pointer to ADR-0046
- [ ] 1.3 Branch rebased on `main` once M5 (PR #7) is merged, or kept on `m5-production` until then
- [x] 1.4 `openspec validate bonus-throttling --strict` passes
- [x] 1.5 Spec-only commit (no code); push the branch

## 2. Token bucket and limiter

- [ ] 2.1 `internal/quota`: `Bucket` (`Take(now)`, `Set(rate, burst)`; refill on use, starts full, negative elapsed as zero) — tests with a fake clock: burst then refusal; one token back after exactly 1/r; wait = (1 − tokens)/r; `Set` keeps tokens capped at the new burst
- [ ] 2.2 `Limiter`: entries per key name with their own mutex, instance table (≤ 256 IDs, 10 s window, invalid IDs as `-`), sweep of entries idle for 10 minutes and of names that left the keys file, refusal counts per name for the aggregated log — tests: two keys with one name share a bucket; a rate change applies on the next request; the 257th ID doesn't raise the count; an instance silent for 10 s drops out

## 3. Keys file

- [ ] 3.1 `internal/auth`: `Key.Quota` (`rate`, `burst`) and its validation (rate in (0, 100000], burst in [1, 100000]) — tests: a file with `rate: 0` refused at `Load`; the same file at reload keeps the old keys; a file without quotas loads as before
- [ ] 3.2 `scripts/new-api-keys.sh`: quotas for `mcp` and `mcp-delete` (20/s, burst 20); new keys `tenant-a` (read, write; 100/s, burst 50) and `tenant-b` (read, write; 400/s, burst 100); header comment updated; local keys remade with `FORCE=1`

## 4. Coordinator

- [ ] 4.1 `observe`: authenticate → scope → quota → handler; 429 with `Retry-After` (ceil seconds, ≥ 1) and `{"error", "retryAfterMs"}`; `KV-Quota-Limit/-Burst/-Instances` on every answer to a limited key; no per-request log line for a 429; one `throttled` line per key per 10 s — handler tests: 401 and 403 take no token; `/health/*` and `/version` never 429; a refused PUT leaves the item unchanged; headers on a 200; `Retry-After: 1` for a 12 ms wait
- [ ] 4.2 Gauges `kv_quota_rate`, `kv_quota_burst`, `kv_quota_client_instances` by principal — metrics test
- [ ] 4.3 `api/openapi.yaml`: 429 on every public operation, the quota headers, `KV-Client-Instance` — the contract test passes

## 5. Monitoring

- [ ] 5.1 `monitoring/rules.yml`: availability SLI, `kv:errors:ratio_rate*` and the budget alerts' traffic guard without `code="429"`; `shard!=""` on the p99 recording rules; `kv:throttled:ratio_rate5m` by principal; `ClientThrottled` (info) — `promtool test rules` cases: ADR-0046's example (500/s at 20% 5xx plus 4,500/s of 429) fires `ErrorBudgetFastBurn`; 429s alone fire nothing but `ClientThrottled`; 30 s of throttling doesn't fire it; existing cases still pass
- [ ] 5.2 Dashboard "Quotas" row (accepted rate against `kv_quota_rate`, 429s/s, client instances per key) — `scripts/grafana-check.py` passes
- [ ] 5.3 Runbook entry `ClientThrottled` in `docs/m4/runbook.md`: what it means, how to see which client, how to raise a quota locally and in AWS

## 6. Clients

- [ ] 6.1 `bench/capstonekv`: `kv.ratelimit` (`off` | n | `auto`), one bucket per process, `KV-Client-Instance` in `auto`, rate from the quota headers, 429 retry (wait × up to 1.1, ≤ 3 retries), summary line at `Close` — tests against an `httptest` server: `auto` with `KV-Quota-Instances: 4` and limit 400 paces at 90/s; a 429 then a 200 is one success; four 429s are one failure and no fifth request
- [ ] 6.2 `cmd/kvmcp`: the same retry, then outcome `throttled` with `retry_after_ms` — tool test with the fake store
- [ ] 6.3 `scripts/local-load.sh`: an optional key argument (default stays the `ops` key from `KV_API_KEY`); still unpaced

## 7. Local demonstration and measurements

- [ ] 7.1 `make test`, `promtool test rules` and `make local-up` with the new keys; smoke test passes
- [ ] 7.2 L2 noisy neighbour: `tenant-a` with `local-load.sh` (32 writers, 5 min) while `kvbench` runs workload A on `tenant-b` at 300 ops/s; the same with `tenant-a`'s quota removed; and `tenant-b` alone — accepted rates, 429 shares, `tenant-b`'s p99 in all three, `ClientThrottled` firing for `tenant-a` only
- [ ] 7.3 L3 horizontal client: 4 `kvbench` processes on `tenant-b`, `target=200` each, 3 min per mode (`off`, `100`, `200`, `auto`) — accepted rate, 429 share, time waited per mode
- [ ] 7.4 L4 instances 2 → 4 → 2 in `auto`; L5 `tenant-a`'s rate 100 → 200 while L2 runs — `kv_quota_client_instances` and accepted rate over time from Prometheus
- [ ] 7.5 `docs/bonus1/throttling.md` (local section): the algorithm comparison in short, each run's numbers against the design's pass column, dashboard screenshots, what didn't match and why; raw output in `docs/bonus1/evidence/local.txt`

## 8. AWS lab session (run by the author)

- [ ] 8.1 `aws sts get-caller-identity --profile academy`; `make release`; `make secrets` with the new keys file and `make rotate-keys` (or a fresh `make up-app MONITORING=true BENCH=true`); smoke passes
- [ ] 8.2 A1: L2 and L3 (`auto` and `off`) from the bench client instance
- [ ] 8.3 A2: workload A at 1,500 ops/s with the `ops` key, then with a key whose quota (5,000/s) is above the load — write and read p99, coordinator CPU
- [ ] 8.4 `make down-app`; evidence in `docs/bonus1/evidence/aws-session.txt` (account IDs as `<ACCOUNT_ID>`); cost of the session in `docs/bonus1/throttling.md`

## 9. Wrap-up

- [ ] 9.1 `docs/bonus1/throttling.md` (AWS section, conclusions: which algorithm and why, what the horizontally scaled client achieved, what it costs); README row for Bonus 1
- [ ] 9.2 `AGENT_WORKLOG.md` rows for every step; `openspec validate bonus-throttling --strict`
