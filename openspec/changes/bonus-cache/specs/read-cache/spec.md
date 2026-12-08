# Spec Delta

## Purpose

The coordinator may answer item reads from an in-memory cache. Invalidation keeps every
acknowledged write visible to later reads. The cache is bounded in memory and age, and
visible in headers and metrics.

## ADDED Requirements

### Requirement: Cache off by default
The coordinator SHALL take the cache's memory from `KV_CACHE_MB` (`-cache-mb`), in MiB,
default 0. With 0 the coordinator SHALL serve every read from the replicas, as without
this change.

#### Scenario: Cache off
- **WHEN** the coordinator runs with `KV_CACHE_MB=0` and a client reads the same item twice
- **THEN** both reads ask R replicas and both answers carry `X-KV-Cache: bypass`

### Requirement: Cache settings validated at start
The coordinator SHALL read `KV_CACHE_TTL` (`-cache-ttl`, default 30 s) and
`KV_CACHE_MAX_ITEM` (`-cache-max-item`, the largest body cached, default 65536 bytes). A
negative size, a TTL not greater than 0 or a maximum item not greater than 0 SHALL stop
the coordinator at start with an error naming the setting.

#### Scenario: Invalid TTL
- **WHEN** the coordinator starts with `KV_CACHE_TTL=0s`
- **THEN** it exits with an error naming `KV_CACHE_TTL`

### Requirement: Reads served from the cache
With the cache on, a `GET` or `HEAD` of an item SHALL first look up the item's storage key.
A hit SHALL be answered without asking any replica, with the status, body, `ETag` and
`X-KV-Timestamp` of the read that filled the entry. A miss SHALL ask R replicas as before
and then offer the answer to the cache. Every item read SHALL carry `X-KV-Cache` with
`hit`, `miss` or `bypass`.

#### Scenario: Second read is a hit
- **WHEN** the cache is on and a client reads an existing item twice with no write in between
- **THEN** the first answer has `X-KV-Cache: miss`, the second `X-KV-Cache: hit`, and both have the same body and `ETag`
- **AND** the replicas received R reads for the item, not 2R

### Requirement: What the cache holds
A `GET` SHALL fill found and not-found answers; a `HEAD` SHALL fill only not-found answers
(ADR-0051). 503 and 504 answers SHALL NOT be cached. A body larger than
`KV_CACHE_MAX_ITEM` SHALL NOT be cached; such a read is a `miss` with the fill skipped as
`too_large`.

#### Scenario: HEAD then GET
- **WHEN** the cache is on and a client sends `HEAD` and then `GET` for an existing item
- **THEN** the `HEAD` answers 200 with `X-KV-Cache: miss`, and the `GET` answers 200 with the item's full body and `X-KV-Cache: miss`
- **AND** a second `GET` carries `X-KV-Cache: hit` with the same body

#### Scenario: Unavailable answer not cached
- **WHEN** a read is answered 503 because fewer than R replicas answered, and the replicas come back
- **THEN** the next read asks the replicas and carries `X-KV-Cache: miss`

#### Scenario: Missing item cached as not found
- **WHEN** the cache is on and a client sends `HEAD` twice for a key that was never written
- **THEN** both answers are 404 and the second carries `X-KV-Cache: hit`

#### Scenario: Large item not cached
- **WHEN** an item's body is larger than `KV_CACHE_MAX_ITEM` and a client reads it twice
- **THEN** both answers carry `X-KV-Cache: miss` and `kv_cache_fills_skipped_total{reason="too_large"}` rose by 2

### Requirement: Client opt-out and access checks
A read with the request header `Cache-Control: no-cache` SHALL be neither served from nor
filled into the cache and SHALL carry `X-KV-Cache: bypass`. The cache SHALL be consulted
only after the request's authentication and scope checks.

#### Scenario: No-cache read
- **WHEN** an item is cached and a client reads it with `Cache-Control: no-cache`
- **THEN** the read asks R replicas and carries `X-KV-Cache: bypass`

#### Scenario: Hit still needs a key
- **WHEN** keys are required, an item is cached, and a client reads it without a key
- **THEN** the answer is 401 and no cached body is sent

### Requirement: Writes invalidate
Every `PUT` and `DELETE` of an item that reaches the write path SHALL remove the key's
cached answer before the write is sent, whatever the write's outcome.

A read that starts after a write was acknowledged (200 or 204) SHALL NOT return a value
older than that write.

#### Scenario: Read after write
- **WHEN** a cached item is updated with `PUT` (answer 200) and then read
- **THEN** the read returns the new value with `X-KV-Cache: miss`

