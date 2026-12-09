# ADR-0047: A client that stays within its quota when it runs as several instances

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"). Drafted with Claude Code for the course's Bonus 1 (API throttling). Accepted
  before the AI design review (task 1.1); what that review changes goes in new ADRs.
- Date: 2026-12-08
- Superseded in part by ADR-0052: the retry jitter (doubling, full); in `auto` the first
  request goes alone, the client's burst is capped by the server's, and retries go through
  the client's limiter.

## Context

The bonus's extra credit asks for "a client that stays within quota while horizontally
scaled": several instances of one client, sharing one API key and so one quota (ADR-0046),
that together send no more than the quota allows, without being told about each other.

Our clients:

| Client | What it is | Key | Today on overload |
| --- | --- | --- | --- |
| `kvbench` (`bench/capstonekv`, go-ycsb binding) | N threads per process; several processes can run at once | `ops`, or any key given by `kv.apikey` | go-ycsb's `target` paces one process at a fixed rate; a non-2xx answer is an error, not retried |
| `cmd/kvmcp` | MCP server for an agent: one request at a time | `mcp` | an unknown status is reported as "error" |
| `scripts/local-load.sh` | 64 `curl` loops | `ops` | none |
| `cmd/kvops`, `kvscale`, smoke and failure scripts | a few requests per run | `ops-agent`, `ops` | — (unlimited keys) |

The horizontally scaled client here is `kvbench`: start one process, then three more with
the same key, as a fleet of workers would scale.

Two things every client needs, whatever the coordination:

1. **What to do with a 429.** The coordinator refuses before routing (ADR-0046), so the
   request was not applied and can be repeated, whatever the operation.
2. **How fast to send.** Paced at the right rate, a client gets almost no 429s; unpaced, it
   learns its limit only by being refused.

## Options: how instances that share a key find their rate

| | A. Static split | B. Adaptive, no coordination (AIMD on 429) | C. A shared bucket outside the coordinator | **D. The coordinator tells each instance its share** |
| --- | --- | --- | --- | --- |
| How | Each instance is configured with r/N (`kv.ratelimit=100` for 4 × 400) | Each instance adds a little to its rate every second without a 429 and halves it on a 429 | Instances take tokens in batches (say 10% of r) from a bucket in Redis, or in an item of our own store updated with `If-Match` | Each instance sends a random `KV-Client-Instance` ID; the coordinator counts the IDs it saw for the key in the last 10 s and answers `KV-Quota-Limit` and `KV-Quota-Instances` on every response; each instance paces at 0.9 × limit / instances |
| Needs N or r configured | **both** | neither | r | **neither** |
| New infrastructure | none | none | Redis, or load on the store we protect (one hot item on one shard, a write = two fsyncs per batch) | **none: the coordinator already sees every request** |
| An instance added | over the quota until every instance is reconfigured | 429s until they all halve | exact | **its first answer tells everyone the new count, at their next answers** |
| An instance stopped | its share is unused until reconfigured | the others grow into it, slowly | exact | **its share is unused for up to 10 s** |
| Uneven demand (one busy, three idle) | the busy one is held to r/N | the busy one grows into the unused quota | **exact: busy instances take more tokens** | the busy one is held to r/N |
| 429s in steady state | none if N is right | **some by design**: it finds the limit by crossing it | none | none (10% headroom) |
| Server change | none | none | none | a header in, two headers out, a small table per key |
| Works against a server without the headers | **yes** | yes | yes | falls back to A |

## Decision

**D, with A as the fallback, and one rule for 429 in every client.**

1. **Every client handles 429 the same way:** wait `retryAfterMs` from the body (or
   `Retry-After` seconds if there is no body), plus up to 10% random jitter so instances
   refused together don't come back together, then repeat the request; at most **3**
   times, then report the 429. The wait counts in the client's latency.
