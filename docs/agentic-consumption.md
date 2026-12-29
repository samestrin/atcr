# Agentic Consumption

`atcr` is built for humans *and* for other autonomous agents. On a terminal its
default output — colored, Markdown-formatted, table-padded — is ergonomic for a
person but hostile to an LLM agent: it burns context-window tokens and is brittle
to parse. On the agent path `atcr` therefore defaults to the **AXI (Agent
eXperience Interface)** rendering: it strips that formatting and emits a
token-dense, escape-free [TOON](findings-format.md) payload on stdout, so a
sweeper agent can invoke `atcr` as a subprocess, parse the result cheaply, and
branch on a deterministic exit code. An agent no longer passes `--axi`;
`--human` or `ATCR_FORMAT=text` forces the human output anywhere.

This page covers how to drive `atcr` from another agent or orchestrator: output
mode resolution, invocation, the error document, the exit-code contract,
pagination/truncation, and the stdout/stderr isolation guarantee.

## Output modes

`atcr` resolves one output mode per invocation. The first matching rule wins:

1. **Explicit flag.** `--axi` selects AXI and `--human` selects human output on
   every command; giving both is a usage error (exit 2).
2. **An explicit output choice.** `--json`, another command-specific format
   flag, `review --auto-fix`, and `report --format <fmt>` keep their own format
   and are never overridden by the default.
3. **`ATCR_FORMAT`.** `ATCR_FORMAT=axi` selects AXI and `ATCR_FORMAT=text`
   selects human output on every command. Any other non-empty value warns on
   stderr and is ignored.
4. **Agent marker.** `CLAUDECODE`, `CODEX` or `OPENCODE` set to a non-empty
   value selects AXI, even on a terminal.
5. **stdout.** A stdout that is not an interactive terminal — a pipe, a
   redirect, a captured subprocess — selects AXI. On a terminal the human
   output stays the default.

