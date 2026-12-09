# M5 rebalancing: shard sizes before and after

> Written by Claude Code on 2026-11-28 from the runs below, which it made itself on the
> local Docker cluster (`make local-join`, `make local-leave`). The AWS section (task 8.2)
> is added in the first lab session. Spec `shard-rebalancing` "Progress, alerts and
> evidence"; ADR-0033 (algorithm), ADR-0011 (ring, 128 virtual nodes, 10% target).

## Local: shard-3 joins, then leaves

**Setup:** the local Docker Compose cluster (coordinator, shard-1 and shard-2 with three
replicas each, W = 2 / R = 2) on the author's laptop, release built from the working tree
(`version: dev`), migration rate 2,000 records/s (the default). Table `users` held 48,576
items: 20,000 seeded by `make local-seed N=20000` for this run, the rest left in the local
volumes by earlier M4 runs. During each migration `scripts/local-migrate.sh` ran a
verifier: one client writing new keys through the coordinator back to back, then reading
every acknowledged key back.

Sizes are each replica set's leader's `/health` (`keys`, `logBytes`); the same numbers are
`kv_store_keys` and `kv_log_bytes` on the dashboard.

### Join (`make local-join`, migration `add-shard-3-1795881625`)

| Set | Keys before | Keys after | Log before | Log after |
| --- | ---: | ---: | ---: | ---: |
| shard-1 | 24,727 | 15,278 | 2.79 MB | 3.00 MB |
| shard-2 | 23,849 | 16,727 | 2.70 MB | 2.89 MB |
| shard-3 | 0 (pending) | 18,136 | 0 | 1.21 MB |
| **Total** | **48,576** | **50,141** | | |

- **Took 10 s** from `POST /v1/admin/migrations` to phase `done` (snapshot, tail and a
  fenced cutover for each of the two sources, purge, unfreeze).
- **Verifier:** 1,564 writes during the migration, 1,564 acknowledged, 0 answered 5xx, 0
  acknowledged writes missing or with another value afterwards.
- **Counts add up:** 48,576 + 1,564 verifier keys = 50,140. The one extra key is the
  verifier's last write: the script stops the writer loop while its last `curl` is in
  flight, so that write reaches the store but isn't in the verifier's log.
- **Spread:** mean 16,714 keys per set; shard-1 −8.6%, shard-2 +0.1%, shard-3 +8.5%: within
  ADR-0011's 10%. Before the join the two sets were within 1.8% of each other; each now
  holds about a third instead of a half.
