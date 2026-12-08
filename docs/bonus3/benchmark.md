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

- **Cluster:** the local Docker Compose cluster. The coordinator is limited to **1 CPU**
  (`docker-compose.cache-bench.yml`), so it is the bottleneck, as in AWS. The replicas,
  Prometheus, Loki and Alloy run without limits on the same 12-CPU Docker VM, and the load
  generator runs on the host.
- **Load:** `kvbench` (go-ycsb with our binding) with 64 threads and 2-minute runs.
  `usertable` holds 100,000 records of ≈ 1 KB.
- **Repeats:** the main comparisons (B, C, A, D, cache off vs 64 MB) run 3 times each, and
  the median is reported. The sweeps (cache size, TTL) and the special cases run once each.
- **Numbers, from Prometheus over the last 90 s of each run:**
  - coordinator cores (`rate(process_cpu_seconds_total)`) and CPU-seconds per 1,000
    reads;
  - hit ratio;
  - replica reads per second;
  - the share of misses served by a shared (coalesced) read.
- **Latency:**
  - read p50 and p99 come from kvbench;
  - p99 for hits and for misses separately comes from Loki, using the log line's
    `cache` field.
- **Script:** `scripts/cache-bench.sh`. Raw output goes under
  `bench-results/bonus3-<commit>/`.

## Results

(Added after the runs.)
