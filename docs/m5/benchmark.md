# M5 benchmark: calibration, comparison runs and the coordinator's profile

> Written by Claude Code from lab sessions 1 (2026-12-03), 2 (2026-12-05), 3 (night of
> 2026-12-05/06) and 4 (2026-12-06), raw output in
> [`evidence/aws-session1.txt`](evidence/aws-session1.txt),
> [`evidence/aws-session2.txt`](evidence/aws-session2.txt),
> [`evidence/aws-session3.txt`](evidence/aws-session3.txt),
> [`evidence/aws-session4.txt`](evidence/aws-session4.txt) and `bench-results/` (also in S3).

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

## Load profiles with autoscaling (session 3, task 8.4)

YCSB A, 96 threads, `scripts/m5-bench.sh` with the records already loaded (`KEEP_DATA=yes`:
loading them with 96 unthrottled threads breaches the write edge on its own, which is what
launched shard-3 in session 2 and in session 3's first attempt). Each profile starts from
2 sets, with no shard-3 instances and at least 10 minutes without load. Server-side write
p99 is the coordinator's per shard (2-minute window), from the minute-by-minute export.

**Gradual** (600 → 1,500 ops/s in 5-minute steps, then 600):

| Step (UTC) | Target | Write p99, shard-1 / shard-2 / shard-3 | Sets |
| --- | ---: | --- | ---: |
| 22:58 | 600 | 15–28 / 17–37 ms | 2 |
| 23:03 | 825 | 19–39 / 18–73 ms | 2 |
| 23:08 | 1,050 | 28–104 / 30–113 ms | 2 |
| 23:13 | 1,275 | 35–86 / 58–156 ms | 2 |
| 23:18 | 1,500 | 73–86 / 101–192 ms | 2 → 3 (launch 23:21:13, join 23:23:07) |
| 23:23 | 600 | 13–15 / 14–16 / 15–18 ms (after 23:26) | 3 |

**Spike** (600 for 5 min, 1,500 for 15 min, 600 for 10 min):

| Step (UTC) | Target | Write p99, shard-1 / shard-2 / shard-3 | Sets |
| --- | ---: | --- | ---: |
| 00:39 | 600 | 16–34 / 17–74 ms | 2 |
| 00:44 | 1,500, before the join | 71–94 / 116–172 ms | 2 (launch 00:47:39, join 00:49:49) |
| 00:53 | 1,500, with 3 sets | 28–31 / 30–47 / 75–148 ms | 3 |
| 00:59 | 600 | 13–18 / 13–19 / 15–26 ms (after 01:02) | 3 |

Every step of both profiles held its target rate (within 0.1%), with 0 failed requests.
Client update p99 over the spike's steps: 22.6, 93.9 and 20.0 ms.

- **Reaction time depends on the load's shape.** The spike breached hard and stayed over
  50 ms, so `ScaleOutDue` fired after 3 minutes and the third set was serving 6 minutes after
  the step. The gradual profile's p99 hovered around the edge at 825–1,275 ops/s, dipping
  under it often enough to restart the 3-minute window: the launch came 14 minutes after the
  first breach, as the profile was about to step down. This is the trade-off ADR-0032
  accepts (no scale-out on a brief breach); a profile with steps shorter than about 10
  minutes outruns it.
- **Join time is steady:** launch to join took 1 min 54 s (session 2), 1 min 54 s and 2 min
  10 s (session 3); the ring had 3 shards about 30 s after the join.
- **Shard-3 is slow under high load, again.** At 1,500 ops/s shard-1 and shard-2 fell to
  28–47 ms with a third set, but shard-3 itself ran at 75–148 ms (session 2: 165–217 ms). At
  600 ops/s it is as fast as the others (15–26 ms). Its keys come from both old shards, so a
  hot zipfian key range landing on it, or its fresh volumes' lazy loading, would both fit;
  which one it is stays open.
- **The migration itself costs a little:** while shard-3's keys moved in (00:51–00:52),
  shard-2's write p99 rose to 227–235 ms before falling to 30 ms.
- **Scale-in** came 13 minutes after the gradual profile's load stopped (23:30; the rule
  wants 10 minutes below the thresholds), leave → forget in 50 s, as in session 2.

