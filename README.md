# capstone-kv

A small DynamoDB-like key-value store, built over five milestones for the KSE Cloud
Architectures course (2026/27), in the AWS Academy sandbox. Course brief:
[`docs/course/capstone-brief.md`](docs/course/capstone-brief.md).

**Current milestone: M5 — preparing for production** (autoscaling, rebalancing, the ops
agent). Spec: OpenSpec change [`m5-production`](openspec/changes/m5-production/proposal.md),
built on M4's [`m4-monitoring`](openspec/changes/m4-monitoring/proposal.md), M3's
[`m3-replication`](openspec/changes/archive/2026-12-07-m3-replication/proposal.md) and M2's
[`m2-sharding`](openspec/changes/archive/2026-12-07-m2-sharding/proposal.md) (each archived after its defense). M1 is
archived in [`openspec/changes/archive/`](openspec/changes/archive/), its requirements are the
base in [`openspec/specs/`](openspec/specs/). Decisions: [`docs/adr/`](docs/adr/) (numbering starts
at 0002: ADR-0001 belonged to lab 1, outside this repo).

## What it is

```
                                      node a (AZ 1)   node b (AZ 2)   node c (AZ 4)
client ──HTTP──▶ coordinator ──▶ shard-1:  1a leader        1b              1c
                 (public subnet)  shard-2:  2a               2b leader       2c
                                  (private subnets; followers pull the leader's log)
```

- **API:** REST + JSON, [`api/openapi.yaml`](api/openapi.yaml): register a table (partition
  key, optional sort key), then CREATE (`PUT`), READ (`GET`), EXISTS (`HEAD`), DELETE on
  `/v1/tables/{table}/items/{pk}[/{sk}]`. Coordinator–shard endpoints (registration,
  storage) are in [`api/internal-openapi.yaml`](api/internal-openapi.yaml), not the public contract.
- **Coordinator:** routes each item by `table + partition key` on a consistent hashing ring
  (xxHash64, 128 virtual nodes) to a shard; writes go to the shard's leader, reads to R
  replicas in parallel (newest version wins). Replicas heartbeat every 5 s; the coordinator
  keeps each shard's leader and epoch in its own log and promotes a follower when a leader
  misses 3 heartbeats.
- **Shard = replica set of 3** (N = 3, W = 2, R = 2 by default; W = 1 with R = 3 is a
  setting). Each replica keeps keys in memory plus an append-only log on disk; records carry
  `(epoch, LSN)`, a hash link to the previous record and a checksum. Followers long-poll the
  leader's log, verify it, fsync and apply; a write commits once one follower has it on disk.
- **Versions (M4):** every record carries a hybrid logical clock stamp from its leader;
  a retry that sends its stamp back loses to any newer write (last-write-wins);
  `If-Match` / `If-None-Match: *` make writes conditional (ADR-0028).
- **API keys (M4):** every public request needs `Authorization: Bearer <key>`; scopes
  read, write, delete, admin (ADR-0027).
- **Observability (M4):** `/metrics` on a separate port of every process, JSON logs with a
  request ID, Prometheus + Alertmanager (Telegram) + Loki + Grafana on a monitor instance
  (ADRs 0025, 0026, 0029). Runbook: [`docs/m4/runbook.md`](docs/m4/runbook.md).
- **MCP server (M4):** [`cmd/kvmcp`](cmd/kvmcp/) lets AI agents read, check, create, update
  and delete items over stdio, within its key's scopes (ADR-0027).
- **Data analyst (Bonus 2):** [`cmd/kvanalyst`](cmd/kvanalyst/) answers questions about
  the data through kvmcp in read-only mode. Every claim cites the items and versions it came
  from, checked in code before it is shown. It runs on Gemini's free tier, on marked
  synthetic tables only ([`docs/bonus2/analyst.md`](docs/bonus2/analyst.md); ADRs 0042–0044,
  0048). It added a read-only route listing a partition's or a table's items,
  `GET /v1/tables/{table}/items`.
- **Read cache (Bonus 3):** the coordinator can cache read answers in memory (LRU by
  bytes, TTL 30 s), dropping a key on every write; off by default, on with `KV_CACHE_MB`
  (in AWS: `make up-app CACHE_MB=64`, ADR-0053). Measured locally: +50% throughput on
  read-mostly loads, nothing on write-heavy ones, no stale reads; in AWS +45% on workload B
  ([`docs/bonus3/benchmark.md`](docs/bonus3/benchmark.md); ADRs 0049–0051, 0053).
