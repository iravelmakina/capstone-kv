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
- **Estimate, checked in L6, part 2:** even at 3× this cost on the t3.medium, the limiter
  adds about 0.2 µs to the ≈ 600 µs a request costs, ≈ 0.03%. In place, on a one-CPU
  coordinator, the profile put `quota.*` at 0.28%, ten times the estimate but still far below
  1% (part 2, below).

## Local runs (tasks 7.1–7.6)

**Setup.** The local cluster runs this branch at `9aba7ee` (Docker Desktop on the same Mac:
a coordinator, not CPU-limited, and three replica sets of three replicas).
`scripts/throttle-bench.sh` drives `kvbench` (go-ycsb). Rates and 429 shares come from
Prometheus (`kv_requests_total` by principal and code) over each run, latencies from
`kvbench`. Raw output, with the key lines removed, is in `docs/bonus1/evidence/local/`
(one folder per run, named below).

- **tenant-b**, the tenant that should not notice its neighbour: quota 400/s, burst 100.
  It runs 16 threads at a go-ycsb `target` of 300 ops/s, `kv.ratelimit=off`, on
  workload A (50% reads, 50% updates, zipfian keys, 1 KB items).
- **The flooder** is `kvbench` with no target and no pacing: on the `ops` key (no quota)
  in L0, on `tenant-a` (100/s, burst 50) in L2.

**The Mac's disk filled during these runs.** Docker Desktop, Go's build cache filled by
several sessions, and a pending macOS update left 123 MB free at worst. Docker's disk then
stalled: all shard leaders' write p99 went from about 10 ms to 0.2–1 s at once. Runs hit by
that are not used. The script now stops a run under 2 GB free, or when a leader's write p99
passes 0.15 s, and the stalled runs were repeated. To save disk, L3 and L3b read only
(workload C): a 429 costs the same for a read, and the replicas' logs, which are never
compacted, stopped growing. The disk guard stopped the script at the start of L4 and again
during L6. The first stop left two `kvbench` processes running on tenant-b's key (a bug in
the script, fixed since), and they distorted that attempt at L4 and L6 (`l4-l6-first/`).
Both were rerun in the evening with more free disk: L4 clean, L6 read-only, until the disk
filled once more (see L6). The script now also checks the disk every 5 seconds during a run,
not only between runs: macOS adds 1 GB swap files on the same disk under memory pressure, so
free space can fall by gigabytes within minutes.

### L0: calibration (`l0/`)

tenant-b at 300 ops/s, alone and next to an unpaced flooder on the `ops` key, 60 s each.
These runs started while the disk was filling and are noisy.

| Flooder threads | Flooder ops/s | tenant-b ops/s | tenant-b read p99 | tenant-b update p99 |
| ---: | ---: | ---: | ---: | ---: |
| none | — | 300.0 | 2.3 ms | 5.8 ms |
| 16 | 2,783 | 300.0 | 44.3 ms | 76.2 ms |
| 64 | 3,173 | 299.9 | 24.8 ms | 177.0 ms |
| 128 | 3,827 | 299.8 | 8.7 ms | 238.3 ms |
| 256 | 4,083 | 242.3 | 35.9 ms | 508.2 ms |

Sixteen threads already make tenant-b's update p99 thirteen times worse, so L2 uses 16.

### L2: the noisy neighbour (`l2-quota-rerun/`, `l2-rerun/`, `l2-check/`)

The 16-thread flooder on `tenant-a` next to tenant-b, workload A:

| Run | tenant-a accepted | tenant-a's requests refused | tenant-b read / update p99 | tenant-b's requests refused |
| --- | ---: | ---: | ---: | ---: |
| tenant-b alone, 5 min | — | — | 4.7 / 15.2 ms | 0 |
| tenant-a without a quota, 5 min | 1,713/s | 0 | 61.7 / 272.6 ms | 1.1% |
| tenant-a at 100/s, burst 50, 10 min | **99.6/s** | 56% | 25.1 / 44.2 ms | 0.5% |
| the same, tenant-b's own quota raised to 4,000/s, 3 min | 100.0/s | 56% | **6.0 / 17.5 ms** | 0 |

Against the pass column:

- **tenant-a is held to its quota.** 99.6/s against a bound of 100 + 50 / 600 = 100.08/s,
  where the same flooder gets 1,713/s without a quota. Its client got 76,024 429s, retried
  70,881 times, and gave up on 5,143 requests after 3 retries.
