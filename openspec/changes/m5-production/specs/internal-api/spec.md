# Spec Delta

## Purpose

The coordinator's internal API (replica heartbeats and the list of replica sets) is reached
only by the replicas, and nothing on the public port changes membership without an API key.

## ADDED Requirements

### Requirement: Internal API on a port of its own
The coordinator SHALL serve `POST /internal/v1/replicas` and `GET /internal/v1/shards` on a
separate listener (default port 8090), and SHALL NOT serve any `/internal/` route on the
public API port. In AWS, the internal port SHALL be open only to the replicas' security
group; replicas SHALL send their heartbeats to it.

#### Scenario: Heartbeat on the public port
- **WHEN** a heartbeat is sent to the coordinator's public port
- **THEN** the response is 404 and the coordinator's membership is unchanged

#### Scenario: Heartbeat from outside the replicas
- **WHEN** the monitor or the benchmark client sends a heartbeat to the coordinator's internal port in AWS
- **THEN** the connection is refused by the security group

#### Scenario: Replicas register
- **WHEN** the cluster starts
- **THEN** every replica registers through the internal port and the smoke test passes

### Requirement: Forgetting a set needs an admin key
Removing a retired or pending replica set from the coordinator SHALL be
`DELETE /v1/admin/shards/{id}` on the public API, with the `admin` scope, logged and counted
with its principal like every public request.

#### Scenario: Forget without the admin scope
- **WHEN** a client whose key has no `admin` scope deletes a set
- **THEN** the response is 403 and the set is still known

#### Scenario: Executor forgets a retired set
- **WHEN** the executor's scale-in reaches its last step
- **THEN** it forgets shard-3 through the admin API, and the coordinator's log names the executor's key
