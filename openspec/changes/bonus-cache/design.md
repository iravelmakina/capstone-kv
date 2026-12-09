# Design

The decisions are ADR-0049 (the cache), ADR-0050 (keeping it correct) and ADR-0051 (what
the AI design review changed, `docs/bonus3/ai-review.md`). This file is how they are built
and measured. It was revised on 2026-12-08 after the review; the ADRs are not edited.

## Shape

```
GET/HEAD item ─► observe (auth, scope[, quota]) ─► item() ─► read()
                                        │ id, epoch, addrs := members.ReadPlan(routing)
                                        │ cache.Get(key, id, epoch)
                                        ├─ hit ─────────────► answer (X-KV-Cache: hit)
                                        ├─ bypass (uncertain / off / no-cache) ─► replicas, no fill
                                        └─ miss: start := cache.Seq()
                                              coalesced per key: ask R replicas (unchanged)
                                              cache.Fill(key, start, id, epoch, answer, method)
                                              answer (X-KV-Cache: miss)

PUT/DELETE item ─► write(): cache.BeginWrite(key) … attempts, holds, retries …
                            cache.EndWrite(key, outcome)   (always, deferred)
```

## `internal/cache`

One type, `Cache`, with no knowledge of HTTP or membership.

- **Entries:** a map from key to an element of a `container/list` (LRU order). Each
  element holds:
  - `value` (nil for a marker without a value);
  - `found`, `stamp`, `body`;
  - `owner`, `epoch`, `filledAt`;
  - `inFlight`, `lastWrite`, `noFillUntil`;
  - `size`.
- **Markers** also keep `writeStamp`, the stamp of the last acknowledged write (ADR-0051,
  decision 2).
- **Size** of an entry: `len(key) + len(body) + len(stamp) + len(owner) + 96` (a fixed
  overhead estimate for the element, the map slot and the struct). Bodies are copied into
  exact-size slices. The cache keeps the sum under the limit by evicting from the back.
  Elements with `inFlight > 0` are skipped.
- **Every removal goes through `drop(elem)`**, which raises `floor` to the element's
  `lastWrite` first. A TTL or `(owner, epoch)` mismatch clears the value and keeps the
  marker. A marker without a value has no owner or epoch and never mismatches.
- **`Fill` skips** when a write is in flight (`write_in_flight`), when one ended after
  `start` (`written_since`), when the answer's stamp is older than `writeStamp`
  (`older_than_write`), when the key is in an uncertain window (`uncertain`), when the body
  is too large (`too_large`), and for a positive `HEAD` answer (`head_positive`). It never
  replaces a value whose stamp is newer.
- **Coalescing:** a small per-key flight table (no new dependency). A miss joins the key's
  flight if there is one, else starts it. `EndWrite` detaches the key's flight, so later
  readers start a new one. Each joiner keeps its own `start`.
- **API:**
  - `Get(key, owner, epoch, now) (Entry, Result)`, where `Result` is `Hit`, `Miss` or
    `Bypass`;
  - `Seq() uint64`;
  - `Fill(key, start, owner, epoch, Entry, isHead, now) SkipReason`;
  - `BeginWrite(key)`;
  - `EndWrite(key, outcome, writeStamp, now)`, where `outcome` is `certain` or `uncertain`;
  - `Stats()`.
- **Time** is passed in, so tests use a fake clock.
- **Locking:** one `sync.Mutex`. If the benchmark shows contention on it (pprof
  `sync.(*Mutex).Lock` above a few percent), it becomes 16 shards by `xxhash(key)`. The
  per-key check makes per-shard sequences and floors correct.

## Coordinator

- **`read`** takes the key's owner, that set's epoch and the read targets in one call,
  `Membership.ReadPlan(routingKey) (id string, epoch uint64, addrs []string)`, under one
  read lock, then looks up the cache. A request with `Cache-Control: no-cache` skips the
  cache.
  - On a hit, it writes the cached answer the same way as a replica answer, so the headers
    and body bytes are identical.
  - The log line's `replicas` field is empty on a hit, and `cache=hit` is added.
- **`write`** calls `BeginWrite` at the top and `EndWrite` in a `defer`. The outcome is
  `certain` only for 200, 204, 400, 404, 412, and a 503 decided before sending; everything
  else is `uncertain` (ADR-0051, decision 3). `writeStamp` comes from the answer's
  `X-KV-Timestamp`.
- **Flags** in `cmd/kvnode`:
  - `-cache-mb` / `KV_CACHE_MB` (0 = off);
  - `-cache-ttl` / `KV_CACHE_TTL` (30s);
  - `-cache-max-item` / `KV_CACHE_MAX_ITEM` (65536).
  - Off means a nil `*Cache`, and every call site checks for nil. The M5 path is then
    exactly the old one.
- **A test hook** (`afterAsk func()` in the coordinator, nil in production) pauses between
  the replicas' answers and the fill. This lets the race tests interleave writes
  deterministically.

## When the cache hurts (what is measured, not just argued)

