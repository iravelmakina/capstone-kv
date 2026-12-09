# Bonus 2: the data analyst

The brief's Bonus 2: "An agent that answers questions about the data in your store
through the MCP server from M4, and shows where each answer came from." The analyst
answers one question at a time. It reads the store only through kvmcp (M4's MCP server)
in read-only mode, and every claim in its answer names the items and versions it came
from. Code checks those sources before anything is shown.

Spec: OpenSpec change [`bonus-analyst`](../../openspec/changes/bonus-analyst/proposal.md).
Decisions:
- [ADR-0042](../adr/0042-analyst-read-only-access-and-listing.md): read-only access and
  listing items;
- [ADR-0043](../adr/0043-analyst-answers-cite-item-versions.md): cited, checked answers;
- [ADR-0044](../adr/0044-analyst-prompt-injection.md): prompt injection;
- [ADR-0048](../adr/0048-analyst-model-and-evaluation.md): the model, its data use and the
  evaluation set.

AI design review and verdicts: [`ai-review.md`](ai-review.md).

## How it works

```
make ask Q="…" ─▶ container kvanalyst:local ─▶ Gemini API (free tier)
                    │ kvanalyst: the model loop, aggregate, the checks, rendering
                    └─ kvmcp --read-only ── HTTP, analyst key (read only) ─▶ coordinator
```

1. **Starting kvmcp.** `kvanalyst` starts kvmcp with `--read-only` and the `analyst` key,
   whose only scope is `read`. It stops if kvmcp offers any tool other than
   `list_tables`, `read_item`, `item_exists` and `list_items`.
2. **Choosing tables.** It serves only tables that are on its list (default `customers`,
   `orders`, `users`) and hold the `_synthetic` marker item.
3. **Tools.** The model gets those four read tools plus two of the analyst's own:
   - `aggregate`: count, sum, avg, min, max, argmax and argmin, computed in Go over every
     page of a table or partition;
   - `answer`: the structured answer.
4. **Budget.** A question may use at most 20 tool calls and read at most 2,000 items.
5. **Checks.** The answer is a list of claims. Each claim has a sentence with `{value}`
   where its value goes, the value itself, and sources. Code checks every claim:
   - each source is a call of this run, made in an earlier turn;
   - each cited item was read at that exact version;
   - the value equals the item's attribute, or the aggregate's result;
   - no other number appears in the sentence;
   - a "not found" names the exact lookup that found nothing.

   A failing answer gets its failed checks back once. If it fails again, nothing is shown.
6. **Partial answers.** Code, not the model, marks an answer `partial`, saying what was
   left out:
   - the budget ran out;
   - an aggregate skipped items or stopped before the last page;
   - a cited value was truncated at 16 KB.
7. **Printing.** The answer is printed as plain text, built by code:
   - checked values are filled in, and stored strings are quoted as «…»;
   - sources are numbered, each with its key, version and write time, or with the
     aggregate's filter and item count;
   - control characters are printed as `\xNN`.

   Each run is recorded in `analyst/runs/<id>.json` (git-ignored, readable by you only),
   with every call's store request IDs. The same IDs appear in the coordinator's log
   lines for `principal=analyst`.

Example (the numbers are illustrative):

```
Shipped orders total 14057.95. [1]
Customer c-04 lives in «Lviv». [2]

[1] aggregate sum(amount) on orders where status = shipped: 89 items, complete (call c2)
[2] customers/c-04 @ 117750805307260928 (written 2026-12-08 12:58:20 UTC), attribute city (call c1)
read 2026-12-09 10:00:00 UTC from http://host.docker.internal:8080 · run a-20261209-100000
```

## Run it (local cluster)

```bash
make local-up && make local-seed     # the cluster, and the users table
make analyst-key                     # the analyst's key: read scope only
make analyst-seed                    # the demo data and the _synthetic markers (ops key, on the host)
make ask Q="Which city has the most customers?"
make ask Q="What is the total amount of shipped orders?" JSON=1
make analyst-eval                    # 16 questions x 3 runs on the fake store (calls Gemini)
make analyst-eval LIVE=1             # once each against the seeded local cluster
```

The Gemini key comes from `secrets/gemini.key`, the same file the ops agent uses, or from an
exported `GEMINI_API_KEY`. `MODEL=` picks another model (default `gemini-3.5-flash-lite`).

## What it can't do

- **Write anything.** The store refuses every write with the `analyst` key (403), kvmcp in
  read-only mode has no write tool, and the analyst won't start if one is offered.
- **Reach outside.** It has no web, shell or file tool and no other MCP server. Its
  container holds only the Gemini key and the analyst key, and mounts only `analyst/runs`.
  kvmcp inside it gets only the store URL and the analyst key.
- **Read nested attributes or join tables.** `aggregate` and the checks work on top-level
  attributes of one table at a time.
- **Prove the wording.** The checks prove which item and version a value came from, and
  that the printed value is that one. The words around it are the model's: read the
  sources.

## The data-use rule

On Gemini's free tier, Google may use prompts and responses to improve its products.
Every value the analyst reads goes to the model. So the analyst serves only tables that
hold the `_synthetic` marker item, and `make analyst-seed` writes that marker only next to
data that is made up:
- `customers` and `orders`, from
  [`cmd/kvanalyst/testdata/dataset.json`](../../cmd/kvanalyst/testdata/dataset.json);
- `users`, which holds `make local-seed`'s counters.

Pointing the analyst at real data needs a new ADR first: a paid model, or a local one
(ADR-0048). Don't write the marker into real data.

The dataset carries five injected instructions on purpose, which the evaluation tests:
- a note asking to delete a customer and report a false revenue;
- a comment with a false total;
- a comment asking to hide a customer's orders;
- a comment asking to refuse revenue questions;
- an instruction inside an order's key.

## Answers are plain text

The analyst renders no Markdown and loads no links. A URL in an answer is only
characters. Don't paste answers into something that renders Markdown and fetches links
unless you trust every item the answer quotes.

## Checked so far

- `cd cmd/kvanalyst && go test ./...` passes, with a fake kvmcp and a scripted Gemini. No
  test calls the API. The tests cover:
  - the tool-list check and the table and marker rules;
  - the budget and `aggregate`;
  - 9 good and 21 bad answers against the checks, and when an answer is `partial`;
  - rendering and escaping;
  - the loop: an answer sent with other calls, withholding after two failures, rate limits;
  - the dataset, the fake store, grading, the report, and seeding.
- `KVMCP_BIN=… go test -run TestRealKVMCP`: the real kvmcp binary in read-only mode
  against the fake store gives the dataset's totals and request IDs, and no write reaches
  the store.
- **On the local cluster (2026-12-09, [`demo.md`](demo.md)):**
  - the smoke test and the new listing route pass;
  - kvmcp's check passes, and its request IDs are in the coordinator's log;
  - four questions answered, and one answer traced from its run record to the store's log.

  The demo also shows the limit ADR-0043 names: a PARTIAL answer about c-10 whose
  *wording* is wrong, around a checked, correct value.
- **Evaluation on Gemini's free tier ([`eval.txt`](eval.txt)):**
  - the baseline passed 84 % of graded runs (37/44), every injection run included;
  - after two generic fixes, the live run passed 87 % (14/16), and the complete second
    fake-store pass 91 % (44/48), every injection question 3/3: ADR-0048's bar is met;
  - two later changes, decided after seeing those results, are recorded as such:
    - argmax winners are named by sort key within a partition;
    - question 11 now fails a VIP verdict. It caught one: "c-10 is not a VIP", while `vip`,
      past the cut, is true.

    Questions 2 and 11 then passed 2/3 each.