- **`ClientThrottled` fired for tenant-a only,** from about 5m30s (its 5 minutes of `for`,
  after the 5-minute share passed 10%), in both 10-minute runs. No other key fired it.
- **Without the quota, tenant-b's p99 is 13–18 times worse than alone.** "Visibly worse" holds.
- **With the quota, tenant-b's p99 is 3–5 times worse than alone, and 0.5% of its requests
  are refused.** That fails "within 20%, no 429" at first sight. The coordinator's logs show
  why. At the coordinator, tenant-b's median read took 0.29 ms but its p99 24.5 ms: the 25 ms
  that a request waits for a token of **tenant-b's own bucket**. go-ycsb's `target` sends each
  thread's operations at fixed times and, after any hiccup, sends the late ones at once.
  Those bursts empty tenant-b's burst of 100, so its own requests wait, and sometimes are
  refused. The check run proves it. With the same neighbour but tenant-b's own quota far
  above its load, tenant-b's p99 is 6.0 / 17.5 ms against 4.7 / 15.2 ms alone (+28% and +15%),
  with no 429. So **the neighbour held to its quota costs tenant-b little**. What costs
  tenant-b is its own quota, which is only a third above its average rate, together with a
  client that sends in bursts.
- The first two L2 attempts (`l2-l5/`, and the run with the quota in `l2-rerun/`) are not
  used: the leaders stalled in them. In the second, the leaders' write p99 was 6–12 ms for
  7 minutes, then 0.2–0.24 s on every shard at once, at an unchanged 400 requests/s.

The dashboard's quota panels during the 10-minute run with the quota (15:29–15:39 UTC,
1-minute rates). tenant-a's accepted rate lies on its 100/s quota, while its 429s run at about
125/s. tenant-b stays at its 300/s with no refusals, except for one minute at 15:33, when
16 of its requests a second were refused: the catch-up burst described above.

![Quota use per key during L2 with the quota](evidence/screenshots/l2-quota-use.png)

![429s per key during L2 with the quota](evidence/screenshots/l2-429s.png)

### L5: a quota raised without a restart (`l2-l5/l5-series.tsv`)

The same flooder; tenant-a's rate changed from 100 to 200 in `secrets/api-keys.json`, in
place, 60 s into the run:

| Seconds into the run | tenant-a accepted (10 s rate) | `kv_quota_rate` |
| ---: | ---: | ---: |
| 10–65 | 99.96–100.04/s | 100 |
| 70 | 175.8/s (the window straddles the change) | 200 |
| 75–175 | 199.2–200.8/s | 200 |

The new rate took effect within one 5-second scrape of the file changing, inside the spec's
10 s. The coordinator didn't restart (restart count 0), and no request got a 5xx. tenant-b's
14 failed requests were the ones in flight when `kvbench` stopped.

### L3: four processes on tenant-b, demand twice the quota (`l3/`)

Four `kvbench` processes on `tenant-b` (400/s), 16 threads and `target=200` each (800/s
asked for), 3 minutes per mode, reads only:

| Mode | Accepted (all four) | Per process | Requests refused | Retries, failures after 3 retries |
| --- | ---: | --- | ---: | --- |
| `off` | 400.0/s | 100, 100, 99, 101 | 74% | 178,000 retries, 29,300 failures |
| static `100` | 400.0/s | 100 each | **0** | none |
| static `200` (N mistaken as 2) | 400.0/s | 46, 38, 199, 118 | 50% | 61,600 retries, 10,400 failures |
| `auto`, 16 threads | 360.0/s | 90 each | **1.2%** over the run, 0 after its first 10 s | 691 retries, 85 failures |
| `auto`, 96 threads | 359.9/s | 90 each | **1.4%** over the run, 0 after its first 10 s | 829 retries, 96 failures |

- **The key never gets more than its quota,** whatever the clients do (400.0/s in every
  mode).
- **Without coordination the cost is in refusals.** `off` and a wrong static rate are
  refused 50–74% of the time, and their shares are unequal (static `200`: 38 to 199/s).
  A correct static rate (`100`) has no refusals but needs N known in advance.
- **`auto` finds N = 4 by itself.** Each process paces at 0.9 × 400 / 4 = 90/s with a burst
  of 9, so the key runs at 360/s. 96 threads per process change nothing: the process's
  limiter, not its thread count, sets the rate.
