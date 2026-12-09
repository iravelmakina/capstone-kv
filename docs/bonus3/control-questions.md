# Bonus 3: questions to expect at the defense, with short answers

> Written by Claude Code on 2026-12-09 from the ADRs and the measurements; the brief has
> no control questions for bonuses, so these are the ones the topic invites. Each answer
> points to where the detail is.

**1. Where does the cache sit, and why there?**
- **Where:** inside the coordinator process, keyed by the item's storage key.
- **Why there:** every read and write passes through the coordinator, so it sees every
  write to the keys it caches and can drop them. No other cache would have to be told.
- **The cost:** one coordinator means one cache. Several coordinators would need
  invalidation between them, which is a non-goal (ADR-0049).

**2. How is it invalidated?**
- **On write:** a write drops its key before it is sent to the leader, and again when
  its answer arrives, before the client hears it.
- **Fills that race a write:** a read that started before a write's end may not fill the
  key. Per-key write markers, a global sequence and a floor raised on every removal
  enforce this (ADR-0050, ADR-0051).
- **Uncertain outcomes:** a write whose outcome isn't certain (504, a transport error, a
  503 after sending) keeps the key out of the cache for one TTL. It might still land.

**3. What does the TTL do, if writes already invalidate?**
- It bounds what invalidation can't see: a change that didn't pass through this
  coordinator, or a write whose outcome stayed unknown.
- It also ages out cold entries.
- 30 s by default. Measured: 1 s still gives hit ratio 0.23 under B, 30 s gives 0.60.

**4. Can a client read something older than its own acknowledged write?**
- **Not observed:** 0 stale reads of 1,017,508 under two leader transfers and a stopped
  follower (`bench/stalecheck`).
- **Covered by tests:** the race tests cover the interleavings the AI review found.
- **Why it holds:** entries are tagged with the owning replica set and its epoch, so a
  transfer or failover makes them miss once.

**5. What is the measured gain?**
- **Read-mostly loads (B and C):** about +50% throughput on a 1-CPU coordinator, with
  `GOMAXPROCS=1`. About +11% of it comes from the larger heap, not from skipped replica
  calls.
- **CPU:** a hit saves about 40% of a read's CPU.
- **Latency:** read p50 halves (8 → 4.5 ms).
- **In AWS:** +45% for B (3,958 → 5,728 ops/s, read p50 3.4 → 1.8 ms). That was one run per
  setting, and without the log shipping that the +13–15% prediction assumed, so that
  prediction is still untested.
- Detail in [`benchmark.md`](benchmark.md).

**6. When does the cache hurt, or not help?**
- **Write-heavy loads (A):** +3%, noise; writes keep dropping hot keys.
- **A key space much larger than the cache (uniform, 8 MB):** hit ratio 0.06, no gain
  beyond what a larger heap gives.
- **Cold start:** about 20 s to warm.
- **Outages:** it hides them. Hot keys of a set without quorum keep answering 200, so
  the 503 alerts see less. This is why the cache stays off by default.
- **Its own cost:** too small to measure. The cache code is about 1% of CPU, and the
  mutex doesn't show in the profile.

**7. How is it different from DAX?**
- **Placement:** DAX is a separate write-through cluster. This cache is in-process and
  invalidates on write.
- **Consistency:** DAX serves eventually consistent reads (TTL 5 min) and doesn't keep
  several clusters coherent. Here one coordinator sees every write, so dropping keys on
  write is enough, and no stale read was seen.
- Table in [`benchmark.md`](benchmark.md#the-cache-compared-with-dax).

**8. What surprised you?**
- **The prediction was low** (+25–31% predicted, +50% measured). M5's profile split a
  replica call's cost across three lines.
- **The cache's gain was partly not the cache's:** the heap played a part.
- **Two setup flaws mattered more than the cache:** kvbench's threads sharing random
  seeds on macOS, and `GOMAXPROCS=12` under a 1-CPU limit. Both are written up, and the
  affected runs were redone.
