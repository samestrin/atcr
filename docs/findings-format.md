# Findings Format — `atcr-findings/v1`

The findings stream is atcr's public contract: a pipe-delimited, machine-parseable, versioned text format. It is the integration surface between every producer (the persona pool, the host-model Skill, any third-party tool) and the deterministic reconciler — and between atcr and any downstream consumer.

Two shapes share one grammar: **per-source** (8 columns, written by each reviewer source) and **reconciled** (9 columns, written by `atcr reconcile`).

A second, lossless per-source format, `# atcr-findings/v2` (`findings.toon`), is written beside every per-source `findings.txt` atcr writes. It is described in [v2 lossless stream](#v2-lossless-stream-findingstoon) at the end of this document; everything before that section is the v1 contract.

## Version header

Every findings file MUST begin with this exact line as its first non-blank line:

```
# atcr-findings/v1
```

The parser treats the header as a hard gate:

- **Missing header** → fatal parse error (`missing version header`).
- **Header with an unknown version** (e.g. `# atcr-findings/v3`) → fatal parse error (`unknown findings version`), distinct from "missing" so a consumer never silently parses incompatible data. atcr's per-source reader also accepts `# atcr-findings/v2` (see [v2 lossless stream](#v2-lossless-stream-findingstoon)); its reconciled reader accepts only v1.

## Per-source stream (8 columns)

```
SEVERITY|FILE:LINE|PROBLEM|FIX|CATEGORY|EST_MINUTES|EVIDENCE|REVIEWER
```

Example:

```
# atcr-findings/v1
HIGH|internal/auth/token.go:42|JWT signature not verified before claims are read|Call jwt.Verify before decoding claims|security|20|token, _ := jwt.Parse(raw)|bruce
MEDIUM|internal/store/cache.go:88|Unbounded map grows without eviction|Add an LRU bound|performance|45|c.entries[k] = v // never deleted|greta
```

The trailing `REVIEWER` is a single source name. **Reviewer models do not emit it.** A persona model emits 7 columns (`SEVERITY` … `EVIDENCE`); the engine appends `REVIEWER` from the agent name afterward, so a model can never self-attribute a different reviewer. Any 8th-or-later field a model emits is folded back into `EVIDENCE` rather than landing in the `REVIEWER` slot.

## Reconciled stream (9 columns)

```
SEVERITY|FILE:LINE|PROBLEM|FIX|CATEGORY|EST_MINUTES|EVIDENCE|REVIEWERS|CONFIDENCE
```

Example:

```
# atcr-findings/v1
HIGH|internal/auth/token.go:42|JWT signature not verified before claims are read|Call jwt.Verify before decoding claims|security|20|bruce: token, _ := jwt.Parse(raw)|bruce,greta|HIGH
MEDIUM|internal/store/cache.go:88|Unbounded map grows without eviction (disagreement: LOW vs MEDIUM)|Add an LRU bound|performance|45|c.entries[k] = v|otto|MEDIUM
```

- **`REVIEWERS`** is the comma-joined set of distinct sources that reported the merged finding. Commas inside a reviewer name are replaced with `/` before joining, so the column can never be forged into extra reviewers.
- **`CONFIDENCE`** is `HIGH` when 2+ distinct reviewers agree and `MEDIUM` for a single reviewer, with `LOW` reserved for untrusted sources. As a refinement, an isolated (single-reviewer) finding is promoted to `HIGH` when its model's per-run PageRank *authority* — earned by agreeing with other models elsewhere in the run — exceeds the uniform `1/N` baseline. Promotion is one-directional: authority never lowers a finding's confidence. When no cross-model agreement exists in a run the signal is inert and confidence is exactly the reviewer-count result.

## Columns

| # | Column | Meaning | Notes |
|---|--------|---------|-------|
| 1 | `SEVERITY` | One of `CRITICAL`, `HIGH`, `MEDIUM`, `LOW` | Uppercase. The extraction anchor. |
| 2 | `FILE:LINE` | Path and 1-based line | Split on the **last** colon; a non-numeric or missing line parses as `0`, and a path containing a colon is preserved. |
| 3 | `PROBLEM` | What is wrong | On merge: PROBLEM and FIX both come from one representative member, the one with the longest problem among members that carry a fix (the longest problem overall when none does), so a merged row never pairs one reviewer's problem with another's fix; severity disagreements are appended inline. |
| 4 | `FIX` | Suggested remediation | On merge: the representative member's fix (see `PROBLEM`), which can be shorter than another member's. |
| 5 | `CATEGORY` | One lowercase word from the **closed reviewer vocabulary** (`security`, `performance`, `correctness`, `maintainability`, …) | The vocabulary is rendered into every reviewer prompt through `{{.ScopeRule}}`; its authority is `reconcile.Categories()`, never a persona file. **Canonicalized at parse time, never rejected** — the parser keeps the reviewer's word as written and records a canonical form beside it: case, surrounding whitespace and singular/plural are normalized, a word outside the vocabulary becomes `other`, and `out-of-scope` counts only when written exactly. Every consumer still reads the word as written, so drift shows up as a lower score rather than an error (the benchmark surfaces it as `out_of_vocabulary_rate`, measured on the word as written). Modal value wins on merge. The full member list is in [CATEGORY vocabulary](#category-vocabulary). |
| 6 | `EST_MINUTES` | Integer effort estimate | Best-effort; non-numeric parses as `0`. Max wins on merge. Also consumed as a routing input by the executor's complexity ceiling (`max_estimated_minutes`) — see [registry.md](registry.md#executor-fix-generation-active-in-70). |
| 7 | `EVIDENCE` | Supporting snippet or rationale | In reconciled rows, prefixed with the reviewer name. |
| 8 | `REVIEWER` (per-source) / `REVIEWERS` (reconciled) | Source attribution | Single name vs. comma-joined set. |
| 9 | `CONFIDENCE` (reconciled only) | `HIGH` / `MEDIUM` / `LOW` | Reviewer-agreement signal, refined by per-run PageRank authority (an isolated finding from an above-`1/N`-authority model is promoted to `HIGH`; never demoted). |

## CATEGORY vocabulary

`CATEGORY` takes one lowercase word from this closed set. The set is rendered into
every reviewer prompt through `{{.ScopeRule}}`, and its authority is
`reconcile.Categories()` (`reconcile/category.go`; `out-of-scope` is declared in
`reconcile/merge.go`). The table below is
hand-maintained in that constant's **offer order** — the order the prompt uses — and
pinned to it by `internal/reconcile/findings_format_taxonomy_test.go`. That guard
reads `reconcile/category.go` **from source in this tree**, so it resolves the same
vocabulary whether the build uses a local `go.work` or `GOWORK=off` (what CI sets):
adding, removing, or reordering a member without updating the table fails the suite
immediately, in the same pull request that made the change.

`reconcile` is a separate published module, so the vocabulary atcr actually renders
into prompts is the one in the `go.mod` pin, which can briefly lag this tree. That
gap is reported rather than enforced — the release-lag guard in the same file skips
with `release reconcile and bump the pin` — because failing on it would only move
the release deadlock one step, not remove it.

The last two rows are **routing values**, not defect classes. `out-of-scope` is a
reserved control token: its findings are annotated rather than promoted — kept in the
artifacts, counted in summaries, listed in their own report section, and excluded from
a severity gate. `other` is the escape hatch that makes the set closed rather than
lossy: a real finding that genuinely fits no member above. Neither says anything about
what is wrong with the code.

**What the guard checks in this table:** the `Category` column and its order, and the
partition the `Group` column describes — categories declared in one comment-marked
block of `reconcile/category.go` must share a `Group` cell, and separate blocks must
not. The `Group` wording and the whole **`What it labels` column are hand-maintained
prose, not machine-checked**: pinning either would mean exporting the glosses from a
module external tools embed. Treat them as a reader's aid that can lag
`category.go`'s comments, and fix them by hand when the constant's wording changes.

| Category | Group | What it labels |
|----------|-------|----------------|
| `correctness` | Defect class | The code produces a wrong result: off-by-one, inverted condition, unreachable branch. |
| `logic` | Defect class | Accepted equivalent spelling of `correctness`; a member because a shipped persona's worked example emits it. |
| `security` | Defect class | Injection, auth bypass, traversal — every vulnerability class except credential exposure. |
| `secret` | Defect class | An exposed credential specifically: hardcoded key, secret in a log, weak secret handling. |
| `performance` | Defect class | Hot-path cost: N+1 calls, needless allocation, accidental O(n^2). |
| `concurrency` | Defect class | Synchronization and lifecycle misuse: lock discipline, channel/WaitGroup hazards, goroutines with no exit path. |
| `race` | Defect class | A specific unsynchronized access to specific shared state, including check-then-act (TOCTOU). |
| `error-handling` | Defect class | Swallowed or ignored errors, missing timeouts, unbounded retries, partial-failure states. |
| `state` | Defect class | Stale caches, mutation of shared data, ordering assumptions. |
| `invariant` | Defect class | A property the code assumes but never establishes or enforces. |
| `type` | Defect class | Type-safety gaps: over-broad any/dynamic typing, unchecked assertions, lossy conversion. |
| `api-contract` | Contract and interface | The published interface itself is wrong: signature, error type, or ownership semantics callers must code around. |
| `contract` | Contract and interface | This change violates an existing contract — the function does not honour its own name, docs, or signature. |
| `validation` | Contract and interface | A validation rule that is missing, too weak, or applied on the wrong side of the boundary. |
| `input-validation` | Contract and interface | Untrusted input reaching logic unchecked — the trust-boundary subset of `validation`. |
| `resource-leak` | Resource and dependency | An acquired resource with no release path: unclosed handle, connection churn, unbounded cache. |
| `leak` | Resource and dependency | A leak of something other than a held resource: memory retained by a live reference, a leaked secret or internal detail. |
| `dependency` | Resource and dependency | A dependency that is unnecessary, unpinned, misused, or points the wrong way. |
| `configuration` | Resource and dependency | Dangerous defaults, unvalidated config, undocumented environment dependence. |
| `coupling` | Structure and design | Hidden dependencies, layer violations, config reach-through, two sources of truth. |
| `complexity` | Structure and design | This code is harder to follow than the problem requires. |
| `bloat` | Structure and design | Code that should not exist at all: dead branches, unused abstraction, speculative generality. |
| `duplication` | Structure and design | Parallel implementations that will drift apart. |
| `extensibility` | Structure and design | A hardcoded assumption the known roadmap already contradicts. |
| `maintainability` | Structure and design | Structural readability cost not captured above: functions doing three jobs, misleading structure, comments that lie. |
| `naming` | Structure and design | An identifier that promises something the code does not do, or one concept spelled three ways. |
| `style` | Structure and design | Formatting and idiom only — no behavioural or structural claim. |
| `observability` | Cross-cutting | If this breaks in production nobody will know: no log, metric, or error context. |
| `testing` | Cross-cutting | Absent, vacuous, or non-isolated tests. |
| `docs` | Cross-cutting | Documentation or comments made wrong by this change. |
| `out-of-scope` | **Routing value** | Outside the reviewed change — a pre-existing issue in files mode, out-of-range in diff/blocks mode. Annotated, never promoted. |
| `other` | **Routing value** | A real finding that genuinely fits no member above. Keeps the set closed rather than lossy. |

## AXI TOON encoding (`atcr report --format axi`)

`atcr report --format axi` re-encodes these same reconciled findings as a token-dense, specification-compliant [TOON](https://toonformat.dev/) tabular array for agent consumption, encoded by [`go-axi` v0.4.0](https://github.com/samestrin/go-axi). It is a **re-encoding of this contract, not a competing schema**. A row carries four fields by default, the finding's stable [`id`](#json-form), `severity`, `file:line` and `problem`:

```
findings[2]{id,severity,"file:line",problem}:
  cf9a121839d95a37,CRITICAL,"auth.go:42",token never expires
  dcf65c25aac8f0d4,LOW,"util.go:7",unused var
```

`--fields` selects any columns in the caller's order, and `--fields all` restores the full row: the nine base columns, which map to the reconciled 9-column stream field-for-field, then `id`, then the additive signals below. The JSON form is never projected.

- **Delimiter:** the standard TOON comma. Any off-the-shelf TOON decoder reads the payload with no custom delimiter option.
- **`N`:** the array header declares the rows actually present. The paginated CLI payload adds a `total` line (the true, pre-truncation count) and a `truncated` line after the array; see [Agentic Consumption → Pagination and truncation](agentic-consumption.md#pagination-and-truncation).
- **Escaping is faithful, not lossy:** unlike the per-source stream's `|`→`/` neutralization, the encoder quotes any field containing the delimiter, a colon, a reserved token (`true`/`false`/`null`), a number-like value, or a control character, using only TOON's five escapes (`\\ \" \n \r \t`). Control bytes (ESC included), `U+2028`/`U+2029`, Unicode format characters (category Cf: bidi controls, zero-width characters, tag characters) and invalid UTF-8 have no TOON escape and are stripped, so the payload carries no raw ESC byte; the printable rest of an ANSI sequence (`[31m`) stays as text. The same sanitizer runs under the review summary and the home view, so stripping `U+200D` splits joined emoji into their parts, stripping `U+200C` changes some Persian and Indic words, and the England, Scotland and Wales flags show as a plain black flag. Code containing `|`, `||`, quotes, or newlines survives verbatim for fields of at most 500 runes.
- **Additive signals:** a finding's optional severity `disagreement` annotation, its `verification` / `evidence_exec` JSON blocks (below) and its auto-fix `fix_warning` / `fix_review` notes surface as additive `disagreement` / `verification.*` / `evidence_exec.*` / `fix_warning` / `fix_review` columns, in that order, when any finding in the payload carries them, so the `--fields all` payload is a superset — never a lossy subset — of the JSON form.
- **Column names are lower-case here and upper-case in the pipe stream — normalise before keying on them.** The TOON header declares `severity`, `file:line`, `est_minutes` and, after `confidence`, an `id` the pipe stream has no spelling of at all; the **reconciled** nine-column grammar above declares `SEVERITY`, `FILE:LINE`, `EST_MINUTES` and stops at `CONFIDENCE`. The first nine name the same nine fields in the same order and only the casing differs, so a consumer that reads both of atcr's own output formats must case-normalise its key lookup. One that does not gets rows which decode perfectly and then key to nothing, with no parse error to point at. The comparison is to the **reconciled** stream specifically, because two grammars appear above and only that one matches: the **per-source** stream has eight columns ending in `REVIEWER` — a single source name, with no `CONFIDENCE` column at all — so mapping the axi payload onto it differs by more than casing. `REVIEWER` is not `reviewers`, and the ninth field a consumer goes looking for is simply not there. Nor is the axi `id` on the pipe stream: `findings.txt` stays v1 with the same nine positional columns it always had, so a consumer that wants an ID reads `findings.json` or this payload, never the reconciled pipe file — see [Finding identity](#json-form).
- **Legacy pipe fallback (deprecated):** the pre-migration pipe-delimited encoding (`findings[N|]{a|b}:`, header `N` = true total, no `total` line) is still available through `--format pipe`, `--legacy-pipe` on `review --axi` and `atcr --axi`, or `ATCR_LEGACY_PIPE=1` for every AXI surface. Each legacy route writes this notice to stderr: `warning: pipe-delimited AXI output is deprecated and will be removed in a future release; migrate to standard TOON.` It will be removed in a future release.

## Parsing rules

- **Extraction is by strict severity-prefix regex:** `^(CRITICAL|HIGH|MEDIUM|LOW)\|`. A line is a finding only if it starts with a valid severity followed immediately by a pipe. Prose that merely mentions "this is HIGH risk" is never mistaken for a row.
- **Comment lines** (starting with `#`) and **blank lines** are skipped.
- **Short rows are padded** to the full column count with empty strings, so a reviewer that omits trailing fields still produces a valid finding.
- **A single trailing pipe** yields an empty final column; trailing empties beyond the expected count are trimmed as padding rather than treated as overflow.
- **Rows with more columns than expected** (an unescaped pipe leaked a field) are recorded as skipped with their line number and reason — never silently misaligned.

## Field escaping

Producers must neutralize characters that would break the one-finding-per-line, pipe-delimited grammar. atcr's writer does this automatically:

- A literal `|` inside any field is replaced with `/`.
- `CR`, `LF`, and `CRLF` inside any field are replaced with a single space, so an embedded newline can never split a finding across physical lines.

Escaping is lossy but structurally stable: the column count and one-row-per-line invariant always hold.

## Source discovery (reconcile inputs)

Any directory under a review's `sources/` that contains a `findings.txt` or a `findings.toon` is a reconcile source — an open extension point: drop `sources/<tool>/findings.txt` from any producer and reconcile picks it up with zero config.

Discovery is **leaf-preference**: a directory's findings file is an input only when no subdirectory beneath it also contains one. Either name counts on both sides of that test, so a `findings.toon` in a subdirectory makes a parent's `findings.txt` a non-leaf, and the reverse. A directory that also holds a `findings.toon` is read through that file instead, and a directory that holds only a `findings.toon` (the skill-driven host source) is a source too; see [Which file atcr reads](#which-file-atcr-reads). Per-agent raw files (`sources/pool/raw/agent/<name>/findings.txt`) are the pool inputs; the merged `sources/pool/` findings files are written for downstream convenience but are **not** re-discovered, so reviewers are never double-counted. `reconciled/` is output, never an input.

A source's **`review.md`** — the human-readable narrative each reviewer (every pool agent and the host) writes alongside its `findings.txt` in the same leaf directory — is, as of Epic 18.2, also read at reconcile time. `atcr reconcile` correlates each finding to the `review.md` section that references its `FILE:LINE` (best-effort) and carries that narrative forward as the `justification` / `source_report` JSON fields (see [JSON form](#json-form) below). It is an **optional** input: a source with no `review.md` simply contributes no narrative, and `review.md` never itself yields findings — only `findings.txt` does.

## Reconcile input: `sast.json` (deterministic SAST findings)

A review directory may also hold `sast.json` at its root, next to `sources/`: the findings of one deterministic SAST scan (epic 50.0), already confined to the repository root. `atcr review` writes it when the [SAST pre-filter](registry.md#deterministic-sast-pre-filter-sast) is on and its scan returns findings; a scan that fails or finds nothing writes none. Each `message` and `rule` has already passed the [`secret_guard`](security.md#payload-egress-the-secret_guard-scan) scan, so under `redact` a credential the scanner quoted reads `«REDACTED-SECRET»`, and under `block` a finding that held one is not in the file. It is **not** a reconcile source and is not discovered under `sources/`; reconcile reads it directly:

```json
{
  "scanner": "semgrep",
  "findings": [
    { "file": "app/db.go", "line": 12, "rule": "go.lang.security.audit.sqli.string-formatted-query", "message": "String-formatted SQL query" }
  ]
}
```

Every entry becomes its own reconciled finding, appended beside the reviewer findings and never clustered with them, so it is in the report even when no reviewer found anything. Each one has severity `MEDIUM` (the lowest level the Fixer's default `min_severity_for_fix` accepts), confidence `HIGH`, category `security`, reviewer `sast-<scanner>`, the problem `<message> [<rule>]`, and evidence `sast-<scanner>: rule <rule>`; `line` 0 means a file-level result. From there it is treated like any other finding: path validation, the `id` stamp and `.atcr/ignore.yaml` rules all apply. `summary.json` counts them under the source name `sast` in `sources_scanned` and `per_source_counts`.

An absent `sast.json` (the scanner is off by default) changes nothing. A present one that does not parse, names a scanner outside `[a-z0-9._-]`, or holds a path that is absolute, unclean or contains `..` fails the reconcile before anything is written, so a run never reports no SAST findings when it could not read them.

## Reviewer labels: `reviewer_roles.json`

The markdown reports (`reconciled/report.md` and `atcr report` in its default `md` format) name each reviewer on a finding's line as `name (role)`, for example `reviewers: greta (algorithmic correctness reviewer), host`. The role is the text after the em dash in the H1 of the persona prompt the reviewer ran (`# {{.AgentName}} — <role>`), the same role `atcr personas list` shows. A reviewer with no persona of its own (one that runs on the shared `_base` template, such as `host`) or whose prompt names no role keeps its bare name.

`atcr review` (and the MCP review tool and `atcr webhook`) records the roles when it scaffolds the review, in `reviewer_roles.json` at the review directory's root: `{"roles": {"<agent>": "<role>"}}`. Reconcile and `atcr report` read that file and do not load the registry again. A review directory without it (a review from an earlier version, or one whose personas name no role), or with one that cannot be read, renders bare names; it never fails the reconcile or the report. `findings.json`, `--format json`, `sarif`, `checklist`, `axi` and `pipe` always carry bare reviewer names.

## JSON form

`reconciled/findings.json` carries the same records in structured form, plus run metadata, for scripting. Each finding may carry a per-finding `verification` block, **produced by the adversarial-verification stage (`atcr verify`, Epic 3.0)** and **absent from 1.x output** and from any review that has not been verified. Renderers and readers must tolerate both its absence and its presence: `atcr report` renders a finding with no block identically to pre-Epic-3.0 output, and renders the Skeptic section / v2 confidence only when the block is present.

```json
{
  "severity": "HIGH",
  "file": "internal/auth/token.go",
  "line": 42,
  "problem": "JWT signature not verified before claims are read",
  "confidence": "VERIFIED",
  "verification": { "verdict": "confirmed", "skeptic": "otto", "notes": "read token.go:42 — jwt.Parse called without Verify" }
}
```

The block fields are:

| Field | Meaning |
|-------|---------|
| `verdict` | `confirmed`, `refuted`, or `unverifiable`. |
| `skeptic` | The agent name that produced the verdict (the **judge** when the verdict came from the cross-examination stage). |
| `notes` | The skeptic's (or judge's) reasoning (omitted when empty). |
| `challenge_survived` | `true` when the finding survived a hostile cross-examination (`atcr debate`, Epic 6.0) — the judge ruled `uphold` or `split`. Omitted (absent) otherwise, so a non-debated finding's block is byte-identical to pre-6.0 output. See [cross-examination.md](cross-examination.md). |
| `truncated` | `true` when the skeptic reached this verdict from a SHORTENED read: its tool-output ceiling tripped, but because that ceiling was derived from the agent's context window rather than declared by an operator, the trip truncated the read instead of overruling the answer. The verdict STANDS — this is a caveat on how it was reached, never a separate tier and never a downgrade — and `report.md` renders it as `(answered from a truncated read)`. A truncated verdict is excluded from the reviewer's durable `survived_skeptic_rate` (neither numerator nor denominator), because a partial read is not evidence about the reviewer in either direction. **This field drives what a human sees; the score reads `trippedBudgets` in `reconciled/verification.json`.** The split is not an oversight: the scorecard is emitted during `atcr reconcile`, which rebuilds `findings.json` from `sources/` and strips every `verification` block on the way, so `truncated` no longer exists by the time the score is computed — `verification.json` is never rebuilt and is the only verdict record still standing. The two are kept in step from the other side: when a judge ruling clears `truncated`, `atcr debate` clears the matching `tool_budget_bytes` entry in `verification.json` in the same atomic write. **When every verdict in a run is truncated, `survived_skeptic_rate` is omitted rather than published as `0.0`** — there is nothing left to divide, and a `0.0` is indistinguishable from a reviewer whose findings were all refuted. Omitted (absent) otherwise, so an untruncated finding's block is byte-identical. See [verification.md](verification.md). |

When `verification` is present, readers must treat an absent or unrecognized `verdict` value (including `""`) as unverified rather than trusting it — the allowed enum is `confirmed | refuted | unverifiable`; any other value indicates a future format or a write error.

**Confidence v2.** When a finding is verified, its `confidence` is recomputed onto a four-tier axis, ordered `VERIFIED > HIGH > MEDIUM > LOW`: a `confirmed` verdict promotes the finding to `VERIFIED`, a `refuted` verdict demotes it to `LOW` (retained for audit, never deleted), and `unverifiable` leaves the v1 confidence unchanged. The v1 tiers (`HIGH`/`MEDIUM`/`LOW`, the reviewer-agreement signal) are unchanged for unverified findings. Full mechanics and gate semantics are in [verification.md](verification.md).

**Execution evidence (Epic 11.0).** A finding that was *reproduced by running code* in the sandbox carries an additive `evidence_exec` block — `{ "command": string, "exit_code": int, "output_excerpt": string }` — stamped **only** by the opt-in execution path (`atcr verify --exec` / `review --verify --exec`), never by `atcr reconcile`. It is `omitempty`, so a non-reproduced record stays byte-identical to pre-11.0 output. A reproduced finding is also marked `verification.verdict = "confirmed"` with `skeptic = "repro"`, so it is `VERIFIED` by the same confidence/gate rules above — execution does not add a new tier, it earns the existing confirmed verdict by demonstration. `atcr report` renders a "Reproduced" badge (the command, exit code, and a truncated output excerpt) when the block is present. The reproduction is only stamped `confirmed` when the failure reproduces **deterministically** (the command is run twice and must agree on a non-zero exit); a flaky or non-reproducing run is left `unverifiable` so flaky tests cannot poison the evidence. See [docs/execution.md](execution.md).

```json
  "evidence_exec": { "command": "go test ./calc", "exit_code": 1, "output_excerpt": "--- FAIL: TestAdd ... want 4 got 5" }
```

**Inline-merge markers (Epic 6.1 / 6.2).** A finding produced by the cross-examination stage's gray-zone "merge" ruling (`atcr debate`) carries two additive fields: `cluster_merged` (`true` on the survivor that unioned a gray-zone cluster's members) and `cluster_id` (the stable, content-addressed id of that source cluster, which lets the debate radar key merge-idempotency on cluster identity rather than `FILE:LINE` alone). Both are `omitempty` and are stamped **only** by the debate apply path — never by `atcr reconcile` — so a non-merged or non-debated record stays byte-identical to pre-6.x output. Per the additive-only evolution policy below, they ride `atcr-findings/v1` with no version bump; a strict consumer that rejects unknown JSON keys (`DisallowUnknownFields`-style) must tolerate them as it must any additive v1 field.

**Finding identity (`id`, Epic 35.16.11.3): which surface carries it.** Every record in `reconciled/findings.json` carries an additive `id` — the finding's stable address on the wire — and `atcr report --format axi` declares the same `id` as a column right after `confidence`. **`reconciled/findings.txt` does not gain it.** Its header is only `# atcr-findings/v1`, its nine columns are positional, and atcr's own reconciled reader records any row wider than nine columns as skipped; a tenth field would drop every row. The deprecated `--format pipe` / `--legacy-pipe` bytes are likewise unchanged and carry no `id`. A consumer that wants an ID reads `findings.json` or the axi report.

**What the ID identifies.** The `id` is `history.FindingID(file, line, problem)` — a 16-hex-character truncated SHA-256 — computed over the record's **emitted** file, line and problem, after the `(symbol) ` anchor `stampSymbolAnchors` writes into the problem text. It is the same function `localdebt.Record.StampID` uses to stamp the `.atcr/debt/` row for the same finding, so the ID on the stream equals the ID on the stored row for a persisted finding. **Severity and origin are deliberately excluded from the hash**, so a re-settled severity — including one flipped by `atcr verify` or `atcr debate` — keeps the same ID across runs. The same rule makes a fix that **shifts the line** yield a new ID: the hash input changed, so the re-detected finding re-opens as a fresh row under the standing [resolution contract](../internal/localdebt/doc.go#resolution-contract), and the closed row stays closed behind it. The `id` is therefore a content hash, **not a unique key**: two records identical in file, line and problem share an id. The debt store dedupes by the same id, so a shared id collapses to one stored row, consistent with the stream.

**The ID is opaque; a consumer must not recompute it.** Its inputs are on the wire in principle but not in practice: `findings.txt` is still lossy (the writer replaces `|` with `/` and newlines with spaces), the hashed problem includes the `(symbol) ` anchor that appears only on the emitted surface, and a downstream edit to the problem text in a report or debt table — a normal thing to do — would silently change the recomputed value. Recomputing also couples every consumer to atcr's hash function and input ordering, which is the opposite of the name-mapped contract this file describes. Treat `id` as a handle atcr hands out; never derive it.

**Routed records (`unresolved.json`).** A finding the Tier 4 content check routes into `reconciled/unresolved.json` leaves the primary stream before the `(symbol) ` anchor is stamped, so its `id` is `history.FindingID` over the **un-anchored problem** — the same text that record emits in `unresolved.json`, so the id still matches the record it sits on. It is never persisted: `PersistForReconcile` reads only the primary stream, so no `.atcr/debt/` row carries it, and had the same finding stayed in `findings.json`, a symbol anchor on its problem would have given it a different id.

**Merged-cluster rule: the merged ID only.** When `atcr reconcile` merges reviewer-duplicates (`reconcile.Merge`), the merged stream record carries the single ID hashed from the merged row — the first member's file/line and the representative member's problem (the longest problem among members that carry a fix) — and the member IDs stay off the wire. Two consequences follow. **Re-run instability:** a re-run that changes which member lands first or which member is the representative hashes the merged row to a new ID, so the old one re-opens under the same fix-shifts-the-line rule above, not as a new defect. **Anchored text:** the hashed problem is the `(symbol) `-anchored text the merge emits, so the ID matches no reviewer's raw wording and cannot be reproduced from a source findings file. The debt store dedupes by ID, so surfacing member IDs would name rows that were never persisted.

**Debate-survivor rule.** When `atcr debate` resolves a gray-zone cluster with a `merge` ruling (`MergeJSONFindings`), persistence has already run — the store was written before the verify/debate chain — so a survivor hashed from its own merged fields would match no stored row. The survivor therefore takes the **first group member's** ID, which does name a stored row: `atcr debt resolve <id>` on a merged-survivor ID closes that one member's row, and the sibling members' rows stay open (they re-open only on re-detection). `cluster_merged` on such a record marks it as a survivor.

**Address, not a promise of a stored row.** `PersistForReconcile` never stores out-of-scope, refuted or path-warned findings — yet every finding on the stream carries an `id`, because it is stamped before the gate decides what is real. A stream ID is therefore an address, not a promise that a `.atcr/debt/` row exists for it. `atcr debt resolve` on an ID with no row exits non-zero with `no open technical-debt item with id …`; a consumer should read that as “already not backlog” and skip, not as an error worth retrying.

**Pre-existing findings.json gap.** A `reconciled/findings.json` written before this epic has no `id` key, and a finding loaded from one encodes an empty `id` cell in the axi payload. Those records are not backfilled: re-running reconcile on their sources re-stamps every record.

**Reconcile-time narrative (Epic 18.2).** Two additive fields carry the originating review's context past reconciliation, so a downstream technical-debt-resolution consumer inherits the reviewer's reasoning instead of re-deriving it from raw `review.md` files:

- `justification` — the narrative section extracted from the finding's originating source `review.md`, matched **best-effort** by `FILE:LINE`. Fenced blocks inside that section are **quoted examples, not the reviewer's prose**, so each **terminated** fence — its ``` markers included — is replaced by the single line `[quoted example elided]`; follow `source_report` to read the quote itself. An unfenced JSON finding array that atcr reads as findings is elided the same way, and it bounds the excerpt like a fenced block. This scan reads the raw `review.md`, whereas the findings parser reads the reply with a leading `<think>` block removed, so for a reply that opens with such a block the elision and the parser can disagree about which lines are model output: the excerpt may elide a finding-shaped line the parser never read, or retain one it did. That costs excerpt quality only — the findings themselves come from the parser. The **anchor** half of the same disagreement is the durable one, and it is not excerpt quality: a `FILE:LINE` citation written inside a leading `<think>` block is a line the findings parser refused, so it must never be matched as the citation for a finding, or the model's discarded draft becomes the published `justification`'s provenance — persisted into the append-only local-debt store, where no later reconcile can replace it. `buildAnchorIndex` skips exactly those lines, per chunk segment the way the parser works per chunk, and an abandoned salvaged bin's lines are skipped whole (a bin listed in `salvaged_on_stop_chunks` is indexed, because its findings are parsed). The residual is the LEADING run alone, because that is the only run the parser refuses: a citation inside a block that sits after answer text is still indexed, and that is the same accepted loss the parser already accepts for such a block. An **unterminated** fence is the exception: its tail is rendered as ordinary prose rather than elided (unless the fence is a ```` ```json ```` block, which is the model's cut-off findings output and is elided like a terminated fence), and the excerpt always carries its fence marker (``` for a backtick fence, ~~~ for a tilde fence — the fence grammar is `isFenceMarker`/`fenceRun`/`closesFence` in internal/reconcile/justification.go), because that marker is the only remaining sign a quote was opened at all. The marker is guaranteed to be **present**, not guaranteed to be **leading** — atcr prepends it whenever the extracted block begins inside the released tail (a quoted body beginning with a list item or a heading is a genuine block start, so the walk stops below the opener), and when the block starts at or above the opener the reviewer's own fence marker is carried inline as ordinary excerpt text instead. So an excerpt drawn from an unterminated fence always **contains** its fence marker, and its absence does mean the excerpt is not released quote — but the converse does not hold: a bare ``` or ~~~ is not distinguishable from a reviewer who simply typed backticks or tildes, nor from the elision, which is why `source_report` is the authority. An excerpt that would consist of nothing but placeholders carries no reviewer content and is omitted entirely, exactly as an unmatched finding is. The literal is **not escaped** in retained prose, so a reviewer who writes it is passed through verbatim and is byte-indistinguishable from a real elision; a match is evidence, not proof — follow `source_report` for the authority. A placeholder that will not fit whole inside the excerpt's rune budget is dropped rather than cut in half, so a fragment of it never appears; the budget really is counted in runes, so non-ASCII prose buys the same excerpt length as ASCII. When the excerpt is truncated, the trailing `…` sits on its own line, so a cut landing on a placeholder can never fuse into it. It is distinct from `verification.notes`: `justification` is the reviewer's *original* explanation captured at reconcile time, whereas `verification.notes` is the *adversarial* stage's later skeptic/judge reasoning. Omitted when no `review.md` section references the finding's `FILE:LINE` (a match requires a line-level reference, so a bare "no issues" file mention never attaches a misleading narrative), and omitted when the source's `status.json` records an abandoned salvage — `salvaged` with no `salvaged_chunks` and no `salvaged_on_stop`, an unchunked reply whose content is promoted chain-of-thought the provider cut off on length, which the producer refuses whole, so it is not a narrative the excerpt could have come from. A stop-reason salvage is not omitted: its narratives are indexed like any other reply's, because the model finished that answer on the reasoning channel and its findings are parsed, so its `review.md` is their real provenance.
- `source_report` — the back-reference to that section: `{ "path": <review-dir-relative review.md path>, "line": <1-based anchor line>, "section": <nearest Markdown heading> }`, so a consumer can navigate to full detail without re-deriving the mapping. `path` is relative to the review directory (the same dir that holds `reconciled/findings.json`); `line` and `section` are omitted when absent.

```json
  "justification": "The handler calls jwt.Parse without jwt.Verify, so a forged token is accepted.",
  "source_report": { "path": "sources/host/review.md", "line": 42, "section": "Findings" }
```

Both are stamped **only** by `atcr reconcile` (never by the verify or debate paths), are `omitempty` — so a finding with no matched narrative stays byte-identical to pre-18.2 output — and ride `atcr-findings/v1` with no version bump per the additive-only policy below. The pair lands **only** in `reconciled/findings.json`; neither is ever written into the technical-debt README table's `Problem` cell, whose column structure Epic 18.1 freezes.

## Reserved fields in companion artifacts

The other v1 review artifacts carry reserved fields for the agentic stages on the same "parsed, not yet acted on" basis. Consumers must tolerate their presence and absence:

| Artifact | Field | 1.x value | Reserved for |
|----------|-------|-----------|--------------|
| `manifest.json` | `stages` (array) | `["review"]` — records the one stage that ran; `WriteManifest` normalizes nil to `["review"]` so the field is always present; readers MUST default an absent `stages` to `["review"]` for older manifests written before this field existed. **Active in 3.0:** `atcr verify` appends `"verify"` (idempotently). **Active in 6.0:** `atcr debate` appends `"debate"` (idempotently) | — |
| per-agent `status.json` | `turns`, `tool_calls`, `tool_bytes` | **Active:** present as possibly-zero integers for a `tools: true` agent (the tool-using reviewer loop shipped); absent for a single-shot agent | — |

## Companion artifact: `disagreements.json`

`reconciled/disagreements.json` is a deterministic projection over the merged
findings and the gray-zone sidecar — the disagreement-radar handoff queue Epic
6.0 consumes. It is versioned independently (`schemaVersion`) and documented in
[disagreement-radar.md](disagreement-radar.md), along with the
`atcr report --disagreements` view and the `report.md` radar section.

## Companion artifact: `suppressed.json`

`reconciled/suppressed.json` holds the findings an `.atcr/ignore.yaml` rule
matched on this run (see
[technical-debt.md](technical-debt.md#ignoring-false-positives-atcr-ignore)).
It is the same reconciled-stream record shape as `findings.json`, plus one
extra key: `suppressed_by`, the ignore rule that matched, carrying the rule's
`file`/`package`, `category`, `match` and `reason`. The key is set only on
suppressed records, so `findings.json` itself never carries it.

The file is written on every reconcile — `[]` when no rule matched — so an
absent file means "produced before this artifact existed", never "nothing was
suppressed". Suppressed findings leave the primary stream entirely: they are in
neither `findings.json` nor `findings.txt`, and `report.md` lists only their
count and the distinct rule reasons in its `## Suppressed Findings` footer.

## Evolution policy

The version header is in force from day one. **Evolution is additive-only within a major version:** new optional columns may be appended and new optional JSON fields may be added, but existing column positions, the severity enum, and the extraction regex never change under `v1`. Any breaking change increments the version (`atcr-findings/v2`), and the header gate guarantees old consumers reject it loudly rather than misparsing.

## v2 lossless stream (`findings.toon`)

v1 cannot carry some text. Its writer replaces `|` with `/` and line breaks with a space, so a bitwise OR, a regex alternation, a shell pipeline, or a multiline diff is changed on the way to disk. v2 changes nothing: every `|`, quote, backslash, comma, colon, `\n`, and `\r\n` survives, with no per-field length cap.

v2 is a per-source format only. There is no reconciled v2 shape: `reconciled/findings.txt` stays v1, and atcr's reconciled reader rejects a v2 header.

### File layout

The first non-blank line is the header `# atcr-findings/v2`. The rest of the file is one [go-axi](https://github.com/samestrin/go-axi) v0.4.0 document holding the findings, in one of two encodings:

- a TOON table named `findings` (what atcr writes), or
- the go-axi JSON envelope `{"axi_format":"json","axi_notice":"...","data":{"findings":[...]}}` (what the skill-driven host reviewer writes).

Each finding has the same 8 fields as a v1 per-source row, in lower case: `severity`, `file_line`, `problem`, `fix`, `category`, `est_minutes`, `evidence`, `reviewer`. `file_line` is `FILE:LINE`; a reader splits it at the last colon. `est_minutes` is an integer.

### TOON table

atcr writes the table with `goaxi.EncodeOrJSON`. This example is the exact output for two findings:

```
# atcr-findings/v2
findings[2]{severity,file_line,problem,fix,category,est_minutes,evidence,reviewer}:
  HIGH,"internal/fs/open.go:42",os.O_CREATE | os.O_WRONLY drops O_TRUNC,Use os.O_WRONLY | os.O_CREATE | os.O_TRUNC,correctness,10,"-f, _ := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)\n+f, _ := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)",bruce
  LOW,"cmd/main.go:7","log says \"done\" before the write","",style,5,"",bruce
```

With no findings the body is `findings[0]:`.

- **Delimiter:** the standard TOON comma. `|` is ordinary text.
- **Quoting:** the encoder quotes a field when TOON requires it, for example one that holds the delimiter, a colon, a quote, or a line break, and an empty field. Inside quotes it uses only TOON's five escapes: `\\ \" \n \r \t`.
- **`N`:** the header declares the exact row count. A reader rejects a table whose row count differs from `N`, so a file cut on a row boundary is an error, not a short read.
- **Columns:** a reader needs all 8 columns, in any order. It ignores any other column (see [v2 evolution](#v2-evolution)).

### JSON envelope

`goaxi.EncodeOrJSON` writes the envelope instead of the table only when TOON would lose data. Size never triggers it. The choice is made once for the whole document, so one field TOON cannot carry turns every row into the envelope. atcr's own findings are all text and integers, which TOON always carries, so in practice the envelope comes from the host reviewer, which writes it directly because plain JSON is easier to produce correctly than TOON indentation.

```
# atcr-findings/v2
{"axi_format":"json","axi_notice":"","data":{"findings":[{"severity":"HIGH","file_line":"scripts/release.sh:12","problem":"The pipeline returns the exit status of tee, not of the build","fix":"set -o pipefail\ngo build ./... | tee build.log","category":"correctness","est_minutes":10,"evidence":"go build ./... | tee build.log","reviewer":"host"}]}}
```

- **Routing:** a reader picks the envelope when the body, after leading whitespace, starts with the literal `{"axi_format`. It never routes on a bare `{` or `[`, because several TOON shapes start with `[`.
- **Required:** `axi_format` must be `"json"`, and the findings must be at `data.findings` (an empty array is a clean review). `axi_notice` is optional.
- **Keys:** every finding object must carry all 8 keys, spelled exactly in lower case. A missing or misspelled key is an error, never an empty field, and so is an extra key that differs from one of the 8 only in case. Any other key in a finding object is ignored, and so is any other key beside `axi_format`, `axi_notice`, and `data` (see [v2 evolution](#v2-evolution)), with two exceptions: a key that differs from one of those three, or from `findings` inside `data`, only in case is an error, and so is a top-level `findings` key.
- **Values:** `severity` must be `CRITICAL`, `HIGH`, `MEDIUM`, or `LOW` in upper case, and `file_line` and `reviewer` must not be empty. Anything else is an error, in the table form too. The reader does not check other values: a `null` value reads as empty text or 0, a number or boolean where text belongs is an error, and `est_minutes` must be an integer or a string holding one (a boolean, a fraction, or any other text is an error, in the table form too).
- **Nothing after it:** a second envelope, prose, or a code fence after the envelope is an error.

### What survives

v2 round-trips any text byte for byte, with one exception. `EncodeOrJSON` runs go-axi's sanitizer on both encodings, which strips control bytes other than tab, LF, and CR, `U+2028`/`U+2029`, Unicode format characters (category Cf), and invalid UTF-8. The Cf class covers, among others, the bidi controls (`U+202A`–`U+202E`, `U+2066`–`U+2069`, `U+200E`/`U+200F`, `U+061C`), the zero-width characters (`U+200B`–`U+200D`, `U+2060`, `U+FEFF`) and the tag characters (`U+E0001`, `U+E0020`–`U+E007F`), so model-written text cannot use a bidi control, a zero-width character or a tag character to reorder or hide content when a `findings.toon` file is shown in a terminal, editor or `git diff`. Other invisible characters outside category Cf still pass: the Hangul fillers (`U+3164`, `U+115F`, `U+1160`, `U+FFA0`), the braille blank (`U+2800`), the Khmer inherent vowels (`U+17B4`, `U+17B5`) and the variation selectors (`U+FE00`–`U+FE0F`) are letters, symbols or marks, not format characters, and reach the file unchanged. An ANSI escape sequence is not stripped as a unit: the ESC byte goes, and the printable rest of the sequence (`[31m`) stays. Files written by an older atcr are not rewritten. v2 has no per-field rune cap. The limits are on size: go-axi reads a TOON row of at most 8 MiB, and the pool rebuild in `atcr review --resume` reads a findings file of at most 32 MiB. The 500-rune cap in [AXI TOON encoding](#axi-toon-encoding-atcr-report---format-axi) belongs to `atcr report --format axi` only.

**Not the same as `--format axi`.** Both use TOON through go-axi, but they are separate surfaces. The v2 stream (`internal/stream`) is a per-source findings file on disk with a `file_line` column and a single `reviewer`. The `--format axi` report is a rendering of the reconciled findings for agents, with `file:line`, `reviewers`, and `confidence` columns. Do not parse one with rules written for the other.

### Dual write

atcr writes every per-source findings file twice, side by side: `findings.toon` (v2) and `findings.txt` (v1). This covers each `sources/pool/raw/agent/<agent>/` directory and the merged `sources/pool/` file, including a pool rebuilt by `atcr review --resume`. `findings.txt` is byte-identical to what atcr wrote before v2 existed. Both files are encoded before either is written, and `findings.toon` is written first, so a failed write never leaves a stale `findings.toon` beside a fresh `findings.txt`.

The skill-driven host reviewer (atcr v0.4.0 or later) writes only `sources/host/findings.toon`, as the JSON envelope. It writes no `findings.txt`.

### Which file atcr reads

Every atcr reader picks a directory's file with one rule: `findings.toon` when it is a regular file, else `findings.txt` when it is a regular file. A findings file that is a symlink, FIFO, device, or directory counts as absent, and atcr prints a warning on stderr when it skips one, because atcr never writes one. The readers that follow this rule are reconcile source discovery, the pool rebuild in `atcr review --resume`, `atcr history`, the audit capture, and `atcr benchmark` (both the case run and the repo-state reader). `atcr history`, the audit capture, and `atcr benchmark` read `sources/pool/findings.toon` first and fall back to `findings.txt` only when no regular-file `findings.toon` exists.

The choice is final. When atcr picks `findings.toon` and it does not parse, the reader reports an error; it never retries `findings.txt`, because that would hide a v2 writer bug behind lossy data. A file named `findings.toon` must carry the v2 header; a v1 header there is an error.

A `findings.txt`-only directory reads exactly as before, so review directories written by an older atcr, or by a third-party tool, still work.

The reverse does not hold. A tool that rewrites only `findings.txt` in a directory that already has a `findings.toon` (an older atcr resuming a newer review, or a hand edit) must delete that `findings.toon` too. Otherwise every reader keeps selecting the stale `findings.toon` and the rewrite is silently ignored.

### What reviewer models emit

Reviewer models do not write v2 files. Each persona prompt asks the model for one fenced `json` code block holding a JSON array of finding objects with 7 keys: `severity`, `file_line`, `problem`, `fix`, `category`, `est_minutes`, `evidence`. There is no `reviewer` key: the engine sets the reviewer from the agent name, and a model-supplied `reviewer` key is ignored. A clean review is the line `NO FINDINGS`. atcr parses the reply (`stream.ParseModelOutput`) and writes the result as both files above. A reply that OPENS with an inline `<think>...</think>` reasoning block has that block removed before it is parsed, and before the `NO FINDINGS` check, so a draft finding written inside it and then dropped is not counted. The removal is leading-only: a block that appears after the answer has started is left in place, because a finding whose own text quotes the tag is the commoner case. `review.md` always holds the raw reply, block included — the one way it can differ is that a line exactly equal to the engine's chunk-boundary delimiter is neutralised before the write, since that literal is engine-owned framing a model may never produce on a line of its own. A reply whose content the client salvaged from the model's reasoning — the provider returned no content, so the chain-of-thought was promoted into the content field — yields no findings at all when the provider ALSO stopped that reply on length, because what it carries is then a draft the model abandoned rather than an answer it committed to. A salvage on a stop reason is read differently: the model finished normally and its answer simply arrived on the reasoning channel, which is the ordinary shape for several reasoning deployments, so an unchunked reply of that shape is parsed as the real review it is rather than discarded. For a chunked review that refusal is per chunk: a refused chunk contributes nothing, while its sibling chunks' findings are kept. The chunked path does not pair the salvage marker with the truncation flag, because that flag is folded across every chunk of a persona and so cannot say which bin was cut off — pairing the two there would let one chunk's cutoff suppress a sibling's complete answer. It reads each bin's own stop reason instead: a bin that salvaged on a stop reason is parsed like any other chunk, and a salvaged bin with no stop reason recorded is refused. Where a salvaged chunk is counted depends on why the salvage happened. A stop-reason salvage stays `ok` and is scored like any other chunk, so it is counted in `unparseable_chunks` only when its answer is neither findings nor a clean review. A length-cutoff salvage — the model ran out of output budget mid-thought — also sets the truncation flag, so it fails over to the backup model. That refused chunk is counted in `unreviewed_chunks` only when the whole backup chain fails as well; when a backup succeeds, its reply replaces the refused one and the refused chunk is counted in neither bin. [Persona authoring → Output Format](personas-authoring.md) has the prompt text.

The parser also accepts what models commonly send instead:

- several fenced `json` blocks, as a chunked review produces; their findings are combined;
- a block cut off mid-object; every complete object before the cut is kept;
- a JSON array with no fence, a `{"findings":[...]}` wrapper, or a single finding object;
- `file` and `line` keys in place of `file_line`;
- `NO FINDINGS` with a trailing `.`, `:`, or `!`, inside a code fence, or an empty array `[]` or `{"findings":[]}`, all read as a clean review;
- legacy 7-column pipe rows, from a custom persona that still uses the v1 contract.

**JSON repair, as a last try.** Repair runs only inside a fenced ```` ```json ```` block, and only when strict decoding fails and element recovery cannot read the whole value. Such a value is run through a JSON repair step (`internal/jsonrepair`), then decoded strictly again. The repaired value is used only when it yields more findings than element recovery did. Repair fixes these common syntax slips: trailing commas, single-quoted strings, `//` and `/* */` comments, unquoted keys, and wrong, extra or missing closers after complete content. So a slip inside one finding no longer drops that finding and every finding after it. Repair never edits text inside a string literal. It fixes syntax only and never invents a value. It never closes an open string or an element cut off by end of input, so a reply cut off mid-finding still ends at its last complete finding. Each accepted repair adds 1 to `atcr_json_repaired_total{lane="findings"}` ([Metrics](metrics.md)). The counter carries no reply text, and `findings.json` carries no repair flag.

Repair does not run on:

- a JSON value outside a fence (a bare array or object in prose stays strict);
- `findings.toon` and `findings.json` read from disk;
- tool-call arguments (the model gets an "invalid arguments" result and retries);
- executor fix replies, debate rulings, or the `atcr doctor` `response_format` probe.

The skeptic verdict lane has its own repair step; [Verification](verification.md) describes it.

Anything inside another code fence is a quoted example and is never read: any `~~~` fence is a quote (only a ```` ``` ```` fence whose info word is `json` is read as output — `isJSONFence` requires backticks), and a ```` ``` ```` fence with any other info word is a quote. A fence closes only on a marker of its own character at least as long as its opener, so a ```` ```json ```` example quoted inside a ```` ```` ```` or `~~~` fence stays quoted. Two shapes are accepted limits of reading unfenced values: a finding the model restates outside its fenced block is counted twice, and a finding-shaped JSON example written in plain prose (outside any fence) is read as a finding. A third is an accepted limit of the leading-block removal above: a reply that opens with `<think>` and never closes it is read as reasoning end to end. The two ways that happens end differently. Closed with a variant spelling such as `</thinking>`, the reply is complete, so any finding after the block is lost and the reviewer is recorded `unparseable_response`. Cut off mid-thought, there is no finding after the block to lose, and the cut also sets the truncation flag, so the reviewer is failed over to its backup model rather than recorded `unparseable_response`.

An object with an unknown severity or no location is dropped. A reply that yields no findings and is not a clean review is recorded as `unparseable_response` in the agent's `status.json`. For a chunked review that flag means the persona has no parseable findings across all its chunks; `unparseable_chunks` counts the individual chunks whose content yielded no findings and was not a clean review (a `NO FINDINGS` or empty-array chunk is clean, not unparseable), so one garbled chunk beside a chunk with findings is counted there without marking the persona unparseable. `silent_chunks` counts the chunks (1 for an unchunked reviewer) whose clean review was a silent lane: a reviewer that declares thinking on answered `NO FINDINGS` in fewer than 50 output tokens on more than 10,000 input tokens, judged on each chunk's own tokens. It is the same condition as the silent-lane warning `atcr review` prints, the reviewer's outcome is still clean, and the persona is wholly silent when `silent_chunks` reaches `chunk_count`. A reply the client SALVAGED — no content at all, with the reasoning channel promoted into the content — says so however it is read: `salvaged` on the agent's `status.json`, `salvaged_chunks` naming which bins of a chunked persona salvaged, `salvaged_on_stop` (unchunked) and `salvaged_on_stop_chunks` (chunked, a subset of `salvaged_chunks`) marking the salvages whose provider stopped on a finish reason other than a length cutoff, and `salvaged_count` in the pool `summary.json` alongside a named console warning. Only an abandoned salvage is refused rather than parsed: one the provider cut off on length, or a chunked bin with no stop reason recorded (the clean siblings are still parsed). A stop-reason salvage is the model's finished answer arriving on the reasoning channel, so its findings are parsed, its narratives are indexed for `justification`, and a committed `NO FINDINGS` on that channel is a clean review rather than `unparseable_response`; prose on that channel that yields no findings is still `unparseable_response`. That is the findings lane's rule only: the verify, executor and debate lanes refuse a salvage of either kind, and no salvage is ever cached. Without those an entirely-lost reviewer was byte-identical to one that emitted garbled prose.

### v2 evolution

v2 follows the same rule as v1: evolution is additive-only within a major version. A newer atcr may add a column or key. A reader must require the 8 fields above and ignore any other one, which is what atcr's reader does, so an older atcr still reads a newer file. Renaming or removing one of the 8 fields, or changing its meaning, needs a new version (`atcr-findings/v3`).

### v1 deprecation policy

v1 is still written and is not deprecated for removal yet. atcr writes `findings.txt` beside every `findings.toon` it writes, byte-identical to its pre-v2 output, so an existing v1 consumer needs no change. A new consumer should read `findings.toon`. These consumers outside atcr still read v1 only and are the next to migrate: `llm_support_td_dedupe` and the `/reconcile-code-review` skill. v1 stays until they have moved. (`internal/report/legacy_pipe.go` is not a findings-file reader: it renders the deprecated `--format pipe` AXI output from reconciled findings.)