- **API throttling (Bonus 1):** a key can carry a quota (rate and burst; token bucket with a
  25 ms bounded delay), enforced by the coordinator: over it a request gets `429` with
  `Retry-After`, and every answer to a limited key carries `KV-Quota-*` headers.
  `kvbench` and kvmcp retry 429s with jitter; `kvbench` paces itself (`kv.ratelimit`, `auto`
  shares a quota between client processes). `ClientThrottled` alerts when a key is refused
  over 10% of the time. The wait for a token stays out of the latency SLI
  (`kv_quota_wait_seconds`, ADR-0054) ([`docs/bonus1/throttling.md`](docs/bonus1/throttling.md);
  ADRs 0045–0047, 0052, 0054).
- One Go binary for both roles, shipped as a Docker image through S3; CloudFormation stacks;
  GitHub Actions pipeline; YCSB baseline.

## Where things are

| Item | Where |
| --- | --- |
| Bonus 2: the data analyst | Change [`bonus-analyst`](openspec/changes/bonus-analyst/proposal.md); decisions [ADR-0042](docs/adr/0042-analyst-read-only-access-and-listing.md) read-only access and listing items, [0043](docs/adr/0043-analyst-answers-cite-item-versions.md) cited, checked answers, [0044](docs/adr/0044-analyst-prompt-injection.md) prompt injection, [0048](docs/adr/0048-analyst-model-and-evaluation.md) model, data use and evaluation; [how it works and how to run it](docs/bonus2/analyst.md), [AI design review](docs/bonus2/ai-review.md); code [`cmd/kvanalyst`](cmd/kvanalyst/) (its own module), listing in [`internal/coordinator/list.go`](internal/coordinator/list.go) and [`internal/shard/list.go`](internal/shard/list.go) |
| M5 decisions | [ADR-0032](docs/adr/0032-scaling-metric-and-thresholds.md) scaling metric and thresholds, [0033](docs/adr/0033-rebalancing-algorithm.md) rebalancing algorithm, [0034](docs/adr/0034-ops-agent-autonomy.md) the ops agent's autonomy, [0035](docs/adr/0035-scaling-unit-and-execution.md) capacity for the extra set, [0036](docs/adr/0036-leader-placement.md) leader placement and planned transfer, [0037](docs/adr/0037-read-trigger-after-calibration.md) no read trigger after calibration, [0038](docs/adr/0038-shard-3-capacity-calls.md) shard-3's capacity calls, [0039](docs/adr/0039-coordinator-cpu-metric.md) the coordinator's CPU metric, [0040](docs/adr/0040-coordinator-internal-api.md) the coordinator's internal API, [0041](docs/adr/0041-ops-agent-model-gemini-free-tier.md) the ops agent's model on Gemini's free tier |
| M4 decisions | [ADR-0025](docs/adr/0025-metrics-and-slis.md) metrics and SLIs, [0026](docs/adr/0026-slo-values.md) SLO values, [0027](docs/adr/0027-mcp-boundaries-and-auth.md) MCP boundaries and authorisation, [0028](docs/adr/0028-record-versions-and-lww.md) record versions and last-write-wins, [0029](docs/adr/0029-monitoring-stack-and-logs.md) monitoring stack and logs; after the AWS drills: [0030](docs/adr/0030-availability-slo-after-drills.md) availability SLO, [0031](docs/adr/0031-latency-histogram-buckets.md) latency histogram buckets |
| M3 decisions | [ADR-0020](docs/adr/0020-replication-model-and-placement.md) replication model, placement and leader changes, [0021](docs/adr/0021-n-w-r-values.md) N / W / R, [0022](docs/adr/0022-log-structure-and-ordering.md) log structure and ordering, [0023](docs/adr/0023-replica-sync.md) replica sync and rejoin |
| M2 decisions | [ADR-0009](docs/adr/0009-runtime-and-delivery.md) runtime and delivery, [0010](docs/adr/0010-api-protocol.md) API, [0011](docs/adr/0011-hash-and-virtual-nodes.md) hash and virtual nodes, [0012](docs/adr/0012-partition-key-strategy.md) partition key, [0013](docs/adr/0013-shard-storage-and-membership.md) storage and membership, [0014](docs/adr/0014-app-infrastructure.md) app infrastructure, [0015](docs/adr/0015-ci-cd-pipeline.md) CI/CD, [0016](docs/adr/0016-benchmark.md) benchmark; after the AI review: [0017](docs/adr/0017-pinned-ami.md) pinned AMI, [0018](docs/adr/0018-log-damage-and-failed-writes.md) damaged logs and failed writes |
| Bonus 1: API throttling | Change [`bonus-throttling`](openspec/changes/bonus-throttling/proposal.md); decisions [ADR-0045](docs/adr/0045-throttling-algorithm.md) the algorithm, [0046](docs/adr/0046-per-key-quotas-on-the-coordinator.md) per-key quotas on the coordinator, [0047](docs/adr/0047-clients-sharing-a-quota.md) clients sharing a quota, [0052](docs/adr/0052-throttling-after-ai-review.md) after the AI review, [0054](docs/adr/0054-latency-sli-without-quota-wait.md) the token wait out of the latency SLI; [measurements, local and AWS](docs/bonus1/throttling.md) ([evidence](docs/bonus1/evidence/)), [AI design review](docs/bonus1/ai-review.md); code [`internal/quota`](internal/quota/), its use in [`internal/coordinator/observe.go`](internal/coordinator/observe.go), client pacing in [`bench/capstonekv/pace.go`](bench/capstonekv/pace.go), kvmcp's retries in [`cmd/kvmcp/tools.go`](cmd/kvmcp/tools.go); [`scripts/throttle-bench.sh`](scripts/throttle-bench.sh), [`scripts/throttle-aws.sh`](scripts/throttle-aws.sh), [`scripts/throttle-rows.py`](scripts/throttle-rows.py); runbook section "ClientThrottled" in [`docs/m4/runbook.md`](docs/m4/runbook.md) |
| Bonus 3: the read cache | Change [`bonus-cache`](openspec/changes/bonus-cache/proposal.md); decisions [ADR-0049](docs/adr/0049-coordinator-read-cache.md) a read cache in the coordinator, [0050](docs/adr/0050-cache-invalidation-and-races.md) invalidation and races, [0051](docs/adr/0051-read-cache-after-ai-review.md) after the AI review, [0053](docs/adr/0053-cache-size-template-parameter.md) the cache size as a template parameter for the AWS run; [benchmark and failure tests](docs/bonus3/benchmark.md) ([evidence](docs/bonus3/evidence/)), [control questions](docs/bonus3/control-questions.md), [AI design review](docs/bonus3/ai-review.md); code [`internal/cache`](internal/cache/cache.go), its use in [`internal/coordinator/coordinator.go`](internal/coordinator/coordinator.go); [`scripts/cache-bench.sh`](scripts/cache-bench.sh), [`scripts/cache-failure-tests.sh`](scripts/cache-failure-tests.sh), [`bench/stalecheck`](bench/stalecheck/main.go); runbook section "Read cache" in [`docs/m4/runbook.md`](docs/m4/runbook.md) |
| Code | [`cmd/kvnode`](cmd/kvnode/main.go), [`internal/`](internal/) (`ring`, `store`, `shard` with [`replica.go`](internal/shard/replica.go), `coordinator` with [`membership.go`](internal/coordinator/membership.go), `metrics`, `auth`), [`cmd/kvmcp`](cmd/kvmcp/) (MCP server, its own module), [`cmd/kvscale`](cmd/kvscale/main.go) and `internal/scale` (autoscaling executor), [`cmd/kvops`](cmd/kvops/) (ops agent, its own module) and `internal/ops`, [`bench/`](bench/) (go-ycsb binding) |
| Monitoring | [`monitoring/`](monitoring/): Prometheus config, [alert rules](monitoring/rules.yml) and their tests, Alertmanager, probe, Loki, Alloy, [dashboard](monitoring/grafana/dashboards/capstone-kv.json); [runbook](docs/m4/runbook.md) |
| Infrastructure | [`infra/network.yaml`](infra/network.yaml) (M1), [`infra/artifacts.yaml`](infra/artifacts.yaml), [`infra/app.yaml`](infra/app.yaml), [`Makefile`](Makefile) |
| Pipeline | [`.github/workflows/ci-cd.yml`](.github/workflows/ci-cd.yml), [`benchmark.yml`](.github/workflows/benchmark.yml); runs in [`docs/m2/pipeline.md`](docs/m2/pipeline.md) |
| M5 evidence and prep | [rebalancing sizes](docs/m5/rebalancing.md), [local autoscaling run](docs/m5/autoscaling-local.md), [ops agent](docs/m5/ops-agent.md) (demo transcript), [its evaluation on Gemini](docs/m5/ops-eval-gemini.txt), [lab sessions 1–5](docs/m5/evidence/), [control questions](docs/m5/control-questions.md), [AI design review](docs/m5/ai-review.md), [notes for the code review](docs/m5/review-notes.md) |
| M4 defense prep | [AI design review](docs/m4/ai-review.md) |
| M3 evidence | [local failure tests](docs/m3/evidence/local-docker.txt), [AWS sessions](docs/m3/evidence/aws-deploy.txt), [benchmark vs M2](docs/m3/benchmark.md), [spend](docs/m3/cost.md) |
| M3 defense prep | [control questions](docs/m3/control-questions.md), [AI design review](docs/m3/ai-review.md) |
| M2 evidence | [ring distribution](docs/m2/ring-distribution.md), [benchmark baseline](docs/m2/benchmark.md), [local Docker run](docs/m2/evidence/local-docker.txt), [first AWS deploy](docs/m2/evidence/aws-deploy.txt), [actual spend](docs/m2/cost.md) |
| M2 defense prep | [control questions](docs/m2/control-questions.md), [AI design review](docs/m2/ai-review.md) |
| M1 | [`docs/m1/`](docs/m1/): LabRole dissection, IAM template, quotas, budget, recreate log |

