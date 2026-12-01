# Tech Debt: 172 Webhook: bound child-reported auto-fix usage and finish the GitHub reference escape

- **Estimated time**: ~3 hours
- **Tasks/Components**: 2 task(s), 2 component
- **Depends on:** none
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 7b58e507abc768ce (internal/webhook/autofix.go:183), c2441ae37dcd1fc7 (internal/webhook/review.go:275), 829c8e98694ccccc (internal/webhook/review.go:275)
- **File scope:** internal/webhook/autofix.go, internal/webhook/autofix_test.go, internal/webhook/review.go, internal/webhook/review_test.go, cli/webhook_test.go
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.
- **Vision check**: not covered -- hardening of the webhook's auto-fix usage accounting and GitHub reference escaping; neither the "aligns when" nor the "resisted when" line speaks to it (2026-12-01)

## Why

A hostile pull request can print an inflated `atcr-auto-fix-usage:` line and saturate the org's daily auto-fix token counter, and untrusted finding titles can still backlink issues (`GH-12`) or post bare URLs in PR comments.

## Current State

Written on 2026-12-01 from the rows, against atcr `origin/main` (0e003641); the refine checks it again. `chargeUsage` (`internal/webhook/autofix.go:~183`) charges the child-reported in/out tokens through `addCapped`, which stops integer overflow only; its comment records understatement as accepted risk and says nothing of overstatement. `neutralizeRefs` (`internal/webhook/review.go:262`) breaks `@` and `#<digits>` only, with `breakAllIssueRefs` for untrusted titles, and decides the trusted-label case from the previous byte (`!prevWord`, line 270).

## Proposed Solution

Clamp what one reported line may charge (or record overstatement as accepted risk with a pin test; the refine picks). Extend `neutralizeRefs` to `GH-<digits>` and bare URLs for untrusted text, and give the trusted label an explicit `owner/repo#<digits>` rule.

## Scope

### In Scope

The files in the File scope line.

### Out of Scope

`CHANGELOG.md`, `changelog.d/`, `docs/`, the technical-debt list and store, and any file outside the File scope.

## Tasks (canonical)

- **T1** — autofix: clamp the child-reported usage charge to `JobTokenCap` when one is set · `internal/webhook/autofix.go`, tests in `internal/webhook/autofix_test.go` and `cli/webhook_test.go` · depends: none · tier: senior · success: failing-first tests: with `JobTokenCap > 0`, a child whose usage line is `tokens_in=2000000000 tokens_out=0` is charged `min(total, JobTokenCap)` to the UTC-day counter while `ErrAutoFixJobTokenCap` is still returned from the original total; a report at or below the cap charges its exact amount; with `JobTokenCap == 0` and a daily cap, the full charge is kept and the resulting day-long denial is pinned in a test and in the `chargeUsage` comment as accepted overstatement risk. The expectations that pin full over-cap charging (`autofix_test.go:439-449`, `cli/webhook_test.go:746-766` and related config comments) are updated deliberately, never deleted or weakened. Row `7b58e507abc768ce`.
- **T2** — review: neutralize `GH-<digits>`, `www.` words and bare URLs in untrusted text, and make the trusted label's `owner/repo#N` rule explicit · `internal/webhook/review.go`, tests in `internal/webhook/review_test.go` · depends: none · tier: junior · success: failing-first tests: `TestGitHubEscape_NeutralizesMentionsAndIssueRefs` gains `GH-12`, `owner/repo#7`, an `https://` case (a raw-escaper defense-in-depth case: production never feeds it, `plainTitle` turns slash-containing words into `[path]` first) and a scheme-less `www.evil.example` case, all broken in an untrusted title; a `summarize`-level test shows `https://x/y` becomes `[path]` and `www.evil.example` arrives broken; a trusted label `acme/widget-#7` keeps its reference intact (no zero-width space inside it) and a repo name ending in `-` is covered; existing cases are unchanged. Rows `c2441ae37dcd1fc7`, `829c8e98694ccccc`; never by weakening or deleting a test.

## Acceptance Criteria

- [x] AC1: T1's success criterion holds on `main`. _(verified 2026-12-01: `chargeUsage` clamps the charge to `JobTokenCap` at `internal/webhook/autofix.go:198-215` while the cap check still uses the full total; `TestAutoFixRunner_InflatedUsageIsClampedToJobTokenCap` (`autofix_test.go:459`, 2000000000 in, charged 1000, `ErrAutoFixJobTokenCap` returned); `TestAutoFixRunner_JobAtTokenCapPasses` (`:474`, exact charge); `TestAutoFixRunner_InflatedUsageWithoutJobCapDeniesTheDay` (`:500`, pins the no-cap risk, also in the `chargeUsage` comment); the old pins updated, not deleted (`autofix_test.go:449`, `cli/webhook_test.go:759`). Go CI run 46766311229 on 995a42a3 green; all tests run against the real code, with a stub child process.)_
- [x] AC2: T2's success criterion holds on `main`. _(verified 2026-12-01: `TestGitHubEscape_NeutralizesMentionsAndIssueRefs` (`review_test.go:357`) has `GH-12`, `owner/repo#7`, `https://evil.x/y` and `www.evil.example`; `TestSummarize_GitHubNeutralizesURLsAndGHRefsInTitles` (`:444`) shows `https://x/y` as `[path]` and `www.evil.example` broken; `TestGitHubEscape_LabelKeepsOwnerRepoRef` (`:404`) keeps `acme/widget-#7` and `acme/widget_-#7` intact via `endsOwnerRepo` (`review.go`). Go CI run 46766311229 green.)_
- [x] `go test ./internal/webhook/`, `gofmt -s -l .` and `go vet ./...` are clean. _(verified 2026-12-01: run on main 995a42a3: `go test ./internal/webhook/` ok, `gofmt -s -l .` empty, `go vet ./...` exit 0; Go CI green incl. Go Lint)_

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.

