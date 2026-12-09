# ADR-0038: How shard-3's groups are sized, with the calls the lab allows

- Status: **Accepted** — 2026-12-03 by Iryna Velmakina (author) in chat ("Accept and
  commit"). Drafted with Claude Code at her request ("Yes, draft them") from lab session 1.
- Date: 2026-12-03
- Supersedes in part ADR-0035: how the executor changes the groups' capacity, the
  suspended processes and the scale-in protection. ADR-0035's unit (a replica set on three
  single-subnet groups, max 1), its execution model (Prometheus rules plus `kvscale` on the
  laptop) and its bounds stay.

## Context

ADR-0035 has `kvscale` suspend `AZRebalance` and `ReplaceUnhealthy` on the three groups,
set their desired capacity with `SetDesiredCapacity`, protect new instances from scale-in,
and on the way down remove that protection before desired 0. Lab session 1
(`docs/m5/evidence/aws-session1.txt`) tried it with the `voclabs` role:

| Call | Result |
| --- | --- |
| `autoscaling suspend-processes` | **AccessDenied** (not authorized to perform `autoscaling:SuspendProcesses`) |
| `autoscaling set-desired-capacity` | **AccessDenied** (no identity-based policy allows `autoscaling:SetDesiredCapacity`) |
| `autoscaling update-auto-scaling-group --desired-capacity 1` | **allowed** (run by the author on all three groups; each launched one instance) |
| CloudFormation creating and deleting the groups | allowed |
| `ec2 terminate-instances` on the groups' instances | allowed (run by the author) |
| `autoscaling set-instance-protection` | not tried |

And the teardown: `make down-app` hung on the three groups. CloudFormation set them to
desired 0, and Auto Scaling cancelled it: "Could not scale to desired capacity because all
remaining instances are protected from scale-in". The author terminated the instances, then
the stack deleted. Every teardown with shard-3 up would hang the same way unless `kvscale`
had removed the protection first.

What the protection and the suspensions were for (ADR-0035, AI review W5): that AWS never
terminates or replaces a shard-3 instance on its own. Looking again:

- **`AZRebalance`** moves instances between a group's AZs. Each group has one subnet, one
  AZ: there is nothing to rebalance, suspended or not.
- **Scale-in** happens only when a group's desired capacity drops. The groups have no
  scaling policies, and only `kvscale` changes desired capacity, after the set is retired.
  The protection guards against nothing that can happen, and it blocks the teardown.
- **`ReplaceUnhealthy`** (health check type EC2) replaces an instance that fails its EC2
  status checks with a new one: same group, so the same replica ID from the group's tags,
  an empty disk, a new address. The new replica pulls the shard's log from the leader
  from the start (ADR-0023), which is what `make rebuild-replica` does on purpose. A
  promotion picks the highest `(epoch, LSN)` with both followers answering (ADR-0020), so
  an empty replica can't become leader over a full one.

## Options

| | **1. `UpdateAutoScalingGroup` for capacity; no suspension, no scale-in protection** | 2. As 1, keeping the protection and removing it with `SetInstanceProtection` before desired 0 | 3. A CloudFormation parameter for shard-3's capacity (ADR-0035's runner-up C) | 4. Plain `RunInstances` / `TerminateInstances` from the launch template (ADR-0035's runner-up) |
| --- | --- | --- | --- | --- |
| Allowed in the lab | **yes (tested)** | `SetInstanceProtection` untested; if denied, the teardown hangs again | yes, but each change is a stack update of everything | yes |
| AWS terminates on its own | **no** (no policies; one AZ) | no | no | no |
| AWS replaces a failed instance | yes, with an empty replica that resyncs | yes | yes | no |
| `make down-app` with shard-3 up | **deletes** | depends on an untested call | deletes | leaves instances outside the stack |
| Time to add capacity | seconds + boot | seconds + boot | a stack update (≈ 1–3 min) + boot | seconds + boot |
| Change to code | small: one call, two removed | small | a new path through CloudFormation | a new capacity client, cleanup |

## Decision

**Option 1.**

- **Template:** the three groups keep min 0, max 1, one subnet each, no `DesiredCapacity`,
  no scaling policies, health check type EC2; `NewInstancesProtectedFromScaleIn` becomes
  **false**.
- **`kvscale` (capacity `aws`):** start = `update-auto-scaling-group --desired-capacity 1`
  on each group; stop = the same with 0, only after the coordinator reports shard-3
  retired (unchanged order). The suspension step and the protection removal go.
- **A replaced shard-3 instance** is accepted: it rejoins empty under its replica ID and
  resyncs from the leader; `ReplicaDown` fires meanwhile, and the guards (ADR-0032) hold
  scaling until it is back. Recorded in the runbook.
- **`make down-app`** needs nothing special: without protection, CloudFormation's desired 0
  terminates the instances and the groups delete.
- **The spec changes** with it: "Scale-out sequence" no longer says AWS never replaces a
  launched instance, only that it never terminates one on its own; a scenario covers the
  replacement.

## Accepted downsides

- AWS may replace a shard-3 instance that fails its status checks, without asking. The
  replica resyncs from scratch (≈ a third of the store's keys, minutes at most); the nodes
  a/b/c keep their M3 behaviour (a person rebuilds).
- Nothing in the group itself stops a person from lowering desired capacity by hand while
  shard-3 holds data; `kvscale` is the only thing meant to do it, as before.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| `UpdateAutoScalingGroup` is also denied in a later lab session (policy change) | Low | The first scale-out of each session shows it at once; fallback option 3 |
| A replacement during a migration | Low | The migration waits for a quorum of live replicas (ADR-0033); guards hold new actions while a replica is down |
| An empty replacement is chosen as a follower to commit writes before it caught up | Low | Commit needs one follower's durable LSN to reach the write (ADR-0023); an empty follower doesn't ack what it hasn't got |

## Related

- ADR-0035 (unit and execution; superseded in part), ADR-0032 (guards), ADR-0033
  (migration), ADR-0020 (promotion), ADR-0023 (resync).