## Prerequisites

- Go 1.24, Docker, `make`.
- For AWS: an AWS Academy lab session. Start the lab, open **AWS Details → AWS CLI: Show**,
  put the block under `[academy]` in `~/.aws/credentials` (`region = us-east-1` under
  `[profile academy]` in `~/.aws/config`). Credentials expire with each 3-hour session.
- AWS CLI and `cfn-lint`: from PATH, or in the repo's git-ignored virtualenv, which the
  Makefile picks up by itself:
  ```bash
  python3 -m venv .venv && .venv/bin/pip install cfn-lint awscli
  ```

## Run it locally

```bash
make test         # go vet + all tests (unit, contract test against openapi.yaml, ring distribution)
make local-up     # API keys in secrets/ (once), then coordinator + 2 shards x 3 replicas + monitoring
make smoke        # create table, put, read, exists, delete against http://localhost:8080, with the ops key
make local-down   # data stays in named volumes; `docker compose down -v` wipes it
```

The API needs a key from M4 on (`make keys` puts them in the git-ignored `secrets/`: `ops`
with every scope, `probe` read-only, `mcp` read+write, `mcp-delete` with delete too):

```bash
KEY=$(cat secrets/ops.key)
curl -H "Authorization: Bearer $KEY" localhost:8080/v1/tables
```

