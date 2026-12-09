# Bonus 3: the read cache, measured

> Written by Claude Code. The prediction below was committed on 2026-12-08, **before any
> run**, as task 6.1 asks; the results are added under it afterwards, and are compared with it.

## Prediction (2026-12-08, before the first run)

The prediction comes from M5's CPU profile and ADR-0051, decision 5.

**The cache's ceiling.** Under workload B, `ask` (a read's two replica calls) takes 26% of
the coordinator process's CPU, including its own syscalls and allocations. A hit ratio h
can save at most 0.26·h of that CPU, so the throughput ceiling for a process-bound
coordinator is **1/(1 − 0.26·h) − 1**.

**The cache's own costs.** A lookup on every read, and a fill and the guard on every miss.

| Run | Expected change in throughput | Why |
| --- | --- | --- |
| B (95/5, zipfian), coordinator alone on 1 CPU | **+25 to +31%** at h ≈ 0.8–0.9 | the ceiling above, minus the cache's own cost |
| B, coordinator and Alloy on the same CPU (the bracketing run) | **+10 to +20%** | the log line and its shipping stay; a hit saves only the replica calls |
| B in AWS (instance-bound), if measured | **+13 to +15%** | ADR-0051 decision 5: the instance's other half is the log pipeline |
| C (100% reads, zipfian) | a little more than B | no invalidations |
| A (50/50, zipfian) | about 0 (±5%) | every update drops its key; hot keys are rewritten all the time |
| D (95% reads of the newest records, 5% inserts) | little or nothing | new records are read right after insert, while the cache doesn't hold them yet |
| Uniform B, 8 MB cache (data ≈ 100 MB) | 0 to −5% | h ≈ 8%; each miss pays a lookup, a fill and an eviction |
| B with 60 KB items, 16 MB cache | less gain than B | few items fit, and each fill copies a lot |

The metric that should move most is **coordinator CPU-seconds per 1,000 reads**. It
should fall by roughly 0.26·h in the process-bound runs.

**Staleness.** Under concurrent writes, transfers and a stopped follower, the end-to-end
checker should see **0 reads older than an acknowledged write**.

## Method

The method as planned on 2026-12-08 is in git (commit 270f3da). What follows is the
method as run, with the changes the runs forced and why.

- **Cluster:** the local Docker Compose cluster with three replica sets (nine replicas).
  The coordinator is limited to **1 CPU** with `cpus: 1.0`
  (`docker-compose.cache-bench.yml`), so it is the bottleneck, as in AWS. Prometheus,
  Loki, Alloy and the replicas run without limits in the same Docker VM (12 CPUs, 7.6 GB);
  the load generator runs on the host.
- **Load:** `kvbench` (go-ycsb with our binding), 64 threads; `usertable` holds 100,000
  records of ≈ 1 KB.
- **Runs:**
  - The **main comparison** (C, B, A, D, cache off and 64 MB) uses 2-minute runs, three
    or four of each, and reports the median.
  - The **sweeps and special cases** (cache size, TTL, the shared CPU, big items, cold
    start, transfer, the GC control) use 1-minute runs, once or twice each. The plan said
    2 minutes. After the reruns below, the author asked why the runs took so long, and
    they were shortened on Claude Code's recommendation. Their numbers are compared only
    with each other (see "Run length" below).
- **Numbers**, from Prometheus over the last three quarters of each run:
  - coordinator cores (`rate(process_cpu_seconds_total)`) and CPU-seconds per 1,000
    reads;
  - hit ratio;
  - replica reads per second.
- **Latency:**
  - read p50 and p99 come from kvbench;
  - p99 for hits and for misses separately comes from Loki, using the log line's `cache`
    field;
  - the share of misses served by a shared (coalesced) read also comes from Loki: a miss
    that waited for another read of its key logs no `replicas` field.
- **Script:** `scripts/cache-bench.sh`. Raw output goes under
  `bench-results/bonus3-270f3da27d0a-dirty/` (the scripts and the kvbench fix were not
  yet committed). The code under test is commit 270f3da.

