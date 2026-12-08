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
Found answers and not-found answers SHALL be cached. 503 and 504 answers SHALL NOT be
cached. A body larger than `KV_CACHE_MAX_ITEM` SHALL NOT be cached.

#### Scenario: Unavailable answer not cached
- **WHEN** a read is answered 503 because fewer than R replicas answered, and the replicas come back
- **THEN** the next read asks the replicas and carries `X-KV-Cache: miss`

#### Scenario: Missing item cached as not found
- **WHEN** the cache is on and a client sends `HEAD` twice for a key that was never written
- **THEN** both answers are 404 and the second carries `X-KV-Cache: hit`

#### Scenario: Large item not cached
- **WHEN** an item's body is larger than `KV_CACHE_MAX_ITEM` and a client reads it twice
- **THEN** both answers carry `X-KV-Cache: bypass`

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

The record of past writes SHALL stay bounded. When it is evicted, the cache SHALL skip
fills it can no longer prove safe, and SHALL never keep one it can't.

#### Scenario: Write during a read
- **WHEN** a read has received the old value from the replicas, a write of the same key completes before the read fills the cache, and then the key is read again
- **THEN** the first read's answer is not cached and the second read returns the new value

#### Scenario: Write finished before the read started
- **WHEN** a write of a key completes and only afterwards a read of that key starts and gets the new value
- **THEN** the read's answer is cached

### Requirement: Uncertain writes keep the key out of the cache
A write whose outcome the coordinator doesn't know SHALL make the key's reads bypass the
cache for one TTL after the write ends, neither served nor filled. That is: sent, but no
answer from the leader, a 504, or a 503 after sending.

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
