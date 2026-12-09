# Tasks

> Group 1 is the spec gate: no code until 1.5 is done. AWS writes (deploys, secrets,
> deletes) are run by the author; Claude Code runs local tests and read-only checks. Every
> generated line is explained to the author before it is committed, and every agent
> interaction gets a row in `AGENT_WORKLOG.md`.

## 1. Spec gate

- [x] 1.1 AI design review of this change and ADRs 0045–0047 from a fresh session with no project context; transcript and verdicts in `docs/bonus1/ai-review.md`; ADRs, design and specs revised per the verdicts the author confirms
- [x] 1.2 Author reviews proposal, design, specs and ADRs 0045–0047 and sets them to `Accepted` in chat (done 2026-12-08, "Accept as drafted", before 1.1; what 1.1 changes goes in new ADRs); ADR-0025 and ADR-0030 get "Superseded in part by ADR-0046" lines (texts unchanged); ADR-0027's "throttling is Bonus 1" gets a pointer to ADR-0046
- [x] 1.3 Branch rebased on `main` once M5 (PR #7) is merged, or kept on `m5-production` until then
- [x] 1.4 `openspec validate bonus-throttling --strict` passes
- [x] 1.5 Spec-only commit (no code); push the branch
- [x] 1.6 ADR-0052 (the verdicts of 1.1) reviewed and set to `Accepted` by the author; ADRs 0045, 0046, 0047 and 0032 get "Superseded in part by ADR-0052" lines (texts unchanged); `docs/bonus1/ai-review.md`, ADR-0052 and the revised proposal, design, specs and tasks in a spec-only commit; push

## 2. Token bucket and limiter

- [x] 2.1 `internal/quota`: `Bucket` (`Reserve(now, maxDelay)`, `Set(now, rate, burst)`, which counts the time before a reload at the old rate; refill on use, starts full, negative elapsed as zero, `last = max(last, now)`, reservation down to `−rate × maxDelay`) — tests with a fake clock: burst then refusal; one token back after exactly 1/r; wait = (1 − tokens)/r counting reservations; a request within 25 ms waits, beyond it is refused; non-monotonic times never refill twice; `Set` keeps tokens capped at the new burst
- [x] 2.2 `Limiter`: entries per key name with their own mutex, the clock read under it, instance table (≤ 256 IDs, 10 s window, recounted when older than 1 s, invalid IDs as `-`), a minute sweep of entries that would be full anyway and of names that left the keys file, refusal counts per name for the aggregated log — tests: two keys with one name share a bucket; a rate change applies on the next request; the 257th ID doesn't raise the count; an instance silent for 10 s drops out within 11 s; a rate-0.01, burst-30 key idle 11 minutes finds ≈ 6.6 tokens; `-race`: 64 goroutines on one key (400/s, burst 100) for 10 s allow ≤ 4,110
- [x] 2.3 Algorithm simulation (L1s) in `internal/quota`'s tests: leaky bucket (queue and meter), token bucket, fixed window, sliding log, sliding counter on the same fake-clock traces (steady excess, a burst at a window edge, idle then burst, synchronised retries); the table it prints goes in `docs/bonus1/throttling.md`
- [x] 2.4 `BenchmarkAllow` under `b.RunParallel` on one hot key (L6)

## 3. Keys file

- [x] 3.1 `internal/auth`: `Key.Quota` (`rate`, `burst`) and its validation (rate in (0, 100000], burst in [1, 100000], keys with the same name carry the same quota or none) — tests: a file with `rate: 0` refused at `Load`; the same file at reload keeps the old keys; two `tenant-a` keys, one without a quota, refused; a file without quotas loads as before
- [x] 3.2 `scripts/new-api-keys.sh`: quotas for `mcp` and `mcp-delete` (20/s, burst 20); new keys `tenant-a` (read, write; 100/s, burst 50) and `tenant-b` (read, write; 400/s, burst 100); header comment updated; local keys remade with `FORCE=1`

## 4. Coordinator

- [x] 4.1 `observe`: authenticate → quota (sleep the delay when within 25 ms) → scope → handler; 429 with `Retry-After` (ceil seconds, ≥ 1) and `{"error", "retryAfterMs"}`; `KV-Quota-Limit/-Burst/-Instances` on every answer to a limited key; no per-request log line for a 429; one `throttled` line per key per 10 s — handler tests: 401 takes no token, 403 takes one; `/health/*` and `/version` never 429; a refused PUT leaves the item unchanged; headers on a 200; a request 1 ms after the bucket empties waits ≈ 1.5 ms and succeeds; `Retry-After: 1` for a 30 ms wait
- [x] 4.2 Gauges `kv_quota_rate`, `kv_quota_burst`, `kv_quota_client_instances` by principal; counter `kv_quota_paced_requests_total{principal, refused}` — metrics test
- [x] 4.4 `internal/scale`: `rateQuery` counts only `shard!=""` — executor test with refused requests in the fake metrics
- [x] 4.3 `api/openapi.yaml`: 429 on every public operation, the quota headers, `KV-Client-Instance` — the contract test passes

## 5. Monitoring

- [x] 5.1 `monitoring/rules.yml`: availability SLI, `kv:errors:ratio_rate*` and the budget alerts' traffic guard without `code=~"401|403|429"`; `shard!=""` on the p99 recording rules; `kv:throttled:ratio_rate5m` and `…_rate1m` by principal; `ClientThrottled` (info, both windows) — `promtool test rules` cases: ADR-0046's example (500/s at 20% 5xx plus 4,500/s of 429) fires `ErrorBudgetFastBurn`, and so does the same with 4,500/s of 401; 429s alone fire nothing but `ClientThrottled`; 500/s for 30 s on a 100/s key, then 90/s, doesn't fire it; existing cases still pass
- [x] 5.2 Dashboard "Quotas" row (accepted rate against `kv_quota_rate`, 429s/s, client instances, refused share of paced requests per key) — `scripts/grafana-check.py` passes
- [x] 5.3 Runbook entry `ClientThrottled` in `docs/m4/runbook.md`: what it means, how to see which client, how to raise a quota locally and in AWS

## 6. Clients

- [x] 6.1 `bench/capstonekv`: `kv.ratelimit` (`off` | n | `auto`) on one `golang.org/x/time/rate` limiter per process, retries through it; `KV-Client-Instance` and the first request alone in `auto`; rate and burst from the quota headers (`min(rate/10, 0.9 × burst / instances)`, ≥ 1); static burst `max(1, n/10)`; 429 retry (wait + up to `J × 2^(k−1)`, ≤ 3 retries); summary line at `Close` — tests against an `httptest` server: `auto` with `KV-Quota-Instances: 4`, limit 400 and burst 100 paces at 90/s with burst 9; burst 10 at limit 1,000 gives a client burst of 9; 96 threads send one request before the first answer; a 429 then a 200 is one success; four 429s are one failure and no fifth request; 100 refusals with one `retryAfterMs` retry spread over the jitter window
- [x] 6.2 `cmd/kvmcp`: the same retry and jitter (no pacing), then outcome `throttled` with `retry_after_ms` — tool test with the fake store
- [x] 6.3 `scripts/local-load.sh`: an optional key argument (default stays the `ops` key from `KV_API_KEY`); still unpaced

## 7. Local demonstration and measurements

- [x] 7.1 `make test`, `promtool test rules` and `make local-up` with the new keys; smoke test passes
- [x] 7.2 L0 calibration: `kvbench` `off` with the `ops` key, threads raised until `tenant-b`'s p99 visibly worsens; L2 noisy neighbour: that flooder on `tenant-a` for 10 min while `kvbench` runs workload A on `tenant-b` at 300 ops/s; the same with `tenant-a`'s quota removed; and `tenant-b` alone — accepted rates, 429 shares, `tenant-b`'s p99 in all three, `ClientThrottled` firing for `tenant-a` only
- [x] 7.3 L3 horizontal client: 4 `kvbench` processes on `tenant-b`, 16 threads and `target=200` each, 3 min per mode (`off`, `100`, `200`, `auto`), then `auto` with 96 threads; L3b: one process at `target=400` and three at 20, `auto` and `off` — accepted rate, 429 share, utilisation, time waited per mode
- [x] 7.4 L4 instances 2 → 4 → 2 in `auto`; L5 `tenant-a`'s rate 100 → 200 while L2 runs — `kv_quota_client_instances` and accepted rate over time from Prometheus
- [x] 7.6 L6 limiter cost: `BenchmarkAllow`; workload B near the coordinator's saturation with the `ops` key and with a key whose quota is above the load (maximum throughput), pprof during the second (`quota.*` share); `tenant-a` flooded with 429s at rising rates (coordinator CPU per 1,000 429s/s, the rate at which `tenant-b`'s p99 moves)
- [x] 7.5 `docs/bonus1/throttling.md` (local section): the algorithm comparison in short, each run's numbers against the design's pass column, dashboard screenshots, what didn't match and why; raw output in `docs/bonus1/evidence/local.txt`

