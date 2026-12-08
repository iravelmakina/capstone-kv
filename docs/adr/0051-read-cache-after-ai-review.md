# ADR-0051: The read cache after the AI design review

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"), with the verdicts in `docs/bonus3/ai-review.md`. Drafted with Claude Code.
- Date: 2026-12-08
- Supersedes in part:
  - ADR-0049: decision 2, what a `HEAD` fills; decision 6, what `bypass` means; the gain
    prediction under Consequences.
  - ADR-0050: decision 2, how markers are removed, plus a stamp check; decision 3, which
    outcomes are uncertain.
  - The rest of both stands.

## Context

The independent review (`docs/bonus3/ai-review.md`) found the following:

- **W1, a deterministic bug.** A `HEAD` miss fills a positive entry with no body. A later
  `GET` hit then answers 200 with an empty body.
- **W2 and I-1, a stale fill.** ADR-0050 raises the floor only when the LRU evicts a marker.
  A marker dropped by a TTL or epoch check loses its `lastWrite`. A slow read can then
  fill a value older than an acknowledged write.
- **W3, an optimistic prediction.** The predicted +20–40% passes the ceiling set by M5's own
  profile. The local setup favours the cache. The proposal's "99% CPU" is in
  `docs/m5/benchmark.md` (session 1, calibration), which the reviewer didn't read. But it,
  like the profile run's 92%, measures the **instance**. The **process** used 52% of its 2
  CPUs, and the rest is mostly the log pipeline, which a hit doesn't reduce.
- **W4, two points.**
  - The proof needs a replica premise the reviewer couldn't check.
  - "Uncertain" was a deny-list of four outcomes, so any other status counted as certain.
- **W5 and §2–§3: missing pieces.**
  - Missing measurements: hot-key stampede, warm transfer, hit and miss latency, YCSB D,
    a size curve, a TTL sweep, end-to-end staleness.
  - Missing design: an opt-out like DAX's `ConsistentRead`, and the order of the cache
    relative to authentication and quotas.
  - Missing write-up: a comparison with DAX.

**The replica premise was checked in the code.** ADR-0023 point 2 says a follower
appends, fsyncs and **applies** what it receives, and only then acknowledges it with its
next pull. `internal/shard/replica.go` does the same: only the leader waits for the commit
to apply (`advanceCommitLocked`). So when the leader answers 200, the leader and at least
one follower serve the new value. Any two of the three replicas include one of them, so an
R = 2 read that starts after the ack sees the write. The reviewer's I-2 can't happen.

## Decision

1. **What fills, and what bypasses.** Supersedes ADR-0049, decisions 2 and 6.
   - **Fills:**
     - a `GET` fills found and not-found entries;
     - a `HEAD` fills **only not-found entries**;
     - a positive `HEAD` answer is never filled.
   - **Serving `HEAD`:** an entry filled by a `GET` serves later `HEAD`s, with no body.
   - **Opting out:** a request with `Cache-Control: no-cache` is neither served nor filled
     from the cache, like DAX's pass-through for strongly consistent reads.
   - **`X-KV-Cache: bypass`** means one of three things: the cache is off, the key is in an
     uncertain write's window, or the request said `no-cache`.
   - **A body over `KV_CACHE_MAX_ITEM`** is a `miss` with the fill skipped as `too_large`,
     since the size is known only after the replicas answer.
   - **Ordering:** the cache sits inside the item handler, after authentication and the
     scope check. Once Bonus 1 is merged, it also comes after the quota, so a cached read
     still needs a key and still costs a token.
2. **Markers are never lost silently.** Supersedes ADR-0050, decision 2, in part.
   - **One `drop(elem)` for every removal** of an element. That covers LRU eviction, and a
     TTL or epoch removal of a marker with nothing in flight. `drop` sets
     `floor = max(floor, lastWrite)` first.
   - **A TTL or `(owner, epoch)` mismatch clears the element's value and keeps its marker.**
     Only LRU pressure removes the element itself.
   - **A marker without a value** (one made by `BeginWrite` on a key that had no entry) has
     no owner and no epoch, and is never a "mismatch".
   - **The stamp check, added beside the sequence check:**
     - A marker keeps the stamp of the last acknowledged write (`X-KV-Timestamp` from the
       write's answer).
     - A fill whose answer has an older stamp is skipped (`older_than_write`).
     - A fill never replaces a value whose stamp is newer than its own.
     - The sequence and floor check stays primary: a not-found answer and a never-written
       key have no stamp.
3. **Uncertain is everything not known to be certain.** Supersedes ADR-0050, decision 3,
   in part.
   - **Certain:**
     - 200 and 204;
     - 400;
     - 404;
     - 412;
     - a 503 decided before sending ("no live leader").
   - **Every other outcome is uncertain:**
     - any other status;
     - a transport error;
     - 504;
     - a 503 after sending.
   - The rest of decision 3 stands: an uncertain write keeps the key out of the cache for
     one TTL.
4. **Misses are coalesced per key.**
   - Concurrent misses on a key share one replica read.
   - `EndWrite` ends the key's current flight, so a read that starts after a write's ack
     never joins a read that started before it.
   - Each read still records its own `start` for the fill guard.
   - This bounds the stampede on hot keys after each write.
5. **The prediction, corrected.** Supersedes ADR-0049, Consequences, "Workload B should get
   faster".
   - **The formula.** `ask` is 26% of the coordinator process's CPU under B, including its
     own syscalls and allocations. A hit ratio h saves at most 0.26·h of it, so the
     process-bound ceiling is **1/(1 − 0.26·h) − 1**.
   - **Process level:** about **+31% at h = 0.9**, before the cache's own costs.
   - **Instance level in AWS:** the log pipeline, Alloy and dockerd keep their share, so
     roughly **+13–15%** throughput.
   - **Primary metric:** coordinator CPU-seconds per 1,000 reads, from the process and from
     the host. Throughput comes second.
   - **The bracketing run:** one local run pins the coordinator and Alloy to the same
     1-CPU cpuset, so the log shipping competes as it does in AWS.
   - **AWS:** one run of B with the cache off and on is recommended, in a lab shared with
     Bonus 1. The author decides by the budget. Without it, the write-up says the local
     figure overstates the AWS gain, and by about how much.
6. **Why invalidate-only, restated.** Corrects the reason in ADR-0049's alternatives.
   - A superseded write could simply not be filled.
   - The real cost of write-through is that write acknowledgements can arrive in a
     different order from the commits, so every write-through fill needs a stamp
     comparison.
   - That is not worth it for a bonus that measures reads.
   - ADR-0050's "96 threads" refers to M5's benchmark; this design's runs use 64.

## Consequences

- **The replica premise is now a written dependency.** A test acknowledges a write, then
  reads from exactly the acknowledging follower and the lagging one, and must see the new
  value. A future change to apply-on-commit for followers would fail that test, not
  silently make the cache stale.
- **More cases to test**, each in the tasks:
  - W1's `HEAD`-then-`GET`;
  - I-1 step by step;
  - a TTL or epoch removal between `EndWrite` and `Fill`;
  - two reads filling in reverse order;
  - coalescing across a write;
  - the outcome allow-list.
- **The measurement grows:**
  - hot-key stampede;
  - a transfer while the cache is warm;
  - hit and miss latency apart;
  - YCSB D;
  - four cache sizes;
  - a TTL sweep;
  - an end-to-end staleness checker;
  - the Alloy-in-cpuset run.

  It stays local unless the author approves AWS.
- **The TTL default** (30 s) stays until the sweep. A change after measuring is a new ADR.
