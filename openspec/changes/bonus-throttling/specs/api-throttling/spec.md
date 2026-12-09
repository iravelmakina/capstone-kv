# Spec Delta

## Purpose

Each API key may have a usage quota that the coordinator enforces with a token bucket,
answering 429 with the wait when it is used up, visible per key in metrics, alerts and logs,
without distorting the availability SLI or the autoscaler.

## ADDED Requirements

### Requirement: Quota per API key in the keys file
A key in the API keys file MAY carry `"quota": {"rate": <requests per second>, "burst": <integer>}`,
with `rate` greater than 0 and at most 100,000 and `burst` an integer from 1 to 100,000. A
key without `quota` SHALL NOT be limited. Keys with the same name SHALL carry the same
`quota` or none. A file that breaks a rule here SHALL be invalid: refused at start, ignored
at reload with the previous keys kept.

#### Scenario: Key without a quota
- **WHEN** the `ops` key, which has no `quota`, sends 5,000 requests in one second
- **THEN** none of them is answered 429

#### Scenario: Invalid quota at start
- **WHEN** the coordinator starts with a keys file in which a key has `"quota": {"rate": 0, "burst": 10}`
- **THEN** it refuses to start and logs which file is invalid

#### Scenario: Invalid quota at reload
- **WHEN** a running coordinator's keys file is changed to one with `"burst": 0` for a key
- **THEN** it logs the error and keeps enforcing the keys and quotas it had

#### Scenario: Same name, different quotas
- **WHEN** the keys file has two keys named `tenant-a`, one with a quota of 100/s and one without a quota
- **THEN** the file is invalid, at start and at reload

### Requirement: Quotas change without a restart and belong to the key's name
A change to a key's quota SHALL take effect within 10 seconds of the keys file changing,
without a restart, keeping the bucket's tokens up to the new burst. Keys with the same name
SHALL share one quota.

#### Scenario: Quota raised while the client runs
- **WHEN** `tenant-a`'s rate is changed from 100 to 200 in the keys file while it sends 500 requests/s
- **THEN** within 10 seconds its accepted rate rises to about 200 requests/s, and the coordinator has not restarted

#### Scenario: Two keys, one name
- **WHEN** two keys named `tenant-a` (an old and a new value during a rotation) each send requests
- **THEN** their accepted requests together stay within `tenant-a`'s one quota

### Requirement: Token bucket at the coordinator
The coordinator SHALL keep one token bucket per limited key name, filled at `rate` tokens
per second up to `burst`, starting full. Every public request with a valid key SHALL take
one token before its scope is checked and before it is routed. A request answered 401 SHALL
NOT take a token. Health and version endpoints SHALL NOT be limited. Replicas SHALL NOT
enforce quotas.

#### Scenario: Burst, then the rate
- **WHEN** `tenant-a` (rate 100, burst 50) has been idle and then sends 300 requests at once
- **THEN** 50 are accepted at once, 2 more after waiting at most 25 ms, and the rest are refused until tokens return at 100 per second

#### Scenario: A refusal for scope costs a token
- **WHEN** a `tenant-a` request is refused with 403 for a missing scope
- **THEN** `tenant-a`'s bucket has one token less than before it

#### Scenario: Health is never limited
- **WHEN** `/health/ready` is called 1,000 times in a second
- **THEN** no call is answered 429

### Requirement: Bounded delay before refusing
A request that finds less than one token SHALL wait in the coordinator for its token when
that token comes within 25 ms, taking it in advance, and SHALL be refused otherwise. At most
`rate × 0.025` requests of a key SHALL wait at a time.

#### Scenario: Just over the rate
- **WHEN** `tenant-b` (rate 400) has an empty bucket and one request arrives 1 ms later
- **THEN** it waits about 1.5 ms in the coordinator and succeeds, without a 429

#### Scenario: Far over the rate
- **WHEN** `tenant-b` has an empty bucket and 10 requests already waiting
- **THEN** the next request is answered 429 at once

