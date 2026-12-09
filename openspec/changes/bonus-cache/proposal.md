# Proposal

> **Approved** by the author on 2026-12-08 ("Accept as drafted"), before the AI design
> review (task 1.4). Written by Claude Code on 2026-12-08 from the brief's Bonus 3
> ("Caching layer: poor man's DAX"), the coordinator's read and write paths, and M5's
> benchmark and CPU profile (`docs/m5/benchmark.md`). The decisions are in ADR-0049 and
> ADR-0050, both **Accepted**. No code until this change is committed (CLAUDE.md, rule 1).

## Why

M5 showed that reads are bound by the coordinator, not the replicas. Under workload B the
coordinator reached 99% CPU while the replicas' read p99 stayed under 8 ms, and a third
replica set didn't help (ADR-0037). A quarter of the coordinator's CPU on a read is its two
replica calls (R = 2).

The brief's Bonus 3 asks for "poor man's DAX": a cache with invalidation, a TTL, a measured
gain, and an honest answer about when the cache hurts.

> **Later (2026-12-08, after the AI design review, ADR-0051):** "99% CPU" is the
> coordinator **instance** (M5 session 1). In the profiled run the process used 52% of its 2
> CPUs, and the instance was at 92%: the log pipeline takes much of the rest. So the gain
> from a cache is bounded at about +31% for the process and +13–15% for the AWS instance
> (ADR-0051, decision 5). Also changed by the review: `HEAD` fills only not-found entries,
> `Cache-Control: no-cache` opts out, uncertain is everything not known to be certain, misses
> are coalesced, and the measurement grows (`design.md`).

## What Changes

- **A read cache in the coordinator.**
  - In memory, keyed by the item's storage key.
  - It holds `GET` and `HEAD` answers, found (body and stamp) and not found. 503s and 504s
    are never cached.
  - LRU, bounded by `KV_CACHE_MB`. Items over `KV_CACHE_MAX_ITEM` (64 KiB) are not cached.
  - TTL `KV_CACHE_TTL` (30 s).
  - **Off by default** (`KV_CACHE_MB=0`): M5's behaviour stays as defended. ADR-0049.
- **Exact invalidation for the writes this coordinator sees.**
  - Every write drops the key, whatever its outcome.
  - A read's fill is kept only if no write to the key started or ended during the read
    (per-key markers and a sequence; an evicted marker raises a floor).
  - A write with an unknown outcome (504, no answer) keeps the key out of the cache for the
    TTL.
  - An entry is valid only for the replica set and leader epoch it was filled under, which
    covers migrations, failovers and planned transfers with no explicit flush. ADR-0050.
- **`X-KV-Cache: hit | miss | bypass`** on every item read; `api/openapi.yaml` gets it as an
  optional header.
- **Metrics:** `kv_cache_requests_total{result}`, `kv_cache_fills_skipped_total{reason}`,
  `kv_cache_evictions_total{reason}`, `kv_cache_bytes`, `kv_cache_entries`.
  Also `cache=` in the request log line, a "Cache" dashboard row and a runbook entry.
- **Measured.**
  - Locally first: YCSB C, B and A, a uniform B with a cache much smaller than the data, a
    cold start and large items, each with the cache off and on. The coordinator gets one
    CPU, so it is the bottleneck as in AWS.
  - In AWS only if the author decides the budget allows (one lab session, shared with
    Bonus 1's if possible).
  - The prediction is written down before measuring.
  - Results, and when the cache hurts, in `docs/bonus3/`.

## Capabilities

### New Capabilities

- `read-cache`: the coordinator's read cache — configuration, what it serves, invalidation
  and the fill guard, uncertain writes, the set-and-epoch rule, its bounds, header and
  metrics.

### Modified Capabilities

None. With the cache off every existing requirement holds unchanged. With it on, the
existing read requirements (`quorum-reads`, `kv-api`) still hold for every acknowledged
write, per `read-cache`'s requirements.

## Impact

- **Code:**
  - new package `internal/cache`;
  - `internal/coordinator` (read, write, metrics);
  - `cmd/kvnode` (three flags);
  - `api/openapi.yaml`;
  - `monitoring/` (dashboard row);
  - `scripts/` (a local cache benchmark);
  - `docs/bonus3/`.
- **AWS:**
  - no template change unless the measurement makes the case for turning the cache on in
    the stack. That would be a new ADR, with a parameter defaulting to off.
  - A lab session only with the author's approval.
- **Branch:** `bonus-cache`, cut from `m5-production` (`ba278a3`). It is rebased on `main`
  once M5's PR #7 is merged.