Monitoring (same configuration as in AWS): Grafana http://localhost:3000 (dashboard
"capstone-kv"), Prometheus http://localhost:9090, Alertmanager http://localhost:9093. Alerts go
to Telegram when `secrets/telegram/telegram_token` and `telegram_chat_id` exist (a bot from
@BotFather), otherwise only to the UIs. `make monitoring-check` runs the alert rules' tests;
`make grafana-check` checks Grafana's data sources and dashboard.

MCP server, for Claude Code (or any MCP client) against the local cluster:

```bash
claude mcp add capstone-kv -- "$PWD/scripts/kvmcp-local.sh"
```

The script builds `kvmcp` if needed and reads the key from `secrets/mcp.key` at start, so
the key never lands in Claude Code's configuration; `KV_KEY_FILE=secrets/mcp-delete.key`
gives the agent delete too. A session with it: [`docs/m4/evidence/mcp-demo.md`](docs/m4/evidence/mcp-demo.md).

Replication by hand (replica health on `127.0.0.1:8111-8113` for shard-1, `8121-8123` for
shard-2):

```bash
curl localhost:8090/internal/v1/shards     # leader, epoch, each replica's last (epoch, LSN): internal port (ADR-0040)
curl 127.0.0.1:8112/health                 # one replica: role, epoch, last LSN, lag, commit wait
curl 127.0.0.1:8112/health/ready           # M5: 200 once it knows its leader, else 503 + reason
curl localhost:8080/version                # M5: commit, build time, Go version, role (any node)
curl -X POST localhost:8080/v1/admin/shards/shard-1/leader -H "Authorization: Bearer $(cat secrets/ops.key)" \
     -d '{"to":"1b"}'                      # M5: planned leader transfer (ADR-0036), admin key
docker compose stop r1c                    # a follower down: puts and reads still work
docker compose start r1c                   # it pulls what it missed
make rebuild-replica R=1b                  # wipe a replica and resync it from the leader
scripts/smoke-replica.sh http://localhost:8080 pick   # a replica that is no leader
```

