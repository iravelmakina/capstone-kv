# Spec Delta

## ADDED Requirements

### Requirement: Item listing
The coordinator SHALL serve `GET /v1/tables/{table}/items` to keys with the `read` scope.
With `partitionKey` it SHALL return that partition's items in sort-key byte order, from the
replica set a read of the partition is routed to; without it, the table's items in key byte
order. Each item SHALL carry its key attributes, its version (the stamp a read of it
returns) and its value, truncated at 16 KB with a flag; deleted items SHALL NOT be returned.
(ADR-0042)

#### Scenario: Query one partition
- **WHEN** a client with a `read` key lists `orders` with `partitionKey=c-02` and the partition has 4 items
- **THEN** it gets those 4 items in sort-key byte order, each with its version and value, and no cursor

#### Scenario: Version matches a read
- **WHEN** an item is listed and then read with `GET` on its key, with no write to it in flight or in between
- **THEN** the listed version equals the ETag of the read

#### Scenario: Key without read
- **WHEN** a key without the `read` scope lists items
- **THEN** it gets 403

### Requirement: Listing pages
A listing page SHALL hold at most `limit` items (1–100, default 50) and at most 1 MB, and
SHALL carry a cursor for the next page when more items remain; a request with `after` set to
that cursor SHALL continue after the last item returned. (ADR-0042)

#### Scenario: Scan in pages
- **WHEN** a client lists a table of 120 items over two replica sets with `limit=50`
- **THEN** three pages return every item exactly once in key order, the first two with a cursor

### Requirement: One owner per listed key
A scan SHALL ask every replica set that holds data, including a running migration's target
and a source that has not purged moved keys, and SHALL keep an entry only if a read of its
key would be routed to the set that returned it. (ADR-0042)

#### Scenario: Scan during a join
- **WHEN** a client scans a table page by page while a replica set joins, through copy, tail, each cutover and the purge
- **THEN** every item appears exactly once across the pages

### Requirement: Pages built under one routing
If the migration's phase or cutovers change while a page is built, the coordinator SHALL
build it again, at most three times, and then answer 503. A replica set that doesn't answer
SHALL make the page fail with 503 rather than be left out. (ADR-0042)

#### Scenario: Cutover during a page
- **WHEN** a source cuts over while the coordinator is building a scan page
- **THEN** the page is built again under the new routing, and no key is missing or repeated

#### Scenario: A set doesn't answer
- **WHEN** one replica set's leader doesn't answer during a scan
- **THEN** the page fails with 503 instead of returning the other sets' items alone

### Requirement: Committed, leader-fenced listing
Listed items SHALL come from the owning leader's committed state. The coordinator SHALL send
the epoch it believes the leader holds, and a replica that isn't the leader of that epoch
SHALL refuse the listing; the coordinator SHALL refresh its view and retry once.
(ADR-0042)

#### Scenario: Uncommitted write
- **WHEN** a write has been appended on the leader but not yet committed
- **THEN** a listing doesn't return it

#### Scenario: Deposed leader
- **WHEN** the coordinator asks a replica that has lost leadership to list with the old epoch
- **THEN** the replica refuses, and the page comes from the current leader or fails
