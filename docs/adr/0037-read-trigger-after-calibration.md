# ADR-0037: The read trigger after calibration, and a coordinator-bound store

- Status: **Accepted** — 2026-12-03 by Iryna Velmakina (author) in chat ("Accept and
  commit"). Drafted with Claude Code at her request ("Yes, draft them") from lab session 1.
- Date: 2026-12-03
- Supersedes in part ADR-0032: the read scale-out condition and the coordinator-bound
  check. ADR-0032's write condition, scale-in rule, guards and windows stay.
- Superseded in part by ADR-0039: the CPU metric is `process_cpu_seconds_total` (user +
  system, from `getrusage`), not `/cpu/classes/total`, which counts available CPU time.

## Context

ADR-0032 asked for calibration before its thresholds are trusted, and set the stop: "if
the coordinator saturates before the leaders cross their edges", or the edges "don't fall
between normal load and saturation", a superseding ADR sets new values before the final
benchmark. Lab session 1 (`docs/m5/evidence/aws-session1.txt`; release `1e8a2fe2c637`,
2 replica sets on t3.small, coordinator t3.medium in unlimited credit mode, W = 2, R = 2)
measured this:

**Workload A** (50% updates, zipfian), target rate stepped 300 → 2,400 ops/s, 96 threads:

| Client rate (ops/s) | Coordinator write p99, shard-1 / shard-2 | Leaders' write p99 | Coordinator read p99 | Replicas' read p99 (max) | Coordinator CPU (5-min max) |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 300 | 13 / 29 ms | 12 / 26 ms | 5 / 6 ms | 3 / 4 ms | 32% |
| 600 | 20 / 98 ms | 19 / 93 ms | 7 / 8 ms | 4 / 5 ms | 32% |
| 900 | 44 / 443 ms | 42 / 439 ms | 9 / 12 ms | 4 / 7 ms | 51% |
| 1,200 | 83 / 383 ms | 81 / 380 ms | 8 / 10 ms | 4 / 6 ms | 59% |
| 1,500 | 109 / 415 ms | 108 / 411 ms | 10 / 11 ms | 4 / 6 ms | 59% |
| ≈ 1,660 (saturated) | 198 / 467 ms | 191 / 466 ms | 16 / 17 ms | 4 / 6 ms | 56% |

- **Writes behave as ADR-0032 assumed.** The coordinator adds under 5 ms to the leader's
  write p99, so the time is spent in the shard; the leaders cross 40 ms together with the
  coordinator crossing 50 ms; the coordinator's CPU stays at or below 59%; `CoordinatorBound`
  never fired. 50 / 40 ms lie between normal load and saturation (write p99 13–29 ms at
  300 ops/s, 200–470 ms saturated). Shard-2's write condition first held at 600 ops/s;
  its `ScaleOutDue` fired at 18:53 (in the 1,200 ops/s step, after its 3-minute pending
  restarted once when the leader's p99 dipped to 35 ms), shard-1's at 18:57 (1,500).
- **The read trigger never fires under A.** The coordinator's read p99 passes 12 ms near
  saturation, but the replicas' own read p99 never passes 7 ms (edge: 8 ms).

**Workload B** (95% reads), unthrottled, 16 threads, like M2's comparison run:

| Rate | Client read p99 | Coordinator read p99 | Replicas' read p99 | Coordinator CPU | Nodes' CPU |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 3,289 ops/s | 11.6 ms | 9–10 ms | ≤ 4 ms | **98.8%** | ≤ 37% |

- **On reads the coordinator saturates first.** At 99% CPU it answers reads within 10 ms
  while the replicas take ≤ 4 ms; neither read edge is crossed, so nothing scales, and
  a third replica set wouldn't help anyway: the replicas are idle. That is exactly
  ADR-0032's stop condition, for reads.
- **The coordinator can't be made bigger.** The lab denies instance types above t3.medium
  (M1 evidence 39–40; ADR-0035), and t3.medium has the same 2 vCPUs as t3.small.
- **M4 made each request dearer at the coordinator.** M3 reached 5,272 ops/s on B with a
  t3.small coordinator; M5 now 3,289 (−38%). M4 measured only workload A (−2.8%,
  `docs/m4/evidence/aws-deploy.txt`) and named the candidates without separating them:
  the API-key check, a JSON log line per request with Alloy shipping it, the metrics. On
  A the leaders' fsync hides that cost; on B it is the limit.
- **`CoordinatorBound` covers writes only** (coordinator write p99 > 50 ms while the leader
  is ≤ 40 ms), so it was silent at 99% CPU. The coordinator exports Go runtime metrics but
  not its CPU time; CPU came from CloudWatch's 5-minute basic monitoring, which
  Prometheus doesn't have.
- The brief: "scale up when p99 latency exceeds a threshold — not on CPU". CPU may still
  explain why the store isn't scaled.

## Options

| | 1. Keep the read trigger as it is | 2. Read trigger on the coordinator's p99 alone (drop the replica confirmation) | **3. No read scale-out; reads that are slow at the coordinator are reported as coordinator-bound** | 4. As 3, and also make each request cheaper at the coordinator |
| --- | --- | --- | --- | --- |
| Can it fire before the coordinator saturates | no (measured) | yes | — | — |
| Does the action help | — | **no**: adds a replica set while the replicas are idle | — | raises the read ceiling for every option |
| Brief's "scale on p99" | kept, but dead | kept | kept for writes (A, the final profiles' workload) | kept for writes |
| What a person sees on a read-heavy overload | nothing (`ReadLatencyHigh` at 15 ms only) | a useless scale-out | **`CoordinatorBound` names the cause** | the same, later |
| Cost to build | none | rule change | rule change, one metric, runbook | 3 plus profiling and changes in the request path |

## Decision

**Option 3 now; option 4 as a measured follow-up, not a commitment.**

- **No read scale-out.** The two `ScaleOutDue` rules become one, for writes, unchanged
  (50 ms at the coordinator, 40 ms at the leader, 100 requests/s, 3 minutes). The 12 ms
  bucket edge stays: `ScaleInLatencyOk` still requires reads below 12 ms, so a scale-in
  doesn't happen while reads are slow.
- **`CoordinatorBound` covers reads and CPU.** It fires, for 3 minutes, when either
  - a shard's coordinator write p99 is above 50 ms while its leader's is at or below 40 ms
    (as now), or
  - a shard's coordinator read p99 is above 12 ms while every one of its replicas' read
    p99 is at or below 8 ms, or
  - the coordinator's CPU is above 85% of its 2 vCPUs over 2 minutes,

  each at ≥ 100 requests/s. It is reported (dashboard, chat), never scaled on, and the
  executor states it when it holds a decision. CPU only explains; it starts nothing.
- **The coordinator exports its CPU time** as `go_cpu_seconds_total`, read from Go's
  `runtime/metrics` (`/cpu/classes/total:cpu-seconds`) on every scrape like the other
  runtime metrics, plus `go_gomaxprocs`. No new dependency.
- **Option 4, measured first:** in lab session 2, a CPU profile of the coordinator during
  workload B (`/debug/pprof` on the metrics port, which only the monitor can reach) shows
  where the time goes. Any change it suggests is a separate ADR with before/after numbers,
  not part of this one.
- **The spec changes** with it: the "Scale-out condition for reads" requirement goes;
  "Coordinator-bound" gains read and CPU scenarios; ADR-0032's calibration requirement is
  met for writes and settled for reads by this ADR.

## Accepted downsides

- A read-heavy overload doesn't scale. It wouldn't have helped (the replicas were idle);
  now it is named instead of being silent.
- The brief's autoscaling on p99 rests on writes alone. Workload A, which every final
  profile uses, is write-limited, so the profiles still exercise it.
- One more condition in `CoordinatorBound`, and CPU enters the rules, as an explanation.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| Calibration's write knee depends on the load generator: go-ycsb's throttle starts all 96 threads together, so requests may arrive in bursts and lift p99 at lower rates than a smooth load | Medium | Session 2's comparison runs (unthrottled A, 16 threads, as M2–M4) put the same write p99 against a closed loop; if the knees differ much, say so in `docs/m5/benchmark.md` |
| Hot keys: shard-2 crosses at ≈ 900 ops/s, shard-1 at ≈ 1,500 (zipfian keys fall unevenly); a third set takes a third of every set's keys, not the hottest one | Medium | Session 2 measures shard-2's p99 with 3 sets; ADR-0032 already accepts it |
| CPU over 85% from something other than requests (GC, a migration) | Low | It only reports; the guards already hold scaling during migrations |
| The profile finds nothing cheap to remove | Low | Then the read ceiling is what it is, and the benchmark report says so |

## Related

- ADR-0032 (thresholds; superseded in part), ADR-0035 (coordinator size, lab's instance
  types), ADR-0025 (metrics), ADR-0029 (monitor), ADR-0031 (buckets).
