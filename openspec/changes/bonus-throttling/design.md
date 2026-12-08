# Design

> **Approved** by the author on 2026-12-08 ("Accept as drafted"), before the AI design
> review (task 1.1). Written by Claude Code on 2026-12-08.
> Decisions with real alternatives are in ADRs 0045–0047 (all **Accepted**); this file
> covers how they fit together, the smaller choices, and how the bonus is demonstrated and
> measured.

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

1. **Algorithm: token bucket**, our own (~ 50 lines, `internal/quota`), time passed in so
   tests use a fake clock; one token per request. Leaky bucket (as a queue and as a
   meter), fixed window, sliding log and sliding counter compared in ADR-0045; runner-up
   sliding counter for per-minute plans.
2. **Quota in the keys file**, `"quota": {"rate", "burst"}` per key, reloaded by the
   existing 5 s watch; bucket per key **name**; no quota = unlimited. ADR-0046.
3. **Enforcement in `observe`**, coordinator only: authenticate → scope → quota → handler.
   ADR-0046.
4. **429** with `Retry-After` (ceil seconds, ≥ 1), `retryAfterMs` in the body, and
   `KV-Quota-Limit/-Burst/-Instances` on every answer to a limited key. ADR-0046.
5. **Metrics, alert, logs, SLI:** 429s in the existing counter; quota gauges; throttled
   ratio rule; `ClientThrottled` (info); one aggregated log line per key per 10 s; SLI and
   budget guard without 429s; p99 rules with `shard!=""`. ADR-0046.
6. **Several coordinators:** not built; r/K first, usage exchange if skewed, no shared
   bucket. ADR-0046.
7. **Clients:** retry 429 after the wait plus jitter, ≤ 3 times; `kvbench` paces with
   `kv.ratelimit=auto` from the coordinator's instance count, `<n>` static, or `off`;
   `kvmcp` reports `throttled`. ADR-0047.

## How the pieces fit

```
client instance ──► coordinator.observe
  KV-Client-Instance: 7f3a…      │ 1. key valid?            no → 401 (no token)
  Authorization: Bearer …        │ 2. scope?                no → 403 (no token)
                                 │ 3. quota.Allow(name, instance, now)
                                 │      bucket(name): take 1 token
                                 │      instances(name): seen[7f3a…] = now
                                 │    empty → 429, Retry-After, retryAfterMs,
                                 │            counted code=429 shard="",
                                 │            log aggregated per 10 s
                                 │ 4. handler → replica set
  ◄── KV-Quota-Limit: 400, KV-Quota-Burst: 100, KV-Quota-Instances: 4
client: rate = 0.9 × 400 / 4 = 90/s, burst 9, shared by its threads
```

**`internal/quota`:**

- `Bucket{rate, burst, tokens, last}` with `Take(now) (ok bool, wait time.Duration)` and
  `Set(rate, burst)`. Refill on use: `tokens = min(burst, tokens + rate × (now − last))`;
  elapsed below zero counts as zero. A new bucket starts full.
- `Limiter`: `map[name]*entry` under a `sync.RWMutex` (write lock only to add or drop an
  entry); each `entry` has its own mutex, its bucket and its instance table
  (`map[id]lastSeen`, at most 256). `Allow(key auth.Key, instance string, now)` returns
  `(ok, wait, Quota{limit, burst, instances})`; for a key without a quota it returns ok
  and no quota. A sweep every minute drops entries idle for 10 minutes and instance IDs
  older than 10 s.
- The coordinator's `UseKeys` also gives the limiter the keyring; `auth.Key` carries
  `Quota *Quota` from the file.

**Logging:** the limiter counts refusals per name; a goroutine writes one
`throttled` line per name every 10 s when the count is above zero, then resets it.
`observe` doesn't write its per-request line for a 429 but still counts it and records its
latency.