All failure scenarios of the M3 specs (follower down, both down, leader replaced, former
leader returns, broken hash link, rebuild, coordinator restart, balanced reads) and M4's
late retry, on a fresh cluster:

```bash
docker compose down -v && make local-up && KV_API_KEY=$(cat secrets/ops.key) scripts/failure-tests.sh
```

By hand:

```bash
A="Authorization: Bearer $(cat secrets/ops.key)"
curl -H "$A" -X POST localhost:8080/v1/tables -d '{"name":"users","partitionKey":"userId"}'
curl -H "$A" -X PUT  localhost:8080/v1/tables/users/items/u1 -d '{"name":"Ira"}'
curl -H "$A" -i      localhost:8080/v1/tables/users/items/u1      # ETag = the version
curl -H "$A" -I      localhost:8080/v1/tables/users/items/u1      # EXISTS
curl -H "$A" -X PUT  -H 'If-None-Match: *' localhost:8080/v1/tables/users/items/u1 -d '{}'   # 412: exists
curl -H "$A" -X DELETE localhost:8080/v1/tables/users/items/u1
curl         localhost:8090/internal/v1/shards            # ring membership (no key: internal port 8090, ADR-0040)
```

Rebalancing (M5, ADR-0033): the third replica set `r3a`–`r3c` is a Compose profile that
`make local-up` doesn't start. `local-join` starts it, waits until it serves, migrates its
keys in and prints each set's keys and log size before and after, with a write verifier
running throughout; `local-leave` moves them back out, stops and forgets it. Only shard-3 can
leave: the two base sets are never removed (`409`).

```bash
make local-seed N=20000           # data to move
make local-join                   # shard-3 joins: sizes before/after, verifier result
make local-leave                  # shard-3 leaves
curl -H "Authorization: Bearer $(cat secrets/ops.key)" localhost:8080/v1/admin/cluster   # sets, ring, migration
```

The ops agent (M5, ADR-0034) proposes, a person approves, kvscale executes. It calls a
model: by default Gemini's free tier (`gemini-3.5-flash-lite`, key in the git-ignored
`secrets/gemini.key`, ADR-0041), or Anthropic with `PROVIDER=anthropic` (billed). The free
tier sometimes answers 503 "high demand": run it again. Steps and the demo transcript in
[`docs/m5/ops-agent.md`](docs/m5/ops-agent.md).

```bash
make ops-key                      # a key with only the status scope, for the agent
make autoscale-local AUTOSCALE=no # kvscale: executes approved proposals, scales nothing itself
make ops-agent                    # one run in its container (no AWS credentials, no admin key)
make ops-approve ID=p-...         # the gate, on the host: shows the proposal, asks for yes
make ops-eval                     # the evaluation set's pass rate (6/6 on 2026-12-08)
make ops-models                   # the Gemini models the key can use
```

## Deploy to AWS

Normally the pipeline does it: a push to `main` runs tests, builds the release (named by the
commit), deploys the stacks through change sets and smoke-tests the result. The same steps
by hand:

```bash
make whoami        # assumed-role/voclabs/...
make up            # network stack (M1), if it isn't there
make up-artifacts  # S3 bucket for releases (once)
make release       # build the image of the current commit and upload it
make up-app        # coordinator + 3 nodes (2 shards x 3 replicas) running that release; W=1 for the async variant
make smoke-aws     # smoke test on the coordinator through SSM
make smoke-replica # stops a follower-only node, checks puts still commit, starts it again
make app-url       # coordinator URL (reachable from your IP only)
make down-app      # at the end of every lab session: instances cost money
```

