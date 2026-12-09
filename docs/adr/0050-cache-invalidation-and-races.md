# ADR-0050: Keeping the coordinator's read cache correct

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"). Drafted with Claude Code for the course's Bonus 3 (caching layer). Accepted
  before the AI design review (task 1.4); what that review changes goes in new ADRs.
- Date: 2026-12-08
- Superseded in part by ADR-0051 (after the AI design review, 2026-12-08).
- Related: ADR-0049 (the cache), ADR-0021, ADR-0028, ADR-0033, ADR-0036.

## Context

ADR-0049 puts a read cache in the one coordinator that every write passes through.
Deleting the entry on each write is not enough. Four cases break a naive cache:

1. **A read races a write.** A read asks the replicas and gets the old value. Meanwhile a
   write lands and invalidates the key. Then the read fills the cache with the old value,
   which is now stale until the TTL. This is the classic look-aside race (memcache at
   Facebook solved it with leases).
2. **A write's outcome is unknown.** The coordinator sent it, then got no answer (the
   leader died), or a 504 (appended but not confirmed by W = 2 within the commit timeout).
   The write may still commit later. A fill made in between holds the old value.
3. **Ownership or leadership moves.**
   - A migration's cutover moves a key to another set (ADR-0033).
   - A failover or a planned transfer gives a set a new epoch (ADR-0020, ADR-0036).
   - With W = 1 (allowed, R = 3), a failover can lose an acknowledged write that the cache
     still holds.
4. **Memory for the bookkeeping must stay bounded.** A cache can't remember every key ever
   written.

## Decision

1. **Every write invalidates, whatever its outcome.**
   - `Coordinator.write` calls `cache.BeginWrite(key)` before its first attempt and
     `cache.EndWrite(key, outcome)` after the last.
   - This covers retries after a 409 (ADR-0036), holds, cutovers and every error path.
   - A write refused before routing (bad key, unknown table) never reaches `write`, and
     changes nothing.
2. **Fills are guarded by a per-key write marker and a global sequence.**
   - **The marker.** The cache keeps a counter `seq`, raised by each `EndWrite`. For a key,
     it keeps `{inFlight int, lastWrite uint64}` in the same LRU as the values (a few dozen
     bytes).
     - `BeginWrite` drops the value and increments `inFlight`.
     - `EndWrite` sets `lastWrite = ++seq` and decrements `inFlight`.
   - **A read** records `start = seq` before it asks the replicas. Its fill is kept only if
     the key has no write in flight and `lastWrite ≤ start`. Otherwise the fill is skipped
     and counted (`write_in_flight`, `written_since`).
   - **A marker with `inFlight > 0` is never evicted.**
   - **An evicted marker** raises a floor: `floor = max(floor, lastWrite)`. A key without a
     marker counts as `lastWrite = floor`. So losing a marker can only skip a fill that
     would have been safe, never keep one that isn't.
   - **All of this is under one mutex.** If the benchmark shows contention, the cache is
     split into 16 shards by key hash, each with its own mutex, sequence and floor. The
     check is per key, so per-shard sequences are enough.
3. **Uncertain outcomes close the key to the cache for the TTL.**
   - An `EndWrite` with outcome `uncertain` also sets `noFillUntil = now + TTL` on the
     marker. Until then the key is not served from the cache and not filled; its reads
     answer `X-KV-Cache: bypass`.
   - Uncertain means:
     - the leader didn't answer;
     - 504;
     - 503 after the request was sent;
     - the 409 that turned into 503.
   - 503 "no live leader" is decided before sending, so it is not uncertain.
   - The bound: no entry is older than the TTL, so the cache lags the store by at most the
     TTL. That holds for anything invalidation can't see, a late commit included. Keeping
     the key out for one TTL after the write only shortens the time a client can see the
     old value. Most uncertain writes become visible (or are lost with a failover, which
     raises the epoch: decision 4) within the commit timeout, well inside it.
   - Uncertain writes are rare: the coordinator's 504 count per set (`notCommitted504` in
     `/health`) stayed at 0 outside the failure tests. Keeping those keys out costs little.
4. **An entry is valid only for the set and epoch it was filled under** (ADR-0049,
   decision 4).
   - A hit compares the entry's `(set, epoch)` with the membership's current owner of the
     key and that set's epoch. A mismatch is a miss, counted as an `epoch` eviction.
   - This covers migrations (cutover and abort), failovers, planned transfers, and a set
     forgotten and re-added. No code path has to flush the cache explicitly.
   - With W = 1, a failover that loses an acknowledged write raises the epoch, so the cache
     stops serving the lost value at the same moment the store does.
5. **What is not protected.**
   - **Writes that don't pass this coordinator.** There are none today. A second
     coordinator, or a manual write on a replica, is bounded only by the TTL.
   - **A replica that silently corrupts data.** The cache serves what the quorum returned
     at fill time, as a read without the cache would have.
6. **Tests prove each case, with an injected pause** between the replicas' answer and the
   fill:
   - a write during the pause → no fill;
   - a write finished just before the read's start → fill;
   - a 504 → bypass for the TTL, then fill;
   - an epoch change → miss;
   - an owner change after a cutover → miss;
   - an evicted marker → the floor skips the fill.

   Plus a randomized test run with `-race`: many readers and writers on few keys, a fake
   store with a delay. After every acknowledged write, no read returns an older value.

## Alternatives considered

- **Delete on write, no guard:** the race in case 1 is real under workload B (95 readers
  and 5 writers on the same hot keys). Rejected.
- **One global generation** (skip a fill if any write happened during the read): no
  per-key state at all. But with 96 threads and 5% writes, nearly every fill would be
  skipped under load. Rejected.
- **Leases** (memcache): a miss gets a token, and a write voids it. Equivalent to the
  markers, but built for a cache in another process. In-process markers are simpler.
- **Flush the whole cache on any leader change or migration step:** simple, but a planned
  transfer of shard-1 would empty shard-2's entries too. The `(set, epoch)` tag drops
  exactly the entries that changed. Rejected.
- **No TTL, invalidation only:** case 3's W = 1 loss and anything unforeseen would stay
  stale forever. The TTL is the honest bound. Rejected.

## Consequences

- **The promise** in ADR-0049 holds for every write a client was told succeeded. The
  exception is bounded and documented: an uncertain write, for at most the TTL.
- **Each miss costs** one marker lookup and one sequence read, which the benchmark measures.
- **More code in the read and write paths**, and therefore more to test. This ADR's test
  list is part of the change's tasks.
