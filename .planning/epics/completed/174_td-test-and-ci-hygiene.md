# Tech Debt: 174 Test and CI hygiene: FIFO-swap hook close, changelog flag containment, BusyBox pin

- **Estimated time**: ~2 hours
- **Tasks/Components**: 3 task(s), 3 component
- **Depends on:** none
- **Vision fit**: 100% (13/13 tests) — 2026-12-01
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 8b7070b23095d7e2 (internal/registry/persona_stamp_unix_test.go:168), 1fcac54c23291c17 (cmd/changelog/main.go:115), e3998d528c5fdcd3 (.github/workflows/ci.yml:172)
- **File scope:** internal/registry/persona_stamp_unix_test.go, cmd/changelog/main.go, cmd/changelog/main_test.go, .github/workflows/ci.yml, internal/sandbox/docker_test.go
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.
- **Vision check**: not covered -- test, flag-help and CI-pin hygiene; neither the "aligns when" nor the "resisted when" line speaks to it (2026-12-01)

## Why

Three independent small defects: a test hook that can double-close a channel and abort the whole test binary, a flag that accepts a path it later rejects, and a required CI step that depends on a live EOL Alpine repo.

## Current State

Written on 2026-12-01 from the rows, against atcr `origin/main` (0e003641); the refine checks it again. The tasks share no file, so they have no order.

## Proposed Solution

Wrap the `lstated` close in `sync.OnceFunc`; document or enforce containment in `pathList.Set`; pin a checksum-verified static busybox in the heavy-shard step.

## Scope

### In Scope

The files in the File scope line (including `internal/sandbox/docker_test.go`, which pins the heavy-shard BusyBox step).

### Out of Scope

`CHANGELOG.md`, `changelog.d/`, `docs/`, other workflows, the technical-debt list and store, and any file outside the File scope.

## Tasks (canonical)

- **T1** — `swapToFIFOAfterLstat`: close `lstated` once · `internal/registry/persona_stamp_unix_test.go` · depends: none · tier: junior · success: the lstat hook closes via `sync.OnceFunc(func() { close(lstated) })`, and a test calling the hook twice fails one test rather than panicking the binary. Row `8b7070b23095d7e2`; never by weakening or deleting a test.
- **T2** — `pathList.Set` / `--allow-consumed` help: state that the value must name a fragment in `--dir` and that `releasedFragments` enforces containment · `cmd/changelog/main.go`, `cmd/changelog/main_test.go` · depends: none · tier: junior · success: the flag help and the `pathList`/`Set` comment say so; a test with `--allow-consumed=/etc/added-x.md` pins exit 1, the `not a fragment in this run` error and no writes or deletions; in-dir values still pass. Row `1fcac54c23291c17`; never by weakening or deleting a test.
- **T3** — heavy-shard BusyBox step: stop resolving `busybox-static` from the live Alpine repo, and update its pin test · `.github/workflows/ci.yml`, `internal/sandbox/docker_test.go` · depends: none · tier: senior · success: the step takes busybox from a digest-pinned supported image or a checksum-verified artifact and asserts the checksum (`sha256sum -c`), with no `apk add` from the live repo; `TestSeedCopyTars_HeavyShardProvisionsAlpineBusyBox` is updated in the same PR to pin that mechanism and reject live `apk add`, keeping its other guards (static BusyBox, digest or artifact pin, tar `--exclude`, provisioning before Run Tests, `ATCR_REQUIRE_BUSYBOX_TAR`, no `apt`); `go test ./internal/sandbox/ -run HeavyShardProvisions` passes. Row `e3998d528c5fdcd3`; never by weakening or deleting a test.

## Acceptance Criteria

