# Bonus 1: API throttling, measured

> Written by Claude Code from the runs below; every number comes from a test or a run named
> next to it. Raw output goes in `docs/bonus1/evidence/`. Sections are added as the tasks in
> `openspec/changes/bonus-throttling/tasks.md` are done.

## L1s: the algorithms compared in code (task 2.3)

`TestSimulateAlgorithms` in `internal/quota/simulate_test.go` runs the brief's four
algorithms on the same fake-clock traces (go test -run Simulate -v ./internal/quota).
Seven limiters are compared: the leaky bucket in two forms, the token bucket with and
without the coordinator's 25 ms delay, and three window algorithms. Every limiter allows
**100 requests per second**:

- **Leaky bucket (queue):** requests leave one every 10 ms; at most 50 wait in the queue.
- **Leaky bucket (meter):** written from its own definition (a level that drains at 100/s,
  size 50), not from our `Bucket`.
- **Token bucket:** our `Bucket`, rate 100, burst 50 (tenant-a's quota), with no delay.
- **Token bucket + 25 ms delay:** the same bucket with the delay the coordinator uses
  (ADR-0052).
- **Fixed window, sliding log, sliding counter:** 100 per 1 s window, their natural form.

A refused client in the last trace retries after the wait it was told, up to 3 times,
with no jitter. That is the worst case, the herd the AI review found (W1).

The test also checks ADR-0045's claims and fails if one stops holding:

- the meter and the token bucket give the same answer and the same wait to every request;
- the sliding log never lets more than 100 through in any 1 s;
- the queue's output never exceeds 100 in any 1 s, and nothing waits longer than its
  size allows (0.5 s);
- the token bucket stays within `burst + rate × (T + delay)`;
- the fixed window lets 200 through within 20 ms at a window edge;
- the clients the fixed window refuses all come back at the same moment.

"Most refused in a row" is the longest run of consecutive refusals, and in brackets the
time it spans. 0 s means all of them arrived at the same instant.

**Steady excess: 150/s for 10 s** (1,500 requests)

| Algorithm | Attempts | Accepted | Most in any 1 s | Most refused in a row (over) | Longest wait before going on | Last accepted at |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| leaky bucket (queue) | 1500 | 1050 | 100 | 1 (0s) | 500ms | 10.49s |
| leaky bucket (meter) | 1500 | 1049 | 149 | 1 (0s) | 0s | 9.993s |
| token bucket | 1500 | 1049 | 149 | 1 (0s) | 0s | 9.993s |
| token bucket + 25 ms delay | 1500 | 1051 | 149 | 1 (0s) | 23ms | 10.01s |
| fixed window | 1500 | 1000 | 100 | 50 (327ms) | 0s | 9.66s |
| sliding log | 1500 | 1000 | 100 | 50 (327ms) | 0s | 9.66s |
| sliding counter | 1500 | 991 | 100 | 52 (340ms) | 0s | 9.993s |

**Burst at a window edge: 100 at 0.99 s, 100 at 1.01 s** (200 requests)

| Algorithm | Attempts | Accepted | Most in any 1 s | Most refused in a row (over) | Longest wait before going on | Last accepted at |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| leaky bucket (queue) | 200 | 53 | 53 | 98 (0s) | 500ms | 1.51s |
| leaky bucket (meter) | 200 | 52 | 52 | 98 (0s) | 0s | 1.01s |
| token bucket | 200 | 52 | 52 | 98 (0s) | 0s | 1.01s |
| token bucket + 25 ms delay | 200 | 54 | 54 | 98 (0s) | 20ms | 1.03s |
| fixed window | 200 | 200 | 200 | 0 (0s) | 0s | 1.01s |
| sliding log | 200 | 100 | 100 | 100 (0s) | 0s | 990ms |
| sliding counter | 200 | 101 | 101 | 99 (0s) | 0s | 1.01s |

**Idle then burst: 100/s for 2 s, idle 5 s, 300 at once at 7 s** (500 requests)

| Algorithm | Attempts | Accepted | Most in any 1 s | Most refused in a row (over) | Longest wait before going on | Last accepted at |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| leaky bucket (queue) | 500 | 251 | 100 | 249 (0s) | 500ms | 7.5s |
| leaky bucket (meter) | 500 | 250 | 100 | 250 (0s) | 0s | 7s |
| token bucket | 500 | 250 | 100 | 250 (0s) | 0s | 7s |
| token bucket + 25 ms delay | 500 | 252 | 100 | 248 (0s) | 20ms | 7.02s |
| fixed window | 500 | 300 | 100 | 200 (0s) | 0s | 7s |
| sliding log | 500 | 300 | 100 | 200 (0s) | 0s | 7s |
| sliding counter | 500 | 299 | 100 | 200 (0s) | 0s | 7s |

**Synchronised retries: 200 clients at 1 s, each retrying a refusal up to 3 times after
the advertised wait** (200 clients)

| Algorithm | Attempts | Accepted | Most in any 1 s | Most refused in a row (over) | Longest wait before going on | Last accepted at |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| leaky bucket (queue) | 644 | 54 | 54 | 149 (0s) | 500ms | 1.53s |
| leaky bucket (meter) | 647 | 53 | 53 | 150 (0s) | 0s | 1.03s |
| token bucket | 647 | 53 | 53 | 150 (0s) | 0s | 1.03s |
| token bucket + 25 ms delay | 635 | 61 | 61 | 148 (0s) | 20ms | 1.11s |
| fixed window | 300 | 200 | 100 | 100 (0s) | 0s | 2s |
| sliding log | 300 | 200 | 100 | 100 (0s) | 0s | 2s |
| sliding counter | 497 | 103 | 100 | 100 (0s) | 0s | 2.03s |

**What the tables show**

- **The meter is the token bucket.** The two give the same answer and the same wait to
  every one of the 2,847 attempts, although they were written separately.
- **The token bucket lets more through in a key's first second, by design:** 149 in
  the first second of the steady trace, against 100 for the window algorithms. That is its
  burst of 50 (ADR-0045's accepted downside: "a key with r = 100, B = 50 can send 150 in
  its first second").
- **The fixed window lets 200 through within 20 ms** at a window edge, twice its limit.
  The sliding counter lets 101 through, one over: its estimate is approximate. The sliding
  log holds exactly 100.
- **How refusals cluster.** Under steady excess, the token bucket refuses one request in
  three, never two in a row. Every window algorithm accepts 100 at the start of each window
  and then refuses everything for about a third of a second (50 in a row over 327 ms).
- **The queue turns refusals into delay:** up to 500 ms per request. The requests it sends
  on are perfectly smooth, but it still refuses once it is full.
- **The 25 ms delay changes little in these traces:** 2 more requests per burst, each
  waiting up to 20–23 ms. It is aimed at clients just over their rate (ADR-0052), which
  these traces do not include.
- **Synchronised retries are the token bucket's weak case.** Its wait is exact and short
  (10 ms), so 150 refused clients retry together, take the one token that has come back,
  and use up their three retries within 30 ms: 53 of 200 succeed. The window algorithms do
  better here because their wait is long and the window gives 100 tokens back at once:
  all 200 succeed. The cost is that 100 requests land in the same millisecond at 2.0 s,
  the herd ADR-0045 describes.
  - On the server, this is why the wait alone can't spread a herd. ADR-0052 makes
    spreading the client's job: the retry jitter scales with
    `J = max(wait, 10 × instances / limit)`, and `auto` sends its first request alone.
    Tasks 6.1 and 7.3 test that.

## L6, part 1: what one `Allow` costs (task 2.4)

`BenchmarkAllow` in `internal/quota/limiter_bench_test.go` uses the real clock. Each case
runs one goroutine per CPU under `b.RunParallel`. It ran on an Apple M4 Pro (8 performance
and 4 efficiency cores), Go 1.24, at 1, 4 and 12 CPUs, 3 runs each; the table gives the
middle run. Raw output: `docs/bonus1/evidence/bench-allow.txt`.

The figure is wall time per call across all goroutines, so at 4 and 12 CPUs it is the
inverse of the total calls per second, not the time one call takes.

| Case | 1 CPU | 4 CPUs | 12 CPUs | Allocations |
| --- | ---: | ---: | ---: | ---: |
| no quota (`ops` key: returns at once) | 3.4 ns | 0.93 ns | 0.40 ns | 0 |
| one key, every call accepted | 65.9 ns | 137.4 ns | 176.3 ns | 0 |
| one key, with a `KV-Client-Instance` ID | 66.3 ns | 138.6 ns | 177.5 ns | 0 |
| one key at tenant-b's quota (≈ all refused) | 70.9 ns | 147.4 ns | 191.7 ns | 0 |
| a key per goroutine, every call accepted | 67.5 ns | 49.8 ns | 132.8 ns | 0 |

**What it shows**

- **A limited request costs about 66–71 ns on one core, with no allocation.** That is the
  clock read, the map lookup, the entry's mutex, the instance table's write and the bucket.
  A refusal costs about the same as an acceptance.
- **One hot key serialises on its mutex.** More cores calling the same key make each call
  slower in wall time: 176 ns at 12 CPUs, about 5.7 million calls per second in total.
  That is three orders of magnitude above what the coordinator serves. In M5 its 2 vCPUs
  reached 99% at ≈ 3,300 operations per second (`docs/m5/benchmark.md`), about 600 µs of
  CPU per request for the whole instance.
- **Separate keys scale to 4 CPUs (50 ns) but not to 12 (133 ns).** Two causes are possible
  and this run doesn't separate them:
  - every call takes the limiter's read lock, and `sync.RWMutex.RLock` updates one shared
    counter, so all cores write the same cache line;
  - the 12-CPU runs include the 4 slower efficiency cores.

  At the coordinator's request rates neither matters. If L6's profile shows `quota.*`
  above 1% of the CPU, replacing the read-locked map with `sync.Map` is the change to try.
- **Estimate, to be checked in L6, part 2:** even at 3× this cost on the t3.medium, the
  limiter adds about 0.2 µs to the ≈ 600 µs a request costs, ≈ 0.03%. Workload B with and
  without the limiter, and the pprof share of `quota.*`, measure it in place (task 7.6).