- **`auto` misses the spec's "< 1%" by a little, and only at the start.** All of `auto`'s
  429s (776 with 16 threads, 925 with 96) came in its first 10 s, none after. The four processes start in the same
  second, and each one's first answers report 1 instance. The coordinator recounts at most
  once a second, so each paces at 360/s until it sees 4. "The first request alone" keeps one
  process's threads from rushing, but not four processes starting together. Over a
  3-minute run the start costs 1.2–1.4% of requests; over a longer run it would cost
  proportionally less.
- **Accepted as a known miss, not changed** (the author's decision on 2026-12-09, relayed
  through the coordinating session: «Прийняти й описати», accept and describe). The spec's
  "< 1% of requests refused" for `auto` does not hold when several processes start in the
  same second. Here the first 10 s had 776–925 refusals next to about 4,000 accepted
  requests (roughly 16–20% refused), which comes to 1.2–1.4% of a 3-minute run. After the
  start, `auto` meets it (0 refusals). The refusals are retried: 85–96 requests failed after
  3 retries, about 0.1% of the run. A fix would have each process start at a fraction of
  the quota until the instance count it sees is a second old, at the price of a slow first
  second for every client, even one alone on its key. The AWS run (A1) measures the start
  again.

### L3b: uneven demand (`l3b/`)

One process at `target=400` and three at 20, on `tenant-b`, 3 minutes per mode:

| Mode | Accepted | Per process | Utilisation (accepted / 400) | Requests refused |
| --- | ---: | --- | ---: | ---: |
| `auto` | 150.0/s | 91.5, 20, 20, 20 | **37.5%** | 0 |
| `off` | 400.0/s | 342, 19.6, 19.5, 19.6 | 100% | 34% |

ADR-0047's accepted downside, measured: with equal shares, the process that wants 400 gets
its quarter (about 90/s), and the 210/s that the small processes don't use is lost. Without
coordination the key's whole quota is used, at the cost of a third of the requests being
refused and retried. The small processes are refused too, although they ask for only 20/s.

### L4: instances join and leave (`l4/`)

Rerun on 2026-12-09, 17:44–17:51 UTC, after the first attempt was distorted (two
`kvbench` processes left over from a stopped run counted 4 → 6 → 4). `auto` processes on
tenant-b (400/s, burst 100), 16 threads each at a go-ycsb `target` of 200, reads only: two
for 2 minutes, two more for 3 minutes, then back to two, 420 s in all.

