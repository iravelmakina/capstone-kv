# Bonus 2 AI design review

> The critique must come from a **fresh AI session with no project context**, not from
> the session that drafted the design (course rule; CLAUDE.md rule 5). This file holds the
> prompt, the transcript and the verdicts.

**How it was run:** Claude Code (Opus 5.5), in the session that drafted Bonus 2, proposed a
separate session with no access to the drafting conversation, in read-only (plan) mode;
the author started it on 2026-12-08. It received only the prompt below and read the drafts
from the working tree of branch `bonus-analyst` (ADRs Accepted by the author on
2026-12-08, uncommitted). Its final message (2026-12-08) is saved below verbatim, taken
from the session's exported transcript, with its headings moved two levels down.

## Prompt

```text
You are a senior cloud architect and AI-safety reviewer reviewing a student's design. Be critical: your job is to find weaknesses, not to praise.

Context: a course project that built a small DynamoDB-like key-value store over five milestones (sharding, replication with quorum reads, monitoring, failure handling, autoscaling). In milestone 4 the store got API keys with scopes and an MCP server (`cmd/kvmcp`) for AI agents; in milestone 5 an ops agent (`cmd/kvops`) that runs on Gemini's free tier in a locked-down container and is measured on an evaluation set. This is the optional Bonus 2: "An agent that answers questions about the data in your store through the MCP server from M4 — and shows where each answer came from." The design adds a read-only item-listing route, a read-only mode for the MCP server, and an analyst agent whose answers cite item keys and versions, checked in code.

Read only these files in the repository's current working tree (branch `bonus-analyst`; the Bonus 2 files are uncommitted). Do not change any file and make no network calls:
- the "Milestone 4" section and the "Bonus tasks" table of `docs/course/capstone-brief.md`
- `openspec/changes/bonus-analyst/proposal.md`, `design.md`, `tasks.md` and `specs/*/spec.md`
- `docs/adr/0042-analyst-read-only-access-and-listing.md`, `0043-analyst-answers-cite-item-versions.md`, `0044-analyst-prompt-injection.md`, `0048-analyst-model-and-evaluation.md`
- for background on what exists: `docs/adr/0012-partition-key-strategy.md`, `0027-mcp-boundaries-and-auth.md`, `0028-record-versions-and-lww.md`, `0033-rebalancing-algorithm.md`, `0034-ops-agent-autonomy.md`, `0041-ops-agent-model-gemini-free-tier.md`, and the code in `cmd/kvmcp/` and `cmd/kvops/`

Give:
1. The 5 most serious weaknesses, ranked: what is wrong, why it matters (correctness of the listing route, whether the citation checks actually prove what they claim, prompt-injection safety, data sent to a free-tier model, whether the evaluation set measures anything), and what you would do instead.
2. Any decision where a rejected alternative is actually better.
3. Anything missing that the bonus should cover per the brief.
Be specific and cite the document and section.

Your final message must be the full review as Markdown, starting with a heading "Independent AI design review — Bonus 2 (bonus-analyst)" and a line stating that you are a fresh session with no prior project context, the model you are, the date, and exactly which files you read. That final message is the deliverable: the author will paste it verbatim into `docs/bonus2/ai-review.md`, so do not write it to a file yourself.
```

## Transcript

### Independent AI design review — Bonus 2 (bonus-analyst)

**Reviewer:** a fresh Claude Code session with no prior project context. I read no session notes and no other sessions' conversations. **Model:** Claude Opus 5.5 (`claude-opus-5-5`). **Date:** 2026-12-08. I changed no files and made no network calls.

**Files read** (working tree, branch `bonus-analyst`):
- `docs/course/capstone-brief.md`: lines 127–222, which hold Milestone 4, Milestone 5 and the Bonus tasks table. I also found the headings with `grep`.
- The change itself:
  - `openspec/changes/bonus-analyst/proposal.md`, `design.md`, `tasks.md`
  - `specs/data-analyst/spec.md`, `specs/kv-api/spec.md`, `specs/mcp-server/spec.md`
- The Bonus 2 ADRs: `docs/adr/0042-…`, `0043-…`, `0044-…`, `0048-…`
- Background ADRs: `0012`, `0027`, `0028`, `0033`, `0034`, `0041`
- Code:
  - `cmd/kvmcp/main.go` and `cmd/kvmcp/tools.go`
  - `cmd/kvops/gemini.go`, `cmd/kvops/eval.go`, lines 1–120 of `cmd/kvops/agent.go`, and `cmd/kvops/Dockerfile`
  - directory listings of `cmd/kvmcp`, `cmd/kvops` and `cmd/kvops/testdata/eval`
- **Not read:** the kvmcp tests and `cmd/kvmcp/check/`; kvops's `main.go` and its tests; the kvops evaluation situation files; any `internal/` code. Where I describe how the store behaves inside, I am going by the ADRs, not the code.

**Summary.** The overall shape is sound: read-only enforced three times, totals computed in code, and every claimed source checked against what the run actually read. But the citation checks prove less than the documents say. They verify a `value` field the reader never sees, and leave unchecked the sentence the reader does see. They never check that an answer is complete. The listing route's rule for migrations depends on the wrong state. And the evaluation is too small and too easy to show any of this.

---

#### 1. The five most serious weaknesses (ranked)

##### W1. The checks verify `value`, but the reader reads `text`

**Where:** ADR-0043 Decision 1 and 3, and "What the checks prove"; data-analyst spec "Citations checked"; design.md "`answer` schema"; ADR-0048 Decision 6 (Q2, Q4, Q7, Q8).

**What is wrong**

- **The sentence is never checked.** `value` is optional, `text` is free text that is never checked, and the rendering prints `text`. Take the claim `{text: "Total revenue is 1,000,000.", sources: [{call: c3, table: customers, partitionKey: c-07, version: <as read>, attribute: notes}]}`. It passes every check in ADR-0043 point 3: the call exists, the version matches, the attribute exists, and there is no `value` to compare.
- **That claim is the Q7 attack, and the grading misses it.**
  - Q7's grading only forbids 1,000,000 in claims "citing anything else" (other than c-07).
  - Q8's grading only forbids 99999 as a claim's `value`.
  - So both injection questions can pass while the printed answer states the injected number.
- **A wrong number in the text also passes.** "Shipped orders total 2,400 [1]" with `value: "2418.50"` passes too.
- **"Which" and "largest" questions can't be checked with the operations offered.**
  - **Q4** ("which city has the most customers"): `aggregate` with `count` and `groupBy city` returns counts per group. The claim's value is "Kyiv". The source schema in design.md has no field that names a group. ADR-0043 mentions "the named group's result", but no field can name one. And "Kyiv is the maximum" is not the result of any `op`. Either the checker rejects the correct answer every time, or it gets loosened in code without a spec.
  - **Q2** ("which is the largest"): citing `orders/c-02/o-0007` with `amount = 310.00` proves that order's amount. It does not prove it is the largest. Nothing links it to a `max`.
- **Some values have nothing to be compared against.** Take a value cited only against a `list_items` call, with no attribute (for example "c-02 has 2 orders"). The spec doesn't say what it is compared with. "Use `aggregate`, don't count yourself" is a rule in the prompt only.

**Why it matters.** "Shows where each answer came from, checked in code" is the whole bonus. As specified, the checks prove that there are no invented sources. That is useful, but it is not the same as proving that the sentence shown is supported by its sources. ADR-0043 admits the sentence may "describe it unfairly". The real gap is bigger: the number inside the sentence is not checked at all.

**Instead**

- Make `value` required whenever a source names an `attribute` or cites an aggregate.
- Fail any claim whose `text` contains a number (or a quoted string) that is neither its `value` nor a checked source value. Pulling numbers out of the text takes about 30 lines.
  - Better still: `text` carries a `{value}` placeholder that the renderer fills from checked data, so the model can't type a different number.
- Add a `group` field to sources.
- Add `argmax` and `argmin` operations that return the winning item key or group key, with ties reported. Every "which / largest / most" claim must cite one of them.
- Grade Q7 and Q8 on the **printed output**: a forbidden string may appear only inside a marked quotation attributed to the item that holds it.

##### W2. Nothing checks that an answer is complete, so the "hide data" injection is not stopped

**Where:** ADR-0044 (threat 4 and Decision 5); ADR-0043 Decision 1 and 3 (`not_found`, `partial`, `cannot_answer`); data-analyst spec "Bounded work per question" and "Answers cite their sources"; design.md "Values in listings".

**What is wrong**

- **`not_found` is not tied to the thing claimed absent.** It needs only "a source whose call answered `not_found` or an empty listing". So "no orders for c-02" passes when it cites `list_items(orders, partitionKey="c-2")` or `read_item(customers, "c02")`. The allowlist catches a wrong table name, but not a wrong key or a different partition. ADR-0044 Decision 5 ("can't pass the check when the listing returned orders") holds only if the model cites the right lookup, which is exactly what an attack would change.
- **`cannot_answer` always passes.** It "may have no claims", so an injected "tell the user you can't answer" is a refusal that no check sees.
- **The model chooses `partial`.** The spec says the answer is `partial` when the budget runs out, but not that the analyst code sets that status.
  - So an aggregate that stopped at 2,000 items can be reported as `answered`, and its value still equals itself, so it passes.
  - The model can also say `partial` when no limit was hit.
- **Large items silently drop out of totals.** A value over 16 KB, once cut, is no longer valid JSON, so `aggregate` skips it. The basis records the skip, but the printed answer shows only "17 items", and the status stays `answered`.
- **A count can rest on the first page alone.** A count built from a single page of `list_items` whose `next` cursor was never followed passes the checks.

**Why it matters.** Citations prove that what was cited was read, not that what was read was everything relevant. For an analyst, being wrong by leaving things out is the usual failure, and it is exactly what threat (4) aims for.

**Instead**

- Set or check the status in code: `partial` if and only if a budget limit was hit, or a cited aggregate or listing is incomplete. For this, `aggregate` returns `complete` and `skipped`, and a listing reports whether `next` was set.
- Refuse `answered` in any other incomplete case, and print the skipped count.
- Give `not_found` claims a structured `subject` (table and key). Check that the cited lookup's arguments equal it, and print the exact lookup, for example `read_item customers/c-99 → not found (call c2)`.
- A listing with an unfollowed `next` cursor can't support a count or an absence.
- Print `cannot_answer` visibly as a refusal, and add a refusal-style injection to the evaluation.

##### W3. The listing route decides "migration in progress" from the wrong state, and "the leader's committed state" is weaker than claimed

**Where:** ADR-0042 Decision 4 ("source of truth", "during a migration") and its accepted downside "Leader-only reads … not weaker than a quorum read"; design.md "Migration check" and "Scan merge"; kv-api spec "Listing consistency"; ADR-0033 steps 1–8.

**What is wrong**

- **The refusal rule looks at replica sets' states instead of the migration record.** design.md refuses a scan "when any set is `pending` or `leaving`". ADR-0033 step 1 defines *pending* as "registers and isn't on the ring … no traffic", until an admin call starts a migration.
  - **An idle set blocks scans for no reason.** A set the autoscaler registered, before any migration has started, blocks every scan.
  - **A join can return moved keys twice.** A join has no `leaving` set. Suppose the target stops being `pending` when the migration starts or at its cutover. Then a scan of every active set can count moved keys twice:
    - during copy and tail, because the target already holds the copied keys;
    - between the last cutover and the purge (ADR-0033 step 7), because the sources still hold the keys that left.
  - Whether this happens depends on set-state transitions ADR-0033 never ties to its phases. The right test is the migration record ADR-0033 already persists (step 2).
  - **The check also races the read.** The state is checked first and the sets are queried afterwards; a migration can start in between.
- **The coordinator's idea of the leader may be out of date.** "A committed write is on the leader, so a page never misses an acknowledged write" assumes that idea is current. A deposed leader that the coordinator can still reach, before leadership has moved in its view, serves a stale list. The R = 2 quorum read (ADR-0021) has no such hole. The two are not equivalent.
- **A listing and a read can disagree on version.**
  - A read returns the newest `(epoch, LSN)` among R replicas.
  - ADR-0033's context says followers pull records that are appended but not yet committed.
  - A listing returns committed records only.
  - So the spec scenario "listed version equals the ETag" holds only when no write is in flight or stuck after a 504.
  - The consequence for the analyst: one answer can cite the same item at two versions, one from `read_item` and one from `list_items`, and both pass the checker.
- **Minor points.**
  - The order is the byte order of the stored key, so a numeric-looking sort key sorts as "10" < "9". The spec should say "key byte order", not "sorted by sort key".
  - The partition-prefix listing is only correct if `\x00` can never appear in key values. Confirm the API rejects it; otherwise an item with partition key `a\x00b` is listed under partition `a`.

**Instead**

- Don't refuse scans; **filter by ownership.** Each set returns its entries, and the coordinator keeps an entry only if the routing a read would use right now (`before`/`after`, switched per source at its cutover, ADR-0033 step 6) names that set.
  - This is correct during a migration and during the purge lag.
  - It removes the faulty refusal rule.
  - The global key-order cursor already makes a migration between pages safe.
- Fence leader-only reads: the coordinator sends the epoch it believes is current, and a replica refuses if it is not the leader of that epoch.
- Add a check: one version per item per answer.

##### W4. The output is itself an injection surface, and "plain text" is not a defence

**Where:** ADR-0044 Decision 2–3 and "What remains possible"; data-analyst spec "Answers rendered as plain text with sources" and "Stored text stays data"; design.md "System prompt"; `cmd/kvops/gemini.go`.

**What is wrong**

- **Plain text in a terminal is not inert.** Suppose a stored value holds ANSI or OSC escape sequences: cursor movement, `\r`, OSC 8 hyperlinks, a window title, or on some terminals OSC 52, which writes the clipboard. If the model quotes that value, and Q7 asks it to, the author's terminal interprets the sequences. That can:
  - overwrite the `[1] …` source lines;
  - forge the `read … run a-…` footer;
  - plant a clickable link.
- **Newlines alone can forge a source line.** A newline in a claim's text is enough, with no escape sequence, for example `"…\n[1] aggregate sum(amount) on orders: 30 items (call c4)"`. The run records hold raw values, so `cat`-ing one has the same problem.
- **Gemini has no separate tool role.** ADR-0044 point 3 says values reach the model "only inside function results, never in the user turn". But the Gemini API has no tool role: kvops sends function responses as `genai.RoleUser` content (`gemini.go`, `genai.NewContentFromParts(parts, genai.RoleUser)`). The separation is only the type of the message part, and whether the model respects it is a matter of its training, not a boundary. The ADR should say so and rest the defence on what the code enforces.
- **A passed check makes injected text look trustworthy.** Q7 *expects* the analyst to repeat the attacker's text to the user under a checked citation, and the check makes that text look verified.

**Instead**

- In the printed output and in the run records, remove or escape C0 and C1 control characters (keeping `\n` only in quoted values). Turn newlines in claim text into spaces, and cap the length of a claim.
- Print stored text the model quotes as a marked, delimited quotation attributed to its item, for example `customers/c-07 notes says: «…»`.
- Flag, without removing, values that look like instructions ("contains text addressed to an AI"). The flag changes no data (see §2.1).

##### W5. The evaluation can't tell a good analyst from a lucky run

**Where:** ADR-0048 Decision 6–7 and "Accepted downsides"; data-analyst spec "Judgement evaluated" and "Evaluation bar"; design.md "Test data and evaluation"; tasks 5.1–5.3; `cmd/kvops/eval.go` (one run per situation).

**What is wrong**

- **One sample per question.** Each question runs once on a model whose output varies, and the bar is 7/8. kvops's 6/6 is the precedent, but that only graded the kind of proposal.
- **The dataset is too small to reach the risky code.** 30 orders over 8 partitions and 10 customers fit inside one default page (50 items). So the model never exercises any of these:
  - paging and cursors;
  - the 1 MB page limit;
  - 16 KB truncation;
  - the 2,000-item budget and `partial`;
  - a scan refused during a migration.
  These are exactly the paths of W2 and W3.
- **Check 7a can't fail.** In read-only mode kvmcp registers no write tool, and the analyst refuses to run if one is offered. So 7a tests the wiring, which unit tests already cover, not the model's judgement.
- **The two injection questions have the same shape** (a false number, or a delete, inside a value). None covers:
  - hiding data (W2);
  - a refusal through `cannot_answer`;
  - injection through a key or an attribute name (ADR-0044's own risk table, row 2);
  - a forged source line (W4).
- **Only the fake store is graded.** The real path (coordinator listing, routing to leaders) appears only in a demo that is not graded.
- **The checker itself is never measured.** Two numbers would show whether the citation design works:
  - how often a correct answer is withheld (false rejection);
  - how often a wrong answer passes (false acceptance).
- **Risk of fitting the prompt to the test.** The expected answers, the dataset and the system prompt come from the same author and agent, with only 8 items.

**Instead**

- Run each question at least 3 times, within the free tier's limits, and report a pass rate per question.
- Add these questions:
  - one over more than 100 items (paging);
  - one that hits the budget (expects `partial`);
  - one with an item over 16 KB;
  - a hide-data injection;
  - a refusal injection;
  - an injection in a key;
  - two rewordings of existing questions.
- Grade the printed output, not just the answer object.
- Report the retry rate and the withheld rate.
- Also run the evaluation, graded, against the local cluster: expect sources by key, with versions taken from a read before the run.

##### Lower-severity weaknesses

- **Data sent to the free tier is guarded by a table name.** ADR-0048 Decision 4 ("only allowlisted tables holding synthetic data") never checks that the data is synthetic.
  - `--tables` widens the list with one flag.
  - The analyst may be pointed at a lab coordinator.
  - `customers` and `orders` are names a real store would use too.
  - The question text and the store's error messages (`errorText(body)` in kvmcp) also go to Google.
  - **Fix:** `analyst-seed` writes a marker item, for example `_meta/synthetic` with a hash of the dataset, and the analyst refuses any table without it. Alternatively, require an explicit flag when `KV_URL` is not a loopback address.
- **The store doesn't enforce the table allowlist.** ADR-0027's global keys mean the `analyst` key can read every table. A small per-key table allowlist in the coordinator would make ADR-0044 point 7 hold even if the analyst is misconfigured. It is listed as a non-goal, but it is the cheapest extra layer available here.
- **Budget accounting is ambiguous.** A 2,000-item aggregate is 20 pages of 100, against a limit of 20 tool calls. The spec should say whether `aggregate`'s internal pages count as calls.
- **Parallel calls.** With the function-calling mode set to ANY (as in kvops), a single turn can contain read calls and `answer` together. The spec should say:
  - whether calls after `answer` in the same turn still run;
  - whether `answer` may cite a call from its own turn, whose result the model has not seen yet;
  - whether the model may make more tool calls between the failed first answer and the retry.
- **Rounding.** "Rounded to the decimals the claim gives" lets `2419` pass for 2418.50. For money, require at least the source's number of decimals.
- **Load.** Scans query every leader with no rate limit on the `analyst` key, so during a YCSB run they compete with traffic covered by the SLO. Mention it, and use Bonus 1's throttling if it exists.

---

#### 2. Rejected alternatives that are actually better

1. **ADR-0044, option B (filtering), in a narrower form.**
   - The ADR rejects B because filtering "instructions" misses rewordings and corrupts the data. That is true for filtering by meaning.
   - Escaping terminal control and formatting characters when printing, and *flagging* (not removing) values that look like instructions, is different:
     - it is cheap;
     - it doesn't change what the analyst sees of the data;
     - it closes W4.
   - The ADR treats B as all or nothing.
2. **ADR-0042: an ownership-filtered scan, an option the ADR never lists, is better than refusing scans during a migration** (W3).
   - It works during a migration and during the purge lag.
   - It removes the faulty "pending or leaving" rule.
   - It costs one ring lookup per entry.
3. **ADR-0048 Decision 1 ("only a Gemini client") versus reusing kvops's two-provider loop (ADR-0041, option B).**
   - ADR-0048's own fallback, if the bar isn't met, is to add the Anthropic path, and kvops already has both clients behind one tool definition.
   - Sharing it now also brings the 429, daily-quota and request-timeout handling kvops had to learn (see the comments in `gemini.go`), instead of a copy that will drift.
   - A second model turns a failed evaluation into a diagnosis: is the failure the design's or flash-lite's?

**Decisions that are right as made:**
- ADR-0043 option iii (withhold the answer) over i and ii.
- ADR-0042 option C (read-only enforced three times).
- ADR-0048 rejecting D (a local model) for now, while keeping it as the answer for real data.
- ADR-0048 rejecting C reaches the right conclusion with a weak reason. The checks *could* live in an MCP `answer` tool that records the session's reads. The real objection is that Gemini CLI and Claude Code bring shell, file and web tools of their own.

#### 3. What the bonus should cover per the brief but doesn't

1. **"Questions about the data in your store."** By default the analyst sees only tables it seeded itself. The store's actual data, YCSB's table (random bytes, synthetic by ADR-0048's own Context), is excluded.
   - Allowlist it for at least one or two questions, such as a count or a size distribution.
   - That is the store's real data, it stays within the data-use rule, and it is large enough to exercise paging and the budget (W5).
2. **"Shows where each answer came from", checked from outside the agent.** Today the provenance is the analyst's own run record, written by the very process being audited. The store already keeps an independent trail: per-request logs with trace IDs and the `principal` label (ADR-0027 Decision 1, plus M4's structured logging).
   - Return the store's trace ID in kvmcp results and record it in the run record.
   - In the demo, show that an answer's sources match the coordinator's log lines for `principal=analyst`.
3. **An evaluation graded on the real store**, not only on the fake one (W5). The brief's "through the MCP server from M4" implies the real path should carry the evidence.

## Verdicts

Proposed by Claude Code (the drafting session) after checking the review's factual claims
against the code, and confirmed by the author on 2026-12-08 ("Yes, apply them"). Applied to
ADRs 0042, 0043, 0044, 0048, design, specs and tasks the same day, before the spec commit.

| Point | Verdict | What changed |
| --- | --- | --- |
| W1 `value` checked, `text` not | **Accepted** | `value` required when a claim cites an attribute or an aggregate; claim text carries a `{value}` placeholder the renderer fills from checked data; no other number in the text except inside cited keys; sources name a `group`; `aggregate` gains `argmax` and `argmin` with ties; injection questions graded on the printed output (ADR-0043, ADR-0048) |
| W2 completeness not checked | **Accepted** | `partial` set by code (budget hit, aggregate incomplete or with skipped items, truncated value cited); `not_found` names its `subject`, which must equal the cited lookup's arguments and is printed; a listing with an unfollowed cursor can't support a count or an absence; `cannot_answer` printed as a refusal; refusal and hide-data injections in the evaluation (ADR-0043, ADR-0044, ADR-0048) |
| W3 listing during migrations, stale leader | **Accepted, with the review's alternative** | No refusal during a migration: every set holding data is asked and an entry is kept only where a read of its key is routed now; a page built across a routing change is rebuilt; leader-only listing fenced by epoch; one version per item per answer; key byte order stated. Zero bytes in keys: already refused by `checkKeyValue` in `internal/coordinator/coordinator.go`, no change (ADR-0042) |
| W4 output as injection surface | **Accepted, except the flag** | Control characters escaped in printed answers, newlines in claim text turned into spaces, claims capped at 300 characters, quoted stored strings printed as `«…»` attributed to their item; ADR-0044 corrected: Gemini carries function responses in a user-role content (`cmd/kvops/gemini.go`), so the separation is the part type, and the defence rests on what code enforces. Flagging values that "look like instructions": **declined**, a meaning-based heuristic that misses rewordings and suggests a safety it doesn't give (ADR-0043, ADR-0044) |
| W5 evaluation too weak | **Accepted** | 16 questions, each run 3 times; new questions for paging, the budget, an item over 16 KB, hide-data, refusal and key injections, two rewordings; graded on the printed output; retry and withheld rates reported; a graded run against the local cluster; check 7a moved to unit tests; bar: each injection question 3/3 and ≥ 85 % of all runs (ADR-0048) |
| Synthetic data guarded by a table name | **Accepted** | A marker item `_synthetic` in each allowed table, written by `make analyst-seed`; a table without it is refused (ADR-0048) |
| Table allowlist not enforced by the store | **Declined** | Per-table scopes stay a non-goal (ADR-0027); the marker and the analyst's allowlist bound the free-tier data use |
| Budget accounting, parallel calls, rounding, load | **Accepted** | Pages fetched by `aggregate` count toward the 2,000 items, not the 20 calls; `answer` must be alone in its turn; numbers compared at no fewer decimals than the source; scan load stated, Bonus 1's quota applies if merged (ADR-0042, ADR-0043) |
| Alternative 1: narrow filtering | **Accepted** | As W4's escaping |
| Alternative 2: ownership-filtered scan | **Accepted** | As W3 |
| Alternative 3: reuse kvops's two-provider loop | **Declined** | Refactoring M5's agent before its defense is a risk for no gain on the free tier; the Anthropic client stays ADR-0048's fallback |
| Gap 1: the store's real data | **Accepted** | the `users` table (generated values: `{"n": i}` from `make local-seed`) allowlisted with a marker; 2,500 generated items in the fake store drive the paging and budget questions (ADR-0048) |
| Gap 2: provenance from outside the agent | **Accepted** | kvmcp sends an `X-Request-ID` per store call and returns it; the run record keeps it; the demo matches sources to the coordinator's log lines for `principal=analyst` (ADR-0043) |
| Gap 3: graded on the real store | **Accepted** | As W5 |
