# Bonus 1 AI design review

> The critique must come from a **fresh AI session with no project context**, not from
> the session that drafted the design (course rule; CLAUDE.md rule 5). This file holds the
> prompt, the transcript and the verdicts.

**How it was run:**
- Claude Code (Opus 5.5), in the session that drafted Bonus 1, proposed a separate session
  with no access to the drafting conversation, in read-only (plan) mode. The author asked
  for it on 2026-12-09 ("Так, запускай обидві", relayed from her Bonus 3 session) and
  started it from the proposal card.
- It received only the prompt below (with a short background paragraph saying it works
  read-only and that its final message is the deliverable) and read the files on branch
  `claude/bonus1-throttling-9b1cf5` (ADRs 0045–0047 Accepted by the author on 2026-12-08,
  before this review, committed in `bb52d3d`).
- Its final message (2026-12-09) is saved below verbatim, taken from the session's exported
  transcript, with its headings moved two levels down.

## Prompt

```text
You are a senior distributed-systems engineer reviewing a student's design. Be critical: your job is to find weaknesses, not to praise.

Context: a course project to build a small DynamoDB-like key-value store. It has 2 to 3 shards, each a replica set of 3 with a single leader. One coordinator authenticates every public request with an API key and routes it. Prometheus and Grafana provide monitoring, with SLO burn-rate alerts. An autoscaler adds replica sets based on per-shard rate and p99. The project runs in a restricted AWS Academy sandbox with about $13 of credit left. This change is the optional Bonus 1: "API throttling — per-client quotas enforced on server and client; compare leaky bucket, token bucket, fixed window, sliding window. Extra credit: per-client quotas and a client that stays within its quota when horizontally scaled." The design uses a token bucket per API key name, enforced in the coordinator. It returns 429 with `Retry-After`. The coordinator counts client instances through a `KV-Client-Instance` header and advertises them back, so each instance can pace itself at 0.9 × limit / instances.

Read only these files in the repository at its current working tree (branch `claude/bonus1-throttling-9b1cf5`, commit `bb52d3d`). The spec is committed and no code for it exists yet:
- the "Bonus tasks" section of `docs/course/capstone-brief.md`
- `openspec/changes/bonus-throttling/proposal.md`, `design.md`, `tasks.md`, `specs/api-throttling/spec.md`, `specs/client-rate-limiting/spec.md`
- `docs/adr/0045-throttling-algorithm.md`, `docs/adr/0046-per-key-quotas-on-the-coordinator.md`, `docs/adr/0047-clients-sharing-a-quota.md`
- for background on what exists:
  - `internal/auth/auth.go` (keys file, `Keyring`, `Watch`)
  - `internal/coordinator/observe.go` (`observe`, `authorize`, metrics)
  - the route table in `internal/coordinator/coordinator.go`
  - `bench/capstonekv/db.go`
  - `cmd/kvmcp/tools.go`
  - `monitoring/rules.yml`
  - `docs/adr/0025-*.md`, `docs/adr/0027-*.md`, `docs/adr/0030-*.md`, `docs/adr/0032-*.md`
  - the "Calibration" and "Where the coordinator's time goes" sections of `docs/m5/benchmark.md`

Give:
1. The 5 most serious weaknesses, ranked. For each, say what is wrong, why it matters and what you would do instead. Consider:
   - the correctness of the bucket and the limiter under concurrency and keys-file reloads;
   - whether the instance-count scheme really keeps a horizontally scaled client within its quota (joins, leaves, idle or bursty instances, the 10 s window, the 256-ID cap, spoofed or missing IDs, sums of per-instance bursts);
   - whether leaving 429s out of the availability SLI is sound;
   - the cost on the coordinator, which is the first thing to saturate;
   - whether the planned measurements can show what they claim.
2. Any decision where a rejected alternative is actually better.
3. Anything missing that the brief's Bonus 1 should cover.
4. Any concrete sequence of requests, instance joins or leaves, or keys-file reloads that would let one key's accepted rate go clearly above its quota, or make a well-behaved `auto` client get more than 1% 429s, despite the design's claims. Give it step by step, or say you found none after trying.

Be specific and cite the document and section.

Your final message must be the full review as Markdown:
- Start it with the heading "Independent AI design review — Bonus 1 (bonus-throttling)".
- Follow it with a line stating that you are a fresh session with no prior project context, the model you are, the date, and exactly which files you read.
- That final message is the deliverable. The author will paste it verbatim into `docs/bonus1/ai-review.md`, so do not write it to a file yourself.
```