| Design's pass column | Measured | |
| --- | --- | --- |
| `kv_quota_client_instances` 2 → 4 → 2 | 2 → 4 → 2 | pass |
| The drop within 11 s | The coordinator counts an ID out after 10 s of silence (unit-tested). Prometheus, scraping every 5 s, showed 2 about 15 s after the two processes stopped. | pass (by the 5 s scrape's resolution) |
| 429s < 1% over the run | 24 of about 150,000 (0.016%), all at the join, all retried successfully | pass |
| Accepted ≈ 360/s except within 10 s of a join or leave | 355.5/s over the run; 358–362/s in every 5-second sample except the two below | pass |

The two exceptions, both from the design:

- **At the join** (17:46:00) the count was 4 within a second. The 10 s accepted rate reached
  380/s in the next sample, and all 24 429s fell in the same 5 seconds, spread over all four
  processes (7, 4, 6 and 7 by their throttling lines). The likely reading: the new processes
  start with full limiter buckets, and each old one paces for two instances until its next
  answer brings the new count, so for a moment the key gets more than its rate. Not
  measured more finely than Prometheus' 5-second samples.
- **After the leave** (about 17:49:01) the two remaining processes kept pacing for four
  instances at 90/s each until the count dropped. The accepted rate fell to 180/s for about
  10 s, then went back to 360/s. A leave costs throughput for the 10 s the count waits, never
  429s.

The read p99 in `kvbench` (180 ms) is waiting for the client's own limiter, not the store:
each process asks for 200 ops/s and is paced at 180 or 90, so go-ycsb's schedule falls
behind and every operation waits for its token.

![Client instances per key during L4](evidence/screenshots/l4-instances.png)

![Quota use per key during L4: tenant-b accepted against its 400/s quota](evidence/screenshots/l4-quota-use.png)

The Grafana panels use 1-minute rates, so the leave's 10-second dip shows as a shallower,
wider one (about 320/s for a minute). The 429s per key panel shows nothing: this run's 24
429s were the first for tenant-b since the coordinator restarted, and `rate()` cannot
count the first value of a new series.

### L6, part 2: the limiter's cost on a coordinator with one CPU (`l6/`, `l4-l6-first/`)

The coordinator recreated with `cpus: 1` and `GOMAXPROCS=1` (Bonus 3's override), so that
it saturates first. 64 threads, unpaced, on the `ops` key: first with no quota, then with a
quota of 100,000/s, so every request takes the limiter's path, 120 s each; then a separate
run for a 30-second CPU profile. Two attempts:

| Attempt | Workload | No quota | Quota 100,000/s | Difference |
| --- | --- | ---: | ---: | ---: |
| First (`l4-l6-first/`), 2026-12-09 afternoon | B (95% reads) | 6,817 ops/s, 1.00 CPU | 5,433 ops/s, 0.75 CPU (45 s, profiled) | −20% |
| Rerun (`l6/`), 18:00 UTC | C (reads only) | 7,375 ops/s, 1.00 CPU, read p99 16.5 ms | 6,384 ops/s, 0.93 CPU, read p99 29.0 ms | −13% |

**What the profiles show.** In the first attempt's profile, taken under full load,
**the limiter is 0.28% of the coordinator's CPU** (`quota.(*Limiter).Allow`, cumulative).
The whole quota step (`admit`: the limiter, the three headers and the paced-requests
counter) is **1.02%**. For comparison, checking the key is 0.63% (`auth.Hash` and the
lookup). The rerun's profile agrees: `Allow` is 0.20%, `admit` 0.66% and the key check 0.59%.
But its load had fallen to 1,500–2,800 requests/s by then (see below), so the first profile
is the one to quote.

- **Against the design's 1% threshold for trying `sync.Map`:** the limiter's 0.2–0.3% is
  below it, so that change is not needed. It is about ten times part 1's estimate of 0.03%,
  for two reasons. First, a request here costs about 150 µs of CPU (one CPU at about
  6,800 ops/s), not the 600 µs the estimate took from M5. Second, `Allow` took about 0.4 µs
  of it, about six times the micro-benchmark's 70 ns: in a busy process, its map and locks
  are no longer in the CPU's cache.
- **The throughput difference is the Mac, not the limiter.** At 0.2–0.3% of the CPU the
  limiter can cost at most about 0.3% of the throughput. Yet both attempts lost 13–20% in
  their second run, and in both the coordinator used less than its CPU during that run (0.75
  and 0.93): it was waiting, not working. The Mac was the bottleneck. Swap use rose from 3.2
  to 3.6 GB during the rerun, and the free disk from 4.6 GB to under 2 GB. That is why the
  watchdog stopped the profile run after 45 s, with load at 1,500–2,800 requests/s. The
  read p99 doubling (16.5 → 29.0 ms) belongs to the same host, not to a 0.3% CPU cost. Back-
  to-back runs on this laptop cannot resolve an effect this small; A2 measures it on the
  t3.medium coordinator in AWS.
- **Not run locally:** the 429 flood at rising rates (coordinator CPU per 1,000 429s/s, and
  the 429 rate at which tenant-b's p99 moves). Both attempts were stopped first. It moves to
  the AWS session with A2.

### What is left of group 7

Nothing. L6's throughput comparison and its 429 floods were measured in AWS instead (A2,
below), as the author decided.

## AWS (tasks 8.1–8.4)

One lab session on 2026-12-09, release `7050e0255ccd`. The coordinator was a t3.medium; the
three nodes, the monitor and the bench client were t3.small. `scripts/throttle-aws.sh` ran
on the bench client through `make bench-aws`, and `scripts/throttle-rows.py` read the rows
from the monitor's Prometheus. Evidence: [`aws-session.txt`](evidence/aws-session.txt)
(what was run, when, and an interruption), [`aws-bench-output.txt`](evidence/aws-bench-output.txt)
(one line per `kvbench` process), [`aws-rows.tsv`](evidence/aws-rows.tsv) and
[`aws-prometheus-extra.txt`](evidence/aws-prometheus-extra.txt). No quota changed during the
session: L2's unlimited neighbour is the `ops` key, and A2's limited key is `quota-big`
(100,000/s). There are no Grafana screenshots: the monitor's Grafana needs a sign-in.

**The interruption.** The Mac lost its connection to AWS for about 40 minutes just after
the stack came up, and then the lab session ended. The author restarted the lab; the lab
had stopped the six instances and started them again. The smoke test passed after that
restart, and the runs started at 19:18 UTC. Nothing had reached the client before.

### A1, L2: the noisy neighbour

tenant-b at 300 ops/s (workload A, 16 threads) next to a 16-thread flooder:

| Run (UTC) | Neighbour accepted | Neighbour refused | tenant-b read / update p99 | tenant-b refused |
| --- | ---: | ---: | ---: | ---: |
| tenant-b alone, 5 min (19:35–19:40) | — | — | 8.8 / 16.9 ms | 0 |
| unlimited neighbour (`ops`), 5 min (19:30–19:35) | 1,261/s | 0 | 13.8 / 58.0 ms | 0 |
| tenant-a at 100/s, burst 50, 10 min (19:20–19:30) | **99.98/s** | 54.8% | 12.8 / 24.6 ms | **0** |

- **tenant-a is held to its quota:** 99.98/s, where the same flooder unlimited got 1,261/s.
  Its client got 72,841 429s, retried 66,574 times and gave up on 6,267 requests.
- **`ClientThrottled` fired for tenant-a only,** from 19:26:19, 5.5 minutes into the run,
  until the run ended.
- **Without a quota, the neighbour costs tenant-b's writes 3.4 times their p99** (58.0
  against 16.9 ms). Held to 100/s, it costs +45% (24.6 ms), and +45% on reads (12.8 against
  8.8 ms). That misses the spec's "within 20% of alone" too, but unlike the local run there
  were **no refusals for tenant-b**, so its own bucket never ran dry here. What remains is
  likely load: the neighbour still gets its 100 accepted requests a second (half of them
  writes), a third more than tenant-b's own 300, on t3.small nodes. A neighbour at a steady
  100/s without a quota would separate the two; it was not run.
- **`ReadLatencyHigh` started firing at 19:26** and stayed on to the end. Its SLI is the
  coordinator's read p99 over all keys (15 ms). The likely cause in L2 is tenant-a's
  requests that waited up to 25 ms for a token and then went through: they count in the same
  p99. Later, A2's 3,200 ops/s raised it for real. Not verified (the monitor went with the
  stack), but it is a design point: see the conclusions. Changed after the session by
  ADR-0054: the wait is no longer in that histogram (not re-measured in AWS).

