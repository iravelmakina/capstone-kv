# ADR-0052: Throttling after the AI design review

- Status: **Accepted** — 2026-12-09 by Iryna Velmakina (author) in chat ("Accept and
  commit"). Drafted with Claude Code from the verdicts in `docs/bonus1/ai-review.md`, which
  she confirmed ("Confirm, draft it").
- Date: 2026-12-09
- Supersedes in part:
  - ADR-0045: the server never delays a request (it may now delay one by up to 25 ms,
    decision 1); the client uses the same bucket code as the server (`kvbench` now uses
    `golang.org/x/time/rate`, decision 7).
  - ADR-0046: decision 1, what the validation checks and when a bucket is dropped
    (decisions 3 and 4); decision 2, the order of the checks (decision 2); decision 5, the
    alert's windows (decision 6); decision 6, which refusals the SLI leaves out
    (decision 5).
  - ADR-0047: point 1, the retry wait and its jitter; point 3, `auto` before its first
    answer, the client's burst, and retries through the client's bucket (decision 7).
  - ADR-0032: the scale-in guard's total rate counts only requests routed to a shard
    (decision 5).
  - The rest of all four stands.

## Context

The independent review (`docs/bonus1/ai-review.md`) ran after ADRs 0045–0047 were
accepted. It found the following:

- **W1, S1, S2: the `auto` client causes a herd of 429s.** A process doesn't pace before
  its first answer, and go-ycsb starts all of its threads together. Every request refused
  in the same millisecond is told the same wait (`(1 − tokens)/r`, ≈ 3 ms at 400/s), and
  10% jitter on 3 ms spreads nothing. The client's burst (rate / 10) ignores the server's.
  With 96 threads per process, L3 ends at ≈ 1.7% 429s; with go-ycsb's default of 200,
  ≈ 4%.
- **W2: the coordinator isn't protected.** A limited key's 403s take no token and are
  logged one by one. Nobody has measured what a 429 costs. An instant 429 lets a client
  that sends its next request as soon as the last one answers spin faster.
- **W3, S3, S4: the limiter's state has holes.**
  - The quota sits on each key but the bucket on the name, so two keys with one name can
    disagree, or one can have no quota at all.
  - Dropping a bucket idle for 10 minutes refills a low-rate quota early.
  - `last` can go backwards when the time is taken before the lock.
  - The instance count is swept once a minute, so it can be up to 70 s stale.
- **W4: the SLI and the alert.** 401 and 403 floods dilute the SLI just as 429s did.
  `ClientThrottled` fires in the spec's own "short burst" scenario: 500/s for 30 s on a
  100/s key keeps the 5-minute share above 10% for ≈ 5 m 20 s, longer than its `for`.
- **W5: the measurements can't show what they claim.** A2 runs where the shards are
  already saturated; L2's curl flooder may be too weak to hurt anyone; L3 has no thread
  count; no run has uneven demand.
- **§3: the scale-in guard counts refusals.** Checked in the code:
  `internal/scale/executor.go` reads `sum(rate(kv_requests_total[10m]))`, so a flood of
  refusals can keep an extra replica set running.

## Decision

1. **A bounded delay at the server.** A request that finds less than one token, but whose
   token comes within **D = 25 ms**, takes it in advance (the bucket may go down to
   `−rate × D` tokens) and waits for it in the coordinator before it is routed. A request
   whose token is further away is answered 429 as before; its `retryAfterMs` counts the
   tokens already taken in advance. A refused request takes nothing, so requests refused
   together are still told the same wait: spreading their retries is the client's job
   (decision 7).
   - At most `rate × D` requests per key wait at a time: 10 at 400/s, 2 at 100/s, none
     at 20/s (the `mcp` keys keep instant 429s).
   - A waiting request holds a goroutine and its connection for at most 25 ms; it counts
     in its latency. If the client goes away while it waits, the token is spent.
   - This is the leaky bucket as a queue that ADR-0045 rejected, but bounded: the reason
     for the rejection (one goroutine per waiting request) no longer holds when their
     number is capped.
2. **Authenticate → quota → scope → handler.** A request with a valid key takes a token
   before its scope is checked, so a limited key's 403s count against its quota. A 401
   has no key and stays free: limits for unauthenticated requests remain a non-goal.
3. **Keys with the same name carry the same quota.** A keys file in which two keys with one
   name have different `quota` values, or only one of them has a quota, is invalid (refused
   at start, ignored at reload). The file keeps its shape.
4. **The bucket's state.**
   - The time is read under the entry's mutex, and `last = max(last, now)`: a refill never
     counts the same interval twice.
   - An idle entry is dropped only when it would be full anyway
     (`tokens + rate × idle ≥ burst`); a name that left the keys file is dropped at once.
   - The instance count is recomputed when a request finds it older than 1 s, dropping IDs
     silent for 10 s. The minute sweep only frees memory.
5. **The SLI leaves out every refusal made before routing.** The availability SLI, the
   `kv:errors:ratio_rate*` rules and the budget alerts' traffic guard use
   `code!~"401|403|429"`, in the denominator too. The scale-in guard's total rate counts
   only requests routed to a shard: `sum(rate(kv_requests_total{shard!=""}[10m]))`.
6. **`ClientThrottled` needs two windows:** a key's 429 share above 10% over 5 minutes
   **and** over 1 minute, for 5 minutes, at ≥ 1 request/s. A new counter
   `kv_quota_paced_requests_total{principal, refused}` counts requests that carry
   `KV-Client-Instance` (clients that pace themselves); the dashboard shows the refused
   share per key. It has no alert of its own.
7. **The client.**
   - `kvbench` paces with `golang.org/x/time/rate` (`Wait`, `SetLimit`, `SetBurst`).
     `bench/capstonekv` is its own module and already carries go-ycsb's dependencies; the
     coordinator keeps its own bucket.
   - In `auto`, the first request goes alone; the other threads wait for its answer, then
     pace.
   - The client's burst is `max(1, min(rate / 10, 0.9 × KV-Quota-Burst / instances))`; a
     static `<n>` uses `max(1, n / 10)`.
   - A retry waits for a token from the client's own bucket, like any request.
   - Retry *k* (1 to 3) sleeps the advertised wait plus a random time up to
     `J × 2^(k−1)`, with `J = max(wait, 10 × instances / limit)` (or the wait alone when
     the answer has no quota headers). `kvmcp` uses the same rule.
8. **Two limits are stated, not fixed.**
   - One token per request: two tenants within their quotas (500 writes/s together) can
     still pass the write SLO's limit and trigger a scale-out. Cost units stay a non-goal.
   - The `auto` guarantee holds when every process sharing the key runs `auto`. A sharer
     without the header counts as one instance and can take more than its share.
9. **Measurements and evidence.**
   - **The algorithms in code:** a fake-clock simulation in `internal/quota`'s tests of
     leaky bucket (queue and meter), token bucket, fixed window, sliding log and sliding
     counter on the same traces (steady excess, a burst at a window edge, idle then burst,
     synchronised retries), reporting accepted requests, the most accepted in any 1 s, and
     how refusals cluster.
   - **The limiter's cost (replaces A2):** a Go benchmark of `Allow` under
     `b.RunParallel` on one hot key; workload B near the coordinator's saturation,
     maximum throughput with and without the limiter; the share of `quota.*` in pprof;
     coordinator CPU per 1,000 429s/s.
   - **L2:** a calibrated Go flooder (`kvbench`, `off`, many threads) for 10 minutes; the
     run without the quota must be shown to hurt `tenant-b`.
   - **L3:** 16 threads per process, stated, and one run at 96 to show the herd is gone.
     **L3b:** one process at target 400 and three at 20, `auto` against `off`, with
     utilisation (accepted / quota).
   - **L4:** accepted ≈ 360/s except within 10 s of a join or leave.

**Not taken:** quotas in a map by name (decision 3 removes the disagreement without a second
file shape); AIMD on top of the advertised share (it would react to the herd decision 7
removes); holding far-over keys' 429s for up to 250 ms (decision 1 covers requests near the
quota, and decision 9 measures whether far-over keys need more); a daily usage quota (the
per-second quota is the usage quota here, and the simulation puts all four algorithms in
code).

## Consequences

- The coordinator gains a short sleep on its request path, bounded per key; a key's p99
  can rise by up to 25 ms when it runs at its quota. That is visible in L3 and stated.
- `kvbench` gains a dependency (`golang.org/x/time`) in its own module; the main module
  stays on the standard library (ADR-0009).
- The SLI no longer counts 401 and 403 at all, so a client with a broken key shows only in
  `kv_requests_total{code=~"401|403"}` and the logs, not in availability.
- The tasks grow: the simulation, the micro-benchmark, a calibration run, L3b, and one
  more counter. A2 in AWS becomes optional: the cost is measured locally.

## Related

ADR-0045, ADR-0046, ADR-0047 (superseded in part); ADR-0032 (scale-in guard); ADR-0025 and
ADR-0030 (the SLI); ADR-0009 (standard library in the main module);
`docs/bonus1/ai-review.md` (the review and its verdicts).