**Validation of the keys file** (extends ADR-0027's): `quota.rate` a number > 0 and ≤
100,000; `quota.burst` an integer between 1 and 100,000. Anything else makes the file
invalid, with the existing behaviour (refuse at start, keep the old keys on reload).

**`kvbench`** (`bench/capstonekv`): the process's limiter is created in `Create`; `do`
waits for a token before each request (`ctx`-aware), sends `KV-Client-Instance` in `auto`
mode, reads the quota headers from each answer under a mutex and sets the bucket when
`limit / instances` changes, and on 429 sleeps the advertised wait × (1 + up to 0.1 random)
and repeats, at most 3 times. `Close` prints the summary line.

**`kvmcp`:** `outcome(429)` → `throttled`; the tool result carries `retry_after_ms`; the
store client retries up to 3 times first, waiting as above.

## How it is demonstrated and measured

Local first (Docker Compose, `make local-up`, 2 replica sets), then one AWS lab session.
Throughputs and 429 shares come from Prometheus (`kv_requests_total` by principal and
code), latencies from go-ycsb's summaries and the dashboard, instance counts from
`kv_quota_client_instances`. Results go in `docs/bonus1/throttling.md`, raw output in
`docs/bonus1/evidence/`.

| # | Where | What runs | What it shows | Pass |
| --- | --- | --- | --- | --- |
| L1 | unit tests | bucket with a fake clock; limiter reload, sweep, instance cap; `observe` order and headers; log aggregation; `kvbench` pacing and retry against an `httptest` server; `kvmcp` outcome; `promtool` rule tests | each rule of the spec | `make test`, `promtool test rules` green |
| L2 | local | `local-load.sh` with `tenant-a` (quota 100/s), 32 writers, 5 min, while `kvbench` runs workload A on `tenant-b` at 300 ops/s; then the same with `tenant-a`'s quota removed | the noisy neighbour is held to its quota; the other tenant doesn't notice it | `tenant-a` accepted ≤ 100/s + its burst; `ClientThrottled` fires for `tenant-a` only; `tenant-b`: no 429, p99 within 20% of a run with no neighbour (and visibly worse in the run without the quota) |
| L3 | local | 4 `kvbench` processes on `tenant-b` (400/s), each with `target=200` (demand 800/s), 3 min per mode: `off`, static `100`, static `200` (N mistaken as 2), `auto` | the horizontally scaled client with and without coordination | `auto` and static `100`: accepted ≤ 400/s, 429s < 1% of requests; `off` and static `200`: accepted ≤ 400/s too (the coordinator holds the line), with 429s far above 1% (recorded, with the retries they cost) |
| L4 | local | `auto`: 2 processes for 2 min, then 2 more for 3 min, then back to 2 | instances joining and leaving | `kv_quota_client_instances` 2 → 4 → 2 (the drop within 10 s); 429s < 1% over the whole run; accepted ≈ 360/s throughout |
| L5 | local | during L2, `tenant-a`'s rate changed 100 → 200 in `secrets/api-keys.json` | reload without restart | accepted rate steps within 10 s; no restart, no failed request |
| A1 | AWS | L2 and L3 (`auto` and `off`) with the bench client instance | the same in the cloud | as L2 and L3 |
| A2 | AWS | workload A at 1,500 ops/s target with the `ops` key (no quota), then with a key whose quota (5,000/s) is above the load | the limiter's cost on the coordinator, the first thing to saturate | write and read p99 and coordinator CPU (`process_cpu_seconds_total`) within run-to-run noise; the difference is recorded either way |

The AWS session is run by the author (deploy, `make secrets` with the new keys file,
`make down-app`); Claude Code runs the read-only checks and writes up the evidence, with
account IDs replaced by `<ACCOUNT_ID>`.

## Risks / Trade-offs

- The limiter sits on the hot path of the component that saturates first → per-bucket
  locks, measured in A2.
- The SLI change could be read as moving the goalposts → only 429 leaves the denominator,
  the reason and an example are in ADR-0046, and `rules_test.yml` holds the example.
- Equal shares waste quota with uneven instances → accepted (ADR-0047), visible in L3/L4
  numbers if it happens.
- One lab session left in the budget → the local runs answer every question first; the
  AWS session repeats two of them and adds A2.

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
