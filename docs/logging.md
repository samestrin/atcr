# Logging

atcr has two logging surfaces. This page covers both:

- the **stderr log** — operational diagnostics for humans and CI, described
  below;
- the **call log** (`calls.jsonl`) — one JSON line per model call, written into
  the review's own folder, described in [The call log](#the-call-log-callsjsonl).

## The stderr log

atcr emits all operational diagnostics through a single structured-logging sink
(`internal/log`, wrapping `log/slog`). Logs go to **stderr**; stdout is reserved
for command output and — in `atcr serve` — the MCP protocol stream. Two settings
control logging:

| Setting | Type | Values | Default |
|---------|------|--------|---------|
| `ATCR_LOG_LEVEL` | environment variable | `debug`, `info`, `warn`, `error` | `info` |
| `--log-format` | persistent flag (all subcommands) | `text`, `json` | `text` |

An invalid `ATCR_LOG_LEVEL` or `--log-format` is a usage error (exit 2) reported
before any subcommand runs. Bare `LOG_LEVEL` is honored as a deprecated fallback
(with `ATCR_LOG_LEVEL` winning when both are set) for one minor version — every
other atcr-owned variable is `ATCR_*`-namespaced, and a bare `LOG_LEVEL` in CI
may belong to unrelated tooling.

## Levels

`ATCR_LOG_LEVEL` sets the minimum severity emitted:

- `ATCR_LOG_LEVEL=debug` — everything, including per-agent diagnostics and provider
  retry detail. Use this to diagnose a failing review.
- `ATCR_LOG_LEVEL=info` (default) — normal operational lines.
- `ATCR_LOG_LEVEL=warn` — warnings and errors only.
- `ATCR_LOG_LEVEL=error` — errors only; info and warn are suppressed.

`ATCR_LOG_LEVEL` is read from the environment rather than a flag so verbosity can be
raised per-invocation without changing the command line.

## Formats

- `--log-format=text` (default) — human-readable lines for local runs.
- `--log-format=json` — newline-delimited JSON (one object per line) for
  machine parsing in CI. Each line carries at least `level` and `msg`.

## Request correlation

Every log line emitted during a review carries a `review_id` attribute, and
every line emitted inside an agent invocation also carries an `agent_name`
attribute. This lets you grep all activity for one run:

```bash
ATCR_LOG_LEVEL=debug atcr review 2> review.log
grep 'review_id=<id>' review.log          # all lines for one review
grep 'agent_name=security' review.log     # one agent's activity
```

## Redaction

Logging is the single redaction point. Before any record is emitted — at any
level — the sink scrubs:

- **Secrets** — bearer tokens (`Authorization: Bearer …`) and `sk-`-style API
  keys are replaced with `[redacted]`.
- **Absolute paths** — paths under the review root are rendered relative to that
  root, so repo locations do not leak into logs or CI output.

Because redaction runs at the sink, no call site can bypass it by logging a
secret directly.

## Recipes

Debug a failing review locally:

```bash
ATCR_LOG_LEVEL=debug atcr review
```

Machine-readable logs for CI:

```bash
ATCR_LOG_LEVEL=debug atcr review --log-format=json 2> review.jsonl
```

MCP server mode keeps stdout protocol-only; logs still go to stderr:

```bash
ATCR_LOG_LEVEL=debug atcr serve 2> serve.log
```

## The call log (`calls.jsonl`)

Separate from the stderr log: atcr also writes **one JSON line per model call**
to `calls.jsonl`, so a finished run can be inspected call by call — which agent
asked which model what it cost, how long it took, and whether it failed. The
log has no network code and is never sent anywhere; a failure to write it never
changes the run.

It covers the `review` (a `--resume` included), `verify`, `debate` and fix
stages. A call made with no review folder is not logged, and the one
`--threat-map` call — made before the folder exists — is not in it. Every other
command that calls a model logs at the default mode when it has a review folder.

### Where it lives

`calls.jsonl` sits in the review's own folder: `.atcr/reviews/<id>/calls.jsonl`
by default, or under `--output-dir <path>` where the tree goes. The file is
readable only by its owner. `--resume`, `verify` and `debate` of the same
review append to the same file, and each process numbers its lines from 1 again
(the `seq` field is unique within one process, not across resumes).

### The three modes

The mode selects what each line holds. `atcr review` (a `--resume` included),
`atcr verify` and `atcr debate` take `--log-calls off|meta|full`; the
`log_calls` project key in `.atcr/config.yaml` sets the same values, in any
letter case. The flag wins over the config, and the default is `meta`.

`atcr serve` and `atcr webhook` have no flag, so `log_calls` alone decides for
the review, verify and debate tools and for the webhook review. Each call reads
the config again, so a change takes effect without a restart.

| Mode | What each line holds |
|------|----------------------|
| `off` | no file at all |
| `meta` | names, file paths, sizes, token counts, cost, timing, retry and error detail, and a SHA-256 digest of the prompt — **no prompt, message, response or code text. `meta` stores no code.** |
| `full` | everything `meta` holds, plus the prompt, the new messages and the response — redacted and size-capped, but they hold code from your repository, so treat a `full` log as you would the source |

An invalid mode is a usage error (exit 2). In a running `atcr serve` or
`atcr webhook` it fails the tool call or the review instead.

### The size line

A run that writes a `full` call log ends with one line on stderr naming the
file and its size:

```
atcr: call log .atcr/reviews/2026-12-29-abc123/calls.jsonl is 4.2 MB; it holds prompts and code, and is kept until you delete it
```

If the size cannot be read, the line gives the path and the error instead.
`meta` and `off` runs print nothing. `atcr serve` and `atcr webhook` print the
lines when they exit, one per review.

### Reading it: `atcr trace`

`atcr trace [review-id]` totals a review's call log per agent and per stage —
calls, prompt and completion tokens, cost, duration — and lists the calls that
deserve a look: the ones truncated at their output cap, the ones that errored
or were retried, and the prompts one agent sent to one model more than once,
with the prompt tokens the repeats used. It defaults to the latest review, and
the id argument anchors like every other review command. It reads
`calls.jsonl` and nothing else and makes no network call: a review folder with
no `calls.jsonl` prints zero counts and exits **0**; a review that does not
exist exits **2**. `--json` prints the same totals as JSON, and `--axi` with
`--fields` picks the columns for an agent. See
[docs/agentic-consumption.md](agentic-consumption.md) for the AXI payload.

### Deleting it

atcr never deletes `calls.jsonl` — it is kept until you delete it. To remove
one review's log, delete the file:

```sh
rm .atcr/reviews/<id>/calls.jsonl
```

or delete the whole review folder (`.atcr/reviews/<id>/`, or the `--output-dir`
tree) if you no longer need its findings either. A `full` log holds prompts and
code; delete it as soon as you are done inspecting the run if the machine is
not meant to keep a copy of the source.

## See also

- [`internal/errors`](../internal/errors/README.md) — error classification
  taxonomy (transient vs. permanent vs. user vs. system) used by the llmclient
  and surfaced in logs.
- [docs/security.md](security.md) — the call log's place in the egress model
  and the observer seam.
- [docs/air-gapped.md](air-gapped.md) — the call log and `atcr trace` on a
  sealed network.