## 8. AWS lab session (run by the author)

- [x] 8.1 `aws sts get-caller-identity --profile academy`; `make release`; `make quota-key`, then `make secrets` with the new keys file (it also uploads the `tenant-a`, `tenant-b` and `quota-big` key values for the bench client) and `make rotate-keys` (or a fresh `make up-app MONITORING=true BENCH=true`); smoke passes
- [x] 8.2 A1: L2 and L3 (`auto` and `off`) from the bench client instance: `make bench-aws BENCH_SCRIPT=throttle-aws.sh`, rows from the monitor's Prometheus with `scripts/throttle-rows.py`. No quota changes in the session: L2's unlimited neighbour is the `ops` key (no quota), as in L0
- [x] 8.3 A2: L6's maximum throughput with and without the limiter (workload B; `ops` against `quota-big`, then `ops` again for the order's effect) and the 429 floods at rising rates, on the t3.medium coordinator. Not optional any more: the local runs could not measure them (the Mac's disk and swap; the author's decision on 2026-12-09, «L6 в AWS»); with 7.6's other parts done locally, 7.6 is ticked when this is
- [x] 8.4 `make down-app`; evidence in `docs/bonus1/evidence/aws-session.txt` (account IDs as `<ACCOUNT_ID>`); cost of the session in `docs/bonus1/throttling.md`

## 9. Wrap-up

- [x] 9.1 `docs/bonus1/throttling.md` (AWS section, conclusions: which algorithm and why, what the horizontally scaled client achieved, what it costs); README row for Bonus 1
- [x] 9.2 `AGENT_WORKLOG.md` rows for every step; `openspec validate bonus-throttling --strict`

## 10. The latency SLI without the quota wait (ADR-0054, after the AWS session)

- [x] 10.1 `observe`/`admit`: record the token wait on the request; `kv_request_duration_seconds` gets `took − wait`; new histogram `kv_quota_wait_seconds{principal}` (buckets up to 25 ms) for every admitted request that waited; `quota_wait_ms` on the log line — handler tests: a waiting request is timed without its wait and its wait is recorded; a request that doesn't wait leaves the new histogram untouched; the log line
- [x] 10.2 Dashboard: a "token wait p99 per key" panel in the Quotas row; runbook `ClientThrottled`: a key at its quota can see up to 25 ms more than the SLI
- [x] 10.3 `docs/bonus1/throttling.md`: the open point in the conclusions marked as changed by ADR-0054 (AWS L2's alert explained, not re-measured); `AGENT_WORKLOG.md` row; `openspec validate bonus-throttling --strict`
