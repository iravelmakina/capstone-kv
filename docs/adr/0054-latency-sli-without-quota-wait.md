# ADR-0054: The latency SLI leaves out the wait for a quota token

- Status: **Accepted** — 2026-12-09 by Iryna Velmakina (author) in chat ("Приймаю,
  коміть"). Drafted with Claude Code from Bonus 1's AWS session, after the author asked to
  fix the open point it found («давай»).
- Date: 2026-12-09
- Supersedes in part ADR-0052, decision 1: "a waiting request … counts in its latency".
  The wait still happens and is still seen; it moves out of `kv_request_duration_seconds`
  into a metric of its own. ADR-0052's other decisions stay.
- Related: ADR-0025 and ADR-0030 (the latency SLI and its SLO), ADR-0032, ADR-0037 and
  ADR-0039 (autoscaling and `CoordinatorBound` read the same histogram), ADR-0046
  (the availability SLI already leaves out 429).

## Context

ADR-0052 lets the coordinator wait up to 25 ms for a key's next token instead of answering
429. `observe` times a request from its start, so that wait lands in
`kv_request_duration_seconds{op,shard}`. That one histogram feeds:

- the latency SLI and its alerts: `kv:request_duration_seconds:p99_5m`, `ReadLatencyHigh`
  (15 ms), `WriteLatencyHigh` (60 ms);
- autoscaling: `kv:request_duration_seconds:p99_2m` in `ScaleOutDue`, and the 5-minute p99
  in `ScaleInLatencyOk` (read under 12 ms, write under 50 ms);
- `CoordinatorBound` for reads: the coordinator's read p99 over 12 ms **while every replica
  answers within 8 ms**.

What happened (Bonus 1, AWS L2, `docs/bonus1/throttling.md`): while tenant-a ran at its
quota, `ReadLatencyHigh` fired at 19:26 and stayed on. The likely cause is tenant-a's
requests that waited for a token, then went through. Locally, tenant-b's own reads had a
median of 0.29 ms at the coordinator and a p99 of 24.5 ms, which is the 25 ms wait.

So a client held to its own quota can:

1. fire the store's latency alert, though the store is fine;
2. fire `CoordinatorBound` (read), whose meaning is "the coordinator is the bottleneck",
   which is false here;
3. keep `ScaleInLatencyOk` from becoming true, so shard-3 is never scaled in while one key
   runs at its quota.

The availability SLI already leaves out 429 (ADR-0046, ADR-0052): being held to your own
quota is not the store failing. A wait of up to 25 ms is the same thing in a milder form.

## Decision

1. **`kv_request_duration_seconds` measures the request without the quota wait.**
   - `admit` records how long it slept (`d.Delay`) on the request's info.
   - `observe` records `took − wait` in the histogram.
   - So the SLI, the alerts, autoscaling and `CoordinatorBound` see only the store's own
     time. No rule changes.
2. **The wait gets its own histogram: `kv_quota_wait_seconds{principal}`.**
   - It gets one observation per admitted request of a limited key that waited (wait > 0).
   - Its buckets go to 25 ms (ADR-0052's bound).
   - A dashboard panel in the "Quotas" row shows its p99 per key next to the quota.
3. **The request's log line keeps the time the client saw.** `duration_ms` stays the total,
   and a request that waited gets `quota_wait_ms`, so a slow request in the logs can still be
   explained.
4. **Unchanged:** keys without a quota (`ops`, `probe`, `ops-agent`) are untouched; 401, 403
   and 429 are still timed as before. A 429 never waits, so its time has no quota wait in it.

## Alternatives considered

- **A: leave it** and state it as a known effect.
  - The alerts and autoscaling would stay wrong whenever a key runs at its quota: a false
    page, a false `CoordinatorBound`, scale-in blocked.
  - Runner-up only as "document it" if the change had to wait.
- **B: a `paced="true|false"` label on the histogram**, with every rule filtering
  `paced="false"`.
  - Keeps each request whole in one place.
  - Doubles the histogram's series, and every recording rule built on it and the dashboard
    must filter on the label.
  - The decision gets the same result with one subtraction.
- **C: leave limited keys' requests out of the SLI histogram altogether.**
  - Tenants' requests are real load on the store. Their store time belongs in the SLI;
    only their wait doesn't.
- **D: shorten the 25 ms** (ADR-0052's D).
  - Shrinks the effect but doesn't remove it.
  - Brings back more 429s, which is what D = 25 ms was for.

## Consequences

- **The latency SLI means "how fast the store answers"**, like the availability SLI after
  ADR-0046. What a throttled client waits is its quota's doing, and it is visible per key in
  `kv_quota_wait_seconds`.
- **Client-side p99 for a key at its quota can be up to 25 ms above the SLI.** That is
  stated in the runbook (`ClientThrottled`) and in `docs/bonus1/throttling.md`.
- **The AWS L2 result stays as it was measured.** The write-up says the alert came from the
  wait, and that this ADR changes it; it is not re-measured in AWS.
- **Cost:** one small histogram per limited key: `tenant-a`, `tenant-b`, `mcp`, `mcp-delete`
  and `quota-big` locally.
- **Tests:**
  - a request that waits is recorded in the latency histogram without the wait and in
    `kv_quota_wait_seconds` with it;
  - a request that doesn't wait leaves `kv_quota_wait_seconds` untouched;
  - the log line has `quota_wait_ms`.
