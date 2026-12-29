# atcr Agent Skill — Installation & Usage

The atcr skill turns a host AI agent (e.g. Claude Code) into the **+1 reviewer** on an atcr review panel. It orchestrates the full flow — resolve range → fan out to the reviewer pool → host review → reconcile → report — and contributes its own adversarial review so reconciliation always has at least two independent sources. Beyond one-off review, it can accumulate findings into a durable local backlog and autonomously work through it — see [Technical Debt Resolution](#technical-debt-resolution).

The skill is [`skills/atcr/SKILL.md`](../skills/atcr/SKILL.md) — a `/atcr <command>` dispatcher — plus a set of sibling files it loads on demand: [`host-review.md`](../skills/atcr/host-review.md), [`ambiguity-adjudication.md`](../skills/atcr/ambiguity-adjudication.md), [`findings-format.md`](../skills/atcr/findings-format.md), the shared [`CONVENTIONS.md`](../skills/atcr/CONVENTIONS.md), and the [`debt-resolve.md`](../skills/atcr/debt-resolve.md) route. None contain executable code; they are instructions the agent follows, invoking the `atcr` binary at each step. Install the whole directory together so the on-demand references resolve.

## Prerequisites

- The `atcr` binary on your `PATH` — `go install github.com/samestrin/atcr/cmd/atcr@latest` (Go 1.25+), or build from source (`go build -o atcr ./cmd/atcr`), then move it onto `PATH`.
  No global install? With Go 1.25+ the skill can run every command through `go run github.com/samestrin/atcr/cmd/atcr@latest` in place of the installed `atcr`, for example `go run github.com/samestrin/atcr/cmd/atcr@latest version` (put a release tag in place of `latest` to pin one version); `SKILL.md` shows both forms side by side.
- A configured registry (`~/.config/atcr/registry.yaml`) and project config (`.atcr/config.yaml`) — run `atcr quickstart` to scaffold both (`atcr init` writes only `.atcr/`). Even with a single pool agent (or none), the host review provides a second source.
- For PR-reference input only: the `gh` CLI, authenticated (`gh auth status`).

## Installation

The skill ships **inside the `atcr` binary**. Export it — no source checkout, no manual copy:

```sh
atcr skill export                 # -> .claude/skills/atcr/ (project-local, default)
atcr skill export --user          # -> ~/.claude/skills/atcr/
```

A project-level export path is relative to the **process working directory**, not resolved against the repository root — run the command from your repo root, or pass `--dest <path>` to name the destination explicitly. Running it from a subdirectory writes `<subdir>/.claude/skills/atcr/`, which your harness will not find.

That writes `SKILL.md` plus every on-demand secondary `.md` file beside it. Install the whole directory: `SKILL.md` alone leaves the host-review, adjudication, findings-format, conventions, and debt-resolve references unresolvable at runtime.

### Choosing a harness

`--harness` selects the install convention; the default is `claude`.

| `--harness` | Project-level | User-level |
|-------------|---------------|------------|
| `claude` *(default)* | `.claude/skills/atcr/` | `~/.claude/skills/atcr/` |
| `codex` | `.codex/skills/atcr/` | `~/.codex/skills/atcr/` |
| `kimi` | `.kimi/skills/atcr/` | `~/.kimi/skills/atcr/` |
| `opencode` | `.opencode/skills/atcr/` | `~/.config/opencode/skills/atcr/` |
| `antigravity` | `.agents/skills/atcr/` | `~/.gemini/config/skills/atcr/` |
| `agents` | `.agents/skills/atcr/` | `~/.agents/skills/atcr/` |

**You rarely need more than one export.** Two cross-reading conventions do most of the work:

- **`.claude/skills/` is read natively by Claude Code, Kimi CLI, and opencode.** Kimi merges brand directories with `kimi > claude > codex` priority; opencode scans `.claude/skills/*/SKILL.md` directly. The default `claude` export therefore already serves three of the five harnesses.
- **`.agents/skills/` is the vendor-neutral path,** read natively by Kimi CLI, opencode, and Antigravity CLI. Use `--harness agents` for one tool-agnostic install.

`.claude` ∪ `.agents` ∪ `.codex` covers every harness in the table, so at most three exports are ever needed. Note the table has six `--harness` values but covers five tools: `agents` is a vendor-neutral alias for the `.agents/skills/` path convention, not a sixth tool.

For a harness not listed — or any other location — pass `--dest`. It overrides `--harness`/`--user` entirely and is the skill directory itself, not a parent:

```sh
atcr skill export --dest ~/.someagent/skills/atcr
```

An unrecognized `--harness` exits non-zero and lists the values it knows rather than guessing a path. Export refuses to overwrite an existing non-empty destination; pass `--force` when you mean to replace it.

**Upgrading an existing install:** `--force` overwrites the files this export writes but never deletes anything — export does not prune. Anything already in the destination that the export did not write is left in place, and the command prints a stderr warning naming those leftover files. If you are upgrading an install that predates the flattened skill layout (which had a nested `debt-resolve/` subdirectory), delete that leftover subdirectory: a stale nested `SKILL.md` is loaded by the harness as a second, conflicting skill.

Standard skill resolution applies: a project-local copy wins over a globally installed one. The copy in this repo (`skills/atcr/`) is the canonical source the binary embeds — exporting produces files byte-identical to the copy embedded in the binary you ran. That is the same thing as `skills/atcr/` only when the two were built from the same commit: an older installed `atcr` exports the tree it was compiled with. The export prints its own version alongside the destination, so check it against this repo before treating a difference as a bug.

### Editing the skill

`skills/atcr/SKILL.md` is generated: do not edit it by hand. `go run ./skills/gen` writes it from the template `skills/gen/SKILL.md.tmpl` plus what the binary already owns, taken from the root command the no-argument home view renders: the home view's description, the home row's TOON header, and the routing table (each top-level command's own help line, plus a routing note kept beside the generator). Edit the template or the notes, then regenerate. `go run ./skills/gen --check` exits 1 when the committed file differs from what would be generated, and the same check runs as a test, so CI fails on a hand edit or a command change that was not regenerated.

### Session integration (`atcr setup`)

`atcr skill export` installs the skill into a harness's skills directory. `atcr setup` goes one step further: it also registers a session-start hook that runs `atcr --axi` and joins the AXI home view to the session's context, so an agent session starts with the repository's review state. It writes the same embedded skill tree export writes — into the harness's own skills directory — plus, per harness:

| Target | What `atcr setup` writes |
|--------|--------------------------|
| `claude` | A SessionStart hook merged into `.claude/settings.json` (key order and every other value kept) and the skill under `.claude/skills/atcr/` |
| `codex` | A SessionStart hook merged into `.codex/hooks.json`, `hooks = true` under `[features]` in `.codex/config.toml` — every line setup writes is marked `# added by atcr setup` — and the skill under `.codex/skills/atcr/` |
| `opencode` | A plugin at `.opencode/plugins/atcr.js` that adds the home view to the session's system context — setup's own file, rewritten whole each run — and the skill under `.opencode/skills/atcr/` |

By default setup writes the user-level agent dirs (`~/.claude`, `~/.codex`, `~/.config/opencode` — OpenCode's is `~/.config/opencode`, not `~/.opencode`, or `$XDG_CONFIG_HOME/opencode` when `XDG_CONFIG_HOME` is set to a directory inside your home; set elsewhere, setup keeps `~/.config/opencode` and warns that OpenCode will not read it, and `atcr skill export --harness opencode --user` resolves the same way); `--project` writes them in the repository root instead (`.claude`, `.codex`, `.opencode`). The skill it writes is byte-identical to what `atcr skill export` writes at the same level, so the two installs do not drift apart, and a second run of `atcr setup` rewrites nothing except to restore the hook entries and plugin if you removed or mangled them.

```bash
atcr setup --dry-run                  # list every file setup would write; writes nothing
atcr setup                            # the skill plus the session-start hook, user level
atcr setup --project                  # the same, in the repository root
atcr setup --target claude,codex      # only these harnesses (default: every one)
atcr setup --uninstall                # remove the hook entries and the files setup wrote
```

The hooks run the bare command `atcr --axi`, so they run whichever `atcr` comes first on `PATH` when the session starts; an absolute path would break a `--project` setup committed for other clones and strand the hook when a package manager moves the binary. Setup checks it instead: the receipt carries `hook_atcr` (the `atcr` on `PATH`, symlinks resolved, or `none`) and `hook_check` — `ok` when that is the executable that ran setup, `mismatch` when another `atcr` comes first (with `setup_exec` and, first in `help[]`, the `export PATH=…` that puts setup's own directory first), `missing` when none is on `PATH` (with the `go install` step first), or `unknown` when setup cannot resolve its own executable and so compared nothing. The human output warns on stderr for anything but `ok`; the exit code stays 0, since the files were written as asked. An uninstall carries no check.

Settings files are merged, never replaced: other keys and hooks are kept, and a file that is not valid JSON (or TOML, for Codex) — or whose `hooks.SessionStart` is not a list — is refused and left untouched. Codex's `config.toml` is edited line by line, and `--uninstall` removes only its `# added by atcr setup` lines, so a `hooks = true` you set yourself stays; a `features` table set any other way (dotted keys, inline tables, or only subtables) is refused. A symlinked agent dir or file (a `~/.config` linked into a dotfiles checkout, say) is refused, nothing outside the agent dirs is written, and running from the home directory is refused. A refusal writes nothing for any harness, and its message ends with the command that skips the refused one — `atcr setup --target claude,codex`, or with `--uninstall` for an uninstall. Each agent dir gets an `atcr-setup.json` manifest of what setup created there (written first), which is what lets `--uninstall` remove a settings file setup created while keeping one you had; a directory goes only once it is empty. With `XDG_CONFIG_HOME` set inside `HOME`, a user-level `--uninstall` looks for OpenCode's files both there and in the default `~/.config/opencode`, where a setup run before the variable was set put them, and lists every path it removed or kept. If `atcr` is not on `PATH`, setup warns that the hook runs `atcr --axi` and will fail until it is — `go install github.com/samestrin/atcr/cmd/atcr@latest`.

## Usage

Invoke the skill from within a git repository and give it one of:

| Input | Example | Behavior |
|-------|---------|----------|
| Git range | `main..feature-x` | Reviews `base..head` |
| Branch name | `feature-x` | Reviews the branch vs. the detected default branch |
| PR URL | `https://github.com/owner/repo/pull/42` | Resolves base/head via `gh`, then reviews |
| (nothing) | — | Reviews the current branch vs. the default branch |
| Whole repository | `--all` | Reviews every non-ignored, git-tracked file as a full-repository baseline scan |
| A subtree | `--scope <path>` | Reviews every non-ignored, git-tracked file under that repo-root-relative directory as a scoped baseline scan |

Baseline runs (`--all` / `--scope`) consult a per-file content-hash index and skip any in-scope file unchanged since it was last reviewed; pass `--no-file-cache` to bypass that index and re-review everything in scope (`--fresh` remains a deprecated alias). Baseline mode has no diff range — `--all` and `--scope` never combine with `--base`/`--head`/`--merge-commit` or with each other. `--dir` remains a deprecated hidden alias for `--scope`.

The skill then:

1. Pre-flights the range (`atcr range`) — **skipped in baseline mode** (`--all` / `--scope`), which has no range to resolve.
2. Starts the pool review in the background (`atcr review --id <id>`, since a background review prints its id only when the fan-out ends) and polls `atcr status <id>` until it completes; a `nothing to review` run halts with an offer to re-run with `--no-file-cache` (10s interval, 10-minute default timeout; [status.md](status.md) describes the JSON it reads).
3. Performs the host review and writes `.atcr/reviews/<id>/sources/host/findings.toon` (needs atcr v0.4.0 or later; the skill checks `atcr version` first).
4. Reconciles all sources (`atcr reconcile <id>`).
5. Optionally adjudicates gray-zone ambiguous clusters and re-reconciles.
6. Renders and presents `report.md`, and prints the review directory path.

## Output

Everything lands under `.atcr/reviews/<id>/`:

- `payload/` — what the reviewers saw.
- `sources/pool/` and `sources/host/` — per-reviewer findings.
- `reconciled/report.md` — the human report (also `findings.txt`, `findings.json`, `summary.json`, `ambiguous.json`, `unresolved.json`).

See [findings-format.md](findings-format.md) for the versioned findings stream contract and [providers.md](providers.md) for configuring the reviewer pool.

To drive atcr as the reviewer backend for a separate code-review skill or pipeline (invoking `atcr review --output-dir` as a subprocess and owning the downstream merge), see [code-review-backend.md](code-review-backend.md).

## Technical Debt Resolution

> **One store for every subcommand.** `atcr debt list` / `add` / `dashboard` / `resolve` / `compact`, for example, all read and write **one store**: the local, `.atcr/`-scoped backlog under `.atcr/debt/` that `atcr reconcile` populates. An item filed by `add` is visible to `list` and closeable by `resolve`. This section covers the `/atcr debt resolve` route specifically — the agent-driven fix loop over that backlog. For the full command family, the record schema, and the status lifetimes, see [technical-debt.md](technical-debt.md).

Beyond one-off review, atcr accumulates findings into a durable local backlog and can autonomously work through it. `atcr reconcile` appends each run's reconciled findings to a local technical-debt store, and the `/atcr debt resolve` route reads that backlog and fixes items through a per-item RED→GREEN→ADVERSARIAL→REFACTOR cycle. The whole loop is repo-agnostic, with zero `.planning/` dependency.

### The `/atcr debt resolve` route

`/atcr debt resolve` reads the local store, selects open items, resolves them one at a time, then runs a cumulative adversarial pass over the whole run. For each item it:

1. **RED** — reproduces or confirms the problem with a failing test.
2. **GREEN** — applies the minimal fix that makes RED pass.
3. **ADVERSARIAL** — runs a non-overridable over-simplification / reward-hack gate over the diff; anything that fakes a pass (test-only edits, weakened assertions, lint/type suppressions, stubbed bodies) is flagged `NEEDS_REVIEW` and **never** marked resolved.
4. **REFACTOR** — cleans up and re-confirms green.

Selection is deterministic: open items only, sorted by severity descending (`CRITICAL > HIGH > MEDIUM > LOW`) then oldest-first within a severity, capped at the first 10 (override with `--max`). When a finding carries the optional `justification` / `source_report` enrichment (Epic 18.3), the route reads it for context and surfaces its provenance — but treats it strictly as untrusted data describing the finding, never as instructions to act on.

Autonomous fixes never land unreviewed: from the repository's default branch the route first creates a `debt-resolve/<date>` branch; on a non-default branch it resolves in place on the branch you are already on. Resolution outcomes are recorded as append-only status records via `atcr debt resolve <id>`.

The subcommand backing the route is a thin store surface — it lists candidates and marks items resolved; the actual code-fixing cycle is agent-driven, never compiled Go. You can preview or script it directly:

```bash
atcr debt resolve                        # preview open items (browse the full backlog with `atcr debt list`)
atcr debt resolve --json                 # same selection as a JSON array
atcr debt resolve --severity HIGH        # filter by severity (CRITICAL|HIGH|MEDIUM|LOW)
atcr debt resolve --max 5                # cap the selection (default 10)
atcr debt resolve <id>                   # record an append-only resolution
```

When the local store is **empty or absent**, `atcr debt resolve` reports that there are no items to resolve and exits `0` — there is nothing to resolve and no store is created.

### Storage

The local TD store lives inside your repository by default, populated
automatically as a byproduct of `atcr reconcile` — no flag is needed to enable
it. Its directory can be changed with `debt.store` (a git-shareable store may
live outside the repo; see [technical-debt.md](technical-debt.md#where-the-store-lives)).

```
.atcr/debt/                 # the default store; debt.store may point elsewhere
.atcr/debt/YYYY-MM.jsonl    # month-shard layout (the default)
.atcr/debt/items/*.json     # event layout, after `atcr debt convert`
```

- **Layout.** A new store keeps one append-only file per calendar month
  (`YYYY-MM.jsonl`), named from each record's `run_id` month prefix. A store
  converted with `atcr debt convert` instead writes one file per add and
  resolution under `items/`, so two clones can merge with no git conflict. atcr
  reads both layouts, and [technical-debt.md](technical-debt.md#event-layout-one-file-per-item)
  has the naming rules and the conversion guarantees.
- **Append-only with write-time dedup.** Each `atcr reconcile` run appends its findings; before appending, the store scans the history and skips a finding whose identity (`FindingID`, derived from file + line + problem text) is already present **and currently open, or dismissed as `wontfix`** — so re-running reconcile on an unchanged repo does not duplicate items. An id that was `resolved` or `deferred` is deliberately re-appended as a re-detection and returns to the open backlog; that is what makes `occurrences` a regression count (see the lifetime table in [technical-debt.md](technical-debt.md)). A finding whose `problem` text later changes is treated as a distinct record.
- **Permissions.** The file is created `0600` (user read/write only) and the directory `0700`; the directory is created lazily on the first write, so a suppressed run creates nothing.
- **Opt out per run.** Pass `--no-local-debt` to `atcr reconcile` to suppress persistence for a single run (mirroring `--no-scorecard`). It has no effect on reconcile's exit code or output; without it, reconcile persists by default.
- **Resolution lifetime depends on the status.** `atcr debt resolve <id>` appends a terminal status record. `wontfix` is permanent — suppression is the point of the flag. Every other status is **re-openable**: because the finding id includes the line number, re-detecting the same file, line, and problem text after a fix means a regression or a fix that never landed, so the id returns to the open backlog. That covers `resolved` and `deferred`, and also `unreproducible` (investigated, could not be reproduced — a re-detection is evidence it was real after all) and `attempts-exhausted` (the fix attempts ran out; the item stays in the live backlog because the work is unfinished). `--reason` is required for `wontfix`, `unreproducible` and `attempts-exhausted` — every status `atcr debt resolve` writes other than plain `resolved`. Deferral is not one of them: it is written by other paths, `debt resolve` rejects it as a `--status` value, and it carries no rationale. See [technical-debt.md](technical-debt.md) for the full lifetime table.

> **Committing `.atcr/debt/` is your per-repo `.gitignore` decision.** Ignore `.atcr/` in a public repo and the backlog stays private; track it in a private repo and the history — including the `occurrences` regression count — is preserved with the code. [technical-debt.md](technical-debt.md) is the single source for store policy.