<!-- refine-epic:begin -->
## Refinements (2026-12-01)
### Auto-applied corrections (4)
- Header `Tasks/Components` said 2 components; both files are in `internal/webhook`, so 1.
- `!prevWord` is at `internal/webhook/review.go:270`, not 275 (single match).
- T1 `tier: standard` is not a valid tier; set `senior` (token accounting and a security bound).
- T2 `tier: standard` set to `junior` (fully specified local change).
### Items needing user confirmation (2)
- Q1 (T1): clamp or accept risk, and what happens when `JobTokenCap` is 0. `chargeUsage` can only clamp to `JobTokenCap` (`autofix.go:205`); `cli/webhook.go:210` turns accounting on with only `DailyTokenCap` set, where there is no job cap to clamp to. The plan leaves the choice open ("the refine picks"), which changes what gets built.
- Q2 (T2): bare URLs. `plainTitle` (`review.go:204-207`) already replaces every word holding `/` or `\` (so `https://x` and `owner/repo#7`) with `[path]` before `githubEscapeTitle` runs. The only residual autolink shape is a scheme-less `www.evil.example`, which GitHub also links. An `https://` case in `TestGitHubEscape_NeutralizesMentionsAndIssueRefs` would test `neutralizeRefs` on input it never receives in production.
### Advisory observations (2)
- `owner/repo#7` is already pinned for titles (`review_test.go:370`); T2's new work is `GH-<digits>`, the `acme/widget-#7` trusted-label case (today `#` after `-` is broken, `review.go:270-277`) and Q2.
- Failure modes: none beyond Q1/Q2 (no new route; input forms of references covered by T2).
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0 touching `internal/webhook`
- Parallel width: longest chain 1 of 2 tasks; 2 can start at once. Removed edges: none
- Parallel exception (step 0): File scope compared with active plans 173 and 174 (no overlap), open Epic 165.2.1 (cli only) and every open PR (none touches `internal/webhook`). Holds.
- Tasks: 2 (limit 7). Components: 1 (limit 3): internal/webhook
- Claims checked: 9. Discovery searches: chargeUsage/addCapped, neutralizeRefs/githubEscape*, plainTitle, cli/webhook.go token caps
- Fresh eyes: skipped, not run for a two-task debt plan
- Vision fit: no VISION.md check run
<!-- refine-epic:end -->

<!-- refine-epic:begin -->
## Refinements (2026-12-01, answers)
### Auto-applied corrections (1)
- Q2 (EST-10202 answer, auto-apply): T2 keeps the raw `https://` unit case, adds scheme-less `www.` neutralization for untrusted text, and adds a production-path test through `plainTitle`; the criterion no longer claims the `https://` case exercises production input.
### Items needing user confirmation (1)
- Q1 (T1): clamp to `JobTokenCap` when set (still returning `ErrAutoFixJobTokenCap`), accept the day-long denial as pinned risk when it is 0. This widens File scope to `cli/webhook_test.go` and changes pinned full-over-cap accounting; the owner decides.
### Advisory observations (0)
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0
- Parallel width: longest chain 1 of 2 tasks; 2 can start at once. Removed edges: none
- Tasks: 2 (limit 7). Components: 1 (limit 3): internal/webhook
- Claims checked: 3. Discovery searches: none new
- Failure modes: none apply beyond Q1
- Fresh eyes: unavailable: skipped
- Vision fit: no VISION.md check run
<!-- refine-epic:end -->

<!-- refine-epic:begin -->
## Refinements (2026-12-01, owner answer)
### Auto-applied corrections (1)
- Q1 (owner answer on card d250ca69, option "clamp when capped"): T1 clamps to `JobTokenCap` when set, pins accepted risk when it is 0, and the File scope now includes `cli/webhook_test.go`.
### Items needing user confirmation (0)
### Advisory observations (0)
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0
- Parallel width: longest chain 1 of 2 tasks; 2 can start at once. Removed edges: none
- Scope widening re-checked: `cli/webhook_test.go` is in no other active plan; no open PR touches it or `internal/webhook` (re-checked).
- Tasks: 2 (limit 7). Components: 2 (limit 3): internal/webhook, cli
- Claims checked: 2. Discovery searches: none new
- Failure modes: none apply beyond the clamp itself
- Fresh eyes: unavailable: skipped
- Vision fit: no VISION.md check run
<!-- refine-epic:end -->
