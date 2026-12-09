# Runbook: capstone-kv alerts

> Written by Claude Code for M4 (task 9.1); the author reviews it. One section per alert in
> `monitoring/rules.yml`. Where to look: Grafana (dashboard "capstone-kv"), Loki through
> Grafana's Explore view, `GET /internal/v1/shards` on the coordinator's internal port 8090
> (on its own host; ADR-0040), or `GET /v1/admin/cluster` with a key from anywhere.

## Getting there

| | Locally (docker compose) | In AWS |
| --- | --- | --- |
| Grafana | http://localhost:3000 | `make grafana` (SSM port forwarding), then http://localhost:3000 |
| Prometheus, Alertmanager | http://localhost:9090, :9093 | `make prometheus` (same way) |
| Replica sets | `curl localhost:8090/internal/v1/shards` | on the coordinator through SSM (port 8090 admits only the replicas, ADR-0040); from the laptop, `GET /v1/admin/cluster` with the ops key |
| Logs of one request | dashboard panel "Logs of one request", type the request ID | the same |
| Telegram | the chat the bot writes to (`secrets/telegram/`) | the same bot, from `velmakina-kv/monitoring` |

Detection time for a node stop, as designed: 15 s of missed heartbeats, ≤ 5 s to the next
scrape, ≤ 5 s to the next rule evaluation, 5 s `group_wait`: about 30 s, plus delivery.
Measured in AWS: 17–20 s to firing (`docs/m4/evidence/aws-deploy.txt`, D1, D2, D1', D'').
Likely why it's shorter: the 15 s count from the last heartbeat, which came 0–5 s before
the stop, and the scrape and evaluation waits are often shorter than their 5 s maximum.

## CoordinatorDown (critical)

**Means:** the probe from the monitor fails, or the coordinator's metrics port doesn't
answer. Every request fails: the coordinator is the only entry point (ADR-0020).
**Check:** `docker ps` on the coordinator (SSM), its logs (`docker logs kv-coordinator`);
whether the API key file loaded ("load API keys" at start: the coordinator refuses to
start without it). A 401 from the probe means the probe key is wrong, not that the store is
down.
**Do:** `docker start kv-coordinator` (it restarts by itself after a crash). If the keys
file is missing: `make rotate-keys`, then start it. Leaders and epochs survive a restart
(they are in its own log).

## NodeDown (critical)

**Means:** every replica on one node is silent: the instance, or Docker on it, is down. That
is one replica of each shard (ADR-0020); reads and writes keep working on the other two.
**Check:** the instance's state (`aws ec2 describe-instances`); "Replicas up" and "Leader
epoch" on the dashboard: if one of its replicas was a leader, a promotion follows within
about 20 s.
**Do:** start the instance (`aws ec2 start-instances`). Its replicas pull what they missed
and catch up on their own; watch "Replication lag" go back to 0. A second node down before
then makes the shards read-only or unavailable: don't stop two.

## ReplicaDown (warning)

**Means:** one replica is silent while others on its node are up: its container stopped or
is restarting.
**Check:** `docker ps -a` on the node; the replica's last log lines in Loki
(`{container="kv-1b"}`). A replica whose log is damaged in the middle refuses to start
(ADR-0018): its log says so.
**Do:** a crash restarts by itself. A damaged log: rebuild the replica from its leader
(`make rebuild-replica` locally; in AWS remove its data folder and restart the container).

## ShardWithoutLeader (critical)

**Means:** a shard's leader is down and no follower has been promoted for 30 s. Promotion
needs both followers to answer (ADR-0020), so one follower is also down or unreachable.
Writes to that shard get 503; reads too if fewer than 2 replicas are live.
**Check:** `GET /internal/v1/shards`: which replicas are available, their last LSNs.
**Do:** bring back any replica of that shard: with two live replicas and the old leader
silent, the coordinator promotes the more up-to-date one. Never force a promotion by hand:
that is how committed writes get lost.

## ScaleOutDue (info, M5)

**Means:** a shard's write p99 at the coordinator has been above 50 ms for 3 minutes at
>= 100 requests/s, and its leader's own write p99 is above 40 ms, so the time is spent in
the shard (ADR-0032). Reads don't scale: on reads the coordinator saturates before the
replicas slow down (ADR-0037); slow reads show as `CoordinatorBound`.
**Check:** the executor's log (`make autoscale`): it either started a scale-out or names the
guard that blocked it (a replica down, a migration or hold, the cooldown, the upper bound).
**Do:** nothing while the executor runs. With it off, the ops agent proposes `scale_up`.
If the executor reports "blocked: upper bound" (also in the chat), the store has its 3 sets
and still can't keep up (lab session 4, 1,500 ops/s for 30 minutes): there's no fourth set
(ADR-0035, the lab's 9-instance limit). Lower the load at its source, or accept the latency
and watch the error budget; bigger instances need a redeploy with another type.

## CoordinatorBound (info, M5)

**Means:** requests are slow at the coordinator but not in the shard, so a new replica set
wouldn't help (ADR-0037). Label `cause`: `write` (coordinator write p99 > 50 ms, leader
<= 40 ms), `read` (coordinator read p99 > 12 ms, every replica <= 8 ms) or `cpu` (the
coordinator using over 85% of its CPUs, ADR-0039). Lab session 1 showed the read case under
workload B: the coordinator at 99% CPU, the replicas at 4 ms.
**Check:** `rate(process_cpu_seconds_total{job="coordinator"}[2m]) / go_gomaxprocs` (the
same as EC2's CPUUtilization; it runs in unlimited credit mode), `go_goroutines`, its log
volume.
**Do:** reduce load; the coordinator can't grow beyond t3.medium in the lab (ADR-0035), so
the ceiling is what it is. Never scale out for it.

## MigrationStalled (info, M5)

**Means:** a migration (a replica set joining or leaving the ring, ADR-0033) has copied,
scanned or switched nothing for 5 minutes.
**Check:** `GET /v1/admin/migrations/current` (phase, per-source progress) and the
coordinator's log lines starting `migration`: an unreachable target or source leader, or a
cutover that keeps missing its 2 s deadline.
**Do:** fix the unreachable set (it is usually a replica or node alert too). Before any
source has cut over, `DELETE /v1/admin/migrations/current` aborts it (or the ops agent
proposes `abort_migration`); after a cutover it can only finish.

## LeadersColocated (info, M5)

**Means:** for 2 minutes a node has led two or more shards while one of those shards has a
live follower on a node that leads nothing (ADR-0036). Nothing is broken, but losing that
node would stop two shards' writes at once (M4 drill D2: ≈ 0.93% of an hour's requests).
**Check:** `kv_node_leaders` per node; `GET /internal/v1/shards` for leaders and addresses.
**Do:** nothing moves on its own. Let the ops agent propose a `transfer_leader` and approve
it, or call `POST /v1/admin/shards/{id}/leader` yourself (M5 task 4.2). Not during a
migration or a node failure.

## ScrapeFailing (warning)

**Means:** Prometheus can't reach a replica's metrics port, though the coordinator may still
see it.
**Check:** the target's state in Prometheus (Status → Targets); the security group allows
the monitor on 9181/9182 only.
**Do:** fix the target or the security group; the replica's own health is in ReplicaDown.

## MetricsMissing (critical)

**Means:** the coordinator answers but reports no replicas at all: none has sent a
heartbeat since it started.
**Check:** the replicas' logs for "heartbeat to … failed"; the coordinator's address they
use (`KV_COORDINATOR_URL`); the security groups between them.
**Do:** fix the address or the network; the replicas report within 5 s.

## ReadLatencyHigh / WriteLatencyHigh (warning)

**Means:** a shard's read p99 above 15 ms (write above 60 ms) for 5 minutes, with at least
one request a second.
**Check:** "Replica latency p99": one slow replica or all of them? "Commit wait p99" for
writes: a slow follower fsync. CPU credits of the nodes (EC2 metrics): a t3 at 0 credits
without `unlimited` would throttle (ours are `unlimited`). A follower down makes reads pair
the other two (no rotation).
**Do:** one slow replica: restart its container or move it; all slow: the load is above
what the benchmark measured (ADR-0026), which is M5's autoscaling question.

## ReplicationLagHigh (warning)

**Means:** a follower hasn't held its leader's last record for over 10 s, measured on the
leader.
**Check:** is the follower up (ReplicaDown)? Its log for pull errors ("pull from … status
409/5xx", "broken chain", "cutting back").
**Do:** a stopped follower catches up when started. A follower that keeps failing on a
broken hash chain needs a rebuild from the leader.

## WritesNotCommitted (warning)

**Means:** a shard answers writes with 504: the leader stores them but no follower confirms
within 2 s. Their outcome is unknown, not failed (ADR-0021).
**Check:** both followers of that shard: down, lagging, or cut off from the leader.
**Do:** bring a follower back; the timed-out writes commit when it pulls them. Clients that
retry must send back the stamp from the 504 (`X-KV-Timestamp`), so a retry can't overwrite
a newer write (ADR-0028).

## ErrorBudgetFastBurn (critical) / ErrorBudgetSpent (warning)

**Means:** more than 10% of requests fail (5xx) over both 5 minutes and 1 minute: at that
rate the hour's 1% budget is gone in about 6 minutes. "Spent": over 1% failed in the last
hour. Both fire only at ≥ 1 request/s; at idle, look at the cause alerts.
**Check:** "Errors by status": 503 (no leader, too few replicas) or 504 (commits timing
out)? Then the matching alert above.
**Do:** as for that alert. Losing a node that holds both leaders cost ≈ 0.93% of an hour
of workload A in the AWS drill (ADR-0030): one per hour fits the SLO, a second breaks it.
Check `kv_shard_leader_epoch`: if both leaders sit on one node, that node is the risk.

## ClientThrottled (info, Bonus 1)

**Means:** for 5 minutes more than 10% of one key's requests got 429, over 5 minutes and
in the last minute too, at 1 request/s or more: a client sends more than its key's quota
(ADR-0046, ADR-0052). The store is fine. The 429s are answered by the coordinator before
any replica is asked, and the SLI and the budget alerts leave them out. A short burst
doesn't fire it (the 1-minute window ends it).
**Check, which client:** the alert's `principal` is the key's name; who holds that key is
in `scripts/new-api-keys.sh` (`tenant-a`, `tenant-b`, `mcp`, `mcp-delete`). On the dashboard:
- "Quota use per key": accepted requests against `kv_quota_rate`. Flat at the quota: the
  client wants more than it may have.
- "Client instances per key": more processes than you expect share the quota, each
  getting a smaller share.
- "Refused share of paced requests": near 0 means the clients that pace themselves
  (`kvbench` in `auto`) are fine and the 429s come from one that doesn't pace.
- Loki: `{container=~".*coordinator.*"} | json | msg="throttled"` gives one line per key
  per 10 s with its `count`. A 429 has no request line of its own.
- "Token wait p99 per key": the time admitted requests of the key waited for a token, up
  to 25 ms. It is kept out of the latency SLI and the latency alerts (ADR-0054), so a client
  at its quota can see that much more than the shard latency panels show. A request that
  waited has `quota_wait_ms` on its log line; its `duration_ms` is the whole time.

**Do:**
- **The client is wrong** (a loop, no pacing, retries without waiting): fix the client.
  `kvbench` paces with `-p kv.ratelimit=auto`; every client should retry a 429 after
  `retryAfterMs` plus jitter, at most a few times.
- **The quota is too low:** raise it in the keys file. Every key with that name must carry
  the same quota, or the whole file is refused. The new rate applies from the key's next
  request, its tokens kept up to the new burst, with no restart. An invalid file is logged
  ("api keys file invalid; keeping the loaded keys") and the old quotas stay.
  - **Locally:** edit `secrets/api-keys.json` in place: `cp`, not `mv`, because the
    coordinator's single-file mount keeps showing the old file after an `mv` until the
    container restarts. The coordinator reloads within 5 s.
    ```
    jq '(.[] | select(.name=="tenant-a") | .quota) = {"rate":200,"burst":100}' \
      secrets/api-keys.json > secrets/api-keys.json.new
    cp secrets/api-keys.json.new secrets/api-keys.json && rm secrets/api-keys.json.new
    ```
  - **In AWS:** the same edit, then `make secrets` and `make rotate-keys` (AWS writes: in a
    lab session, with the author's approval). The instance mounts the keys directory, so
    `rotate-keys`' `mv` is fine there. The coordinator reloads within 5 s.
  - **Check:** `kv_quota_rate{principal="tenant-a"}` shows the new rate. Deleting the
    key's `quota` lifts the limit, and the key's bucket is dropped at the next minute's
    sweep.

## Watchdog (info)

**Means:** nothing is wrong: it always fires, and its hourly Telegram message shows the
monitor itself is alive.
**If the message stops:** the monitor is down and nothing is being watched. Check the
monitor instance (`aws ec2 describe-instances`, SSM, `docker ps`); its containers restart
by themselves. Until it is back, watch the store by hand: `/health` on the coordinator and
`GET /v1/admin/cluster`.

## Read cache (Bonus 3, when `KV_CACHE_MB` > 0)

Not an alert: the coordinator's read cache (ADR-0049, ADR-0050, ADR-0051) is off by
default. When it is on, the dashboard's "Read cache" panels show it.
**Hit ratio falling:** more writes to the hot keys (each one drops the key), a load spread
over more keys than the cache holds ("Read cache size" flat at its limit, `size`
evictions rising), a coordinator restart (empty cache), or a leader transfer or failover
(`epoch` evictions: that set's entries miss once). None of these is wrong; reads still
come from the replicas.
**Fills skipped rising:** `write_in_flight` / `written_since` mean hot keys are written
while being read, so caching them gains little; `uncertain` follows 504s (see
WritesNotCommitted). A key with an uncertain write answers `X-KV-Cache: bypass` for one
TTL.
**During an outage:** cached keys of a set without its read quorum still answer 200
(`hit`), so ReadLatencyHigh and the 503 count see less than without the cache; the
uncached keys answer 503 as before.
**To check a read without the cache:** send `Cache-Control: no-cache`. **To turn it
off:** restart the coordinator with `KV_CACHE_MB=0`.

## Following one request

1. Take its `X-Request-ID` from the response (every response has one).
2. Dashboard → "Logs of one request" → type the ID, or in Explore:
   `{container=~".+"} | json | request_id="<id>"`.
3. The coordinator's line names the shard, status, duration and (for reads) each replica's
   time; the leader's line names the LSN and commit wait.
4. Followers by LSN: `{container=~".+"} | json | msg="appended"` and find the range that
   holds that LSN.

## Checking a release in a lab session

What was fixed after the M4 lab sessions (smoke-replica under load, monitor data across a
restart, ADR-0030's alert rules, ADR-0031's buckets, `make grafana-check`) is checked in
AWS by `scripts/m4-lab-check.sh`, about an hour in all:

1. Start the lab; put its credentials in `~/.aws/credentials` as profile `academy`, adding
   the header when the copied text has none:
   `{ pbpaste | grep -q '^\[' || echo '[academy]'; pbpaste | sed 's/^\[default\]/[academy]/'; } > ~/.aws/credentials && chmod 600 ~/.aws/credentials`
2. `make release` (Docker running; builds and uploads the current commit).
3. `CONFIRM=yes make up-app MONITORING=true BENCH=true` (~5 minutes).
4. `bash scripts/m4-lab-check.sh` (~45 minutes): smoke, `grafana-check`, the rules and
   buckets Prometheus has, a follower node stopped under workload A, one clean benchmark
   run with p99 compared to the client's, the monitor stopped and started. It prints
   PASS / FAIL per check and saves everything to `bench-results/<version>/`.
5. `make down-app`.

For M5's later changes, step 4 is `bash scripts/m5-lab-check.sh` (~10 minutes): smoke, who
reaches the coordinator's internal port (ADR-0040: the monitor and the client get 404 on
8080 and no connection on 8090, node A reaches 8090, this laptop gets no connection on 8090
and 401 without a key), and three coordinator restarts that must keep leaders and epochs
(task 10.8). The agent's leader transfer (task 8.1) runs with `make ops`, apart from it.
