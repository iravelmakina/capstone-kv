# ADR-0046: Per-key quotas on the coordinator

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept as
  drafted"). Drafted with Claude Code for the course's Bonus 1 (API throttling). Accepted
  before the AI design review (task 1.1); what that review changes goes in new ADRs.
- Date: 2026-12-08
- Supersedes in part ADR-0025 and ADR-0030: the availability SLI and the budget
  alerts' traffic guard leave out requests answered 429 (decision 6).
- Superseded in part by ADR-0052: the quota is checked before the scope (403s take a
  token); same-name keys carry one quota; when a bucket is dropped; `ClientThrottled` on
  two windows; the SLI leaves out 401 and 403 too.

## Context

ADR-0045 chose a token bucket per API key. This ADR settles where a key's quota is written,
how it changes, where it is enforced, what a refused client gets, how it shows in the
metrics and alerts, and how quotas would hold with more than one coordinator.

What is there today (M5, `m5-production`):

- **Keys** (ADR-0027): a JSON file of `{name, sha256, scopes}` entries, from the Secrets
  Manager secret `velmakina-kv/api-keys` in AWS (written to the coordinator's data folder
  at boot, refreshed by `make rotate-keys`) and from `make keys` locally.
  `auth.Keyring.Watch` reloads it every 5 s when its time or size changes; an invalid file
  keeps the old keys. Keys: `ops` (benchmark, smoke and failure tests, admin), `probe`
  (the monitor), `mcp` and `mcp-delete` (the MCP server), `ops-agent` (`status` only).
- **Every public route** goes through `Coordinator.observe`: request ID, `authorize` (401
  without a valid key, 403 without the scope), the handler, then one count in
  `kv_requests_total{op,code,shard,principal}`, one latency observation and one JSON log
  line. A request refused before routing has `shard=""`.
- **One coordinator** (t3.medium). M5's non-goals keep it that way. Replicas are reached
  only by the coordinator, on their internal port (ADR-0040); their API carries no key.
- **SLIs** (ADR-0025, ADR-0030): availability is 1 − 5xx / all requests, per hour, 99%;
  budget alerts need ≥ 1 request/s. Scaling (ADR-0032) counts a shard's requests with
  `shard!=""`.
- ADR-0027's risk table: "An agent loops on writes and burns the SLO — throttling is
  Bonus 1".

## Options

**1. Where a key's quota is written**

| | **A. In the keys file, next to the key** | B. A quotas file of its own | C. Flags or environment | D. An admin API, kept in the coordinator's log |
| --- | --- | --- | --- | --- |
| Reloaded without a restart | **yes: the 5 s watch that exists** | yes, with a second watcher | no: a restart replays the log and waits for readiness | yes |
| How it reaches AWS | **the `api-keys` secret, as now (`make secrets`, `make rotate-keys`)** | a new delivery path (a secret ≈ $0.40/month, or an SSM parameter the instance role may not read) | the boot script | `curl` with the admin key |
| One place per client (key, scopes, quota) | **yes** | no: two files to keep in step | no | no |
| Work | **a field and its validation** | file, watcher, delivery | flags | route, persistence, replay, contract |
| Quota, not a secret, stored as one | **yes** | no | no | no |

**2. Where it is enforced**

| | **A. The coordinator only** | B. The coordinator and every replica | C. In front: API Gateway usage plans |
| --- | --- | --- | --- |
| Sees the key | **yes: it authenticates every request** | replicas don't: the internal API carries no key | yes: usage plans are per API key, token bucket plus a daily or monthly quota |
| What a replica limit would protect | — | the replica from the coordinator as a whole: load shedding, not a client's quota | — |
| Clients in the VPC (benchmark, monitor) | **limited** | limited | go around it to port 8080 |
| Cost and work | **in-process** | a principal forwarded on every internal call, plus a second limiter | a VPC link needs an NLB (≈ $0.0225/h), keys kept in two places |

**3. What happens with more than one coordinator** (not built in M5; the bonus asks how quotas
would hold)