### Requirement: The quota wait stays out of the latency SLI
The time a request waits for its token SHALL be recorded in `kv_quota_wait_seconds{principal}`
and in the request's log line (`quota_wait_ms`), and SHALL NOT count in
`kv_request_duration_seconds`, which feeds the latency SLI, its alerts and autoscaling
(ADR-0054).

#### Scenario: A request that waited
- **WHEN** a `tenant-b` request waits 20 ms for its token and the replicas answer in 1 ms
- **THEN** `kv_request_duration_seconds` records about 1 ms, `kv_quota_wait_seconds{principal="tenant-b"}` records about 20 ms, and the log line has `quota_wait_ms` of about 20

#### Scenario: A request that didn't wait
- **WHEN** a `tenant-b` request finds a token at once
- **THEN** `kv_quota_wait_seconds` gets no observation and the log line has no `quota_wait_ms`

### Requirement: Bucket state under concurrency and idleness
A bucket's refill SHALL use a time read while it is locked and SHALL never count an interval
twice, so that over any interval T a key's accepted requests are at most
`burst + rate × (T + 0.025 s)`. A bucket SHALL be dropped for idleness only when it would be
full anyway; a bucket whose name left the keys file SHALL be dropped at once.

#### Scenario: Many concurrent requests
- **WHEN** 64 goroutines call the limiter for one key (rate 400, burst 100) for 10 seconds
- **THEN** at most 4,110 calls are allowed

#### Scenario: A slow quota left idle
- **WHEN** a key with rate 0.01 and burst 30 uses its 30 tokens and then stays idle for 11 minutes
- **THEN** its next request finds about 6.6 tokens, not 30

### Requirement: The 429 answer
A request refused by its quota SHALL be answered `429 Too Many Requests` before it reaches
any replica, with `Retry-After` set to the bucket's wait rounded up to whole seconds (at
least 1) and a JSON body holding an `error` message (naming the key, its rate and burst) and
`retryAfterMs`, the wait in milliseconds rounded up, counting the tokens already taken in
advance. The public API contract SHALL list the 429 answer on every public operation.

#### Scenario: Refused write is not applied
- **WHEN** a PUT of `tenant-a` is answered 429
- **THEN** the item is unchanged on every replica, and repeating the PUT after `retryAfterMs` succeeds

#### Scenario: Retry-After is rounded up
- **WHEN** a request is refused with a wait of 30 ms
- **THEN** the answer has `Retry-After: 1` and `retryAfterMs` 30

#### Scenario: The wait counts the requests already waiting
- **WHEN** `tenant-b` (rate 400) has an empty bucket and 10 requests waiting, and one more arrives
- **THEN** it is answered 429 with `retryAfterMs` 28

### Requirement: Quota headers on every answer
Every answer to a key with a quota, refused or not, SHALL carry `KV-Quota-Limit` (its
rate), `KV-Quota-Burst` and `KV-Quota-Instances`, and the public API contract SHALL list
them. Answers to keys without a quota SHALL NOT carry them.

#### Scenario: No headers without a quota
- **WHEN** the `ops` key reads an item
- **THEN** the answer has no `KV-Quota-*` header

#### Scenario: Quota headers on success
- **WHEN** `tenant-b` (rate 400, burst 100) reads an item successfully while two of its instances are active
- **THEN** the answer carries `KV-Quota-Limit: 400`, `KV-Quota-Burst: 100` and `KV-Quota-Instances: 2`

### Requirement: Client instances counted per key
For each limited key the coordinator SHALL count the distinct values of the
`KV-Client-Instance` request header (1–64 letters, digits or `-`) seen in the last 10
seconds, recomputed at most once a second, counting requests without the header as one
instance and keeping at most 256 IDs per key. A header with any other value SHALL be treated
as absent. The count SHALL be sent in `KV-Quota-Instances` and exported as
`kv_quota_client_instances{principal}`.

#### Scenario: Instances join
- **WHEN** four processes with different instance IDs send requests with `tenant-b`'s key
- **THEN** answers to each of them carry `KV-Quota-Instances: 4`

#### Scenario: An instance stops
- **WHEN** one of the four stops sending
- **THEN** within 11 seconds the others' answers carry `KV-Quota-Instances: 3`

