# Configuration Reference

atcr reads configuration from a user file, optional project files, and embedded defaults, resolved by a strict precedence chain. Every file is strictly parsed: **unknown keys are load errors**, so configs stay typo-safe, and every validation failure surfaces in a second at load time — not after a 10-minute timeout. All faults in a config are reported together (each naming the file that defined the offending entry), so you fix them in a single pass rather than one error per run.

| File | Scope | Holds |
|------|-------|-------|
| `~/.config/atcr/registry.yaml` | User | Providers, agents, and user-level defaults for the shared review settings. Personas live as `.md` files beside it. Can instead be fetched from a shared URL — see [Shared team registry](#shared-team-registry-remote-registryyaml). |
| `.atcr/config.yaml` | Project | The agent roster (which agents run, in which lane) and project defaults. Written by `atcr init`. |
| `.atcr/registry.yaml` | Project (optional) | Project-defined providers and agents, merged over the user registry (project entries win by name). Lets a repo ship a self-contained review setup. See [Project registry overlay](#project-registry-overlay). |
| `~/.config/atcr/trusted_providers.yaml` | User | Allow list pinning which project-defined providers may receive a key. Managed by `atcr trust`. |

## Three concepts, deliberately decoupled

- **Provider** — an OpenAI-compatible endpoint + key environment variable. See [providers.md](providers.md).
- **Persona** — a named prompt: lens, personality, severity rubric. atcr ships nine (bruce/generalist+correctness, greta/algorithmic, kai/architecture, mira/production, dax/tests+error-paths, otto/style+idiom, ingrid/idiomatic-style+conventions, penny/performance+resource, sasha/security+injection); `atcr init` writes editable copies into `.atcr/personas/`.
- **Agent** — a provider+model binding that references a persona. Fallback agents reference the *same persona* — a fallback is by construction the same lens on a different model, never duplicated prompt text.

## `registry.yaml` (user level)

```yaml
providers:
  openrouter:
    api_key_env: OPENROUTER_API_KEY
    base_url: https://openrouter.ai/api/v1

agents:
  bruce:
    persona: bruce
    provider: openrouter
    model: anthropic/claude-3.7-sonnet
    temperature: 0.3
    timeout_secs: 600
    fallback: bruce-backup
  bruce-backup:
    persona: bruce
    provider: openrouter
    model: anthropic/claude-3.5-haiku

# Optional user-level defaults (the tier between project config and embedded defaults):
payload_mode: blocks
timeout_secs: 600
payload_byte_budget: 524288
max_parallel: 10
max_cache_bytes: 52428800
fail_on: HIGH
# Retry/backoff (Epic 4.6) — registry (global) tier only; not carried by project config or CLI.
max_retries: 5
initial_backoff_ms: 500
```

### Provider fields

| Field | Required | Notes |
|-------|----------|-------|
| `api_key_env` | yes | Name of the environment variable holding the key. Must be a valid POSIX env var name (`^[A-Za-z_][A-Za-z0-9_]*$`). The key is **never stored in config** — it is resolved from the environment at invoke time. |
| `base_url` | no | An `http`/`https` URL. Must not embed credentials (userinfo). |

### Agent fields

| Field | Default | Notes |
|-------|---------|-------|
| `provider` | (required) | Must name a provider defined above. |
| `model` | (required) | Model id at that provider. |
| `persona` | agent name | Selects the prompt; resolution chain below. |
| `temperature` | 0.7 | Must be within `[0, 2]`. |
| `timeout_secs` | inherited | Covers the whole invocation. When unset, the agent inherits the resolved shared timeout (precedence chain); set it to override per agent. Must be within `1..86400`. |
| `rate_limited` | false | `true` places the agent in the serial lane. |
| `fallback` | — | Another agent name, tried when this one fails. Chains are validated at load (dangling refs and cycles fail fast). |
| `payload` | inherited | Per-agent payload mode override (`diff`, `blocks`, `files`). When unset, inherits the resolved shared payload mode. See [payload-modes.md](payload-modes.md). |
| `max_context_lines` | *derived from the model's context window* | Per-agent cap on a single chunk's diff line count, used **only** when `review_strategy: chunked` (ignored in `bulk`). The fan-out bin-packs the persona's diff into chunks no larger than this and sends one call per chunk, so a lower value means smaller, more focused context (and more requests); a higher value packs more per call. **When unset, the budget is derived per agent from that agent's model context window** — `ChunkMaxLines` = `EffectiveByteBudget(model, declared) / 64`, so a small-window model gets more, smaller chunks and a large-window model gets fewer, larger ones from the same diff. At the conservative `32768`-token default window this derivation yields 1120 lines: that is the *derived value at the smallest window*, not a fixed default, and the `1500` `DefaultMaxContextLines` constant is separate from this derived value (an unset field never falls back to it). Declaring [`context_window_tokens`](#agent-fields) raises the window that derivation reads, and so raises this budget (a `128000` declaration yields 6328 lines). **Setting this field explicitly OVERRIDES that derivation** and pins every agent to a constant regardless of its model — use it only when you specifically want to defeat per-model scaling. It overrides **only the per-chunk line budget under `review_strategy: chunked`** — a `context_window_tokens` declaration still drives the payload byte budget, the bulk fall-through, the fallback budget, and the recorded sizing, so the two fields do not cancel each other out. (In the default `bulk` strategy this field is ignored entirely, so there it overrides nothing at all.) Must be within `1..1000000`. The cap is measured against a chunk's **delivered** line count — every line dispatched, engine-rendered preamble included — not against the named file's own diff. A single file larger than this cap is still sent as its own oversized chunk with a warning (a file is never split), but the same warning also fires for a file comfortably INSIDE the cap when preamble lines push the delivered total over it. The warning names those lines separately (`plus N engine-rendered preamble line(s)`); on a range review they are the claim ledger, and the lever that shrinks them is `max_claim_bytes` — a run setting in the [`.atcr/config.yaml`](#atcrconfigyaml-project-level) table, not an agent field — and **not** this field. On a range review there is a **second** preamble section with its own, larger default: the pre-fetched Context Definitions block, whose lever is `max_prefetch_bytes` (`16384` by default, `0` to disable). When the warning reports preamble lines, check both keys — tuning only `max_claim_bytes` can leave the larger of the two sections untouched. Separately from that line-count warning, a chunk larger than its byte budget also warns on stderr, naming the agent, the chunk index, its bytes and the budget: the line budget assumes 64 bytes per line, so a diff of longer lines can fill it and still go over the byte budget, and that chunk may overflow the model. |
| `context_window_tokens` | *unset — resolved from a static model table, else `32768`* | Declares **this agent's model context window in tokens**, the value every payload budget is derived from. Resolution order is **agent declaration → static model table → `32768` default**; a declaration wins over the table because the table keys on provider-qualified ids (`deepseek/deepseek-v4-pro`) and is a conservative floor, while a declaration is machine-specific truth about how *your* proxy serves *that* deployment. Declare it when your roster reaches models through bare proxy aliases (`glm-5.2`, `kimi-k3`) that match no table key and therefore silently resolve the conservative default — the under-fill can be 30×. ⚠️ **On the default `bulk` strategy, `payload_byte_budget` caps how much of that window is usable.** The applied bulk budget is `min(per-agent budget, payload_byte_budget)`, and `atcr init` writes `payload_byte_budget: 524288` into every project config, so declarations above roughly `162000` tokens buy no additional payload on bulk — the extra window is silently unused. Raise `payload_byte_budget` alongside the declaration if you want the full window on bulk. `review_strategy: chunked` derives a per-chunk **line** budget from the declaration and clamps that to `chunk_byte_budget` (which inherits `payload_byte_budget` when unset), so the same ceiling applies on both strategies unless you set the chunk budget separately — a large declaration means fewer, larger chunks, never a chunk bigger than the budget you set. An explicit `max_context_lines` overrides the derived budget and is used verbatim, clamp included. There is no runtime probing and **no CLI override**; capability is registry-declared, exactly like `supports_function_calling`. Must be within `1..10000000`. ⚠️ **Declare `min(model window, proxy ceiling)`, not the model's published spec.** A request-body guardrail in front of the model (a PII scanner, a size limit) can cap the usable window far below the model's own, and the failure surfaces as an opaque HTTP 400 with no hint that the payload was simply too large. ⚠️ Leaving an agent undeclared is the safe choice — it keeps today's conservative default rather than guessing. **Scope:** consumed by the review fan-out for payload sizing. The **skeptic** lane (`internal/verify/invoke.go`) builds no sizing record either, but it does use the declaration for the one budget it can bound: the tool-output ceiling. `tool_budget_bytes` is a flat per-agent number with no relation to the model behind it, so a skeptic reading files through the tool loop could be walked past a small window by a few large reads, so a declared window clamps that budget. The clamp is a ceiling only — a smaller `tool_budget_bytes` still wins — and an **undeclared** agent is left exactly as it was. The derivation, its output reservation and what an overrun means are stated once, in the [`tool_budget_bytes`](#tool-using-reviewer-fields-active-in-20) row; this row does not restate them, because two descriptions of one clamp are how the two drifted apart. The **executor** and **debate** lanes still derive nothing from it. **Note:** a YAML float (`1.28e6`, `128000.5`) is **rejected at load**, naming the offending key — registry-wide behavior for every **integer-typed** field, not specific to this one. (It used to be silently truncated, so `1.28e6` loaded as `1280000` and `1200.5` as `1200`; that was fixed rather than documented.) Genuinely float-typed fields are unaffected: `temperature` is a float, and `payload_escalation.churn_ratio` is a float with its own NaN/Inf/range guard. |
| `max_tokens` | *unset — the fan-out's built-in 8192* | Declares **this agent's output-token cap**, resolved as `--max-tokens` flag → this declaration → the built-in default. It exists because one hardcoded cap cannot serve both model classes: a reasoning/thinking model spends output budget on chain-of-thought before emitting visible content, so a cap sized for ordinary reviewers makes it finish mid-reasoning — the response hits `finish_reason=length` with zero parsed findings, the truncation gate demotes the slot, and **the lens contributes nothing while the run still reports success**. **For a thinking model, declare `max_tokens: 16384`** (what works on the maintainers' fleet); the built-in default stays at 8192 on purpose, because the cap is reserved out of the window and a tool-loop agent reserves it three times (the cap plus a two-cap replayed-reasoning reserve), so a 16384 default would leave every tool agent on a window of 53248 tokens or less, including the 32768 default, with no input at all. The same arithmetic applies to the declaration: a tool-loop agent at `max_tokens: 16384` needs a window above 53248 tokens, so on a 32768 window (the default for an unlisted model or a litellm alias) 16384 fits only single-shot use; a tool agent there must also declare its real, larger `context_window_tokens`. Before declaring it, check that the agent's window can afford it: `atcr doctor` reports `ok_warning` (no input budget) when it cannot, and the remedy is to declare the model's real `context_window_tokens` or keep the lower cap. The fan-out now retries that reply **once on the primary** at twice the resolved cap, clamped by `1000000` and by the context window (less the prompt tokens the call reported, on a single-shot agent); status.json's `resolved_max_tokens` then shows the doubled cap. A truncated **salvage** — the reply had no content and its cut-off reasoning was promoted into the content field — is **not** retried: its text is reasoning, not an answer a larger cap completes (a reasoning-channel-only model such as Synthetic's GLM-5.3 just reasons longer), so it fails over to the fallback chain directly and its failover line names the salvage. A retry that truncates again fails over to the fallback chain exactly as before, and no retry happens when the clamp leaves no room above the current cap. `atcr doctor` has always hinted "raise `--max-tokens`" for that symptom; `atcr review` now has the flag. ⚠️ The cap is **also reserved out of the context window when sizing the payload**, so raising it narrows that agent's input budget by the same amount — those tokens are genuinely spoken for. Must be within `1..1000000`. **Scope:** consumed by the review fan-out, the skeptic (`internal/verify/invoke.go`) and the debate lane (`internal/debate/protocol.go`). Those two lanes forward the **declaration only** — they have no `--max-tokens` flag to read and impose no built-in default, so an agent that declares nothing keeps its provider's own default there rather than the fan-out's `8192`. The **executor** (`internal/verify/executor.go`) is the one lane still uncovered, and for a different reason: `ExecutorConfig` has no `max_tokens` field at all, so there is no declaration to forward — adding one is a registry change, not a wiring fix. |
| `max_retries` | inherited | Per-agent retry budget for rate-limit/transient failures (429, 5xx, transport). When unset, inherits the resolved shared budget (default `5`); set it to override per agent. Must be within `0..10` (`0` = a single attempt, no retry). The `Retry-After` header is always honored regardless of this value. |
| `initial_backoff_ms` | inherited | Per-agent base delay (ms) between retries when no server `Retry-After` is present; the schedule grows exponentially from here (×1.5, capped at 30s). When unset, inherits the resolved shared delay (default `500`). Must be within `1..30000`. |

## Shared team registry (remote `registry.yaml`)

A team can share **one** registry instead of every workstation maintaining its own. Set `ATCR_REGISTRY_URL` to the URL of a `registry.yaml` and atcr fetches the **user-level** registry over HTTP at load time instead of reading `~/.config/atcr/registry.yaml`:

```bash
export ATCR_REGISTRY_URL="https://raw.githubusercontent.com/acme/atcr-config/main/registry.yaml"
atcr doctor        # loads providers/agents from the remote registry
```

**The config-repo pattern.** Commit a `registry.yaml` to a shared git repo (e.g. an internal `atcr-config` repository) and point every workstation and CI runner at its raw URL. A registry change — a new model, a re-tuned agent, an added skeptic — lands in one place and everyone picks it up on the next run. The remote file uses the **exact same shape** documented above (`providers:` / `agents:` / user-level defaults); it flows through the identical strict parser and validation, so a typo or a dangling `fallback` in the shared file fails the load the same way a local one would.

**Only the user registry is remote.** The optional project overlay (`.atcr/registry.yaml`), the trust store (`~/.config/atcr/trusted_providers.yaml`), and personas stay local. The remote file is the *base*; a repo's local `.atcr/registry.yaml` still merges over it with the usual project-wins semantics ([overlay](#project-registry-overlay)).

**Local vs. remote — resolved by whether the variable is set:**

| `ATCR_REGISTRY_URL` | Source of the user registry |
|---------------------|-----------------------------|
| unset (or whitespace) | Local `~/.config/atcr/registry.yaml` (unchanged behavior). |
| set to an `http`/`https` URL | Fetched over HTTP; the local file is **not** read. |

**No silent fallback.** When the variable is set but the URL is unreachable, returns a non-2xx status, or serves invalid YAML, the load **fails with a clear error** — it does **not** quietly fall back to a local file. This is deliberate: a team sharing one registry should be told their shared source is broken, not silently diverge onto a stale local copy. The local read happens **only** when the variable is unset.

**Keys are never read from the remote file.** The env-var contract is unchanged: a provider names an `api_key_env` (the *variable name*), and the key value is resolved from the **local** environment at invoke time — it never travels in any registry, remote or local. Because the schema has no `api_key` field and every registry is strictly parsed, a literal secret pasted into the shared file (`api_key: sk-…`) is an **unknown-field load error**, not a silently-honored credential. Keep secrets in each workstation's environment; share only the wiring.

**Security posture.** Both `http` and `https` URLs are accepted, but a non-`https` URL draws a one-time warning on stderr — a shared registry is fully trusted (it defines the endpoints your local keys are sent to), so prefer `https` so it cannot be tampered with in transit. Any credentials embedded in the URL (`https://user:pass@…`) are redacted from warnings. The fetch is bounded by a short timeout and a response-size cap. Authentication beyond what a plain HTTP GET supports (bearer tokens, signed URLs, secrets managers) is out of scope; host the shared registry somewhere a simple GET can reach.

## `.atcr/config.yaml` (project level)

```yaml
# Roster entries must match agent names in ~/.config/atcr/registry.yaml.
agents:
  - bruce
  - greta
  - kai
serial_agents: []
payload_mode: blocks
timeout_secs: 600
payload_byte_budget: 524288
max_parallel: 10
max_cache_bytes: 52428800
fail_on: HIGH
```

| Field | Default | Notes |
|-------|---------|-------|
| `agents` | (required†) | The parallel-lane roster. Every entry must exist in the registry. †May be empty when `serial_agents` is non-empty — only a roster empty in both lanes is rejected. |
| `serial_agents` | `[]` | The serial-lane roster (sequential execution, for rate-limited providers). |
| `payload_mode` | `blocks` | One of `diff`, `blocks`, `files`. |
| `review_strategy` | `bulk` | Fan-out strategy: `bulk` (default — the whole diff goes to each persona in one prompt, keeping API cost strictly bounded) or `chunked` (each persona's diff is bin-packed into multiple context-limited calls, trading extra requests for smaller per-call context to curb large-diff hallucination). When `chunked`, each bin's size is capped by the agent's `max_context_lines` — which, when that field is unset, is itself derived from the agent's model context window (see the field's row above), so chunk size scales per model rather than sitting at a fixed line count. Resolves at the registry and project tiers only (no CLI flag). **Chunking splits on `diff --git a/` file boundaries**, so it applies to the `diff` and `blocks` payload modes (both carry those headers); under `payload_mode: files` — which emits full-file bodies with no diff headers — a `chunked` run finds no boundaries and degrades to a single bulk chunk. |
| `on_overflow` | `chunk` | Degradation policy when a payload exceeds the model's effective byte budget: `chunk` (default — split the diff into window-sized chunks, preserving all files), `truncate` (drop lowest-priority files and record the truncation), `fallback` (recognized but not yet dispatched; requires fallback-provenance recording), or `fail` (hard-fail the slot). Resolves at the registry and project tiers only (no CLI flag). **`fail` and `fallback` hard-fail before dispatch in four cases:** a payload that overflows the agent's own budget; an agent under `review_strategy: bulk` whose resolved window funds no input budget at all (there the `chunk`/`truncate` arms ship only the smallest file instead); that same zero-budget agent under `review_strategy: chunked`, where there is **no** smallest-file arm at all — the `chunk`/`truncate` arms chunk at the `minChunkLines` floor, shipping chunks the window provably cannot hold, so the policy is consulted on that path too rather than degrading silently; and a **fallback** whose own budget cannot hold the prompt its primary was sized for. The zero-budget refusal names the agent, its resolved window, the output cap, and both declarations that can close the budget (`max_tokens`, `context_window_tokens`) — on a `--resume` that message is the only signal, since the zero-budget stderr warning is suppressed on the resume rebuild path. That last case is measured against the payload actually shipped, not against the two budgets alone, so an ordinary small diff with a smaller-windowed backup does not trip it. **`truncate` re-fits an overflowing fallback** rather than shipping a prompt it cannot hold: the fallback re-packs the payload against its OWN budget, keeping the single smallest file when nothing else fits (never an empty review), and records its own `truncation`, `effective_budget`, `chunk_count: 1` and `degradation_action: truncate` — or `degradation_action: overflow`, with the stderr warning still emitted, when even the smallest single-file framing exceeds the fallback's budget (a backup too small for the lane at any framing). On that arm `effective_budget` still reports the budget the payload was sized to, which is a normal positive number in the common case — so a present `effective_budget` does **not** rule out the overflow arm; read `degradation_action` for that. It reads 0 (and is omitted) when the applied budget is exhausted: a window that funds no input budget at all, or one whose remaining budget is consumed by `payload_byte_budget` or by the injected `--sprint-plan` SCOPE CONSTRAINT block. Baseline coverage then credits only the files that fallback actually reviewed, so a shed file is re-scanned rather than recorded as reviewed. The re-fit needs a per-file payload to re-pack, which `review_strategy: chunked` diff chunks do not have (they are split by text on diff boundaries) — those, and `chunk` on every path, still warn on stderr and ship a degraded payload recorded as `degradation_action: overflow`. |
| `secret_guard` | `redact` | What happens when the egress scan finds a credential in a prompt before it is sent to a provider: `off` (no scan), `warn` (log the count and kinds, send unchanged), `redact` (default — replace each credential with `«REDACTED-SECRET»`), or `block` (fail the run, naming agent, kind and file, never the value). The default was `warn` before v1.3.0; set `secret_guard: warn` to keep that behavior. `atcr init` and `atcr quickstart` write the default into `.atcr/config.yaml`. Resolves at the registry and project tiers (no CLI flag); see [providers.md](providers.md#privacy-and-redaction-pii--secrets). |
| `log_calls` | `meta` | What a review (a `--resume` included), verify or debate writes to `calls.jsonl`, the local log of model calls in the review folder: `off` (no file), `meta` (sizes, tokens, timing and a prompt digest, but no prompt or response text) or `full` (adds the prompt, messages and response, redacted and capped in size). Case and outer spaces do not matter; any other value is rejected at load. Project tier only. It applies to `atcr review`, `atcr verify`, `atcr debate`, the review, verify and debate tools of `atcr serve` (also when a call names its own `registryPath`) and the `atcr webhook` review. CLI override: `--log-calls <mode>` on the first three. See [security.md](security.md#it-is-opt-in-and-off-by-default). |
| `max_sprint_plan_bytes` | `65536` | Byte ceiling for the `--sprint-plan` file's SCOPE CONSTRAINT block. The plan body is truncated to this size before injection; `0` and negative values are rejected. Resolves at the registry and project tiers only (no CLI flag). **It is a ceiling, not the cap.** The plan is funded at **one eighth** of whatever byte budget sizes the call it rides, so the effective cap is `min(max_sprint_plan_bytes, budget/8)` — `budget` being `payload_byte_budget` at the run tier, the agent's own effective budget per agent, and `min(agent budget, chunk_byte_budget)` on a `review_strategy: chunked` run. A budget under 8 bytes funds zero plan bytes and the block is **dropped**, and the review runs unscoped. |
| `max_claim_bytes` | `8192` | Byte ceiling on the COMMIT-MESSAGE text read into the claim ledger (the `## CLAIMS TO VERIFY` block prepended to every reviewer payload). **`0` disables the feature outright** — no `git log` runs and no commit text is sent to a provider — which is the escape hatch for operators who will not ship commit prose to a third party. Negative values are rejected at load, and a negative that reaches the resolver anyway fails safe to disabled rather than unbounded. **There is deliberately no unbounded setting.** Unlike `payload_byte_budget` and `max_cache_bytes`, `0` here does NOT mean unlimited: the ledger entry carries `Size 0`, so on the ordinary shed its bytes are invisible to `payload_byte_budget`, to each agent's own effective budget, and therefore to the `on_overflow: fail` gate. (Two bounds exist but neither caps the ledger's SIZE: the shed exemption applies only while the ledger fits the budget, and the fallback re-fit re-sizes every entry to its dispatched bytes and so counts the ledger like any other entry.) This ceiling is the only thing bounding them. Resolves at the registry and project tiers only (no CLI flag). |
| `max_prefetch_bytes` | `16384` | Byte ceiling on the **entire rendered Context Definitions section** that context-aware pre-fetching prepends to every reviewer payload — its start/end markers, the untrusted-content notice, the retrieved snippets and the bounded drop ledger described below are all billed inside this accounting, so the emitted section never exceeds the ceiling. Pre-fetching resolves the symbols a diff changed to the **call sites that consume them**, and injects those snippets — so a defect whose mechanism lives in a file the diff never touched becomes visible to (and reportable by) a reviewer. Retrieval is structural, not semantic: it runs a single `git grep` for the changed symbol names and parses only the files that match, so it needs no index, no external service and no pre-built artifact. **`0` disables the feature outright** — no `git grep` runs and no repository source from outside the diff is sent to a provider — which is the escape hatch for operators who will not ship untouched-file contents to a third party. Negative values are rejected at load, and a negative that reaches the resolver anyway fails safe to disabled rather than unbounded. **There is deliberately no unbounded setting.** Like `max_claim_bytes` and unlike `payload_byte_budget`, `0` here does NOT mean unlimited: the injected section carries `Size 0`, so it is uncounted on the **ordinary** shed — but not exempt from every budget. On the fallback re-fit every entry is re-sized to its body, and the cumulative exempt funding then keeps a section only while it still fits; the Context Definitions block carries the lowest exempt rank (below the claim ledger), so it is the first exempt section to lose its funding. This ceiling is the only thing bounding its bytes. Files excluded by `.gitignore`/`.atcrignore` are never retrieved, so the payload filter governs pre-fetched context exactly as it governs the diff. When the ceiling forces a drop, up to 10 dropped snippets are **named in the section itself** (path, symbol, tier and byte count) and any remainder is disclosed as a count, rather than discarded silently. **Under `review_strategy: chunked` the block rides the first chunk only** — chunking splits the payload text on diff-file markers and the block sits above the first of them — so the agents reviewing chunks 2..N never receive it and the retrieved-span grounding widening is revoked for the whole review, recorded as `grounding_revoked` in `status.json` and warned on stderr; a chunked run that yields a single chunk falls through to the bulk path and keeps the widening (see [payload-modes.md](payload-modes.md)). Resolves at the registry and project tiers only (no CLI flag). |
| `timeout_secs` | `600` | Timeout for each reviewer unit (one agent, or one chunk of a chunked agent, including its fallbacks), counted from when a worker starts that unit rather than from the start of the run, so a unit that waits in the queue behind `max_parallel` still gets its full time. A chunked agent's unit gets this value times its chunk count, capped at 8×. The whole run is also stopped after 24 hours. Must be positive and `≤ 86400`; an explicit `0` is rejected (not silently defaulted). |
| `payload_byte_budget` | `524288` | Per-payload byte budget (512 KiB ≈ 128k tokens). Files are dropped largest-first when a payload exceeds it, recorded per agent in `status.json`. `0` = unlimited; negative is rejected. CLI override: `atcr review --byte-budget N`. **Context sizing:** models with context limits below 128k will time out or fail on the default; set to `163840` (160 KiB ≈ 40k tokens) for rosters that include smaller-context models (e.g. 49k-limit). |
| `chunk_byte_budget` | *unset — inherits `payload_byte_budget`* | Byte budget used **only** to size a per-chunk payload under `review_strategy: chunked`, via `ClampLinesToByteBudget`. It exists because `payload_byte_budget` was doing two jobs that want opposite values: it caps the concatenated payload (dropping whole files largest-first) **and** derived the per-chunk line budget. Lowering it to fit a small-window model therefore shed files no reviewer ever saw; raising it to keep those files grew every agent's chunks. Left unset it resolves to whatever `payload_byte_budget` resolved to — including a `--byte-budget` override — so a config that never mentions it is sized exactly as before. Set it to hold a large payload while still chunking small. `0` = unlimited; negative is rejected. Resolves at the registry and project tiers only (no CLI flag). **It also caps the injected `--sprint-plan` block**, not only the per-chunk payload: on a chunked run the plan is funded at `min(agent budget, chunk_byte_budget)/8`, so the effective ceiling becomes `min(max_sprint_plan_bytes, chunk_byte_budget/8, agent budget/8)`. Setting it to the `65536` this key's own generated-config example suggests therefore shrinks an injected plan from up to 64 KiB to 8 KiB. Only a total **drop** (a value in `1..7`) is warned about on stderr; a shrink is silent. **Not consulted on a baseline scan.** `atcr review --all` / `--scope` splits each agent's file set into per-agent chunks *unconditionally* — a separate mechanism from `review_strategy: chunked`, which is gated off for baseline scans entirely. That partition is sized by the agent's effective budget capped by `payload_byte_budget`, so lowering `payload_byte_budget` still shrinks baseline chunks (and sheds files) no matter what this key is set to. |
| `max_parallel` | `10` | Cap on concurrent parallel-lane agent calls: the parallel lane runs this many workers, each taking the next agent or chunk when it finishes the last. Bounds the fan-out so a large roster cannot burst every provider call at once. When `serial_agents` is non-empty, the serial lane runs concurrently with the parallel lane in its own goroutine — peak provider concurrency is therefore `max_parallel + 1`, not `max_parallel`. `0` = unbounded; negative is rejected. CLI override: `atcr review --max-parallel N`. |
| `max_cache_bytes` | `52428800` | Total-size cap (bytes, 50 MiB default) for the diff cache under `.atcr/cache`. A re-run over an unchanged diff replays each reviewer's prior output and skips the LLM call; cache keys combine the payload digest, model id, and persona digest. Least-recently-used entries are evicted once the cap is exceeded. `0` = unbounded; negative is rejected. Bypass a single run's cache reads with `atcr review --no-cache` (fresh results are still written back). Only the review fan-out is cached — tool-enabled agents (live code reads) and the verification stage are not. |
| `fail_on` | `HIGH` (template only) | CI gate threshold (see [ci-integration.md](ci-integration.md)). The `HIGH` value is seeded into the config `atcr init` generates; the gate itself is opt-in — an unconfigured project does not gate. |
| `consensus` | `strict` | Corroboration bar for the reconcile consensus filter, applied only once a panel has 3+ distinct reviewers. `strict` sidecars every singleton below `HIGH` confidence (the epic-14.2 behavior); `lenient` keeps `MEDIUM`-confidence singletons and sidecars only `LOW` ones; `off` makes the consensus filter inert — but note this is not a return to pre-14.2 output: epic 35.9's trust demotion still applies (it is gated only by the panel floor), so `off` output can contain `LOW`-confidence findings pre-14.2 output never did. Only the bar moves — the panel floor and every exemption (security-related, `HIGH`/`CRITICAL`, out-of-scope, high-trust reviewer) apply identically at all three levels. Case-insensitive; an unrecognized value is rejected. CLI override: `atcr reconcile --consensus <level>`. |
| `context_prefetch` | *unset — semantic retrieval off* | Optional block whose only member today is `semantic`, the opt-in similarity-retrieval client (Epic 35.16.12). **Off unless every part of it is configured:** an absent, empty, or partially blank block resolves to disabled and the run makes no network call for it. See [Similarity retrieval (`context_prefetch.semantic`)](#similarity-retrieval-context_prefetchsemantic). Resolves at the registry and project tiers only (no CLI flag). |
| `debt` | *unset — `<repo>/.atcr/debt`* | Optional block whose only member is `store`, the directory of the local technical-debt store. A project value must be a clean repo-relative path that stays inside the repository once symlinks are followed; an absolute path, or one containing `..`, is accepted only in the user registry or `--store`, where it may name a store outside the repository (a sibling private planning repo, for example). A leading `~` or `~/` is expanded to the home directory in the user registry and `--store` (`~user` is refused); a project value starting with `~` is refused. It has its own resolver and precedence, `--store` > project > user > `<repo>/.atcr/debt`, outside the settings chain below; an invalid value is an error, not a fall back. See [Where the store lives](technical-debt.md#where-the-store-lives). |

An agent may not appear twice, and may not appear in both `agents` and `serial_agents`.

### Config-key ↔ CLI flag mapping

Most shared settings have an `atcr review` CLI override, but three flag names differ from their config keys — the mapping is not derivable from the key name alone:

| Config key (`.atcr/config.yaml`) | CLI flag (`atcr review`) |
|----------------------------------|--------------------------|
| `payload_mode` | `--payload` |
| `timeout_secs` | `--timeout` |
| `payload_byte_budget` | `--byte-budget` |
| `max_tokens` (per-agent) | `--max-tokens` |
| `fail_on` | `--fail-on` |
| `max_parallel` | `--max-parallel` |

`--timeout` takes bare seconds (no unit suffix, matching `timeout_secs`).
`review_strategy`, `on_overflow`, `max_sprint_plan_bytes`, `max_claim_bytes`, `max_prefetch_bytes`, `max_cache_bytes`, and `context_prefetch` resolve at the registry and project tiers only — there is no CLI flag for them. `debt.store` is not part of this chain: it resolves by its own rule, `--store` > project `.atcr/config.yaml` > user `registry.yaml` > `<repo>/.atcr/debt` ([Where the store lives](technical-debt.md#where-the-store-lives)).

## Deterministic SAST pre-filter (`sast`)

An optional project-level block runs a deterministic scanner over the changed files before any reviewer is called (Epic 50.0). It is **off by default**; turn it on in `.atcr/config.yaml`:

```yaml
sast:
  enabled: true
```

- **What it scans.** The changed files of a range review (`atcr review`), as they are in the working tree. A deleted file or a symlink is skipped. Baseline scans (`--all`/`--scope`) and diff-file ingestion (`atcr benchmark run`) do not run it.
- **What reviewers see.** Each finding (file, line, rule, message) is listed in a `## Deterministic SAST Findings` section at the top of every reviewer's payload, fenced by a tag with a random name chosen per review and marked as untrusted scanner output. At most 25 findings are listed, each message cut to 300 bytes; the rest are counted. A finding whose path leaves the repository (`..`, absolute, or through a symlink) is dropped before it gets that far. The section passes the [`secret_guard`](security.md#payload-egress-the-secret_guard-scan) scan like the diff does, and a warning names it as `SAST findings`.
- **The reconciled report.** Every finding, not only the 25 listed for reviewers, is also saved to `sast.json` in the review directory, and reconcile merges each one into the reconciled report as a `HIGH`-confidence finding from reviewer `sast-<scanner>`, which `atcr verify`'s Fixer then picks up; see [`sast.json`](findings-format.md#reconcile-input-sastjson-deterministic-sast-findings). A scan that fails or finds nothing saves no file. Because the Fixer is an LLM, every finding's message and rule pass the `secret_guard` scan before the file is written, under the same policy: `warn` saves them unchanged and prints a warning, `redact` replaces each credential with `«REDACTED-SECRET»`, and `block` leaves out every finding that holds one (and saves no file when the scan itself could not be trusted). The file holds every message in full, so this catches a credential past the 300-byte cut that the reviewer section never shows.
- **Scanner.** atcr runs `semgrep` found on `PATH` with the `p/default` rule pack (`--metrics=off`). It is not bundled: install it yourself. If it is not on `PATH`, the review prints the notice below and runs without the section.
- **It fails open.** A missing scanner, a scanner error or crash, or a scan that runs past its fixed 2-minute limit prints `atcr: notice: SAST pre-filter skipped (<reason>); the review continues without deterministic findings` on stderr, and the review runs as if the block were off.
- **Cache.** The fence tag changes on every review, so a review with SAST findings never reuses a cached reviewer response.

## Similarity retrieval (`context_prefetch.semantic`)

The Context Definitions section built by pre-fetching (`max_prefetch_bytes`) finds code related to the change **by reference** — a call site, a consumer. An optional second tier finds code related only **by resemblance**: a sibling handler that needs the same guard, a second place that implements the same invariant by hand. That tier is similarity retrieval (Epic 35.16.12): atcr embeds the declaration text of each changed symbol and queries an external vector index for the chunks nearest to it.

**It is off, and the default path is free.** No `context_prefetch.semantic` block means no client is constructed, no host is resolved, nothing is logged, and the run is byte-identical to a run without the feature. Everything below applies only when you switch it on.

**atcr never builds the index.** The index is an artifact of [`llm-semantic-axi`](https://github.com/samestrin/llm-semantic-axi), a separate tool: atcr never invokes it, never assumes the index exists, and never warns about its absence on the default path. You build and own the index against your own services.

### Turning it on

1. **Install the indexer.** Follow `llm-semantic-axi`'s README: clone the repository and run its installer, or `make build`.
2. **Build the index.** Run `llm-semantic index` against your own qdrant and embedding endpoint, with the qdrant storage backend and a collection name of your choosing:

   ```bash
   export QDRANT_API_URL="http://qdrant.lan:6333"   # your qdrant REST endpoint
   export QDRANT_API_KEY="…"                         # if your qdrant requires one
   llm-semantic index --storage qdrant --collection myrepo \
     --api-url http://embeddings.lan --model Qwen/Qwen3-Embedding-4B .
   ```

   The embedding model must be `Qwen/Qwen3-Embedding-4B` (2560 dimensions, cosine distance): atcr queries with that same model, and a collection embedded with anything else returns scores that mean nothing. Re-run `llm-semantic index-update` after commits to keep the index fresh — atcr re-reads every retrieved span from your working tree at the reviewed revision, but a hit whose file is gone, ignored, changed or out of range is dropped, so a stale index yields less context, never wrong context.
3. **Set the same collection name in the config.** In `.atcr/config.yaml` (project) or `~/.config/atcr/registry.yaml` (user defaults):

<!-- atcr-doc-example: context_prefetch.semantic -->
```yaml
context_prefetch:
  semantic:
    enabled: true
    endpoint: http://qdrant.lan:6333
    embedding_endpoint: http://embeddings.lan
    collection: myrepo
    top_k: 5
    allow_insecure_http: true
```
<!-- /atcr-doc-example -->

Set `collection` to the name you passed to `llm-semantic index --collection` (`llm_semantic` if you let the indexer pick its default). Retrieval makes two calls, so the block takes two base URLs. Point `endpoint` at your qdrant REST API — the `QDRANT_API_URL` from step 2 — and `embedding_endpoint` at the embedding service — the `--api-url` from step 2; atcr appends `/v1/embeddings` to it. If the qdrant needs an API key, export `QDRANT_API_KEY` in the shell that runs `atcr review`: **the key comes from the environment, never from a config file**, and it is sent only to the qdrant endpoint, never to the embedding endpoint. The example above uses plain `http` on a LAN, so it also sets `allow_insecure_http: true` — drop that key when both endpoints are `https`.

### Keys

The block is carried at both the registry (user) and project tiers and resolves field by field, like every other shared setting — the project tier wins, and either tier may supply part of the block (a project `enabled: false` turns off a block the user tier enabled; a blank field inherits the other tier's value). There is no CLI flag.

| Key | Default | Notes |
|-----|---------|-------|
| `enabled` | `false` | Anything short of an explicit `true` — including an absent, empty, or settings-only block — resolves to disabled, and a disabled block exposes no endpoint to anything that might be tempted to use it. Enabling without an `endpoint`, an `embedding_endpoint` and a `collection` (across both tiers combined — either tier may supply any of them) is a configuration error when the run's settings resolve, before any review work begins, not a silent off. |
| `endpoint` | *none* | Base URL of the qdrant REST API atcr queries (for example `http://qdrant.lan:6333`). Must be an absolute `http`/`https` URL with a host and no query or fragment; embedding a credential (`user:pass@host`) is a load error because the index's API key comes from `QDRANT_API_KEY` in the environment. |
| `embedding_endpoint` | *none* | Base URL of the OpenAI-compatible embedding service that turns the query text into vectors; atcr appends `/v1/embeddings`. It must serve the model the index was built with. Same rules as `endpoint`: an absolute `http`/`https` URL with a host, no query or fragment, and no credential. |
| `collection` | *none* | The qdrant collection to query — the same name the index was built with. It is interpolated into a URL path, so it must be 1–255 characters of `A-Z a-z 0-9 . _ -` and not start with `.`. |
| `top_k` | `5` | Snippets requested per query; the merged result is capped at this many. Must be within `1..100`. Similarity snippets are the lowest-priority tier of the Context Definitions section, so a large value buys network time the `max_prefetch_bytes` ceiling will shed anyway. |
| `allow_insecure_http` | `false` | Permits a plain-`http` `endpoint` or `embedding_endpoint` on a non-loopback host (a LAN qdrant or embedding service). Loopback `http` is always allowed; `https` needs no allowance. |

### Egress, timeout and failure rules

**What leaves the machine.** The query text is the declaration text of the symbols the diff changed (signatures and doc comments), capped at 40 symbols. When a symbol has no declaration header — the file has no parser, or the header could not be sliced — atcr sends the symbol's **name** instead, and cue-derived (mocked) symbols are never queried. That text is sent to your `embedding_endpoint`, and the resulting vectors to your qdrant `endpoint`. **Each query is scanned by the [`secret_guard`](providers.md#privacy-and-redaction-pii--secrets) egress scan before it leaves** (Epic 35.20 landed): under `off` or `warn` the query is sent unchanged, under `redact` each credential hit is replaced with a placeholder first, and under `block` a query that does not scan clean skips similarity retrieval for the whole run — the review completes with zero similarity snippets and the manifest records the degrade reason `secret-guard-blocked` (below) rather than aborting. Retrieved snippets are repository content and are billed to the same `max_prefetch_bytes` ceiling and governed by the same `.gitignore`/`.atcrignore` filter as reference pre-fetching — and they are the first tier shed when the ceiling binds.

**Timeout and budget.** Each HTTP call has a 5-second per-call timeout, and the whole retrieval — one embedding call plus one qdrant query per symbol — is bounded by a 15-second total budget, so many fast calls still cannot stall a review.

**Scheme rules.** Plain `http` to a non-loopback host is refused — at the initial request and again on every redirect hop, so a redirect cannot downgrade to plaintext — unless the block sets `allow_insecure_http: true`. The qdrant API key header is dropped on a cross-host redirect.

**It fails open, but never silently.** An unreachable endpoint, a missing collection (qdrant 404), a timeout, or a non-200 reply yields zero similarity snippets and the review completes normally — a review never fails because the index is down. (An empty result is not a failure and raises no signal.) But a *configured* retriever that is quietly unreachable is distinguishable from one that was never configured: every failed retrieval increments the `atcr_semindex_configured_unreachable_total` counter once and logs one warning naming the collection, and the run's `manifest.json` records it in the `prefetch` object as `degrade_reason` (Epic 35.16.12.1). The value names the failure class: `unreachable` (the endpoint could not be dialed), `timeout` (the per-call or total budget expired), `canceled`, `not-found` (qdrant 404 — the collection is missing), `status` (any other non-200), `decode` (the reply was not JSON), `contract` (decoded, but not the pinned wire shape), `invalid-argument`, `insecure-scheme` (a plain-`http` URL refused by the scheme rule), `secret-guard-blocked` (the `secret_guard: block` scan refused a query), `config-invalid` (the client could not be built from the config, e.g. credentials in a URL), or `unclassified` (any other error). The key is omitted entirely when no retriever is configured or the call succeeded, so those manifests are byte-identical to versions before the key existed.

## Project registry overlay

A repository can ship its own providers and agents in **`.atcr/registry.yaml`**, so a clone is self-contained — no contributor has to mirror agent definitions into `~/.config/atcr/registry.yaml` by hand. The overlay reuses the exact `providers:` / `agents:` shapes documented above (including the reserved fields) and is strictly parsed like every other config file. It carries **definitions only** — shared settings such as `payload_mode` belong in `.atcr/config.yaml`, so a settings key here is an unknown-field load error.

```yaml
# .atcr/registry.yaml — project-defined providers and agents (optional).
providers:
  team-llm:
    base_url: https://llm.team.example/v1
    api_key_env: TEAM_LLM_KEY
agents:
  team-reviewer:
    provider: team-llm        # a project provider…
    model: team-model
    fallback: bruce           # …may fall back to a user-defined agent, and vice versa
```

**Merge semantics — whole-entry shadowing, project wins.** The effective registry is the user registry with project entries merged in by name: a project provider or agent with the same name as a user one **replaces it entirely** (no field-level deep merge — drop the project entry to restore the user definition), and a new name is simply added. Validation — roster references, fallback dangling/cycle checks, persona refs, and range checks — all run over the **merged** view, so a chain may span tiers; any error names the file that defined the offending entry (`registry.yaml` vs `.atcr/registry.yaml`).

### Trust model for project-defined providers

A project provider names a `base_url` and an `api_key_env`, so a cloned repo could otherwise direct one of your keys to an arbitrary endpoint. atcr therefore **refuses to send a key to a project-defined provider until you explicitly trust it**:

```bash
atcr trust                 # list project providers and their trust status
atcr trust team-llm        # authorize one (prints its base_url + key env first)
atcr trust --all           # authorize every project provider
```

`atcr trust` pins the provider's `(base_url, api_key_env)` pair by sha256 in `~/.config/atcr/trusted_providers.yaml`. Change either field and trust must be re-granted — this is what stops a repo from silently re-pointing a trusted key at a new host. **Only `api_key_env` (the variable name) is ever stored; the key value never enters any file.** A project **agent** that references an existing **user-defined** provider needs no trust prompt — only project-defined *providers* are gated. Until a project provider is trusted, `atcr review` and `atcr doctor` fail fast (exit 2) naming the provider and the `atcr trust` remedy. On a run that does use trusted project providers, a one-time banner names each provider's `base_url` and key env on stderr (confirmation, not the gate).

## Precedence

The shared review settings (`payload_mode`, `review_strategy`, `on_overflow`, `max_sprint_plan_bytes`, `max_claim_bytes`, `max_prefetch_bytes`, `timeout_secs`, `payload_byte_budget`, `chunk_byte_budget`, `max_parallel`, `max_cache_bytes`, `fail_on`, `consensus`) resolve **per field, independently**, in this order:

```
CLI flag  >  .atcr/config.yaml  >  registry.yaml  >  embedded default
```

The `context_prefetch.semantic` block resolves the same per-field way, but over the two file tiers only — no CLI flag and no embedded enablement: project > registry > disabled. See [Similarity retrieval](#similarity-retrieval-context_prefetchsemantic).

A tier participates only where it explicitly sets a value; whitespace-only values count as unset, and a set-but-empty CLI flag is treated as unset rather than clobbering lower tiers. CLI values are validated at resolution time (they bypass the file-load checks), so an invalid `--payload`, out-of-range `--timeout`, or negative `--max-parallel` fails before any review work begins. Embedded defaults: `payload_mode=blocks`, `timeout_secs=600`, `payload_byte_budget=524288`, `max_parallel=10`, `max_cache_bytes=52428800`. `max_cache_bytes` resolves across the registry and project tiers only (no CLI flag); `--no-cache` is a per-run read bypass, not a settings override. There is **no embedded default for `fail_on`**: the gate is opt-in, and `fail_on` resolution stops at the registry tier (`--fail-on` flag > project config > registry). The `fail_on: HIGH` line in a freshly generated config comes from the `atcr init` template, not from gate resolution. `consensus` resolves over the same shorter chain (`--consensus` flag > project config > registry) and likewise carries no default inside the resolver — an unset value resolves to `""`, which each call site maps to the embedded `strict`, so an unconfigured project keeps the epic-14.2 behavior. Unlike `fail_on`, `--consensus` is registered on `atcr reconcile` only: `atcr review` (one-shot) and `atcr review --resume` honor the config and registry tiers but take no flag.

The retry tunables (`max_retries`, `initial_backoff_ms`, Epic 4.6) resolve over a **shorter chain**: agent-level field > `registry.yaml` (global) > embedded default (`max_retries=5`, `initial_backoff_ms=500`). They are deliberately **not** carried by `.atcr/config.yaml` or a CLI flag — rate-limit resilience is a property of the user's provider/account, set once at the registry tier or refined per agent. An agent's effective budget is threaded onto each call so per-agent overrides take effect without rebuilding the shared client.

These tunables size the retry of **one call**: at the defaults, six attempts and about 6.6 seconds of backoff, longer only when the provider sends `Retry-After`. A multi-chunk `atcr review --all` / `--scope` run adds a second, outer retry per bin (Epic 35.16.14) that no setting changes: a bin whose call still fails with a 429, a 5xx, a connection error or a timeout goes back to the queue and is sent again after 75s/150s/300s (rate limit) or 20s/40s/80s (other errors). A rate-limited bin is retried on its own model before any fallback is tried. A bin is sent at most 4 times and waits at most 10 minutes in all, so the worst case is 4 × (`max_retries` + 1) calls per bin. A send that failed at once on an open circuit breaker made no call and is not counted: the bin waits 60s and is sent again, for at most 30 minutes of such waits. The retries show up as `requeues` and `attempts_max` in the persona's `status.json`.

The same **project-over-user** rule now applies uniformly across all three kinds of configuration — settings, personas, and definitions:

```
CLI flag  >  .atcr/*  (project)  >  ~/.config/atcr/*  (user)  >  embedded default
```

Settings resolve per field (above); personas resolve per file (`.atcr/personas/` shadows `~/.config/atcr/personas/`, chain below); and provider/agent **definitions** merge whole-entry (`.atcr/registry.yaml` shadows `~/.config/atcr/registry.yaml`, [overlay](#project-registry-overlay) above). There is no embedded tier for definitions — providers and agents must be defined in at least one registry file.

**Generated configs shadow registry defaults.** `atcr init` bakes explicit `payload_mode`, `timeout_secs`, `payload_byte_budget`, `max_parallel`, `max_cache_bytes`, `fail_on`, and `consensus` values into `.atcr/config.yaml` so every knob is visible and editable. Because the project tier outranks the registry tier, those baked lines shadow any user-global defaults set in `registry.yaml` — an initialized project never inherits registry-tier values for them. To inherit a registry-tier value, delete the corresponding line from the project config (for `payload_mode` and `fail_on`, a whitespace-only value also counts as unset).

## Persona resolution chain

For each agent, the prompt is resolved by walking six levels in order, first hit wins:

1. **Programmatic task-message override** — an internal resolution seam (the `taskMessage` argument to persona resolution) that, when set, wins outright even when empty (an explicit "no system prompt"). It is **not** exposed as a CLI flag, so ordinary CLI and MCP runs pass nothing here and resolution effectively begins at level 2.
2. **`<persona>.md` in the project personas dir** (`.atcr/personas/`).
3. **`<persona>.md` in the registry personas dir** (`~/.config/atcr/personas/`).
4. **`_base.md`** in the project dir, then the registry dir.
5. **embedded `<agentName>.md`**, then
6. **embedded `_base.md`**.

When `persona` names a value other than the agent name (an explicit ref) and no file exists at level 2 or 3, resolution **fails** with "persona not found" — an explicit ref never silently falls through to a base or embedded default. Empty or whitespace-only persona files are treated as missing (with a stderr warning). Symlinked persona files are refused for safety (persona text is fed verbatim into prompts). Persona and agent names are sanitized against path traversal: no path separators, no `..`, no leading dot, and `_base` is reserved for the shared base template.

### Staleness of project copies (stamp, doctor warning, refresh)

The chain above makes the project copies (levels 2 and 4) win over the embedded personas, and `atcr init` never overwrites a persona file it did not write itself — not even under `--force`, which refreshes only `config.yaml` and `.gitignore`. So a workspace initialized before a persona edit shipped keeps resolving the older prompt indefinitely. Three mechanisms close that gap:

- **The stamp.** `atcr init` records what it wrote in **`.atcr/personas/.stamp.json`**: each built-in persona file (`_base.md` included) mapped to the sha256 of the content written. A re-run records only the files it actually wrote and keeps the other entries; a workspace initialized before the stamp existed is never retro-stamped. The stamp is bookkeeping, not a resolution level — resolution itself is unchanged.
- **The doctor warning.** `atcr doctor` compares each roster agent's resolved built-in copy against the embedded content and the stamp. With a stamp entry, a level-2/4 copy of a built-in file is **stale** when the embedded hash differs from both the stamp's and the file's own, and **edited** when the file's hash also differs from the stamp's; an edited copy is reported only when it is also stale, so a hand edit over unchanged embedded content is never flagged. With no stamp entry there is nothing to compare against, so the verdict defers to the predicate-rule gap check (a copy lacking the panel-wide predicate-exhaustiveness rule is reported stale, marked `no stamp, edits unknown`). Community (registry-tier) personas, explicit refs, and embedded-source personas have no project copy to fall behind and are never reported. Each stale file is named on stderr — with the roster agents it serves, whether it was hand edited (a refresh would overwrite the edit), and the fix, `atcr init --refresh-personas` — and in `--json` as `stale_personas` (`file`, `agents`, `edited`, `stamped`), omitted when every copy is current. The warning is advisory: the exit code is unchanged.
- **The refresh command.** `atcr init --refresh-personas` brings every built-in copy under `.atcr/personas/` (`_base.md` included) back to the embedded content. It first lists each copy that differs from the embedded one — marking those that also differ from the stamp as edited, or `no stamp, edits unknown` — then overwrites them and updates the stamp; a copy identical to the embedded content is left alone, and a deleted copy is not recreated. `--dry-run` prints the list and writes nothing. A refresh touches only persona files: `config.yaml`, `.gitignore` and the community fetch are skipped; combining it with `--force` or `--offline` (or passing `--dry-run` without it) is a usage error, and a missing `.atcr/personas` is an error (run plain `atcr init` first), as is a symlinked `.atcr` or `.atcr/personas`. Each file is replaced by an atomic temp-file write — a symlinked copy (or any entry that is not a regular file) becomes a regular file without being read, and its target is left untouched; a copy over 1 MiB is not read whole and counts as differing — and the stamp is written last, so a re-run finishes an interrupted refresh. The generated `.atcr/.gitignore` keeps `personas/` tracked, so `git diff` reviews what a refresh changed and git is the undo.

## Fallback-chain validation

Fallback references are validated when the registry loads:

- A `fallback` pointing at an agent that does not exist → **dangling fallback** error.
- A cycle (`a → b → a`, or any longer loop) → **fallback cycle** error, reported with the offending path.

Both fail the load immediately, so a misconfigured chain can never surface mid-run.

## Tool-using reviewer fields (active in 2.0)

Epic 2.0 turns the pool reviewers into bounded, tool-using agents. The fields below were **reserved in 1.1/1.x** (parsed and type-validated but inert) and are now **active in 2.0**: the engine acts on them to drive the multi-turn tool loop. A registry written for 1.x that set these fields keeps working unchanged — the values now take effect instead of being ignored.

| Field | Type | Default | Validated at load | Behavior |
|-------|------|---------|-------------------|----------|
| `tools` | bool (per agent) | `false` | type only | `true` enables the multi-turn tool loop (`read_file`, `grep`, `list_files`) for that agent. Default `false` runs the 1.0 single-shot path. |
| `max_turns` | int (per agent) | `10` when `tools: true` | must be within `1..1000` | Caps the number of Chat-with-tools turns per agent. The default `10` is applied at load **only when `tools: true`**; a non-tool agent leaves it unset. The hard upper bound (`1000`) backstops a runaway loop. |
| `tool_budget_bytes` | int (per agent) | `0` (unlimited) | must be `>= 0` | Caps cumulative tool-result bytes delivered to the model across the run. `0 = unlimited`; a negative value is rejected at load. (That validation governs registry files; a programmatically built `AgentConfig` bypasses it, and the skeptic lane never forwards the negative — a declared window derives a real ceiling or the 1-byte floor, and with no window a negative gets the same 1-byte floor, so the engine never receives the value as unlimited.) ⚠️ **The skeptic lane is the one exception to that default.** In the review, debate and executor lanes `0` really is unlimited, but `internal/verify/invoke.go` clamps this budget — including a `0` — to `EffectiveByteBudget(model, context_window_tokens, reserved_output)`, where `reserved_output` is the agent's `max_tokens` declaration when it makes one, else the built-in `8192` (a DEFAULT, not a floor — an agent declaring `max_tokens: 100` really does reserve `100`; one declaring nothing is still promised the provider's own default, so the ceiling reserves the built-in rather than reserving nothing), capped at **half the window's input room** so the ceiling leaves room for the reply — except where the window's whole input room is one token, which no reservation can share — whenever the agent declares [`context_window_tokens`](#agent-fields), because unlimited is exactly the state a declared window contradicts. The clamp is a ceiling only: a smaller declared `tool_budget_bytes` still wins, an **undeclared** window leaves a non-negative value untouched, and the reservation can never itself cost the ceiling — the claim is always at most half the input room rather than the full `reserved_output`, which is what keeps the derivation continuous (no window derives a smaller ceiling than a smaller window does). The cap binds below `2 * reserved_output + 4096` tokens (`20480` at the built-in default) — including windows that could have funded the full reservation, which below that boundary cannot also leave a usable read. So in that band `reserved_output` is no longer an upper bound on the reply: a reply that spends its whole cap can still overshoot the window. Every window at or above the boundary reserves the full cap and cannot. Only a window with no input room at all (at or below the prompt overhead, where no reservation makes it fit) has no ceiling to derive: there a **positive** declared `tool_budget_bytes` stands, while a `0` becomes a 1-byte floor, because a forwarded `0` is what the engine reads as unlimited. Overrunning a **derived** ceiling truncates what the skeptic may still read but does NOT void its verdict — only a declaration BELOW the derived ceiling is ever the number enforced, so a larger one's overrun is a derived trip and keeps the verdict. The **1-byte floor is the one exception**: it is not a declaration and not a real derived ceiling, it trips on the first tool result by construction, and its trip DOES mark the run `unverifiable` — a window that cannot hold one tool result cannot fund a trustworthy verification, and saying so is the point of the floor. |
| `supports_function_calling` | bool (per model/agent) | `false` | type only | Declares that the agent's model speaks the OpenAI function-calling wire format. **Required for a `tools: true` agent to run the loop** — a `tools: true` agent whose model is not declared capable degrades to single-shot and records `tools_degraded: true`, with the cause in `tools_degraded_reason` (`model_not_capable`, or `fallback_not_capable` when the incapable model was a backup the slot failed over to). There is no runtime probing; capability is registry-declared. |
| `supports_vision` | bool (per model/agent) | `false` | type only | Declares that the agent's model accepts OpenAI-style image content parts (`{"type":"image_url"}`) in a chat message. A chat call whose message carries an image part is **refused before any request is sent** (`message carries an image but the model is not declared supports_vision`) unless the invocation's agent declares the flag, so a text-only model can never be handed a multimodal message by mistake; an undeclared agent's requests stay text-only, byte-identical to before the flag existed. The flag is declared per agent and is never inherited through `fallback:` — a fallback sends its own declaration, never its primary's, exactly like `supports_function_calling`. There is no runtime probing; capability is registry-declared. It is rejected on a community persona, because whether a model accepts image content parts is a fact about the endpoint each consumer resolves, so each consumer declares it on their own agents. |
| `response_format` | string (per agent) | unset | must be unset or `json_object` (exact, case-sensitive) | `json_object` adds `"response_format": {"type": "json_object"}` to the agent's chat-completions requests in the review and skeptic lanes and in the debate judge seat — the single-shot call and every tool-loop turn, including the forced final answer — so the API itself returns one valid JSON object instead of relying on the prompt alone. In `atcr debate` only the judge seat sends it: the proposer and challenger seats do not, even when their agent is declared. An unset agent's request body is byte-for-byte what it was before the field existed. `json_schema` is out of scope: it is rejected at load, and so is any other value. The flag is declared per agent and is never inherited through `fallback:` — a fallback sends its own declaration, never its primary's, exactly like `supports_function_calling`. In the review lane, a declared agent's persona `## Output Format` section is swapped at render time for one shared block asking for `{"findings":[...]}` (and `{"findings":[]}` for a clean review), or the block is appended when the persona has no such section; JSON mode cannot return a fenced array or the `NO FINDINGS` line. An undeclared agent's prompt is unchanged, and the fenced-array parser still runs for every agent. The skeptic and debate judge lanes need no swap: their prompts already ask for a single JSON object. |
| `thinking` | string (per agent) | unset | must be unset, `on`, or `off` (exact, case-sensitive); requires `thinking_style`; under `thinking_style: reasoning_effort`, `off` is rejected (set a `thinking_level` instead; see **Thinking and `max_tokens`** for which level is safe) and `on` requires a `thinking_level`; under `thinking_style: anthropic`, thinking on needs `temperature` unset or `1` (Anthropic rejects any other value, so atcr then sends no temperature), and under `thinking_style: anthropic`, thinking on cannot be combined with `supports_function_calling: true`, because the tool loop's reasoning replay has not been verified against a live Anthropic model, and Anthropic rejects a tool-use turn whose thinking blocks are missing or altered (the skeptic, debate seats, and a fallback of a tool-using agent can all run the loop, so `tools: false` alone is not enough) — only the `anthropic` combination is rejected at load, so a Claude model reached through another style (for example `reasoning_effort`) with thinking on and `supports_function_calling: true` still loads and runs the same replay, which is not live-verified either, and under `thinking_style: anthropic`, thinking on cannot be combined with `response_format: json_object`, because providers map `response_format` onto a forced `tool_choice`, which Anthropic rejects while extended thinking is on (rejected at load; the live-proxy probe was inconclusive — no anthropic model was served to confirm — so the clause rests on the documented provider constraint) | Turns the model's thinking (reasoning) on or off instead of taking the provider's default. `thinking_style` picks the request field that carries it. The value is a string, so a bare `true`/`false` is rejected at load rather than read as on/off. The thinking keys add nothing to the request body of an agent that declares none, so that body is byte-identical to one written before the keys existed. Apart from these keys, and unless the agent sets `replay_reasoning: off` (see that row), the tool loop sends each assistant turn's reasoning back on every later turn (the full contract is stated top-level under **Reasoning replay.**), in the shape the provider returned it (`reasoning_content`, `reasoning`, `reasoning_details`, or `thinking_blocks`, as the same JSON value), on assistant turns only, whatever the `thinking_style` and whether or not thinking is declared; a reply with no reasoning adds nothing, so the next request is unchanged, and a member that is null, an empty string, or not its key's shape (a string for `reasoning_content` and `reasoning`, an array or object for `reasoning_details` and `thinking_blocks`) is not sent back; an empty array or object is not sent back either — it is treated as absent, because an empty container is neither the value the provider signed nor a meaningful replay. The key is declared per agent and is never inherited through `fallback:`, and it is rejected on a community persona, because which field a model honors depends on the endpoint each consumer resolves. It is sent by the review fan-out, the skeptic, the debate seats, and `atcr doctor`; the executor (fix generation) has no thinking keys, so its calls always take the provider default. |
| `thinking_level` | string (per agent) | unset | must be unset, `low`, `medium`, `high`, or `max` (exact, case-sensitive); requires `thinking_style` | How much the model thinks. `max` under `thinking_style: reasoning_effort` loads with a warning and is sent as `high`, the highest value that style accepts. A level alone implies `thinking: on`, and `thinking: off` with a level is rejected at load as contradictory. Under `thinking_style: template_kwargs` any level is rejected at load, because that style's request field carries only on or off (use `thinking: on`). The same holds under `thinking_style: glm`, which has no budget. The key is declared per agent and is never inherited through `fallback:`, and it is rejected on a community persona. |
| `thinking_style` | string (per agent) | unset | must be unset, `qwen`, `template_kwargs`, `reasoning_effort`, `anthropic`, or `glm` (exact, case-sensitive) | Which request field carries `thinking` and `thinking_level` for this agent's model. It is required whenever `thinking` or `thinking_level` is set: there is no default style, so a missing one is a load error. A style alone is inert: with no `thinking` or `thinking_level` it sends nothing. The key is declared per agent and is never inherited through `fallback:`, and it is rejected on a community persona. |
| `preserve_thinking` | string (per agent) | unset | must be unset, `on`, or `off` (exact, case-sensitive); requires `thinking_style: qwen` or `thinking_style: glm` and thinking on (`thinking: on`, or a `thinking_level` under `qwen`) | Asks the model to keep its reasoning from earlier tool-loop turns instead of dropping it and re-deriving its plan each turn. Under `qwen`, `on` sends `preserve_thinking: true` and `off` sends `preserve_thinking: false`. Under `glm`, `on` sends `thinking: {"type":"enabled","clear_thinking":false}` and `off` sends `"clear_thinking":true` in the same object. Unset sends nothing, so the request body is unchanged. The flag only tells the model to use the reasoning the tool loop sends back; the loop sends it back with or without the flag, and stops only for an agent that also sets `replay_reasoning: off`, which leaves the flag nothing to preserve: both keys still load together, but `preserve_thinking: on` with `replay_reasoning: off` logs a warning naming the agent at load. What the loop sends back is the four reasoning **members** only. A **leading** inline `<think>…</think>` run in the reply **content** is stripped from the replayed assistant turn and does not ride back — the strip is leading-only, so a block after answer text is left in place and is replayed — which means that on an endpoint whose reasoning arrives as a leading block instead of in a reasoning field there is no replayed reasoning for this flag to preserve — which is the very combination this flag requires, since it is legal only under `thinking_style: qwen` or `glm`. Check which channel your endpoint actually uses with `atcr doctor` before relying on the flag: the thinking verdict counts an inline block as a thinking signal (see [Thinking verdict](#thinking-verdict)), so `honored` alone does not tell you the reasoning arrived in a member. Under `glm` the flag is accepted on the wire but its later-turn effect is not live-verified: GLM with thinking on can spend the whole output cap on turn 1 (in the live doctor runs it hit `finish_reason=length` at both the 16384 and 32768 budgets in two of three runs, never reaching turn 2), so the preserved-thinking behavior on later turns is untested. It is sent by the review fan-out, the skeptic, the debate seats, and `atcr doctor`. The key is declared per agent and is never inherited through `fallback:`, and it is rejected on a community persona. |
| `replay_reasoning` | string (per agent) | unset | must be unset or `off` (exact, case-sensitive); any other value, `on` included, fails the load with an error naming the agent; needs no `thinking_style` | Opts this agent out of the tool loop's reasoning replay (see **Reasoning replay.**). `off` re-sends each earlier assistant turn without its reasoning members (`reasoning_content`, `reasoning`, `reasoning_details`, `thinking_blocks`), so turn 2 and later carry the body they had before the replay existed. Use it when a provider rejects a replayed member, for example with a 400 on turn 2, without turning off the tool loop. It works the other way for `thinking_blocks`: Anthropic rejects a tool-use turn whose thinking blocks are missing, so with `off` an Anthropic-backed tool loop that depends on echoed `thinking_blocks` can get a 400. Unset keeps the replay; there is no `on`, because the replay is already on by default. Only what is sent back changes: the reply as received is untouched. Replayed bytes are counted after the drop, so an `off` agent never trips `reasoning_replay_bytes` (see **Replay budget.**). It is independent of the thinking keys and works whether or not thinking is declared. The key is declared per agent and is never inherited through `fallback:`: a fallback sends its own value, so set it on every agent in the chain whose provider rejects the replay. It is rejected on a community persona, because whether an endpoint tolerates a replayed member depends on the endpoint each consumer resolves. **Scope:** all four tool-loop lanes honor it: a review agent, its fallback, the skeptic, and the debate seats. Each lane reads the value from its own agent's entry. `atcr doctor` probes are single-turn, so there is nothing to replay. The key does nothing for an agent that never runs the tool loop, and it is not rejected there, because a fallback takes `tools` from its primary, so the registry cannot tell at load. |

**`response_format` verification detail.**  **Verified live by `atcr doctor`:** each declared agent whose endpoint probe passes is probed with a tiny review prompt, and a tool-loop agent (`tools: true` and `supports_function_calling: true`) is also probed with tools and `response_format` in the same request. The probes run sequentially per target — the marker probe, then the findings-object probe, then the combined tools probe — each bounded by the run's `--timeout`, so a declared tool-loop agent adds up to two extra probe round-trips to doctor's wall time. The result is `response_format_status` in `--json` — `honored`; `not_honored`; or `unverified` when a 429, 5xx, timeout, transport error, or cut-off reply left no verdict — and the detail shows in the table's HINT column. A declared agent whose endpoint probe failed gets no `response_format` probe, and `response_format_status` is absent. Doctor probes only the review roster (`agents`, `serial_agents`, and their fallback chains), and it checks every reply against the review `{"findings":[...]}` contract. A `role: skeptic` or `role: judge` agent picked from the registry by role is never probed, and a listed one is checked against the wrong shape, so doctor does not verify `response_format` for the skeptic lane or the debate judge seat. In table mode a `not_honored` agent is also named, with its model, in a stderr warning line. The `response_format` verdict never changes the ok/failed count or the exit code. The findings-object probe also carries a **token floor**: when the provider reports `completion_tokens` and the reply, less any reported `reasoning_tokens`, is under 16 tokens, the row fails as `short_reply`, its hint names the model, and doctor exits 1 unless a fallback covers the agent. The prompt plants a defect, so a model that reviews it writes well over 16 tokens; a near-empty reply such as `gemma4:31b`'s 4-token `{"findings":[]}` points at a chat-template or stop-token fault, and a model in that state should be fixed before it is benchmarked or used. The floor applies only to agents that declare `response_format` (only they get this probe), never to the combined tools probe or the marker probe, and not to a cut-off reply or a provider that reports no usage. `not_honored` means the provider rejected the request with a 4xx (on the combined probe that may be the tools, not `response_format`), the model drifted to a fenced or prose reply because the provider ignored the field, or the model returned a bare object that does not follow the `{"findings":[...]}` contract. One disclosed false negative: the probe checks the RAW reply while the review lane strips a leading inline `<think>` block before parsing, so an endpoint that reasons inline and wraps its JSON object in a leading block can be reported `not_honored` even though the review lane parses that same reply fine — on an inline-thinking endpoint, confirm with the review lane before dropping the declaration. A pass is strong evidence, not proof: a model can return a bare JSON object without JSON mode. The **known-good models**, seeded from live doctor runs against the litellm proxy on 2026-09-26 (three runs, one a longer-timeout retry), are a positive-evidence list, not a compatibility claim: `deepseek-v4-pro`, `glm-5.2`, `glm-5.3-flash`, `gpt-oss-20b`, `gpt-oss-120b`, `kimi-k2.5`, `kimi-k3`, `kimi-k3-256k`, `llm-large`, `minimax-m2.5`, `minimax-m2.7`, `minimax-m3`, `nemotron-3-super-120b`, `nemotron-3-ultra`, `qwen3.7-plus`, `qwen3.8-flash`, `qwen3.8-max`. Of these, `deepseek-v4-pro`, `glm-5.3-flash`, `kimi-k3`, and `qwen3.8-max` also passed the tools + `response_format` probe. Not honored in those runs, so do not declare it for them: `nemotron-3-nano`, `bob2-model`. Run `atcr doctor` after declaring it for any model, listed or not.

**Thinking styles.** `thinking_style` names the request field that carries `thinking` and `thinking_level`, because the field a model honors differs per model and endpoint. There is no default style and no inference from the model id: the id does not predict the honored field (a local vLLM model and a Qwen model can need different ones), so pick the style from the table below and confirm it with `atcr doctor` (see [Thinking verdict](#thinking-verdict)).

| Style | Request field | Notes |
|-------|---------------|-------|
| `qwen` | `enable_thinking: bool`, plus `thinking_budget` (the level's budget) when a level is set, plus `preserve_thinking: bool` when `preserve_thinking` is set | Top-level fields, as Qwen-family endpoints read them. |
| `template_kwargs` | `chat_template_kwargs: {"enable_thinking": bool}` | Carries on or off only. There is no level, so any `thinking_level` is rejected at load. |
| `reasoning_effort` | `reasoning_effort` set to the level: `low`, `medium`, or `high` | `max` is sent as `high`, the most this style accepts. There is no off value: `thinking: off` is rejected at load (set a `thinking_level` instead; see **Thinking and `max_tokens`** for which level is safe), and `thinking: on` needs a level. |
| `anthropic` | `thinking: {"type": "enabled", "budget_tokens": N}` when on, `thinking: {"type": "disabled"}` when off | When thinking is on, atcr sends no `temperature`, because Anthropic rejects extended thinking at any value but 1. |
| `glm` | `thinking: {"type": "enabled"}` when on, `thinking: {"type": "disabled"}` when off | The same field as `anthropic`, with no budget, as GLM endpoints read it. There is no level, so any `thinking_level` is rejected at load. The agent keeps its `temperature`. The object also carries `"clear_thinking":false` when `preserve_thinking` is `on`, and `"clear_thinking":true` when it is `off`. |

**Thinking budgets.** The `thinking_budget` (`qwen`) and `budget_tokens` (`anthropic`) values come from one table: `low` = 2048, `medium` = 8192, `high` = 16384, `max` = 32768. `anthropic` with `thinking: on` and no level uses 8192 (the `medium` budget), because Anthropic requires a budget whenever thinking is enabled. The budget is part of the output cap, so an agent whose budget is not below its `max_tokens` declaration (else the review default 8192) fails to load under `anthropic` — Anthropic rejects `budget_tokens` at or above `max_tokens`, so that misfit is a load error, not a warning — and loads with a warning under `qwen`, whose budget is advisory; the check cannot see a later `--max-tokens`. `anthropic` with `thinking: on` and no level therefore needs a `max_tokens` above 8192 (or `thinking_level: low`). The same holds for `atcr doctor --max-tokens N` and `atcr review --max-tokens N`: keep `N` above the agent's thinking budget, or every `anthropic` call fails. When doctor's probe fails this way, its hint names the flag.

**Thinking and `max_tokens`.** The thinking tokens count against the output cap on most providers, so a model that thinks at length can spend the whole cap before it writes an answer: the reply ends with `finish_reason=length` and zero findings. `thinking: off` is the first fix for a model that truncates with zero findings. `reasoning_effort` has no off value, and a lower level is not a safe fix: in live runs, `thinking_level: low` made `nemotron-3-super-120b` answer `NO FINDINGS` in under 20 output tokens on a full review payload (it stopped reviewing instead of running away), and `medium` and `high` still truncated in about half the runs. For a model like that, repoint the agent to a different model. The load error for `thinking: off` under this style still names `thinking_level: low` as the syntactic substitute; that is load-time guidance, not a behavioral fix. Raising `max_tokens` alone gives a runaway thinker more room to run away.

**Thinking and prose in the reply.** `thinking: off` stops the reasoning channel only. Some models keep planning in the reply content itself: in live runs `qwen3.8-flash` wrote its deliberation into a finding's `problem` field and never closed the JSON, and `llm-large` wrote a claim-by-claim analysis that filled the output cap before any finding, both while `atcr doctor` reported the thinking verdict `honored`. No thinking key reaches that channel. The fix measured to work is a persona whose `## Output Format` section also forbids analysis in the reply: check silently, start the reply with the fence or `NO FINDINGS`, keep each `problem` to one or two sentences, and close the array before stopping. `response_format: json_object` is not a fix for this: in the probe runs both models sometimes answered a whole chunk with `{"findings":[]}`, an empty review of exactly 15 characters. Warning: JSON mode swaps the persona's `## Output Format` section for its own block at render time, so declaring `response_format: json_object` also drops this rule.

**Thinking and LiteLLM `modify_params`.** Do not run a thinking agent on an Anthropic model behind a LiteLLM proxy with `modify_params=True`. When a tool-use turn reaches an Anthropic model without valid thinking blocks, that setting silently turns thinking off for that turn instead of returning the provider's 400, so the run looks healthy while the model reasons less. The `anthropic` style with function calling is already rejected at load, so this applies to a Claude model reached through another style (for example `reasoning_effort`). Neither atcr nor `atcr doctor` can see the proxy setting or the difference in the reply. With `modify_params` off, a missing-reasoning failure stays a visible error.

**Safety:** set `tools: true` **only** for a model you have also marked `supports_function_calling: true`. A `tools: true` agent on a non-capable model degrades cleanly to single-shot rather than looping, but the intent will not run — keep the two flags consistent. Tool agents are read-only and path-jailed (no write tools, no shell, no network); see [payload-modes.md](payload-modes.md) for the payload-as-starting-point semantics and the per-agent cost in the [README](../README.md).

**Reasoning replay.** Independent of any thinking configuration: the tool loop re-sends provider reasoning on every later turn, whether or not `thinking` is declared — replay is not gated by any thinking key, so it changes the turn-2+ request body for all tool-enabled agents that do not set `replay_reasoning: off`, including rosters that declare none of the thinking fields. A reply with no reasoning adds nothing, so those request bodies stay unchanged. The exact shapes live in the [`thinking` row](#tool-using-reviewer-fields-active-in-20); the thinking-related keys above configure the reasoning and do not switch the replay off. The one key that does is `replay_reasoning: off`, declared per agent: it re-sends each earlier turn without its reasoning members. All four tool-loop lanes honor it: the review agents, their fallbacks, the skeptic, and the debate seats (see the [`replay_reasoning` row](#tool-using-reviewer-fields-active-in-20)). **Reasoning here means those four members only.** A **leading** inline `<think>…</think>` run in the reply **content** is not provider reasoning for replay purposes: it is stripped off the assistant turn before that turn is appended to the conversation, so it does not ride back. Without that strip, a model that reasons inline would get its own discarded draft replayed as settled prior output on every later turn, and a draft verdict or finding inside it could then be read as the model's committed answer. The strip is **leading-only**, the same rule every other lane applies: a block that appears AFTER answer text has started is left in place and DOES ride back in history, because a reply whose own text quotes the tag is the commoner case. So on an endpoint whose reasoning arrives as a leading block rather than as a reasoning member, replay contributes nothing — the same outcome as a reply with no reasoning at all. Separately, and independent of thinking: **any** assistant content that is blank after that strip replays as `content: null`, not an empty string — including the empty string an OpenAI-compatible provider sends on a plain tool-call turn with no think markup in it at all. So that normalization changes the turn-2+ body of any tool-enabled agent whose provider sends an empty string there, declared thinking or not; a provider that already sends `null` on such a turn is unaffected, because a nil content is returned untouched. It is deliberate: llmclient.Message reserves `content: null` for the assistant tool-call turn distinctly from an empty string because OpenAI requires it, and replaying `""` risks a strict validator's 400 or an empty text block in a LiteLLM-to-Anthropic translation, either of which fails the whole agent.

**Replay budget.** Replayed reasoning is reserved, not trimmed. When `atcr review` sizes the payload for an agent that runs the tool loop (`tools: true` on a model with `supports_function_calling: true`, on a review with a range head; a fallback takes `tools` from its primary), it holds back its output cap plus 2 extra output caps for reasoning, so a tool-loop agent gets a smaller payload budget than the same agent run single-shot. During the loop, once the reasoning being re-sent passes one output cap, the loop stops calling tools and asks for the final answer, recorded as `reasoning_replay_bytes` in `tripped_budgets`. That trip keeps every request, the final answer included, inside the reserve, so an overflow shows up as a named budget instead of a provider HTTP 400. An agent with `replay_reasoning: off` re-sends no reasoning, so its replayed bytes stay at zero and it never trips `reasoning_replay_bytes`; its payload is still sized with the reserve, so it keeps the smaller budget. An agent with no sizing record (no resolved window or output cap) is not tripped — the trip keys on the sizing, so a sized agent whose reserve closed its byte budget still trips even though it reports no funded budget. A range-less review (`--all`/`--scope` baseline, diff ingestion) has no head to snapshot, so its tool agents run single-shot and keep the plain output-cap reservation. `atcr doctor` applies the same reserve in its no-input-budget check, so a window that fits the cap alone but not the reserve is reported there before a review runs; doctor cannot know which kind of review comes next, so it judges the ranged case, the one that holds back more.

An out-of-range value (e.g. `max_turns: 0`, a negative `tool_budget_bytes`, an unknown `role`) is a load error, so a misconfiguration is caught in a second at load rather than mid-run.

## Skeptic agents (`role: skeptic`, active in 3.0)

The `role` field selects what an agent does in the pipeline. It was **reserved (parsed but inert) in 1.1/1.x** and is **active in 3.0** for the adversarial-verification stage:

| Value | Active in | Purpose |
|-------|-----------|---------|
| `reviewer` | 1.x | Produces findings in the review fan-out. The default when `role` is unset. |
| `skeptic` | 3.0 | Attempts to **refute** reconciled findings in `atcr verify` (see [verification.md](verification.md)). Also casts the **challenger** seat in `atcr debate`. |
| `judge` | 6.0 | Rules on disputed findings in `atcr debate` — the **judge** seat that settles a cross-examination (see [cross-examination.md](cross-examination.md)). |
| `redteam` | 36.5 | Marks a dedicated red-team agent. Accepted at load, but no stage selects it yet (see [RedTeam agents](#redteam-agents-role-redteam)). |

An agent with no `role` defaults to `reviewer`, so every 1.x registry keeps working unchanged. The enum is validated at load (`reviewer`, `skeptic`, `judge`, `redteam`); any other value is a load error.

A skeptic is an ordinary agent — provider, model, persona — flagged `role: skeptic`. Because a skeptic reads the actual code to refute a finding, give it `tools: true` and `supports_function_calling: true` (same tool-loop fields as a tool-using reviewer, above):

```yaml
agents:
  otto:                       # a reviewer (role defaults to reviewer)
    persona: otto
    provider: openrouter
    model: openai/gpt-4o

  skeptic-sonnet:             # a skeptic on a different model than the reviewers
    persona: otto             # any persona; the skeptic prompt is engine-supplied
    provider: openrouter
    model: claude-sonnet-4-6
    role: skeptic
    tools: true               # reads the cited code to confirm/refute
    supports_function_calling: true
```

**Different-model rule.** The verify engine never selects a skeptic whose `model` exactly matches the model of any reviewer credited on the finding — a model cannot verify its own work, even indirectly through a shared blind spot. This is enforced by the engine, not left to configuration discipline. If no eligible skeptic remains for a finding, that finding is recorded `unverifiable` (reason `no_eligible_skeptic`) and keeps its v1 confidence — it is never dropped. Roster enough skeptics on distinct models that every reviewer model is covered.

The verification stage also reads an optional registry-level `verify:` block (`min_severity`, `votes`) — see [verification.md](verification.md#cost-controls) for the full mechanics.

```yaml
verify:
  min_severity: MEDIUM        # findings below this floor skip verification
  votes: 1                    # skeptics consulted per finding
```

| Key | Default | Notes |
|-----|---------|-------|
| `min_severity` | `MEDIUM` | Findings below this floor skip verification entirely and keep their v1 confidence. Override per run with `--min-severity`. |
| `votes` | `1` | Skeptics consulted per finding. With one vote the single verdict passes through; with multiple, a clear majority wins and a tie becomes `unverifiable`. |

## Language scope and skeptic routing (`language`, active in 9.0)

An agent may declare an optional `language` scope — the file extensions it specializes in — so the verification stage can prefer a language-matched skeptic over a generalist when refuting a finding. It is the routing lever behind the community persona ecosystem (Epic 9.0): a Go-specific persona is preferred on Go findings, a TypeScript one on `.ts` findings, and so on.

| Field | Type | Default | Validated at load | Effect |
|-------|------|---------|-------------------|--------|
| `language` | string[] (per agent) | — (no constraint) | each entry must be non-empty in canonical form and free of control characters | Declares the file extensions this agent specializes in. When a finding's file extension matches one of these, the agent is **preferred** in skeptic selection over an agent with no matching scope. Optional and backward-compatible — an omitted field imposes no constraint. |

**Canonical format — no leading dots, lowercased.** Entries are canonicalized at load: surrounding whitespace is trimmed, all leading dots are stripped, and the value is lowercased. So `go`, `.go`, `..go`, and ` .GO ` all store as `go` and compare identically against a finding's normalized file extension. Multiple values are allowed:

```yaml
agents:
  skeptic-go:
    provider: openrouter
    model: anthropic/claude-3.7-sonnet
    role: skeptic
    tools: true
    supports_function_calling: true
    language: ["go", "ts"]   # canonical: dotless, lowercased
```

Prefer writing the canonical form directly (`["go"]`). A leading-dot or mixed-case value such as `[".Go"]` is **not** an error — it is canonicalized to `["go"]` at load. What *is* rejected (a load error) is an entry that is empty, whitespace-only, or just a dot (`"."`), since each canonicalizes to a blank token that would match every extensionless finding; control characters are rejected too. There is **no** allow-list of known languages — third-party persona authors may declare any extension.

**Nil semantics.** Omit `language` (or leave it empty) and the agent carries no language constraint: it is eligible for **every** review regardless of the repository's detected language, with no routing preference. This is the default and keeps every pre-9.0 registry loading and routing unchanged.

### How routing works (`SelectEligibleSkeptics`)

When the verify stage picks skeptics for a finding, it first collects the eligible skeptics (excluding any whose model matches a crediting reviewer's — a model never verifies its own work), sorts them alphabetically for determinism, then applies a **two-partition reorder**:

1. **Matched partition** — skeptics whose `language` scope contains the finding's (normalized) file extension. These lead, so the per-finding skeptic cap favors them. Within this partition, ordering is by corroboration score (highest first, from prior-run scorecard data) then alphabetical; with no score data the partition is simply alphabetical.
2. **Unmatched partition** — every other eligible skeptic, in alphabetical order, appended after the matched ones.

**Silent, automatic fallback.** If no skeptic's `language` matches the finding — or the finding's file has no extension — the matched partition is empty and all eligible skeptics fall through to the unmatched partition. Selection proceeds exactly as it did pre-9.0: the review is never blocked for lack of a language-scoped skeptic, and no warning is emitted. A registry with only generalist (unscoped) skeptics routes precisely as before.

The runnable examples [`examples/registry-without-executor.yaml`](../examples/registry-without-executor.yaml) and [`examples/registry-with-executor.yaml`](../examples/registry-with-executor.yaml) each declare a `language` scope on an agent. See [personas-install.md](personas-install.md) and [personas-authoring.md](personas-authoring.md) for installing and authoring language-scoped community personas.

## Judge agents (`role: judge`, active in 6.0)

The cross-examination stage (`atcr debate`) casts three seats per disputed finding: a **proposer** (a crediting reviewer's agent), a **challenger** (a `role: skeptic` agent), and a **judge** (a `role: judge` agent). All three must be **distinct models** — enforced by the engine. Give the judge the strongest model available, with `tools: true` and `supports_function_calling: true` so it can read the cited code:

```yaml
agents:
  judge-opus:                 # the judge — a third distinct model, the strongest available
    persona: otto             # any persona; the judge prompt is engine-supplied
    provider: anthropic
    model: claude-opus-4-6
    role: judge
    tools: true
    supports_function_calling: true
```

When fewer than three distinct models are available across the roles, the stage records the item **unresolved** by default rather than loosening independence; opt in to a same-model persona fallback with `debate.allow_single_model: true` (or `--single-model`).

The stage reads an optional registry-level `debate:` block:

```yaml
debate:
  triggers:                   # which disputes to debate (default: all three)
    - severity_split
    - gray_zone
    - verification_disagreement
  max_items: 5                # cost cap; 0 = unlimited; overflow is recorded, never silent
  allow_single_model: false   # opt in to the same-model persona fallback
```

| Key | Default | Notes |
|-----|---------|-------|
| `triggers` | all three | Any subset of `severity_split`, `gray_zone`, `verification_disagreement`. An unknown trigger is a load error. |
| `max_items` | `5` | Highest-priority (by severity) disputes are debated; the rest are recorded as overflow. `0` = unlimited. A negative value is a load error. |
| `allow_single_model` | `false` | When `true`, fewer than three distinct models falls back to distinct personas on one model (disclosed as `single_model` in the artifacts and report). |

See [cross-examination.md](cross-examination.md) for the full mechanics, the judge envelope, and gate semantics.

## RedTeam agents (`role: redteam`)

`role: redteam` marks an agent as a dedicated red-team persona: one that hunts for ways the change can be attacked or abused, rather than reviewing it in general. Like `skeptic` and `judge`, it is an ordinary agent (provider, model, persona) with the role set:

```yaml
agents:
  redteam-qwen:
    persona: nadia            # a red-team persona
    provider: openrouter
    model: qwen/qwen3-coder-plus
    role: redteam
```

The value is matched case-insensitively and stored lowercase, like the other roles. A `role: redteam` agent is returned when a stage looks agents up by the `redteam` role, and never by a `reviewer`, `skeptic` or `judge` lookup.

**No stage selects it yet.** The role is accepted and recorded, but nothing picks red-team agents by role: `atcr verify` chooses only `role: skeptic` agents, and `atcr debate` casts only `role: skeptic` challengers and `role: judge` judges. A `role: redteam` agent named in a review roster still runs in the review fan-out like any other listed agent, because the fan-out does not filter by role.

## Per-file payload escalation (`payload_escalation:`)

The payload builder promotes an individual file above the run's configured payload mode when its change is structurally confusing, and prepends an AST skeleton of the file at `head` — see [payload-modes.md](payload-modes.md#automatic-per-file-escalation) for the full mechanics. Thresholds come from an optional registry-level block:

```yaml
payload_escalation:
  churn_ratio: 0.5        # max(added, deleted) ÷ HEAD lines that promotes diff → blocks
  min_hunks: 8            # separate hunks in one file that promotes diff → blocks
  hunk_gap_lines: 2       # two hunks closer than this many unchanged lines promotes diff → blocks
  min_cyclomatic: 20      # McCabe score of a CHANGED function that promotes diff → blocks
  max_files: 50           # changed-file ceiling; above it the whole feature is skipped
  max_skeleton_lines: 60  # declaration headers per skeleton; excess is elided with a notice
```

| Key | Default | Notes |
|-----|---------|-------|
| `churn_ratio` | `0.5` | Fraction of a file's `head` lines that must be touched, measured as `max(added, deleted)` so a moved block is not counted twice. Must be between `0` and `1.0`. Values above `1.0` are rejected as misconfiguration — the measured ratio can legitimately exceed 1.0 when a file shrinks, so a threshold above 1.0 would be a confusing way to express "only when the file shrank". |
| `min_hunks` | `8` | Fires at or above this many hunks in one file. `0` disables the signal; values above `1000` are rejected at load, since no real file reaches them and the signal would be silently dead. |
| `hunk_gap_lines` | `2` | Fires when two hunks are separated by fewer than this many unchanged lines. `2` is the narrowest setting that can fire: git never emits two hunks with zero unchanged lines between them (it merges them), so a gap below `1` is unreachable. Use `0` to disable adjacency; `1` is **rejected at load** because it would disable the signal while reading like the tightest possible window. |
| `min_cyclomatic` | `20` | Fires at or above this McCabe score, scored over the functions the diff **changed** (not the file-wide maximum). Computed for Go files only; other languages never fire this signal. `0` disables the signal; values above `1000` are rejected at load for the same reason as `min_hunks`. |
| `max_files` | `50` | Above this many changed files, escalation and skeletons are skipped entirely and `manifest.json` records `escalation_degraded: true`. |
| `max_skeleton_lines` | `60` | Declaration headers rendered per file. Beyond it the skeleton is truncated with an explicit `... N more declaration(s) elided` notice, so a generated file with hundreds of declarations cannot swamp a one-line diff. |

Every key is optional and falls back to its default. Setting a key to `0` disables that one signal; `max_files: 0` turns the whole feature off. A negative value is a load error. Like `verify:` and `debate:`, this block is **registry-only** — there is no project-config mirror and no CLI flag.

## Executor (fix generation, active in 7.0)

The review panel catches bugs with multiple models; a single **executor** model generates fixes for the findings worth fixing. This keeps fix generation cheap (one model, not N) and consistent (one model, one style), while letting you spend a more capable model on fix quality than on review breadth.

Fix generation is **opt-in and additive**: add an optional top-level `executor:` block and the fix phase runs during `atcr verify`, `atcr review --verify`, and the `atcr_verify` MCP tool. Omit the block and ATCR behaves exactly as before — no fix phase, no executor tokens, no errors. The executor is **not** part of the review panel: it lives outside `agents:` and carries its own role (`executor`).

```yaml
executor:
  name: opus                   # attribution label written into the finding's evidence
  provider: anthropic          # must reference a provider in providers:
  model: claude-opus-4-8
  persona: fixer               # default: fixer
  role: executor               # must be "executor" (defaulted)
  min_severity_for_fix: MEDIUM # fix floor: LOW | MEDIUM | HIGH | CRITICAL (default MEDIUM)
  max_estimated_minutes: 15    # complexity ceiling: skip-and-log findings whose EST_MINUTES exceeds this (1..10080); unset = no ceiling
  max_severity_for_fix: HIGH   # optional severity ceiling; must not be below min_severity_for_fix; unset = no ceiling
  fix_timeout_secs: 120             # optional per-fix timeout (seconds)
  temperature: 0.0             # API temperature [0,2]; default 0.0 (deterministic fixes)
  system_prompt: |             # optional: replaces the default fixer framing verbatim (supersedes persona)
    You are a senior Go engineer. Emit only gofmt-clean, idiomatic Go.
  rules:                       # optional coding guidelines appended to the fix prompt
    - Use tabs for indentation
    - Avoid panic() in library code; return errors instead
  agent_mode: false            # opt-in tool-loop fix generation (Epic 7.4); default false
  max_tool_calls: 10           # agent-mode tool-call budget per finding (1..1000; default 10)
```

| Key | Default | Notes |
|-----|---------|-------|
| `name` | `executor` | Attribution label; the finding's evidence gains `fix by <name>`. |
| `provider` | — | Required. Must reference a key in `providers:`. |
| `model` | — | Required. The fix-generation model id. |
| `persona` | `fixer` | Persona token used in the executor prompt. Superseded by `system_prompt` when that is set. |
| `role` | `executor` | Must be `executor` if set; any other value is a load error. |
| `min_severity_for_fix` | `MEDIUM` | A finding is fixed only when its severity is at or above this floor. Normalized to upper-case; a non-canonical value is a load error. |
| `max_estimated_minutes` | unset (no ceiling) | Complexity ceiling compared against a finding's `EST_MINUTES`: a finding above the bound is skipped and logged (`executor_ceiling_skip`), never attempted. Must be within `1..10080` when set; a non-positive or out-of-range value is a load error. Unset (omit the field) means no ceiling. |
| `max_severity_for_fix` | unset (no ceiling) | Severity ceiling — the upper counterpart of `min_severity_for_fix`: a finding whose severity is above this is skipped and logged rather than fixed. Normalized to upper-case; a non-canonical value, or a value below `min_severity_for_fix`, is a load error. Unset means no ceiling. |
| `fix_timeout_secs` | inherit | Optional per-fix timeout in seconds; a non-positive or out-of-range value is a load error. |
| `temperature` | `0.0` | API temperature for fix calls. Must be within `[0, 2]`; an out-of-range value is a load error. Sent on every call — when omitted it defaults to `0.0` so fixes are deterministic (rather than inheriting the provider's own, often higher, default). |
| `system_prompt` | — | Optional. Replaces the default `"You are <persona>, a code-fix executor…"` framing verbatim; `persona` is then ignored for the call. The finding metadata, rules, and code snippet are still appended after it. Capped at 4096 characters. Unlike `persona`, `name`, and `rules`, control characters (including CR/LF) are **intentionally permitted**: a system prompt is a full, multi-line instruction block whose newlines are legitimate structure, not a mid-sentence token. The trust boundary is the registry itself — it is assumed self-authored, so a value that could forge prompt lines is your own input. Do not paste an unverified third-party registry's `system_prompt` without review. |
| `rules` | — | Optional list of coding guidelines appended to the fix prompt as a constraints block, so generated fixes match your project's conventions. Each rule must be non-empty, free of control characters, and at most 512 characters; a violation is a load error. |
| `agent_mode` | `false` | Opt-in (Epic 7.4). When `true`, the executor explores the codebase with read-only tools (`read_file`, `grep`, `list_files`) before proposing a fix, instead of working from a single pre-loaded snippet. Default `false` keeps the unchanged snippet path. |
| `max_tool_calls` | `10` | Agent-mode tool-call budget per finding (maps to the tool loop's `max_turns`). Must be within `1..1000` when set; a non-positive or over-cap value is a load error. Ignored when `agent_mode` is `false`. |

A fix is generated only for a finding that is **HIGH-or-better confidence** (so a `VERIFIED` finding — one a skeptic confirmed — is included) **AND** at or above `min_severity_for_fix`. The executor reads a snippet of the cited code from the review snapshot for context, then writes a minimal fix into the finding's `fix` column and appends `fix by <name>` to its `evidence` (no new column is added). Generation is idempotent per executor: a re-run does not re-fix an already-attributed finding. A failed or empty completion leaves the reviewer's own fix suggestion in place and never fails the run.

**Complexity ceilings (`max_estimated_minutes`, `max_severity_for_fix`, Sprint 32.1)** bound the fix work a single executor attempts, on top of the confidence and `min_severity_for_fix` gates above. When a finding's `EST_MINUTES` exceeds `max_estimated_minutes` (or its severity exceeds `max_severity_for_fix`), the executor **skips and logs** it — an `executor_ceiling_skip` warning plus an explicit note in the finding's `fix` warning — rather than attempting it, so a cheap or local model does not burn a hallucinated partial fix on work beyond it. The check runs **before dispatch**, so an over-ceiling finding costs no model round-trip. An executor may also **self-decline** a dispatched fix it judges too complex; that decline surfaces through the identical skip-and-log contract, never as a partial fix. Both ceilings default to unset (no ceiling), so an executor without them behaves exactly as before.

**Adversarial diff-smell gate (Epic 35.3).** Every generated fix is scanned for over-simplification fingerprints before it is written to the finding — the "reward hack" failure mode where the model makes the finding go away instead of fixing it. The gate is **always on** and has no configuration knob, like the local Go syntax guard alongside it.

| Verdict | Smells | Behavior |
|---------|--------|----------|
| **HARD** | `test_only` (the fix changed only test files), `test_deleted` (a test file was deleted outright), `weakened_assertion` (a test dropped assertions without replacing them) | The fix is **withheld** — never written to `fix`. The executor gets exactly **one** self-correction round with the rejection evidence in its prompt. A second HARD verdict **halts** the finding through the same skip-and-log contract as a self-decline: an `executor_smell_reject` warning plus a note in the finding's `fix` warning, and no fix. |
| **SOFT** | `suppression` (a lint/type-checker suppression), `empty_catch`, `stub_body`, `weakened_assertion` when assertions were replaced one-for-one (equal counts cannot prove a weakening, so it annotates rather than blocks) | The fix is **accepted** — it is usable — but annotated `NEEDS_REVIEW` in the new `fix_review` field, so a human sees which shortcut was taken. `atcr report` renders it as a `🔍 Fix review:` line alongside the fix. |
| **clean** | — | Written normally. |

Two deliberate scoping rules keep the gate from firing on legitimate work:

- **Only unified diffs are scanned.** A fix is free-form by design (`"corrected code or a precise change instruction"`), so anything that is not diff-shaped — prose, a bare snippet — passes through untouched. This matches `--auto-fix`, which already skips a fix it cannot parse as a diff.
- **`test_only` is suppressed when the finding itself cites a test file.** A finding in a test file produces a test-only fix by construction, so the detector would otherwise reject every one of them. `weakened_assertion` and `test_deleted` are **not** suppressed — deleting a test or its assertions is the exact hack this gate exists to catch, in test files most of all.

A fix larger than 256 KiB is not scanned (an `executor_smell_skipped` warning records that it was written unscanned, so "clean" is never confused with "never checked").

**Executor pipeline log classes.** The executor reports every outcome it does not treat as a clean fix under a named pipeline class, so an operator reading a log line can tell what happened without inferring it. The class names the CAUSE; the finding's `fix` warning is the durable per-finding record.

| Class | Cause |
|-------|-------|
| `executor_ceiling_skip` | The finding was skipped before dispatch — over `max_estimated_minutes` or above `max_severity_for_fix` — or an executor self-declined a dispatched fix as beyond it. |
| `executor_fix_failed` | A provider/transport or parse failure: the model never produced a usable reply. |
| `executor_agent_refused` | A content-shape decline in agent mode: the reply arrived intact but its shape makes the patch unreliable — think markup survived the strip, or an unopened closer left a fix envelope on both sides or only before it, so no fix is provably the committed one. A usable fix only before the closer with nothing usable after may be an abandoned draft (a real fix followed by prose quoting the closer has identical structure), and every non-empty fix is eligible to be written to tracked source, so it is refused too. The fix is withheld and the finding goes unrepaired. |
| `executor_truncated_fix` | The reply was cut off on `finish_reason=length`, so the patch is incomplete by construction. This can accompany `executor_agent_refused` — a truncated reply is a likely producer of unbalanced think markup — and both are emitted when it does. |
| `executor_empty_fix` | The reply parsed but carried an empty `fix` field. |
| `executor_salvaged_reasoning` | The client promoted chain-of-thought into the content; reasoning is not a patch, so it is refused rather than written to `fix`. |
| `executor_smell_reject` | The adversarial diff-smell gate returned HARD: the fix rewrote tests rather than the code. One retry is offered; a second HARD verdict halts the finding. |
| `executor_smell_skipped` | The fix was too large to scan (over 256 KiB), so it was written **unscanned** — never to be confused with "clean". |
| `executor_attribution_skip` | The finding was skipped because its evidence already carries a `fix by <executor>` attribution — either a cluster-merged record whose `fix by` came from a member other than the one whose fix survived, or the ordinary re-verify of a finding this executor already fixed. This class is logged at Debug level only and no `fix` warning is written: the skip site cannot tell those two cases apart, so it fires on **every** attribution skip, and a per-finding warning would repeat for every already-fixed finding on every run. |

The retry fires only for a fix that was actually rejected; a clean or SOFT fix never triggers one. Its cost depends on the path: on the snippet path it is exactly one extra model round-trip, but on the agent path it is a full second tool-loop run — up to `max_tool_calls` extra provider calls and a second `fix_timeout_secs` of wall clock.

A **two-tier cheap-then-frontier workflow** is assembled today by running atcr twice against the same `findings.json` with two registry files — a cheap tier with a low ceiling first, then a frontier tier with a higher or no ceiling second. The second run reads the first run's findings and, because fix attribution is keyed on the executor `name`, fixes only the findings the first tier skipped — never re-attempting one already fixed. Both tiers **must set the same executor `name`** for this to hold: attribution is name-scoped, so two tiers with *different* names would let the second tier re-fix a finding the first already fixed — there is no separate cross-tier lock, the shared name **is** the partition guarantee. (This is the two-independent-runs interpretation — interpretation (a): a single `ExecutorConfig` per run, run twice — not an in-process ordered executor chain, which this design deliberately does not add.) Every fix-eligible finding — one at HIGH-or-better confidence and at or above `min_severity_for_fix` — ends up fixed by exactly one tier or explicitly skipped-and-logged, never both and never neither (a finding below those gates is fixed by neither tier, as it is for a single executor). No new CLI flag or in-process executor chain is introduced — the two tiers are simply two independent runs. The [`examples/registry-with-executor.yaml`](../examples/registry-with-executor.yaml) (cheap tier) and [`examples/registry-with-executor-tier2.yaml`](../examples/registry-with-executor-tier2.yaml) (frontier tier) pair is a runnable worked example.

The `temperature`, `system_prompt`, and `rules` fields (Epic 7.0.1) let you control fix determinism and style without editing ATCR source — e.g. pinning `temperature: 0.0` for reproducible fixes, or adding `rules` so generated fixes pass your linters on the first CI run. Cross-provider temperature normalization (Anthropic vs OpenAI ranges) is handled at the gateway layer, not in ATCR: the value is validated to `[0, 2]` and passed through unchanged. **Caveat:** ATCR validates only against the generic `[0, 2]` range, not your provider's native ceiling. If you call a provider directly (no normalizing gateway) with a value above its native maximum — e.g. `1.8` against Anthropic's `1.0` ceiling — the provider rejects the request at call time, and the fix simply fails (the rejection surfaces in the run's fix-failed warning, not as a load-time error). Pin `temperature` within your provider's native range, or route through a gateway that normalizes it.

**Agent mode (`agent_mode`, Epic 7.4)** changes how the executor gathers context, not what it produces. In the default snippet path the executor sees only a fixed window (±30 lines) around the cited line. With `agent_mode: true` it instead borrows the same read-only tool harness the skeptics use and runs a read/search loop — reading the cited file, following imports or callers, grepping for a type definition — before proposing the fix. This reuses the dispatcher already open for verification: no second snapshot, no extra git checkout. The fix still lands only in the `fix` column (it is never executed), and failure isolation is unchanged — a tool-loop timeout, tripped budget, provider error, or unparseable response records a `fix` warning on the finding and never fails the run or drops a finding.

Use it when findings are **cross-file** (a fix that depends on a type, interface, or caller defined elsewhere), where a single snippet is too narrow. The trade-off is cost: each tool call is an extra model round-trip, so agent mode adds latency and tokens that the snippet path does not. `max_tool_calls` (default 10) caps that spend per finding — the executor must propose its fix from what it has read once the budget is reached. Raise it for deep cross-file work, lower it to bound cost; the hard ceiling is 1000 (the same cap the skeptic tool loop uses). If the tool harness is unavailable for a run (no skeptic ran and no snapshot was built), `agent_mode: true` degrades gracefully to the snippet path with a logged warning rather than failing.

The runnable examples [`examples/registry-with-executor.yaml`](../examples/registry-with-executor.yaml) (a cheap tier-1 executor) and [`examples/registry-without-executor.yaml`](../examples/registry-without-executor.yaml) show both shapes side by side; [`examples/registry-with-executor-tier2.yaml`](../examples/registry-with-executor-tier2.yaml) is the frontier tier-2 companion for the two-tier workflow described above.

> Posting these fixes as inline PR comments is owned by a separate GitHub Action (Epic 7.3); this stage stops at populating the `fix` column in the findings artifacts.

## Review-constraint fields (active in 2.2)

Three optional per-agent guardrails bound what a reviewer contributes to the fan-out. They exist because a weak or mis-prompted model can drift off its role and flood the merged stream with low-value noise — e.g. hundreds of blank-line `LOW` style findings that bury the handful of `HIGH` findings stronger models caught. All three are optional and backward-compatible: an unset field imposes no constraint, so an existing registry keeps loading unchanged.

| Field | Type | Default | Validated at load | Effect |
|-------|------|---------|-------------------|--------|
| `scope` | string[] (per agent) | — (all categories) | every entry must be non-empty; an off-vocabulary entry warns on stderr rather than failing the load | **Soft** prompt-injection focus hint. The listed categories are appended to the agent's persona prompt as a "Review Focus" instruction steering it toward those areas. It is *not* a hard filter — out-of-category findings are never dropped, so a genuine cross-cutting issue is preserved. Use it to nudge a specialist (e.g. a performance reviewer) without silencing it. Entries should be members of the closed CATEGORY vocabulary (`reconcile.Categories()`, the same list injected into every prompt): the focus block is appended *after* the rendered prompt, so a non-member still steers the review but ends the prompt by naming a word the prompt's own vocabulary rule declared illegal. Load reports one as `warning: agent '<name>': scope entry "<entry>" is not a member of the closed CATEGORY vocabulary`, with a `did you mean` suggestion when the entry is within one or two edits of a real member. |
| `min_severity` | string (per agent) | `LOW` (no floor) | one of `CRITICAL`, `HIGH`, `MEDIUM`, `LOW` (case-insensitive; normalized to upper-case) | **Hard** floor enforced in fan-out post-processing: findings below this severity are dropped from the agent's `findings.txt` before reconciliation. A dropped count is logged to stderr. |
| `max_findings` | int (per agent) | — (unlimited) | must be `> 0` | **Hard** cap enforced in fan-out post-processing: the agent's findings are truncated to this many, keeping the **most severe** first (a severity-sorted cap, so a flood of `LOW` items can never push out a `HIGH` one). A truncated count is logged to stderr. |

`min_severity` and `max_findings` are enforced deterministically in the fan-out per-source path (right after the engine stamps the `REVIEWER` column from the agent key), never in the reconciler — the reconciler stays source-agnostic. `scope` is applied earlier, as soft prompt injection at agent build time.

**Put these fields on a *rostered* agent** (one listed in `agents` or `serial_agents`). A fallback inherits all three from the primary it stands in for — the constraint follows the slot, like the persona prompt — so `scope`/`min_severity`/`max_findings` set on an entry that is *only* reachable as a fallback are ignored: the primary's constraints govern whoever ultimately answers that slot.

```yaml
agents:
  bruce:
    persona: bruce
    provider: openrouter
    model: anthropic/claude-3.7-sonnet
  # A weaker model rostered directly (not as a fallback), constrained so it
  # contributes a focused, bounded review instead of flooding the stream:
  # performance-focused, no LOW noise, and a hard volume cap. Because it is a
  # primary roster entry, its own constraints below actually take effect.
  nemo:
    persona: bruce
    provider: openrouter
    model: nvidia/nemotron-nano
    scope: ["performance", "complexity"]   # soft focus hint injected into the prompt
    min_severity: MEDIUM                    # drop LOW findings before reconciliation
    max_findings: 20                        # keep at most the 20 most severe
```

An out-of-range value (an unknown `min_severity`, a non-positive `max_findings`, or a blank `scope` entry) is a load error, so a misconfiguration is caught at load rather than mid-run.

A well-formed `scope` entry that is simply outside the CATEGORY vocabulary **is not a load error** — it warns on stderr and the registry keeps loading, because scope is a soft hint and a pre-existing config naming a non-member must not be broken by the vocabulary landing. That makes it the one scope misconfiguration you have to read stderr to notice, so prefer vocabulary members when writing focus words.

## Verifying the configuration (`atcr doctor`)

`atcr doctor` is the recommended check to run right after `atcr init` and after any registry edit. It resolves the **effective roster** — every agent in `agents` and `serial_agents`, plus every agent reachable through `fallback` chains — deduplicates it to the distinct `(provider, model, base_url)` targets, and invokes each target **once** with a trivial nonce prompt. Success is verified by the marker appearing in the response content, not merely by HTTP 200.

```bash
atcr doctor                      # human-readable table
atcr doctor --json               # machine-readable, stable schema
atcr doctor --agents bruce,kai   # test only these listed agents (their fallback chains are still endpoint-probed)
atcr doctor --max-tokens 4096    # raise the completion budget for thinking models
atcr doctor --timeout 30         # per-call timeout in seconds
```

Flags: `--max-tokens` (default `8192`), `--timeout` (default `60`s), `--json`, `--agents <a,b,...>` (restrict to a subset of the directly-listed agents — each selected agent's fallback chain is still endpoint-probed so its health verdict stays accurate; the persona scan never walks the chain). The token budget defaults high on purpose: reasoning/thinking models spend completion tokens on internal reasoning, so a small budget can exhaust before the marker is emitted. It is deliberately the **same** default the review fan-out applies, so an agent that declares no `max_tokens` is probed at the cap `atcr review` will actually use — a probe is only evidence about the invocation it reproduces. Setting `--max-tokens` explicitly also overrides every declaration, so agents sharing an endpoint then collapse to a single probe instead of one per declared cap.

Doctor also reports panel-composition gaps: the built-in persona class guard walks embedded built-ins only, so an agent whose persona is a community (or hand-edited project) prompt can lack the panel-wide predicate-exhaustiveness rule with nothing failing anywhere. When a **directly-listed** agent — one named in `agents` or `serial_agents` — resolves to such a prompt, doctor prints a stderr warning naming the agents, and `--json` carries them as `predicate_rule_gaps`. This is advisory — it does not change the exit code — but it is the signal that one panel member will not hunt the defect class the rest of the panel was tuned for.

The persona scan is deliberately narrower than the effective roster: it does **not** walk `fallback` chains. A fallback's own persona never renders, because `atcr review` resolves a chain's persona by the **primary's** name and passes it to every fallback — so naming a `-backup` entry's rule gap would send you to edit a file that changes nothing.

A persona that cannot be **resolved at all** is reported separately, as `persona_resolution_errors` in `--json` and as its own stderr line. It is not a rule gap: a prompt nobody could read supports no verdict about which rules it carries. Unlike `predicate_rule_gaps`, **doctor exits non-zero on it** — `atcr review` resolves the same personas and hard-fails the run, so such an agent has no working invocation path, which is exactly what this command's exit code reports. That matters most under `--json`, which prints no human warning: the exit code is the only signal a CI gate gets.

### Status classes

| Status | Meaning | Typical fix |
|--------|---------|-------------|
| `ok` | Marker returned in visible content | — |
| `ok_warning` (marker absent) | HTTP 200 but the marker was absent/empty (often a thinking model that spent the whole budget reasoning) | Raise the agent's `max_tokens` declaration, or pass `atcr review --max-tokens N`. (When `max_tokens_source` is `flag`, your own `--max-tokens` capped this probe — raise it to re-probe.) |
| `ok_warning` (salvaged reasoning) | HTTP 200 but the reply carried no content — the marker came back only in the reasoning the client salvaged into the content field — the provider answered on the reasoning channel, not with content. When the marker is absent from that reasoning too, the row keeps the marker-absent remedy above and appends the salvage note instead. This row still counts as a working path node: doctor's exit code stays 0 and the `N ok` count includes it, because the exit code is an endpoint-reachability contract — the row's hint, not the exit code, is what reports that the agent answered on the reasoning channel. | Repoint the agent to a model that answers with content — raising `max_tokens` may leave room for content after the reasoning, but an agent that answers on the reasoning channel is not a dependable reviewer. |
| `ok_warning` (no input budget) | The endpoint is healthy — **this class fires whether or not the marker came back**, and when it did not, the row says so and this remedy replaces the marker-absent one above — but the resolved window leaves no input budget once the output cap, the replayed-reasoning reserve (tool-loop agents only — see **Replay budget.**), and the fixed prompt overhead are reserved — so `atcr review` would ship only the smallest single file, or refuse the run outright under `on_overflow` `fail`/`fallback`. The cap in the hint is the one **`atcr review`** resolves — the agent's own `max_tokens` declaration, else the built-in default `8192` — which may differ from the cap this probe used. The two **differ** whenever `atcr doctor --max-tokens N` is passed with an `N` that is not the cap review would resolve for that agent; unflagged they are always the same value, and they also coincide when `N` equals the agent's own declaration (or `8192` for an agent that declares none). When they differ the hint's number can disagree with the row's own `max_tokens` column; act on the hint's. Read the row's `context_window_tokens` against that number. | **Do not raise the cap** — it is reserved out of this same window, so raising it deepens the problem while the probe still passes (the marker prompt is trivial at any cap). Instead: lower its `max_tokens`, or raise (or drop) its `context_window_tokens` declaration. This verdict fires **regardless** of `atcr doctor --max-tokens`: doctor's flag is not in review's resolution order, so it neither triggers the warning nor suppresses it, and an agent whose own `max_tokens` declaration closes its budget is still reported on a flagged run. |
| `auth_failed` | 401/403 | Check the API key in the provider's `api_key_env` |
| `not_found` | 404 | Check the `model` name and the provider `base_url` |
| `rate_limited` | 429 | Retry later, or test a smaller `--agents` subset |
| `provider_error` | 5xx or other non-classified HTTP error | Inspect the bounded error-body snippet in the row |
| `network_error` | Transport-level failure (DNS, connection, TLS) | Check connectivity and `base_url` host |
| `timeout` | Per-call deadline exceeded | Raise `--timeout` |
| `missing_key` | The provider's `api_key_env` variable is unset — reported **without any network call** | `export` the named variable |
| `invalid_config` | `base_url` empty or malformed — reported **without any network call** | Set a valid `http(s)` `base_url` |
| `short_reply` | The endpoint answered, but its reply to the review-shaped `response_format` probe was under the 16-token floor (provider-reported `completion_tokens`, less reported `reasoning_tokens`); the hint names the model. Fails the exit code. See **`response_format` verification detail.** | Fix the model's chat template and stop tokens, then re-run doctor |

A failure class always references the **environment variable name**, never its value: no secret is ever logged.

### Thinking verdict

Each agent that declares `thinking` or `thinking_level` gets a thinking verdict. A style alone sends nothing, so it gets none. The marker probe carries the agent's own declaration, so a declared agent gets its own probe target, apart from an undeclared agent on the same endpoint. Thinking counts as on when the reply shows `reasoning_tokens > 0` or non-empty reasoning content (a `reasoning_content` or `reasoning` field, or inline `<think>` text in the content; an empty `<think></think>` pair or blank reasoning does not count); any signal alone is enough, because some upstreams never report `reasoning_tokens`. A `</think>` with no opener BEFORE it counts as a signal too when non-blank text precedes it — the rule is positional and is re-applied after each pair, so neither a later opener nor an earlier empty pair hides a reply that started mid-thought, because a reasoning-style chat template can put the opener in the prompt so the reply starts mid-thought carrying only the closer — a closer with nothing but whitespace before it is the same correctly-off hybrid-template shape as the empty pair above, and counts no more than it does; a block counts wherever it sits in the content, including after the answer, because the probe's own prompt contains no tag, so a trailing block is the model still thinking rather than quoting the tag. A reply that shows neither is judged only when the provider is shown to report reasoning: by a reported reasoning-token count of 0, or else by one control probe, the same prompt and cap without the declaration. The verdict is a warning: it never changes the ok/failed count or the exit code. A row that placed no call (`missing_key`, `invalid_config`) gets no verdict, and neither does a row whose call failed permanently — `auth_failed` (401, 403), `not_found` (404), or `network_error` without a truncation — because those failures repeat identically on a re-run and would only bury the real cause. Each probe carries the agent's `preserve_thinking` declaration when one is declared, and the verdict detail names it (`preserve_thinking: on`); a single-turn probe cannot verify it, because the flag's effect is on later tool-loop turns, which the probe never reaches. A probe rejected with a 4xx while carrying the flag should be retried without the flag before changing the style — the rejection may be the flag, not the thinking declaration.

| Verdict | Meaning | What to do |
|---------|---------|------------|
| `honored` | `thinking: off` with no reasoning signal, from a provider shown to report reasoning; or `thinking: on` (or a level) with a signal; or a level with no signal while the control probe shows reasoning, since the level changed the reply. A signal shows only that thinking is on: it does not prove the declared level was applied (for example `reasoning_effort: low`). | Nothing. |
| `not_honored` (declared `off`) | `thinking: off` but the reply still carried a signal (a signal decides even on a cut-off reply). The model likely ignores the declared field and keeps thinking. Also reported when the provider rejects the declared call with a 4xx (other than 401, 403, 404, 408, 429) but accepts the same prompt without the declaration. | Try another `thinking_style` from the style table. If no style works, use a larger `max_tokens` or a different model — the runaway thinker still needs room. |
| `not_honored` (declared `on`) | `thinking: on` (or a declared level) with no reasoning signal from a provider shown to report reasoning. The model likely ignores the declared field. Also reported when the provider rejects the declared call with a 4xx (other than 401, 403, 404, 408, 429) but accepts the same prompt without the declaration. | Try another `thinking_style` from the style table. If no style works, use a different model — more `max_tokens` cannot make an ignored `on` declaration produce reasoning. |
| `unverified` | The call failed transiently (429, 5xx, timeout), the reply was cut off before any signal showed, the control probe failed or was cut off, or neither call showed a signal, so the provider may not report reasoning at all. Permanent failures — `auth_failed` (401, 403), `not_found` (404), and `network_error` (a transport-level failure or an empty completion) — repeat identically on a re-run, so those rows get no verdict rather than unverified. | Re-run doctor. For a cut-off reply, raise the agent's `max_tokens` or pass `--max-tokens`. |

The HINT column labels a `not_honored` or `unverified` verdict as `thinking not honored:` or `thinking unverified:`, after any `response_format` label. In table mode, stderr prints one warning line for each declared polarity of `not_honored` (the remedy differs by polarity), plus one warning line for `unverified`, naming the agents and models; `honored` prints none.

### Exit codes

- **0** — every directly-listed agent has at least one working invocation path (its primary target *or* any fallback in its chain). A `fallback` that works covers a failing primary.
- **1** — at least one listed agent has no working path.
- **2** — usage/configuration error (missing or invalid registry / project config, bad flag value, unknown `--agents` name).

### JSON schema (`--json`)

A stable top-level object with an `agents` array; one entry per effective-roster agent (fallback agents included):

```json
{
  "agents": [
    {
      "agent": "bruce",
      "serial": false,
      "provider": "openrouter",
      "model": "anthropic/claude-3.5-sonnet",
      "status": "ok",
      "latency_ms": 412,
      "hint": "",
      "detail": "",
      "source": "user",
      "context_window_tokens": 200000,
      "window_source": "table",
      "max_tokens": 8192,
      "max_tokens_source": "default",
      "review_max_tokens": 8192
    }
  ]
}
```

`thinking_status` (`honored`, `not_honored`, or `unverified`), `thinking_detail` (the reason, secret-redacted), and `thinking_declared` (the declared polarity the verdict measured — `off`, `on`, or the declared level, so remedies can be split by polarity without parsing the detail prose) are present only for an agent that declares `thinking` or `thinking_level` whose probe placed a call and did not fail permanently (`auth_failed`, `not_found`, `network_error` — except a truncated reply, which still gets one); see [Thinking verdict](#thinking-verdict).

`served_model` is the model the endpoint says it served — the `model` field of its reply to the marker probe — reported only when it differs from the requested `model`, for example when a router or alias answered with another model. It is omitted when the reply names no model, names the requested one, or no call was placed. It is informational: it never changes `status` or the exit code.

`model_warnings` (top level, beside `agents`) lists each configured model id the Synthetic endpoint no longer serves. For every agent whose resolved `base_url` is the quickstart manifest's Synthetic `base_url` (the same resolution `atcr review` calls, project-overlay agents included), doctor fetches `<base_url>/models` once per `base_url`, with the agent's key when it is set. An id missing from that list gets one entry with `agents`, `model`, `base_url`, `family` and `newest` (the newest eligible id of the id's family on `/models`) when they are known, `served_model` when the probe reported one, and `message`, the same text the human view prints on stderr as `doctor: WARNING — model not in /models: …`. The message names the replacement — the served model when there is one, otherwise the family's newest id — and the fix: edit the `model:` line in `~/.config/atcr/registry.yaml` (`.atcr/registry.yaml` for a project-overlay agent) to that id, or rerun `atcr quickstart --force` (local user-registry agents only). Under `ATCR_REGISTRY_URL` the local file is not read, so a user-registry agent's fix names the shared registry that variable serves instead, without the quickstart alternative. An id that matches no family, or whose family has no eligible id, still warns, and its fix points at `<base_url>/models`. When the fetch fails, the body is not a model list, or the list has no entries, doctor checks no id on that `base_url` and says so in `model_notes` (stderr: `doctor: note — …`). Both are advisory and never change the exit code; the agent-path (AXI) result does not carry them.

`hint` (actionable next step) and `detail` (a bounded, secret-redacted provider error snippet) are present only when relevant and omitted when empty. `source` is the agent's definition tier — `user` or `project` — surfaced so overlay shadowing is visible rather than silent; the human-readable table shows it as a `SOURCE` column. The doctor invokes each distinct target at most once, so several agents that share a `(provider, model, base_url)` report the same latency and status.

`context_window_tokens` is the window the fan-out will actually size this agent's payload against, and `window_source` names the tier it came from — `declaration` (the agent's own `context_window_tokens`), `table` (atcr's static model table), or `default` (the conservative 32,768 fallback). The table renders both as one `WINDOW` cell, e.g. `262144 (declaration)`, and appends the probed output cap when one was applied: `32768 (default) / cap 32000 (declaration)`. When review's cap differs from the probed one — doctor's `--max-tokens` caps the probe only, while the `ok_warning` hint speaks for the review run — the cell carries that operand too: `32768 (default) / cap 4096 (flag) / review cap 32000`. When the probe applied no cap at all but the row is still healthy enough to carry a hint — a firing zero-budget verdict is `ok_warning` — the review operand appears without a probed cap beside it: `32768 (default) / review cap 8192`. A row that placed **no call** (`missing_key`, `invalid_config`) carries neither cap, so the two-part form is never a cap the probe used. The caps share that cell rather than taking a column of their own because the numbers are one story — the cap is reserved out of the window when the payload is sized — and because the `ok_warning` hint tells the operator to change the cap, which a table that omitted it would name without showing.

`max_tokens` is the output cap the probe actually ran at, after the same `--max-tokens` → agent declaration → unset resolution the probe applies. It is reported for the same reason the window is: the cap is applied silently, so an `ok_warning` row is otherwise unreadable — an operator cannot tell whether the probe ran at the agent's own declaration or at doctor's default, and that is exactly what decides whether raising the declaration would change anything.

`max_tokens_source` names the tier that cap resolved from — `flag` (an explicit `--max-tokens`), `declaration` (the agent's own `max_tokens`), or `default` (doctor's built-in probe budget) — and is read together with `max_tokens` for the same reason `window_source` is read with `context_window_tokens`: the number alone cannot show whether a declaration took effect, since an agent declaring exactly doctor's default is indistinguishable from one declaring nothing. It also decides the `ok_warning` remedy: when the source is `flag`, the hint points at `--max-tokens` (which capped that probe) instead of telling you to raise a declaration your own flag overrode. Omitted when no call was placed.

`review_max_tokens` is the cap `atcr review` will resolve for this agent absent a review-side `--max-tokens` — the agent's own declaration, or the shared default when undeclared. It is the operand the zero-budget verdict and its `ok_warning` hint actually speak for: doctor's `--max-tokens` caps the probe only, so under the flag `max_tokens` and `review_max_tokens` genuinely differ, and a budget re-derived from `context_window_tokens` and `max_tokens` alone would disagree with the hint atcr shipped. The budget itself is `context_window_tokens − review_max_tokens − 4096`, where **4096** is atcr's fixed prompt overhead (the constant the prose elsewhere calls "the fixed prompt overhead"); all three operands are needed, so a consumer re-deriving from two of them will not reproduce the number. Always present, like `max_tokens` — a `0` or absent value means the report predates this field, never that the cap is zero: `Run` floors it at the shared default and cannot emit `0`.

`max_tokens` is **always present**, unlike `hint`, `detail` and `source`. A `0` means **no cap was applied**: either the probe short-circuited on `invalid_config` or `missing_key` before resolving a budget, or the resolved budget was non-positive and the request went out uncapped. The second case cannot be reached through the CLI — `--max-tokens` at or below `0` is rejected, and an agent declaration is validated into `1..1000000`. The field is not omitted when zero precisely so that state stays distinguishable from a report produced by an atcr predating the field, the same rule `truncated_zero_findings` and `fallback_count` follow in `summary.json`.

Read the pair together. The number alone cannot show whether a declaration took effect: a declaration that was ignored and a static-table hit that happens to agree look identical. The tier alone cannot show whether the value is plausible for the model. Seeing `512000 (declaration)` beside a model the table pins at `128000` is how an over-declaration becomes visible here rather than mid-run as an opaque provider HTTP 400. Note the window is **per agent**, not per target: two agents sharing one `(provider, model, base_url)` probe can report different windows when only one of them declares.