### A1, L3: four processes on tenant-b, twice the quota

Four processes, 16 threads and `target=200` each, reads only, 3 minutes per mode:

| Mode | Accepted | Per process | Requests refused | Failed after 3 retries |
| --- | ---: | --- | ---: | ---: |
| `off` | 400.0/s | 99.7–100.5 | 74.1% | 27,836 |
| `auto` | 356.3/s | 89.1–89.2 | **0.70%** (450, all in the first 10 s) | 47 |

- **The key never gets more than its quota** (400.0/s with `off`).
- **`auto` meets the spec's "< 1%" in AWS:** 450 refusals over the run, all before +10 s,
  none after (the 5-second series in `aws-prometheus-extra.txt`). Locally the same start
  cost 1.2%. One difference: for the first 10 s the coordinator counted **5** instances, the
  four new processes and L2's last process (whose requests carry no instance ID and count as
  one), so the new processes started a little slower. The startup miss accepted for L3 is
  therefore real but smaller here.

### A2: L6 in AWS, the limiter's cost

**Throughput with and without the limiter's path.** Workload B, 64 threads, 120 s each, in
this order:

| Run | Key | Throughput | Read p99 | Coordinator CPU |
| --- | --- | ---: | ---: | ---: |
| 1 | `ops`, no quota | 3,206 ops/s | 43.6 ms | 1.18 of 2 cores |
| 2 | `quota-big`, 100,000/s | 3,208 ops/s | 43.3 ms | 1.21 |
| 3 | `ops` again | 3,277 ops/s | 42.1 ms | 1.21 |

The limiter's run is within 0.1% of the first and 2.1% below the third. The spread between
the two runs without it (+2.2%) is larger than any difference the limiter makes, as the
profile (0.2–0.3% of the CPU) predicts. **No measurable cost.** One caveat: the coordinator
used about 60% of its two vCPUs, so this is not "near its saturation"; the t3.small client
or the nodes set the ceiling. At saturation the limiter's 0.3% of CPU would cost at most
about 0.3% of throughput.

**429 floods.** tenant-b at 300 reads/s while tenant-a floods with more and more threads
(60 s each):

| tenant-a threads | tenant-a 429s/s | Coordinator CPU | tenant-b accepted | tenant-b read p99 |
| ---: | ---: | ---: | ---: | ---: |
| — | 0 | 0.20 cores | 300.0/s | 4.4 ms |
| 4 | 20 | 0.26 | 300.0/s | 3.5 ms |
| 16 | 127 | 0.26 | 300.0/s | 4.1 ms |
| 64 | 546 | 0.32 | 300.0/s | 3.2 ms |
| 256 | 2,268 | 0.49 | 300.0/s | 4.5 ms |