### Requirement: Throttling metrics
A request refused by its quota SHALL be counted in `kv_requests_total` with `code="429"`,
its operation, `shard=""` and the key's name as `principal`. The coordinator SHALL export
`kv_quota_rate{principal}` and `kv_quota_burst{principal}` for every key with a quota, and
count requests carrying `KV-Client-Instance` in
`kv_quota_paced_requests_total{principal,refused}`.

#### Scenario: Refusals counted per key
- **WHEN** `tenant-a` is refused 100 times
- **THEN** `kv_requests_total{code="429",principal="tenant-a",shard=""}` grows by 100

#### Scenario: Paced clients counted apart
- **WHEN** an `auto` client of `tenant-b` sends 1,000 requests and 3 are refused
- **THEN** `kv_quota_paced_requests_total{principal="tenant-b"}` grows by 997 with `refused="false"` and by 3 with `refused="true"`

### Requirement: Quotas on the dashboard
The dashboard SHALL show, per limited key, its accepted rate against `kv_quota_rate`, its
rate of 429s, its client instances and the refused share of its paced requests.

#### Scenario: Quota on the dashboard
- **WHEN** `tenant-a`'s rate is 100
- **THEN** `kv_quota_rate{principal="tenant-a"}` is 100 and the dashboard draws it against `tenant-a`'s accepted rate

### Requirement: Refusals don't drive scaling
The rates and p99s used by the scaling rules and by the scale-in guard SHALL count only
requests routed to a shard (`shard!=""`).

#### Scenario: Throttled requests don't trigger scaling
- **WHEN** a key is refused 5,000 times a second
- **THEN** no shard's request rate or p99 used by the scaling rules includes those requests

#### Scenario: Refusals don't block a scale-in
- **WHEN** traffic routed to shards has fallen below the scale-in guard's rate while one key is refused 5,000 times a second
- **THEN** the scale-in guard's rate does not include the refused requests

### Requirement: ClientThrottled alert
A recording rule SHALL give each key's share of requests answered 429 over 5 minutes and
over 1 minute. An `info` alert `ClientThrottled` SHALL fire when both shares are above 10%
for 5 minutes while the key sends at least 1 request per second. The runbook SHALL have a
`ClientThrottled` entry.

#### Scenario: A client over its quota
- **WHEN** `tenant-a` (100/s) sends 500 requests per second for 10 minutes
- **THEN** `ClientThrottled` fires for `principal="tenant-a"` and for no other key

#### Scenario: A short burst
- **WHEN** `tenant-a` (100/s) sends 500 requests per second for 30 seconds and then 90 per second
- **THEN** `ClientThrottled` does not fire

### Requirement: Availability SLI without refusals
The availability SLI, the error-ratio rules and the budget alerts' traffic guard SHALL leave
out requests answered 401, 403 or 429, from the total as well as from the failures; 5xx
answers SHALL count as before. The p99 recording rules SHALL count only requests that were
routed to a shard.

#### Scenario: A flood does not hide an outage
- **WHEN** normal traffic of 500 requests per second has 20% of 5xx for 5 minutes while one key is refused 4,500 times a second
- **THEN** the SLI reads 20% errors and `ErrorBudgetFastBurn` fires

#### Scenario: A flood of bad keys does not hide an outage
- **WHEN** the same outage happens while a client sends 4,500 requests a second with an unknown key
- **THEN** the SLI reads 20% errors and `ErrorBudgetFastBurn` fires

#### Scenario: Throttling alone is not an outage
- **WHEN** every refused request is a 429 and no request fails with 5xx
- **THEN** availability reads 100% and no budget alert fires

### Requirement: Throttled requests logged in aggregate
The coordinator SHALL NOT write a log line per request answered 429; instead it SHALL
write, for each key refused at least once, one `throttled` line every 10 seconds with the
key's name and the number of refusals in that interval. Accepted requests SHALL keep their
one line each.

#### Scenario: A flood of refusals
- **WHEN** `tenant-a` is refused 4,000 times within 10 seconds
- **THEN** the coordinator writes one `throttled` line for `tenant-a` with a count of 4,000 for that interval, and no per-request line for those refusals
