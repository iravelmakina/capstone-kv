# ADR-0045: The throttling algorithm

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"). Drafted with Claude Code for the course's Bonus 1 (API throttling). Accepted
  before the AI design review (task 1.1); what that review changes goes in new ADRs.
- Date: 2026-12-08
- Superseded in part by ADR-0052: the server may delay a request by up to 25 ms before
  refusing it; `kvbench` paces with `golang.org/x/time/rate`, not this bucket.

## Context

The brief's Bonus 1 asks for usage quotas per client, limited on the server and on the
client, and names four algorithms: leaky bucket, token bucket, fixed window and sliding
window. ADR-0027 gave every client an API key with a name (`principal`) and left "no
per-key rate limit" to this bonus. Today one client can take all of the coordinator: in M5
the coordinator reached 99% CPU first (≈ 3,300 ops/s, `docs/m5/benchmark.md`), and
`scripts/local-load.sh` with 64 writers is enough to make the autoscaler add a replica set.

What the algorithm has to give us:

- a rate **per API key**, with a short burst allowed (an agent or a script reads a few items
  at once, then nothing for seconds);
- a decision in O(1) time and memory per key, on every request, under one lock;
- an exact **wait** for the client: how long until the next request would pass, for
  `Retry-After` and for a client that paces itself;
- the same algorithm usable on the **client** side, where the request waits instead of
  being refused;
- something that can be explained line by line (CLAUDE.md) and tested with a fake clock.

Our scale: tens of keys, quotas between 10 and a few thousand requests per second.

## Options

**Leaky bucket.** Two different things carry the name. *As a queue*: requests enter a
queue of size B and leave at rate r; the queue's output is perfectly smooth. *As a meter*
(GCRA, ATM networks): a request passes if the bucket, draining at r, has room for it;
otherwise it is refused. The meter is the token bucket seen from the other side (it fills
where the token bucket empties), with the same r and B and the same answers.

**Token bucket.** A bucket holds up to B tokens and is refilled at r tokens per second; a
request takes one token or is refused. State: the token count and the time of the last
refill. A full bucket lets B requests through at once, then r per second.

**Fixed window.** A counter per key per window (say per second or per minute), reset at the
window's start; refuse above the limit.

**Sliding window.** *Log*: keep the time of every accepted request in the last window and
count them. *Counter*: keep this window's and the previous window's counts and weight the
previous one by how much of it still overlaps the sliding window
(`prev × (1 − elapsed/window) + current`).

| | Leaky bucket (queue) | **Token bucket** (= leaky bucket as meter) | Fixed window | Sliding log | Sliding counter |
| --- | --- | --- | --- | --- | --- |
| State per key | a queue of up to B requests | **2 numbers** | 2 numbers | up to `limit` timestamps | 3 numbers |
| Bursts | none out; B wait in the queue | **up to B, explicit** | up to 2× the limit across a window edge | none beyond the limit | ≈ none (approximate) |
| What the over-limit request gets | waits in the queue (latency), refused only when it's full | **refused at once** | refused | refused | refused |
| Exact wait for `Retry-After` | — | **`(1 − tokens) / r`** | to the window's end: the same for everyone, so they all return together | to the oldest entry's expiry | approximate |
| Holds resources on the server | **yes**: a goroutine and a connection per queued request | no | no | memory per request | no |
| Fits "N per minute" plans (billing-like) | no | with r = N/60, B = N | **yes** | yes | **yes** |
| Usable on the client (wait instead of refuse) | it *is* waiting | **yes: wait for `(1 − tokens)/r`** | yes, coarse | yes | yes |
| Lines of our code | ~ 80 (queue, timeouts, cancellation) | **~ 50** | ~ 30 | ~ 50 | ~ 40 |

Notes on the table:

- Fixed window's edge: 100 requests at 0.99 s and 100 at 1.01 s pass a "100 per second"
  limit: 200 in 20 ms. And every client that was refused retries at the same moment, when
  the window resets.
- A queue on the server holds the client's connection and a goroutine while it waits; the
  coordinator has 3 s timeouts towards the replicas and the clients have 10 s ones. Under a
  flood the queue fills, so the queue still needs to refuse: it adds latency without
  removing the refusal.

**Implementation**

| | **Our own, `internal/quota` (~ 50 lines)** | `golang.org/x/time/rate` |
| --- | --- | --- |
| Dependency | **none** (ADR-0009 prefers the standard library; the main module has no `golang.org/x` dependency) | one module, maintained by the Go team |
| Wait, reserve, change rate at run time | **what we write: take, wait-time, set** | all of it, tested |
| Explainable line by line, fake clock in tests | **yes** | the API, not the internals |

## Decision

**Token bucket, our own implementation.**

- Each key with a quota has one bucket: **rate r** (requests per second, a float) and
  **burst B** (an integer ≥ 1). A request takes one token; with less than one token it is
  refused and told to wait `(1 − tokens) / r`.
- Every request costs one token, whatever its operation (read, write, exists, delete,
  table and admin calls alike).
- The **server refuses** (ADR-0046); the **client waits** (ADR-0047). Both use the same
  bucket type: on the client the over-limit request sleeps for the wait the bucket
  computes, which is the leaky bucket as a queue, built from the same code.
- `internal/quota.Bucket` takes the time as a parameter (`Take(now)`, `Wait(now)`), so the
  tests drive a fake clock; refill is computed on use (`tokens += r × elapsed`, capped at
  B), no timers.
- Changing r or B on a live bucket (a reload, ADR-0046) keeps its tokens, capped at the new
  B.

**Runner-up: sliding window counter.** Reconsider if quotas become per-minute or per-day
plans that are billed: it counts what a plan counts, at almost no cost, and has no edge
burst. For the second-scale protection this bonus is about, the token bucket's explicit
burst and its exact wait matter more.

## Accepted downsides

- One token per request: a 16 KB write and a 10-byte read cost the same, although a write
  costs the store two `fsync`s and a read none. Capacity units per operation (as DynamoDB's
  read and write units) are left out.
- A full bucket lets B requests through at once: a key with r = 100, B = 50 can send 150
  in its first second.
- Our own code instead of a tested library: unit tests with a fake clock carry that risk.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| Float rounding lets a request through early or refuses one late | Low | Tests at the boundaries (exactly one token, refill after exactly 1/r) with a fake clock |
| The clock jumps back (NTP) and the bucket refills negatively | Low | Monotonic time (`time.Now()` carries a monotonic reading in Go); elapsed below 0 is taken as 0 |

## Related

- ADR-0027 (API keys, principals; rate limiting deferred here), ADR-0046 (where and how
  quotas are enforced), ADR-0047 (the client side), ADR-0009 (standard library).
