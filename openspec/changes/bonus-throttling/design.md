# Design

> **Approved** by the author on 2026-12-08 ("Accept as drafted"), before the AI design
> review (task 1.1). Written by Claude Code on 2026-12-08; revised on 2026-12-09 after the
> review (`docs/bonus1/ai-review.md`) with the verdicts the author confirmed ("Confirm,
> draft it"). Decisions with real alternatives are in ADRs 0045–0047 (**Accepted**) and
> ADR-0052 (**Accepted**), which supersedes parts of them; this file covers how they fit
> together, the smaller choices, and how the bonus is demonstrated and measured.

## Context

- **Now (M5, `m5-production`):** one coordinator (t3.medium) authenticates every public
  request with an API key (ADR-0027), routes it by the ring to a replica set, and counts it
  in `kv_requests_total{op,code,shard,principal}` with one JSON log line. Keys and scopes
  come from a JSON file of hashes, reloaded every 5 s; in AWS the file is the
  `velmakina-kv/api-keys` secret, written at boot and refreshed by `make rotate-keys`.
  Replicas see only the coordinator (ADR-0040). Nothing limits a key's rate.
- **Measured limits (M5):** the coordinator saturates first (99% CPU at ≈ 3,300 ops/s of
  workload B); 2 replica sets hold write p99 under the scaling edge to ≈ 900 ops/s of
  workload A, 3 sets to ≈ 1,500 (`docs/m5/benchmark.md`).
- **SLIs and alerts (ADRs 0025, 0026, 0030):** availability = 1 − 5xx / all requests per
  hour, 99%; fast burn > 10% over 5 and 1 minutes; budget spent > 1% in an hour; both need
  ≥ 1 request/s. Scaling counts a shard's requests with `shard!=""` (ADR-0032).
- **Clients:** `kvbench` (go-ycsb binding, threads per process, `target` pacing), `kvmcp`
  (one request at a time), `scripts/local-load.sh` (`curl` loops), and operator tools with
  unlimited keys.
- **Money:** ≈ $13.4 of credit left on 2026-12-08, runway to about 2026-12-17.

## Goals / Non-Goals

**Goals:** a quota per key that the coordinator enforces with a token bucket and changes
without a restart; a 429 that tells the client exactly how long to wait and guarantees
nothing was applied; throttling visible per key in metrics, alerts and logs without
distorting the SLIs or the autoscaler; a client that keeps several instances under one
key's quota without configuring how many there are; numbers that show all of this, locally
and in AWS.

**Non-Goals** (beyond the proposal's): changing how the replicas or the ring work; a quota
on admin actions separate from items; persisting bucket state across restarts.

## Decisions

1. **Algorithm: token bucket**, our own (~ 50 lines, `internal/quota`) on the server, with
   a bounded delay: a request whose token comes within 25 ms waits for it (ADR-0052);
   one token per request. Leaky bucket (as a queue and as a
   meter), fixed window, sliding log and sliding counter compared in ADR-0045; runner-up
   sliding counter for per-minute plans.
2. **Quota in the keys file**, `"quota": {"rate", "burst"}` per key, reloaded by the
   existing 5 s watch; bucket per key **name**; no quota = unlimited. ADR-0046.
3. **Enforcement in `observe`**, coordinator only: authenticate → quota → scope → handler;
   a limited key's 403s take a token. ADR-0046, ADR-0052.
4. **429** with `Retry-After` (ceil seconds, ≥ 1), `retryAfterMs` in the body, and
   `KV-Quota-Limit/-Burst/-Instances` on every answer to a limited key. ADR-0046.
5. **Metrics, alert, logs, SLI:** 429s in the existing counter; quota gauges; throttled
   ratio rules over 5 m and 1 m; `ClientThrottled` (info, both windows); a counter of
   paced clients' requests; one aggregated log line per key per 10 s; SLI and budget guard
   without 401, 403 and 429; p99 rules and the scale-in guard with `shard!=""`. ADR-0046,
   ADR-0052.
6. **Several coordinators:** not built; r/K first, usage exchange if skewed, no shared
   bucket. ADR-0046.
7. **Clients:** retry 429 after the wait plus full jitter that doubles, ≤ 3 times;
   `kvbench` paces with `golang.org/x/time/rate`: `kv.ratelimit=auto` from the
   coordinator's instance count (first request alone, burst capped by the server's), `<n>`
   static, or `off`; `kvmcp` reports `throttled`. ADR-0047, ADR-0052.

## How the pieces fit

```
client instance ──► coordinator.observe
  KV-Client-Instance: 7f3a…      │ 1. key valid?            no → 401 (no token)
  Authorization: Bearer …        │ 2. quota.Allow(name, instance)
                                 │      bucket(name): take 1 token (clock read under lock)
                                 │      token within 25 ms → take it ahead, sleep, go on
                                 │      instances(name): seen[7f3a…] = now
                                 │    later → 429, Retry-After, retryAfterMs,
                                 │            counted code=429 shard="",
                                 │            log aggregated per 10 s
                                 │ 3. scope?                no → 403 (token spent)
                                 │ 4. handler → replica set
  ◄── KV-Quota-Limit: 400, KV-Quota-Burst: 100, KV-Quota-Instances: 4
client: rate = 0.9 × 400 / 4 = 90/s, burst min(9, 0.9 × 100 / 4) = 9, shared by its threads
```

**`internal/quota`:**

- `Bucket{rate, burst, tokens, last}` with `Reserve(now, maxDelay) (delay, wait time.Duration, ok bool)`
  and `Set(now, rate, burst)` (the time before a reload counts at the old rate). Refill on use: `tokens = min(burst, tokens + rate × (now − last))`,
  then `last = max(last, now)`; elapsed below zero counts as zero. With less than one token,
  the request takes one in advance if `(1 − tokens)/rate ≤ maxDelay` (tokens may go down to
  `−rate × maxDelay`) and the caller sleeps `delay`; otherwise it is refused with
  `wait = (1 − tokens)/rate`. A new bucket starts full.
- `Limiter`: `map[name]*entry` under a `sync.RWMutex` (write lock only to add or drop an
  entry); each `entry` has its own mutex, its bucket and its instance table
  (`map[id]lastSeen`, at most 256). `Allow(name string, lim *Limit, instance string)` reads
  the clock under the entry's mutex and returns a `Decision{Limited, OK, Delay, Wait, Limit,
  Instances}`; for a nil `lim` (a key without a quota) it returns OK and not limited. It
  takes the name and the quota rather than an `auth.Key`, so `internal/quota` doesn't import
  `internal/auth` and `auth.Key` can carry the quota as a `quota.Limit`. The instance count is recomputed
  when it is older than 1 s, dropping IDs silent for 10 s. A sweep every minute frees
  memory: an entry idle long enough to be full again (`tokens + rate × idle ≥ burst`), and
  at once the entries of names that left the keys file.
- The coordinator's `UseKeys` also gives the limiter the keyring; `auth.Key` carries
  `Quota *quota.Limit` from the file. The limiter keeps each name's refusals until
  `TakeRefusals` (the 10 s log line) and drops entries in `Sweep(limits)`.

**Logging:** the limiter counts refusals per name; a goroutine writes one
`throttled` line per name every 10 s when the count is above zero, then resets it.
`observe` doesn't write its per-request line for a 429 but still counts it and records its
latency. Requests carrying `KV-Client-Instance` are also counted in
`kv_quota_paced_requests_total{principal, refused}`.

**Validation of the keys file** (extends ADR-0027's): `quota.rate` a number > 0 and ≤
100,000; `quota.burst` an integer between 1 and 100,000; keys with the same name carry
the same `quota` or none. Anything else makes the file invalid, with the existing behaviour (refuse at start, keep the old keys on reload).

**`kvbench`** (`bench/capstonekv`): the process's `rate.Limiter` (`golang.org/x/time/rate`)
is created in `Create`; `do` calls `Wait(ctx)` before each request and each retry, sends
`KV-Client-Instance` in `auto` mode, and in `auto` lets only the first request through
until its answer arrives (a `sync.Once` and a channel the other threads wait on). It reads
the quota headers from each answer under a mutex and calls `SetLimit`/`SetBurst` when
`limit / instances` or the burst changes. On 429 retry *k* sleeps the advertised wait plus
a random time up to `J × 2^(k−1)`, `J = max(wait, 10 × instances / limit)`, at most 3
times. `Close` prints the summary line.

**`kvmcp`:** `outcome(429)` → `throttled`; the tool result carries `retry_after_ms`; the
store client retries up to 3 times first, waiting as above (it doesn't pace).

## How it is demonstrated and measured

Local first (Docker Compose, `make local-up`, 2 replica sets), then one AWS lab session.
Throughputs and 429 shares come from Prometheus (`kv_requests_total` by principal and
code), latencies from go-ycsb's summaries and the dashboard, instance counts from
`kv_quota_client_instances`. Results go in `docs/bonus1/throttling.md`, raw output in
`docs/bonus1/evidence/`.

| # | Where | What runs | What it shows | Pass |
| --- | --- | --- | --- | --- |
| L1 | unit tests | bucket with a fake clock (reservation, non-monotonic times, idle drop); limiter reload, sweep, instance cap and 1 s recount; a `-race` test of 64 goroutines on one key; `observe` order and headers; log aggregation; `kvbench` pacing, first-request-alone, jitter and retry against an `httptest` server, including a herd test; `kvmcp` outcome; `promtool` rule tests with the review's numbers | each rule of the spec | `make test`, `promtool test rules` green; accepted ≤ `burst + rate × (T + 25 ms)` |
| L1s | unit tests | fake-clock simulation of leaky bucket (queue and meter), token bucket, fixed window, sliding log and sliding counter on the same traces: steady excess, a burst at a window edge, idle then burst, synchronised retries | the brief's four algorithms compared in code | a table of accepted requests, most accepted in any 1 s and refusal clustering per algorithm and trace, in `docs/bonus1/throttling.md` |
| L0 | local | calibration of the flooder: `kvbench`, `off`, `ops` key, threads raised until `tenant-b`'s p99 visibly worsens | that L2's neighbour can hurt at all | the thread count is recorded and used in L2 |
| L2 | local | the calibrated flooder on `tenant-a` (quota 100/s), 10 min, while `kvbench` runs workload A on `tenant-b` at 300 ops/s; then the same with `tenant-a`'s quota removed; and `tenant-b` alone | the noisy neighbour is held to its quota; the other tenant doesn't notice it | `tenant-a` accepted ≤ 100/s + its burst; `ClientThrottled` fires for `tenant-a` only; `tenant-b`: no 429, p99 within 20% of the run with no neighbour, and visibly worse in the run without the quota |
| L3 | local | 4 `kvbench` processes on `tenant-b` (400/s), 16 threads each, `target=200` each (demand 800/s), 3 min per mode: `off`, static `100`, static `200` (N mistaken as 2), `auto`; then `auto` again with 96 threads | the horizontally scaled client with and without coordination, and without the herd | `auto` (both thread counts) and static `100`: accepted ≤ 400/s, 429s < 1% of requests; `off` and static `200`: accepted ≤ 400/s too, with 429s far above 1% (recorded, with the retries they cost) |
| L3b | local | `auto` and `off`: one process at `target=400`, three at `target=20` | ADR-0047's accepted downside, equal shares under uneven demand | 429s < 1% in `auto`; utilisation (accepted / quota) recorded for both modes |
| L4 | local | `auto`: 2 processes for 2 min, then 2 more for 3 min, then back to 2 | instances joining and leaving | `kv_quota_client_instances` 2 → 4 → 2 (the drop within 11 s); 429s < 1% over the whole run; accepted ≈ 360/s except within 10 s of a join or leave |
| L5 | local | during L2, `tenant-a`'s rate changed 100 → 200 in `secrets/api-keys.json` | reload without restart | accepted rate steps within 10 s; no restart, no failed request |
| L6 | local | the limiter's cost: a Go benchmark of `Allow` under `b.RunParallel` on one hot key; workload B near the coordinator's saturation with the `ops` key and then a key whose quota is above the load; pprof during the second; `tenant-a` flooded with 429s at rising rates | what the limiter and a refusal cost on the component that saturates first | ns/op and allocations; maximum throughput with and without the limiter, difference recorded; the share of `quota.*` in the profile; coordinator CPU per 1,000 429s/s and the 429 rate at which `tenant-b`'s p99 moves |
| A1 | AWS | L2 and L3 (`auto` and `off`) with the bench client instance | the same in the cloud | as L2 and L3 |
| A2 | AWS, optional | L6's workload B part, if the session has time | the limiter's cost on the t3.medium coordinator | as L6 |

The AWS session is run by the author (deploy, `make secrets` with the new keys file,
`make down-app`); Claude Code runs the read-only checks and writes up the evidence, with
account IDs replaced by `<ACCOUNT_ID>`.

## Risks / Trade-offs

- The limiter sits on the hot path of the component that saturates first → per-bucket
  locks, measured in L6 (and A2 if there is time).
- The bounded delay holds a goroutine and a connection for up to 25 ms, at most
  `rate × 25 ms` per key → bounded by the quotas; a key at its quota sees its p99 rise by
  up to 25 ms, visible in L3.
- The SLI change could be read as moving the goalposts → only refusals made before routing
  (401, 403, 429) leave the denominator, the reason and examples are in ADR-0046 and
  ADR-0052, and `rules_test.yml` holds them.
- Two tenants within their quotas can still breach the write SLO (one token per request,
  ADR-0052 decision 8) → stated in the write-up; cost units stay a non-goal.
- Equal shares waste quota with uneven instances → accepted (ADR-0047), measured in L3b.
- One lab session left in the budget → the local runs answer every question first; the
  AWS session repeats L2 and L3, and A2 only if there is time.

## Migration Plan

- Keys files without `quota` load unchanged: every key stays unlimited until a quota is
  written. `make keys` makes the new keys only with `FORCE=1` (it refuses to overwrite);
  locally that is run once, in AWS `make secrets` + `make rotate-keys`.
- Clients without the new code keep working: they get 429 (not 5xx) and the quota headers,
  which they ignore.
- Rollback: remove the `quota` fields (reload) or deploy the previous release.

## Open Questions

- None blocking. The demo quotas (100/s and 400/s) may be scaled in AWS if the bench
  client's own limits get in the way; the change is a keys-file edit, recorded with the
  evidence.