- **Net change:** shard-1 and shard-2 ended with 9,449 and 7,122 fewer keys (net: they also
  kept the verifier's new keys that hash to them), shard-3 with 18,136. These counts can't
  prove that only moving keys moved; `TestCopyStateThenTail` and the runner tests check that
  key by key.
- **Logs grow on the sources** (2.79 → 3.00 MB): purge records drop keys from memory, not
  from the log, which is never compacted (ADR-0033, accepted downside).

### Leave (`make local-leave`, migration `remove-shard-3-1795881665`)

| Set | Keys before | Keys after | Log before | Log after |
| --- | ---: | ---: | ---: | ---: |
| shard-1 | 15,278 | 26,307 | 3.00 MB | 3.75 MB |
| shard-2 | 16,727 | 25,234 | 2.89 MB | 3.46 MB |
| shard-3 | 18,136 | 0 (retired) | 1.21 MB | 1.55 MB |
| **Total** | **50,141** | **51,541** | | |

- **Took 10 s**; shard-3 then stopped and forgotten by the coordinator (204). Ring back to
  `[shard-1, shard-2]`.
- **Verifier:** 1,399 writes, 1,399 acknowledged, 0 5xx, 0 missing. 50,141 + 1,399 = 51,540;
  the extra one is again the verifier's last in-flight write.
- **Spread after:** shard-1 +2.1%, shard-2 −2.1% of the mean.

### What this shows and what it doesn't

- It shows the whole path working on real processes and disks: pending registration, the
  admin API, copy, committed tail, freeze and cutover per source, purge, unfreeze, the
  ring change, retirement, with writes flowing and none lost.
- The load was light: one serial writer (≈ 150 writes/s). The requests-per-second figures
  the script printed from the local Prometheus are 1-minute rates and lag the change, so
  they are left out here. Load during migration, a hold's effect on p99, and the copy's
  effect on the source's write p99 are measured in AWS (tasks 7.2, 8.1).
- Writes injected into the cutover's windows, a source leader dying with an uncommitted
  record, abort and restart are covered by the Go tests (`internal/coordinator/runner_test.go`,
  `internal/shard/migrate_test.go`), including a 100,000-key add and remove under four
  writers: 30,889 / 33,403 / 36,408 keys after the add.

## AWS (lab session 1, 2026-12-03)

**Setup:** release `1e8a2fe2c637`, two base sets on nodes A–C (t3.small), coordinator
t3.medium, W = 2 / R = 2, migration rate 2,000 records/s. Load: YCSB workload A at 600 ops/s
with 96 threads from the benchmark client for the whole run (`make bench-profile
LOAD=sustained LOW=600 HIGH=600`); 100,001 records of ≈ 1 KB. Shard-3's three instances were
started by the author through `update-auto-scaling-group` (the lab denies
`SetDesiredCapacity`, which ADR-0035 planned on). A verifier on the laptop wrote new keys
through the coordinator's public address throughout and read every acknowledged one back.
Sizes are `kv_store_keys` and `kv_log_bytes` from the monitor's Prometheus; raw output in
[`evidence/aws-session1.txt`](evidence/aws-session1.txt).

### Join (migration `add-shard-3-1796330023`)

| Set | Keys before | Keys after | Log before | Log after |
| --- | ---: | ---: | ---: | ---: |
| shard-1 | 51,082 | 30,410 | 1,135 MB | 1,151 MB |
| shard-2 | 48,919 | 33,196 | 1,188 MB | 1,205 MB |
| shard-3 | 0 (pending) | 36,497 | 0 | 52 MB |
| **Total** | **100,001** | **100,103** | | |

- **Took 27 s** from the request to phase `done`; shard-1 copied 21,280 records and shard-2
  16,261 (snapshot plus tail).
- **Clients:** 0 answers 5xx at the coordinator; YCSB logged 0 failed requests; the
  verifier's 101 writes were all acknowledged and all read back with their values.
- **Write holds:** 106 writes waited on a cutover (35 on shard-1, all within 0.25 s; 71 on
  shard-2, all within 0.5 s; mean ≈ 0.15 s), against ADR-0033's 2 s bound.
- **Spread:** mean 33,368 keys; shard-1 −8.9%, shard-2 −0.5%, shard-3 +9.4%: within
  ADR-0011's 10%. Counts add up: 100,001 + 101 verifier keys + the verifier's last in-flight
  write (as locally).
- **Requests:** at 600 ops/s, 455 / 434 requests/s on shard-1 / shard-2 before (1-minute
  rate, coordinator side); 1.5 minutes after the join 180 / 202 / 219 requests/s on the
  three sets, so each set took about a third of the traffic.
- **Logs** of the sources grow during a join (snapshot reads don't shrink them; purge
  records are appended); they shrink only when the log is compacted, which M5 doesn't add.

### Leave (migration `remove-shard-3-1796330125`)

| Set | Keys before | Keys after |
| --- | ---: | ---: |
| shard-1 | 30,410 | 51,175 |
| shard-2 | 33,196 | 49,027 |
| shard-3 | 36,497 | retired |

- **Took 23 s**; shard-3 copied 37,992 records back. 0 answers 5xx; the verifier's 98
  writes all acknowledged and read back; 24 writes waited on shard-3's cutover.
- Shard-3's instances keep running after `retired` until its groups go back to 0 (here
  `make down-app`); the coordinator forgets the set only after they stopped.

### What this adds to the local run

Real load during the copy and the cutovers (600 ops/s, a third of the store's ceiling), the
holds measured (well under the bound), and three-way balance under traffic. Not measured
here: the copy's effect on the sources' write p99 at higher load (the final profiles, after
the ADRs this session raised).