M4 adds, once per lab account: `make secrets` (API keys, probe key, Telegram bot and Grafana
password from `secrets/` into Secrets Manager; the coordinator won't start without them) and
`make monitoring-images` (the Alloy image for the private nodes). Then
`make up-app MONITORING=true` adds the monitor; `make grafana` opens its Grafana on
http://localhost:3000 through SSM port forwarding (needs the AWS CLI's Session Manager
plugin), and `make grafana-check` in another terminal checks it. `make rotate-keys` reloads
changed keys without a restart.

### Autoscaling (M5)

The executor `cmd/kvscale` (ADR-0032, ADR-0035, ADR-0037, ADR-0038) adds the replica set
shard-3 when a shard's write p99 is over 50 ms, confirmed by its leader's own latency, at
>= 100 requests/s (reads don't scale: on reads the coordinator saturates first, reported as
`CoordinatorBound`), and removes it when every shard has stayed below for 10
minutes and the load has dropped under half of what it was at the scale-out. It never acts
while a replica is down, a migration or a write hold runs, or within 10 minutes of the last
change; it keeps 2-3 replica sets. Each step and each blocked decision is a JSON line on its
output and a message in the alert chat.

It runs **in your terminal, with your lab credentials**, for the length of a session:
nothing in the sandbox can hold the credentials to change capacity, so with the laptop off
there is no autoscaling (a production setup would give the executor its own role).

```bash
make prometheus      # terminal 1: the monitor's Prometheus on localhost:9090
make alertmanager    # terminal 2: its Alertmanager on localhost:9093
make autoscale       # terminal 3: the executor (DRY_RUN=yes prints what it would do)
```

Locally, `make local-up`, then `make autoscale-local` starts and stops the Compose services
`r3a`–`r3c` instead of the Auto Scaling groups; `scripts/local-load.sh 64 600` gives it load.
`make up-app` refuses to run while shard-3 has instances (a stack update must not cut a
replica set off without moving its keys); scale in first, or `SCALED_OK=yes`.

Rollback: run the **ci-cd** workflow by hand with an earlier release SHA, or
`make up-app VERSION=<sha>` (then `make smoke-aws VERSION=<sha>`).

The AMI is fixed per stack (ADR-0017): a new stack gets the current Amazon Linux 2023
image, updates keep it. Upgrading replaces every instance and the replicas' data:
`make up-app IMAGE_ID=ami-...`, only on purpose.

## Verify it

