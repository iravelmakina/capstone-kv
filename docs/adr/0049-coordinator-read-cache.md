# ADR-0049: A read cache in the coordinator ("poor man's DAX")

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"). Drafted with Claude Code for the course's Bonus 3 (caching layer). Accepted
  before the AI design review (task 1.4); what that review changes goes in new ADRs.
- Date: 2026-12-08
- Superseded in part by ADR-0051 (after the AI design review, 2026-12-08).
- Related: ADR-0050 (keeping the cache correct), ADR-0021 (W = 2, R = 2), ADR-0028 (stamps
  and ETags), ADR-0033 (migrations), ADR-0036 (leader transfers), ADR-0037 (the read
  trigger dropped because the coordinator is the read bottleneck).

## Context

The brief's Bonus 3 asks for "poor man's DAX": a cache in front of the store, with
invalidation, a TTL, a measured gain, and an honest account of when the cache hurts.

What M5 measured (`docs/m5/benchmark.md`):

- **Reads are bound by the coordinator, not the replicas.** Under workload B (95% reads)
  the coordinator reached 99% CPU first. The replicas' read p99 never passed 8 ms. A third
  replica set changed nothing for B (−1.6%), and ADR-0037 dropped the read trigger for this
  reason.
- **Where the coordinator's CPU goes** (pprof, 30 s of workload B at ≈ 2,500 reads/s):
  - the HTTP server: 35%;
  - a read's two replica calls (`ask`, R = 2): 26%;
  - network system calls: 22%;
  - memory allocation: 13%;
  - the JSON log line: 6%.
- **The log pipeline costs almost as much as the coordinator.** Writing and shipping one
  log line per request takes about half a core outside the process (`alloy`, `dockerd`).

So a cache that answers a read without the two replica calls removes the largest cost the
coordinator controls on a read. It does not remove the HTTP server, the log line or the
shipping.

There is **one coordinator**: M5's non-goals keep it that way. Every write reaches the
replicas through `Coordinator.write`. Replicas take writes only from the coordinator (the
public API) and from each other (replication, migration copies), never from clients.

## Decision

1. **Where: inside the coordinator process.**
   - An in-memory cache in front of `Coordinator.read`, keyed by the item's storage key
     (table + partition key + sort key, `shard.StorageKey`).
   - Every write passes through the same process, so the coordinator can invalidate
     exactly; how is in ADR-0050.
2. **What is cached:** the answers to `GET` and `HEAD` on an item.
   - **Found:** the body and the stamp (`X-KV-Timestamp`, `ETag`).
   - **Not found:** a negative entry, so `EXISTS` on a missing key is cheap too.
   - **Never cached:** a 503 or 504. A table that doesn't exist and a bad key are answered
     before the cache.
   - **Items over `KV_CACHE_MAX_ITEM`** (default 64 KiB) are served but not cached, so one
     large item can't push out hundreds of small ones. The store's limit is 1 MiB.
3. **Bounded by bytes, LRU, plus a TTL.**
   - **`KV_CACHE_MB`:** memory for values, keys and bookkeeping. Default **0**, which means
     the cache is off.
   - **Eviction:** least recently used first.
   - **TTL, `KV_CACHE_TTL`** (default 30 s): an entry older than this is a miss. Invalidation
     (ADR-0050) keeps entries correct. The TTL is the bound for what invalidation can't see:
     a write whose outcome is unknown, or a cause nobody foresaw.
4. **An entry belongs to a set and a leader epoch.**
   - When an entry is filled, it records the set that owned the key and that set's epoch.
   - A hit checks both against the membership. If the key's owner changed (a migration's
     cutover, ADR-0033) or the set's epoch changed (a failover or a planned transfer,
     ADR-0020, ADR-0036), the entry is a miss and is refilled.
   - This costs one ring lookup per hit, which the read does anyway. In exchange, nobody
     has to reason about which entries a migration or a failover makes wrong.
5. **Off by default.**
   - With `KV_CACHE_MB=0` the coordinator behaves exactly as in M5, so the defended
     milestone doesn't change.
   - The benchmark turns the cache on and off to compare.
   - Whether to turn it on in the deployed stack (a template parameter) is decided after the
     measurement, from its numbers.
