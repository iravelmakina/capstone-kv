# Tasks

> Group 1 is the spec gate: no code until 1.4 is done. AWS writes (deploys, deletes) are
> run by the author. Claude Code runs local tests, benchmarks and read-only checks. Every
> generated line is explained to the author before it is committed, and every agent
> interaction gets a row in `AGENT_WORKLOG.md`.

## 1. Spec gate

- [x] 1.1 Author reviews proposal, design, spec and ADRs 0049–0050 and sets them to `Accepted` in chat (done 2026-12-08, "Accept as drafted", before 1.4)
- [x] 1.2 `openspec validate bonus-cache --strict` passes; the docs check's link check passes
- [x] 1.3 Spec-only commit (no code); push `bonus-cache` (2026-12-08)
- [ ] 1.4 AI design review of this change and ADRs 0049–0050 from a fresh session with no project context. Transcript and verdicts in `docs/bonus3/ai-review.md`. Changes the author confirms go in new ADRs (accepted ones are not edited)

## 2. `internal/cache`

- [ ] 2.1 `Cache`: LRU by accounted bytes, TTL, `Get`/`Seq`/`Fill`/`BeginWrite`/`EndWrite`/`Stats`, time passed in. Tests with a fake clock:
  - hit, then miss after the TTL;
  - size bound with evictions;
  - in-flight markers never evicted;
  - too-large bodies refused.
- [ ] 2.2 Fill guard and floor (ADR-0050, decision 2). Tests:
  - write in flight → skip;
  - write ended after `start` → skip;
  - write ended before `start` → fill;
  - evicted marker → the floor skips a fill it can't prove safe.
- [ ] 2.3 Uncertain writes (`noFillUntil`) and the `(owner, epoch)` check. Tests:
  - bypass within the TTL, miss after it;
  - owner or epoch mismatch → miss counted as an `epoch` eviction.
- [ ] 2.4 Overhead estimate checked: 100k entries of 1 KB, accounted bytes vs `runtime.MemStats` heap growth within ±25%. If outside, the constant is changed and the reason noted

## 3. Coordinator

- [ ] 3.1 `Membership.Owner(routingKey) (id, epoch)`, with a test across a migration's cutover and a transfer
- [ ] 3.2 `read`: lookup, hit answer (same headers and body as a replica answer), miss → ask → fill; `X-KV-Cache` on every item read; `cache=` in the log line. Handler tests for every scenario of "Reads served from the cache"
- [ ] 3.3 `write`: `BeginWrite` / deferred `EndWrite` with the `uncertain` flag on the four paths (ADR-0050, decision 3). Tests:
  - read after write;
  - read after delete;
  - superseded retry;
  - 504 → bypass for the TTL.
- [ ] 3.4 Race tests with the `afterAsk` hook (write during a read, write before the read), and a randomized test under `-race`. After every acknowledged write, no later read returns an older value
- [ ] 3.5 Flags `-cache-mb`, `-cache-ttl`, `-cache-max-item` and their env variables in `cmd/kvnode`; invalid values stop the start. Tests: cache off gives `bypass` and the M5 path, and every existing test passes unchanged with the cache off and with it on (64 MB)

## 4. Observability

- [ ] 4.1 Metrics `kv_cache_requests_total{result}`, `kv_cache_fills_skipped_total{reason}`, `kv_cache_evictions_total{reason}`, `kv_cache_bytes`, `kv_cache_entries`. Metrics test
- [ ] 4.2 Grafana "Cache" row: hit ratio, bytes and entries, evictions by reason, skipped fills by reason; `make grafana-check` passes locally
- [ ] 4.3 Runbook entry: what a falling hit ratio or rising skipped fills mean, and that hot keys can stay readable while their set has no quorum

## 5. Contract

- [ ] 5.1 `api/openapi.yaml`: `X-KV-Cache` as an optional response header on the item `GET` and `HEAD`. The contract test passes with the cache off and on

## 6. Local measurement

- [ ] 6.1 Before any run, write the prediction into `docs/bonus3/benchmark.md` (design, "Measurement method"), dated
- [ ] 6.2 `scripts/cache-bench.sh` and a Compose override that limits the coordinator to 1 CPU:
  - workloads C (new `bench/workloads/workloadc`), B, A, uniform B, and B with 64 KiB values;
  - each run with the cache off and on, 3 runs each;
  - Prometheus numbers as in the design;
  - raw output under `bench-results/`.
- [ ] 6.3 Cold-start run: hit ratio and throughput per 10 s after a coordinator restart under B
- [ ] 6.4 Failure test from the design (followers stopped, writes after restart, a planned transfer), output saved under `docs/bonus3/evidence/`
- [ ] 6.5 `docs/bonus3/benchmark.md`: results against the prediction, and the "when the cache hurts" table filled with the measured numbers. If the mutex shows up in pprof, shard it (design) and rerun B

## 7. AWS (only with the author's approval)

- [ ] 7.1 The author decides from the budget whether B and A run in AWS with the cache off and on. If yes: a new ADR for the template parameter (`CacheMB`, default 0), then the template change, then one lab session (shared with Bonus 1's if both are ready). If no: `docs/bonus3/benchmark.md` says the AWS numbers were not taken, and why

## 8. Wrap-up

- [ ] 8.1 Whether to turn the cache on in the stack by default is decided from the numbers. If yes, a new ADR
- [ ] 8.2 README (Bonus 3 row, ADRs 0049–0050, `docs/bonus3/`), `AGENT_WORKLOG.md` rows, control-question notes on when the cache hurts
- [ ] 8.3 `openspec validate --all --strict`; PR to `main` after M5's PR #7 is merged