### What went wrong in the first runs, and what changed

1. **kvbench's threads shared random seeds.**
   - go-ycsb seeds each client thread with `time.Now().UnixNano()` as the threads start
     together.
   - On macOS, 64 threads got only 12–26 distinct seeds, so groups of threads read the
     same keys in the same order. A thread's "twin" then mostly hits or joins the other's
     miss.
   - Found from the log: two reads of the same key 10–100 µs apart, on uniform load, where
     that should almost never happen.
   - The first full run (2026-12-08, 2 hours) is discarded.
   - **Fix:** `bench/main.go` now starts the threads' `InitThread` one at a time, each
     after the clock has moved (test `TestDistinctSeeds`).
   - In a Linux container, 96 threads got 91–96 distinct seeds even before the fix, so
     M5's AWS runs are not affected; a note was added to `docs/m5/benchmark.md`.
   - With the fix, C's gain fell from +100% to +74%; B and D barely moved.
2. **The Docker VM ran out of memory.**
   - Loki grows by about 1 GB an hour at this log rate (about 8,000 lines/s), and the nine
     replicas take about 4 GB.
   - Three times the VM's kernel killed Loki, and around those times the coordinator
     stalled for up to 10 s. Two cached runs (B r2, C r3) lost half their throughput and
     timed out hundreds of requests. They are excluded, and one more run of B and C, off
     and on (r4), replaces them.
   - The script now recreates Loki with the coordinator at each new setting. Loki keeps
     no data across a recreate, so the coalesced share is computed at the end of each run.
3. **The first staleness run did not count.**
   - The checker used Go's default of 2 idle connections per host, so 52 goroutines
     opened and closed a connection per request.
   - On macOS the closed connections piled up in TIME_WAIT until new localhost
     connections stalled for minutes. The transfer and the follower stop came after the
     check had ended.
   - **Fix:** one kept-alive connection per goroutine, and timeouts on the script's curl
     calls. Evidence of the first run: `evidence/failure-tests-20261208T223740Z.txt`.