| Check | How |
| --- | --- |
| Code and contract | `make test` (CI runs it on every push) |
| Templates | `make lint`; `make verify` (no internet route in private subnets); `make drift` |
| Deployed app | `make smoke-aws`: the coordinator and all 6 replicas report the release that was meant to be deployed, then all four operations; `make smoke-replica`: the same with one follower of each shard stopped |
| Replication and failures | `scripts/failure-tests.sh` on compose, output in [`docs/m3/evidence/local-docker.txt`](docs/m3/evidence/local-docker.txt); in AWS [`docs/m3/evidence/aws-deploy.txt`](docs/m3/evidence/aws-deploy.txt) (follower down, catch-up). Log records, hash chain, truncation: `go test ./internal/store/` |
| M2 behaviour on failure | [`docs/m2/evidence/local-docker.txt`](docs/m2/evidence/local-docker.txt): shard restart replays its log; a stopped shard's keys answer 503, the rest keep working; coordinator restart waits for the shards (`/health` is 503 until then). Damaged logs and failed writes: `go test ./internal/store/` (ADR-0018) |
| Performance | `make up-app BENCH=true && make bench-aws && make down-app`, or the **benchmark** workflow; variants: `make up-app BENCH=true W=1` then `make bench-aws WORKLOADS=a LABEL=w1`; M5 profiles: `make bench-profile LOAD=calibrate\|gradual\|spike\|sustained LOW=<ops/s> HIGH=<ops/s>` with `make autoscale` running |
| Monitoring | `make monitoring-check` (alert rule tests); the drills in [`docs/m4/runbook.md`](docs/m4/runbook.md): stop a node, see `NodeDown` in Telegram and on the dashboard |
| Rebalancing | `make local-join` / `make local-leave`: sizes before and after, 0 lost writes; results in [`docs/m5/rebalancing.md`](docs/m5/rebalancing.md); `go test ./internal/coordinator/ -run Migration` (`KV_MIGRATION_KEYS=100000` for the large run) |
| Autoscaling | `go test ./internal/scale/` (the decision table, the AWS CLI calls); `make monitoring-check` (scale-out/in alerts); a whole cycle on compose in [`docs/m5/autoscaling-local.md`](docs/m5/autoscaling-local.md) |
| Health and version | `/health` (live), `/health/ready` (503 + reason until a replica knows its leader, or the coordinator its sets), `/version` on every process |
| Ops agent | `(cd cmd/kvops && go test ./...)` (loop with a fake model, evaluation set loads); `make ops-eval` (calls the model: Gemini's free tier by default, billed with `PROVIDER=anthropic`) |
| API throttling (Bonus 1) | `go test ./internal/quota/ ./internal/auth/`; `go test ./internal/coordinator/ -run 'Quota\|JustOver\|Throttled\|TooMany\|Refused'`; `(cd bench && go test ./capstonekv/)`; local runs `bash scripts/throttle-bench.sh <runs>`; results in [`docs/bonus1/throttling.md`](docs/bonus1/throttling.md) |
| Data analyst (Bonus 2) | `(cd cmd/kvanalyst && go test ./...)`; `make ask Q="..."`, `make analyst-eval` (Gemini's free tier); evaluation in [`docs/bonus2/eval.txt`](docs/bonus2/eval.txt), demo in [`docs/bonus2/demo.md`](docs/bonus2/demo.md) |
| Read cache (Bonus 3) | `go test ./internal/cache/ ./internal/coordinator/` (`cache_test.go`); `bash scripts/cache-bench.sh`, `bash scripts/cache-failure-tests.sh`; results in [`docs/bonus3/benchmark.md`](docs/bonus3/benchmark.md) |
| Versions, keys, MCP | `go test ./internal/store/ ./internal/shard/ ./internal/auth/ ./internal/coordinator/`; `(cd cmd/kvmcp && go test ./...)` |

The scenarios each check must satisfy are in the
[M2 specs](openspec/changes/archive/2026-12-07-m2-sharding/specs/) and the
[M3 specs](openspec/changes/archive/2026-12-07-m3-replication/specs/), archived and merged into
[`openspec/specs/`](openspec/specs/), and in the [M4](openspec/changes/m4-monitoring/specs/),
[M5](openspec/changes/m5-production/specs/) and bonus specs
([1](openspec/changes/bonus-throttling/specs/), [2](openspec/changes/bonus-analyst/specs/),
[3](openspec/changes/bonus-cache/specs/)), which stay in their changes until each is archived
after its defense.

## What changed since M4

- **Rebalancing (ADR-0033):** replica sets have states (pending, active, leaving,
  retired); a migration copies a snapshot at the commit point, then the committed tail of
  the moving keys only, then cuts over per source behind a replicated freeze record and a
  write hold of at most 2 s on those keys; then purge. Progress is persisted and resumes after
  a coordinator restart. Record format 3 (freeze, unfreeze, purge records). Only the extra
  set shard-3 can leave.
- **Autoscaling (ADR-0032, ADR-0035):** `cmd/kvscale` on the laptop with lab credentials;
  scale-out on write p99 (50 ms, confirmed on the leader) at ≥ 100 req/s; scale-in after
  10 min below and the load under half of the scale-out load; guards; shard-3 as three
  single-subnet Auto Scaling groups (max 1) sized with `update-auto-scaling-group`; after
  lab session 1 no read trigger (ADR-0037) and no scale-in protection (ADR-0038). New bucket edge 12 ms;
  recording rules and alerts `ScaleOutDue`, `ScaleInLatencyOk`, `CoordinatorBound`,
  `LeadersColocated`, `MigrationStalled`; Prometheus finds replicas through the coordinator's
  `/sd` (http_sd).
- **Leaders (ADR-0036):** a node with no leader gets the next one; planned leader transfer
  (`POST /v1/admin/shards/{id}/leader`), fenced, only on request.
- **Health:** `/health/ready` and `/version` (commit, build time, Go version) on every
  process; replicas answer health while they replay their log.
- **Ops agent (ADR-0034):** `cmd/kvops`, its own Go module: read-only tools, one proposal
  per run, deterministic checks, a person approves on the host, kvscale executes after its
  guards; an evaluation set of six recorded situations. The model is chosen per run
  (ADR-0041): Gemini's free tier by default, 6/6 on the evaluation set; in AWS (session 5)
  it proposed the leader transfer that kvscale executed after approval.
- **Infrastructure:** coordinator t3.medium; ports 8083/9183; monitor root volume 30 GB;
  Loki keeps 12 h; `make up-app` refuses while shard-3 has instances.
- **Internal API (ADR-0040):** the coordinator's heartbeat and set-list routes on port 8090,
  open to the replicas' security group only, no longer on the public port 8080; forgetting a
  set is `DELETE /v1/admin/shards/{id}` with the admin scope.

## What changed in M4 (since M3)

- **Metrics:** `/metrics` on its own port (coordinator 9180, replicas 9181/9182) on every
  process; SLIs are availability and p99 per shard at the coordinator, plus a probe from
  the monitor (ADR-0025); SLOs 99% per hour (ADR-0030), read p99 15 ms, write p99 60 ms (ADR-0026).
- **Logs:** JSON lines with the request ID, the key's name, and the LSN of each write.
- **Monitoring:** `monitoring/` (Prometheus, alerts with tests, Alertmanager to Telegram,
  Loki, Alloy, Grafana), in docker compose and on an optional monitor instance (ADR-0029).
- **Record format 2:** an 8-byte HLC stamp per record; format 1 logs are still read.
- **API:** keys with scopes (401/403), `X-Request-ID`, `X-KV-Timestamp` and `ETag` on
  answers, `X-KV-Superseded`, `If-Match` and `If-None-Match: *` (412) (ADRs 0027, 0028).
- **MCP server:** `cmd/kvmcp`, its own Go module.
- **Infrastructure:** `Monitoring` parameter, the monitor instance and its security group;
  metrics ports open to the monitor only; key hashes read from Secrets Manager at boot.

## What changed in M3 (since M2)

- **Replication:** every shard is a replica set of 3, one replica per AZ; 3 shard nodes each
  run one replica of each shard (two containers, ports 8081 and 8082). Single leader per
  shard, followers pull its log (ADR-0020, 0023).
- **New log record format:** a format-version byte, epoch, LSN, hash link and a checksum
  over the whole record (ADR-0022). M3 doesn't read M2 logs (it reports an unknown format
  version); M3 stacks start empty.
- **Coordinator:** membership per replica, leader and epoch persisted, automatic promotion,
  writes to the leader, quorum reads (ADR-0020, 0021).
- **API:** public API unchanged except a new **504** on writes ("not committed, outcome
  unknown"); `/health` reports 503/504 counts. Internal API: replica heartbeats, the log
  endpoint, version headers ([`api/internal-openapi.yaml`](api/internal-openapi.yaml)).
- **Infrastructure:** `infra/app.yaml` has NodeA/B/C instead of Shard1/Shard2 and a `W`
  parameter; the coordinator's two ingress rules are separate resources and the client
  range is optional.
- **Pipeline:** a second smoke step stops a follower-only node (`make smoke-replica`).
- **Results:** workload A 1,545 ops/s with W = 2 (−14% vs M2), 1,728 with W = 1; one
  follower per shard down costs ~1% and no errors ([`docs/m3/benchmark.md`](docs/m3/benchmark.md)).

## What changed in M2 (since M1)

- **New:** the store itself: API contract, coordinator, shards, consistent hashing ring,
  durable shard storage, one Docker image for both roles.
- **New stacks:** `velmakina-kv-artifacts` (S3, long-lived) and `velmakina-kv-app`
  (coordinator, 2 shards, security groups, optional benchmark client). They import the M1
  network's exports; the network stack itself is unchanged.
- **New:** a CI/CD pipeline (GitHub Actions) and a separate benchmark workflow; the
  repository is public at https://github.com/iravelmakina/capstone-kv.
- **Changed:** the Makefile deploys any stack with parameters, `make down` deletes the app
  before the network, and tools can come from `.venv/`.
- **Results:** YCSB baseline A 1,804 ops/s, B 6,891 ops/s (2 shards, t3.small).

## How this repo is worked on

Spec before code: every milestone starts with an OpenSpec change and ADRs, committed before
any template or code. AI assistance (Claude Code) is logged in
[`AGENT_WORKLOG.md`](AGENT_WORKLOG.md).