| Case | Why it can hurt | How it is shown |
| --- | --- | --- |
| Write-heavy (YCSB A, 50% updates) | every update invalidates; hot keys are rewritten often, so their entries are often gone or their fills skipped; the bookkeeping is paid on every request | A with cache on vs off: throughput, read p99, hit ratio, `fills_skipped` |
| Key space much larger than the cache (uniform B, 100k × 1 KB ≈ 100 MB, cache 8 MB) | hit ratio ≈ cache / data ≈ 8%; each miss pays a lookup, a fill and an eviction; LRU churn and garbage | uniform B, cache 8 MB vs off |
| Cold start (coordinator restarted) | empty cache: the first minutes are no better, and every read also fills | hit ratio and throughput per 10 s after a restart under B |
| Large items (64 KiB, near the limit) | few fit; a fill copies a lot; GC pressure | B with 64 KiB values, cache 16 MB vs off |
| Hot-key stampede | after each write to a hot key, its readers all miss at once | replica reads/s for the 10 hottest keys, cache off / on / on with coalescing off (a test flag) |
| Transfer or failover while warm | every entry of that set misses at once (epoch check) | B with a planned transfer at minute 1: hit ratio and throughput per 10 s |
| Hit and miss as two populations | a miss now costs more (lookup, fill, guard, eviction) | p50 and p99 of hits and misses apart, from the log line's `cache` field |
| Read-latest (YCSB D) | new records are read right after insert: the worst case for invalidate-only | D, cache off and on |
| Cache size | hit ratio depends on size, not just on/off | uniform and zipfian B at 4, 8, 16 and 64 MB |
| TTL | a long TTL widens the staleness bound; a short one may lower hit ratio | B at TTL 1 s, 5 s, 30 s |
| Staleness window | an uncertain write's key may lag the store by up to the TTL | the race tests (ADR-0050, ADR-0051) and an end-to-end checker: writers write increasing values per key and record each ack; readers fail on any read started after an ack that returns a smaller value; run during a planned transfer and a follower stop |
| Masking an outage | hot keys stay readable when their set has no quorum; the 503 alerts see less | a set's two followers stopped: cached keys 200, others 503 |
| Memory | `KV_CACHE_MB` more for the coordinator, plus garbage collection | RSS before and after, `go_memstats` |

## Measurement method

- **Local, first.**
  - The cluster as in `make local-up`, with a Compose override that limits the coordinator
    container to **1 CPU**, so the coordinator, not the laptop, is the bottleneck, as in
    AWS.
  - 100,000 records of ≈ 1 KB, loaded once.
  - go-ycsb through `bench/capstonekv`, 64 threads, 2 minutes per run.
  - Workloads C (new file, 100% reads), B, A, D (new file), uniform B, and B with 64 KiB
    values.
  - Cache off, then on (64 MB; 8 MB for the uniform case). 3 runs each; the median is
    reported.
  - Primary metric: **coordinator CPU-seconds per 1,000 reads**, from
    `process_cpu_seconds_total` and from the container's CPU (host view). Then throughput,
    read p50 and p99 (hits and misses apart), the replicas' read rate, the hit ratio,
    `fills_skipped`, evictions, RSS and the heap after a GC.
  - One bracketing run of B: the coordinator and Alloy (shipping the coordinator's logs)
    pinned to the same 1-CPU cpuset, so the log pipeline competes for the CPU as on the AWS
    instance.
  - Script: `scripts/cache-bench.sh`. Raw output under `bench-results/`. Write-up in
    `docs/bonus3/benchmark.md`.
- **Prediction, written before the first run** (corrected after the review, ADR-0051,
  decision 5). The ceiling for the process is 1/(1 − 0.26·h) − 1.
  - B, process-bound (local, 1 CPU): ≈ +25–31% at h ≈ 0.8–0.9, less the cache's own cost.
  - B, bracketing run with Alloy in the cpuset: noticeably less, ≈ +10–20%.
  - B in AWS (instance-bound): ≈ +13–15%.
  - C: a little more than B (no invalidations).
  - D: little or nothing.
  - A: within ±5% (no gain, small cost).
  - Uniform B with 8 MB: a small loss (−0 to −5%).
  - Large items: a smaller gain than B.
  - Where reality differs, the write-up says by how much and why.
- **AWS: recommended, the author decides.** One run of B (and A, if time allows) with the
  cache off and on via `make bench-aws` with a `KV_CACHE_MB` parameter, in a lab shared
  with Bonus 1 (budget: ≈ $13 left on 2026-12-08). That needs a template parameter, so a
  template change, so a new ADR before it. Without it, the write-up gives the AWS estimate
  and says by about how much the local figure overstates it.
- **Write-up extras:** a table comparing this design with DAX (placement, write path,
  consistency, scaling), and a note that sampling the per-request log line would probably
  buy more AWS throughput than the cache (M5's profile).

## Failure test

With the cache on (local cluster):

Steps 1–3 run within one TTL (raised to 5 minutes for this test), so the hits in step 3
are not lost to the TTL.

1. Warm the cache on 100 keys.
2. Stop both followers of shard-1.
3. Reads of cached shard-1 keys answer 200 `hit`; uncached ones 503 (one replica of R = 2);
   writes 504 (not committed, so uncertain: those keys then answer `bypass` and 503).
4. Start the followers, write the 100 keys, and read them: each read returns the new value
   (`miss`, then `hit`).
5. Then a planned leader transfer of shard-2: its cached keys answer `miss` once (epoch
   check), then `hit`.

## Questions put to the AI review (answered in `docs/bonus3/ai-review.md`)

- Is the `(owner, epoch)` check enough during a migration's copy phase, before cutover,
  when writes go to the source and are copied to the destination? Analysis: yes. The
  owner is the source until cutover, every write passes `write()`, and the copy doesn't
  change values.
- Should `HEAD` hits on negative entries be allowed? A `PUT` creating the key invalidates
  first, so yes.
- Is 96 bytes per entry a fair overhead estimate? It is checked against `runtime.MemStats`
  in a test with 100k entries.
