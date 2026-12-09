# ADR-0040: The coordinator's internal API on a port of its own

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept A"),
  option A. Drafted with Claude Code at her request ("Так, ADR"), from a finding of the M4
  defense notes, confirmed in the code.
- Date: 2026-12-08
- Supersedes in part ADR-0027: "the internal API needs no key, the security groups protect
  it" stays for the replicas' internal API, and becomes true for the coordinator's.

## Context

ADR-0027 left the internal API without keys: only the coordinator and the replicas were to
reach it, by security group. The M4 AI review (W5) accepted that, and moved `/metrics` to
ports of their own so the monitor never touches an API port. That holds for the replicas
(port 8081: from the coordinator's and the replicas' groups only). It doesn't hold for the
coordinator:

- `POST /internal/v1/replicas` (heartbeats), `GET /internal/v1/shards` and
  `DELETE /internal/v1/shards/{id}` are on the same mux and port (8080) as the public API
  (`internal/coordinator/coordinator.go`), without `observe`: no key, no log line, no count.
- Port 8080 is open to the whole VPC (`CoordinatorFromVpc`: the monitor and the benchmark
  client too) and to `AllowedClientCidr`, which `make up-app` sets to the laptop's public
  address. On a university or café network that address is shared by everyone behind it.

What someone there can do, without a key:

| Call | Effect |
| --- | --- |
| A heartbeat with a set's leader ID and another address | `Membership.Heartbeat` stores the address as given: the coordinator sends that set's writes and reads there until the real replica's next heartbeat (≤ 5 s), and again with every forged one. Values written by clients go to the forger; reads return what the forger answers. |
| A heartbeat for a new set ID | After start-up: a pending set appears in the cluster state. During start-up, while fewer sets than `ExpectedShards` have reported, it is taken as a **base set and put on the ring** (`Membership.setLocked`), so part of the keys map to a set that doesn't exist. |
| `DELETE /internal/v1/shards/{id}` | Drops a retired or pending set (a base set or one on the ring is refused). |
| `GET /internal/v1/shards` | Every replica's address, epoch and last record. |

Who uses these routes today: the replicas (heartbeats), `kvscale` (`Forget`, from the
laptop), and scripts that list the sets: `smoke.sh` and `smoke-replica.sh` (run on the
coordinator through SSM, so from localhost), `failure-tests.sh` and `local-migrate.sh`
(locally).

## Options

| | **A. A second listener for `/internal`** | B. A shared cluster token | C. An API key with a `replica` scope | D. Keep it, document it |
| --- | --- | --- | --- | --- |
| How | The coordinator serves `/internal/v1/*` on `:8090`, open only to the replicas' security group (and localhost). `DELETE` moves to `/v1/admin/shards/{id}` (admin scope); the list stays internal | Replicas send `X-KV-Cluster-Token` from a new secret; the coordinator compares it | Replicas get an API key (new secret) with a `replica` scope; internal routes go through `observe` | — |
| Forged heartbeat from the VPC or the laptop's address | refused by the security group | refused without the token | refused without the key | possible |
| New secrets | none | one (≈ $0.40 a month), read at every boot | one, and a key in the keys file | none |
| Who still can | anything in the replicas' security group, i.e. the replicas | anyone with the token (every replica has it) | every replica | the VPC and the laptop's network |
| Same pattern as | the replicas' port 8081 and the metrics ports (W5) | — | the public API | — |
| Work | a listener, two SG rules, the replicas' coordinator URL, `kvscale.Forget`, the scripts' URLs, contract test | token in boot, header, check, rotation story | key distribution to replicas, rotation, a scope | none |

**Option A.** It closes the hole the way the rest of the stack is closed: by port and
security group, with no secret to distribute or rotate. The heartbeat path is the only
thing replicas need; the one destructive call moves to the admin API, which already
requires a key and logs the principal. Scripts that list sets run on the coordinator
itself or locally, so they keep the internal list on `localhost:8090`.

**Runner-up: B**, if a later milestone puts replicas outside one security group (another
account or VPC), where network rules can't name them.

## If accepted

- Spec (M5 change, separate commit): an ADDED requirement "Internal API reachable only by
  replicas" with scenarios (a heartbeat to `:8080` gets 404; the public port answers the
  public API only; forgetting a set needs an admin key).
- Code: `cmd/kvnode` gets `-internal-listen` (`KV_INTERNAL_LISTEN`, default `:8090`) for
  the coordinator; `Coordinator.Handler` splits into a public and an internal handler; the
  admin route `DELETE /v1/admin/shards/{id}`; `kvscale` and `local-migrate.sh` use it;
  `smoke.sh`, `smoke-replica.sh`, `failure-tests.sh` list sets on the internal port. Tests:
  the routes on each handler, the contract tests (`api/openapi.yaml`,
  `api/internal-openapi.yaml`).
- Infra: `infra/app.yaml`, `CoordinatorInternalFromShards` (8090 from the replicas' group);
  the replicas' `KV_COORDINATOR_URL` points at `:8090` (`scripts/node-boot.sh`);
  `docker-compose.yml` the same, port 8090 not published. `make lint`.
- Docs: README, runbook, `api/` contracts, a note in `docs/m4/ai-review.md`'s W5 verdict that
  this ADR completes it.
- AWS: checked in the next lab session (the one task 8.1 needs anyway): a heartbeat from
  the monitor to 8080 and 8090 is refused, smoke passes.

## Accepted downsides

- One more port and one more listener on the coordinator, and a deploy that changes the
  replicas' coordinator URL: old replicas can't heartbeat to a new coordinator. Both come up
  together from one release, so this matters only for a hand-mixed deployment.
- Trust stays at the network: a compromised replica can still forge heartbeats for others.
  Within one sandbox account that is the same trust the replicas already have in each other
  (port 8081).
- Not tested in AWS until the next lab session.

## Related

- ADR-0027 (keys; internal API without keys), ADR-0025 and `docs/m4/ai-review.md` W5 (the
  metrics ports), ADR-0035 (kvscale on the laptop), ADR-0036 (the admin API).