#### Scenario: Read after delete
- **WHEN** a cached item is deleted (answer 204) and then read
- **THEN** the read answers 404

#### Scenario: Superseded retry
- **WHEN** a write is answered with `X-KV-Superseded` because a newer stamp already won, and the item is read afterwards
- **THEN** the read returns the winning value, not the superseded body

### Requirement: No stale fill after a concurrent write
A read's answer SHALL be kept in the cache only if no write to the same key was in flight
when the answer arrived, and none ended after the read started. A skipped fill SHALL be
counted with its reason.

The record of past writes SHALL stay bounded. Whenever it is removed, the cache SHALL
skip fills it can no longer prove safe, and SHALL never keep one it can't.

#### Scenario: Write during a read
- **WHEN** a read has received the old value from the replicas, a write of the same key completes before the read fills the cache, and then the key is read again
- **THEN** the first read's answer is not cached and the second read returns the new value

#### Scenario: Marker cleared by an epoch change during a slow read
- **WHEN** a read misses after an epoch change and receives the old value, a write of the key is acknowledged, another read of the key runs, and only then the first read fills
- **THEN** the first read's answer is not cached and every later read returns the acknowledged value

#### Scenario: Write finished before the read started
- **WHEN** a write of a key completes and only afterwards a read of that key starts and gets the new value
- **THEN** the read's answer is cached

### Requirement: Fills never go back in time
A fill SHALL be skipped when its answer's stamp is older than the stamp of the key's last
acknowledged write, and SHALL NOT replace a cached value whose stamp is newer than its own.

#### Scenario: Two reads fill in reverse order
- **WHEN** read A gets the old value, a write is acknowledged, read B starts and gets the new value and fills, and then read A tries to fill
- **THEN** the cache keeps the new value and the skipped fill is counted

### Requirement: Uncertain writes keep the key out of the cache
A write SHALL count as certain only when answered 200, 204, 400, 404 or 412, or refused
with 503 before it was sent; any other outcome is uncertain (ADR-0051). An uncertain write
SHALL make the key's reads bypass the cache for one TTL after the write ends, neither
served nor filled.

#### Scenario: Unexpected status
- **WHEN** a write of a cached key is answered 500 by the leader and the key is read within the TTL
- **THEN** the read asks the replicas and carries `X-KV-Cache: bypass`

#### Scenario: 504 write
- **WHEN** a write of a cached key is answered 504 and the key is read twice within the TTL
- **THEN** both reads ask the replicas and carry `X-KV-Cache: bypass`
- **AND** a read after the TTL carries `X-KV-Cache: miss` and the next one `hit`

### Requirement: Entries tied to the owning set and its epoch
A cached entry SHALL record the replica set that owned the key and that set's leader epoch
when it was filled. A lookup SHALL treat the entry as a miss if the key's owner or the
owner's epoch has changed since.

#### Scenario: Planned leader transfer
- **WHEN** a key of shard-2 is cached and shard-2's leader is transferred, and the key is read twice
- **THEN** the first read carries `X-KV-Cache: miss` and the second `hit`

#### Scenario: Migration cutover
- **WHEN** a cached key moves to another set in a migration's cutover and is read afterwards
- **THEN** the read asks the new owner's replicas and carries `X-KV-Cache: miss`

### Requirement: Bounded memory and age
The cache SHALL keep its accounted size, keys, values and per-entry overhead at or below
`KV_CACHE_MB`. It SHALL evict the least recently used entries first, and SHALL never evict
the record of a write still in flight. An entry older than `KV_CACHE_TTL` SHALL be treated
as a miss.

#### Scenario: TTL
- **WHEN** an item is cached and read again after `KV_CACHE_TTL` has passed with no write
- **THEN** the read carries `X-KV-Cache: miss`

#### Scenario: Size bound
- **WHEN** the cache is set to 1 MiB and 2,000 distinct items of 1 KB are read once each
- **THEN** `kv_cache_bytes` stays at or below 1,048,576 and evictions for size are counted

### Requirement: Cache observability
The coordinator SHALL expose on its metrics port:
- `kv_cache_requests_total{result}`;
- `kv_cache_fills_skipped_total{reason}`;
- `kv_cache_evictions_total{reason}`;
- `kv_cache_bytes`;
- `kv_cache_entries`.

The request's log line SHALL include `cache` with the read's result.

#### Scenario: Hit counted
- **WHEN** the cache is on and an item is read twice
- **THEN** `kv_cache_requests_total{result="miss"}` and `kv_cache_requests_total{result="hit"}` each rose by 1
