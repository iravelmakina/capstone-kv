# Tasks

> Group 1 is the spec gate: no code until 1.4 is done. AWS writes (deploys, deletes) are
> run by the author. Claude Code runs local tests, benchmarks and read-only checks. Every
> generated line is explained to the author before it is committed, and every agent
> interaction gets a row in `AGENT_WORKLOG.md`.

## 1. Spec gate

- [x] 1.1 Author reviews proposal, design, spec and ADRs 0049–0050 and sets them to `Accepted` in chat (done 2026-12-08, "Accept as drafted", before 1.4)
- [x] 1.2 `openspec validate bonus-cache --strict` passes; the docs check's link check passes
- [x] 1.3 Spec-only commit (no code); push `bonus-cache` (2026-12-08)
- [x] 1.4 AI design review of this change and ADRs 0049–0050 from a fresh session with no project context. Transcript and verdicts in `docs/bonus3/ai-review.md`. Changes the author confirms go in new ADRs (accepted ones are not edited). Review done 2026-12-08; verdicts proposed; ADR-0051 drafted
- [x] 1.5 Author confirms the verdicts and accepts ADR-0051; spec, design and tasks revised to match; commit (no code) (done 2026-12-08, "Accept as drafted")

## 2. `internal/cache`

- [x] 2.1 `Cache`: LRU by accounted bytes, TTL, `Get`/`Seq`/`Fill`/`BeginWrite`/`EndWrite`/`Stats`, time passed in. Tests with a fake clock:
  - hit, then miss after the TTL;
  - size bound with evictions;
  - in-flight markers never evicted;
  - too-large bodies refused (`too_large`);
  - bodies stored in exact-size slices.
- [x] 2.2 Fill guard and floor (ADR-0050, decision 2). Tests:
  - write in flight → skip;
  - write ended after `start` → skip;
  - write ended before `start` → fill;
  - evicted marker → the floor skips a fill it can't prove safe;
  - every removal goes through `drop()`: a TTL or epoch removal between `EndWrite` and `Fill` → skip (ADR-0051, decision 2);
  - a marker without a value never mismatches;
  - stamp check: an answer older than the last acknowledged write → skip (`older_than_write`); two reads filling in reverse order keep the newer value;
  - a positive `HEAD` answer is never filled (`head_positive`).
- [x] 2.3 Uncertain writes (`noFillUntil`) and the `(owner, epoch)` check. Tests:
  - bypass within the TTL, miss after it;
  - owner or epoch mismatch → miss counted as an `epoch` eviction.
- [x] 2.4 Overhead estimate checked: 100k entries of 1 KB, accounted bytes vs `runtime.MemStats` heap growth after `runtime.GC()` within ±25%. If outside, the constant is changed and the reason noted (measured 1.17 with 96 bytes; set to 256, ratio 1.02)

## 3. Coordinator

- [x] 3.1 `Membership.ReadPlan(routingKey) (id, epoch, addrs)` under one read lock, with a test across a migration's cutover and a transfer
- [x] 3.1a Miss coalescing per key; `EndWrite` detaches the key's flight. Tests: concurrent misses make one replica read; a read that starts after a write's ack never gets the pre-write flight's answer
- [x] 3.2 `read`: lookup, hit answer (same headers and body as a replica answer), miss → ask → fill; `X-KV-Cache` on every item read; `cache=` in the log line; `Cache-Control: no-cache` → bypass. Handler tests for every scenario of "Reads served from the cache", "What the cache holds" (`HEAD` then `GET`) and "Client opt-out and access checks" (a hit without a key is 401)
- [x] 3.3 `write`: `BeginWrite` / deferred `EndWrite` with the outcome from the allow-list (certain: 200, 204, 400, 404, 412, 503 before sending; ADR-0051, decision 3) and the write's stamp. Tests:
  - read after write;
  - read after delete;
  - superseded retry;
  - 504 → bypass for the TTL;
  - 500 from the leader → bypass for the TTL.
