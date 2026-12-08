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

_(to be filled by the author: the proposals' summaries, the approval prompt, kvscale's
`executed` / `refused` lines, the evaluation output)_