Only commands with an AXI rendering follow this mode; the others keep their text
or JSON output: the deliberate [Written exceptions](#written-exceptions). Every
command in the
[Invocation](#invocation) table below has an AXI rendering and takes this
default on the agent path. `--axi` remains supported for a script
that wants AXI on a terminal, and `--human` or `ATCR_FORMAT=text` brings the
human output back on any command. `report` also accepts `--format text` as an
alias of `md`, so one report can ask for Markdown even on the agent path.

## Invocation

Every command whose output is a result has an AXI rendering:

| Command | AXI output | stdout payload |
|---------|------------|----------------|
| `atcr` (no subcommand) | default on the agent path; `--axi` forces it | a one-row `home` TOON array (executable path, one-line description, current review state, telemetry state) |
| `atcr review` | default on the agent path; `--axi` forces it | a one-row `review_summary` TOON array (run metadata); a `--all`/`--scope` re-run with nothing changed prints only a `help[]` block ([below](#the-review---axi-run-summary-payload)) |
| `atcr review --resume <id>` | default on the agent path; `--axi` forces it | identical `review_summary` shape to a review |
| `atcr report` | default on stdout; `--format axi` forces it | a `findings[N]` TOON array of the reconciled findings |
| `atcr reconcile` | default on the agent path; `--axi` forces it | a TOON object of the run values (`findings`, `sources`, `reconciled_dir`) |
| `atcr verify` | default on the agent path; `--axi` forces it | a TOON object of the run values (`findings`, `confirmed`, `refuted`, `unverifiable`, `reconciled_dir`) |
| `atcr status` | default on the agent path; `--axi` forces it | a TOON object of the review status (the `ReviewStatus` fields of the JSON document) |
| `atcr trace` | default on the agent path; `--axi` forces it | `{review_id, run_id, calls, prompt_tokens, completion_tokens, cost_usd, total_duration_ms, longest_duration_ms, retried_calls, errored_calls, skipped_lines, agents[agent,calls,prompt_tokens,completion_tokens], stages[agent,stage,calls,total_duration_ms], checks[type,seqs,occurrences,wasted_prompt_tokens]}`: the totals of the review's call log (`--fields` selects or restores columns) |
| `atcr debate` | default on the agent path; `--axi` forces it | a TOON object of the run values and next steps |
| `atcr diff-smell` | default on the agent path; no `--axi` flag | `{ok, verdict, hard, soft, count, items[severity,type,file:line,evidence]}` (`--fields` selects columns); a clean scan has `count: 0`, and the hidden `verify diff` alias behaves the same |
| `atcr debt clean` | default on the agent path; `--axi` forces it | a token-dense TOON `{items, summary}` payload; item rows default to four fields, and `--fields` selects or restores columns ([technical-debt](technical-debt.md#atcr-debt-filter-clean-and-group)) |
| `atcr debt filter` | default on the agent path; `--axi` forces it | a token-dense TOON `{items, summary}` payload; item rows default to four fields, and `--fields` selects or restores columns ([technical-debt](technical-debt.md#atcr-debt-filter-clean-and-group)) |
| `atcr debt group` | default on the agent path; `--axi` forces it | a token-dense TOON `{groups, ungrouped, summary}` payload; item rows default to four fields, and `--fields` selects or restores columns ([technical-debt](technical-debt.md#atcr-debt-filter-clean-and-group)) |
| `atcr debt validate` | default on the agent path; `--axi` forces it | a token-dense TOON `{items, coherence}` payload; item rows default to four fields, and `--fields` selects or restores columns ([technical-debt](technical-debt.md#atcr-debt-filter-clean-and-group)) |
| `atcr audit-report` | default on the agent path; no `--axi` flag | `{ok, pr, count, items[...]}`: one row per review run for the PR |
| `atcr benchmark verify` | default on the agent path; no `--axi` flag | `{ok, suite, suite_version, cases, valid, reproducibility_hash}`; a repo-state-v1 suite reports explicitly that the hash is not defined |
| `atcr benchmark run` | JSON run-result on stdout in every mode | with `--output` or `--out`, a receipt `{ok, output, suite, suite_version, cases, reviewers, case_failures}`; a tripped strict gate keeps it with `ok: false` |
| `atcr benchmark fit` | default on the agent path; no `--axi` flag | `{ok, count, items[persona,model,verdict,reasons]}`: one row per persona/model; `--fields` adds `findings_per_replicate`, `tokens_out_per_replicate` and the call-health counters |
| `atcr benchmark export` | public-submission JSON on stdout in every mode | with `--output`, a receipt `{ok, output, suite, suite_version, submission_schema, reviewers}` |
| `atcr config set` | default on the agent path; no `--axi` flag | `{ok, key, value}`: the value is redacted when it looks like a secret |
| `atcr config reset-install-id` | default on the agent path; no `--axi` flag | `{ok, reset: install_id}` |
| `atcr debt add` | default on the agent path; no `--axi` flag | `{ok, id, severity, store}` plus `superseded` when a later record wins the fold |
| `atcr debt list` | default on the agent path; no `--axi` flag | `{ok, store, count, items[id,severity,file,status]}` |
| `atcr debt resolve` | default on the agent path; no `--axi` flag | `{ok, store, count, items[id,severity,file,line]}` for the worklist; `{ok, id, status, changed}` for a resolution |
| `atcr debt lock`, `atcr debt unlock` | default on the agent path; no `--axi` flag | `{ok, remote, count, items[id,holder]}`: `remote` names the remote that holds the lock; an unlock prints no `remote` |
| `atcr debt locks` | default on the agent path; no `--axi` flag | `{ok, older_than, count, items[id,holder,status,flags]}` (`--fields` selects columns) |
| `atcr debt import` | default on the agent path; no `--axi` flag | `{ok, read, imported, merged, rejected, written, count, items[line,outcome,detail]}`: the rows merged or rejected; `--dry-run` prints `dry_run` and `would_write` instead of `written` |
| `atcr debt sync-outcomes` | default on the agent path; no `--axi` flag | `{ok, appended, already, skipped, count, items[result,detail]}`; `--report` prints `{ok, gate_met, personas_at_floor, personas_needed, min_outcomes, count, items[persona,outcomes,resolved,wontfix]}` (`--fields` selects columns) |
| `atcr debt compact` | default on the agent path; no `--axi` flag | `{ok, store_found, records_before, records_after, dropped, preserved, event_records, malformed}`, plus `dry_run` |
| `atcr debt convert` | default on the agent path; no `--axi` flag | `{ok, store_found, records, shards, kept, folded_items, resumed, opted_in, count, items[file,reason]}`: the files left in place, plus `dry_run` |
| `atcr debt backfill-justifications` | default on the agent path; no `--axi` flag | every counter of the human line (`scanned`, `rewritten`, `rewritten_lines`, `unchanged`, `unresolved` and its split, `ambiguous`, the skips), then `count, items[locator,id]` for the lines written; `--dry-run` adds `before` and `after` |
| `atcr debt recluster` | default on the agent path; no `--axi` flag | `{ok, kind, id}`, plus `with` when given |
| `atcr debt report`, `atcr debt dashboard` | the Markdown (or the dashboard's `--json`) on stdout in every mode | with `--output`, a receipt `{ok, output, bytes}` (the report adds `records`); a passing `--check` adds `up_to_date: true` |
| `atcr doctor` | default on the agent path; no `--axi` flag | `{ok, count, items[name,status,latency_ms]}`; a failing endpoint is `ok: false` and its `help[]` points at `atcr doctor --human`; a configured model id missing from Synthetic's `/models` adds one `help[]` line with the fix (the `model_warnings` list stays behind `--json`) |
| `atcr github` | default on the agent path; no `--axi` flag | a check-run receipt `{ok, conclusion, findings, repo, sha, check_name, check_run_id}` with no URL, token or API base |
| `atcr history` | default on the agent path; no `--axi` flag | `{ok, window, total, count, items[package,critical,high,total]}` (`--fields` selects columns), or `count: 0` with a `help[]` line |
| `atcr ignore` | default on the agent path; no `--axi` flag | `{ok, id, rule_file, action}`; `action` names an added rule or an existing one |
| `atcr init` | default on the agent path; no `--axi` flag | `{ok, already_initialized, count, items[path,action]}`: the files written or skipped |
| `atcr leaderboard` | default on the agent path; no `--axi` flag | `{ok, window, count, items[reviewer,model,findings_raised,corroboration_rate]}` (`--fields` selects columns), or `count: 0` with a `help[]` line |
| `atcr leaderboard export` | public-submission JSON on stdout in every mode | with `--output`, a receipt `{ok, output, submission_schema, reviewers}` |
| `atcr models` | default on the agent path; no `--axi` flag | `{ok, count, items[name,model]}` for the bare listing |
| `atcr models check` | default on the agent path; no `--axi` flag | `{ok, checked, count, items[persona,condition,current_slug,suggested_slug]}` (`--fields` selects columns); drift found is `ok: false` |
| `atcr models refresh` | default on the agent path; no `--axi` flag | `{ok, wrote, output}`: the snapshot file refreshed |
| `atcr personas list` | default on the agent path; no `--axi` flag | `{ok, installed, count, items[name,role,version,source]}`; no community installs gives `installed: 0`, and no rows gives `count: 0`. `--scores`, `--pairs`, `--detail` and explicit `--json` keep their established forms |
| `atcr personas search` | default on the agent path; no `--axi` flag | the supplied keyword/model filters plus `{ok, count, items[name,version,model,description]}` (`--fields` selects columns); no hits gives `count: 0` |
| `atcr personas install` | default on the agent path; no `--axi` flag | `{ok, name, status}` for one persona; a bundle prints `{ok, bundle, count, items[name,status]}`, keeping failed rows with `ok: false` |
| `atcr personas remove` | default on the agent path; no `--axi` flag | `{ok, name, status}` |
| `atcr personas test` | default on the agent path; no `--axi` flag | `{ok, name, result, passed, total}`; `result` is `pass`, `fail`, `no_fixture` or `no_cases` |
| `atcr personas submit` | default on the agent path; no `--axi` flag | `{ok, name, pr_url}` |
| `atcr personas upgrade` | default on the agent path; no `--axi` flag | `{ok, dry_run, count, items[name,status,from,to]}` (`--fields` selects columns); no installed personas gives `count: 0` |
| `atcr quality-report` | default only when `--format` was not set; an explicit `--format md`, `--format json` or `--json` wins | `{ok, count, items[persona,model,dismissed_count,dismissal_rate]}` (`--fields` selects columns), or `count: 0` with a `help[]` line |
| `atcr quickstart` | default on the agent path; never prompts, even with a terminal on stdin | `{ok, already_initialized, count, items[path,action]}` with the `export` hint in `help[]` |
| `atcr scorecard` | default on the agent path; no `--axi` flag | `{ok, run_id, count, items[reviewer,model,findings_raised,corroboration_rate]}` for one run's reviewer rows (`--fields` selects columns) |
| `atcr setup` | default on the agent path; no `--axi` flag | `{ok, scope, root, targets, dry_run, uninstall, changed, hook_atcr, hook_check, count, items[path,action]}`: the files setup wrote, removed or left unchanged; `hook_check` is `ok`, `mismatch` (plus `setup_exec`, and a `help[]` step that puts it first on `PATH`), `missing`, or `unknown` when setup cannot resolve its own executable, for the `atcr` the hooks' bare `atcr --axi` runs, and an `--uninstall` carries neither hook field |
| `atcr skill` | default on the agent path; no `--axi` flag | `{ok, count, items[path,action]}` for the harness destinations |
| `atcr skill export` | default on the agent path; no `--axi` flag | `{ok, dest, version, count, items[path,action]}` |
| `atcr trust` | default on the agent path; no `--axi` flag | `{ok, count, items[name,status]}` for the listing, `{ok, count, items[name,action]}` for an authorization |

### Reading results and receipts

Capture stdout and stderr separately: stdout is one result document, while
stderr carries diagnostics. Read fields by name rather than splitting rows on
commas; use a standard TOON decoder.

- `ok`, when present, reports the command outcome. `count` is the number of
  result rows, carried in `items[]` or a named array. Empty lists have an
  explicit zero count and next-step guidance rather than blank output.
- `help[]` names the usual next commands. Replace placeholders such as `<id>`
  with the actual review, persona or file value.
- A mutation receipt names what changed. An `--output` receipt means the
  document itself is in the file named by `output`; `bytes` is its size. Read
  that file instead of expecting the JSON or Markdown document on stdout too.
- A completed command whose gate fails keeps its result with `ok: false` and a
  nonzero exit code. A failure before a result exists uses the
  [error document](#errors-one-error-true-document-on-stdout) instead. Always
  branch on the process exit code as well as reading the payload.

The explicit AXI forms are intentional: `review`/`resume` take the boolean
`--axi` flag, while `report` forces AXI through its existing `--format` enum
(`--format axi`). In ordinary agent use neither is needed: a captured or piped
stdout already selects AXI. `atcr report` is the payload an agent reads to
consume the findings themselves — a review deliberately emits only a compact
run summary, not the findings. The `--axi`-spelled commands keep their flag;
every other command in the table takes the agent-path default with no flag of
its own. For any of them, `--human` or `ATCR_FORMAT=text` restores the original
human output without changing the exit-code contract.

### Written exceptions

These commands have no TOON rendering and none is planned. Each exception has a
reason, and the full command list that does default to TOON is the table above.

- `atcr completion` — cobra's shell-script generator; the script is the output.
- `atcr help` and `--help` — cobra help text; the AXI answer to "what can I do"
  is the no-argument home view and each command's `help[]`.
- `atcr quickstart` interactive path — the wizard prompts on a terminal. A piped
  call or `ATCR_FORMAT=axi` gets the TOON receipt above and never prompts.
- `atcr debt add` interactive path — the wizard prompts on a terminal for
  missing values. Off a terminal it never prompts: a missing value is a usage
  error, and a complete piped call gets the TOON receipt above.
- `atcr serve` — MCP JSON-RPC over stdio; the protocol is the output.
- `atcr webhook` — a long-running daemon; its stdout is log lines, not a result.
- `atcr range` — always prints the resolution JSON the `skills/atcr` pre-flight
  reads; it has no human form to migrate.
- `atcr version` — prints the version after the words `atcr version`, the same in both modes; `--version`, `-v` and `-V` print the bare version.
- `atcr dedupe` — its `{merged, summary}` JSON is the protocol (`--json`
  defaults to true), so it gets no TOON mode.
- Document-producing output — `atcr report --format md|sarif|checklist`: the
  document is the product and has its own schema (SARIF, Markdown); a TOON
  wrapper would break its consumers. (`atcr benchmark run`, `atcr benchmark
  export` and `atcr leaderboard export` left this list in epic 165.2.1 T2, and
  `atcr debt report` and `atcr debt dashboard` in T4: their document stays
  byte-identical on stdout, and `--output` prints a TOON receipt.)
- Group commands with no output of their own — `atcr benchmark`, `atcr config`,
  `atcr debt` and `atcr personas` print cobra help when run bare.

### Standard TOON and the legacy pipe fallback

Every AXI payload is canonical, specification-compliant TOON, encoded by [`go-axi` v0.4.0](https://github.com/samestrin/go-axi) (the version pinned in atcr's `go.mod`): comma-delimited tabular arrays, strict TOON quoting, and only the five valid escapes (`\\ \" \n \r \t`). Any off-the-shelf TOON decoder reads it with no custom delimiter option. Code in `problem`, `fix`, or `evidence` that carries `|`, `||`, quotes, or newlines survives verbatim, for fields of at most 500 runes (longer free-text fields are capped).

Before this, atcr emitted a custom pipe-delimited variant (`findings[N|]{a|b}:`). That encoding is deprecated but still available for consumers that have not migrated yet:

| Surface | Legacy pipe opt-in |
|---------|--------------------|
| `atcr report` | `--format pipe` |
| `atcr review --axi`, `atcr review --resume <id> --axi` | `--legacy-pipe` |
| `atcr --axi` | `--legacy-pipe` |
| every AXI surface above, including `report --format axi`, except `reconcile --axi`, `verify --axi`, `status --axi`, `debate --axi` and the `debt` AXI surfaces | `ATCR_LEGACY_PIPE=1` |

`atcr reconcile --axi`, `atcr verify --axi`, `atcr status --axi`, `atcr trace --axi`, `atcr debate --axi`, `atcr debt clean --axi`, `atcr debt filter --axi`, `atcr debt group --axi` and `atcr debt validate --axi` have no legacy pipe encoding: they reject `--legacy-pipe` as a usage error (exit 2) and ignore `ATCR_LEGACY_PIPE`. `ATCR_LEGACY_PIPE=1` is a global switch over the AXI surface only; non-AXI formats ignore it. Every legacy route writes one warning to stderr (never stdout), and the exit code does not change. It is a log record, so it honors `--log-format` and `ATCR_LOG_LEVEL`, and it names the switch that turned the legacy path on (`--legacy-pipe`, `ATCR_LEGACY_PIPE` or `--format pipe`). In the default text format it reads:

```
time=... level=WARN msg="warning: pipe-delimited AXI output is deprecated and will be removed in a future release; migrate to standard TOON. (enabled by ATCR_LEGACY_PIPE)"
```

The legacy path keeps its old bytes exactly, including its old pagination contract (header `N` is the true total, no `total:` line). It will be removed in a future release.

```bash
# Kick off a review and capture the run summary (metadata) as a clean payload.
# A captured stdout is the agent path, so no --axi is needed.
atcr review > run.toon 2> review.log

# A review reconciles in-process only when a gate threshold is set (--fail-on,
# or fail_on in .atcr/config.yaml, which init and quickstart set to HIGH) or
# with --verify, --debate or --auto-fix; otherwise reconcile the latest review
# before reading its findings. Check review's exit code first: after a review
# whose agents all failed (exit 1) there are no findings to read.
atcr reconcile > /dev/null 2> reconcile.log

# Read the reconciled findings themselves as a token-dense payload.
atcr report > findings.toon 2> report.log
```

### `atcr diff-smell --json` — payload-only without AXI

One further agent-facing surface is not an AXI mode but obeys the same stdout
discipline: `atcr diff-smell --json` emits a JSON scan result as the **sole**
content of stdout, with every note and diagnostic on stderr.

It is worth an orchestrator's attention for a reason the AXI surfaces are not:
it is **deterministic and model-free** — no agent, no provider, no API key, no
network — so an agent can run it inside a credential-free sandbox, on every
commit, at zero token cost, and get a byte-identical answer for a byte-identical
diff.

```bash
# Gate a patch on reward-hack fingerprints; payload on stdout, notes on stderr.
atcr diff-smell --staged --json > smell.json 2> smell.log
```

Two inputs that might look like errors are deliberately not: an empty diff and
content that is not a unified diff both report `clean` and exit `0`, with the
explanation on stderr — so `smell.json` above is always a parseable document.
Gating is opt-in via `--fail-on`; see [diff-smell.md](diff-smell.md) for the JSON
shape and its stability contract.

Without `--json`, a piped call takes the agent-path default and prints one TOON
document: `verdict` (`clean`, `soft_only` or `hard`), the `hard` and `soft`
counts, and one row per smell (`severity`, `type`, `file`, `line`, `evidence`),
with `help[]`. A clean scan is `count: 0`. The exit codes are the same in every
mode: `0` unless `--fail-on` trips, and a tripped gate is `ok: false`, exit `1`.
The hidden `atcr verify diff` alias behaves the same.

`atcr github` on the agent path (a CI step's stdout is a pipe) prints a TOON
receipt of the check run it posted: `conclusion`, `findings`, `repo`, `sha`,
`check_name` and the GitHub-assigned `check_run_id`, with no URL, token or API
base. A tripped `--fail-on` gate is `ok: false`, exit `1`; `--inline-comments`
progress lines go to stderr.

### The bare `atcr --axi` home payload

A bare `atcr` (no subcommand) renders a live "home view" instead of static help
(axi.md Principle 8, "Content First"): an orchestrator can sanity-check state in
one cheap call before deciding what to do next. On the agent path that view is a
single-row TOON array — the executable path (home-relativized with `~`), atcr's
one-line description, the current review's id and status, and the usage ping's
resolved state:

```
home[1]{exec_path,description,review_id,review_status,telemetry}:
  ~/go/bin/atcr,"Agent Team Code Review — a review panel, not a reviewer",2026-07-18_main,completed,on
help[2]: atcr review,atcr report <id>
```

The `telemetry` column reports the anonymous usage ping's state, `on` or `off`.
The ping is on by default; opt out with `ATCR_TELEMETRY=0` or config
`telemetry: false` (`atcr config set telemetry false`) — see
[telemetry.md](telemetry.md). The column reads the same consent gate the send
path uses, so an agent can check the state without reading the docs.

The trailing `help[]` line lists the commands that usually come next (axi.md
Principle 9, "Contextual Disclosure"). `<id>` is a placeholder for the review id,
never a guessed value. `atcr report <id>` is offered only when the latest review
has reconciled data; on a first run, an `unavailable` pointer or an unreconciled
review, where `report` would exit 2, the line is `help[1]: atcr review`. The
deprecated `--legacy-pipe` home payload keeps its four frozen columns (no
`telemetry`) and has no `help[]` line.

When no review has run yet, `review_id` is a quoted empty string (`""`) and
`review_status` is `none` — the home view is never an error and never empty, even
on a first run with no `.atcr/latest` pointer. When `.atcr/latest` exists but the
review it names cannot be read (a dangling or corrupt pointer, or a pruned or
corrupt review), `review_status` is `unavailable` and `review_id` is the named
review's id when known, else `""`.

### The `review --axi` run-summary payload

`atcr review` (and `atcr review --resume <id>`) on the agent path gates every
human-oriented stdout line and emits a single-row TOON array describing the run
(the one exception, a baseline re-run with nothing to review, is below):

```
review_summary[1]{id,dir,agents_succeeded,findings_total}:
  2026-07-18_main,.atcr/reviews/2026-07-18_main,3,2
```

The row carries four fields by default: the run id, the review directory and two bare-integer counts. `--fields` names the columns you want, in your order (`--fields findings_total,findings_high`); `--fields all` restores the full row, whose header declares, in order, `id`, `dir`, `agents_succeeded`, `agents_total`, `agents_failed`, `agents_timed_out`, `api_calls`, `findings_total`, `findings_critical`, `findings_high`, `findings_medium` and `findings_low`. An unknown name is a usage error (exit 2) whose message lists the valid fields; `--fields` is refused outside standard AXI output (human mode, `--legacy-pipe`). With `--fields all`, a multi-bin baseline run (`--all` or `--scope`) appends four more integer columns after `findings_low`: `bins_reviewed`, `bins_planned`, `files_covered` and `files_in_scope` (see [Baseline review](../README.md#baseline-review---all----scope)); a diff or bulk review never declares them (naming one on such a run emits `null`). `findings_total` is the raw pre-reconcile fan-out count, and the four `findings_<severity>` columns break it down by severity. To act on the reconciled
findings, read `atcr report` against the same review directory —
`findings_total` is a fan-out metric, not the deduplicated reconciled count. One
exception: a `review --resume <id>` run that finds nothing pending (the
review is already fully complete) runs no fan-out, so its payload reports the
just-reconciled total instead of a fan-out count.

A run that produced a review ends with a `help[]` block naming the usual next
commands, with the review id left as the literal placeholder `<id>`, whether
it exits 0 or not. A review that
reconciled in-process (a gate threshold from `--fail-on` or config `fail_on`, or
`--verify`, `--debate` or `--auto-fix`), and a completed `review --resume`, which
always reconciles, suggest reading its findings:

```
help[2]: atcr report <id>,atcr verify <id>
```

A review that did not reconcile suggests reconciling it first, since `report`
and `verify` exit 2 until reconciled data exists:

```
help[1]: atcr reconcile <id>
```

A review whose agents all failed (exit 1) suggests inspecting and resuming it.
A review of an explicit range carries that range, because a resume aborts with
exit 2 unless it resolves the range the review recorded, and a bare
`--resume` resolves the auto-detected one (`--merge-commit=<sha>` for a
`--merge-commit` review; an auto-detected range or a `--all`/`--scope` scan
carries nothing):

```
help[2]: atcr status <id>,atcr review --resume <id> --base=<base sha> --head=<head sha>
```

A review that tripped its `--fail-on` gate (exit 1) reconciled first, so it
suggests `report` and `verify` like any reconciled review.

In human mode (a terminal, or `--human`/`ATCR_FORMAT=text`) the same suggestions go to stderr as `Next:` lines (for example
`Next: atcr report <id>` and `Next: atcr verify <id>`), so the human stdout is
unchanged. A run that failed before its fan-out started (a usage error, or a
missing API key, which leaves a failed review with `start_error` that
`atcr status` reports), `--dry-run`, and the deprecated `--legacy-pipe` payload
get no `Next:` or `help[]` suggestions. A signal-interrupted review's stderr notice
names `atcr status <id>` and `atcr review --resume <id>` (with the recorded
range) from the same registry.

A `review --all` or `review --scope <dir>` re-run that finds every in-scope file
unchanged since the last completed review creates no review. It exits 0, writes
its `nothing to review` notice to stderr, and emits no `review_summary` row:
stdout is only a `help[]` block naming the same scan with `--no-file-cache`, never
a report or verify of a review that does not exist:

```
help[1]: atcr review --all --no-file-cache
```

`.atcr/latest` still points at the earlier review. In human mode the notice is
on stdout and the suggestion is a `Next:` line on stderr; under `--legacy-pipe`
stdout is empty.

### The `report --format axi` findings payload

On the agent path `atcr report` emits the reconciled findings as a standard TOON tabular array. Each row carries four fields by default: the finding's `id` (the value `atcr debt resolve <id>` takes), `severity`, `file:line` and `problem`. The rows are followed by `total` and `truncated` metadata lines (see [Pagination and truncation](#pagination-and-truncation)) and a `help` line naming the usual next commands (see [Next-step suggestions](#next-step-suggestions)):

```
findings[2]{id,severity,"file:line",problem}:
  cf9a121839d95a37,CRITICAL,"auth.go:42",token never expires
  dcf65c25aac8f0d4,LOW,"util.go:7",unused var
total: 2
truncated: false
help[2]: atcr debt list,atcr verify <id>
```

`--fields` names the columns you want, in your order (`--fields id,fix,reviewers`); a named optional column is declared even when no finding carries it. `--fields all` restores every column: the nine-column [`atcr-findings/v1`](findings-format.md) field set plus `id`, then the optional columns, declared only when at least one finding carries the signal, in this order: `disagreement`, `verification.verdict`, `verification.skeptic`, `verification.notes`, `verification.challenge_survived`, `evidence_exec.command`, `evidence_exec.exit_code`, `evidence_exec.output_excerpt`, `fix_warning` and `fix_review`. An unknown name is a usage error (exit 2) whose message lists the valid fields, and `--fields` is refused with any format but standard `axi`. `--format json` always carries every field.

Free-text fields are quoted only when TOON requires it (empty string, embedded delimiter or special character, number- or reserved-token-looking value); integer columns are emitted as bare TOON integers. The stdout bytes are guaranteed free
of ANSI/OSC escape sequences and Markdown syntax — it is TOON only.

### Next-step suggestions

After a run, some commands name the commands that usually come next,
so an agent without the installed Skill does not spend a turn working out the
command graph. A runtime value the CLI cannot know for certain stays a literal
`<id>` placeholder; substitute the review id or path yourself.

- `atcr report --format axi` ends its payload with a TOON `help` array:
  `help[2]: atcr debt list,atcr verify <id>`. It is written wherever the payload
  goes, `--output` included. `--format md`, `json`, `checklist`, `sarif` and
  `pipe` (and `--format axi` under `ATCR_LEGACY_PIPE`) carry no `help` line.
- `atcr reconcile --axi` replaces its `reconciled N finding(s)` line with one
  TOON object of the same values, followed by the same `help` array:

  ```
  findings: 1
  sources: 1
  reconciled_dir: .atcr/reviews/<id>/reconciled
  help[2]: atcr debt list,atcr verify <id>
  ```

  No `Next:` line is written, on stderr or as a `--log-format json` record.
- `atcr verify --axi` replaces its `verified N finding(s)` line with one TOON
  object of the same values, followed by a `help` array:

  ```
  findings: 4
  confirmed: 2
  refuted: 1
  unverifiable: 1
  reconciled_dir: .atcr/reviews/<id>/reconciled
  help[1]: atcr report <id>
  ```

  No `Next:` line is written, on stderr or as a `--log-format json` record. A
  run whose skeptics' tool harness could not be built writes no TOON result
  payload; it writes the error document instead — `error: true`, `message:
  "verification did not run: ..."`, `code: 1` and `help[1]: atcr verify --help`
  — exactly as any other AXI failure at exit 1. In human mode the same failure
  keeps its prose line and the `atcr: <message>` line on stderr.
- In human mode, `atcr verify` prints `Next: atcr report <id>` on **stderr**
  after its result line, and leaves stdout unchanged. It stays a raw stderr
  line under `--log-format json` too, exactly as in the original human output.
- `atcr status --axi` replaces its indented JSON document with one TOON object
  of the same fields (see [status.md](status.md#axi-mode)), followed by a
  `help` array that follows the review's state: `help[1]: atcr reconcile <id>`
  for a finished review with no reconciled data yet, `atcr report <id>` once it
  is reconciled, and `atcr review --resume <id>` while agents are pending or the
  review failed (with `--base=<sha> --head=<sha>` or `--merge-commit=<sha>`
  appended for a review of an explicit range). No `Next:` line is written, on stderr or as a
  `--log-format json` record. In human mode, stdout stays the JSON document
  byte-identical and the same steps are `Next:` lines on stderr.
- In human mode, `atcr reconcile` prints the same suggestions as human
  lines on **stderr**, after its other diagnostics, and leaves stdout unchanged:

  ```
  Next: atcr debt list
  Next: atcr verify <id>
  ```

  It prints them whenever the reconcile itself ran, including a run whose
  `--fail-on` gate exits 1. When `--repo-root` (or the deprecated `--repo`) was
  set, the `verify` line carries it forward, shell-quoted when needed:
  `Next: atcr verify <id> --repo-root='/path/with space'`, and the `debt list`
  line names the store that root's findings were written to, with a relative
  root made absolute:
  `Next: atcr debt list --store='/path/with space/.atcr/debt'`. No other flag
  is carried.

## Exit codes

AXI mode changes only the *shape* of stdout, never the exit code. `atcr review`,
`atcr review --resume <id>`, and `atcr report` return the same **0/1/2/3** codes on
the agent path as their human-mode counterparts for the same inputs.
The authoritative table is in [CI Integration → Exit semantics](ci-integration.md#exit-semantics);
it is not duplicated here. In short:

- **0** — run completed, no findings at/above the `--fail-on` threshold.
- **1** — failure, including a gate failure (findings at/above threshold survived reconciliation) and an internal fault such as a render or harness error.
- **2** — usage or configuration error (bad flags, empty range, invalid config).
- **3** — authentication failure (`--sync-cloud` with a missing/invalid key). A
  `--sync-cloud` run that omits the required `--cloud-endpoint` exits **2**
  instead: the destination is validated before the credential, and this build
  compiles in no default destination.

New AXI-introduced error paths classify into that existing contract rather than
adding a code:

- An unsupported `--axi` flag combination — `atcr review --axi --auto-fix`
  (`--auto-fix` drives an interactive write-back flow, not a consumable payload)
  — is a **usage error (2)**. The `--auto-fix` flow's own sandboxed-by-default
  validation and the `--no-sandbox` opt-out are documented in
  [Auto-fix sandboxed validation](auto-fix.md).
- An internal AXI rendering fault is a **generic failure (1)**.
- A malformed `ATCR_AXI_MAX_LINES` is **not an error at all** — it fails open to
  the default cap (see below).

The epic's original proposal to repurpose exit `2` as "internal/syntax error"
was considered and **rejected**: `2` is already reserved for usage/configuration
errors that CI scripts depend on. AXI introduces no new exit code and repurposes
none.

## Default fields, `--fields` and `--full`

Every AXI list defaults to three or four fields per row so a long list stays
cheap. Ask for more only when the next decision needs it:

| View | Default row fields |
|------|--------------------|
| `atcr report` findings | `id`, `severity`, `file:line`, `problem` |
| `atcr review` (and `--resume`) summary | `id`, `dir`, `agents_succeeded`, `findings_total` |
| `atcr debt filter`, `clean` and `group` items, and `group`'s `ungrouped` | `id`, `severity`, `file:line`, `problem` |
| `atcr debt group` group rows | `theme`, `path_pattern`, `count`, `total_minutes` |
| `atcr debt clean` `by_severity` rows | `severity`, `open`, `deferred`, `unreproducible` |
| `atcr debt validate` items | `id`, `file:line`, `status`, `reason` |
| `atcr trace` agents | `agent`, `calls`, `prompt_tokens`, `completion_tokens` |
| `atcr trace` `stages` rows | `agent`, `stage`, `calls`, `total_duration_ms` |
| `atcr trace` `checks` rows | `type`, `seqs`, `occurrences`, `wasted_prompt_tokens` |
| `atcr benchmark fit` | `persona`, `model`, `verdict`, `reasons` |
| `atcr quality-report` | `persona`, `model`, `dismissed_count`, `dismissal_rate` |
| `atcr history` | `package`, `critical`, `high`, `total` |
| `atcr leaderboard` | `reviewer`, `model`, `findings_raised`, `corroboration_rate` |
| `atcr scorecard` | `reviewer`, `model`, `findings_raised`, `corroboration_rate` |
| `atcr debt sync-outcomes --report` | `persona`, `outcomes`, `resolved`, `wontfix` |
| `atcr debt locks` | `id`, `holder`, `status`, `flags` |
| `atcr models check` | `persona`, `condition`, `current_slug`, `suggested_slug` |
| `atcr personas search` | `name`, `version`, `model`, `description` |
| `atcr personas upgrade` | `name`, `status`, `from`, `to` |
| `atcr diff-smell` | `severity`, `type`, `file:line`, `evidence` |

- **`--fields a,b,c`** prints exactly those fields, in your order; `--fields all`
  restores every column the view had before the four-field default. An unknown
  name is a usage error (exit 2) whose message lists the valid fields. The flag
  changes AXI output only: the JSON document (`--format json`, `--json`) always
  carries every field, and `--fields` is refused with human, JSON or legacy pipe
  output rather than silently ignored. The per-view details are in
  [the review summary](#the-review---axi-run-summary-payload), [the report
  payload](#the-report---format-axi-findings-payload) and
  [technical-debt](technical-debt.md#atcr-debt-filter-clean-and-group).
- **`--full`** stops the 500-character cut on free-text cells: a cut cell
  otherwise ends with `(truncated: true, full size: N runes; --full prints it
  whole)`, so you know how much is missing before you ask for it. It applies to
  findings cells on `atcr report` and to `problem` and `fix` on `atcr debt filter`,
  `clean` and `group`, and it is refused outside AXI output. `--full` lifts the
  cell cut only; the findings row cap below still applies.
- Only a cut cell carries the marker, and only a row-capped report leads its
  `help[]` with the higher-cap command, so an uncut payload carries neither
  hint.

`--fields all` on `atcr diff-smell` restores `file` and `line` as two columns,
and on `atcr debt sync-outcomes` the flag applies only with `--report`. The
other AXI lists carry four fields or fewer, documented per command in
[Invocation](#invocation). `atcr status` is one object, not a list: its `agents`
rows carry four fields and gain `last_activity_at` once a persona has written,
because a poller reads that field to tell a stalled review from a slow one
([status.md](status.md)).

## Pagination and truncation

A large PR can produce a findings list big enough to blow an agent's context
window. On the agent path `atcr report` therefore caps its payload deterministically:

- **Default cap: 500 lines of array** — the array header plus up to 499 finding rows (header inclusive). The closing `total:`, `truncated:` and `help[...]:` lines are not counted, so a capped payload is at most 503 physical lines.
- **Override:** set `ATCR_AXI_MAX_LINES` to a positive integer to raise or lower
  the cap. A blank, non-numeric, zero, or negative value is ignored — the cap
  fails open to 500 and a single warning is written to **stderr** (never stdout,
  never a nonzero exit).
- **Signal:** every AXI findings payload carries a `total: <int>` line and a `truncated: <bool>` line after the array, cut or uncut. When findings exceed the cap, rows past the cap are dropped before encoding and `truncated: true` is emitted.
- **Retrieval hint:** a capped payload's `help[]` block leads with the command that returns every row, for example `ATCR_AXI_MAX_LINES=1201 atcr report <id> --format axi` for 1200 findings.
- **Cell cuts:** a findings cell over 500 characters keeps its first 497, an ellipsis and then `(truncated: true, full size: N runes; --full prints it whole)`. `atcr report --format axi --full` prints every cell whole; the row cap still applies. `--full` is a usage error on any other format.

The array header's declared count `N` (`findings[N]{...}`) always equals the rows actually present, so a truncated payload still decodes with any stock TOON decoder. The **true, pre-truncation total** is on the `total` line. When `truncated` is `true`, treat the payload as partial: re-invoke with a higher `ATCR_AXI_MAX_LINES` to retrieve the full set, or record the result as incomplete — do not assume you have every finding. (The deprecated legacy pipe path keeps its old contract: header `N` is the true total and there is no `total` line.)

```bash
# Raise the cap for a large review before consuming the full findings set.
ATCR_AXI_MAX_LINES=5000 atcr report --format axi > findings.toon
```

## stdout is payload, stderr is diagnostics

The entire value of AXI mode for an orchestrator is that a redirect produces a
byte-clean file. In AXI mode (the default on the agent path):

- **stdout carries only the payload** — the `review_summary`/`findings` TOON and
  its `total`, `truncated` and `help` lines (only the `help` line for a
  nothing-to-review baseline re-run), with zero ANSI/OSC escapes and zero Markdown.
  `atcr review > run.toon` and `atcr report > findings.toon` yield parseable
  files with nothing else mixed in. On failure stdout carries the single
  structured error document instead (see
  [Errors](#errors-one-error-true-document-on-stdout)), never both.
- **stderr carries only diagnostics** — progress, warnings, and all structured
  logs, governed by [`ATCR_LOG_LEVEL` and `--log-format`](logging.md) and passed
  through the same redaction sink. On a failed AXI run the error *message* is on
  stdout, not stderr — the `atcr: <message>` line is replaced by the document —
  so an agent branches on the exit code and reads the document rather than
  scraping a diagnostic line. stderr is not necessarily empty: diagnostics the
  command emitted before it failed (progress, warnings, structured logs) stay
  there, which is why the two streams are captured separately.

Capture the two streams separately so diagnostics never contaminate the payload:

```bash
atcr report > findings.toon 2> report.log
```

## Errors: one `error: true` document on stdout

In AXI mode a failed invocation writes exactly one `error: true` TOON document to
stdout, and the error is not written to stderr: the `atcr: <message>` line is
replaced by the document, so a redirect of stdout still yields one parseable
document. stderr may still carry diagnostics and logs emitted before the
failure; stdout is never both the payload and the document. This is the
document `atcr status` writes for the unknown
flag `--bogus`:

```text
error: true
message: "unknown flag: --bogus"
code: 2
help[5]: "--axi","-h/--help","--human","--log-format","--telemetry-endpoint"
```

- `error` is always `true`.
- `message` is the same text human mode prints, passed through the redactor, so
  a secret-shaped token in an error is scrubbed.
- `code` is the numeric exit code: **2** for a usage or configuration error,
  **1** for a failure (including a gate failure and an internal fault), **3** for
  a `--sync-cloud` authentication failure.
- `help[]` names what to call instead: the command's valid flags for an unknown
  flag, the valid commands for an unknown command, and otherwise the command's
  `--help`. For example, an unknown flag on `status` lists
  `"--axi","-h/--help","--human","--log-format","--telemetry-endpoint"`; an
  unknown top-level command lists every top-level command.

The document is written only when no payload was written. A command that already
printed its result keeps it: a `--fail-on` gate exit prints the payload and
exits 1 with no second document. Human mode keeps the `atcr: <message>` line on
stderr, so existing scripts and terminal users are unchanged.

## Worked example: an autonomous sweeper

The scenario AXI mode is built for: an autonomous agent (a "sweeper") reviews a
change set it just produced, consumes the findings programmatically, and reacts.
The script below is near-runnable — every flag, env var, field, and exit code in
it is a real part of atcr's contract. Adapt the "fix" step to your agent.

```bash
#!/usr/bin/env bash
# Autonomous sweeper: review the current change set, consume the findings as a
# token-dense AXI payload, and branch on the exit code. No credentials appear in
# this script — atcr reads its provider key from the environment (e.g. OPENROUTER_API_KEY).
set -u

# Bound the findings payload so a large PR cannot blow the agent's context window.
export ATCR_AXI_MAX_LINES=2000

# 1. Run the review as a subprocess. stdout = payload, stderr = diagnostics.
#    --fail-on gates the exit code on surviving findings; the captured stdout
#    already selects AXI, so stdout is clean without any output-mode flag.
atcr review --fail-on high > run.toon 2> review.log
status=$?

# 2. Branch on the reconciled exit code — the same 0/1/2/3 contract as human mode.
case $status in
  0)
    echo "clean: no findings at or above the threshold; proceeding"
    ;;
  1)
    # Exit 1 also means every agent failed (an invalid key, a provider outage):
    # the gate then has nothing to pass, and the report would read as zero
    # findings. agents_succeeded is the third column of run.toon's one row (the
    # id and dir before it hold no comma for a review under .atcr/reviews).
    succeeded=$(awk -F, 'row { print $3; exit } /^review_summary\[/ { row = 1 }' run.toon)
    if [ "${succeeded:-0}" -eq 0 ]; then
      echo "every agent failed; nothing was reviewed (see review.log)" >&2
      exit 1
    fi

    # Findings survived the gate. Read them as an AXI payload (stdout only).
    # report returns 2 for a usage/config fault (bad anchor, absent findings.json)
    # and 1 for an internal render fault — propagate whichever actually occurred.
    atcr report > findings.toon 2> report.log
    rc=$?
    if [ "$rc" -ne 0 ]; then
      echo "report failed (exit $rc); see report.log" >&2
      exit "$rc"
    fi

    # 3. Trust the payload only after checking the truncation flag. If truncated,
    #    the header's N counts only the rows present and `total:` holds the true
    #    count — re-run with a higher cap rather than assuming the list is complete.
    if grep -qx 'truncated: true' findings.toon; then
      echo "findings truncated; re-running with a higher cap" >&2
      ATCR_AXI_MAX_LINES=20000 atcr report > findings.toon 2> report.log
    fi

    # 4. Hand findings.toon to your fixer (see the note below the example).
    ;;
  2)
    echo "usage/config error: fix the invocation, do not retry as-is (see review.log)" >&2
    exit 2
    ;;
  3)
    # Exit 3 is the --sync-cloud auth failure specifically (missing/invalid
    # ATCR_API_KEY or a remote 401/403). It is unreachable for the command above,
    # which does not push to the cloud — a missing provider key surfaces as exit 2.
    # Keep this branch as defensive handling for orchestrators that add --sync-cloud.
    # Reaching it requires passing --cloud-endpoint too: with no destination the
    # run exits 2 before the credential is ever read.
    echo "auth error: fix credentials (e.g. ATCR_API_KEY) before retrying" >&2
    exit 3
    ;;
esac
```

Step 4 is yours to fill in: pass `findings.toon` to whatever your agent uses to act on findings. Decode the rows with a standard TOON decoder. The payload is spec-compliant TOON, so any off-the-shelf decoder reads it (in Go: `goaxi.DecodeTabular`). Free-text cells can hold commas, pipes, and escaped newlines, so never split rows with a bare shell split. The typed columns `verification.challenge_survived` and `evidence_exec.exit_code` are `null` on a finding with no verification or evidence block, so decode them into nullable fields (pointers in Go); a plain int would read a missing evidence block as exit code 0.

Two invariants the example relies on, both guaranteed by AXI mode: `review.log`
and `report.log` capture *all* diagnostics because stderr is the only diagnostic
sink, so `run.toon`/`findings.toon` are byte-clean payloads; and the exit code is
authoritative, so the sweeper never has to parse stdout to decide whether the run
failed. The one thing exit 1 does not say is why: findings survived the gate, or
every agent failed and nothing was reviewed, which is why step 2 reads
`agents_succeeded` from `run.toon` before acting on the findings.

## The `--json` convention

Outside AXI, every command that prints a report for a person takes the same
opt-in `--json` flag: the default output stays human, and `--json` prints the
same data as JSON on stdout, with notices kept on stderr. The reporting commands
follow it:

| Command | `--json` prints |
|---------|-----------------|
| `atcr report` | the same JSON as `--format json`; `--json` with any other `--format` is a usage error (exit `2`) |
| `atcr quality-report` | the same JSON as `--format json`, with the same usage error |
| `atcr history` | the history table: `columns`, `rows` and the grand `totals` ([history.md](history.md#cli-usage)) |
| `atcr scorecard` | `run_id` and one stored record per reviewer row ([scorecard.md](scorecard.md#atcr-scorecard-id-or-path)) |
| `atcr leaderboard` | the table's rows as a JSON array ([scorecard.md](scorecard.md#atcr-leaderboard)) |
| `atcr debt dashboard` | the dashboard's sections as one document ([technical-debt.md](technical-debt.md#atcr-debt-dashboard)) |
| `atcr personas list` | the table's rows, `--scores` included ([personas-install.md](personas-install.md#atcr-personas-list)) |

`atcr leaderboard export` is not a `--json` view of the table: it prints a
different document, the anonymized public submission, and is always JSON
([scorecard.md](scorecard.md#atcr-leaderboard-export---output-path)).

Three commands are left out on purpose. `atcr range` and `atcr status` print
JSON by default (on the agent path `atcr status` prints a TOON object instead), so a flag would change nothing. `atcr trust` authorizes
providers; it is not a report. Four more print reports with no `--json` yet:
`atcr audit-report`, `atcr benchmark fit`, `atcr debt report` (use
`atcr debt list --json` for the machine-readable form) and
`atcr personas search`.
`cli/json_convention_test.go` walks the command tree and fails when a new
report-producing command has no `--json`.

## See also

- [CI Integration](ci-integration.md) — the exit-semantics contract AXI reuses,
  and the one-shot `--fail-on` gate pattern.
- [Findings Format — `atcr-findings/v1`](findings-format.md) — the field set the
  `findings` payload maps onto.
- [Logging](logging.md) — the stderr diagnostics sink, log levels, and redaction.