| | a. One coordinator (today) | b. K coordinators, each enforces r/K | c. K coordinators, one shared bucket (Redis, DynamoDB conditional writes, or an item in our own store) | d. K coordinators, local buckets, usage exchanged every second |
| --- | --- | --- | --- | --- |
| Exact | **yes** | only when each key's requests are spread evenly over the K | yes | within ≈ r × 1 s while demand moves |
| Extra hop per request | none | none | **one** (≈ 1 ms to Redis; our own store: a write, ≈ 20–40 ms with two fsyncs) | none |
| New failure mode | coordinator restart: buckets start full | a skewed load balancer: a key gets less than r | the shared store down: fail open (no limits) or closed (an outage) | an exchange lost: each falls back to r/K |
| Needs to know K | — | yes | no | yes (the peers) |

## Decision

1. **The quota is a field of the key, in the keys file:**
   `{"name": "tenant-a", "sha256": "…", "scopes": ["read","write"], "quota": {"rate": 100, "burst": 50}}`.
   `rate` is requests per second (a number > 0), `burst` an integer ≥ 1. A key **without**
   `quota` is not limited; a `quota` with a missing or invalid field makes the file invalid
   (refused at start, ignored at reload with the old keys kept, as today).
   - The bucket belongs to the key's **name**: two keys with the same name (an old and a
     new one during a rotation) share one quota.
   - A reload changes `rate` and `burst` of a live bucket on its next request; its tokens
     stay, capped at the new burst (ADR-0045). A bucket idle for 10 minutes, or whose name
     left the file, is dropped; it comes back full.
   - Buckets live in memory: a coordinator restart gives every key a full bucket.
   - `scripts/new-api-keys.sh` gives quotas to `mcp` and `mcp-delete` (rate 20, burst 20:
     an agent never needs more, and ADR-0027's "agent loops on writes" is capped) and makes
     two demo keys, `tenant-a` (read, write; rate 100, burst 50) and `tenant-b` (read,
     write; rate 400, burst 100). `ops`, `probe` and `ops-agent` stay unlimited: the probe
     must never be refused, the benchmark measures the store and not its quota, and the
     ops agent sends a handful of requests per run.
2. **Enforced by the coordinator only**, in `observe`, after the key and its scope are
   checked and before the handler: authenticate → scope → **quota** → handler. A request
   refused with 401 or 403 costs no token. Every public route counts (items, tables,
   admin); `/health` and its sub-routes have no key and no quota. Replicas get no quota
   logic: they see only the coordinator.
3. **The answer is 429 Too Many Requests**, before the request is routed, so nothing was
   applied and any operation may be retried safely (unlike a 504, ADR-0027 point 6):
   - `Retry-After: <seconds>`: the bucket's wait, rounded **up** to a whole second, at
     least 1 (RFC 9110 allows only whole seconds);
   - a JSON body `{"error": "quota exceeded for key tenant-a: 100 requests/s, burst 50", "retryAfterMs": 12}`
     with the exact wait in milliseconds, rounded up;
   - on every answer to a key with a quota (429 or not): `KV-Quota-Limit: <rate>` and
     `KV-Quota-Burst: <burst>`, plus `KV-Quota-Instances` (ADR-0047). Our own names: the
     IETF `RateLimit` headers are still a draft whose syntax has changed between versions.
   - `api/openapi.yaml` gets the 429 response on every public operation and the headers.
4. **Metrics.**
   - Throttled requests are counted by the counter that exists:
     `kv_requests_total{op, code="429", shard="", principal}`. No new counter.
   - New gauges: `kv_quota_rate{principal}` and `kv_quota_burst{principal}` (the
     configured quota of every key that has one, read from the keyring), and
     `kv_quota_client_instances{principal}` (ADR-0047).
   - Recording rule `kv:throttled:ratio_rate5m` by principal: 429s over all requests of
     that key.
   - The p99 recording rules (`kv:request_duration_seconds:p99_5m`, `…_2m`) get
     `shard!=""`: refused requests (401, 403, 429) are answered in microseconds and should
     not form a latency series of their own.
   - The dashboard gets a "Quotas" row: per key, accepted requests/s against its
     `kv_quota_rate`, and 429s/s.
5. **Alert `ClientThrottled`** (severity `info`): a key has more than 10% of its requests
   answered 429 over 5 minutes, for 5 minutes, while it sends at least 1 request/s. It
   says a client sends more than its quota: raise the quota or fix the client (runbook).
   `info`, because the store is working as designed; nothing pages.
6. **The availability SLI leaves out 429s**, in the denominator too, and so does the
   budget alerts' traffic guard: `1 − 5xx / (all − 429)`. A 429 is the client's own excess,
   not an answer the store failed to give; counting it as a success lets one flooding
   client hide an outage. Example: 500 requests/s of normal traffic with 20% 5xx, and one
   client refused 4,500 times a second: today's SLI reads 2% errors and
   `ErrorBudgetFastBurn` (10%) stays quiet; without the 429s it reads 20% and pages.
7. **Throttled requests are logged once per key per 10 s**, not one line each: a line
   `{"msg":"throttled","principal":"tenant-a","count":4210,"window_s":10}`. A client
   refused 5,000 times a second would otherwise write 5,000 log lines a second, and Loki
   already grows ≈ 0.8 GB/h under load (M5 sized the monitor for it). Requests that pass
   keep their one line each.
8. **With more than one coordinator**: this change builds option **a** (one coordinator,
   exact). A second coordinator is outside M5 and this bonus; when it comes, start with
   **b** (each enforces r/K, K from configuration), move to **d** if the load balancer
   leaves keys skewed, and don't use **c**: a hop to a shared store on every request, and a
   new dependency whose failure either removes every limit or stops every client.
   ADR-0047's instance count has the same limit (it is per coordinator).

**Runner-ups.** Where: a quotas file of its own (B), if quotas start changing more often
than keys, so that changing one doesn't touch a secret. Enforcement: API Gateway usage
plans (C), if the store gets a public endpoint that already sits behind API Gateway; it
adds daily and monthly quotas, which this ADR doesn't have.

## Accepted downsides

- Changing a quota in AWS means updating a secret and `make rotate-keys` (about a minute,
  the author's lab credentials), not one API call.
- A coordinator restart forgives every key one burst.
- Keys without `quota` are unlimited, so a forgotten field means no limit. New keys come
  from `new-api-keys.sh`, which writes the field for every limited key.
- No per-source-address limit: unauthenticated floods are answered 401 at the cost of a
  SHA-256 each. Protection against those is a network concern (security groups, a WAF).
- No limit on the store as a whole: the sum of the quotas can exceed what the store
  serves (`tenant-a` + `tenant-b` = 500 requests/s is below the ≈ 900–1,500 ops/s M5
  measured with 2–3 replica sets, but nothing checks that). Overload is still the
  autoscaler's job (ADR-0032). A client refused by its quota never drives a scale-out: its
  429s have `shard=""` and the scaling rules count `shard!=""`.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| The limiter's lock becomes a hot spot on the coordinator, which is the first thing to saturate (M5) | Medium | One mutex per bucket, not a global one; the map of buckets under a read-write lock taken for writing only when a key is first seen; measured in the benchmark: workload A at 1,500 ops/s with the `ops` key unlimited and then with a quota above the load, p99 and coordinator CPU compared |
| A key's quota is set too low and its client fails | Medium | `ClientThrottled` names the key; every 429 says the limit and the wait; the quota is raised with a reload, no restart |
| The SLI change hides real failures | Low | Only 429 leaves the denominator; 5xx are counted as before; `rules_test.yml` gets the example of decision 6 |
| Many distinct key names fill memory | Low | Only names in the keys file get a bucket; idle buckets are dropped after 10 minutes |

## Related

- ADR-0045 (token bucket), ADR-0047 (clients sharing a key), ADR-0027 (keys, scopes,
  named outcomes), ADR-0025 and ADR-0030 (SLI and budget alerts, superseded in part),
  ADR-0032 (scaling counts `shard!=""`), ADR-0029 (Loki), ADR-0040 (internal API).
