# Bonus 3 AI design review

> The critique must come from a **fresh AI session with no project context**, not from
> the session that drafted the design (course rule; CLAUDE.md rule 5). This file holds the
> prompt, the transcript and the verdicts.

**How it was run:**
- Claude Code (Opus 5.5), in the session that drafted Bonus 3, proposed a separate session
  with no access to the drafting conversation, in read-only (plan) mode. The author started
  it on 2026-12-08.
- It received only the prompt below and read the files on branch `bonus-cache` (ADRs 0049
  and 0050 Accepted by the author on 2026-12-08, committed in `4f6bf46`).
- Its final message (2026-12-08) is saved below verbatim, taken from the session's exported
  transcript, with its headings moved two levels down.

## Prompt

```text
You are a senior distributed-systems engineer reviewing a student's design. Be critical: your job is to find weaknesses, not to praise.

Context: a course project to build a small DynamoDB-like key-value store. It has 2 to 3 shards, each a replica set of 3 with a single leader (W = 2, R = 2, last-writer-wins stamps), and one coordinator that routes every public request. It runs in a restricted AWS Academy sandbox with about $13 of credit left. This change is the optional Bonus 3: "Caching layer — implementing poor man's DAX. Invalidation, TTL, measured gain — and an honest answer about when the cache hurts." The design puts an in-process read cache in the coordinator.

Read only these files in the repository at its current working tree (branch `bonus-cache`; the spec is committed and no code exists yet). Do not change any file, do not switch branches, and make no AWS or network calls:
- the "Bonus" section of `docs/course/capstone-brief.md`
- `openspec/changes/bonus-cache/proposal.md`, `design.md`, `tasks.md`, `specs/read-cache/spec.md`
- `docs/adr/0049-coordinator-read-cache.md`, `docs/adr/0050-cache-invalidation-and-races.md`
- for background on what exists: `internal/coordinator/coordinator.go` (the `read`, `ask` and `write` functions), `internal/coordinator/membership.go` (owner lookup, epochs, `WriteTarget`, `ReadTargets`), `internal/shard/migrate.go`, `docs/adr/0021-*.md`, `docs/adr/0028-*.md`, `docs/adr/0033-*.md`, `docs/adr/0036-*.md`, and the "CPU profile" part of `docs/m5/benchmark.md`

Give:
1. The 5 most serious weaknesses, ranked. For each: what is wrong, why it matters (correctness of invalidation and the fill guard under concurrency, failover, migration and uncertain writes; whether the measured gain will be real; the honesty of the "when the cache hurts" analysis; memory and cost), and what you would do instead.
2. Any decision where a rejected alternative is actually better.
3. Anything missing that the brief's Bonus 3 should cover.
4. Any concrete interleaving of reads, writes, failovers or migrations that would make a read return a value older than an acknowledged write, despite the design's claims. Give it step by step, or say you found none after trying.
Be specific and cite the document and section.

Your final message must be the full review as Markdown. Start it with a heading "Independent AI design review — Bonus 3 (bonus-cache)", then a line stating that you are a fresh session with no prior project context, the model you are, the date, and exactly which files you read. That final message is the deliverable: the author will paste it verbatim into `docs/bonus3/ai-review.md`, so do not write it to a file yourself.
```

## Transcript

### Independent AI design review — Bonus 3 (bonus-cache)

I am a fresh session with no prior project context. Model: Claude Opus 5.5 (`claude-opus-5-5`). Date: 2026-12-08. **Files read** (working tree, branch `bonus-cache`, nothing modified): the "Bonus tasks" section of `docs/course/capstone-brief.md`; `openspec/changes/bonus-cache/proposal.md`, `design.md`, `tasks.md`, `specs/read-cache/spec.md`; `docs/adr/0049-coordinator-read-cache.md`; `docs/adr/0050-cache-invalidation-and-races.md`; `internal/coordinator/coordinator.go`; `internal/coordinator/membership.go`; `internal/shard/migrate.go`; `docs/adr/0021-n-w-r-values.md`; `docs/adr/0028-record-versions-and-lww.md`; `docs/adr/0033-rebalancing-algorithm.md`; `docs/adr/0036-leader-placement.md`; the "Where the coordinator's time goes" section of `docs/m5/benchmark.md`. The harness also put the repository's `CLAUDE.md` into my context automatically. I did **not** read `ownerLocked` (it is outside the listed files), ADR-0020/0022/0023 or the replicas' read and apply code. Findings that depend on those say so.

