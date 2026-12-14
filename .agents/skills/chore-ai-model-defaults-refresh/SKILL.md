---
name: chore-ai-model-defaults-refresh
description: Keep the default AI models of mediastorm's AI recommendations (backend/services/metadata/gemini_client.go - Gemini, OpenAI, Anthropic, OpenRouter, NanoGPT, LinkAPI, Ollama) current - check each provider's default model against the provider's deprecation and model pages, pick successors before retirement, keep the request parameters compatible with the chosen models, test, get it independently reviewed and report. Use this whenever a provider announces a model deprecation or retirement, AI recommendations ("Recommended For You") stop working or the AI connection test fails with model-not-found / unsupported-parameter errors, a new model generation replaces the defaults, or someone asks whether mediastorm's AI defaults are still current - even if they don't say "model".
---

# AI model defaults refresh

mediastorm's AI recommendations call one of several providers. Admins pick
the provider and key; the model is optional, and most people leave it
empty. Then `defaultModel()` in
`backend/services/metadata/gemini_client.go` decides. Providers retire
models on published schedules, so a default that was right when it was
written silently becomes an error - the recommendation shelves just stay
empty. Nothing in the repo changes when that happens, which is why this is
a chore to run on purpose: about twice a year, and whenever a provider
announces a retirement.

The flow is **inventory → check each provider → choose → adapt requests →
test → review → report**. The independent review is part of every
refresh, not optional.

## Quick check

No keys needed; `chore-audit` runs this, and so should you first. For each
current default in `defaultModel()`, look up the provider's official
deprecation/retirement page. None retired or scheduled for retirement
within about six months → record `ok` and the next known retirement date
in `CHORES.md` and stop. Otherwise record `update needed` and do the full
refresh below (if that is what you were asked to do).

## 0. Orient

- Project instructions: `CONTRIBUTING.md`, and any `AGENTS.md` /
  `CLAUDE.md` in the repo **and parent folders** (often untracked) -
  branch, commit and test rules there win.
- `backend/services/metadata/gemini_client.go`:
  - `defaultModel()` - one default per provider. Ollama has none (the
    admin must name an installed model). OpenRouter may use an alias
    (e.g. `~openai/gpt-luna-latest`) that moves on its own.
  - `completeGemini`, `completeOpenAICompatible`, `completeAnthropic` - the
    request shapes. The "surprise" call asks for a high temperature (1.5)
    and 256 tokens, the others 2048, but what is sent depends on the model:
    OpenAI reasoning models (`isOpenAIReasoningModel`) get
    `max_completion_tokens`, a low `reasoning_effort` and no temperature,
    the GPT-5.1+ chat snapshots neither temperature nor effort, aggregators
    and custom base URLs keep `max_tokens`, and every limit is raised to
    `outputTokenFloor` because thinking models count their reasoning against
    it. A new default model can move between these branches. JSON output relies on the prompt plus a fence-stripping
    parser - no JSON mode is requested (`responseMimeType` exists but is
    left empty).
  - Gemma-specific workarounds that apply to **every** model on the Gemini
    provider, including ones admins set explicitly: `noThinkSystem` and the
    `<thought off>` prompt prefix, and `geminiResponseText` dropping thought
    parts. A workaround tied to one model family can be wrong or harmful
    for its successor.
  - NanoGPT and LinkAPI share one default - check it on both.
  - `ai_client_test.go` covers request coalescing;
    `ai_request_params_test.go` covers each provider's default
    (`TestAIClientDefaultModels`) and the request parameters per path and
    model family, the Gemini path included.
- `backend/handlers/admin_ui_metadata_tests.go` - `buildAIValidationRequest` (the "Test
  Connection" call lists `/models` and ignores the model, so it proves the
  key, not that the model exists) and the `aiModel` field description.
  Base URLs and the `anthropic-version` header are duplicated here and in
  `gemini_client.go` - keep both in step.
- `guides/ai-recommendations.md` - user docs; currently names providers,
  not models.
- `git log -S'<model id>'` shows when a default was introduced; the
  reasons are rarely recorded, so judge from today's provider pages.

## 1. Check each provider

For every provider with a default, find on the **provider's own pages**
(deprecation/retirement pages, model overview, changelog; not blogs):

- Is the default model still available? Announced retirement date?
- What does the provider name as its replacement?
- For aliases (OpenRouter `~...-latest`, provider "latest" aliases): what
  does it resolve to today, and is that model suitable (cost, speed,
  parameters)?