## Transcript

### Independent AI design review — Bonus 1 (bonus-throttling)

*I am a fresh Claude Code session with no prior project context. Model: Claude Opus 5.5 (`claude-opus-5-5`). Date: 2026-12-09. Repository: branch `claude/bonus1-throttling-9b1cf5`, commit `bb52d3d`, read only. Files read: `docs/course/capstone-brief.md` (the "Bonus tasks" section); `openspec/changes/bonus-throttling/proposal.md`, `design.md`, `tasks.md`, `specs/api-throttling/spec.md`, `specs/client-rate-limiting/spec.md`; `docs/adr/0045-throttling-algorithm.md`, `0046-per-key-quotas-on-the-coordinator.md`, `0047-clients-sharing-a-quota.md`; `internal/auth/auth.go`; `internal/coordinator/observe.go`; the route table in `internal/coordinator/coordinator.go` (lines 60–118); `bench/capstonekv/db.go`; `cmd/kvmcp/tools.go`; `monitoring/rules.yml`; `docs/adr/0025-metrics-and-slis.md` and `0030-availability-slo-after-drills.md` in full; a keyword search of `0027-mcp-boundaries-and-auth.md` and of `0032-scaling-metric-and-thresholds.md` (plus its lines 85–100); `docs/m5/benchmark.md` lines 1–74 (the "Calibration" and "Where the coordinator's time goes" sections, and the comparison runs between them). I ran no code and made no network calls.*

#### Summary verdict

The server half is sound in outline. A token bucket per key, enforced after authentication, with an exact `retryAfterMs` and an aggregated log line for refusals, is a reasonable choice, and leaving 429s out of the SLI is defensible. Two parts are weak:

- **The extra-credit client.** As specified, the `auto` client cannot reliably meet its own "< 1% 429s" pass criterion. Unpaced first requests, a retry wait that is identical for every refused request, and a client burst that ignores the server's burst together cause a retry herd. Whether L3 passes depends on a thread count the design never fixes.
- **The protection claim.** The quota protects the shards, not the coordinator. The coordinator saturates first, and the design measures the limiter's cost at a load where nothing could show it.

---

#### 1. The five most serious weaknesses (ranked)

##### W1. The `auto` client causes a herd of 429s at start-up, at every join, and whenever its burst exceeds the server's

**What is wrong.** Four specified behaviours combine badly:

1. **No pacing before the first answer.** `client-rate-limiting/spec.md`, "Auto pacing…", says a process "SHALL NOT pace before its first answer". go-ycsb starts all of its threads together (`docs/m5/benchmark.md`, Calibration, "The knee moves": "all threads start together"). So a new process sends T requests at once before it knows anything.
2. **The same wait for every refused request.** The wait is `(1 − tokens)/r` (ADR-0045 Decision; `api-throttling/spec.md`, "The 429 answer"). That is the time until **one** token returns. Every request refused in the same millisecond gets the same `retryAfterMs` (≈ 3 ms at 400/s).
3. **Too little jitter.** It is "up to 10% of that wait" (ADR-0047 point 1), which is about 0.3 ms. That doesn't spread the retries: they all come back inside a window in which about 0.1 token refills.
4. **The client burst ignores the server's burst.** It is "a tenth of that rate" (spec, ADR-0047 point 3), although the server sends `KV-Quota-Burst` on every answer. The design also doesn't say whether a retry takes a token from the client's own bucket (`design.md`, "`kvbench`": "sleeps the advertised wait … and repeats").

**Why it matters.** This is the extra-credit claim, and the design states it as a hard pass criterion: "429s < 1%" in L3 and L4, and in the spec's requirement "A horizontally scaled client stays within its quota". The 0.9 headroom is a margin on the *rate*. It does nothing against a synchronized *burst*. See section 4, sequences S1 and S2.

