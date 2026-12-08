# Spec Delta

## Purpose

Clients of the store handle 429 the same way, and a client running as several instances
under one API key keeps their sum within the key's quota without being told how many
instances there are.

## ADDED Requirements

### Requirement: Retry after 429
`kvbench` and `kvmcp` SHALL answer a 429 by waiting `retryAfterMs` from the body (or
`Retry-After` seconds when there is no `retryAfterMs`), plus a random extra of up to 10% of
that wait, and repeating the request, at most 3 times; after the third refusal the 429 SHALL
be reported. The wait SHALL count in the request's measured latency.

#### Scenario: One refusal
- **WHEN** a `kvbench` read is answered 429 with `retryAfterMs` 20 and then 200
- **THEN** the read succeeds, about 20–22 ms after the refusal, and counts as one successful operation

#### Scenario: Refused every time
- **WHEN** a request is answered 429 four times in a row
- **THEN** the client reports it as failed after the fourth answer, without a fifth request

### Requirement: Pacing modes in the benchmark client
`kvbench` SHALL have one token bucket per process, shared by its threads, set by the property
`kv.ratelimit`: `off` (the default) doesn't pace; a number n paces the process at n requests
per second; `auto` paces from the coordinator's answers.

#### Scenario: Static rate
- **WHEN** `kvbench` runs with `kv.ratelimit=100` and a workload `target` of 300
- **THEN** it sends at most about 100 requests per second

#### Scenario: Off
- **WHEN** `kvbench` runs with no `kv.ratelimit`
- **THEN** it sends at the workload's own pace and still retries 429s

### Requirement: Auto pacing from the coordinator's instance count
In `auto`, a `kvbench` process SHALL send a random `KV-Client-Instance` ID on every request
and pace at `0.9 × KV-Quota-Limit / KV-Quota-Instances` from the latest answer, with a burst
of a tenth of that rate (at least 1). It SHALL NOT pace before its first answer or while the
answers carry no quota headers.

#### Scenario: Auto with four instances
- **WHEN** four `kvbench` processes run with `kv.ratelimit=auto` on a key with a 400 requests/s quota
- **THEN** each paces at 90 requests per second

#### Scenario: Key without a quota
- **WHEN** `kvbench` runs in `auto` with the `ops` key
- **THEN** it doesn't pace

### Requirement: Throttling summary at the end of a run
At the end of a run `kvbench` SHALL print one line with the 429s received, the retries, the
requests that failed after 3 retries, the total time waited for tokens and retries, and the
last rate it paced at.

#### Scenario: Summary line
- **WHEN** a `kvbench` run ends
- **THEN** its output has the throttling summary line, also when no 429 was received

### Requirement: A horizontally scaled client stays within its quota
Several `kvbench` processes with `kv.ratelimit=auto` sharing one key SHALL together stay
within the key's quota, with fewer than 1% of their requests answered 429, while processes
join and leave, without any of them being told how many there are.

#### Scenario: Demand twice the quota
- **WHEN** four processes on `tenant-b` (400/s) each have a workload `target` of 200 operations per second for 3 minutes
- **THEN** the coordinator accepts at most 400 of their requests per second and answers fewer than 1% of them with 429

#### Scenario: Instances added and removed
- **WHEN** two processes run in `auto` for 2 minutes, two more join for 3 minutes, then those two stop
- **THEN** `kv_quota_client_instances{principal="tenant-b"}` goes 2, 4, 2, and fewer than 1% of all their requests are answered 429

#### Scenario: Without coordination
- **WHEN** the same four processes run with `kv.ratelimit=off`
- **THEN** the coordinator still accepts at most 400 requests per second for the key, and the share of 429s is recorded for comparison

### Requirement: Throttled outcome in the MCP server
`kvmcp` SHALL report a request still refused after its retries as the outcome `throttled`,
with `retry_after_ms` from the last answer, so the agent can tell it apart from an error or
a refusal for lack of scope.

#### Scenario: The agent is over its quota
- **WHEN** `read_item` is answered 429 four times
- **THEN** the tool result has outcome `throttled` and a `retry_after_ms` value, and the item is not reported as missing
