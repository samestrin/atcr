# Tech Debt: 172 Webhook: bound child-reported auto-fix usage and finish the GitHub reference escape

- **Estimated time**: ~3 hours
- **Tasks/Components**: 2 task(s), 2 component
- **Depends on:** none
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 7b58e507abc768ce (internal/webhook/autofix.go:183), c2441ae37dcd1fc7 (internal/webhook/review.go:275), 829c8e98694ccccc (internal/webhook/review.go:275)
- **File scope:** internal/webhook/autofix.go, internal/webhook/autofix_test.go, internal/webhook/review.go, internal/webhook/review_test.go
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.

## Why

A hostile pull request can print an inflated `atcr-auto-fix-usage:` line and saturate the org's daily auto-fix token counter, and untrusted finding titles can still backlink issues (`GH-12`) or post bare URLs in PR comments.

## Current State

Written on 2026-12-01 from the rows, against atcr `origin/main` (0e003641); the refine checks it again. `chargeUsage` (`internal/webhook/autofix.go:~183`) charges the child-reported in/out tokens through `addCapped`, which stops integer overflow only; its comment records understatement as accepted risk and says nothing of overstatement. `neutralizeRefs` (`internal/webhook/review.go:262`) breaks `@` and `#<digits>` only, with `breakAllIssueRefs` for untrusted titles, and decides the trusted-label case from the previous byte (`!prevWord`, line 275).

## Proposed Solution

Clamp what one reported line may charge (or record overstatement as accepted risk with a pin test; the refine picks). Extend `neutralizeRefs` to `GH-<digits>` and bare URLs for untrusted text, and give the trusted label an explicit `owner/repo#<digits>` rule.

## Scope

### In Scope

The files in the File scope line.

### Out of Scope

`CHANGELOG.md`, `changelog.d/`, `docs/`, the technical-debt list and store, and any file outside the File scope.

## Tasks (canonical)

- **T1** — autofix: bound the child-reported usage before it is charged · `internal/webhook/autofix.go`, tests in `internal/webhook/autofix_test.go` · depends: none · tier: standard · success: failing-first test: a child whose last usage line is `tokens_in=2000000000 tokens_out=0` does not saturate the UTC-day counter (the charge is clamped to the job cap, or the day-long denial is pinned and documented in the `chargeUsage` comment as accepted risk), and an honest line still charges its exact amount. Row `7b58e507abc768ce`; never by weakening or deleting a test.
- **T2** — review: neutralize `GH-<digits>` and bare URLs in untrusted text, and make the trusted label's `owner/repo#N` rule explicit · `internal/webhook/review.go`, tests in `internal/webhook/review_test.go` · depends: none · tier: standard · success: failing-first tests: `TestGitHubEscape_NeutralizesMentionsAndIssueRefs` gains `GH-12`, `owner/repo#7` and an `https://` case that are broken in an untrusted title; a trusted label `acme/widget-#7` keeps its reference intact (no zero-width space inside it) and a repo name ending in `-` is covered; existing cases are unchanged. Rows `c2441ae37dcd1fc7`, `829c8e98694ccccc`; never by weakening or deleting a test.

## Acceptance Criteria

- [ ] AC1: T1's success criterion holds on `main`.
- [ ] AC2: T2's success criterion holds on `main`.
- [ ] `go test ./internal/webhook/`, `gofmt -s -l .` and `go vet ./...` are clean.

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.