**Against M2's baseline** (2 shards, no replicas: 1,804 ops/s unthrottled, update p99
32.6 ms at 16 threads): with three-way replication, 2 sets breach the write edge from about
825–1,050 ops/s of throttled 96-thread load, and 3 sets hold 1,500 ops/s with two of three
shards back under 50 ms. The comparison runs above put 3 sets at M2's throughput (1,832
against 1,804 ops/s), so the third set buys back what replication costs.

## Sustained load (session 4, task 8.4)

1,500 ops/s of YCSB A for 30 minutes, 96 threads, from 2 sets on a fresh deploy. The
records were loaded first with autoscaling off, and kvscale was started only once the
load's breach had cleared.

| Period (UTC) | Sets | Write p99, shard-1 / shard-2 / shard-3 |
| --- | ---: | --- |
| 01:33–01:36 | 2 (launch 01:33:49) | 118–128 / 343–358 ms |
| 01:39–02:00 | 3 (join 01:36:31) | 40–108 / 97–272 / 171–383 ms |

Client over the 30 minutes: 1,500.0 ops/s, update p99 207 ms, read p99 21.6 ms, 0 failed
requests. Scale-in 13 minutes after the load stopped (leave 02:15:27, forget 02:16:18).

- **1,500 ops/s held for half an hour is more than 3 sets carry here.** The third set
  helped shard-1 (from about 120 ms to 40–108 ms) and shard-2 (from about 350 ms to 97–272 ms), but no shard
  got back under 50 ms, and shard-3 was the slowest throughout. `ScaleOutDue` kept firing
  with kvscale at its maximum of 3 sets (ADR-0035). kvscale logged only "3 sets; latency
  not below the thresholds", so nothing told the operator that the autoscaler was capped
  while the store was still over its target. The spec already asked for that (autoscaling,
  scenario "Upper bound": the executor reports that the upper bound was reached), so it was
  a bug, not a new decision: fixed after the session (task 10.7), kvscale now answers
  "scale-out due (…), blocked: upper bound: 3 replica sets already", which reaches the
  chat once per episode.
- **Fresh instances were slower everywhere.** Every node in this run was minutes old; in
  session 3 the base nodes had run for about 2.5 hours before the spike. At the same rate on
  2 sets, this session's write p99 was 118–128 / 343–358 ms against session 3's 71–94 /
  116–172 ms, and on 3 sets two to five times session 3's. That points the same way as shard-3's
  slowness in sessions 2–3 (a new instance is slow at first: its volumes, its page cache),
  but one session doesn't separate that from day-to-day variation in the lab's hardware. It
  stays open; a warm-up before joining is what an ADR would weigh.
- **Join took 2 min 42 s** (sessions 2–3: 1 min 54 s to 2 min 10 s), on a lab that had just
  been started.

## Load generator check (added after M5, from Bonus 3)

> Added by Claude Code on 2026-12-09, at the author's request, after Bonus 3's benchmark
> found the problem on a laptop.

**The problem.** go-ycsb v1.0.3's core workload seeds each client thread's random source
with `time.Now().UnixNano()` when the thread starts, and the threads start together.
Threads that read the clock in the same tick get the same seed, so they pick the same keys
in the same order.

**Where it shows.** It depends on the clock:

- macOS (microsecond clock): 64 threads got 12–26 distinct seeds in 5 tries.
- Linux, in a container on the same Mac: 96 threads got 96 distinct seeds in 9 of 10
  tries, and 91 in one (10 threads in pairs).

**This document.** Every run here used the benchmark client in AWS, on Amazon Linux 2023
(ADR-0017). At most a few pairs of threads mirrored each other. Without a cache, a
mirrored pair only puts two concurrent reads or writes on the same key and changes no
total, so the numbers here stand.

**The fix.** kvbench now runs the threads' `InitThread` one at a time, each after the
clock has passed the previous one (`bench/main.go`, test `TestDistinctSeeds`). The fix is
on branch `bonus-cache` (Bonus 3), where a read cache made the effect large; it is not on
this branch.
