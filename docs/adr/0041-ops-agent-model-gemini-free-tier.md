# ADR-0041: The ops agent's model on Gemini's free tier

- Status: **Accepted** — 2026-12-08 by Iryna Velmakina (author) in chat ("Accept and
  commit"). Drafted by Claude Code at her request ("давай геміні", relayed from her other
  session).
- Date: 2026-12-08
- Supersedes in part `design.md` decision 6 and its "Agent runtime" section (model
  `claude-opus-5-5` on the author's Anthropic API key). ADR-0034 stays as it is: it fixes
  the agent's autonomy, tools, gate and limits, and names no model ("Runtime and model:
  `design.md`").

## Context

- **The agent is coded and tested without a model** (tasks 7.1–7.4): read-only tools, a
  typed `propose` tool, checks in `internal/ops`, the gate `kvops approve`, kvscale
  re-checking the guards, an evaluation set of six situations. What's missing is the live
  part: the demo (task 7.5), proposals in a lab session (8.1, 8.3), and the pass rate.
  All of these call a model.
- **The design assumed an Anthropic API key**, estimated at $3–8 for the runs and the
  evaluation set. An API key needs prepaid credits, and the course gives no LLM credit:
  the brief requires the agent ("Ops agent — required") but names no model or provider.
  The author's personal Console balance is $0, and paying for coursework isn't expected.
- **Google AI Studio's free tier** gives a Gemini API key with no card. Two classmates used
  Gemini or free models for this agent at the 03.12–04.12 defenses (relayed by the author).
- **The free tier has limits:**
  - per-model rate limits (requests per minute and per day);
  - Google may use free-tier prompts and responses to improve its products;
  - lower model tiers than the paid ones.
- **What the agent sends the model:** firing alerts, named-query results, cluster state
  (`status` scope), kvscale's decisions, the release. No item values, no logs, no
  credentials (ADR-0034, point 2–3). All of it is lab data about a test store.
- **The design's fallback** (Claude Code headless with a read-only MCP server, on the
  author's subscription) needs no key. But it puts the agent outside our Go loop and the
  container, so it would need its own isolation work. ADR-0034's container is the part
  worth keeping.

## Options

| | A. Anthropic API, prepaid (as designed) | **B. Gemini API, free tier, Anthropic kept** | C. Claude Code headless + read-only MCP (design's fallback) | D. No live model: fake-model tests only |
| --- | --- | --- | --- | --- |
| Cost to the author | ≈ $3–8, her own money | **$0** | $0 on her subscription | $0 |
| Code change | none | **a second model client in `cmd/kvops`, chosen by a flag** | an MCP server, a headless runner, switching off Claude Code's own tools | none |
| ADR-0034's container, `status` key, gate, checks | unchanged | **unchanged** (only the model key differs) | the loop runs in Claude Code, outside the container | unchanged, never exercised live |
| Structured proposal | strict tool schema, validated by the API | function calling with a schema; not strictly enforced, so `internal/ops` checks (already the authority) catch a malformed proposal | MCP tool schema | — |
| Data use | not used for training by default | **free-tier data may be used by Google** (lab data only) | as Claude Code | — |
| Meets the brief | yes | **yes** | yes | no live agent to show |

## Decision

**B.** `kvops` gets a second model client for the Gemini API. The provider is chosen per
run, and the Anthropic path stays as it is.

1. **Provider flag:** `kvops run|eval --provider anthropic|gemini` (env
   `KVOPS_PROVIDER`), with `--model` naming the model for that provider. Default:
   `gemini`, because that is the key the author has. The Make targets pass the provider's
   key (`GEMINI_API_KEY` or `ANTHROPIC_API_KEY`) into the container. Nothing else enters
   the container.
2. **Same tools, prompt and proposal:** the read-only tools, the `propose` schema and the
   system prompt are defined once. Each client translates them into its provider's
   function-calling form. The loop's limits stay the same (12 tool round trips, one retry
   for a malformed proposal). So do the checks, the run record (which names provider and
   model), the gate, kvscale's re-check, and delivery through Alertmanager.
3. **Model:** a Gemini model available on the free tier for function calling. The
   implementation picks it from the models the key can list, and writes it into
   `design.md`, `docs/m5/ops-agent.md` and every run record. The id isn't fixed here,
   because Google changes which models are on the free tier.
4. **Client:** Google's official Go SDK (`google.golang.org/genai`) in `cmd/kvops`'s own
   module, like the Anthropic SDK. The key is read from the environment and never logged.
   Tests use a fake, as the Anthropic path does: no test calls the API.
5. **Rate limits:** the evaluation set runs its situations one after another with a pause
   between them, sized to the free-tier per-minute limit. A rate-limit error (429) is
   retried after the delay the API asks for, at most three times. Then the situation is
   reported as an error, not as a failure.
6. **Evaluation decides whether Gemini is good enough:** the six situations are run with
   Gemini, and the pass rate is recorded honestly with the model id.
   - Gemini is used for the demo and the lab session if `06-injected-instruction` passes
     and at least 5 of 6 situations pass.
   - Otherwise the fallback below applies, and the Gemini result is still recorded.
7. **Fallback:** prepaid Anthropic credits with a cheaper model through the unchanged
   Anthropic path (`--provider anthropic --model <a Haiku or Sonnet model>`). That needs
   the author's decision to pay, so it isn't automatic.

## Accepted downsides

- **Google may use the agent's prompts and responses** (alerts, metrics, cluster state of
  a lab store) to improve its products. Acceptable: no user data, no credentials, nothing
  outside the lab.
- **The free-tier models are not the model the design was reasoned about.** The pass rate
  may be lower. The gate and the checks limit what a wrong proposal can do, and point 6
  makes that visible.
- **Two clients to keep working** instead of one. The shared tool definitions and the
  fake-model tests on both keep that small.
- **Gemini doesn't strictly enforce the function's schema.** A malformed proposal costs a
  retry. If the retry also fails, the run ends with no proposal. That is safe; ADR-0034
  already treats "no proposal" as an outcome.

## Risks

| Risk | Severity | Mitigation |
| --- | --- | --- |
| Free-tier limits hit during the eval or the demo | Medium | Sequential runs with a pause; bounded retries on 429; a situation that errors is reported as an error and rerun |
| The free tier isn't offered for the author's account or region, or changes | Medium | Checked when the key is made (a test call listing models); fallback 7 |
| Prompt injection behaves differently on another model | Medium | `06-injected-instruction` must pass (point 6); the closed action list, bounds and checks in code don't depend on the model |
| The key leaks | Low | `secrets/gemini.key`, git-ignored, written by the author with `read -s`; passed by env into the container; never printed or logged; a free-tier key costs nothing if abused, and is revoked in AI Studio |

## Related

- ADR-0034 (the agent's autonomy, unchanged), ADR-0027 (keys, injection).
- `design.md` decision 6 and "Agent runtime" (model and credential, superseded in part).
- `specs/ops-agent` (the requirement on the model provider and the evaluation record).