**What to do instead.**
- **Learn before sending.** In `auto`, send a single request until the first answer arrives, or start at `min(KV-Quota-Burst, 1)/thread`. Don't release all T threads unpaced.
- **Fix the client's burst.** Use `burst_client = max(1, min(rate_client/10, 0.9 × KV-Quota-Burst / instances))`.
- **Send retries through the client's own bucket,** so a refused request waits its turn with the paced traffic instead of jumping the queue.
- **Spread the retries.** Use full jitter over a window that scales with contention, e.g. `wait + U(0, instances/limit × k)`, or exponential backoff with full jitter on repeated 429s.
- **Optionally, have the server hand out distinct slots** (see 2a). Refused request *n* in a burst should be told to wait about `n/r`, not `1/r`.

##### W2. The quota protects the shards, not the coordinator, which is the first thing to saturate

**What is wrong.**
- **403s are free and logged one by one.** "401 and 403 cost no token" (ADR-0046 decision 2; spec, "Token bucket at the coordinator"). The quota is checked *after* the scope, so a limited key can send an unlimited stream of out-of-scope requests. With `tenant-a` (read and write), `DELETE` on any item and `GET /v1/admin/cluster` both return 403 (`scopeOf` in `observe.go`). Each one costs a SHA-256, an HTTP round trip, a metric and a full JSON log line. Only 429s get the aggregated log line (ADR-0046 decision 7). `benchmark.md`, "Where the coordinator's time goes", measured the per-request log line at about **half a core** outside the process (Alloy plus dockerd).
- **A 429 isn't free either.** It skips the replica calls (26% of the profile) and the log line (6% plus Alloy). It still pays for the HTTP server (35%), syscalls, header parsing, the SHA-256, three extra headers, a JSON body and two metric updates. At a guess, which nobody has measured, a 429 costs 30–50% of a routed read. If so, somewhere between a few thousand and about 10,000 429s/s would saturate a coordinator that tops out at about 3,300 reads/s. The design never measures how many 429s per second the coordinator can answer.
- **An immediate 429 speeds up closed-loop flooders.** `local-load.sh` and go-ycsb with `off` send their next request as soon as the last one answers. A 429 that comes back in microseconds lets every thread spin as fast as the coordinator can answer, so the throttled client's request rate *rises* when it is throttled.

**Why it matters.** ADR-0045's Context and the proposal's Why justify the bonus with "one client can take all of the coordinator". As designed, one client still can, provided it ignores its 429s or sends out-of-scope requests. The noisy-neighbour demo (L2) can't reveal this, because its load generator is weak (W5).

**What to do instead.**
- **Charge 403s to the key's bucket.** The order becomes authenticate → quota → scope: the key is known, so the refusal is attributable to it. Aggregate 401 and 403 log lines the same way as 429s.
- **Hold the 429s of a key that is far over its quota.** For a key above, say, 2× its quota, don't send the 429 until `min(wait, 250 ms)`. In Go a sleeping goroutine costs memory, not CPU. This turns a T-thread closed-loop flooder into at most T/0.25 s requests per second.
- **Measure the cost of a refusal:** the 429s/s at which `tenant-b`'s p99 moves, and the coordinator CPU per 1,000 429s/s.

##### W3. The limiter's state model has holes: quota per key rather than per name, the idle drop, `last` going backwards, and a stale instance count

