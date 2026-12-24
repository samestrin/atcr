# Providers

> Status: draft — bones for Epic 1.0 task 13; provider examples verified at implementation time.

atcr talks to any OpenAI-compatible `/chat/completions` endpoint. There are two ways to wire a roster, and the right one depends on how heterogeneous it is.

## Synthetic — the quickstart default

`atcr quickstart` sets up the **Synthetic** flat-rate subscription endpoint as the one-command default: it writes a `synthetic` provider and a GLM/Kimi/DeepSeek reviewer roster into your registry. How it picks the model ids, and what it will not touch:

- **Live ids at setup.** Quickstart reads Synthetic's `/models` list and writes the newest eligible id of each family (GLM, Kimi and DeepSeek) into the generated registry, so a fresh install never starts on an id the provider only aliases. When the lookup cannot run — `--offline`, no network, a timeout, an HTTP error, a bad response, or a family missing from the list — it writes the bundled ids instead and prints one stderr line naming the reason. The two lists never mix.
- **An existing registry is never rewritten.** If `~/.config/atcr/registry.yaml` already exists, quickstart leaves it untouched and prints the generated providers/agents block for you to merge by hand only when that registry does not yet define every agent listed in `.atcr/config.yaml`; a registry that already defines them all is left untouched with nothing to merge. Only `--force` replaces an existing registry.
- **`atcr doctor` catches ids that leave the list.** For every agent whose resolved `base_url` is Synthetic, doctor fetches the live `/models` list once and warns when a configured model id is no longer on it, naming the model the endpoint served (or the newest id of the id's family) and the fix: edit the `model:` line, or rerun `atcr quickstart --force`. The agent path (AXI) carries the fix as one `help[]` line; `atcr doctor --json` carries the warnings as `model_warnings`. A failed lookup, a body that is not a model list, or an empty list adds one note instead of warnings. Both the warnings and the note are advisory — doctor's exit code never changes. See [registry.md](registry.md) for the full `model_warnings` schema.

"Flat-rate subscription" means the provider's plan is billed per subscription, not per token — usage does not add to a meter beyond the plan's limits.

## Direct (always works, zero infrastructure)

Each provider is a `base_url` + an environment variable holding the key:

```yaml
# ~/.config/atcr/registry.yaml
providers:
  openai:
    base_url: https://api.openai.com/v1
    api_key_env: OPENAI_API_KEY
  openrouter:
    base_url: https://openrouter.ai/api/v1
    api_key_env: OPENROUTER_API_KEY
  local:
    base_url: http://localhost:11434/v1   # ollama, llama.cpp, vllm, ...
    api_key_env: OLLAMA_API_KEY
```

Keys are resolved from the environment at invoke time — never stored, never written to disk by atcr.

> **Local endpoints still need an `api_key_env` placeholder.** `api_key_env` is required on every provider, and atcr errors at invoke time if the named variable is unset or empty — even for the keyless `local` endpoint above. Export any non-empty value before running (`export OLLAMA_API_KEY=local-no-key-needed`); the value never travels beyond wherever `base_url` points, so with `base_url` on `localhost` nothing leaves the machine. This is the zero-egress path for the shipped `local` personas (`gerald`, `orson`, `liam`) — see [personas-install.md](personas-install.md#local--privacy-first-zero-data-egress--opt-in).

## When you need what

- **Prompt-based panel review: nothing is required.** Direct provider blocks like the ones above are the complete setup — no proxy, no infrastructure.
- **Tool-calling reviewers (shipped, opt-in per agent via `tools: true`): a normalizing proxy is recommended — not required — for maximum compatibility.** Function-calling dialects vary enough across providers that a proxy meaningfully raises the fraction of your roster that tool-calls cleanly.

## The recommended proxy: LiteLLM (or similar)

Route providers through a normalizing proxy such as [LiteLLM](https://github.com/BerriAI/litellm) and point atcr at the proxy as a single provider. A proxy buys:

- **Tool-call normalization.** Providers diverge on function-calling dialects: parallel tool calls, tool-call JSON emitted as plain text in `content`, off-spec "compatible" servers. A proxy flattens most of this before atcr sees it.
- **Reasoning/thinking token normalization.** Reasoning models return thinking in different fields (`reasoning_content`, thinking blocks, vendor extensions). atcr reads findings from `message.content`. When `content` comes back empty the client promotes `reasoning_content` into it and marks the reply **salvaged**, so a reasoning model that exhausted its output budget still reaches `review.md` and `atcr doctor`'s hint instead of looking like a dead call — for diagnosability only, because the findings lane refuses only an **abandoned** salvage, one the provider cut off on length: a draft the model abandoned counted as a real answer is worse than no answer. A salvage on a stop reason is a finished answer that merely arrived on the reasoning channel, so the findings lane parses its findings, and a committed `NO FINDINGS` there is a clean review. Every other lane refuses both kinds: a salvaged reply yields no verdict, ruling, executor patch, or cache entry, because a verdict or a ruling is terminal and a patch is written to tracked source. A **leading** inline `<think>…</think>` run is stripped from `content` before parsing for the same reason (leading-only: a block after answer text is left in place). So standardizing where reasoning lands is what keeps a reasoning model's output in the one channel atcr can act on.
- **One endpoint, one key.** A 12-model roster becomes one `base_url` and one env var.
- **Provider-side rate limiting and model aliases.** Rate limits handled at the proxy can shrink or eliminate the `serial_agents` lane; aliases let the registry survive model deprecations without edits.

## Privacy and redaction (PII / secrets)

Review payloads are source code — and diffs are disproportionately likely to contain the sensitive parts (config, credentials being rotated, customer fixtures). When the roster includes third-party providers, consider:

- **A review payload is no longer only the diff.** Context pre-fetching retrieves short regions of files the diff never touched — any tracked file at the reviewed revision whose extension has a parser and which word-matches a changed symbol — so a file you did not edit can still reach a provider. It is ON by default, bounded by the `max_prefetch_bytes` ceiling, and only an explicit `max_prefetch_bytes: 0` disables it outright; see [registry.md](registry.md) for the default and the knob. The `.atcrignore` / `.gitignore` filter governs retrieved context exactly as it governs the diff, so paths you already exclude are never retrieved — that filter, an all-local roster, or setting the ceiling to `0` are the three controls here. The one filename rule is for files whose only job is to hold credentials: `.env` and `.env.*`, `.envrc`, `.netrc`, `.pgpass`, `.git-credentials`, `.npmrc`, `.pypirc`, `credentials`, SSH private keys (`id_rsa`, `id_ed25519` and similar) and `.pem`/`.key`/`.p12`/`.pfx`/`.jks`/`.keystore` files are never part of a payload, in diff or full-repo mode, even with `--no-ignore`. Beyond that there is deliberately no filename-based deny-list: matching names rather than contents would deny ordinary source (`settings.py`, `config.js`) while still missing a secret in a file named anything else; the `secret_guard` scan below covers contents. **Retrieval reads more than it sends, and the two ceilings differ.** Each changed symbol admits up to 6 candidate sites, which are read from the repository at the reviewed revision and parsed locally, but at most 3 snippets per symbol are ever emitted into the payload (`maxPrefetchSitesPerSymbol` / `maxEmittedSitesPerSymbol` in `internal/payload/prefetch.go`). The wider admission ceiling is there so a symbol whose first matches are rejected downstream does not spend its whole allowance on them — it widens what atcr reads from your working repository, not what leaves the machine. Provider egress stays bounded by the emission cap and by `max_prefetch_bytes`.
- **Proxy-level redaction guardrails.** LiteLLM integrates [Microsoft Presidio](https://github.com/microsoft/presidio) as a guardrail hook, masking PII in requests before they leave your network — transparent to atcr.
- **Do NOT use the default entity set on code.** Presidio's defaults are tuned for prose and will mangle diffs: in testing on a code sample they flagged `port=8080` as `LOCATION` (0.85), `user.email` as `URL`, an IP as both `IP_ADDRESS` and `PHONE_NUMBER`, and double-flagged a credit card as bank/driver-license — while **missing an actual `sk-live-…` API key entirely**. Masking those code tokens degrades review quality for zero security benefit.
- **Recommended default: a high-precision entity set only.** Restrict masking to entities that don't collide with code identifiers. This masks real PII cleanly and leaves code untouched:

  ```yaml
  # litellm config.yaml
  guardrails:
    - guardrail_name: presidio-mask
      litellm_params:
        guardrail: presidio
        mode: pre_call
        default_on: true
        pii_entities_config:
          EMAIL_ADDRESS: MASK
          CREDIT_CARD: MASK
          US_SSN: MASK
          IBAN_CODE: MASK
          US_BANK_NUMBER: MASK
          CRYPTO: MASK
  ```
  ```bash
  # litellm .env  (presidio-analyzer / -anonymizer reachable on the proxy's network)
  PRESIDIO_ANALYZER_API_BASE=http://presidio-analyzer:3000
  PRESIDIO_ANONYMIZER_API_BASE=http://presidio-anonymizer:3000
  ```
  Explicitly **exclude** `PERSON`, `LOCATION`, `URL`, `PHONE_NUMBER`, `IP_ADDRESS`, `DATE_TIME` — all high-noise on source. Roll out with `mode: logging_only` first if you want to observe detections before enforcing.
- **Presidio is a PII masker, not a secret scanner.** It does not reliably catch API keys / tokens / high-entropy secrets. For those, a **pre-commit secret scanner (e.g. [gitleaks](https://github.com/gitleaks/gitleaks)) is the real control** — it stops secrets from ever entering a diff. Use both: gitleaks for secrets, the tuned presidio set for residual PII.
- **The masking tradeoff:** reviewers see placeholders, so a finding *about* a masked value can itself be redacted away. The tuned entity set keeps this to genuinely-sensitive tokens, not code.
- **Roster routing as policy.** Per-agent provider bindings mean sensitive repos can run an all-local roster (ollama/vllm) while open-source repos use frontier APIs — same tool, different registry.
- **The `secret_guard` egress scan (built in, on by default).** Before a review prompt leaves for a provider, atcr scans it for credentials and applies the `secret_guard` policy — `off`, `warn`, `redact` or `block`. `off` skips the scan and sends the prompt unchanged; `warn` logs the hit count and kinds to stderr and sends unchanged; `redact`, the default `redact` that applies when the key is unset at every tier, replaces each hit with a placeholder before sending (the default was `warn` before v1.3.0); `block` aborts the run before anything is dispatched, naming the agent, the secret kinds and the files — never the value. Set the key at the registry tier or per project (`.atcr/config.yaml`); the project overrides the registry, and unset at both falls back to the embedded default. The scan runs `gitleaks stdin` when the binary is on `PATH` and a built-in ruleset otherwise (vendor token shapes, private keys, quoted and unquoted `key = value` assignments of secret-named keys, passwords in URLs and AWS secret access keys; an unquoted password value is skipped when it reads as code — an identifier, a field or env-var reference, a type name — or holds a placeholder word, is letters only and under eight characters, or has no letters and is not eight or more digits); a gitleaks failure under `warn` or `redact` logs a warning and uses the built-in ruleset, while `block` fails closed — a prompt that could not be scanned is not sent. The guard covers the **review prompt and tool-loop results**: the payload sent to a review agent or its fallback (diff, claim ledger, context definitions, prefetched context) plus the sprint-plan scope constraint, followed by the tool results and model turns added during the tool loop. The review prompt is scanned once when it is built; each later request scans the new messages under the same policy, and under `redact` every request is still sent redacted, rewritten from each message's first scan. Persona text is not scanned. Debate seats and the verify skeptic and fix-executor prompts are scanned too. Debate seats resolve `secret_guard` the way a review does (the project overrides the registry); the verify skeptic and fix-executor prompts use the registry's (the embedded default `redact` when the registry sets none), and the project tier is not applied to them. Doctor probes are not scanned: they send only fixed probe text, never repository content. The threat-map mapper prompt (the changed-file list) is scanned under the run's `secret_guard`, project tier included; under `block` a list holding a credential is not sent and the panel reviews every file.
- **Three layers, not one.** Credential and PII protection works in three layers, and `secret_guard` is only the middle one. Layer 1 is a **pre-commit** secret scanner (e.g. [gitleaks](https://github.com/gitleaks/gitleaks)) that stops credentials from entering the diff at commit time. Layer 2 is atcr's **egress guard** — the `secret_guard` scan above — the last checkpoint before a prompt leaves the machine. Layer 3 is **presidio** at the proxy, masking residual PII that is not a credential. Neither outer layer makes the egress guard redundant: history can predate the hook, and presidio does not reliably catch API keys.

## Defensive posture regardless of proxy

The proxy is a recommendation, not a load-bearing assumption. atcr parses provider responses defensively: strict severity-prefix extraction from `message.content` only, malformed-response retries, per-agent fallbacks, and graceful degrade for models that mishandle tools.