6. **What a client sees.**
   - Every item read answers with **`X-KV-Cache: hit | miss | bypass`**:
     - `bypass`: the cache is off, the item is too large, or the key is within an uncertain
       write's window (ADR-0050).
   - Nothing else changes: the same status codes, body, `ETag` and `X-KV-Timestamp`.
   - The header goes into `api/openapi.yaml` as an optional response header.
7. **Promise to clients.**
   - With the cache on, a read that starts after a write was acknowledged never returns a
     value older than that write. That is what R + W > N gives without the cache.
   - The one exception is a write the client was **not** told succeeded (503 or 504 after it
     was sent), if it lands later. The cache shows it at most one TTL after the store does
     (ADR-0050, decision 3).
8. **Observability.** On the metrics port:
   - `kv_cache_requests_total{result="hit|miss|bypass"}`;
   - `kv_cache_fills_skipped_total{reason="write_in_flight|written_since|uncertain|too_large"}`;
   - `kv_cache_evictions_total{reason="size|ttl|epoch"}`;
   - `kv_cache_bytes` and `kv_cache_entries`.

   Also:
   - the request's log line gets `cache=hit|miss|bypass`;
   - the dashboard gets a "Cache" row: hit ratio, bytes, evictions, skipped fills;
   - the runbook gets an entry on what a falling hit ratio means.

## Alternatives considered

- **A separate cache tier** (Redis, ElastiCache), the shape of the real DAX:
  - one more network hop per read, so it trades the replica calls for a cache call;
  - invalidation goes over the network, so it is no longer exact (a failed delete leaves a
    stale entry);
  - it costs money in the sandbox and has nothing to put in front of but the coordinator.
  - It would make sense with several coordinators. The cost is at least one more
    t3.micro-sized node plus its operational work.
- **Client-side cache** (in `kvbench` or the `capstonekv` binding): helps one client, can't
  see other clients' writes, and invalidation would rely on the TTL alone. Rejected.
- **Cache in the replicas:** the replicas aren't the bottleneck (read p99 ≤ 8 ms). The
  coordinator's two calls per read would stay. Rejected.
- **Write-through** (fill the entry from a successful `PUT`'s body): saves the one miss after
  a write, but the body sent is not always the value that won.
  - A stale retry is `superseded` (ADR-0028), and the coordinator would cache the loser.
  - It doesn't know the new epoch and LSN either.
  - Invalidate-only is simpler and has no such case.
- **Cache on by default:** would change M5's defended behaviour and its numbers.

## Consequences

- **Workload B should get faster**, but the expected gain is bounded by the profile:
  - At most the 26% that `ask` takes, plus some allocation, comes off a hit.
  - The prediction, written before measuring: **+20 to +40%** throughput on B with a
    zipfian distribution and a cache large enough for the hot set, and read p99 down by
    about the replicas' share.
  - The measurement (tasks 6–7) checks this. A result outside that range is reported as it
    is, with the reason.
- **Reads of cached keys keep working when their set has lost its read quorum.** Before,
  such a read was a 503.
  - This is correct: no write can commit in a set without a leader and a quorum, so the
    cached value is still the latest.
  - It changes what the M4 alerts see during an outage: fewer 503s for hot keys. The runbook
    says so.
- **Memory:** up to `KV_CACHE_MB` more for the coordinator. On a t3.medium (4 GiB), the
  measurement uses 64 MB (task 6) and checks the process's resident memory before and
  after, rather than assume it.
- **A restart empties the cache**, and the first minutes are slower than a warm cache, as
  before the cache existed.
- **With several coordinators** (not built) invalidation would be local, and another
  coordinator's entries could be stale for up to the TTL. A shared tier or invalidation
  messages would be needed then. Recorded, not built.
- **When the cache hurts** is measured, not only argued (design, "When the cache hurts"):
  - write-heavy load;
  - a key space much larger than the cache;
  - large items;
  - a cold start;
  - the bookkeeping cost on every miss.
