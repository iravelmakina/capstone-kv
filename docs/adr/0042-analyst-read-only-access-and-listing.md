# ADR-0042: The analyst's read-only access, and listing items

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept them");
  revised the same day after the AI design review (`docs/bonus2/ai-review.md`) with the
  verdicts she confirmed ("Yes, apply them"). Drafted by Claude Code for Bonus 2 (change
  `bonus-analyst`); the design's open questions answered by Claude Code at her request
  ("decide u").
- Date: 2026-12-08

## Context

Bonus 2 asks for an agent that answers questions about the data in the store through the
M4 MCP server (`cmd/kvmcp`) and shows where each answer came from. What is there today:

- **kvmcp's tools** (ADR-0027): `list_tables`, `read_item`, `item_exists`, `create_item`,
  `update_item`, `delete_item`. Every read needs the item's full key. Nothing lists the
  items of a table or a partition.
- **The store's API** has no listing either: point reads and writes by full key only
  (ADR-0012: "range queries by sort key are designed for, not built"). Inside a replica,
  `store.Snapshot(after, limit, upto, match)` already returns the committed entries of a
  key range in key order with their stamps; M5's migration uses it.
- **Keys and scopes** (ADR-0027, ADR-0034): `read` allows GET and HEAD on items and listing
  tables; `write`, `delete`, `admin`, `status` are separate. kvmcp's default key `mcp` has
  `read` and `write`.
- **Keys are global:** a `read` key reads every table (ADR-0027, accepted downside).
- **Item key on a replica:** `table \x00 partitionKey \x00 sortKey`; the coordinator refuses
  key values containing a zero byte (`checkKeyValue`), so a prefix names one partition.
  All items of one partition live on one replica set (ADR-0012).
- **Migrations** (ADR-0033): the coordinator keeps a migration record with the ring before
  and after; during copy and tail both the source and the target hold moved keys, and after
  a source's cutover it still holds them until its purge. A read is routed per key by the
  migration's phase and the source's cutover.
- **Reads** choose the newest `(epoch, LSN)` among R = 2 replicas (ADR-0021), which can be
  a record appended but not yet committed.

