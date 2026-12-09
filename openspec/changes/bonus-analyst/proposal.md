# Proposal

> **Approved** by the author on 2026-12-08 ("Accept them"); revised the same day after the
> AI design review (`docs/bonus2/ai-review.md`) with the verdicts she confirmed ("Yes,
> apply them"). Written by Claude Code on 2026-12-08 from the
> brief's "Bonus tasks" table (Bonus 2), ADR-0027 (MCP limits), ADR-0034 and ADR-0041 (the
> ops agent's container, evaluation set and Gemini free tier), `cmd/kvmcp` and `cmd/kvops`.
> The decisions are in ADRs 0042–0044 and 0048, all **Accepted**. No code until the AI design
> review (task 1.1) is done and the spec is committed.

## Why

The brief's Bonus 2 (ADV-3, 5 points): "An agent that answers questions about the data in
your store through the MCP server from M4 — and shows where each answer came from." M4 gave
the store an MCP server for agents, and M5 gave it an ops agent that runs on Gemini's free
tier in a locked-down container with an evaluation set. The analyst reuses both: it reads
through kvmcp with a read-only key, answers in structured claims, and every claim names the
items and versions it came from, checked in code before it is shown.

## What Changes

- **Listing items.** A new read-only route `GET /v1/tables/{table}/items` (scope `read`):
  with a partition key, that partition's items in sort-key byte order from the one replica
  set that owns it; without, a paged scan of the table. A scan asks every set holding data
  and keeps an entry only where a read of its key is routed now, so it works during a
  migration and counts each key once. Each item carries its version (the HLC stamp).
  Replicas get an internal route listing committed entries for a key prefix, fenced by
  the leader's epoch. ADR-0042.
- **kvmcp gains `list_items` and a read-only mode** (`--read-only`: only `list_tables`,
  `read_item`, `item_exists`, `list_items`), and sends an `X-Request-ID` with each store
  call, returned in its results. Without the flag it behaves as in M4, plus the new tool.
  ADR-0042, ADR-0043.
- **A new `analyst` API key with `read` only.** ADR-0042.
- **A new command `cmd/kvanalyst`** (its own Go module), the analyst: it starts kvmcp in
  read-only mode over stdio, checks that only read tools are offered, and gives the model
  those tools plus two of its own: `aggregate` (count, sum, avg, min, max, argmax, argmin,
  filters, group by, computed in Go over items listed through MCP, reporting what it
  skipped and whether it saw everything) and `answer` (the structured result). Each
  question gets a budget of 20 tool calls and 2,000 items. ADR-0042, ADR-0043.
- **Cited, checked answers.** Every claim carries sources (tool call, item key, version,
  attribute; or an aggregate; or the lookup that found nothing) and a value; the analyst
  checks each source against what that run actually read and the value against the item or
  the aggregate, checks completeness and sets `partial` itself, and prints the checked
  value into the sentence. One retry; then no answer is shown. Answers are rendered as
  plain text with escaped control characters and numbered sources; each run is recorded
  with the store's request IDs. ADR-0043.
- **Prompt-injection limits.** No writes (store, server and analyst each refuse), no tool
  that reaches outside, printed values filled from checked data, absence and completeness
  proved, refusals printed visibly, escaped output, a budget, and five injection questions
  in the evaluation. ADR-0044.
- **Model: Gemini's free tier** (`gemini-3.5-flash-lite` by default), in a container like
  the ops agent's. Only synthetic data may reach it: the analyst serves only allowlisted
  tables that hold a `_synthetic` marker item (default `customers`, `orders`, `users`).
  ADR-0048.
- **Evaluation:** 16 questions with expected cited answers, each run 3 times against a fake
  store serving the fixture behind the real kvmcp, graded on the printed answer, with pass,
  retry and withheld rates; plus one graded run on the local cluster. Bar: every injection
  question 3/3 and at least 85 % of the runs. ADR-0048.
- **Make targets:** `analyst-key`, `analyst-seed`, `analyst-image`, `ask Q="…"`,
  `analyst-eval`.

## Capabilities

### New Capabilities

- `data-analyst`: the analyst's access, tools, budget, answer form, citation checks,
  injection limits, model and data use, evaluation, and run records.
- `mcp-server` (requirements added; the capability itself comes from M4's change, not yet
  archived): `list_items`, the read-only mode and request IDs.

### Modified Capabilities

- `kv-api`: a new requirement for listing items. Added, not modified: no existing
  requirement changes.

## Non-Goals

- Writes of any kind by the analyst, or a "fix the data" mode.
- Secondary indexes, filters or aggregation in the store: `list_items` only lists;
  filtering and aggregation happen in the analyst over what it listed.
- Nested attribute paths, joins across tables, or free-form query languages.
- Real user data on the free tier, or a paid model (both need a new ADR).
- Per-table API scopes (ADR-0027's accepted downside stays).
- A chat UI: the analyst answers one question per run on the command line.
- AWS resources: none are added.

## Impact

- Code: `internal/shard` (internal listing route), `internal/coordinator` (public listing
  route, scan merge, migration check), `api/openapi.yaml`, `api/internal-openapi.yaml`,
  `cmd/kvmcp` (`list_items`, `--read-only`), new `cmd/kvanalyst` with its Dockerfile and
  test data, `Makefile`, `scripts/new-api-keys.sh` or a Make target for the `analyst` key,
  `.gitignore` (`analyst/`).
- Docs: `docs/bonus2/` (analyst page, evaluation results, demo transcript, AI review),
  README, `AGENT_WORKLOG.md`.
- Store behaviour: one new read route; no change to writes, replication, versions or
  migration.
- Who runs what: Claude Code runs local tests, the local demo and the evaluation (it calls
  the Gemini API with the author's free-tier key, as for the ops agent); the author approves
  each step. Optional lab demo: read-only, against the running app.
- Cost: $0 (free tier; no AWS resources).
