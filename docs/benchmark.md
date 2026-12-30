# Benchmark Suite

`atcr benchmark` is the standard-suite tooling that feeds the public **Model-Eval
Leaderboard** (Epic 10.0). A benchmark suite is a versioned, fixed set of diff
cases with planted defects; running the same suite across models yields
*comparable* scores, and only suite-sourced submissions are eligible for the
public board — so cherry-picked production runs cannot game it.

This page documents the in-repo tooling:

- the **suite-manifest contract** (`internal/benchmark`),
- `atcr benchmark verify` — validate a suite and print its reproducibility hash,
- `atcr benchmark run` — execute a suite through the review pipeline and write a scored run-result,
- `atcr benchmark export` — emit a suite-tagged public submission record from a run-result, gated on full-suite coverage,
- `atcr benchmark fit` — judge each persona + model pair of a run-result on call health (see [below](#atcr-benchmark-fit---in-run-resultjson)).

The full loop is **`run` → `export`**: `run` produces a run-result by reviewing
every case's diff and scoring the findings; `export` wraps that run-result in the
public submission envelope. The public board accepts only `source ==
"benchmark-suite"` submissions, so production runs cannot be passed off as suite
scores.

> **Suite content is bundled.** The curated `standard-v1` suite **content** lives
> in [`benchmarks/standard-v1/`](../benchmarks/standard-v1/) in this repo, ingested
> from [`alibaba/aacr-bench`](https://github.com/alibaba/aacr-bench) (Apache-2.0 —
> see [`benchmarks/standard-v1/NOTICE.md`](../benchmarks/standard-v1/NOTICE.md)).
> The tooling here operates against any suite directory that satisfies the contract
> below — including the in-repo `internal/benchmark/testdata/suite-valid` fixture.

> **There are two suite tiers, and `benchmark run` routes between them.** `benchmarks/repo-state-v1/` is a second tier whose cases are small repositories rather than diffs — see [`benchmarks/repo-state-v1/FORMAT.md`](../benchmarks/repo-state-v1/FORMAT.md). `atcr benchmark run` reads the `suite` field of `suite.json` and dispatches on it, so the same `--suite-path` invocation works for either tier. **Everything below describes `standard-v1`-shaped suites** unless it says otherwise; the differences are collected under [Running a `repo-state-v1` suite](#running-a-repo-state-v1-suite).
>
> `atcr benchmark verify` and `atcr benchmark export` route both tiers too. `verify` validates a `repo-state-v1` suite through the same two gates `benchmark run` applies at load, and prints no reproducibility hash for it — that hash is defined over a `standard-v1` manifest's diff bytes and has no `repo-state-v1` equivalent. `export` accepts a `repo-state-v1` run-result and can anchor it with `--suite-path`.

---

## Suite manifest contract

A suite is a directory containing a `suite.json` manifest plus the diff files it
references:

```
my-suite/
├── suite.json
├── case-01.diff
└── case-02.diff
```

```json
{
  "suite": "standard-v1",
  "suite_version": "1.0.0",
  "cases": [
    {
      "id": "case-01-nil-deref",
      "diff": "case-01.diff",
      "expected_categories": ["correctness"]
    },
    {
      "id": "case-02-sql-injection",
      "diff": "case-02.diff",
      "expected_categories": ["security", "correctness"]
    }
  ]
}
```

| Field | Type | Rules |
|-------|------|-------|
| `suite` | string | Required, non-empty. The suite identity. Must also be **publishable** — see below. |
| `suite_version` | string | Required, non-empty. Pins reproducibility; travels with every submission. Must also be **publishable** — see below. |
| `cases` | array | Required, at least one case. |
| `cases[].id` | string | Required, non-empty, **unique** within the suite. |
| `cases[].diff` | string | Required. Path **relative to** the suite directory; must not be absolute or escape the directory (`..` is rejected). The file must exist. |
| `cases[].expected_categories` | string[] | Required, at least one. The planted-defect categories a competent reviewer should surface. Matched case-insensitively against each finding's category by the scorer (see `benchmark run`). |

`internal/benchmark.Load(suitePath)` reads, validates, and confirms every diff
file exists — it returns an error rather than a half-valid suite.

#### Publishable identity

`suite` and `suite_version` are copied verbatim into the public submission envelope,
so "non-empty" is not sufficient on its own. `verify` and `run` apply three further
rules to each of them, and to every `cases[].id`:

| Rule | Rejected because | Example |
|------|------------------|---------|
| No control (Cc) or format (Cf) rune | The publication scrub leaves these alone, so an invisible or text-reordering rune survives into the published document | `"standard-v1"` with a pasted zero-width space (U+200B) |
| Must not be **empty once scrubbed** | The submission would publish `""` | `"admin@internal.host"` (an email-shaped token is removed whole) |
| Must not be **rewritten by the scrub** | The envelope would name a different suite than the manifest does | `"acme bench@corp"`, which scrubs to `"acme"` |

These are **not** `Manifest.Validate` rules, which only trim whitespace and check for
emptiness. `"acme bench@corp"` and a trailing-space `"standard-v1 "` both satisfy
`Validate` and both are still rejected here.

The check runs at **load time** in both `verify` and `run` — before `run` invokes a
single reviewer — because the same rules are enforced at `export`, and discovering an
unpublishable suite after a paid panel run costs the whole run. Each message names the
field to edit (`suite` or `suite_version`) and the **suite manifest** as the file to
edit it in: `suite_case_ids` and the envelope identity are verbatim copies of the
manifest, so editing a produced run-result would be the wrong action.

---

## `atcr benchmark verify --suite-path <dir>`

Validate a suite manifest and print its **reproducibility hash**. Read-only.

```bash
atcr benchmark verify --suite-path ./my-suite
```

```
suite "standard-v1" version "1.0.0": 2 cases, valid
reproducibility hash: 3f9a…<64 hex>
```

On the agent path (piped, an agent marker or `ATCR_FORMAT=axi`) it prints one
TOON document instead: `suite`, `suite_version`, `cases`, `valid` and
`reproducibility_hash` (for a `repo-state-v1` suite the explicit
`not defined for repo-state-v1 (standard-v1 only)`), then `help[]`. `--human`
keeps the two lines above.

The reproducibility hash is a deterministic SHA-256 over the suite's *content*:
the suite identity, each case's id + expected categories, and the **bytes** of
each diff file. It is **independent of case order** in the manifest (content, not
ordering, defines reproducibility) and **content-sensitive** (a single changed
diff byte changes the hash). Two people with the same suite version can confirm
they are running byte-identical cases by comparing hashes.

Behavior:
- Missing `suite.json`, malformed JSON, a failing validation rule, or a missing
  diff file → error, non-zero exit.
- A `suite`, `suite_version`, or `cases[].id` that is not **publishable** → error,
  non-zero exit. These are separate from `Validate`'s rules — see
  [Publishable identity](#publishable-identity) above. Without this, `verify` printed
  `valid` for a manifest `export` refuses.
- `--suite-path` is required.

---

## `atcr benchmark run --suite-path <dir> [--output <path>] [--checkpoint <path>] [--replicates <n>]`

Execute a suite through the **review pipeline** and write a scored run-result.

```bash
atcr benchmark run --suite-path ./my-suite --output run.json
atcr benchmark run --suite-path ./my-suite          # run-result to stdout
atcr benchmark run --suite-path ./my-suite --checkpoint run.ckpt.json   # resumable
atcr benchmark run --suite-path ./my-suite --replicates 3                # 3 runs per case
```

For each case, `run` ingests the case's diff through the same diff-file ingestion
path production uses (so the suite is scored on the exact payload the real pipeline
sees), fans out the project's configured reviewer roster against it, then scores
each reviewer's findings against the case's `expected_categories`. The roster and
provider settings are discovered from the project config the same way `atcr review`
discovers them.

### Scoring

Each reviewer's per-case findings are folded into the **single public reviewer
schema** (the same row shape `export` and `leaderboard export` emit):

| Field | Benchmark meaning |
|-------|-------------------|
| `corroboration_rate` | **Category recall** — the macro-average across cases of (distinct `expected_categories` the reviewer satisfied with ≥1 finding) ÷ (distinct expected categories). This is the headline benchmark metric. A finding satisfies an expected category when its own category is a member of that category's **equivalence family** — so a raised `style` satisfies an expected `maintainability`, because aacr-bench's single upstream "Maintainability and Readability" label spans both. The families are scorer-side only (no product category is merged) and are listed in `internal/benchmark/equivalence.go`. **The relation runs coarse-expected → fine-raised only and is *not* symmetric:** a raised `maintainability` does not satisfy an expected `style`, because a vague finding does not corroborate a specific planted defect. An expected category that has no family — any fine word, which a hand-authored `--suite-path` suite is free to plant — is scored by **exact match**, exactly as it was before families existed. |
| `findings_raised_avg` | Mean findings raised per case (volume/thoroughness). |
| `runs` | Number of cases scored. |
| `cost_per_corroborated_finding_usd` | Recorded cost ÷ findings whose category satisfied an expected one (the same equivalence relation `corroboration_rate` uses — the two never disagree about what counts as a match). **Omitted from the JSON entirely** when zero findings matched an expected category — the metric is undefined, not `0.0` (a paid-but-uncorroborated reviewer must not read identically to a genuinely free one). Present as `0.0` only when matched findings exist and the provider reports no usage cost. |
| `latency_p50_ms` | Median per-case latency over cases with reported usage (0 otherwise). |

> **`corroboration_rate` is repurposed as a recall proxy here.** In a production
> submission it means cross-reviewer corroboration; in a benchmark submission it
> carries category recall against the planted defects. The `source ==
> "benchmark-suite"` tag on the submission disambiguates the two. **Precision is
> deliberately not reported:** `expected_categories` is the planted-defect *subset*,
> not exhaustive ground truth, so a precision-vs-planted metric would penalize a
> reviewer for also surfacing legitimate non-planted issues. Category recall plus
> `findings_raised_avg` capture coverage and volume without that distortion.

Category matching is case-insensitive and whitespace-trimmed on both sides.

#### False alarms (an upper bound)

The run-result's `reviewer_false_alarms` array gives each reviewer's **unmatched
findings**: findings whose category satisfies no expected category of their case,
under the same equivalence relation `corroboration_rate` uses. It carries `cases`,
`findings`, `unmatched`, and `unmatched_per_case` (`unmatched` ÷ `cases`, the same
per-case denominator as `findings_raised_avg`).

**Its limit: it is an upper bound on false alarms, not a count of them.** For the
same reason precision is not reported, an unmatched finding may be a real defect the
suite never planted. A lower figure is fewer possible false alarms, but a thorough
reviewer that finds real extra issues scores higher here. To tell the two apart, a
person has to read a sample of the unmatched findings. Three more details:

- A finding with an empty category matches nothing, so it counts.
- In a case that plants no category, every finding counts.
- `unmatched` and the denominator of `cost_per_corroborated_finding_usd` cover the
  same findings: `findings` − `unmatched` is the number of matched findings.

The array is **run-result-only**: it is not carried into the `export` envelope, and
the public reviewer row is unchanged. Only the standard (category-scored) tier emits
it; a `repo-state-v1` run-result omits the key.

**Adjudicating the unmatched findings.** The run-result's `unmatched_findings` array
lists every finding behind those counts, so a person can judge "true positive the
matcher missed" against "real false alarm" without keeping the temporary review
directories. Each entry has `model`, `persona`, `case_id`, `index` (the finding's
1-based position among that reviewer's findings for the case, in pool order, rows the
parser could not align last), `category`, `file`, `line` and `message` (the PROBLEM
text, cut at 1000 characters; for an unalignable row, the raw row). A reviewer's
entries number exactly its `unmatched`. The key is omitted when nothing was unmatched.
It does not change scoring, the reproducibility hash, `unmatched_per_case` or the
public scorecard. The checkpoint's per-case `raised` list stays the cheap index for
choosing which cases to inspect, and the checkpoint now also stores these rows so a
resumed run reports the same array. A case replayed from a checkpoint written before
this field existed is listed in `unmatched_not_recorded`; its unmatched findings are
absent from `unmatched_findings`, so an empty result is not "none" for those cases.

### Reproducibility

`run` stamps `generated_at` from the wall clock, but the **scoring is
deterministic**: two runs over the same suite and the same transcript (reviewer
outputs, usage, and latency) produce byte-identical scored metrics. Set the same `generated_at` (e.g.
by reusing a captured run-result) to compare two runs field-for-field; otherwise,
a resumed run on a later day differs only in `generated_at`.

Behavior:
- Invalid suite (missing `suite.json`, failing validation, missing diff) → error.
- An unpublishable `suite`, `suite_version`, or `cases[].id` → error, raised at load
  **before any reviewer is invoked**. See
  [Publishable identity](#publishable-identity).
- A configured reviewer whose `model` or `persona` carries a control (Cc) or format
  (Cf) rune → error, also at load and also before any reviewer is invoked. The remedy
  is in the reviewer registry, so the error names the agent. The gate covers **both**
  roster lanes (`agents` and `serial_agents`), and the two identity fields have
  deliberately different reach:
  - **`model` is checked along each agent's transitive `fallback` chain.** A fallback
    model can serve a case in place of the primary, so a chain entry's model is
    genuinely published.
  - **`persona` is checked on the roster agent only**, never along the chain. Fanout
    reassigns each result to the PRIMARY slot name, so a fallback entry's own persona
    never reaches the envelope; walking the chain for it refused whole panels over
    strings that print nowhere. Where the roster agent declares no persona,
    the **agent name itself** stands in for it — and that name is what is checked.
- The same rule is applied again to the *realized* identity when the run-result is
  folded. That arm exists for the one source the load gate cannot see: a model id
  echoed back in the provider's own usage payload, which appears in no local file. It
  aborts the run rather than writing an artifact `export` would refuse permanently, so
  its message names the provider as the place to look. A checkpoint that already holds
  the offending identity can be **repaired in place**: the recorded value is the
  per-case `model` field in the checkpoint file, and a resume validates only the suite
  identity (`repro_hash`, `suite`, `suite_version`) plus the roster signature — which is
  built from the registry, not from the checkpoint — so correcting that string resumes
  for free. Discarding the checkpoint re-pays the whole suite and is the fallback when
  the file is otherwise unusable, not the remedy.
- A case whose entire roster fails to review → error (a case nothing reviewed is
  not scored as zero). Partial failures score the failed reviewers as recall 0 for
  that case.
- `--suite-path` is required. `--output` writes the JSON to a file (atomic, parents
  created) instead of stdout. Without `--output` stdout is the run-result JSON in
  every mode, piped or not; on the agent path (piped, an agent marker or
  `ATCR_FORMAT=axi`) `--output` prints a TOON receipt (`output`, `suite`,
  `suite_version`, `cases`, `reviewers`, `case_failures`, `help[]`) instead of
  nothing, with `ok: false` when a strict case-failure gate tripped.

### Resumability (`--checkpoint`)

A benchmark over a real suite is many cases × many reviewers of **paid** LLM work,
run serially. Because a single transient failure on case *N* (a total-roster case
failure, a network blip, a rate-limit) aborts the whole run, the completed,
already-paid-for work of cases `1..N-1` would otherwise be lost.

`--checkpoint <path>` makes the run **resumable**:

- After each case is scored — and *before* the next case begins — its scored outcome
  is durably written to the checkpoint file (an atomic temp-file + rename, so a
  process killed mid-suite leaves a checkpoint holding exactly the completed cases).
- Re-running the same suite with the same `--checkpoint` path **resumes** from the
  first unscored case: already-scored cases are replayed from the checkpoint (no
  re-execution, no further LLM cost) and only the remainder is executed.
- A resumed run produces a **byte-identical** run-result to an uninterrupted run over
  the same suite + transcript — the reproducibility contract holds across the resume
  boundary.
- Resume is guarded by **suite identity** and **roster identity**: the checkpoint
  records the suite's reproducibility hash (see `verify`), name, and version, plus the
  reviewer panel (each agent and its configured model). If the suite content changed,
  or the roster changed (a reviewer added/removed, or a model swapped), the run
  **fails closed** with a clear message (remove the checkpoint to start fresh) rather
  than silently mixing inconsistent work into a new run. The roster check is separate
  because the reproducibility hash covers only suite content, not the panel.
- **One exception, for checkpoints written before the serial lane existed.** The
  recorded roster covers both reviewer lanes and is stamped `roster_format` to say so.
  A checkpoint written before that stamp existed recorded the parallel lane alone, so
  comparing it against today's two-lane signature would report a panel change that
  never happened and send you to discard every already-paid completed case. So an
  **unstamped** checkpoint whose recorded roster equals the **parallel-lane-only**
  projection of your current config resumes across an **added serial reviewer** rather
  than failing closed, and its roster is **upgraded to the union form**.
  That upgrade is **written back only if the resumed run scores at least one further
  case** — the checkpoint is saved after a case executes, so a resume that replays
  every completed case, or aborts before the first one, leaves the legacy form on disk
  and takes this exception again next time. The exception is narrow by construction: a
  parallel reviewer whose model or persona drifted still mismatches, a stamped
  checkpoint never qualifies, and a checkpoint that records an empty roster is rejected
  outright because an empty roster proves nothing about the panel. The resulting
  run-result is not apples-to-apples for the reviewer that was added: the replayed
  cases were reviewed by the parallel lane alone, so the newly-added serial reviewer's
  coverage spans only the cases executed after the resume, and the run-result's
  per-reviewer coverage array names the cases each reviewer actually scored.

Checkpointing is **opt-in**: without `--checkpoint`, behavior is unchanged — a
total-roster case failure still aborts the run (a transient infrastructure failure
is never scored as a genuine missed defect).

### Replicates (`--replicates <n>`)

One run of a persona + model pair says little about whether the pair is healthy: the
same pair can finish one call and run to its token cap on the next. `--replicates <n>`
(default 1, at least 1) reviews every case `n` times.

- **Replicate 1 is the scored run.** It runs exactly as a run without the flag, and it
  alone feeds the reviewer rows, `reviewer_coverage` and the outcome tallies. So
  `benchmark export` of a `--replicates 3` run is **byte-identical** to the export of a
  run without the flag.
- **Replicates 2..n are fit-only.** Each makes a fresh call (diff-cache reads are
  bypassed for it, so it never replays replicate 1's reply) and is recorded only in the
  run-result's `reviewer_fit[]` array.
- `reviewer_fit[]` has one row per (reviewer, case, replicate), replicate 1 included:
  `{"model", "persona", "case_id", "replicate", "outcome", "findings", "tokens_out",
  "chunk_count", "silent_chunks", "timed_out"}`. `outcome` uses the outcome vocabulary
  below, and the reviewer was wholly silent on that replicate when `silent_chunks`
  reaches `chunk_count` (1 for an unchunked reviewer). The identity is the public,
  post-scrub one, so a row joins its `reviewer_coverage` row. The array is
  **run-result-only**: `benchmark export` does not publish it.
- With `--checkpoint`, every replicate is checkpointed as it completes, keyed by case
  index and replicate, and a resume re-pays for none of them. A checkpoint that records
  more replicates than the run asks for is refused with the `--replicates` value that
  keeps them. A checkpoint written before replicates existed resumes as replicate 1 of
  each case; it recorded no fit data, so its cases add no `reviewer_fit` rows, and a
  full replay of it produces the same run-result it did before.
- Each replicate is a full extra pass over the suite, so `--replicates 3` costs three
  times as much in calls. Above 20 replicates the command logs a
  `--replicates is above 20` warning and then runs as asked, so a typo such as
  `--replicates 500` is visible before the bill arrives. It does not hold three times the disk: a later replicate's
  review tree is removed from the run's temp work dir as soon as its fit rows are
  recorded (or its case run fails), so only one is kept at a time. The flag is `standard-v1` only: a `repo-state-v1` suite refuses
  `--replicates` above 1 before any reviewer runs.

### `atcr benchmark fit --in <run-result.json>`

Reads the run-result's `reviewer_fit[]` rows and prints one row per (persona, model)
pair: its calls, how many were truncated, unparseable, failed and timed out, its
silent chunks out of the chunks it reviewed, its findings and output tokens per
replicate (summed over the suite's cases), a verdict and the reason for it.

```bash
atcr benchmark run --suite-path ./my-suite --replicates 3 --output run-result.json
atcr benchmark fit --in run-result.json
```

On the agent path it prints TOON: one item per pair with `persona`, `model`,
`verdict`, `calls`, `truncated`, `unparseable`, `failed`, `timed_out`,
`silent_chunks`, `chunks`, `findings_per_replicate`, `tokens_out_per_replicate`
and `reasons` (the table's values; `reasons` is empty where the table prints `-`), then
`help[]`. `--human` keeps the table.

The verdict is **health-only**: findings are reported, never gated.

- **unfit** — any call was truncated, unparseable or failed (a timeout counts as a
  failure), or any call was silent on every chunk it reviewed (`silent_chunks`
  reaches `chunk_count`).
- **fit (warning)** — no call failed that way, but some chunks were silent beside a
  productive chunk.
- **fit** — every call was healthy.

The report is advisory and read-only: the exit code does not depend on the verdicts,
and nothing is repointed. A run-result with no `reviewer_fit` rows (written before
replicates existed) is refused, and so is a row whose outcome this binary does not
know, rather than read as a healthy call. A row with an empty or missing `outcome` is
refused the same way; a checkpoint written before the outcome field existed still
resumes, since only the fit report refuses it. The report also refuses a row no run could
have written: a negative count, more `silent_chunks` than `chunk_count`, a replicate
above the number of rows, or a persona or model holding a control or format character.

A replicate the pair has no row for prints as `-` in FINDINGS/REPLICATE and
TOKENS_OUT/REPLICATE, not as 0. A checkpoint written before replicates existed and
resumed with `--replicates N` records no row for replicate 1, so its findings read
`-,16`, not `0,16`.

### Checking a persona + model pair before repointing an agent

Run the fit check on a candidate pair **before** you point a live agent at it, not
after the agent starts running to its token cap in real reviews. The workflow is:

1. **Put the candidate pairs in an overlay roster.** In a scratch project directory,
   write `.atcr/registry.yaml` (see
   [Project registry overlay](registry.md#project-registry-overlay)) with one agent per
   pair: the persona and model you want to judge, plus the settings the live agent
   would use (`max_tokens`, `temperature`, `context_window_tokens`). List those agents,
   and only those, in that directory's `.atcr/config.yaml` roster. `benchmark run`
   reads `.atcr/` from the working directory, so run it from there.
2. **The overlay must omit `fallback:`.** A fallback that serves a case is scored
   under the backup's identity (the realized model, counted in `fallback_cases`), so
   a primary that failed would be reported through its backup and the verdict would be
   about the wrong pair. With no `fallback:`, a failed call stays a failed call of the
   pair you are judging.
3. **Check the agents answer at all:** `atcr doctor --agents <name>,<name>`.
4. **Run the `fit-v1` suite with replicates**, then read the report:

   ```bash
   # from the scratch directory; the suite ships in the atcr repository
   atcr benchmark run --suite-path <atcr-repo>/benchmarks/fit-v1 --replicates 3 \
     --checkpoint fit.checkpoint.json --output run-result.json
   atcr benchmark fit --in run-result.json
   ```

5. **Repoint only a pair that reads `fit` or `fit (warning)`.** An `unfit` pair
   says why in its reason column; check whether that was the model (truncation,
   unparseable output, silence) or the provider (an HTTP error) before you drop it.

**`fit-v1` is not for submission.** It is one large case (502,071 bytes, 112 files
of atcr's own history) that exists to make a reviewer split its payload into chunks.
Its one expected category is a placeholder the manifest format requires, so its
recall measures nothing: do not `benchmark export` a `fit-v1` run-result as a
leaderboard submission. Provenance is in
[`benchmarks/fit-v1/NOTICE.md`](../benchmarks/fit-v1/NOTICE.md).

**`fit-v1` needs `review_strategy: chunked`** in the scratch `.atcr/config.yaml`.
Under the default `bulk` strategy a 128k-window reviewer cannot hold the case, sheds
files, and every lane reads `incomplete`, which hides the fit signal; under `chunked`
it splits the case into at least 2 chunks. **`payload_byte_budget` must be at least
502,071**: the default of 524,288 is enough, and a lower budget truncates the case and
marks every lane `incomplete`. A scratch config for the run:

```yaml
# .atcr/config.yaml in the scratch project directory
agents: [candidate-a, candidate-b]
review_strategy: chunked
payload_byte_budget: 524288
```

#### Live validation, 2026-10-10 (atcr commit 23d0934)

The three pairs re-pointed on 2026-09-29 were re-run against `fit-v1` with
`--replicates 3` from an overlay roster with no `fallback:`. Each pair ran with a
declared `context_window_tokens` and `max_tokens` (window / output cap per call,
below), and `chunk_count` depends on the window: nemotron-3-super-120b's 131072
was pinned in the overlay roster rather than read from the provider's declared
window, so the case chunks as the CI chunking test
(`cli/benchmark_fit_suite_test.go`, a pinned 128k declared window) pins it. Each
verdict is stated against its 2026-09-29 verdict (`fit` and `fit (warning)` both
count as fit). The payloads differ between the two dates: the 2026-09-29 probes
reviewed `4c588b6b..c08f657c` (96 files); `fit-v1` is `4c588b6b..8576a42` without
Markdown (112 files). Every pair split the case into `chunk_count` 2 on every
replicate. The `silent_chunks` column is a count from the run, stated separately
from the verdict; the nemotron row's silent-chunk count was not recorded.

| Persona | Model | Window / max_tokens | Verdict | Findings per replicate | Tokens out per replicate | silent_chunks / chunk_count | vs 2026-09-29 |
|---------|-------|---------------------|---------|------------------------|--------------------------|-----------------------------|----------------|
| ronin | nemotron-3-super-120b | 131072 / 32768 | unfit (truncated 1/3) | 0, 3, 0 | 48376, 53539, 31906 | not recorded | matches (unfit) |
| ronin | minimax-m2.7 | 128000 / 32768 | fit | 7, 3, 2 | 18407, 17457, 8426 | 0 / 6 | matches: `fit (warning)` on 2026-09-29 (1 silent chunk), `fit` here; both count as fit |
| pace | gpt-oss-120b | 131072 / 32768 | fit | 7, 3, 9 | 3438, 3032, 3584 | 0 / 6 | matches (fit) |

ronin + nemotron-3-super-120b's `unfit` cause is truncation, not a provider error,
unparseable output or silence: replicate 1 of the three ran past the output cap
and its salvaged reply was refused, while replicates 2 and 3 completed and spent
53,539 and 31,906 output tokens on 3 and 0 findings. That replicate 1 spent more
output tokens (48,376) than a replicate that did not truncate is not a
contradiction: the `max_tokens` cap applies per call, and a chunked run makes one
call per chunk (`internal/fanout` builds one invocation per chunk slot, each
carrying the agent's resolved `max_tokens`), so a truncated replicate's token
total can reach the cap times its chunk count. ronin + minimax-m2.7's
per-replicate findings (7, 3, 2) are lower than the 2026-09-29 probes' (16, 16);
that is consistent with the payload difference above rather than a verdict
change. pace + gpt-oss-120b's 7 and 3 sit inside the 3–7 band the 2026-09-29
verdict accepted; the 9 exceeds that band, on the new payload, which carries 16
more files.

---

## Running a `repo-state-v1` suite

A `repo-state-v1` case is a small repository rather than a diff: a `base/` tree, a commit message, and a change applied on top. `atcr benchmark run --suite-path benchmarks/repo-state-v1` works exactly as it does for `standard-v1` — the command reads the manifest's `suite` field and dispatches. The case format itself is specified in [`benchmarks/repo-state-v1/FORMAT.md`](../benchmarks/repo-state-v1/FORMAT.md), which this implementation follows rather than redefines.

Five things differ from a `standard-v1` run.

**It reviews a real git range, not an ingested diff.** Each case is materialized into a git repository — the base tree as one commit, the change as a second commit carrying `commit-message.txt` verbatim — and reviewed over `base..head`. The diff ingestion path builds no `RangeBuilder`, and both the claim ledger and context-aware pre-fetching live there, so a tier meant to measure those features has to present a real range.

**Expected findings are located, and matched positionally.** A case declares `expected_findings[]` with a `file`, a line range, a per-finding `line_tolerance`, and an `outside_diff` flag. A reported finding matches when the file is equal, the line falls inside the tolerance window, and — for an `outside_diff: true` expectation — the cited line is not itself an added or removed line of the case's own diff. One report settles at most one expectation, so N reports of a single defect score as one hit.

A finding filed on the edited line that declares `sibling: <file>:<line>` in its `EVIDENCE` (the displaced-anchor marker a reviewer writes when it quotes an unchanged sibling arm) is matched at that sibling location instead of its own `FILE:LINE`; a finding without the marker, or with a malformed one, is matched at its `FILE:LINE` as before.

**Out-of-diff recall is reported separately**, in the run-result's `reviewer_positional_recall` array:

| Field | Meaning |
|---|---|
| `recall` | Matched expected findings ÷ all expected findings, micro-averaged over findings. |
| `outside_diff_recall` | The same, restricted to `outside_diff: true` findings — the metric this tier exists to produce. |
| `within_diff_recall` | The same, restricted to `outside_diff: false` findings. |

Each rate sits beside its numerator and denominator, and is **absent** rather than `0` when nothing was expected — an unmeasured rate must not read as a measured zero. The array does **not** reach the public submission envelope: `corroboration_rate` keeps its category-recall definition on every suite, and `scorecard.PublicRecord` is unchanged, so a benchmark-only column never appears on a production row that could not populate it.

> **The same definition is not the same population.** `corroboration_rate` scores the categories in the merged pool findings file (`findings.toon`, else `findings.txt`), which is written *after* the Epic 14.1 grounding gate. That gate is live on `repo-state-v1` and fails open on `standard-v1`, so a reviewer that found the planted out-of-diff defect and labelled it correctly still scores 0 for it here and 1 there — same formula, same denominator, different input set. Rather than fork a published metric by suite, each `reviewer_coverage[]` row carries `grounding_enabled`, so you can tell whether two rows are measuring the same thing before comparing them. A row is tagged `true` only when the gate was live for **every** case it scored.

> **Four shipped cases cannot be won today.** `archived-guard-misses-transfer`, `traversal-check-misses-thumbnails`, `page-size-cap-misses-orders` and `half-up-rounding-misses-credit` plant their defect in a *sibling* of the changed code: a second handler or a parallel code path that nothing in the change refers to. Context-aware pre-fetching finds code by reference, so it never shows the reviewer the sibling, and the grounding gate drops any finding on it. They exist to measure that gap for epic 35.16.12 (similarity retrieval). Until something can retrieve by resemblance, they contribute 4 unmatched findings to every reviewer's `outside_diff_recall` denominator. To compare against a run from before they were added (`suite_version` below 1.2.0), run the original four cases as their own suite. See [`benchmarks/repo-state-v1/SPOT-CHECK.md`](../benchmarks/repo-state-v1/SPOT-CHECK.md).

**`--checkpoint` is rejected, not ignored.** Resumable runs are implemented for the `standard-v1` diff path only. Accepting the flag silently would let you start a long run believing it was resumable and find out otherwise at the worst moment, so the command refuses it up front.

**A single case's infrastructure failure does not forfeit the run.** Because `--checkpoint` is refused for this tier, an abort on case *N* used to cost every paid case before it. Instead, a case that cannot have its work directory created (`work_dir`), be materialized (`materialize`), have its review payload built (`prepare`), execute its panel (`execute`), have its pool summary read back (`pool_summary`), or have its pool findings read back (`read_findings`) is recorded in the run-result's `case_failures[]` array — `{"case_id", "reason"}`, where the reason names the stage it died at — and the run continues with the next case.

A case in that array is **unmeasured**, not missed. It appears in no reviewer's `case_ids`, and adds nothing to any recall denominator, so recall over a 3-case suite with one failed case reads exactly as recall over the two that were scored. Scoring it as a zero instead would charge every reviewer for a defect they were never shown — a transient infrastructure failure recorded as a genuine missed defect, which is the one thing this tier's contract forbids. `suite_case_ids` still names the failed case, because that list is the denominator the shortfall is visible against.

**The exit contract is opt-in, not abandoned.** A partial run still exits 0 by default — it is a real measurement of the cases that ran — but three flags on `atcr benchmark run` restore or tighten that contract for callers that can only read an exit code (all three are `repo-state-v1` only, since `standard-v1`'s runner never populates `case_failures[]` and its old all-or-nothing contract was never changed):

- **`--fail-on-case-failure`** — exit non-zero when ANY case was lost to an infrastructure failure. The all-or-nothing contract, restored by name.
- **`--max-case-failures N`** — exit non-zero once MORE than *N* cases were lost. `-1` (default) means no ceiling; `0` is equivalent to `--fail-on-case-failure`. Set it to tolerate the occasional flaky provider while still failing a systemically broken run.
- **`--max-consecutive-case-failures N`** — ABORT the run once *N* consecutive cases have failed back to back, instead of paying for the rest of the suite. `0` (default) disables it. A scored case resets the count, so this stops a systemically broken provider — one bad key, a payload-size rejection — rather than the occasional flaky case.

The first two judge a run that has already been paid for in full — they change the **exit code**, not the artifact: the partial run-result is still written and still records which cases are missing. The third stops the bill mid-run. Passing both exit flags means either can fail the run.

**The same rule applies one level down, to a single reviewer.** A case can run fine for the rest of the panel while one reviewer's slot fails on it — a provider timeout, a transport error. That reviewer is not shown the case, so it is skipped from that row's score, covered set and outcome tally together, and the pair is recorded in the run-result's `slot_failures[]` array: `{"model", "persona", "case_id", "reason"}`, where the reason is `call_failed` or `call_timeout`, `call_status_unknown` for a status a newer producer wrote, or `unmeasured_salvaged_ok` for an **OK** slot that still provably contributed nothing — a **wholly** abandoned salvage (abandoned = salvaged without `salvaged_on_stop`, so wholly abandoned is an unchunked salvage without `salvaged_on_stop`, or salvaged bins outside `salvaged_on_stop_chunks` covering every bin: the client promoted an unfinished draft from the model's reasoning channel into the content, so every lane refuses it; a salvage the model finished on a stop reason keeps its findings and is measured) or a **think-suppressed** one (the strip removed the entire reply — an unchunked suppression, or `unparseable_chunks covering chunk_count` when the strip ate every bin). Both halves are PER-BIN: a **partially salvaged** chunked slot is not unmeasured, and neither is a **partially-suppressed** one — either way the clean bins landed real findings, so the row is scored. That is the same per-bin rule the `incomplete` outcome applies. The last of those is not a failed call, and it is recorded here precisely because it is `ok`: without the skip it was scored with an empty category projection as a genuine recall-0 miss while `outcome` called the same row `incomplete`, so the score and the label contradicted each other across the export boundary. The identity is the public, post-scrub one, so each record joins to the `reviewer_coverage` row it explains.

It is a **separate array from `case_failures[]` and cannot be folded into it**: a case-level failure means nobody was shown the case, while a slot-level one means the survivors were — so the two make opposite claims about the same case id, and export rejects a `case_failures` entry for a case any reviewer scored.

Both arrays are **run-result-only**. Neither is carried into the submission envelope, so a published shortfall states how much was skipped and never why.

A slot failure has two visible consequences, and both are deliberate:

- **The work dir is retained**, exactly as for a case failure. The review dirs hold each slot's `status.json`, which is the only record of why the slot died.
- **`benchmark export` rejects the run by default**, because that reviewer's row is short of the suite. The shortfall is labelled `unshown` rather than `missing` or `unmeasured`, and re-running will not help it — the case ran and the rest of the panel scored it, so what needs investigating is that one provider. An `unmeasured_ok` shortfall is the exception: the reviewer WAS shown the case and replied ok, but its reply contributed nothing (a salvaged or think-suppressed slot), so it is labelled `unmeasured_ok` — a re-run CAN sample differently for it, and the remedy is to declare `thinking: off` for the agent (or repoint it to a model that separates its answer from its reasoning), not to investigate the provider.

Under `--allow-partial-coverage` the row publishes, and the warning says what you are publishing: a slot-short row's `corroboration_rate` is averaged over only the cases that reviewer was shown, so it is **not penalised** for the ones it missed and is **not comparable** to a row scored over the full suite. It reads higher where the reviewer was shown some cases. Where it lost *every* slot it reads `0.00` — the floor, not an inflated figure — because the scorer has no case to average over. The rate alone cannot tell that row from one that was shown the whole suite and matched nothing, but the submission itself can: the all-slots-lost row is the only shape that pairs `corroboration_rate: 0` with `runs: 0` and an empty `"case_ids": []` — `runs` counts the cases the row scored and is always published, and a covered set is always an array rather than null (both pinned under the coverage-row properties above) — so a board that consults the covered set can distinguish the two without any schema change. What no consumer does today is consult it: rank on the rate alone and the two rows still read identically.

These failures still abort the whole run, and none of them is transient:

| Failure | Why it aborts |
|---|---|
| A total-roster failure still aborts (every reviewer failed on one case). | Recording it would make a whole-provider outage read on the run-result exactly like a local disk fault. |
| An **empty roster** (nothing usable configured, a roster rejected at prepare time, or every slot dropped at execution time). | Not a transient outage but a deterministic configuration defect: recorded per case it would repeat on every case and surface as "all cases failed", burying the real cause under the transient class. |
| An **unwinnable expectation** (a case citing a file or line its own head state does not have). | A suite-authoring defect: deterministic, identical on a re-run, and caught before the case costs anything. Continuing would score around a suite already known to be broken. |
| The **scored-twice identity guard** (two reviewer lanes realizing one `(model, persona)` both scoring the same case), and the post-scrub **identity-collision guard**. | Configuration or code bugs, not bad luck. Continuing would publish a knowingly double-counted score, or two rows under one public identity. |
| **Cancellation** (SIGINT/SIGTERM). | An operator interrupt is a decision, not a fault. An interrupted run must not become a publishable artifact whose missing cases look like infrastructure failures. |
| **Nothing scored at all.** | Nothing was measured, so there is no partial result to salvage. |
| The **`--max-consecutive-case-failures` abort** (the run stops once that many consecutive cases have failed back to back). | A deliberate operator cost brake, not a transient outage: the remaining cases were never run, so there is no bill to stop and no per-case fault to record. The run-result is not written on an abort — the already-recorded failures survive only in the abort error's per-reason tally and the per-case warn logs, not in `case_failures[]`. |
| A **host-level work-dir fault** (`ENOSPC`, `EDQUOT`, `EMFILE`/`ENFILE`, or `EROFS` while creating a case's work directory). | A property of the host, not of the case: every remaining case repeats the identical failing syscall, so recording each as its own bad luck writes one entry per case and still exits 0 while the host stays broken. |
| The **realized-identity printability guard** (a provider's usage payload supplied a model identity whose runes cannot survive publication). | Publishing would emit a public identity no consumer can join against, and a re-run on this tier re-pays the whole panel — so the guard fails the run before payment rather than letting export reject the finished artifact. |

When any case fails — or any single reviewer **slot** fails — the **work dir is retained** and its path is logged, exactly as it is on a hard failure: the whole panel's raw transcripts, the pool findings files and `summary.json` survive for inspection or manual rescoring. atcr scores `findings.toon` whenever it exists and never reads `findings.txt` beside it, so a manual rescore must edit `findings.toon`, or delete it so `findings.txt` is read. A slot failure retains the WHOLE run, not just the case that lost the slot: the failed slot's `status.json` lives inside that case's review directory, and the retained artifacts are kept together rather than partially reclaimed. On a large panel a single routine provider timeout — not an exceptional event on quota-limited primaries — is therefore enough to leave a full work dir behind.

**Retention turns on infrastructure loss, not on every shortfall.** A slot lost to a failed call, a timeout, or a status this build cannot read retains the work dir, because its `status.json` is the only record of why. A slot the call **SUCCEEDED** on but whose reply contributed nothing (`unmeasured_salvaged_ok`) does **not**: its cause is already fully described in the run-result, and a reviewer that habitually answers on its reasoning channel produces one on every run — so retaining for it would leave a full work dir behind per scheduled run with nothing left to diagnose. The trade is stated: deleting it also deletes the `status.json` that told a wholly salvaged slot (`salvaged_chunks`) from a think-suppressed one, which the run-result records under the one reason. Both have the same remedy, so the distinction is given up. Any other reason, including an empty one or one this build does not recognize, retains the work dir: a delete must not act on a reason nothing can read.

**That retention is unbounded, and reclaiming it is yours to do.** Nothing prunes, caps or expires a retained work dir, deliberately: it holds the only copy of a panel you already paid for, so the run will not delete it on your behalf. The trade is that a scheduled suite losing one case per run — or one slot per run, which on a large roster is the more common trigger — leaves one full work dir behind per run. The partial-run warning reports the size alongside the path so the growth is visible before the volume is:

```
WARN benchmark work dir retained after a partial run path=/tmp/atcr-repo-state-1234 failed_cases=1 failed_slots=0 unmeasured_slots=1 other_slot_failures=0 failed_reviewers=0 retained_dirs=3 retained_bytes=41231882
```

A failed run (one that exits non-zero, including a cancellation or a consecutive-failure abort) retains its work dir too, and its warning carries the same fields, so a monitor keyed on `retained_bytes` sees both arms:

```
WARN benchmark work dir retained after a failed run path=/tmp/atcr-repo-state-5678 failed_cases=2 failed_slots=0 unmeasured_slots=0 other_slot_failures=0 failed_reviewers=0 retained_dirs=4 retained_bytes=18204113
```

Watch `retained_bytes`, and once you have inspected or rescored a run, reclaim it with `rm -rf` on the path from that line. `retained_dirs` counts every retained `atcr-repo-state-*` work dir in the same temp directory, this one included, so growth across runs is visible on one line; it matches by name and reads no sizes. `failed_slots` is the number of **infrastructure**-failed reviewer slots (one reviewer failing 200 cases is 200), `failed_reviewers` is how many reviewers own at least one of them, and `unmeasured_slots` is the OK-but-worthless shortfall reported separately so a healthy panel is never labelled `failed_slots=N`. Any remaining recorded slot failure — an empty reason, or one this build does not recognize, such as one a newer producer wrote — is neither infrastructure nor unmeasured-ok and lands in `other_slot_failures` (which also retains the work dir), so the three counts add up to every slot failure recorded and an all-zero read still names its cause. A run that scores every case cleans up after itself, so only partial and failed runs accumulate.

`retained_bytes` is always a number, so you can build a numeric monitor on it — including under `--log-format json`, where it is a JSON number. When the size cannot be measured (the walk could not read the work dir's root, or the tree holds more than 200,000 entries, where the walk stops rather than delay exit), the key is **omitted** and a boolean says so in its place, rather than the key changing type:

```
WARN benchmark work dir retained after a partial run path=/tmp/atcr-repo-state-1234 failed_cases=1 failed_slots=0 unmeasured_slots=0 other_slot_failures=0 failed_reviewers=0 retained_dirs=3 retained_bytes_unmeasured=true
```

The dir is still retained and its path is still on the line; only the size is unknown. Treat `retained_bytes_unmeasured=true` as "go look" — an unmeasurable work dir is the one case where the growth figure cannot warn you.

At export, a recorded failure **explains** a coverage shortfall; it **does not excuse** one. `atcr benchmark export` still rejects a partial run by default, but names the failed case and its reason rather than telling you to re-run cases that never ran:

```
run-result run.json has reviewer row(s) scored over less than the full 3-case suite: claude-sonnet-4-6/bruce (2/3 cases, unmeasured case-02 (prepare)); on repo-state-v1 there is no per-case resume (--checkpoint is refused for this tier), so re-running re-pays the whole suite; weigh that against --allow-partial-coverage, which publishes the shortfall explicitly
```

The remedy is tier-aware because on `repo-state-v1` the generic one is false: with no `--checkpoint` there is no per-case re-run, and the only re-run on offer is the entire paid panel. On `standard-v1`, which does support resume, the message keeps the plain "re-run the missing or unmeasured cases" wording.

A row short for **slot** reasons reads differently again, and says so:

```
run-result run.json has reviewer row(s) scored over less than the full 3-case suite: claude-sonnet-4-6/bruce (2/3 cases, unshown case-02 (call_timeout)); ... Re-running will not help the `unshown` cases — those ran and the rest of the panel scored them; investigate the provider behind claude-sonnet-4-6/bruce instead
```

Both reason vocabularies are closed and fail-closed at that boundary. Export **rejects** a `case_failures` entry whose reason is not one the producer writes, whose case the suite does not declare, whose case some reviewer also scored, or which names the same case twice — and a `slot_failures` entry whose reason is not one the producer writes, whose case the suite does not declare, whose identity has no `reviewer_coverage` row, whose case **that same reviewer** also scored, or which names the same (reviewer, case) pair twice. The scored-and-failed check is per identity on the slot side, because a case another reviewer scored is exactly what a slot failure means.

What that proves is that an entry is **well-formed and internally consistent** — not that it is true. A hand-supplied run-result can still pair a valid reason with a real, unscored case id and have it accepted, which relabels a shortfall from *missing* to *unmeasured*, *unshown*, or *unmeasured_ok* in the export diagnostic. The gate's job is to keep the vocabulary closed and the artifact self-consistent; only the producer can vouch for whether a case or a slot actually failed.

> **The Epic 14.1 grounding gate stays ON for these runs, by design.** A finding whose cited file the patch never touched is dropped unless pre-fetching actually retrieved the cited span. That is the measurement rather than an obstacle to it: the tier's question is whether pre-fetching lets a genuine out-of-diff finding clear the shipped anti-hallucination gate. Turning the gate off for benchmark runs would hide exactly the thing being measured.

---

## `atcr benchmark export --in <run-result.json> [--output <path>]`

Emit a **suite-tagged** public submission record from a suite run-result.

```bash
atcr benchmark export --in run.json
atcr benchmark export --in run.json --output /tmp/submission.json
atcr benchmark export --in run.json --suite-path benchmarks/standard-v1
atcr benchmark export --in run.json --allow-partial-coverage
```

**Export refuses a run-result whose reviewer rows do not each cover the case list
the run-result declares.** Case difficulty varies enormously across the suite, so a
recall computed over one 8-case subset is not comparable to one computed over a
different 8 — publishing them side by side silently compares different
measurements. Since a run-result reports one
row per *realized* model (see [Realized-model attribution](#realized-model-attribution-and-coverage)),
a run that crossed a provider quota boundary mid-suite normally produces short rows,
and this is the routine case rather than an exotic one.

The rejection names each short row and its shortfall:

```
run-result run.json has reviewer row(s) scored over less than the full 17-case suite:
qwen3.8-max/brad (8/17 cases, missing case-09, case-10, case-11 and 6 more);
llm-large/brad (9/17 cases, missing case-01, case-02, case-03 and 5 more)
```

`--allow-partial-coverage` overrides it, warning on stderr instead of failing. As of
`submission_schema` 2 the override is **consumer-visible**: the submission envelope
carries `suite_case_ids` and each row's `reviewer_coverage.case_ids`, so a board
consumer can compare the two and see for itself that a row is short.

That makes a partial submission *honest*, not *comparable* — rows measured over
different subsets of the suite still cannot be ranked against each other, which is why
the gate continues to fail closed by default. Prefer re-running the missing cases.

A run-result that records **no** coverage at all — any file written before coverage
existed — is treated as *unmeasured* rather than short: export warns that it could not
be verified and proceeds, mirroring how a nil `out_of_vocabulary_rate` is read.

### What the coverage gate does and does not prove

The denominator the gate divides by is `suite_case_ids`, which comes from the same
run-result the gate is checking. On its own the check is therefore an
**internal-consistency** one: it proves every reviewer row covers the declared case
list. It does not, by itself, prove the declared list is the suite's — a caller who
truncates `suite_case_ids` and every row's `case_ids` to the same 8 of 17 cases
produces a file that passes every check and publishes as fully covered.

`--suite-path <dir>` closes that gap and is what promotes the gate to a real
suite-coverage guarantee: the run-result's `suite`/`suite_version` must match the
manifest, and its `suite_case_ids` must equal the manifest's case list exactly (both
directions — a missing id is a truncated denominator, an extra one is an inflated
one). It is optional because a run-result is portable and the suite tree may not be
on the exporting machine; pass it whenever the suite *is* available, and always for
anything headed to the public board.

```
run-result run.json declares an 8-case suite but the suite manifest at benchmarks/standard-v1
has 17, missing case-09, case-10, case-11 and 6 more; every reviewer row was therefore
scored against a shrunken denominator
```

With `--suite-path`, a run-result recording no coverage at all is an **error** rather
than an unmeasured warning: there is nothing to anchor, and the flag must not read as
a check that silently did nothing.

**Anchoring loads the whole manifest, size cap included.** A `repo-state-v1` suite is
anchored through the same loader `benchmark run` and `benchmark verify` use, so each
case's `change.diff` is subject to the same 10 MiB per-file cap even though anchoring
itself consults only the identity pair and the case ids. A suite carrying one case
whose diff exceeds the cap therefore cannot be anchored: export fails with that cap
error ("diff … is N bytes, exceeding the …-byte cap"), which names the case and is
diagnosable as a suite-size problem, not a corrupted run-result. Dropping the flag to
get past it is the documented escape, but it downgrades the gate to the weaker
internal-consistency check — make that trade deliberately, not as a workaround. (The
bundled suite's largest diff is two orders of magnitude under the cap; this matters
only for hand-built suites with very large case diffs.)

The output envelope is **distinct from the production `leaderboard export`** by
its `source`, `suite`, and `suite_version` fields — that is what lets the public
board accept suite submissions and reject production ones. The example below uses a
neutral `example-suite` with synthetic case ids; a real `standard-v1` submission's
ids are shaped like `bluewave-labs-checkmate-pr-2883` and disclose the org, repo,
and PR they name (see [`docs/scorecard.md`](scorecard.md)):

```json
{
  "submission_schema": 2,
  "atcr_version": "0.0.0",
  "submitted_at": "2026-06-24T12:00:00Z",
  "source": "benchmark-suite",
  "suite": "example-suite",
  "suite_version": "1.0.0",
  "reviewers": [
    {
      "model": "claude-sonnet-4-6",
      "persona": "bruce",
      "runs": 2,
      "findings_raised_avg": 10.5,
      "corroboration_rate": 0.6,
      "cost_per_corroborated_finding_usd": 0.006,
      "latency_p50_ms": 8900,
      "raised_denominator": 100
    }
  ],
  "suite_case_ids": ["case-01-nil-deref", "case-02-sql-injection"],
  "reviewer_coverage": [
    {
      "model": "claude-sonnet-4-6",
      "persona": "bruce",
      "case_ids": ["case-01-nil-deref", "case-02-sql-injection"],
      "grounding_enabled": false
    }
  ]
}
```

The `reviewers[]` rows reuse the **same public reviewer schema** as
`leaderboard export` (documented in [`docs/scorecard.md`](scorecard.md)), so the
public board renders one consistent set of columns for both submission sources.

#### Coverage in the envelope (`submission_schema` 2)

`suite_case_ids` and `reviewer_coverage` were added in `submission_schema` 2. They
exist so a consumer can tell a full run from a short one **without** the run-result
file: join a `reviewer_coverage` row to its `reviewers[]` row by `(model, persona)`,
then compare that row's `case_ids` against `suite_case_ids` as a SET. The row above
covers both declared cases; a row listing only `case-01-nil-deref` was scored over
half the suite and is not comparable to one that was not.

Five properties are worth knowing:

- **The coverage row is trimmed.** The run-result's richer `reviewer_coverage`
  entries also carry `outcomes` and `fallback_cases`. Those are run-level diagnostics
  and stay run-result-only — the public submission is allowlist-based. One qualifier
  survives the trim: `grounding_enabled`, which says whether the Epic 14.1 grounding
  gate was live for the row's run and therefore which population `corroboration_rate`
  was scored over (see [docs/scorecard.md](scorecard.md)). The sample above shows it
  `false`, the value a `standard-v1` run records with the gate failed open.
- **Absent means unmeasured, not empty.** Both keys are omitted entirely by a
  run-result that recorded no coverage (any file written before coverage existed).
  An absent key reads as "nobody measured"; it is never emitted as `null` or `[]`,
  which would claim a measurement of nothing.
- **A present `case_ids` is always an array.** Once `reviewer_coverage` is present,
  coverage *was* measured, so a row that covered nothing is `"case_ids": []` — never
  `null`. Consumers can decode the field as a list without a null branch.
- **The two keys are written together or not at all.** `atcr benchmark run` emits
  `suite_case_ids` and `reviewer_coverage` from the same accumulator, and
  `atcr benchmark export` rejects a run-result carrying either one without the
  other — so a consumer never reads coverage rows with no denominator to compare
  against, nor a denominator with no rows.
- **The envelope grows O(rows × cases).** Each `reviewer_coverage` row repeats its
  full covered-case list, so the document carries on the order of rows × cases id
  strings — a 500-case third-party suite with 10 reviewer rows yields roughly 5,500.
  Publishing each row's *missing* ids instead (typically far shorter for a near-full
  run) was considered and rejected: the covered-list shape is what the consumer-side
  contract — join on `(model, persona)`, covered set ⊆ `suite_case_ids` — is defined
  over, and `submission_schema` 2 ships that contract.

#### `atcr_version` is the scorer discriminator

`suite`, `suite_version`, and the reproducibility hash pin the **inputs** — the
cases, their planted categories, and the raw diff bytes. They say nothing about
how those inputs were **scored**, and the hash is deliberately blind to scorer
changes.

That gap is real. Epic 35.16.5 introduced benchmark-side equivalence-class
matching, so `corroboration_rate` and `cost_per_corroborated_finding_usd` mean
something different before and after it — for the *same* `standard-v1` `1.0.0`.
Two submissions can therefore carry identical suite identity and
non-comparable numbers.

**`atcr_version` is the only field that separates them, and it is
scoring-relevant for exactly this reason.** When comparing or aggregating
submissions:

- Treat `(suite, suite_version, atcr_version)` — not `(suite, suite_version)` —
  as the comparability key for any recall- or cost-derived metric.
- Do not aggregate `corroboration_rate` or
  `cost_per_corroborated_finding_usd` across differing `atcr_version` values
  without stating that the scorer changed between them.

A dedicated scoring/metric version in the envelope would say this more directly, but
`submission_schema` is a **shared** public contract — the same constant stamps the
production `leaderboard export` envelope — so adding a field is a schema-versioning
decision that costs a bump on both producers, not a documentation fix. (Schema 2 paid
that cost once, for coverage.) Until such a field exists, `atcr_version` carries the
meaning, and consumers must be told so — which is what this section does.

### The run-result contract

`export` reads a **run-result** file rather than your local scorecard — so a
production run can never be passed off as a suite submission. A run-result is:

The numbers below are internally consistent, and deliberately depict a run that
**breaches** the ceiling: the per-reviewer rows sum to `8` drifted of `20` findings,
which is exactly the `0.4` scalar, and one reviewer accounts for all of it. That is
precisely what `reviewer_vocabulary` is for — the scalar alone cannot say *which*
model drifted. Rows are in ascending `(model, persona)` order, the order the producer
emits and the order the documented positional join depends on.

```json
{
  "suite": "standard-v1",
  "suite_version": "1.0.0",
  "generated_at": "2026-06-24T12:00:00Z",
  "out_of_vocabulary_rate": 0.4,
  "reviewers": [ /* public reviewer rows */ ],
  "suite_case_ids": ["case-01-nil-deref", "case-02-sql-injection"],
  "reviewer_coverage": [
    {
      "model": "llm-large",
      "persona": "brad",
      "case_ids": ["case-02-sql-injection"],
      "outcomes": { "unknown": 1 },
      "fallback_cases": 1
    },
    {
      "model": "qwen3.8-max",
      "persona": "brad",
      "case_ids": ["case-01-nil-deref"],
      "outcomes": { "findings": 1 },
      "fallback_cases": 0
    }
  ],
  "reviewer_vocabulary": [
    {
      "model": "llm-large",
      "persona": "brad",
      "findings": 8,
      "drifted": 8,
      "rate": 1.0,
      "routing_values": 0
    },
    {
      "model": "qwen3.8-max",
      "persona": "brad",
      "findings": 12,
      "drifted": 0,
      "rate": 0.0,
      "routing_values": 0
    }
  ],
  "reviewer_false_alarms": [
    {
      "model": "llm-large",
      "persona": "brad",
      "cases": 1,
      "findings": 8,
      "unmatched": 8,
      "unmatched_per_case": 8.0
    },
    {
      "model": "qwen3.8-max",
      "persona": "brad",
      "cases": 1,
      "findings": 12,
      "unmatched": 9,
      "unmatched_per_case": 9.0
    }
  ]
}
```

`reviewer_vocabulary`, `out_of_vocabulary_rate`, `reviewer_false_alarms` and
`unmatched_findings` are **run-result-only** — they are not carried into the submission envelope.
`reviewer_false_alarms` is described under [False alarms](#false-alarms-an-upper-bound).

`suite_case_ids` and `reviewer_coverage` **are** carried, as of `submission_schema` 2,
but in trimmed form: the submission keeps `model`, `persona`, `case_ids`, and
`grounding_enabled`, and drops the `outcomes` tally and `fallback_cases` count shown
above. Those two remain run-result-only; `grounding_enabled` is the one retained
qualifier, pinned in [docs/scorecard.md](scorecard.md).

Every one of these keys is omitted entirely by a producer that did not measure it,
which is what lets export tell "unmeasured" apart from "short". For `suite_case_ids`
and `reviewer_coverage` that omission carries through to the submission envelope
unchanged; the two vocabulary keys and `reviewer_false_alarms` have no submission
counterpart at all, so they are absent from it in every case, measured or not.

`out_of_vocabulary_rate` is a **run-level diagnostic**, not a reviewer metric: the
share of the run's findings whose category is not a member of the closed reviewer
vocabulary. It answers "did the models actually use the categories they were
offered?", which no other field reveals — a reviewer that invents its own words
quietly zeroes its own recall, and the low score is indistinguishable from one that
simply found less. Five details matter when reading it:

- A run is guarded against a **ceiling of `0.05`**, and the ceiling is **inclusive** —
  a run sitting exactly on `0.05` trips the guard. Unlike the `0.20` it replaced, this
  number is **derived from measurement**: the V1 post-merge validation run measured
  `0.0100` (2 drifted findings of 201), and `0.05` keeps five times that headroom.
  `0.20` had been a deliberately loose provisional guard, giving room to the words
  `reconcile`'s merge table records as *meaning* a taxonomy member without *being* one
  (`bug`, `input`, `clarity`, …) — V1 emitted **zero** such words and **zero**
  separator/hyphenation variants, retiring that justification. It keeps real headroom
  rather than hugging `0.0100` because n = 1: only one valid run exists, so the
  metric's variance across runs and rosters is still unmeasured. The number moves one
  way — **tighten** it when a further valid run supports tightening, never loosen it
  because a run failed.

- **Read a breach as a parser question first.** Both of V1's residual drift findings
  were findings-*parser* artifacts — body text and bare integers landing in the
  category field — not models choosing words outside the taxonomy. On the only
  evidence available this metric is at least as much a parser-health proxy as a
  vocabulary-health one, so inspect the emitted words before rewriting a persona.

- The denominator is **findings, not distinct categories**, so one prolific
  in-vocabulary category cannot mask thirty drifted findings.
- It is **micro-averaged over the whole run**, not averaged per reviewer — and the
  denominator is only the findings that actually survived. On a *partial* roster
  failure (some reviewers errored, see Behavior above) the rate is computed from the
  survivors alone, and nothing in the payload states how many findings that was: a
  run where 8 of 10 reviewers failed on every case can publish a clean-looking rate
  drawn from two reviewers. Reconstruct the denominator from the `reviewers[]` rows
  as the sum of `findings_raised_avg × runs` before trusting a rate as
  representative.
- A finding with an **empty** category counts as drift. Otherwise the rate would
  improve when a reviewer stopped labelling entirely.
- **Rates from before the JSON output contract are not directly comparable.** A
  row the old pipe parser recorded as skipped (and so scored as empty-category
  drift) now parses with its real category, so drift can fall and recall can rise
  across that boundary with no change in the reviewer.
- The key is **absent** (not `0.0`) for a run that raised no findings at all, and
  for any run-result predating the field. Absent means *unmeasured*; an explicit
  `0.0` means *measured and clean*. Do not read one as the other.

It is deliberately **not** carried into the submission envelope: the public board
schema is the same allowlist production uses, and this is a benchmark-run
diagnostic.

`reviewer_vocabulary` breaks that same drift down **per reviewer**, and it exists
because a micro-averaged scalar cannot name the model that drifted — worse, it hides
it. A reviewer raising 12 findings that all drifted, pooled against a peer raising
300 clean ones, reports `0.038`: under the ceiling, no warning, run reads clean.
Tightening the ceiling raises the dilution such a row needs; it does not bound it,
because the ratio is set by the rest of the roster.

- Rows are **positionally aligned** with `reviewers[]` — entry *i* describes
  `reviewers[i]`, both sorted by the same `(model, persona)` key. Recall is
  deliberately not duplicated here; read it from the aligned row instead.
- `findings` and `drifted` are that reviewer's own denominator and numerator, and
  summing them across rows reproduces `out_of_vocabulary_rate` exactly. They are
  published alongside `rate` because a rate alone is unreadable at small n — `1/1`
  and `80/80` are both `1.00` and are not the same finding.
- `rate` is **absent** for a reviewer that raised nothing, on the same
  unmeasured-vs-clean rule the run-level key follows.
- `routing_values` counts findings labelled with a **routing** value (`other`,
  `out-of-scope`) rather than a descriptive category. It exists to expose the
  all-`other` blind spot: both routing values are taxonomy members, so a reviewer
  labelling everything `other` reports drift `0.0` — identical to a reviewer that
  categorized precisely — while conveying no categorical information. **`routing_values`
  equal to `findings`, alongside `rate` `0.0` and a `corroboration_rate` of `0.0` on
  the aligned row, is that signature.** Do not read a `0.0` drift as clean without
  checking it.

`atcr benchmark run` also warns on stderr, naming any reviewer whose own drift is at
or above `0.50` — a deliberately looser bar than the run-level ceiling, so the signal
stays rare enough to be read.

`atcr benchmark run --output <path>` produces a conforming run-result; you can also
supply one by hand. `export` reuses the run-result's `generated_at` as the
submission's `submitted_at`, so the same run-result always exports identically.
(`--out` remains a deprecated hidden alias for `--output`.)

Behavior:
- Missing/malformed run-result, or one missing `suite`/`suite_version` → error.
- Any reviewer row not covering the run-result's declared case list → error, unless
  `--allow-partial-coverage` is passed. A run-result with no coverage at all warns
  and proceeds (unmeasured, not short).
- `--suite-path <dir>` (optional) anchors that declared case list to the suite
  manifest: a mismatched `suite`/`suite_version`, a missing denominator, or a case
  list that differs from the manifest's in either direction → error. Without it the
  gate can only prove internal consistency.
- A malformed coverage payload → error: a reviewer row with no coverage row, a `runs`
  that disagrees with the row's covered case count, a repeated case id within a row,
  or a case id absent from the suite. None of these are producible by
  `atcr benchmark run`, so each means the file was assembled by hand.
- A duplicate `(model, persona)` identity → error, with two distinguishable causes:
  - Two rows carrying the **identical raw identity** are malformed outright — a
    reviewer identity has exactly one covered case set, so this is hand-assembly.
  - Two rows carrying **distinct raw identities that scrub to the same published
    identity** are hand-assembly *or* version skew, and the gate cannot tell which.
    The publication scrub iterates to a fixed point, so it collapses strictly more
    distinct raw values than the single-pass scrub an **older** `atcr`'s collision
    check ran under — a run-result that older `atcr` wrote correctly can fail here for
    that reason alone. This version's producer applies the same fixed point, so it
    rejects a genuine identity collision itself and can no longer emit such a file.
    Remedy: rename the ids so they stay distinct after scrubbing; re-running
    `atcr benchmark run` helps only for a hand-assembled file, since a real collision
    is refused by the run before any run-result is written. The rejection stands
    either way: two rows cannot share one published identity on the board.
- A reviewer `model`/`persona` carrying a **control (Cc) or format (Cf) rune** →
  error. The scrub is not a defense here: it provably leaves both categories alone, so
  an invisible rune (U+00AD, U+200B) or a bidi override (U+202E) would survive into the
  published envelope and misattribute a leaderboard row to a model that was never
  measured. Neither can the empty-once-scrubbed rule below reach it — the value is
  non-empty on both sides of the scrub. Hand-assembly only, but **not** for the reason
  the next bullet gives: `atcr benchmark run` rejects such an identity outright, at
  load for the configured roster and again at the fold for the realized one, so it
  cannot produce a file this rule rejects. `atcr leaderboard export` applies the same
  rule to the records it publishes.
- A reviewer `model`/`persona` that is non-empty in the file but **empty once scrubbed
  for publication** → error. The scrub is what the submission actually carries, so an
  identity that survives the file but not the scrub would publish as `""`. It removes
  path-, `~`-, email- and credential-shaped tokens and repeats until nothing more
  matches, so `anthropic/claude-3` survives while `bedrock@us-east-1/claude`,
  `proxy@lan/openai/gpt-4o` and `sk-abc/claude` do not. Also hand-assembly only:
  `atcr benchmark run` scrubs at the fold, and re-scrubbing is a no-op.
- `--in` is required. `--output` writes the JSON to a file (`0600`, parents
  created) instead of stdout. Without `--output` stdout is the submission JSON in
  every mode; on the agent path `--output` prints a TOON receipt (`output`,
  `suite`, `suite_version`, `submission_schema`, `reviewers`, `help[]`) instead
  of nothing.

---

## Realized-model attribution and coverage

A reviewer row is keyed by the model that **actually served** each case, not by the
lane it was configured under.

This matters because every quota-limited primary in the registry ships with a
cross-provider fallback *by design*, so a multi-hour suite run crossing a provider
quota boundary is arithmetic, not bad luck. When a lane fails over mid-suite, the
run emits **one row per realized `(model, persona)` pair**, each carrying only the
cases its model served — rather than crediting the whole suite to whichever model
happened to serve case 1.

The failover is not corruption; it is data about the backup model. Scoring it as
itself is what keeps both numbers honest, and `reviewer_coverage` is what makes the
resulting uneven coverage visible instead of silently incomparable.

**One exception, stated rather than hidden:** under `review_strategy: chunked` a
single case is split into bins, and a slot whose bins *partly* failed over produced
that case from two models. The merge keeps only one model id per slot, so such a case
cannot be attributed exactly. It is credited to the model that served most of its
successful bins (on a tie, a model some bin reached without failing over), the same
model production `atcr reconcile` credits, so one case never lands on different
models in the two. Exact attribution would need per-bin model ids carried through the
chunk merge.

### Reviewer outcomes

`reviewer_coverage[].outcomes` tallies what happened on each case, because a
zero-finding result is otherwise ambiguous — a reviewer that read the diff and
correctly found nothing, one that emitted prose no parser could use, and one whose
call failed all raise zero categories and score identically:

| Outcome | Meaning |
|---------|---------|
| `findings` | Raised at least one parseable finding. |
| `clean` | Reviewed successfully and emitted the `NO FINDINGS` sentinel (a trailing `.`, `:` or `!` and a surrounding code fence are accepted), an empty JSON array, or `{"findings":[]}`. Earlier versions accepted only the bare sentinel and counted every other shape as `unparseable`, so `clean` and `unparseable` tallies shift across that boundary. |
| `unparseable` | Returned content that parsed to zero findings and was not the sentinel. |
| `truncated` | Response cut off on `finish_reason: length`; whatever it raised is incomplete. |
| `incomplete` | The reviewer saw only a fraction of the diff, by any of the routes that cut it short — a chunked slot whose bins failed while it still reported ok, a payload shed to fit a byte budget (`files_dropped` names the shed entries by path; the shed is accounted per entry, so a path listed there can still be present via another occurrence of the same path in the diff), or a **wholly** salvaged reply whose content the client promoted from the model's reasoning channel. That last route is **whole-persona only, and the qualification is load-bearing**: a salvaged reply is `ok` with content, so no other signal catches it, and for a chunked persona the refusal is **per bin** — so a persona with one refused bin of eight beside seven that produced real findings is NOT `incomplete`. It keeps its `findings` classification (and its standing for trust-prior eligibility) and its refused bin is disclosed through `salvaged_chunks` instead; classifying it `incomplete` would drop a working lens's whole record over one bin. The whole-persona case is an unchunked salvage, or a `salvaged_chunks` set covering every bin. Only an **abandoned** salvage counts: a reply the model finished on a stop reason (`salvaged_on_stop`, or a bin in `salvaged_on_stop_chunks`) keeps its findings, so it is classified by them like any other reply. A `status.json` written before those keys existed reads every salvage as abandoned, and stored outcomes are not re-derived. |
| `ungrounded` | The reviewer raised findings and **every one** was discarded by the Epic 14.1 grounding gate for citing a `FILE:LINE` the patch does not contain (`dropped_by_grounding > 0` with nothing surviving). Distinct from `incomplete`, which is the input-side signal: this reviewer saw the whole diff and had its output filtered afterwards. Reachable only when the gate is live, so in practice only on `repo-state-v1` — the `standard-v1` diff path supplies no range and the gate fails open there. |
| `filtered` | The reviewer raised findings and **every one** was discarded by the configured `min_severity` floor (`dropped_by_min_severity > 0` with nothing surviving). `ungrounded`'s sibling, and the wider of the two: grounding is live only on `repo-state-v1`, while any registry agent on either tier can set a floor. |
| `failed` | The call never produced a reviewable response. **Tier-dependent by construction.** On `standard-v1` the `failed` tally counts those calls. On `repo-state-v1` a failed call is a *slot* failure instead: the reviewer is skipped from that row's score, covered set and outcome tally together (recording it in the tally while omitting it from the covered set would trip the export gate's runs/coverage tamper check), and the cause is recorded in `slot_failures[]`. A `repo-state-v1` outcome tally therefore never contains `failed` — its absence means "no reviewer call failed on this row", and the calls that did fail live in `slot_failures[]`. |
| `unknown` | No outcome was recorded — a checkpoint written before this field existed. |

Precedence when signals overlap is `failed > unparseable > truncated > incomplete >
findings > ungrounded > filtered > clean`: data-integrity signals outrank volume
signals, and a reviewer that kept even one finding is scored on what it kept. When a
row trips BOTH post-processing counters, `ungrounded` wins — it answers whether the
reviewer cited code the patch contains, which is what `repo-state-v1` exists to
measure, while the floor is an operator preference applied to whatever survived it.

> **`ungrounded` and `filtered` are newer than the other values.** The outcome
> vocabulary is fail-closed at the coverage trust boundary: an older `atcr` running
> `benchmark export` on a run-result carrying either one rejects the file as malformed
> rather than re-keying the tally (`cli/benchmark_coverage.go` validates every
> tally key through `ValidOutcome`, and re-running under that build cannot help,
> since an older producer writes only values it knows). A run-result written by
> this version cannot be exported by an older one. The checkpoint-resume boundary
> differs per value. `filtered` DOES cross it: `--checkpoint` is refused for
> `repo-state-v1`, so a checkpoint is written only on `standard-v1` — the tier
> whose registry agents can set a `min_severity` floor and produce `filtered` —
> and a checkpoint carrying it is rejected as corrupt (`ValidOutcome` at resume)
> by an older binary, forfeiting every paid case in that checkpoint. `ungrounded`,
> by contrast, never crosses the boundary: it cannot arise on `standard-v1`, whose
> diff path supplies no range and fails the gate open.

`unknown` is deliberately distinct from `clean`. A resumed run whose checkpoint
predates this field reports `unknown`, never "reviewed and found nothing" — the
honest report is that nobody knows. `fallback_cases` counts cases served by a
fallback model and is tracked separately, since a fallback-served case is
independently clean, unparseable, or failed.

---

## Privacy model

A benchmark submission carries the **same allowlist** as the production export
(`model`, `persona`, and the derived numeric metrics — no `run_id`, no paths, no
keys; see [`docs/scorecard.md` → Privacy Model](scorecard.md#privacy-model)) plus
the suite identity (`source`, `suite`, `suite_version`).

> **Anonymization happens at the producer, with an export-time backstop.** The
> run-result is expected to come from `atcr benchmark run`, whose scorer emits the
> public reviewer schema and re-scrubs each `model`/`persona` via
> `scorecard.ScrubPublicRecord` at source — that producer scrub is the primary
> guarantee, so do not rely on the backstop and do not hand-craft a run-result from
> un-anonymized data. As defense-in-depth, because `benchmark export` consumes a
> hand-suppliable run-result file, `BuildSubmission` re-scrubs the same fields
> again before emitting, so a non-conforming run-result cannot carry PII into a
> public submission. The `PublicRecord` allowlist remains the boundary; the numeric
> metrics are untouched.

---

## Related

- [`docs/scorecard.md`](scorecard.md) — the local scorecard store, the
  `leaderboard export` production submission, and the shared public reviewer
  schema + privacy model.
- [`benchmarks/standard-v1/`](../benchmarks/standard-v1/) — the curated
  `standard-v1` suite content bundled in this repo, with its attribution in
  [`NOTICE.md`](../benchmarks/standard-v1/NOTICE.md). Regenerate it with
  `go run ./cmd/ingest-alibaba-benchmark` — which refuses to rebuild over an
  already-published `suite_version` unless you pass `-force`.