- **A refusal costs about 0.11 cores per 1,000 429s a second** (from 127 to 2,268 a second,
  the CPU rose by 0.23 cores; tenant-a's 100 accepted a second are the same in both), about
  110 µs of CPU per 429. A served request costs about 370 µs here (1.2 cores at 3,200 a
  second), so a refusal is about a third of a request: most of it is HTTP and the key check,
  which a refusal pays too.
- **tenant-b's p99 did not move** at any level, up to 2,268 refusals a second (3.2–4.5 ms
  against 4.4 ms without a flood), and it lost nothing. The rate at which it would move is
  above what one t3.small client could send.

### Cost (task 8.4)

The app stack existed 1.70 h (18:19–20:01 UTC); the lab had its instances stopped for part
of that, between the end of the first lab session and 19:16. Estimated as in
`docs/m5/cost.md` (not billed yet):

| Item | Estimate |
| --- | ---: |
| Instances: one t3.medium and five t3.small, at most 1.7 h × $0.146/h | ≈ $0.20–0.25 |
| Data between AZs: 40 minutes of load, scaled from M5 session 1's $0.44 for about an hour | ≈ $0.25–0.30 |
| Public addresses, volumes, CPU credits | ≈ $0.05 |
| **The session** | **≈ $0.50–0.60** |

The three new secrets (`tenant-a-key`, `tenant-b-key`, `quota-big-key`), $0.40 a month each,
were deleted after the session with a 7-day recovery window, at the author's answer;
`make secrets` recreates them for a rerun.

## Conclusions (task 9.1)

**Which algorithm, and why.** A token bucket per key, on the coordinator, with a bounded
delay of 25 ms (ADRs 0045, 0046, 0052). L1s showed what the alternatives do with the same
quota: the fixed window lets 200 through in 20 ms at its edge and sends every refused client
back at the same instant; the sliding log is exact but keeps a timestamp per request; the
leaky bucket as a queue holds requests for up to half a second. The token bucket allows the
burst a quota names and nothing more, in a few words of state per key; the 25 ms delay
turns the edge of the bucket into a short wait instead of a refusal. Its cost is too small to
measure: 0.2–0.3% of the coordinator's CPU in the local profile, and no throughput
difference in AWS beyond the 2% between two identical runs.

**What the horizontally scaled client achieved.** With `kv.ratelimit=auto`, processes that
share a key read the quota and the instance count from the coordinator's headers and split
the quota between them. Four processes asking for twice the quota got 90% of it, evenly,
with 0.7% of requests refused in AWS (1.2–1.4% locally, all in the first 10 s), against
74% refused and 27,836 failed requests without coordination. Joins and leaves (L4) moved
the pace within the coordinator's 10-second window, with no refusals after a leave.

**What it costs and what it buys.** A neighbour held to 100/s cannot take the store away
from another tenant: it got 99.98/s instead of 1,261/s, and a refusal costs about 110 µs of
coordinator CPU, so even 2,268 refusals a second left the other tenant untouched. The
remaining effect on the other tenant (+45% p99 next to a capped neighbour, against 3.4 times
next to an unlimited one) is the capped neighbour's own admitted load.

**What did not meet the spec, and stays open:**

- `auto` refuses 0.7–1.4% of requests when several processes start in the same second
  (accepted by the author, L3).
- "tenant-b within 20% of alone" next to a capped neighbour: +45% in AWS, and locally
  tenant-b's own bucket made the tail. Neither run separates the neighbour's admitted load
  from the limiter.
- The store's latency SLI counts requests that waited for a token. A key being throttled
  can then raise the store-wide p99 and fire `ReadLatencyHigh` (likely in AWS L2). Measuring
  the SLI after the quota step, or excluding paced requests, would keep the SLI about the
  store. **Changed by ADR-0054** (after the AWS session): `kv_request_duration_seconds`
  records a request's time without its token wait, which goes to
  `kv_quota_wait_seconds{principal}` (a "Token wait p99 per key" panel) and to `quota_wait_ms`
  on the log line; `duration_ms` stays the whole time. So the latency SLI, its alerts,
  `CoordinatorBound` (read) and the scale-in check see only the store. Tested in
  `TestQuotaWaitOutOfLatency`; AWS L2 was not re-run.
