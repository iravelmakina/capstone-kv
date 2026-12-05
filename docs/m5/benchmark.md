# M5 benchmark: calibration, comparison runs and the coordinator's profile

> Written by Claude Code from lab sessions 1 (2026-12-03) and 2 (2026-12-05), raw output in
> [`evidence/aws-session1.txt`](evidence/aws-session1.txt) and
> [`evidence/aws-session2.txt`](evidence/aws-session2.txt) and `bench-results/` (also in S3).
> The load profiles with autoscaling (gradual, spike, sustained; task 8.4) are still to run.

**Setup:** nodes A–C on t3.small, each with one replica of shard-1 and one of shard-2;
coordinator t3.medium; all in unlimited credit mode; W = 2, R = 2; 100,000 records of
≈ 1 KB; YCSB (go-ycsb) on the benchmark client in the same VPC. Monitoring on (Prometheus,
Loki, Alloy shipping every request's log line).

## Calibration (session 1, task 8.1; ADR-0032's stop condition)

Workload A (50% reads, 50% updates, zipfian), a target rate stepped every 3 minutes,
96 threads, 2 replica sets, autoscaling off. Server side near each step's end:

| Target (ops/s) | Achieved | Coordinator write p99, shard-1 / shard-2 | Leaders' write p99 | Coordinator read p99 | Replicas' read p99 (max) | Coordinator CPU (CloudWatch, 5-min max) |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 300 | 299 | 13 / 29 ms | 12 / 26 ms | 5 / 6 ms | 3 / 4 ms | 32% |
| 600 | 600 | 20 / 98 ms | 19 / 93 ms | 7 / 8 ms | 4 / 5 ms | 32% |
| 900 | 899 | 44 / 443 ms | 42 / 439 ms | 9 / 12 ms | 4 / 7 ms | 51% |
| 1,200 | 1,200 | 83 / 383 ms | 81 / 380 ms | 8 / 10 ms | 4 / 6 ms | 59% |
| 1,500 | 1,499 | 109 / 415 ms | 108 / 411 ms | 10 / 11 ms | 4 / 6 ms | 59% |
| 1,800–2,400 | 1,637–1,670 | 198 / 467 ms | 191 / 466 ms | 16 / 17 ms | 4 / 6 ms | 56% |

- **Writes:** the leaders cross 40 ms together with the coordinator crossing 50 ms (the
  coordinator adds under 5 ms); the coordinator doesn't saturate first. ADR-0032's write
  edges stand.
- **Reads:** the replicas' read p99 never passes 8 ms; under workload B the coordinator
  reaches 99% CPU first (session 1: 3,289 ops/s). ADR-0037 dropped the read trigger.
- **The knee moves:** in session 2, 900 ops/s held write p99 at 34–46 ms on both shards
  (calibration: shard-2 at 443 ms after stepping up through 600). Hot keys and go-ycsb's
  throttle (all threads start together) make the knee depend on how the load arrives
  (ADR-0037, risks). At 1,500 ops/s both sessions breach (session 2: 102 / 190 ms).

## Comparison runs (session 2, task 8.3; like M2: unthrottled, 16 threads)

| | M2 (2 shards, no replicas) | M3 (W = 2) | M4 (metrics on) | **M5, 2 sets** | **M5, 3 sets** | 2 → 3 sets |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| A total, ops/s | 1,804 | 1,542 | 1,502 | **1,493** | **1,832** | **+22.7%** |
| A update p99 | 32.6 ms | 39.0 ms | 38.5 ms | 37.3 ms | 32.0 ms | −14% |
| A read p99 | 6.2 ms | 10.3 ms | 9.6 ms | 11.5 ms | 11.8 ms | +3% |
| B total, ops/s | 6,891 | 5,272 | — | **3,048** | **3,000** | **−1.6%** |
| B read p99 | 5.5 ms | 8.3 ms | — | 13.4 ms | 14.5 ms | |

- **Writes scale with replica sets:** a third set (a third leader, a third fsync lock) takes
  workload A from 1,493 to 1,832 ops/s, back to M2's level (1,804) with three-way
  replication on top.
- **Reads don't:** B is bound by the coordinator, so a third set changes nothing. B fell
  from M3's 5,272 to ≈ 3,000 since M4's per-request work (below).

## Where the coordinator's time goes (session 2, task 10.5)

**CPU profile** (`/debug/pprof/profile`, 30 s during workload B at ≈ 2,500 reads/s):
the HTTP server 35%; a read's two replica calls (`ask`, R = 2) 26%; network system calls
22%; memory allocation 13%; goroutine stack growth 7%; the JSON log line per request
(`slog`) 6%; header parsing 5%.

**Outside the process** (`top` on the coordinator during workload A, ≈ 1,160 ops/s, % of one
core): `kvnode` 61%, **`alloy` 24%, `dockerd` 20%, `containerd-shim` 6%**; kernel network
interrupts 6.6% of the CPU. Under workload B the process used 52% of its 2 CPUs
(`process_cpu_seconds_total`, ADR-0039) while CloudWatch showed the instance at 92%.

**So:** writing and shipping one JSON log line per request costs the coordinator instance
about half a core outside the process, almost as much as the coordinator's own work. That
is most of M4's read regression and the gap between the process metric and CloudWatch.
ADR-0039's CPU condition (process time) therefore fires late on a log-heavy host. Changing
it (sampling successful requests' log lines, or logging to a file Alloy reads directly) is
a separate decision with its own ADR, not made here.

## Autoscaling under a load step (session 2, task 8.3)

kvscale alone, from a 30-minute step at 1,500 ops/s (YCSB A, 96 threads): launch 19:45:37
UTC, join 1 min 54 s later, ring of 3 at 19:48:11; scale-in after the load had gone, held
first by the rate guard ("load still 2,437 req/s, at or above 518"), then leave 20:45:10,
stop 20:45:43, forget 20:46:01; instances terminated by themselves (ADR-0038). With 3 sets
at 1,500 ops/s, shard-1 and shard-2 fell from 102 / 190 ms to 32–40 ms write p99, while
shard-3 itself stayed at 165–217 ms (open: hot keys moved to it, or its fresh volumes'
lazy loading). Client over the whole step (2 sets for 4 minutes, then 3): 1,500.0 ops/s,
update p99 137 ms, read p99 29 ms, 0 failed.
