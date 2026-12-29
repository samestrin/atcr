# atcr Documentation

The canonical index of atcr's documentation. Every reference below is a
standard GitHub Flavored Markdown file in this directory; this index is the
single source of truth the website build consumes, so it links every doc in
`docs/`.

## Overview & configuration

- [Architecture Overview](architecture.md) — how the multi-model reviewer panel
  and the deterministic reconciler pipeline fit together, stage by stage.
- [Security Architecture](security.md) — the pathguard protected-path blocklist,
  `--allow-config-edits`, `internal/gitexec` host-git hardening, and the
  non-blocking executable-bit/build-script review warnings.
- [Configuration Reference](registry.md) — `.atcr/config.yaml`, the registry
  files, resolution tiers, and the persona resolution chain.
- [Providers](providers.md) — configuring OpenAI-compatible model providers.
- [Running ATCR Air-Gapped](air-gapped.md) — every outbound call atcr can make
  and how to disable each, plus a known-offline local-model setup.
- [atcr Agent Skill — Installation & Usage](skill-usage.md) — installing and
  driving atcr as an agent skill.

## Pipeline stages

- [Review Status (`atcr status`)](status.md) — the progress JSON a poller reads
  while a review runs: live persona counts, per-persona chunk progress and last
  activity, the latest finished stage, and the rule for spotting a stalled run.
- [Stable surface](stable-surface.md) — generated inventory of the v1.0 commands, flags,
  personas, config keys and environment variables; a test fails when it is stale
- [Payload Modes](payload-modes.md) — `diff`, `blocks`, and `files`: how much
  code each reviewer sees.
- [Execution reproduction (`--exec`)](execution.md) — sandboxed reproduction of
  findings during a single stage.
- [Auto-fix sandboxed validation (`--auto-fix`)](auto-fix.md) — sandboxed-by-default
  post-apply validation for auto-merged fixes, the `auto_fix:` config block, and
  the `--no-sandbox` opt-out.
- [Adversarial Verification](verification.md) — skeptic agents that try to
  disprove reconciled findings.
- [Diff-Smell](diff-smell.md) — `atcr diff-smell`, the deterministic, model-free
  scanner for over-simplified ("reward-hacked") patches.
- [Cross-Examination (Debate Stage)](cross-examination.md) — proposer /
  challenger / judge resolution of disputed findings.
- [Disagreement Radar](disagreement-radar.md) — the focused view over reviewer
  disagreement.
- [Findings Format — `atcr-findings/v1`](findings-format.md) — the stable,
  machine-parseable on-disk findings contract.
- [Visual Verification](visual-verification.md) — running a Playwright spec
  against the change under review inside the sandbox: the Playwright-project
  prerequisite, the in-sandbox dev server, `--preview-url`, the timeout, and
  the sandbox backends that can host it.

## Personas

- [Authoring a Persona](personas-authoring.md) — writing a reviewer persona.
- [Installing Community Personas](personas-install.md) — installing and managing
  community personas.

## Integration

- [CI Integration](ci-integration.md) — wiring atcr into a CI gate.
- [Clean-install check](clean-install-check.md) — the recorded walkthrough of the README quickstart.
- [Agentic Consumption](agentic-consumption.md) — driving `atcr` from another
  autonomous agent, where AXI output is the default: output-mode overrides,
  the structured error document, exit codes, pagination, and stdout/stderr
  isolation.
- [AXI audit](axi-audit.md) — evidence and justified or unjustified exceptions
  for each of the ten Agent eXperience Interface principles.
- [GitHub Action — PR Review](github-action.md) — posting reconciled findings to
  a pull request.
- [Slack-triggered reviews (`atcr webhook`)](webhook.md) — the loopback-only
  daemon that reviews a GitHub pull request when the Slack app is mentioned:
  credentials as environment-variable names, the workspace/channel/user and
  repository allowlists, and what the thread reply may contain.
- [Hermes Maintenance Agents](hermes-maintenance-agents.md) — configuration
  surface for wiring the external hermes agents to `atcr models check` across the
  mechanical/judgment/drafting roles.
- [Using atcr as a code-review backend (`--output-dir`)](code-review-backend.md)
  — driving atcr as the reviewer backend for a separate pipeline.
- [Migrating private skills to the `/atcr` dispatcher](external-migration.md) —
  the manual operator step to move external `claude-prompts` skills onto the
  dispatcher pattern, and why it is out of this repo's automated scope.
- [Release Process](release-process.md) — the bare `vX.Y.Z` tag convention and
  the tag-triggered goreleaser workflow a maintainer uses to cut a release.
- [Technical-Debt Tooling (`atcr debt`)](technical-debt.md) — the `list` /
  `add` / `dashboard` / `resolve` / `convert` / `compact` family over the one
  `.atcr/debt/` store or a configured one: the month-shard and one-file-per-item
  layouts, sharing a store between clones, the migration, finding ids, the
  record schema, status lifetimes, the `--json` read contract, and the `--check`
  dashboard gate for CI and pre-commit.
- [Symbol-anchored Problem cells (`(symbolName)` prefix)](technical-debt-format.md)
  — the stable AST-symbol anchor prepended to each finding's `problem`, and how a
  `resolve-td` consumer parses it as a drift-proof relocation key.

## Benchmarking & observability

- [Benchmark Suite](benchmark.md) — the standard benchmark tooling behind the
  public leaderboard.
- [Local Model Benchmark](local-models-benchmark.md) — the operator procedure
  and unfilled results sheet for comparing pinned local-model candidates on the
  32 GB GPU and 64 GB unified-memory tiers.
- [Scorecard](scorecard.md) — the per-reviewer scorecard for a reconcile run.
- [Finding History (`atcr history`)](history.md) — the per-repo trend ledger under
  `.atcr/history/`: the record schema, the two read locations, how a `--since`
  window skips shards by filename, and the opt-in `--prune` retention horizon.
- [Metrics](metrics.md) — the metrics atcr records.
- [Telemetry](telemetry.md) — the opt-out usage ping and the `--sync-cloud` push,
  and the privacy model for both.
- [Logging](logging.md) — log levels and output formats, plus the local call log (`calls.jsonl`): its three modes, what each stores, where it lives, and how to delete it.

## Decision records

- [Reporting entry-point shape](decisions/2026-10-22-reporting-entry-point-shape.md)
  — why the reporting commands share one `atcr --help` heading instead of
  moving under a `report` command group (2026-10-22).