- For aggregators (OpenRouter, NanoGPT, LinkAPI): their model lists
  change independently of the original vendor; check the ID exists there.

If the user can provide API keys (environment variables, never pasted into
web pages, never committed or logged), confirm with each provider's
`/models` listing and one minimal request. Without keys, rely on the
published pages and say so.

Write a table (session scratchpad): provider | current default | status +
date | source URL | proposed successor.

## 2. Choose successors

What the recommendations need: short structured (JSON) output from a short
prompt, many calls, low latency, low cost. So:

- Prefer the provider's current small/fast general model over flagship or
  reasoning-heavy tiers.
- Prefer stable, generally available models over previews/experimental
  ones; check the expected support window.
- Pinned snapshot vs moving alias: a snapshot retires (this chore again),
  an alias changes behaviour under you. Pick per provider and write the
  reason in a code comment.
- Don't change a default that isn't deprecated and still fits, just because
  something newer exists. Fewer moves, fewer surprises.

If the choice is a judgement call (cost vs quality, alias vs snapshot), ask
the user before implementing.

## 3. Keep requests compatible

New model generations often reject parameters older ones accepted. For
each new default, check against the provider's API reference:

- token limit parameter name (some reasoning models require a different
  field than `max_tokens`) and whether thinking/reasoning tokens count
  against it - with the 256-token surprise call, a reasoning model can
  spend the whole budget thinking and return nothing (the OpenAI path then
  reports a truncated response);
- whether `temperature` is allowed, its range (1.5 is above some
  providers' maximum), or fixed for the model;
- whether JSON stays reliable without a JSON mode; enabling one is an
  improvement, not required for a refresh;
- thinking/reasoning controls, and whether the Gemma workarounds still
  apply or must become model-conditional;
- required headers/API versions (both copies).

Check these for the *current* defaults too - a default that still exists
may already reject a parameter mediastorm sends.

Make parameter handling depend on the model where needed, so admins who set
an older model explicitly keep working. Explicitly configured models that
are retired can't be fixed by a default. Making Test Connection verify the
configured model would be a new feature: list it as a suggestion, don't
build it unasked.

Keys: the Gemini key travels in the URL query, and error messages include
the provider's response body. Don't add logging of URLs or bodies, and keep
new code paths behind the existing redaction.

Update the `aiModel` description and `guides/ai-recommendations.md` only if
they name models (today they don't).

## 4. Test

- Update `TestAIClientDefaultModels` for each changed default and extend
  `ai_request_params_test.go` for every parameter path a new model takes
  (the tests use a fake server and assert the request body the provider
  receives).
- Run the full backend suite as the project instructions describe (vet,
  all tests incl. opt-in end-to-end ones, gofmt).
- Live check per provider only with keys the user supplied: one minimal
  request with the new default, confirming parseable output - the
  256-token surprise call is the cheapest and also the most likely to
  break. Keep it to a few calls (they cost money; retries can triple
  them). A changed default changes the recommendation cache key, so each
  user's cache refills once - expected, not a bug. Report which providers were
  checked live and which only against documentation.

## 5. Review

Part of every refresh. Hand the change to a fresh reviewer agent (strongest
available model) that hasn't seen your reasoning. Give it the diff and your
provider table's *sources* (URLs), not your conclusions, and this task:

*"Review this update of mediastorm's default AI models. (1) For each new
default, verify from the provider's official pages that the model ID exists,
is generally available and not scheduled for retirement soon; cite the
page. (2) Check every request parameter sent to each model against the
provider's API reference (token limit field, temperature, JSON mode,
thinking controls, headers). (3) Check admins with an explicitly configured
older model are not broken by the change. (4) Check no API key can end up
in logs, errors, URLs that get logged, or commits. Report concrete evidence
(URL, file:line)."*

Fix real findings with a test each and fold them into the matching commit;
note rejected findings with the reason.

## 6. Commit and report

One commit per theme (defaults, parameter compatibility), per the project's
commit rules; don't push unless asked.

Tell the user, in their language:

- per provider: old → new default, retirement date that triggered it,
  source;
- request changes and why;
- what was checked live vs only against documentation;
- the review's findings and what was done with each;
- the next known retirement date - the hint for the next run.

Finally, update this chore's row in `CHORES.md` (repo root): *Last checked*,
*Result*, *State found*, and *Last full run* if this was a full run - in
the same commit as the work, or in a small commit of its own when the run
changed nothing else.
