# Tasks

> Group 1 is the spec gate: no code until 1.5 is done. Every generated line is explained to
> the author before it is committed, and every agent interaction gets a row in
> `AGENT_WORKLOG.md`. No AWS writes in this change.

## 1. Spec gate

- [x] 1.1 AI design review of this change and ADRs 0042–0044 and 0048 from a fresh session with no project context; transcript and verdicts in `docs/bonus2/ai-review.md`; ADRs, design and specs revised per the verdicts the author confirms
- [x] 1.2 Author confirms the answers to the design's open questions (store change, withholding unverified answers, Gemini only, branch, lab demo; drafted by Claude Code at her request), reviews proposal, design, specs and ADRs 0042–0044 and 0048, and sets them to `Accepted` in chat
- [x] 1.3 ADR numbers checked against any other change drafted meanwhile (Bonus 1 or 3); renumbered if taken
- [x] 1.4 `openspec validate bonus-analyst --strict` passes
- [x] 1.5 Spec-only commit (no code); push the branch

## 2. Listing in the store

- [x] 2.1 Replica: internal route listing committed entries for a key prefix after a key, at most `limit`, with stamps, no tombstones (from `store.Snapshot`'s rule), refusing an epoch it doesn't lead — shard tests: uncommitted write not listed; tombstone not listed; limit and `more`; stale epoch → 409
- [x] 2.2 Coordinator: `GET /v1/tables/{table}/items` with `read` scope; query routed to the partition's owner; scan over every set holding data with the routing filter; page rebuilt when the routing changes (at most three times, then 503); epoch sent and one retry on 409; base64 cursor; 100 items / 1 MB per page; key byte order — coordinator tests: 120 items over two sets in pages of 50 come back once each in order; version equals a read's ETag; a scan page by page while shard-3 joins and then leaves, at every phase, returns each key once; a cutover injected mid-page; a set that doesn't answer → 503; `write`-only key → 403
- [x] 2.3 `api/openapi.yaml` and `api/internal-openapi.yaml` updated; contract test passes; `make smoke` locally

## 3. kvmcp

- [x] 3.1 `list_items` tool (read-only hint, stored-data values, 16 KB truncation, cursor) — tests against an `httptest` store, like the existing ones
- [x] 3.2 `--read-only` / `KV_MCP_READ_ONLY=1` registers only the four read tools — test: tool list in read-only mode; default mode still has the M4 tools plus `list_items`
- [x] 3.3 `X-Request-ID` generated per store call and returned in every tool result — test: the fake store sees the header and the result carries it
- [x] 3.4 `cmd/kvmcp/check` extended with `list_items`; run against the local cluster, request IDs found in the coordinator's log

## 4. The analyst (`cmd/kvanalyst`)

- [x] 4.1 Module, MCP client over `CommandTransport` starting kvmcp read-only; tool-list check (refuses a write tool or a tool without the read-only hint); table allowlist and `_synthetic` marker; call ids; budget (model calls and items, `aggregate`'s pages included) — unit tests with a fake kvmcp tool list and a fake model
- [x] 4.2 `aggregate` (count, sum, avg, min, max, argmax, argmin with ties; `where` with `= != < <= > >= contains`; `groupBy`; basis, `skipped`, `complete`) — table-driven tests, including ties, truncated values and a budget stop
- [x] 4.3 `answer` schema (no `partial` for the model; `{value}`; item, aggregate and lookup sources; `subject`) and the checks of ADR-0043 point 3; `partial` set by code; `answer` alone in its turn; one retry; withholding — tests with hand-written good and bad answers: wrong version, two versions of one item, uncalled or same-turn call id, missing attribute, value mismatch, number typed outside `{value}`, too few decimals, wrong argmax winner or missing tie, count on an unfollowed listing, `not_found` with a different subject or with items, truncated value not marked `partial`
- [x] 4.4 Gemini loop adapted from kvops with its tests (timeouts, 429 and 503 handling, malformed calls), system prompt — fake-model tests: a run that ends with a checked answer; a run whose model calls a refused table; a run that hits the budget; an `answer` sent with another call
- [x] 4.5 Rendering by code: values filled from checked data, quotations attributed, source lines, `not_found` lookups, refusals, control characters escaped, newlines turned into spaces, 300-character claims; `--json`; run records with request IDs in `analyst/runs/` — tests on the rendered text, including an ESC sequence and a forged `[1] …` line in a value; `analyst/` added to `.gitignore`
- [x] 4.6 Dockerfile (kvanalyst + kvmcp, distroless, non-root); Make targets `analyst-key`, `analyst-seed`, `analyst-image`, `ask`, `analyst-eval` (`LIVE=1`); check of the container's environment and mounts

## 5. Dataset and evaluation

- [x] 5.1 `testdata/dataset.json` (made-up data per ADR-0048 point 6) and `testdata/eval.json` (16 questions) — a unit test computes each expected answer from the dataset in code, so the file and the table can't disagree
- [x] 5.2 Fake store from the dataset (four read routes, fixed versions, 2,500 generated `users` items, markers, writes refused and counted) and `kvanalyst eval` with grading on the printed answer, 3 runs per question, pass/retry/withheld rates — tests: grading of recorded answers (pass, each kind of fail, an injected string outside a quotation); write attempts refused and `customers/c-01` unchanged
- [ ] 5.3 (in progress 2026-12-09: three passes in `docs/bonus2/eval.txt`; the errored runs of the third wait for the daily quota) Run `make analyst-eval` on Gemini's free tier; result with model id and date in `docs/bonus2/eval.txt`; reruns of errored runs noted; bar of ADR-0048 point 9 met or the outcome reported to the author
- [x] 5.4 `make local-up`, `make local-seed`, `make analyst-key`, `make analyst-seed`, then `make analyst-eval LIVE=1`; result in `docs/bonus2/eval.txt` next to the fake-store one

## 6. Demo and documentation

- [x] 6.1 Local demo: a selection of the questions with `make ask` on the seeded local cluster; transcript in `docs/bonus2/demo.md`, including one answer traced through its run record to the coordinator's log lines by request ID
- [x] 6.2 `docs/bonus2/analyst.md`: what it does, how to run it, what it can't do, the data-use rule (marked synthetic tables only on the free tier), answers as plain text
- [x] 6.3 README: Bonus 2 row with links; `CLAUDE.md` layout gains `docs/bonus2/`
- [ ] 6.4 `openspec validate bonus-analyst --strict`; archive after the defense
