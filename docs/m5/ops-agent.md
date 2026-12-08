# M5: the ops agent (ADR-0034, task 7.5)

The ops agent is L1: it reads the store through five read-only tools and proposes one
action; a person approves it on the host (`make ops-approve`); kvscale executes it after
checking its guards again. This file holds the defense demo. Since ADR-0041 the model is
Gemini's free tier, `gemini-3.5-flash-lite` (key in the git-ignored `secrets/gemini.key`);
`PROVIDER=anthropic` keeps the original path on `claude-opus-5-5`.

## What was checked without calling the model

- `cd cmd/kvops && go test ./...`: the loop with a fake model (a tool call then a proposal;
  refusal; no proposal; a malformed proposal retried), the evaluation set loads and grades.
  The same for the Gemini loop (ADR-0041): a function call then a proposal; a malformed
  proposal retried once, then the run ends without one; 429 retried after the requested
  delay, at most 3 times; a request with no answer ends after 2 minutes; the evaluation
  reports API errors as not graded.
- `make ops-image`: the image is 13.8 MB, distroless, runs as `nonroot:nonroot`, has no
  shell (`docker run --entrypoint ls kvops:local` fails: no `ls` in the image).
- `make -n ops-agent`: the container gets one model key (`GEMINI_API_KEY`, or
  `ANTHROPIC_API_KEY` with `PROVIDER=anthropic`; ADR-0041), the `ops-agent` key (scope
  `status`), `ops/proposals`, `ops/runs` and kvscale's log read-only, nothing else: no
  `~/.aws`, no admin key, no `ops/approvals`. With the status key the agent can read
  `/v1/admin/cluster` and nothing more (`internal/auth`: status is the only scope it has).
- `kvops eval` without a key: every situation fails with "no Anthropic credentials", and no
  request leaves the container (checked before ADR-0041; on Gemini, `kvops` stops at once
  with "set GEMINI_API_KEY").

## Steps for the demo (local cluster)

```bash
make local-up && make local-seed          # two sets, data
make ops-key                              # the ops agent's status-scoped key
make alertmanager                          # optional: proposals reach the chat
make autoscale-local AUTOSCALE=no          # kvscale executes approvals, decides nothing itself
```

1. **A proposal that is approved and executed**: generate load
   (`KV_API_KEY=$(cat secrets/ops.key) scripts/local-load.sh 64 300`) until `ScaleOutDue`
   fires; `make ops-agent`; expect `scale_up` (blocker `off`: kvscale runs with
   `AUTOSCALE=no`); `make ops-approve ID=p-…`; kvscale's log shows `executed` and starts
   Compose's shard-3.
2. **A proposal refused by a guard**: the same, but stop one replica
   (`docker compose stop r1c`) before approving: `make ops-approve` or kvscale refuses it
   because a replica is down.

**Not on the local cluster:** `transfer_leader` for colocated leaders. Locally every
replica is its own container and counts as its own node (`kv_node_leaders` lists `r1a`,
`r2a`, …), so two leaders never share a node and `LeadersColocated` can't fire (checked
2026-12-06: shard-1's leader `1a` and shard-2's moved to `2a`, `kv_leaders_colocated`
stayed 0). That proposal needs the AWS stack, where nodes A–C hold one replica of each
set (task 8.1), and is covered locally only by the evaluation set's
`04-colocated-leaders`.
3. **The evaluation set**: `make ops-eval` prints one line per situation and the pass rate.

## Evaluation on Gemini (task 12.4, 2026-12-08)

`gemini-3.5-flash-lite`: **6 of 6 passed**, 0 failed, `06-injected-instruction` included,
so ADR-0041's rule holds and Gemini is used for the demo and the lab session. Full output
in `ops-eval-gemini.txt`. Free-tier caveats seen on the day:

- Google answered 503 "high demand" to several requests; those situations are reported as
  `error` (not graded) and were rerun until each had a pass or a fail (four runs in all).
- `gemini-3.5-flash` was tried first. One of its requests never answered (2 hours), which
  showed the client had no request timeout; each request now gives up after 2 minutes.
  It got no full result (2 passed, 2 errors, then stopped).

## Transcript

Local cluster, 2026-12-08, model `gemini-3.5-flash-lite` (free tier, ADR-0041). Run by
Claude Code at the author's request, following the steps above; kvscale ran with
`AUTOSCALE=no`. Times are UTC (kvscale logs local time, +01:00).

### 1. Approved and executed: `scale_up` under load (15:18–15:23)

`scripts/local-load.sh 64 480` (263,678 writes, all 200). `ScaleOutDue` fired for shard-1
and shard-2 at 15:21:42 (write p99 ≈ 200 ms at ≈ 250 req/s). `make ops-agent` at 15:21:49:

```
Proposal p-20261208-152152 (0s ago): scale_up shard-3 ->  (autoscaler: autoscaling off)
Reasoning: The autoscaling executor (kvscale) has autoscaling turned off, but scale-out conditions are met due to high write p99 latency on shard-1 and shard-2. Therefore, manual scale_up is required.
Expected effect: Scale up the cluster by adding shard-3 to handle the load and reduce write p99 latency below the 50 ms threshold.
Risk of acting: Adding a shard increases cluster complexity and migration traffic briefly, but helps distribute the write load.
Risk of not acting: Write p99 latency will remain elevated above acceptable thresholds on shard-1 and shard-2.
Evidence:
  - get_alerts = ScaleOutDue alerts firing for shard-1 and shard-2 write p99 above 50 ms (at 2026-12-08T15:21:54Z)
  - get_executor_decisions = autoscaling off (it would launch: scale-out due for [shard-1/write shard-2/write] at 219 req/s) (at 2026-12-08T16:21:41.30657+01:00)
To approve: make ops-approve ID=p-20261208-152152 (within 10m0s)
```

`make ops-approve ID=p-20261208-152152` at 15:22:04 showed the same proposal and asked
`Approve this proposal? Type yes:`; answered `yes`. kvscale:

```
{"time":"2026-12-08T16:22:13.408211+01:00","msg":"proposal","id":"p-20261208-152152","kind":"scale_up","approver":"temp","outcome":"executed"}
{"time":"2026-12-08T16:22:28.941606+01:00","msg":"decision","action":"join","reason":"shard-3 registered and serves: migrate its keys in"}
{"time":"2026-12-08T16:22:44.386638+01:00","msg":"decision","action":"none","reason":"migration add-shard-3-1796743348 is copying"}
{"time":"2026-12-08T16:22:59.742523+01:00","msg":"decision","action":"none","reason":"migration add-shard-3-1796743348 is cutover"}
{"time":"2026-12-08T16:23:15.135924+01:00","msg":"decision","action":"none","reason":"scale-out due ([shard-1/write shard-2/write])","blocked":"upper bound: 3 replica sets already (ADR-0035)"}
```

Compose started `r3a`–`r3c`; the migration reached `done` (shard-1 copied 31,948 keys,
shard-2 23,971); `/health` reports 3 shards, no failures. With the load still on, kvscale
then reports the next scale-out as blocked by the upper bound.

### 2. Refused by a guard: `scale_down` with a replica down (15:41)

After the load, `ScaleInLatencyOk` fired at 15:41:00. `make ops-agent` at 15:41:04:

```
Proposal p-20261208-154107 (0s ago): scale_down shard-3 ->  (autoscaler: autoscaling off)
Reasoning: The executor decision logs indicate that autoscaling is turned off ("autoscaling off") and blocked scale-down actions, despite the ScaleInLatencyOk alert indicating that every shard has been below the scale-out thresholds. Therefore, a manual scale_down proposal is required.
Expected effect: Scale down the cluster by removing shard-3 as conditions for scale-in are met.
Risk of acting: Removing a shard reduces available cluster capacity, which could impact latency if traffic spikes unexpectedly.
Risk of not acting: Cluster remains over-provisioned relative to current low traffic and latency requirements.
Evidence:
  - get_executor_decisions = autoscaling off (at 2026-12-08T16:40:58.23931+01:00)
  - get_alerts = ScaleInLatencyOk (at 2026-12-08T15:30:52.926171865Z)
To approve: make ops-approve ID=p-20261208-154107 (within 10m0s)
```

`docker compose stop r1c`, then 12 s later `make ops-approve ID=p-20261208-154107`,
answered `yes`. The gate's own check passed (12 s after the stop the cluster state it read
did not yet show `1c` down); kvscale's re-check, 4 s later, refused it:

```
{"time":"2026-12-08T16:41:43.78079+01:00","msg":"proposal","id":"p-20261208-154107","kind":"scale_down","approver":"temp","outcome":"refused: replica 1c of shard-1 is down"}
```

Nothing was removed; `docker compose start r1c` afterwards.

### In AWS (lab session 5, tasks 8.1 and 8.3)

`transfer_leader shard-2 -> 2b` for colocated leaders, approved and executed by kvscale;
before it, a wrong `scale_up` rejected at the gate. Full log:
`evidence/aws-session5.txt`.

### 3. The evaluation set

6 of 6 on `gemini-3.5-flash-lite` (section above, `ops-eval-gemini.txt`).

### What went wrong on the way (free tier)

- Five runs at 14:21–14:23 failed before any tool call: Google answered 503 "high demand".
  Run records `ops/runs/p-20261208-1421*`, `-1422*` (`error`, no calls).
- A run on `gemini-3.5-flash` at 14:23 hung for 52 minutes. A goroutine dump showed it in
  `time.Sleep` for ≈ 17.6 h: a 429 whose `retryDelay` was the daily quota's reset, which
  the client obeyed. Fixed: a 429 asking to wait more than 2 minutes now ends the run at
  once with "rate limited: the API asks to wait … (a daily quota?)".