- **(a) The quota is per key, the bucket per name.** The quota is a field of each key entry (ADR-0046 decision 1), but the bucket and the rule "Keys with the same name SHALL share one quota" (spec, "Quotas change without a restart…") belong to the name. Nothing in the validation (design, "Validation of the keys file"; task 3.1) makes same-name keys carry the *same* quota, or any quota at all. `Allow(key auth.Key, …)` "for a key without a quota … returns ok and no quota". So one same-name key without a quota is unlimited. Two keys with different quotas make the bucket's rate flip with whichever key sent the last request. See sequence S3. **Fix:** refuse a keys file in which same-name keys disagree on `quota`, or move quotas into a map by name (see 2c).
- **(b) The idle drop refills early.** "A bucket idle for 10 minutes … is dropped; it comes back full" (ADR-0046 decision 1, with a 1-minute sweep in the design). For any quota with `burst > rate × ~660 s`, which the validation allows (rate > 0, burst up to 100,000), dropping the bucket hands back tokens faster than the quota does. See sequence S4. **Fix:** drop an entry only when it would be full anyway (`tokens + rate × idle ≥ burst`).
- **(c) `last` can go backwards.** `Take(now)` uses a time passed in (`now`). The natural `now` is `observe`'s `start`, taken before the SHA-256 and before the per-entry mutex is acquired, so concurrent requests can reach the lock out of time order. The spec defends only half of the inversion ("elapsed below zero counts as zero"). If the code then sets `last = now`, `last` moves backwards and the next refill counts the same interval twice. Under coordinator saturation, with inversions of milliseconds, that is `rate × gap` free tokens per inversion. **Fix:** specify `last = max(last, now)`, or read the clock inside the lock. Add a unit test with a non-monotonic sequence of `now` values and a `-race` test asserting `accepted ≤ burst + rate × T`.
- **(d) The instance count can be stale for over a minute.** Instance IDs "older than 10 s" are dropped by the sweep "every minute" (design, "`internal/quota`"). If the count is the size of the table, it stays stale for up to 70 s, which breaks the spec ("within 10 seconds … `KV-Quota-Instances: 3`") and L4 ("the drop within 10 s"). If instead it scans up to 256 entries on every request under the key's mutex, that work sits on the hot path. **Fix:** count lazily, recomputing at most once a second and caching the result.

##### W4. The SLI change is half right, and `ClientThrottled` contradicts its own spec

- **401 and 403 floods still dilute the SLI.** Leaving 429s out of the SLI (ADR-0046 decision 6) is the standard treatment of client-caused refusals, and the dilution argument is correct. But it is inconsistent: ADR-0046's own example works just as well with 4,500/s of 401s or 403s, and per W2 a limited key can produce 403s without spending a token. **Fix:** leave out every refusal made before routing (`code=~"401|403|429"`). In other words, the denominator is "requests the store accepted to serve".
- **429s the server causes become invisible.** A stale instance count, the W1 herd, a quota reload mistake, or a quota set too low for `mcp` all turn into 429s that no SLI sees and only an `info` alert might mention. **Fix:** keep the exclusion, but add an indicator for throttling quality. For example, label 429s by whether the request carried `KV-Client-Instance`, meaning the client claims to pace itself, and alert when more than 1% of those requests get 429.
- **`ClientThrottled` fires in the spec's own "short burst" scenario.** The spec (`api-throttling/spec.md`, "ClientThrottled alert", scenario "A short burst") says it must not fire. The rule is "share > 10% over 5 m, `for: 5m`". Take `tenant-a` (100/s) sending 500/s for 30 s and then 90/s:
  - The 30 s burst gives about 11,950 refusals.
  - At t = 300 s the 5-minute share is 11,950 / (15,000 + 24,300) ≈ 30%.
  - It stays above 10% until about 22 s of the burst have left the window, around t ≈ 322 s.
  - So it is above 10% for about 5 m 20 s, longer than the `for`, and the alert **fires**.

  The promtool test in task 5.1 will pass only with whatever numbers make it pass. **Fix:** two windows, as the burn-rate alerts already have (share over 5 m > 10% **and** over 1 m > 10%), or a `for` longer than the window.

##### W5. The planned measurements can't show what they claim

- **A2 can't show anything.** The limiter's cost is measured with workload A at 1,500 ops/s (design table A2; task 8.3). At that load the *shards* are saturated: write p99 ranged from 102 to 415 ms between runs, with coordinator CPU at 59% (`benchmark.md`, Calibration). A mutex and a map lookup per request are far inside that noise, so the criterion "within run-to-run noise" will hold whatever the code costs. **Do instead:**
  - a Go micro-benchmark of `Allow` under `b.RunParallel` on one hot key (ns/op, allocations);
  - workload B near coordinator saturation, comparing the *maximum* throughput with and without the limiter;
  - the share of `quota.*` frames in pprof;
  - the cost of a refusal (W2).