2. **The coordinator counts a key's client instances.** A request may carry
   `KV-Client-Instance: <id>` (1–64 characters, letters, digits, `-`). For every key with a
   quota, the coordinator keeps the time each ID was last seen, at most 256 IDs per key
   (beyond that the count stays at 256); a request without the header counts as one
   instance named `-`. Instances = IDs seen in the last 10 s. Every answer to that key
   carries `KV-Quota-Limit`, `KV-Quota-Burst` and `KV-Quota-Instances`; the gauge
   `kv_quota_client_instances{principal}` exports the count.
3. **`kvbench` paces itself**, with one ADR-0045 token bucket per process, shared by all its
   threads (property `kv.ratelimit`):
   - `auto`: a random instance ID per process; the rate is `0.9 × KV-Quota-Limit / KV-Quota-Instances`
     from the latest answer, with a burst of rate / 10 (at least 1). Until the first answer,
     or for a key without a quota, it doesn't pace.
   - `<n>` (a number): a fixed n requests/s for this process: the static split, for a
     server or key without the headers.
   - `off` (default): no pacing; 429s are still retried (point 1).
   - At the end of a run it prints one line: 429s received, retries, requests that failed
     after 3 retries, total time waited, and the last rate it paced at.
   go-ycsb's `target` stays as it is: it is the *workload's* demand; `kv.ratelimit` is the
   *client's* limit. A demo sets the demand above the quota and shows the limit holding.
4. **`kvmcp` reports a 429 to the agent** as a named outcome, `throttled`, with
   `retry_after_ms`, after its own 3 retries (point 1). It doesn't pace: an agent sends one
   request at a time, and its key's quota (20/s, ADR-0046) is far above that.
5. **`scripts/local-load.sh` stays unpaced** and gains an optional key argument: it is the
   demo's client that doesn't care about its quota.

Why D: the coordinator is the one place that already sees every instance's requests, so it
can say how many share a key without a new service or a configured N. Its weak point is
uneven demand, where C wins; C needs Redis (not in our stack) or puts a hot item in the
store the quotas protect. B would make 429s part of normal running, which is exactly what
the client is meant to avoid.

**Runner-up: C with Redis (ElastiCache), batched leases.** Reconsider if instances have
very uneven demand and the unused shares matter, or if there are several coordinators
(below).

## Accepted downsides

- **Equal shares:** with one busy and three idle instances, the busy one gets a quarter of
  the quota. A demand-weighted share (each instance told its own accepted rate, idle
  shares handed out) would fix it; not built.
- 10% of the quota is left as headroom and an instance that stopped keeps its share for up
  to 10 s.
- A new instance's first requests go out unpaced, before it has an answer; the key's burst
  on the coordinator absorbs them, and point 1 retries the rest.
- Instance IDs are not authenticated: a client can claim many IDs, which only lowers the
  shares of the instances using **its own** key.
- **With several coordinators** (ADR-0046, decision 8) each would count only the instances
  it sees. With requests spread over all coordinators the count is right; with each
  instance sticking to one, each coordinator undercounts and the instances overshoot by up
  to K times. The coordinators would have to exchange the counts as they exchange usage
  (option d). Not built: there is one coordinator.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| Every instance paces from an old count after a change and the sum goes over | Low | The count rides on every answer, so it changes within one request per instance; the coordinator's burst absorbs the overlap; measured in the demo (instances 2 → 4 mid-run) |
| Retries after 429 pile up and make the overload worse | Low | Retries wait the bucket's wait plus jitter, at most 3 per request; paced clients barely get 429s |
| A client that ignores everything (`local-load.sh`) | none for the others | The coordinator still refuses it; the demo shows `tenant-b`'s latency unchanged while `tenant-a` is refused |

## Related

- ADR-0045 (token bucket), ADR-0046 (quotas, the 429 answer, several coordinators),
  ADR-0027 (named outcomes in `kvmcp`), ADR-0016 (the benchmark binding).
