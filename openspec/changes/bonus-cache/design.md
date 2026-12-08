# Design

The decisions are ADR-0049 (the cache) and ADR-0050 (keeping it correct). This file is how
they are built and measured.

## Shape

```
GET/HEAD item ─► observe ─► item() ─► read()
                                        │ cache.Get(key, owner, epoch)
                                        ├─ hit ─────────────► answer (X-KV-Cache: hit)
                                        ├─ bypass (uncertain / off) ─► replicas, no fill
                                        └─ miss: start := cache.Seq()
                                              ask R replicas (unchanged)
                                              cache.Fill(key, start, owner, epoch, answer)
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
- **Size** of an entry: `len(key) + len(body) + len(stamp) + len(owner) + 96` (a fixed
  overhead estimate for the element, the map slot and the struct). The cache keeps the sum
  under the limit by evicting from the back. Elements with `inFlight > 0` are skipped.
- **API:**
  - `Get(key, owner, epoch, now) (Entry, Result)`, where `Result` is `Hit`, `Miss` or
    `Bypass`;
  - `Seq() uint64`;
  - `Fill(key, start, owner, epoch, Entry, now) SkipReason`;
  - `BeginWrite(key)`;
  - `EndWrite(key, uncertain bool, now)`;
  - `Stats()`.
- **Time** is passed in, so tests use a fake clock.
- **Locking:** one `sync.Mutex`. If the benchmark shows contention on it (pprof
  `sync.(*Mutex).Lock` above a few percent), it becomes 16 shards by `xxhash(key)`. The
  per-key check makes per-shard sequences and floors correct.

## Coordinator

- **`read`** gets the cache lookup before `ReadTargets`. It needs the key's owner and that
  set's epoch, through a new `Membership.Owner(routingKey) (id string, epoch uint64)` under
  the read lock.
  - On a hit, it writes the cached answer the same way as a replica answer, so the headers
    and body bytes are identical.
  - The log line's `replicas` field is empty on a hit, and `cache=hit` is added.
- **`write`** calls `BeginWrite` at the top and `EndWrite` in a `defer`, with an
  `uncertain` flag set on these paths:
  - `client.Do` error;
  - 504;
  - 503 after the request was sent;
  - the 409 → 503 path.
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
| Staleness window | an uncertain write's key may lag the store by up to the TTL | the race tests (ADR-0050), and the failure test below |
| Masking an outage | hot keys stay readable when their set has no quorum; the 503 alerts see less | a set's two followers stopped: cached keys 200, others 503 |
| Memory | `KV_CACHE_MB` more for the coordinator, plus garbage collection | RSS before and after, `go_memstats` |

## Measurement method

- **Local, first.**
  - The cluster as in `make local-up`, with a Compose override that limits the coordinator
    container to **1 CPU**, so the coordinator, not the laptop, is the bottleneck, as in
    AWS.
  - 100,000 records of ≈ 1 KB, loaded once.
  - go-ycsb through `bench/capstonekv`, 64 threads, 2 minutes per run.
  - Workloads C (new file, 100% reads), B, A, uniform B, and B with 64 KiB values.
  - Cache off, then on (64 MB; 8 MB for the uniform case). 3 runs each; the median is
    reported.
  - From Prometheus: the coordinator's CPU (`process_cpu_seconds_total`), the replicas'
    read rate, the hit ratio, `fills_skipped`, evictions, RSS.
  - Script: `scripts/cache-bench.sh`. Raw output under `bench-results/`. Write-up in
    `docs/bonus3/benchmark.md`.
- **Prediction, written before the first run.**
  - B: +20 to +40% throughput.
  - C: more than B.
  - A: within ±5% (no gain, small cost).
  - Uniform B with 8 MB: a small loss (−0 to −5%).
  - Large items: a smaller gain than B.
  - Where reality differs, the write-up says by how much and why.
- **AWS, optional.** If the author approves a lab session (budget: ≈ $13 left on
  2026-12-08), B and A with the cache off and on via `make bench-aws` with a
  `KV_CACHE_MB` parameter. That needs a template parameter, so a template change, so a
  new ADR before it. Otherwise the local numbers stand, and the write-up says the AWS
  numbers were not taken.

## Failure test

With the cache on (local cluster):

1. Warm the cache on 100 keys.
2. Stop both followers of shard-1.
3. Reads of cached shard-1 keys answer 200 `hit`; uncached ones 503; writes 503 (no
   quorum).
4. Start the followers, write the 100 keys, and read them: each read returns the new value
   (`miss`, then `hit`).
5. Then a planned leader transfer of shard-2: its cached keys answer `miss` once (epoch
   check), then `hit`.

## Open questions for the AI review

- Is the `(owner, epoch)` check enough during a migration's copy phase, before cutover,
  when writes go to the source and are copied to the destination? Analysis: yes. The
  owner is the source until cutover, every write passes `write()`, and the copy doesn't
  change values.
- Should `HEAD` hits on negative entries be allowed? A `PUT` creating the key invalidates
  first, so yes.
- Is 96 bytes per entry a fair overhead estimate? It is checked against `runtime.MemStats`
  in a test with 100k entries.