---

#### 1. The five most serious weaknesses, ranked

##### W1. A `HEAD` miss fills a positive entry with no body, and a later `GET` hit serves 200 with an empty body
**What is wrong.** ADR-0049 decision 2 and the proposal cache "`GET` and `HEAD` answers, found (body and stamp)" under one key, the storage key (design §`internal/cache`: the entry has `found`, `stamp`, `body`; nothing records the method). In the existing code, `ask` reads the body only for `GET` (`coordinator.go`, `ask`: `if a.found && method == http.MethodGet { a.body, err = io.ReadAll(...) }`). For `HEAD` the replicas send no body anyway. So a `HEAD` miss gives `answer{found: true, body: nil}`, and `Fill` stores it. The next `GET` for that key is a **hit**. It answers 200 with the right `ETag` and `X-KV-Timestamp` and an **empty body**. The spec's own requirement, "a hit SHALL be answered … with the status, body, `ETag` … of the read that filled the entry", is met to the letter and still breaks `GET`. The `KV_CACHE_MAX_ITEM` check can't work for a `HEAD` fill either: a 1 MiB item filled by `HEAD` has size 0.

**Why it matters.** It is deterministic, not a race. It makes the cache return wrong data. The MCP tools (`item_exists`, then `read_item`) and any EXISTS-then-GET client would hit it. None of the planned tests in tasks 3.2 and 3.4 would catch it, because the scenarios use `GET` twice or `HEAD` twice, never `HEAD` then `GET`.

**Instead.** Pick one:
- (a) Let `HEAD` fill only negative entries. A positive `HEAD` answer is not filled, and a `GET` may serve a later `HEAD`.
- (b) Give an entry a `hasBody` bit. A `GET` that finds `hasBody == false` counts as a miss.
- (c) On a miss, send a `HEAD` to the replicas as a `GET`, so every fill has the body.

Option (a) is the simplest. Add a spec scenario: "`HEAD` then `GET` of an existing item → the `GET` returns the body".

##### W2. The fill guard is only as strong as its marker lifecycle, and the design leaves most of that lifecycle unspecified
**What is wrong.** ADR-0050 decision 2 proves the guard for one removal path only: *LRU eviction* of a marker raises the floor. Other paths remove or rewrite elements, and the documents don't say whether they keep `lastWrite`:
- **TTL expiry.** It is an eviction reason `ttl` (ADR-0049 decision 8), and `Get` treats an old entry as a miss.
- **Owner/epoch mismatch.** ADR-0050 decision 4 says it is "counted as an `epoch` eviction".
- **The end of `noFillUntil`.**
- **A marker created by `BeginWrite` on a key with no entry.** It has no `owner`, `epoch` or `filledAt`, because `BeginWrite(key)` takes none.

A natural implementation does `if expired || mismatch { remove(elem) }` on `Get`. That throws away `lastWrite` without touching the floor. Nothing says what `Fill` does when an entry for the key already exists: overwrite, or compare stamps? Section 4 gives the interleaving this allows.

**Why it matters.** The guard is the only thing standing between the look-aside race (ADR-0050 case 1) and a stale entry that lasts a full TTL. Its correctness is a property of *every* code path that touches an element, not just of the eviction loop. Task 2.2's tests cover only "evicted marker → floor".

**Instead.** Write the invariant into ADR-0050, or a new ADR that supersedes it, and the spec: "an element's `lastWrite` is never lost. Every removal goes through one `drop(elem)` that does `floor = max(floor, lastWrite)`. TTL or epoch expiry clears the *value* and keeps the marker." Add two defences in depth:
- `Fill` never replaces an existing value whose stamp is newer than the answer's stamp. Stamps rise in log order within a set (ADR-0028), and the HLC receive rule keeps that across migrations.
- A `BeginWrite` marker carries no `(owner, epoch)`, and the mismatch check applies only to elements that hold a value.

Add tests: (i) TTL expiry between a write's `EndWrite` and a slow read's `Fill`; (ii) an epoch change in the same window; (iii) two overlapping reads that fill in reverse order.

