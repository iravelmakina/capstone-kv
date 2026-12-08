# Spec Delta

## Purpose

Each API key may have a usage quota that the coordinator enforces with a token bucket,
answering 429 with the wait when it is used up, visible per key in metrics, alerts and logs,
without distorting the availability SLI or the autoscaler.

## ADDED Requirements

### Requirement: Quota per API key in the keys file
A key in the API keys file MAY carry `"quota": {"rate": <requests per second>, "burst": <integer>}`,
with `rate` greater than 0 and at most 100,000 and `burst` an integer from 1 to 100,000. A
key without `quota` SHALL NOT be limited. A `quota` with a missing or invalid field SHALL
make the file invalid, which the coordinator treats as any invalid keys file: refused at
start, ignored at reload with the previous keys kept.

#### Scenario: Key without a quota
- **WHEN** the `ops` key, which has no `quota`, sends 5,000 requests in one second
- **THEN** none of them is answered 429

#### Scenario: Invalid quota at start
- **WHEN** the coordinator starts with a keys file in which a key has `"quota": {"rate": 0, "burst": 10}`
- **THEN** it refuses to start and logs which file is invalid

#### Scenario: Invalid quota at reload
- **WHEN** a running coordinator's keys file is changed to one with `"burst": 0` for a key
- **THEN** it logs the error and keeps enforcing the keys and quotas it had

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
per second up to `burst`, starting full. Every public request of that key SHALL take one
token after the key and its scope are accepted and before the request is routed; a request
that finds less than one token SHALL be refused. Requests answered 401 or 403 SHALL NOT take
a token. Health and version endpoints SHALL NOT be limited. Replicas SHALL NOT enforce
quotas.

#### Scenario: Burst, then the rate
- **WHEN** `tenant-a` (rate 100, burst 50) has been idle and then sends 300 requests at once
- **THEN** 50 are accepted at once and the rest are refused until tokens return at 100 per second

#### Scenario: Refused before the scope check costs nothing
- **WHEN** a `tenant-a` request is refused with 403 for a missing scope
- **THEN** `tenant-a`'s bucket has as many tokens as before it

#### Scenario: Health is never limited
- **WHEN** `/health/ready` is called 1,000 times in a second
- **THEN** no call is answered 429

### Requirement: The 429 answer
A request refused by its quota SHALL be answered `429 Too Many Requests` before it reaches
any replica, with `Retry-After` set to the bucket's wait rounded up to whole seconds (at
least 1) and a JSON body holding an `error` message (naming the key, its rate and burst) and
`retryAfterMs`, the wait in milliseconds rounded up. The public API contract SHALL list the
429 answer on every public operation.

#### Scenario: Refused write is not applied
- **WHEN** a PUT of `tenant-a` is answered 429
- **THEN** the item is unchanged on every replica, and repeating the PUT after `retryAfterMs` succeeds

#### Scenario: Retry-After is rounded up
- **WHEN** a request is refused with a wait of 12 ms
- **THEN** the answer has `Retry-After: 1` and `retryAfterMs` 12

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
seconds, counting requests without the header as one instance and keeping at most 256 IDs
per key. A header with any other value SHALL be treated as absent. The count SHALL be sent in
`KV-Quota-Instances` and exported as `kv_quota_client_instances{principal}`.

#### Scenario: Instances join
- **WHEN** four processes with different instance IDs send requests with `tenant-b`'s key
- **THEN** answers to each of them carry `KV-Quota-Instances: 4`

#### Scenario: An instance stops
- **WHEN** one of the four stops sending
- **THEN** within 10 seconds the others' answers carry `KV-Quota-Instances: 3`

### Requirement: Throttling metrics
A request refused by its quota SHALL be counted in `kv_requests_total` with `code="429"`,
its operation, `shard=""` and the key's name as `principal`. The coordinator SHALL export
`kv_quota_rate{principal}` and `kv_quota_burst{principal}` for every key with a quota. The
dashboard SHALL show, per limited key, its accepted rate against its quota, its rate of
429s and its client instances.

#### Scenario: Refusals counted per key
- **WHEN** `tenant-a` is refused 100 times
- **THEN** `kv_requests_total{code="429",principal="tenant-a",shard=""}` grows by 100

#### Scenario: Quota on the dashboard
- **WHEN** `tenant-a`'s rate is 100
- **THEN** `kv_quota_rate{principal="tenant-a"}` is 100 and the dashboard draws it against `tenant-a`'s accepted rate

#### Scenario: Throttled requests don't trigger scaling
- **WHEN** a key is refused 5,000 times a second
- **THEN** no shard's request rate or p99 used by the scaling rules includes those requests

### Requirement: ClientThrottled alert
A recording rule SHALL give each key's share of requests answered 429 over 5 minutes, and an
`info` alert `ClientThrottled` SHALL fire when that share is above 10% for 5 minutes while
the key sends at least 1 request per second. The runbook SHALL have a `ClientThrottled`
entry.

#### Scenario: A client over its quota
- **WHEN** `tenant-a` (100/s) sends 500 requests per second for 10 minutes
- **THEN** `ClientThrottled` fires for `principal="tenant-a"` and for no other key

#### Scenario: A short burst
- **WHEN** a key is refused for 30 seconds and then stays within its quota
- **THEN** `ClientThrottled` does not fire

### Requirement: Availability SLI without 429
The availability SLI and the budget alerts' traffic guard SHALL leave out requests answered
429, from the total as well as from the failures; 5xx answers SHALL count as before. The p99
recording rules SHALL count only requests that were routed to a shard.

#### Scenario: A flood does not hide an outage
- **WHEN** normal traffic of 500 requests per second has 20% of 5xx for 5 minutes while one key is refused 4,500 times a second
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