Without a way to list, the analyst can only answer questions that name a key ("what is
in `customers/c-04`?"). Questions about the data ("how many orders were shipped?", "which
city has most customers?") need it to find the items.

## Options

**How the analyst finds items**

| | 1. Point reads only | 2. A catalog item that lists keys | **3. `list_items`: one partition, or a whole table** |
| --- | --- | --- | --- |
| Answers "how many / which / total" | no, unless the question names every key | only if every writer keeps the catalog right | **yes** |
| Store change | none | none | **a read route on the coordinator and on replicas** |
| Shards touched | one per read | one, plus one per item read | **one with a partition key; all without** |
| Honest about what it read | yes | the catalog can be stale or wrong | **yes: each item comes with its version** |

**A scan while keys are on two sets (option 3)**

| | a. Refuse scans while any set is `pending` or `leaving` | b. Refuse scans while a migration record exists | **c. Ask every set that holds data; keep an entry only where a read of its key is routed now** |
| --- | --- | --- | --- |
| A key counted twice or missed | possible: a join has no `leaving` set, and a source holds moved keys until its purge | not during the migration; still possible after the last cutover, before the purge | **no: one owner per key at any moment** |
| Scans blocked | whenever a set is merely registered | for the whole migration | **never** |
| Cost | none | none | **one routing lookup per entry** |

**Where the "read-only" limit lives**

| | A. Prompt only ("don't write") | B. Key with `read` only | **C. Key with `read` only + kvmcp read-only mode + the analyst's tool allowlist** |
| --- | --- | --- | --- |
| An injected "delete c-01" can succeed | yes, with the default `mcp` key | no: the store refuses (403) | **no: refused, and the tool isn't even offered** |
| Model sees write tools | yes | yes (they fail) | **no** |
| Work | none | a key | **a key, a flag in kvmcp, a list in the analyst** |

## Decision

**Option 3 with c, and C.**

1. **A key named `analyst` with scope `read` only**, made like the others (hash in
   `secrets/api-keys.json`, value in the git-ignored `secrets/analyst.key`, `make
   analyst-key`). The store is the line that holds: with this key every write or delete
   returns 403 whatever the agent is told. No new scope: `read` already means exactly what
   the analyst needs, including the new listing route.
2. **kvmcp gets a read-only mode** (`--read-only`, or `KV_MCP_READ_ONLY=1`): it registers
   only `list_tables`, `read_item`, `item_exists` and `list_items`. Without the flag kvmcp
   behaves as in M4, plus `list_items`.
3. **The analyst checks the tool list.** It starts kvmcp itself (stdio, in its own
   container) with the `analyst` key and the flag, and refuses to run if kvmcp offers any
   tool outside `{list_tables, read_item, item_exists, list_items}` or one without the
   read-only hint. It passes only those tools (and its own `aggregate` and `answer`,
   ADR-0043) to the model.
4. **`list_items` and its route.** `GET /v1/tables/{table}/items?partitionKey=&after=&limit=`,
   scope `read`, and the MCP tool `list_items(table, partitionKey?, after?, limit?)`:
   - **with `partitionKey`** (a DynamoDB *Query*): the partition's items in sort-key
     **byte order** (so `"10"` sorts before `"9"`), from the replica set a read of that
     partition is routed to now;
   - **without** (a *Scan*): the table's items from every replica set that holds data
     (active, leaving, and a running migration's target), merged in key byte order. The
     coordinator keeps an entry only if a read of that key would be routed to the set that
     returned it at that moment (ADR-0033's before/after ring and per-source cutover), so
     each key appears once, during a migration and after a cutover before the purge alike;
   - **a page is built under one routing:** the coordinator notes the migration's phase and
     cutovers before asking the sets and again after merging; if they changed, it builds
     the page again, at most three times, then answers 503;
   - **each item** comes with its key attributes, its **version** (the HLC stamp, as in
     `read_item`'s ETag, ADR-0028) and its value (truncated at 16 KB with a flag, as
     `read_item`); tombstones are left out;
   - **pages:** `limit` 1–100 (default 50), and a page stops early at 1 MB; `next` is an
     opaque cursor (the last item's key) for the following page. A cursor is a key, so it
     stays valid across a migration;
   - **source of truth:** each set's leader, from its committed state (entries at or before
     its commit point, the `Snapshot` rule). The coordinator sends the epoch it believes the
     leader holds; a replica that isn't the leader of that epoch refuses (409), and the
     coordinator refreshes its view and asks once more. So a deposed leader can't serve a
     stale page;
   - **versions:** a listing shows committed records only, while a read may return a newer
     record still being committed; with no write in flight the two agree. The analyst
     allows one version per item in an answer (ADR-0043);
   - a set that doesn't answer makes the page fail (503): a page never silently leaves out
     a set;
   - on the replicas: a new internal route (ADR-0040's internal port) returning committed
     entries for a key prefix after a key, at most `limit`, refusing a stale epoch.
5. **The analyst's own budget per question:** at most 20 tool calls made by the model, and
   at most 2,000 items read, counting the pages `aggregate` fetches. When either runs out,
   the answer is marked `partial` by the analyst's code (ADR-0043).

**Runner-up:** option 1 (point reads only), if the store change is judged too large for a
bonus. The analyst would then answer only questions that name keys, which is a thin
analyst.

## Accepted downsides

- **A store change for a bonus:** a public route, an internal route, OpenAPI, tests. The
  route is read-only and needs only `read`; it doesn't touch the write path.
- **A scan reads every set holding data** and is as slow as the slowest leader; a table of
  20,000 items takes 200 pages. The analyst's budget (2,000 items) stops it first, and the
  demo tables are small.
- **Scans aren't rate-limited:** during a load test the analyst's pages compete with
  traffic covered by the SLO. The budget bounds one question; if Bonus 1's per-key quotas
  are merged, the `analyst` key gets one.
- **The `analyst` key reads every table**, like any `read` key (no per-table scopes). The
  analyst limits itself to tables with a synthetic-data marker for the model's data use
  (ADR-0048), but the store doesn't enforce that.
- **Leader-only reads:** a page reads one replica, not R = 2. Fenced by epoch, the leader
  has every committed record, so for committed data this is not weaker than a quorum read;
  it doesn't show records still being committed.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| A scan loads the leaders during a load test | Low | Pages of ≤ 100 items; the analyst's budget; scans are on request, not scheduled |
| A page mixes two routings during a cutover | Low | Routing noted before and after; the page rebuilt, at most three times, then 503 |
| A deposed leader answers a listing | Low | Epoch sent with the request; a non-leader refuses |
| `list_items` returns a huge page | Low | 100 items, 16 KB per value, 1 MB per page |
| Someone runs kvmcp without `--read-only` for the analyst | Low | The analyst refuses to start if a write tool is offered; the `read`-only key makes writes fail anyway |

## Related

- ADR-0012 (partition key: one set per partition), ADR-0021 (W/R), ADR-0027 (MCP limits,
  keys), ADR-0028 (stamps), ADR-0033 (migration phases, routing), ADR-0040 (internal
  port).
- ADR-0043 (citations), ADR-0044 (injection), ADR-0048 (model and evaluation).