##### W3. The predicted gain sits at or above the ceiling M5's own profile sets, and the local setup removes the bottleneck the cache can't touch
**What is wrong.**
- The proposal's "Why" says "the coordinator reached 99% CPU". `docs/m5/benchmark.md` says that under B the **process** used 52% of its 2 CPUs, while CloudWatch showed the **instance** at 92%. `alloy`, `dockerd` and `containerd-shim` took about half a core between them (measured under A). The bottleneck in AWS is the instance, and a large share of it is the log pipeline, which a cache hit doesn't reduce: there is still one log line per request.
- The profile's percentages add up to 114% (35 + 26 + 22 + 13 + 7 + 6 + 5), so they are cumulative and overlap. `ask`'s 26% already includes its own syscalls and allocations; it is not an addition to them. A process-bound ceiling is therefore 1/(1 − 0.26·h) − 1. That is **+35% at a 100% hit ratio and +31% at h = 0.9, before the cache's own costs**. The prediction "+20 to +40%" (ADR-0049 Consequences, design "Measurement method") reaches past that ceiling at its top end.
- At the instance level in AWS: 0.26 × ≈1.04 process cores × h ≈ 0.24 core saved out of ≈1.84 cores busy. That is roughly **+13–15% throughput**.
- The local method caps only the coordinator container at 1 CPU (design "Measurement method"). The log shipping (Docker's log driver, Alloy in its own container) and the load generator run outside that cap, so the local setup turns the coordinator *process* into the bottleneck. That is the one setting in which the cache shows its largest gain. In other words, the measurement is built to confirm the prediction.

**Why it matters.** The brief asks for a "measured gain". A +30% gain measured locally that would be about +13% in the real deployment, presented without that caveat, is the kind of result the brief's "honest answer" is meant to rule out.

**Instead.**
- Fix the proposal's "99%" claim. Write down the ceiling formula with h, and predict per workload from the expected hit ratio.
- Make **coordinator CPU-seconds per 1,000 reads**, from `process_cpu_seconds_total` and from the host, the primary metric, with throughput second.
- Run at least one local configuration where the log pipeline shares the coordinator's CPU budget (same cpuset), or one with log lines turned off, to bracket the effect.
- Spend the one AWS session on B with the cache on and off. Its cost is small against $13, and without it the "measured gain" is a lab figure. If no AWS run happens, the write-up must say plainly that the local result overstates the AWS gain, and by about how much.

##### W4. The correctness argument assumes that a quorum read started after an ack returns the acked value; the cache turns any break in that premise into up to 30 s of stale reads
**What is wrong.** Both ADR-0049 decision 7 and ADR-0050 decision 2 rest on this: once `EndWrite` has run (lastWrite ≤ start), a read that starts later and asks R = 2 replicas sees the write. ADR-0021 states that R + W > N gives this. But the overlap guarantees only that *one replica that acknowledged the write* is asked, not that the replica *serves* it:
- ADR-0033 says a follower's ack is its next pull.
- `migrate.go` says that "the map on a **leader** holds committed records only (it applies after the commit)".
- If followers also apply a record only once they learn it has committed (on a later pull), the following can happen just after the client gets 200. A read lands on {the acking follower, the lagging follower}. Both return the old value with the old `(epoch, LSN)`. The guard sees `lastWrite ≤ start` and fills it.

Without the cache, this is one stale read that a retry fixes. With the cache, every reader of a hot key gets the stale value until the TTL ends or the next write.

I can't settle this from the files I was allowed to read; it depends on the replica's apply path (ADR-0023). Followers might instead apply records as they append them. In that case, reads can return values that are not yet committed, and the in-flight and uncertain checks matter even more.

The second half of this weakness is how outcomes are classified. ADR-0050 decision 3 lists the uncertain outcomes as four exceptions; every other outcome counts as certain. In `write()`, the `default:` branch passes through any other status from the leader, for example a 500 after the record was written but the fsync failed. That status is then treated as "certain", although the record may still be replicated.

**Instead.**
- State the replica premise in the new ADR, and test it directly: ack a write, then immediately read from exactly {acking follower, other follower}.
- If followers apply only once committed, have the coordinator fill only from an answer whose stamp is at least the stamp of the key's last acknowledged write. Record that stamp in the marker from the write's `X-KV-Timestamp`. This turns the guard into a version check and removes the dependence on timing.
- Classify outcomes from an allowlist: certain = 2xx, 404, 412, 400, and 503 decided before sending. Everything else is uncertain.

##### W5. "When the cache hurts" leaves out the cases most specific to this design, and none of its rows measure staleness
**What is wrong.** The design's table covers the generic cases: write-heavy load, a key space larger than the cache, cold start, large items, memory and outage masking. It leaves out the effects this particular design causes:
- **Invalidation stampede on hot keys.** There is no request coalescing. After each write to a zipf-hot key, every concurrent reader misses and fans out to R replicas, and their fills race (and are often skipped). Under B, the hottest key takes several percent of all requests, so this is the *steady state* for hot keys, not an edge case.
- **Every entry of a set is dropped at once on any failover or planned transfer** (ADR-0050 decision 4). The ops agent proposes transfers (ADR-0036 D). Each one causes a cold-start dip for a third to a half of the cache, which the "cold start" row never mentions.
- **Hits and misses form two latency populations.** An average p99 hides the fact that misses now cost more: the lookup, the fill, the guard and an eviction. Report p50 and p99 for hits and for misses separately.
- **No staleness measurement.** The "Staleness window" row says "the race tests (ADR-0050)", which are unit tests against a fake store. Nothing measures staleness end to end under load with failures injected.
- **Memory is probably under-accounted.** The 96-byte overhead is low for a `list.Element`, a map slot and a struct holding ~6 strings/slices and 2 `time.Time` values. `len(body)` from `io.ReadAll` can be well below `cap(body)`. Go's GC can let the heap reach about 2× the live data. Task 2.4's ±25% check is good. It should compare against the heap after a GC and should copy the body into an exact-sized slice.

**Instead.**
- Add per-key in-process coalescing (`singleflight`) on misses, or at least measure the stampede: replica reads per second for the hottest 10 keys, with the cache on and off.
- Add rows for "transfer or failover while the cache is warm" and "hit and miss latency".
- Add an end-to-end staleness checker. Writers write increasing values per key and record each ack time. Readers check that no read started after an ack returns a smaller value. Run it during a planned transfer and a follower stop.
- Run a TTL sweep (e.g. 1 s, 5 s, 30 s). With exact invalidation, hit ratio under zipf should barely depend on the TTL. That would justify a much shorter TTL, and so a much tighter staleness bound, which makes the honest answer a measured one.

---

#### 2. Decisions where a rejected (or unconsidered) alternative is better

- **Write-through (ADR-0049, Alternatives).** The rejection gives two reasons, and both are weak. "The coordinator would cache the loser" doesn't hold, because a superseded write is marked by `X-KV-Superseded` and the coordinator would simply not fill from it. "It doesn't know the new epoch and LSN" doesn't matter, because a cache entry needs only the stamp and the body, and every write answer returns the stamp. The real problem is that concurrent acks can arrive in a different order from the commits, so write-through needs a stamp comparison on fill. Keeping invalidate-only is still the right call for a bonus, but the ADR should give the real reason. Workload A's "±5%" prediction is where write-through with a stamp check would show up.
- **Leases and markers vs. a version check (ADR-0050, Alternatives).** A guard keyed on stamps (W4: fill only if the answer's stamp is at least the last acked write's stamp) was not considered. It is simpler to reason about than the global sequence plus the floor, it needs no proof about eviction, and it also covers W4's premise. It is better as the primary guard. The sequence check could stay as a backstop.
- **Separate `Owner()` and `ReadTargets()` calls (design "Coordinator", task 3.1).** I found no unsafe interleaving here: a cutover between the two calls only makes a fill tagged with the old owner miss later. Still, one call that returns `(id, epoch, addrs)` under one read lock is simpler, avoids taking the lock twice per miss, and leaves nothing to argue about.
- **Not considered: a client opt-out** (`Cache-Control: no-cache`, or a `consistent=true` header), the counterpart of DAX's pass-through `ConsistentRead`. The MCP server's read-modify-write path (`read_item`, then `update_item`, ADR-0027) and the runbook's checks would want it. The cost is small.
- **Not considered (outside the bonus, but relevant to its "measured gain"):** the M5 profile shows the per-request log line and its shipping cost about as much as the coordinator's own work. Sampling successful log lines would probably buy more AWS throughput than the cache. The write-up should say so, because it is part of the honest answer to "when is a cache the wrong tool".
- **TTL default of 30 s.** It was chosen, not measured. Since invalidation is exact, the TTL only bounds what invalidation can't see. A shorter default (around 5 s) probably costs almost no hit ratio. See W5's sweep.

#### 3. What the brief's Bonus 3 asks for that is missing or thin

- **"Poor man's DAX".** The design never compares itself with DAX, which is the obvious frame:
  - DAX is a separate cluster, write-through, and eventually consistent, with strongly consistent reads passing through it.
  - This design is in-process and invalidate-only, and promises read-after-ack on a single coordinator. That is a *stronger* promise than DAX makes.
  - It gives up horizontal scaling of the coordinator (ADR-0049 Consequences records this) and costs a TTL of staleness on uncertain writes.

  One table would turn the name into an argument.
- **"Measured gain".** Only local measurement is planned, and AWS is optional. See W3: without AWS, the write-up has to give the expected AWS gain as an estimate and explain why it is smaller.
- **"Invalidation".** Correctness is tested in unit tests only. Nothing end to end measures staleness under concurrency and failures (W5).
- **"TTL".** No measurement justifies 30 s, and nothing shows how the TTL trades staleness against hit ratio.
- **"When the cache hurts".** Missing: the hot-key stampede, epoch-wide drops on transfer and failover, hit and miss latency as two populations, a curve of hit ratio against cache size (only two points are planned, 8 MB and 64 MB), and YCSB D ("read latest"), which hits an invalidate-only cache hardest.
- **Interaction with Bonus 1 and auth.** The spec should say that a hit still goes through authentication and the per-client rate limit, so cached reads can't get around Bonus 1's quotas.
- **Spec inconsistencies to fix:**
  - "Large item not cached → *both* answers carry `bypass`", but the first read can't know the size before it asks. Either it is a `miss` (with fill skipped as `too_large`), or the cache needs a per-key "too large" marker.
  - ADR-0050 Alternatives says "96 threads"; the design uses 64.
  - ADR-0049 decision 4 says the ring lookup on a hit is one "which the read does anyway". On a hit, the read doesn't do it otherwise; the lookup is cheap, but it isn't free.
  - Failure-test step 3 (design, "Failure test") must finish within one TTL of the warm-up, or the "cached keys answer 200" check fails for reasons unrelated to the design. Write the timing down.

#### 4. Interleavings that return a value older than an acknowledged write

I tried migrations (copy phase, cutover, unfreeze, abort before cutover, a removal migration with several targets, purge), planned transfers (the write is held and so counts as in flight), W = 2 failover, a 504 that commits late (under the same epoch, bounded by the TTL; under a new epoch, caught by the epoch check), superseded retries, the 409 retry, the `Owner()`/`ReadTargets()` gap, and an ack that reaches the client before the deferred `EndWrite` (harmless: a read in that gap sees `inFlight > 0` or a new `lastWrite`). With the design **as its documents state it**, I found no violation in any of these. I found two that the documents allow, depending on how they are implemented or on replica behaviour I couldn't see:

**I-1: a marker lost through a TTL or epoch removal (W2). The design text allows this; the fix is cheap.**
1. Key `k` is cached as `v0` under `(S, e)`. A planned transfer of S raises the epoch to e+1.
2. Read R1 `GET k`: `Get(k, S, e+1)` finds a mismatch. That is a miss, and the element is removed as an "epoch eviction" (no floor update; the ADR specifies the floor only for LRU eviction). R1 takes `start = 100`, asks two replicas, receives `v0`, and is then delayed before `Fill` (GC or scheduling; the `afterAsk` hook reproduces it).
3. Write W `PUT k = v1`: `BeginWrite` creates a new marker M with `inFlight = 1` and no owner or epoch. W commits, `EndWrite` sets `M.lastWrite = 101`, and the client receives **200**.
4. Read R2 `GET k`: `Get(k, S, e+1)` finds M with `owner = ""` and `epoch = 0`. That is a mismatch, so it is again an "epoch eviction", and M is removed. The same happens if M is treated as expired because `filledAt` is zero. Either way, `lastWrite = 101` is lost and the floor stays below 100.
5. R1 calls `Fill(k, start = 100, S, e+1, v0)`. There is no marker, so `lastWrite` is taken as the floor (< 100), and nothing is in flight. **`v0` is cached under `(S, e+1)`.**
6. Every `GET k` until the TTL ends is a hit returning `v0`, although `v1` was acknowledged in step 3.

R2 may itself fill `v1` in step 4. Then R1's later `Fill` overwrites it, unless `Fill` compares stamps.

Fix: the `drop()` invariant, plus a stamp comparison on `Fill` (W2).

**I-2: a quorum read that misses an acknowledged write, then cached (W4). This depends on the follower apply path, which I didn't read.**
1. S has leader L and followers F1 and F2. W `PUT k = v1` is appended on L. F1 pulls it, fsyncs it, and acks with its next pull. L commits, applies `v1` to its map, and answers **200**. `EndWrite` sets `lastWrite = 101`.
2. F1 has learned only that the record exists, not that it has committed. If followers apply a record only once they know it is committed, F1's map still holds `v0`. F2 lags.
3. Read R `GET k`: a miss, `start = 101`. The rotation picks {F1, F2}. Both answer `v0` with the old `(epoch, LSN)`, so `newest = v0`.
4. `Fill`: nothing is in flight and `lastWrite 101 ≤ 101`, so **`v0` is cached**, and every reader gets it until the TTL or the next write.

Without the cache, step 3 is already a stale read, a gap in ADR-0021's claim that predates this change. The cache stretches that one stale read into as much as 30 s of stale reads for every client. If followers do apply records as they append them, I-2 can't happen; the ADR should then say so, and that is the premise the proof needs.

**Not stale, but wrong (W1):** `HEAD k` (a miss, fills `found` with no body), then `GET k` gives a hit: **200 with an empty body**.

## Verdicts

> Proposed by Claude Code (the drafting session); **confirmed by the author on 2026-12-08**
> ("Accept as drafted"), together with ADR-0051.
> Decisions that change ADR-0049 or ADR-0050 go in ADR-0051, which supersedes them in part.
> Accepted ADRs are not edited. Spec, design and tasks are revised to match.

Before the verdicts, the premise the review could not check (W4, I-2) was checked in the
code. ADR-0023 point 2 says "the follower appends, fsyncs and **applies** the records …
then pulls again; that next pull's position is its ack". `internal/shard/replica.go`
matches it: followers apply on receipt, and only the leader applies on commit
(`advanceCommitLocked`). So the follower that acknowledged a write already serves it when
the leader answers 200. Any R = 2 of the three replicas includes the leader or that
follower, so the quorum read sees the write. **I-2 cannot happen here.** The converse holds
too: a follower can serve a record that is not yet committed, which is why uncertain writes
matter (ADR-0050, decision 3).

| # | Finding | Verdict | What changes |
| --- | --- | --- | --- |
| W1 | `HEAD` miss fills a positive entry without a body; a later `GET` hit returns 200 with an empty body | **Accept: real bug** | A `HEAD` fills only negative entries, and a positive `HEAD` answer is not filled. A `GET`-filled entry serves later `HEAD`s. New spec scenario "`HEAD` then `GET`". ADR-0051, decision 1 |
| W2 | The marker's lifecycle is unspecified: TTL and epoch removal lose `lastWrite` (I-1) | **Accept: real hole** | One `drop()` for every removal raises the floor. TTL or epoch expiry clears the value and keeps the marker. Markers without a value have no `(owner, epoch)` and never "mismatch". `Fill` never replaces a value whose stamp is newer. Tests (i) TTL between `EndWrite` and `Fill`, (ii) epoch change in the same window, (iii) two reads filling in reverse order, (iv) the I-1 sequence step by step. ADR-0051, decision 2 |
| W3 | The +20–40% prediction exceeds the profile's ceiling; local setup favours the cache; "99% CPU" misquotes M5 | **Accept** | Prediction replaced by the formula 1/(1 − 0.26·h) − 1: ≈ +31% for the process at h = 0.9, ≈ +13–15% for the AWS instance. Primary metric: coordinator CPU-seconds per 1,000 reads, then throughput. The proposal's "99%" is from M5 session 1's calibration (`docs/m5/benchmark.md`, which the reviewer did not read), but like the profile run's 92% it is the instance; the process used 52% of 2 CPUs, which the proposal now says. One local run with Alloy shipping the coordinator's logs inside the same 1-CPU cpuset. AWS: recommend one run of B with the cache on and off, in a lab shared with Bonus 1; the author decides. Without it, the write-up gives the AWS estimate and says the local figure overstates it. ADR-0051, decision 5 |
| W4 | The correctness rests on the replica premise; "uncertain" is a deny-list | **Premise: holds (see above); outcome classes: accept** | ADR-0051 states the premise with its source and adds a test: ack, then read from exactly {acking follower, lagging follower}. Outcomes become an allow-list: certain = 2xx, 400, 404, 412, and 503 decided before sending; everything else is uncertain. A marker also keeps the acknowledged write's stamp, and a fill whose answer is older is skipped (`older_than_write`). This is in addition to the sequence check, which stays primary because a not-found answer carries no stamp. ADR-0051, decisions 2–3 |
| W5 | "When it hurts" misses this design's own cases; no staleness measurement; memory under-counted | **Accept** | Miss coalescing (one replica read per key at a time). A write's `EndWrite` ends the flight, so a reader that starts after an ack never joins a read that started before it. New rows: hot-key stampede (replica reads/s for the top 10 keys), transfer or failover while warm, hit and miss latency apart, YCSB D, hit ratio against cache size (4, 8, 16, 64 MB), TTL sweep (1, 5, 30 s). An end-to-end staleness checker during a planned transfer and a follower stop. Bodies copied to exact-size slices; overhead checked against the heap after a GC. ADR-0051, decision 4; design and tasks |
| §2 | Write-through rejected for the wrong reasons | **Accept the correction; keep invalidate-only** | ADR-0051 gives the real reason: acks can arrive out of commit order, so write-through needs a stamp comparison. It is not worth it for a bonus that measures reads. |
| §2 | Stamp check as the primary guard | **Partly**: added beside the sequence guard, not instead of it | Not-found answers and never-written keys have no stamp, so the sequence guard and floor stay (W4 row) |
| §2 | One call for owner, epoch and read targets | **Accept** | `Membership.ReadPlan(routingKey) (id, epoch, addrs)` under one read lock |
| §2 | Client opt-out like DAX's `ConsistentRead` | **Accept** | A request with `Cache-Control: no-cache` bypasses the cache, neither served nor filled. ADR-0051, decision 1 |
| §2 | Sampling log lines would buy more than the cache in AWS | **Accept for the write-up**, not built | Stated in `docs/bonus3/benchmark.md` as part of "when a cache is the wrong tool" |
| §2 | TTL 30 s chosen, not measured | **Accept** | The TTL sweep decides the default. Kept at 30 s until then; a change after measurement is a new ADR |
| §3 | No comparison with DAX | **Accept** | A table in the write-up: DAX's placement, write path, consistency and scaling against this design |
| §3 | Cache hits vs auth and Bonus 1 quotas | **Accept** | The cache sits inside the item handler, after `observe`'s authentication and scope checks (and Bonus 1's quota, when merged). Spec scenario: a hit without a key is still 401 |
| §3 | Spec inconsistencies | **Accept** | A too-large item is `miss` (fill skipped as `too_large`), never `bypass`. `bypass` = cache off, uncertain window, or `no-cache`. ADR-0050's "96 threads" is noted as the M5 benchmark's thread count, not this design's (64). On a hit the ring lookup is extra work (cheap, measured). The failure test's step 3 runs within one TTL of the warm-up, written into the design |
| I-1 | Stale fill after a TTL or epoch removal of a marker | **Accept** | Fixed by W2's `drop()` invariant and the stamp check. A regression test reproduces I-1 with the `afterAsk` hook |
| I-2 | Quorum read missing an acknowledged write | **Rejected: cannot happen here** | Followers apply on receipt (ADR-0023, point 2). Premise written into ADR-0051 and tested |