- [x] 3.4 Race tests with the `afterAsk` hook (write during a read, write before the read, the review's interleaving I-1 step by step), and a randomized test under `-race`. After every acknowledged write, no later read returns an older value
- [x] 3.4a Replica premise test (ADR-0051): a write acknowledged, then a read from exactly the acknowledging follower and the lagging follower returns the new value
- [x] 3.5 Flags `-cache-mb`, `-cache-ttl`, `-cache-max-item` and their env variables in `cmd/kvnode`; invalid values stop the start. Tests: cache off gives `bypass` and the M5 path, and every existing test passes unchanged with the cache off and with it on (64 MB)

## 4. Observability

- [x] 4.1 Metrics `kv_cache_requests_total{result}`, `kv_cache_fills_skipped_total{reason}`, `kv_cache_evictions_total{reason}`, `kv_cache_bytes`, `kv_cache_entries`. Metrics test
- [x] 4.2 Grafana "Cache" row: hit ratio, bytes and entries, evictions by reason, skipped fills by reason; `make grafana-check` passes locally
- [x] 4.3 Runbook entry: what a falling hit ratio or rising skipped fills mean, and that hot keys can stay readable while their set has no quorum

## 5. Contract

- [x] 5.1 `api/openapi.yaml`: `X-KV-Cache` as an optional response header on the item `GET` and `HEAD`. The contract test passes with the cache off and on

## 6. Local measurement

- [x] 6.1 Before any run, write the prediction into `docs/bonus3/benchmark.md` (design, "Measurement method"), dated
- [x] 6.2 `scripts/cache-bench.sh` and a Compose override that limits the coordinator to 1 CPU (done with deviations, listed in `docs/bonus3/benchmark.md`, "Method": sweeps in 1-minute runs once or twice; the hot-key stampede measured as the coalesced share of misses, since Loki refuses a per-key top-k and there is no coalescing-off flag):
  - workloads C and D (new `bench/workloads/workloadc`, `workloadd`), B, A, uniform B, and B with 64 KiB values;
  - primary metric: coordinator CPU-seconds per 1,000 reads; hit and miss latency apart;
  - one bracketing run of B with the coordinator and Alloy in the same 1-CPU cpuset;
  - cache sizes 4, 8, 16, 64 MB (zipfian and uniform B); TTL 1, 5, 30 s (B);
  - hot-key stampede: replica reads/s for the 10 hottest keys, coalescing on and off;
  - each run with the cache off and on, 3 runs each;
  - Prometheus numbers as in the design;
  - raw output under `bench-results/`.
- [x] 6.3 Cold-start run and warm-transfer run: hit ratio and throughput per 10 s after a coordinator restart, and around a planned leader transfer, under B
- [x] 6.3a End-to-end staleness checker (design, "When the cache hurts"), run during a planned transfer and a follower stop: zero reads older than an acknowledged write
- [x] 6.4 Failure test from the design (followers stopped, writes after restart, a planned transfer), output saved under `docs/bonus3/evidence/`
- [x] 6.5 `docs/bonus3/benchmark.md`: results against the prediction, the "when the cache hurts" table filled with the measured numbers, the comparison with DAX, and the note on sampling log lines. If the mutex shows up in pprof, shard it (design) and rerun B (it doesn't: all `sync.Mutex` locking is 0.8% of the profile)

## 7. AWS (only with the author's approval)

- [x] 7.1 The author decides from the budget (recommended: yes, shared with Bonus 1's lab) whether B and A run in AWS with the cache off and on. If yes: a new ADR for the template parameter (`CacheMB`, default 0), then the template change, then one lab session (shared with Bonus 1's if both are ready). If no: `docs/bonus3/benchmark.md` says the AWS numbers were not taken, and why — done 2026-12-09: the author chose yes; ADR-0053 and the template change (PR #10); one lab session for the cache alone (Bonus 1 wasn't ready), B only, cache off then 64 MB: +45%, but deployed without the log shipping, so the ADR-0051 AWS prediction is still untested (`docs/bonus3/benchmark.md`, "In AWS"; `docs/bonus3/evidence/aws-cache-run-20261209.txt`)

## 8. Wrap-up

- [x] 8.1 Whether to turn the cache on in the stack by default is decided from the numbers. If yes, a new ADR — decided 2026-12-09: off, as ADR-0049 says, so no new ADR (`docs/bonus3/benchmark.md`, "The default")
- [x] 8.2 README (Bonus 3 row, ADRs 0049–0050, `docs/bonus3/`), `AGENT_WORKLOG.md` rows, control-question notes on when the cache hurts
- [x] 8.3 `openspec validate --all --strict`; PR to `main` after M5's PR #7 is merged