- [x] AC1: T1's success criterion holds on `main`. _(verified 2026-12-01: internal/registry/persona_stamp_unix_test.go: lstatThenWait closes lstated via sync.OnceFunc; TestPersonaStamp_SwapHookSurvivesASecondLstat calls the hook twice under require.NotPanics, passes locally (atcr, 0e4f21b7))_
- [x] AC2: T2's success criterion holds on `main`. _(verified 2026-12-01: cmd/changelog/main.go:74 flag help and the pathList/Set comments say it; TestAssemble_AllowConsumedRefusesAPathOutsideDir (main_test.go:614) pins exit 1, 'not a fragment in this run' and no writes; in-dir tests still pass (atcr, 88a2b973))_
- [x] AC3: T3's success criterion holds on `main`, and CI's heavy shard is green. _(verified 2026-12-01: ci.yml heavy step downloads busybox-static-1.36.1-r31.apk, runs sha256sum -c, no apk add; docker_test.go:671 test pins it and passes; Go CI run 46755216074 on 9286ef10: Go Test shard (heavy) success, log shows 'busybox-static-1.36.1-r31.apk: OK' (atcr))_
- [x] `go test ./internal/registry/ ./cmd/changelog/ ./internal/sandbox/ -run HeavyShardProvisions`, `gofmt -s -l .` and `go vet ./...` are clean. _(verified 2026-12-01: ran 2026-12-01 on main 7c420a32: go test ./internal/registry/ ./cmd/changelog/ and -run HeavyShardProvisions ok, gofmt -s -l cmd internal empty; go vet is covered by Go Lint (success) on 9286ef10)_

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.

<!-- refine-epic:begin -->
## Refinements (2026-12-01)
### Auto-applied corrections (2)
- T3 tier `standard` is not a tier (`senior|junior|intern`); set to `senior` (CI supply-chain change, and it must keep a pinning test in another package green).
- Added the `Vision fit` header line.
### Items needing user confirmation (2)
- Q1 (T3): the test that pins the heavy-shard BusyBox step is `TestSeedCopyTars_HeavyShardProvisionsAlpineBusyBox` at `internal/sandbox/docker_test.go:671`, not a `cmd/changelog` test (`cmd/changelog/workflow_test.go` covers `changelog-check.yml` only). It requires `DefaultDockerConfig().Image+"@sha256:"` (`internal/sandbox/docker.go:66`, `alpine:3.20`) and the word `busybox-static` in the step, and forbids `apt`. T3 as written ("no `apk add`") fails it, and the file is outside `File scope`.
- Q2 (T2): `--allow-consumed=/etc/added-x.md` is already refused downstream by `releasedFragments` (`cmd/changelog/main.go:225-251`, "not a fragment in this run"), and `pathList`'s comment says so (`main.go:99-107`); `Set` has no access to the changelog dir (`main.go:73`, `:114`). "Reject (or document)" leaves the task's shape open.
### Advisory observations (1)
- `alpine:3.20` is already digest-pinned in `ci.yml:164`; the debt is that `apk add busybox-static` resolves at run time from the live repo of an EOL release.
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0
- Parallel width: longest chain 1 of 3 tasks; 3 can start at once. Removed edges: none
- Tasks: 3 (limit 7). Components: 3 (limit 3): internal/registry, cmd/changelog, .github
- Claims checked: 9. Discovery searches: lstated hook, pathList.Set/releasedFragments, ci.yml busybox step, busybox pin test
- Failure modes: none apply: test, flag-parsing and CI-pin changes only; no route, money, data or deploy path. Parallel exception checked: no file of the scope appears in plans 172/173 or any open PR (`gh pr list`).
- Fresh eyes: unavailable: fresh-eyes.py not present in the skill directory
- Vision fit: 100% (13/13)
<!-- refine-epic:end -->

<!-- refine-epic:begin -->
## Refinements (2026-12-01)
### Auto-applied corrections (2)
- Q1 (EST-10203 answer): File scope and In Scope widened to `internal/sandbox/docker_test.go`; T3 updates the CI step and its pin test together (`docker_test.go:671-722`); the wrong `cmd/changelog` Workflow test reference replaced.
- Q2 (EST-10203 answer): T2 is document-only plus a regression test pinning the downstream refusal (`main.go:225-251`).
### Items needing user confirmation (0)
### Advisory observations (0)
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0
- Parallel width: longest chain 1 of 3 tasks (T1); 3 can start at once. Removed edges: none
- Tasks: 3 (limit 7). Components: 3 (limit 3): internal, cmd, .github
- Claims checked: 12. Discovery searches: see first report
- Failure modes: none apply: test, flag-help and CI-pin changes only
- Fresh eyes: unavailable: fresh-eyes.py not present
- Vision fit: 100% (13/13)
<!-- refine-epic:end -->