4. **The failure test expected the wrong thing for one key.**
   - The key whose write got 504 must bypass the cache for one TTL (spec, "Uncertain
     writes keep the key out of the cache"); the test expected miss then hit.
   - The code was right; the test now checks for `bypass`.

**Run length.** One-minute runs come out up to about 10% higher than two-minute ones for
cached B (7,535–7,687 against 6,972 ops/s); without the cache they match (4,190–4,556
against 4,173). Why is not known. One guess is that a cache filling ~110 MB of heap
hasn't reached its steady state of evictions and collections in one minute.

## Results

> **Read this first: the runtime setting.**
>
> - **The mistake.** Every run except the last controls left the coordinator's
>   `GOMAXPROCS` at 12. Go 1.24 sizes it from the CPUs it sees, not from Docker's
>   `cpus: 1.0`. So 12 schedulers shared one CPU's quota, and about 40% of the CPU went
>   to scheduling and to the quota's pauses.
> - **The rerun.** B and C with `GOMAXPROCS=1`, as on a real 1-CPU machine, are in "The
>   runtime setting" below. **Those are the numbers to quote: the cache gives B about
>   +50% and C about +50%.**
> - **What stays valid.** The other tables show the direction of each effect correctly,
>   but they overstate its size.

### The main comparison (2-minute runs, median of 3–4, GOMAXPROCS=12)

| Workload | Off, ops/s | 64 MB, ops/s | Change | Hit ratio | CPU-s per 1,000 reads, off → on | Read p50, off → on | Read p99, off → on |
| --- | ---: | ---: | ---: | ---: | --- | --- | --- |
| C (100% reads) | 4,276 | 7,424 | **+74%** | 0.65 | 0.234 → 0.124 (−47%) | 4.3 → 2.2 ms | 84 → 81 ms |
| B (95/5) | 4,173 | 6,972 | **+67%** | 0.60 | 0.250 → 0.151 (−40%) | 4.4 → 1.7 ms | 80 → 76 ms |
| D (read latest) | 3,942 | 8,219 | **+108%** | 0.77 | 0.266 → 0.130 (−51%) | 4.6 → 1.4 ms | 81 → 69 ms |
| A (50/50) | 3,248 | 3,331 | +3% (noise) | 0.29 | 0.507 → 0.449 (−11%) | 1.6 → 1.1 ms | 22 → 9 ms |

- **Replica reads per second** fall with the hit ratio: B from 7,937 to 5,097, C from
  8,477 to 5,535, D from 7,454 to 2,956.
- **Read p99 hardly moves in C, B and D.** The coordinator stays at 100% of its CPU limit
  either way, so the cache bought throughput, not shorter tails. The ~80 ms p99 itself
  comes from the setup: Docker's `cpus: 1.0` lets the process run 100 ms of CPU per
  100 ms period, then pauses it, and 12 schedulers use up the period fast. With
  `GOMAXPROCS=1`, read p99 is 13–21 ms.
- **A is not CPU-bound** (0.70–0.81 cores). Its writes wait for the leader's commit, so
  saving reads doesn't add throughput. Read p99 falls from 22 to 9 ms, but most of that
  is garbage collection, not the cache (see "Where the gain comes from").

### The runtime setting (GOMAXPROCS=1, 1-minute runs)

| Run | Off, ops/s | 64 MB, ops/s | Change | Hit ratio | CPU-s per 1,000 reads, off → on | Read p50, off → on | Read p99, off → on |
| --- | ---: | ---: | ---: | ---: | --- | --- | --- |
| B | 7,680 / 7,122 | 10,856 / 11,275 | **+50%** | 0.63 | 0.142 → 0.093 (−34%) | 8.1 → 4.5 ms | 15–18 → 21 ms |
| C | 8,645 | 12,984 | **+50%** | 0.66 | 0.116 → 0.077 (−33%) | 6.9 → 4.3 ms | 13 → 19 ms |
| B, off, GOGC=1600 | 8,315 / 8,109 (**+11%**) | | | | 0.125 | 7.1 ms | 14 ms |

- **One setting nearly doubles the coordinator.** Without the cache, B goes from 4,173
  ops/s with 12 schedulers to about 7,400 with 1. That is more than the cache gives.
  - In AWS the coordinator is a 2-vCPU instance with no quota, so `GOMAXPROCS` is 2 and
    right there.
  - On a CPU-limited container (ECS, Kubernetes) with Go before 1.25 it would be wrong
    the same way.
- **The cache over a fair baseline.** With the heap control (GOGC=1600) as the
  baseline, the cache's own work adds +35% to B (8,212 → 11,065). Each hit saves about
  0.05 ms of a 0.125 ms read: **about 40% of a read's CPU**.
- **Read p99 goes up slightly with the cache** (15–18 → 21 ms). Throughput is 50%
  higher, so queues in the replicas and the network are longer. Hits answer at p99
  0.4 ms and misses at 38 ms (Loki, one run).

### Against the prediction

| Run | Predicted | Measured |
| --- | --- | --- |
| B, coordinator alone on 1 CPU | +25 to +31% at h ≈ 0.8–0.9 | **+50% at h = 0.63** with GOMAXPROCS=1, of which ≈ +11% is the heap (+67% with 12 schedulers) |
| B, coordinator and Alloy on one CPU | +10 to +20% | **+42%, +45%** (two 1-minute runs) |
| B in AWS | +13 to +15% (with the log shipping) | **+45%**, but without the log shipping, one run each (see "In AWS") |
| C | a little more than B | **+50%** (GOMAXPROCS=1; +74% with 12): about the same as B |
| A | about 0 (±5%) | **+3%**: yes |
| D | little or nothing | **+108%**: wrong |
| Uniform B, 8 MB | 0 to −5% | **+7%** at h = 0.06 (1-minute runs) |
| B, 60 KB items, 16 MB | less gain than B | **+67%** at h = 0.25: wrong |
| Staleness checker | 0 stale reads | **0 of 1,017,508**: yes |

The prediction was right on A and on staleness. It was low on B, C, D and big items,
for three reasons:

1. **The ceiling's input was wrong.** It used `ask`'s 26% from M5's profile, but a
   replica call also causes much of the 22% in network system calls and the 13% in
   allocation, which the profile listed apart. Measured here, with a fair runtime and
   heap, a hit saves about **40%** of a read's CPU, not 26%. At h = 0.63 the formula
   with 0.40 gives +34%, close to the measured +35%.
2. **The cache also changes garbage collection**, which the prediction didn't consider
   (next section).
3. **D:** YCSB's "latest" reads a new record many times, not once, so only its first
   read misses. The prediction's "read right after insert" assumed one read per record.

### In AWS (task 7.1, 2026-12-09)

One lab session, ADR-0053's plan: release `0f988ec93d65`, `make up-app BENCH=true`, one
run of B, then `make up-app BENCH=true CACHE_MB=64` (the coordinator stops and starts; the
nodes keep running) and the same run. Coordinator t3.medium (2 vCPUs, so `GOMAXPROCS` is
2), nodes t3.small, the client on its own instance with `bench-aws`'s settings: 16 threads
(the local runs used 64), 100,000 records, 1,000,000 operations. The commands, the change sets and the summaries are in
[`evidence/aws-cache-run-20261209.txt`](evidence/aws-cache-run-20261209.txt).

| B in AWS | Cache off | 64 MB | Change |
| --- | ---: | ---: | ---: |
| Throughput, ops/s | 3,958 | 5,728 | **+45%** |
| Reads, ops/s | 3,760 | 5,441 | +45% |
| Updates, ops/s | 198 | 287 | +45% |
| Read p50 / p99 | 3.4 / 10.3 ms | 1.8 / 11.0 ms | p50 −47% |
| Update p50 / p99 | 8.4 / 16.3 ms | 8.7 / 19.2 ms | p99 +18% |
| Run time | 253 s | 175 s | |

What this run does and doesn't show:

- **It isn't the run the prediction was for.** The stack was deployed without
  `MONITORING=true`, so there was no monitor and no Grafana Alloy on the coordinator. The
  +13–15% (ADR-0051, decision 5) assumed that the log shipping takes about half of the
  coordinator's instance and that a hit doesn't save it. Without it the coordinator is
  closer to the local process-bound runs, and +45% sits next to their +50%. The command
  list Claude Code gave the author left `MONITORING=true` out; ADR-0053 didn't name it
  either. **The prediction with the log shipping is still untested.**
- **The hit ratio wasn't measured.** It comes from the request log in Loki, and there was
  no Loki. With the same workload and cache size as locally it is probably near 0.6, but
  that is an assumption.
- **One run per setting.** Locally, two runs of the same setting differed by up to 7%. +45%
  is far outside that, but the off run was always first and the on run second, after the
  nodes had served one full run. A warmer page cache on the nodes would favour the second
  run; one run per setting can't separate that.
- **No CPU numbers.** Without Prometheus there is no coordinator CPU per 1,000 reads, the
  primary metric. Only throughput and latency.
- **Writes got a little slower at the tail** (update p99 16 → 19 ms), as locally: the
  replicas serve a higher total rate.

### Where the gain comes from: the cache, and the heap

- **What the heap does.** The coordinator's live heap is ~6 MB without the cache and
  ~110 MB with 64 MB of cache. Go collects when the heap doubles (`GOGC=100`), so the
  cache cuts collections from 15–24 per second to about 1 (`go_gc_cycles_total`, first
  runs). A big heap alone already saves CPU.
- **The control.** To separate the two effects, the cache stays off and `GOGC=1600` makes
  the heap grow as large between collections. Runs are 1 minute long, with
  `GOMAXPROCS=12`, where the heap matters more: 12 schedulers start more collection
  workers on the one CPU. With `GOMAXPROCS=1` the heap gives B +11% (above).

| Workload | Off, GOGC=100 | Off, GOGC=1600 | 64 MB cache |
| --- | ---: | ---: | ---: |
| B, ops/s | 4,190 / 4,556 | 4,982 / 5,180 (**+16%**) | 7,535 (**+72%**) |
| B, CPU-s per 1,000 reads | 0.237 | 0.200 | 0.138 |
| Uniform B, ops/s | 4,394 | 5,208 / 4,794 (**+14%**) | 4,713 at 8 MB, 5,167 at 16 MB |
| A, ops/s (read p99) | 3,248 (22 ms), 2-minute runs | 4,600 / 4,761 (5–7 ms) | 3,331 (9 ms), 2-minute runs |

- **B:** the heap alone gives about +16%; the cache's own work (skipping replica calls)
  takes CPU per read from 0.200 to 0.138 ms at h = 0.60. So a hit saves about 0.10 ms of
  a 0.20 ms read, about half.
- **Uniform B:** a small cache gives no more than a larger heap would. At h = 0.06, the
  cache's own work earns nothing, and costs nothing measurable either.
- **A:** raising `GOGC` alone gives more throughput (+42%, though from runs of different
  length) and a shorter read tail than the cache. With 12 schedulers on one CPU, a
  write-heavy coordinator is held back by collections, not by replica reads. A wasn't
  rerun with `GOMAXPROCS=1`.
- **What this means.** Part of what looks like the cache's gain is available for one
  environment variable. ADR-0009 (M1) listed "Go garbage collection adds tail latency" as
  a risk, to be handled by tuning `GOGC` "only if it shows". It shows now; tuning it is a
  separate decision, not part of this change.

### When the cache hurts: the design's table, measured

| Case | Measured | Verdict |
| --- | --- | --- |
| Write-heavy (A) | +3% throughput, h = 0.29, ~100 fills skipped/s (writes in flight) | doesn't help, doesn't hurt |
| Key space ≫ cache (uniform B, 4 / 8 / 16 MB) | h = 0.03 / 0.06 / 0.12; −1% / +7% / +18%, no more than the GC control's +14% | doesn't help beyond the heap; no measurable cost |
| Cold start (B, restart) | hit ratio 0.35 in the first 10 s, 0.57 by 20 s, 0.6 from 30 s; throughput 4,441 → 6,317 ops/s in the second 10 s | warm in about 20 s |
| Large items (60 KB, 16 MB, 2,000 items) | h = 0.25; 1,017 → 1,699 ops/s (+67%); read p50 76 → 19 ms | helps a lot: a miss copies two 60 KB bodies |
| Hot-key stampede | misses that waited for another read of their key: C 0.03%, B ≈ 4.5%, D 17% | coalescing works where many readers miss one key at once (new records in D) |
| Transfer while warm (B, shard-1 at 30 s) | hit ratio 0.59 → 0.54 for 10 s, back to 0.60 after | one set's entries miss once |
| Hit vs miss latency | GOMAXPROCS=1: hit p99 0.4 ms, miss p99 38 ms. 12 schedulers under `cpus: 1.0`: both 80–100 ms (the quota's pauses) | a miss pays the replica calls; a hit pays almost nothing |
| Read latest (D) | +108%, h = 0.77 | helps most |
| Cache size (zipfian B, 4 / 8 / 16 / 64 MB) | h = 0.23 / 0.28 / 0.35 / 0.60; 5,317 / 5,769 / 5,751 / 7,535 ops/s | bigger is better here; data ≈ 110 MB |
| TTL (B, 1 / 5 / 30 s) | h = 0.23 / 0.38 / 0.60; 5,818 / 6,461 / 7,687 ops/s | even 1 s helps; 30 s is the default |
| Staleness window | 0 stale of 1,017,508 reads (transfers, a follower stopped); race tests pass | none seen |
| Masking an outage | both followers of shard-1 stopped: its 28 cached keys answer 200 from cache, uncached reads 503 | real: the cache hides a set without quorum from reads of hot keys |
| Memory | heap ~110 MB with 64 MB of cache (accounted bytes within 2% of heap growth, `TestOverheadEstimate`) | as configured |

### Coalescing

Coalescing applies when concurrent misses on one key share a single replica read
(ADR-0051 decision 4). Its share is the misses that waited for another read, measured
from the log at the end of 1-minute runs (the `co-*` runs):

| Run | Hit ratio | Share of misses that waited |
| --- | ---: | ---: |
| C, 64 MB | 0.66 | 0.03% |
| B, 64 MB | 0.59 | ≈ 4.5% (Loki got only 46% of this run's lines) |
| D, 64 MB | 0.79 | **17%** |
| Uniform B, 8 MB | 0.06 | 0.03% |

- **C: nothing to coalesce.** No writes, so a hot key stays cached, and its refill after
  the TTL is one miss.
- **B: a little.** A write drops a hot key, and its next readers miss together.
- **D: the stampede case.** A new record is read by many threads right after its insert,
  before it is cached. Without coalescing, each of those waiters would make its own two
  replica calls.
- **Before the kvbench fix**, uniform B showed 8.7%. All of it was twin threads.
- **Not done as designed.** The design wanted replica reads per second for the 10
  hottest keys, with coalescing on and off. Loki refuses a per-key top-k over this
  volume, and turning coalescing off needs a test flag the code doesn't have. The share
  above is the substitute.

### The shared CPU (coordinator and Alloy on one core)

- **Result.** Two 1-minute runs each: 6,480 / 6,403 ops/s off, 9,095 / 9,268 on, **+43%**.
  The prediction was +10–20%.
- **Throughput is higher than in the main runs either way** (6,400 against 4,173 off).
  This run pins both to one core with `cpuset`, so Go sets `GOMAXPROCS` to 1. That is
  how the GOMAXPROCS problem was found. Against the `GOMAXPROCS=1` runs alone (7,400 off),
  sharing the core with Alloy costs about 13% without the cache.
- **Alloy fell behind.** In the first runs, Loki received only 79% of the coordinator's
  lines while Alloy shared the core. So this run understates the log pipeline's cost,
  and its gain is an upper bound.

### Failure and staleness tests (tasks 6.3a and 6.4)

`scripts/cache-failure-tests.sh`, evidence in `evidence/failure-tests-20261208T224607Z.txt`;
all 6 checks pass:

1. **Staleness.** `bench/stalecheck` ran for 150 s with 20 writers and 32 readers: 67,554
   acknowledged writes, 1,017,508 reads (36% hits), **0 stale**, 0 errors. Meanwhile
   shard-1's leader moved, a follower of shard-2 stopped for 40 s and restarted, and
   shard-2's leader moved.
2. **Warm.** 100 keys written and read; 100 of 100 answer `hit`.
3. **Outage.** Both followers of shard-1 stopped. Its 28 keys answer `200 hit` (503 with
   `no-cache`), and a never-written key answers 404 (its key sits on another set).
4. **Uncertain write.** A write during the outage answers 504; its key then answers
   `503 bypass`.
5. **Rewrites.** Followers back, all 100 keys rewritten: 99 read `miss` then `hit` with
   the new value. The 504 key reads its new value as `bypass` twice: it is still in its
   one-TTL window (5 minutes here).
6. **Transfer.** A planned transfer of shard-2: its 35 keys miss once, then 99 of 99 hit
   (the 504 key still in its window).

### The cache compared with DAX

| | DAX | This cache |
| --- | --- | --- |
| Where | a separate cluster of nodes between the client and DynamoDB | inside the coordinator process |
| Writes | write-through: a write goes through DAX, which updates its item cache | invalidate: a write drops the key; the next read fills it |
| Consistency | eventually consistent reads served from cache; strongly consistent reads go to DynamoDB | no stale read observed; an uncertain write bypasses the cache for one TTL; entries are tied to the owning set and its epoch |
| TTL | item cache, 5 minutes by default | 30 s by default |
| Not found | cached (negative entries) | GET caches not-found; HEAD caches only not-found |
| Several caches | each DAX cluster caches on its own; writes through one cluster don't invalidate another | one coordinator, so one cache; more coordinators would need invalidation between them (ADR-0049, a non-goal) |
| Cost | node-hours, plus a VPC to run in | memory in the coordinator (`KV_CACHE_MB`), off by default |

This cache trades DAX's scale-out for a simpler consistency story: one coordinator sees
every write to its keys, so dropping the key on write, and holding off fills that race a
write, is enough.

### Sampling log lines

- **M5's cost.** M5 found the log line per request and its shipping costing the AWS
  coordinator's instance about half a core outside the process.
- **What the cache does about it.** Nothing: a hit still writes its line. Here, sharing
  a core with Alloy, the cache gained +43%; but Alloy fell behind and dropped about a
  fifth of the lines, so the log pipeline's real cost is larger than this run shows.
- **The cheaper idea.** Sampling (logging every hit's line at, say, 1%, and every miss,
  error and write in full) might buy as much as the cache in AWS. It costs nothing in
  consistency, but less detail per request. It is a separate decision (it changes the
  request log of ADR-0029), not part of this change.

### Other observations

- **A not-found key.** Each run saw about 60 `READ_ERROR`s (≈ 0.008% of reads), with and
  without the cache alike. They come from YCSB keys the load phase never inserted: the
  same key answers 404 with `no-cache`. This is not a cache bug.
- **Not measured.**
  - AWS with the log shipping on (task 7.1 ran without it, see "In AWS").
  - RSS before and after: the heap is shown above instead.
- **Mutex contention.** A 25-second CPU profile of the coordinator under B with the
  64 MB cache shows the cache's own code at about 1% (`Fill` 1.1%; `Get` below the
  profile's cut-off) and every `sync.Mutex` lock together at 0.8%. The single mutex
  doesn't show, so sharding it (the design's fallback) isn't needed.
- **Where the CPU goes, with the cache on:**
  - system calls 27%;
  - allocation 13%;
  - the replica calls (`ask`) 12%;
  - the log line 7%;
  - garbage-collection marking 3%.

  The profile is in the coalescing run's directory under `bench-results/`.

## The default (task 8.1)

**Decided 2026-12-09:** the cache stays **off by default** (`KV_CACHE_MB=0`, as ADR-0049
decision 5 already says). No new ADR is needed. The author confirmed it in chat ("Так,
роби все", in answer to "keep the cache off by default and do Bonus 3's README and
control-question notes now?"), on Claude Code's recommendation, for four reasons:

1. **The gain is local only.** The +50% is a local number. In AWS the coordinator's
   instance is bound by the log pipeline as much as by the process, and the prediction
   there was +13–15%. That number wasn't measured (task 7.1).
2. **It hides outages.** With the cache on, hot keys of a set without quorum keep
   answering 200, so M4's availability SLI and its 503 alerts see less of an outage.
   Turning it on by default would need the alerts and the SLI rethought first.
3. **Part of the gain is cheaper elsewhere.** About +11% of B's +50% comes from the heap
   and is available with `GOGC`. Another fix the runs found (GOMAXPROCS in a CPU-limited
   container) is worth more than the cache. Neither is part of this change.
4. **M5's numbers stay valid.** M5 was defended with the cache absent.

*Added after task 7.1 (2026-12-09):* reason 1 is now measured in part. In AWS without the
log shipping B gained +45% (see "In AWS"); with it, it is still unmeasured. Reasons 2–4
don't depend on the number, and the default isn't revisited here.