- **L2's load generator is too weak.** The noisy neighbour is `local-load.sh` (curl loops) on a laptop. Unless the run *without* a quota is shown to hurt `tenant-b`, "p99 within 20%" proves nothing. The design itself demands "visibly worse in the run without the quota", but the generator probably can't produce it. **Do instead:** use a Go flooder (go-ycsb `off` at a high target with many threads) and calibrate it first.
- **L3's outcome depends on a parameter it leaves out.** L3 doesn't specify the thread count. With 16 threads per process (4 × 16 = 64, below the burst of 100) it passes. With 96 (M5's calibration) or go-ycsb's default of 200, it fails (S1). **Do instead:** fix and report the thread count.
- **The accepted downside is never measured.** Equal shares with uneven demand are ADR-0047's main accepted downside, but no run has uneven demand, and no run reports utilization (accepted rate over quota). "< 1% 429s" alone is easy to meet by being slow. **Add L3b:** one process at target 400 and three at target 20, comparing `auto` with `off`. Expect about 150/s accepted out of a 400/s quota under `auto`.
- **L4 can't meet its own criterion.** "Accepted ≈ 360/s throughout" contradicts ADR-0047's "share unused for up to 10 s", which W3(d) stretches to up to 70 s.
- **L2 may end before its alert can fire.** L2 runs for 5 minutes, but `ClientThrottled` needs 5 minutes of `for`, so whether it fires is a coin toss.
- **The static modes have no burst.** No burst is specified for static `<n>`. Static `100` × 4 = 400 leaves zero headroom against a 400/s refill, so its "< 1%" criterion depends on that unspecified burst.

---

#### 2. Decisions where a rejected alternative is better

- **(a) A short bounded delay on the server (ADR-0045 rejected "leaky bucket as a queue").** It was rejected for holding a goroutine and a connection per waiting request. A *bounded* delay doesn't have that problem: reserve a slot, wait if it is at most D (say 20–50 ms), otherwise answer 429. This is the GCRA-with-delay approach of nginx's `limit_req … delay`. The number of waiting requests is bounded by about `r × D` (8 at 400/s with 20 ms), so it is cheap. It removes the start-up and join herds of W1 entirely: refused requests become queued requests. Combined with the tarpit in W2, it is better than refusing at once on both fronts.
- **(b) `golang.org/x/time/rate`, at least on the client (ADR-0045, "Implementation").** Its `Wait(ctx)`, `SetLimit`, `SetBurst` and `Reserve` are what `kvbench` needs, and they have been tested for years. The stdlib argument (ADR-0009) is about the main module, while `bench/capstonekv` already pulls in go-ycsb's dependency tree. Keep your own bucket on the server for the line-by-line explanation if you like.
- **(c) Quotas keyed by name (ADR-0046 option B, a file of its own).** It was rejected as "two files to keep in step". Its real advantage is that a quota keyed by **name** cannot disagree with itself (W3a). The same thing fits in one file as a top-level `{"quotas": {"tenant-a": {…}}}` map.
- **(d) AIMD as a complement to D (ADR-0047 option B).** It was rejected as "429s by design". Used *on top of* D, AIMD only reacts when D is wrong, as with a stale count, the herd, a sharer without the header, or several coordinators. It costs nothing in steady state and makes the client robust where D's assumptions fail.
- **(e) The sliding-window counter (ADR-0045's runner-up).** Building it for a daily usage quota beside the token bucket would put a second named algorithm in code and cover the brief's "usage quota" (section 3) for about 40 lines.

#### 3. Gaps against the brief's Bonus 1

- **The algorithm comparison exists only on paper.** The brief names four algorithms. ADR-0045 compares them in a table, but no measurement backs it. A fake-clock simulation of all four on the same traces costs nothing: steady excess, a burst at a window edge, idle-then-burst, and synchronized retries. Report accepted counts, the most accepted in any 1 s, and how refusals cluster. That would turn the ADR's table into evidence.
- **There is no "usage quota" in the volume sense.** The brief's first words are "Setting usage quota per client". The proposal's non-goals drop daily and monthly quotas, so only rate limits are built. Expect this question at the defense; 2(e) closes the gap cheaply.
- **One token per request undermines the noisy-neighbour claim.** ADR-0046 says "`tenant-a` + `tenant-b` = 500 requests/s is below the ≈ 900–1,500 ops/s" that M5 measured. That compares requests of any mix with workload A, which is 50% reads. 500 *writes*/s within quota is above the ≈ 450 writes/s of workload A at 900 ops/s, where calibration already showed shard-2's write p99 at 443 ms. So two tenants staying within their quotas can breach the write SLO and trigger a scale-out. State this, or weight writes more heavily.
- **Client-side limiting in only one client.** It exists only in `kvbench`. The "stays within quota" guarantee also assumes every sharer of a key runs `auto` (sequence S5).
- **To check: the scale-in rate guard.** ADR-0032 compares the "total request rate" with the rate at the last scale-out. If that sum isn't restricted to `shard!=""`, a flood of 429s keeps an extra replica set running, which costs credit. I didn't read `kvscale`.
- **Concurrency tests are missing from L1.** They don't test the bucket under parallel `Allow` (W3c) or the retry herd (W1).

#### 4. Concrete sequences that break the claims

**S1: a well-behaved `auto` fleet above 1% 429s (L3 as specified, more than 25 threads per process).**
1. `tenant-b` has rate 400 and burst 100, its bucket full. Four `kvbench` processes start with `kv.ratelimit=auto`, `target=200` and T threads each (96 as in the M5 calibration).
2. At t ≈ 0 each process has no answer yet, so it doesn't pace. go-ycsb releases all its threads together, and 4T = 384 requests arrive within a few milliseconds.
3. The first 100 are accepted. The other 284 get 429 with `retryAfterMs` ≈ 3, the same for all.
4. The first answers arrive. Each process now paces at 90/s with a client burst of 9, so 36 more requests hit an empty bucket and are also refused.
5. At t ≈ 3.0–3.3 ms the 284 retries arrive. About 1 token has refilled, and the paced traffic is competing for it, so about 283 are refused again.
6. Steps 3 to 5 repeat for retries 2 and 3. After the fourth 429, about 280 operations are reported failed.
7. Afterwards the paced 360/s run against a 400/s refill, so the bucket rebuilds at only 40/s, about 2.5 s from empty to full. During that time jittery arrivals hit a bucket that is nearly empty and are refused now and then.

Result: at least 4 × 284 ≈ 1,136 429s out of about 64,800 requests in 3 minutes, **≈ 1.7%**. With go-ycsb's default T = 200 it is about 2,800, **≈ 4%**. In L4, every join of two processes repeats steps 2 to 6 with 2T − 100 refused requests.

**S2: a single `auto` instance above 1% because its burst ignores the server's (any key with burst < 0.09 × rate).**
1. A key has rate 1,000 and burst 10, which the validation accepts. One `auto` process gets `KV-Quota-Limit: 1000` and `Instances: 1`, so it paces at 900/s with a client burst of **90**.
2. Its workload is bursty: 50 operations every 100 ms, an average of 500/s, half the quota.
3. In each cycle the client's bucket is full, so all 50 go out at once. The server holds at most 10 tokens, so 40 are refused with an identical wait of about 1 ms.
4. The 40 retries arrive together against about 1 new token. Most are refused three more times and then fail.

Result: most requests are refused while demand is 50% of the quota.

**S3: one key name accepted far above its quota (same-name keys).**
1. The keys file holds `{"name": "tenant-a", "sha256": "<old>", "scopes": ["read","write"]}`, written before quotas existed, and `{"name": "tenant-a", "sha256": "<new>", …, "quota": {"rate": 100, "burst": 50}}`. The validation in task 3.1 accepts it.
2. The client keeps using the old key. `Allow` sees no quota and returns ok, so `tenant-a` is unlimited.
3. Variant: both keys have quotas, 100 and 1,000. A client using the second key gets 1,000/s. A client alternating between the keys makes `Set` flip the bucket's rate on every request. Either way the spec scenario "together within `tenant-a`'s one quota" has no defined quota to hold.

**S4: the idle drop refills a low-rate quota early (any quota with burst > rate × 660 s).**
1. A key has rate 0.01/s and burst 30 (a "30 now, then slowly" quota). At t = 0 the client sends 30, all accepted, and the bucket is empty.
2. The client stays idle. The minute sweep drops the entry once it has been idle 10 minutes, at t ≈ 600–660 s.
3. At t ≈ 660 s the client sends 30 again. The new bucket "comes back full", so all 30 are accepted, although the quota had refilled only 6.6 tokens.
4. Repeating this gives about 30 per 660 s ≈ 0.045/s, **4.5×** the quota, and the factor grows without limit as the rate falls.

The demo keys (400/100, 100/50) aren't affected, but the validation allows such quotas.

**S5: `auto` clients refused because of a sharer without the header (same key).**
1. Three `auto` processes share `tenant-b` with one script that sends no `KV-Client-Instance` header and runs 300/s. The script counts as instance `-`, so the coordinator reports 4 instances.
2. The `auto` processes pace at 0.9 × 400 / 4 = 90/s each, 270/s together. With the script, demand is 570/s against a 400/s quota.
3. About 170 requests/s are refused, spread over all senders, so the well-behaved processes see about 30% 429s.

ADR-0047 accepts that "only its own key" is affected. But the spec's claim "without any of them being told how many there are" holds only if every sharer runs `auto`; say so.

**No breach found** from keys-file reloads alone (changing rate or burst: tokens are capped and the burst bounds any retroactive refill), from instances leaving (only quota goes unused), from spoofed IDs (they only lower the shares of the same key), from the 256-ID cap (257/256 × 0.9 < 1), or from a coordinator restart (full buckets: one burst, as ADR-0046 accepts). **Conditional:** if `Take` sets `last = now` without `max` and is given a time taken before the lock (W3c), concurrent requests over-admit by about `rate × inversion gap` per inversion. That is unbounded under saturation, but it depends on the implementation, so it belongs in the spec as a rule rather than here as a proven breach.

## Verdicts

> Proposed by Claude Code (the drafting session); **confirmed by the author on 2026-12-09**
> ("Confirm, draft it"). ADRs 0045–0047 were accepted before this review, so what changes
> them goes in ADR-0052, which supersedes them (and ADR-0032's scale-in guard) in part. Accepted ADRs are not edited. Spec,
> design and tasks are revised to match.

Before the verdicts, the one point the review could not check (§3, "the scale-in rate
guard") was checked in the code. `internal/scale/executor.go` line 74 has
`rateQuery = sum(rate(kv_requests_total[10m]))`, with no `shard!=""`. So 429s (and 401s
and 403s) count as load in the scale-in guard: a flood of refusals can keep an extra
replica set running. **The point holds.**

| # | Finding | Verdict | What changes |
| --- | --- | --- | --- |
| W1, S1, S2 | The `auto` client causes a herd of 429s: unpaced start, identical waits, 10% jitter, client burst blind to the server's | **Accept** | Server: a bounded delay (§2a). Client in `auto`: one request first, the other threads wait for its answer. Client burst `max(1, min(rate/10, 0.9 × KV-Quota-Burst / instances))`, also used by static `<n>`. Retries go through the client's own bucket. Retry wait: the advertised wait plus full jitter up to `max(wait, 10 × instances / limit)`, doubled on each repeated 429. ADR-0052 |
| W2 | 403s cost no token; a 429's own cost is unmeasured; an instant 429 speeds up closed-loop flooders | **Partly** | Order becomes authenticate → quota → scope, so a limited key's 403s take a token (401s have no key and stay outside, as the proposal's non-goal on unauthenticated limits says). The cost of a refusal is measured (W5). No tarpit: §2a's bounded delay covers requests near the quota, and the measurement decides whether far-over keys need more |
| W3a, S3 | Quota per key, bucket per name: same-name keys can disagree or one can have none | **Accept** | A keys file in which keys with the same name carry different `quota` values (or one has none) is invalid. The file keeps its shape (§2c's map is not taken). ADR-0052 |
| W3b, S4 | Dropping an idle bucket refills a low-rate quota early | **Accept** | An entry is dropped only when it would be full anyway (`tokens + rate × idle ≥ burst`) |
| W3c | `last` can go backwards when `now` is taken before the lock | **Accept** | The clock is read under the entry's mutex, and `last = max(last, now)`. Tests with non-monotonic times, and a `-race` test asserting `accepted ≤ burst + rate × T` |
| W3d | The instance count can be stale for up to 70 s | **Accept** | Recomputed lazily, at most once a second, dropping IDs silent for 10 s; the minute sweep only frees memory |
| W4a | 401 and 403 floods still dilute the SLI | **Accept** | The SLI and the budget guard leave out every refusal made before routing: `code!~"401|403|429"`. ADR-0052 |
| W4b | 429s the server causes become invisible | **Partly** | A counter of refusals of requests that carry `KV-Client-Instance` (clients that pace themselves), shown on the dashboard as a share per key. No new alert: `ClientThrottled` stays the alert |
| W4c | `ClientThrottled` fires in the spec's own "short burst" scenario (≈ 5 m 20 s above 10%) | **Accept: real bug** | Two windows: share over 5 m > 10% **and** over 1 m > 10%, `for: 5m`. The promtool case uses the review's numbers (500/s for 30 s, then 90/s) |
| W5 | The measurements can't show what they claim | **Accept** | A2 replaced: a Go micro-benchmark of `Allow` under `b.RunParallel` on one hot key; workload B near coordinator saturation, maximum throughput with and without the limiter; the share of `quota.*` in pprof; coordinator CPU per 1,000 429s/s. L2: a calibrated Go flooder (`kvbench`, `off`, many threads) instead of `local-load.sh`, run 10 minutes; the no-quota run must be shown to hurt `tenant-b`. L3: 16 threads per process, stated, plus one run at 96 to show the herd fix. New L3b: one process at target 400 and three at 20, `auto` against `off`, with utilisation (accepted / quota). L4: "≈ 360/s except within 10 s of a change" |
| §2a | A bounded delay on the server is better than an instant 429 | **Accept** | A request that would get a token within D = 25 ms waits for it (GCRA reservation, at most `rate × D` waiting per key); anything later is 429 as before. Supersedes ADR-0045's rejection of the queue in part. ADR-0052 |
| §2b | `golang.org/x/time/rate` on the client | **Accept** | `bench/capstonekv` is its own module and already pulls in go-ycsb's dependencies; it uses `rate.Limiter` (`Wait`, `SetLimit`, `SetBurst`). The coordinator keeps its own bucket. ADR-0052 |
| §2c | Quotas in a map by name | **Rejected** | W3a's validation removes the disagreement without a second shape for the file |
| §2d | AIMD on top of the advertised share | **Rejected** | It would react to the herd that W1's fixes remove; S5 is written as an assumption instead (§3 row) |
| §2e, §3 (usage quota) | A daily usage quota with the sliding-window counter | **Partly** | No daily quota is built; the per-second quota is the usage quota, and the write-up says why. Instead, §3's simulation puts all four algorithms in code |
| §3 (comparison) | The comparison exists only on paper | **Accept** | A fake-clock simulation of leaky bucket (queue and meter), token bucket, fixed window, sliding log and sliding counter on the same traces (steady excess, a burst at a window edge, idle then burst, synchronised retries): accepted, most accepted in any 1 s, refusal clustering. In `internal/quota`'s tests, results in `docs/bonus1/throttling.md` |
| §3 (writes) | One token per request: two tenants within quota can still breach the write SLO | **Accept, as a statement** | Written in ADR-0052 and the write-up; one token per request stays (cost units are a non-goal) |
| §3 (one client), S5 | The guarantee assumes every sharer of a key runs `auto` | **Accept, as a statement** | The spec's requirement says it holds when every process sharing the key runs `auto` |
| §3 (scale-in) | The scale-in rate guard counts refusals | **Accept: real bug** (checked above) | `rateQuery` gets `{shard!=""}`. ADR-0052, superseding ADR-0032 in part |
| §3 (tests) | No concurrency tests | **Accept** | W3c's tests and a herd test of the `kvbench` client against an `httptest` server |
