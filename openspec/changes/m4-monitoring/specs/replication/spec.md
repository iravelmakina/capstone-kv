# Spec Delta

## MODIFIED Requirements

### Requirement: Log records
Every log record SHALL carry a format version, the epoch, an LSN one higher than the
previous record's, the hash of the previous record, the operation, the key, the value, the
write's HLC stamp (format 2, `record-versions`), and a checksum over all of it. A delete
SHALL be recorded as a tombstone. A record's place in the log SHALL be its `(epoch, LSN)`;
a key's version, as clients see it in `ETag`, `X-KV-Timestamp` and `If-Match`, SHALL be the
stamp of its last write.

#### Scenario: LSNs increase by one
- **WHEN** three writes are committed on one shard
- **THEN** their LSNs are consecutive and every replica's log holds them in that order

#### Scenario: Delete leaves a tombstone
- **WHEN** a key is deleted
- **THEN** every replica remembers it as deleted at the delete's version, also after a restart

#### Scenario: Version is the stamp
- **WHEN** a client puts a key and then reads it
- **THEN** the read's `ETag` holds the stamp the put returned in `X-KV-Timestamp`

### Requirement: Write commit
With W = 2 the leader SHALL answer a write it appends with success only after it and at
least one follower have the record on disk, and SHALL apply it to its own data only then.
If no follower has it within 2 seconds, the coordinator SHALL answer 504 "outcome unknown",
with the write's stamp. With W = 1 the leader's own flush SHALL be enough. A write whose
stamp loses to the key's latest record SHALL not be appended; it is answered as
`record-versions` says (200 with `X-KV-Superseded: true` once that record has committed).

#### Scenario: One follower down
- **WHEN** one follower is stopped and a put is sent
- **THEN** the put succeeds

#### Scenario: Both followers down
- **WHEN** both followers are stopped and a put is sent
- **THEN** the put returns 504 with its stamp within about 2 seconds, and a read from the leader doesn't return the new value
