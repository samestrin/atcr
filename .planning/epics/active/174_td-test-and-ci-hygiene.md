# Tech Debt: 174 Test and CI hygiene: FIFO-swap hook close, changelog flag containment, BusyBox pin

- **Estimated time**: ~2 hours
- **Tasks/Components**: 3 task(s), 3 component
- **Depends on:** none
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 8b7070b23095d7e2 (internal/registry/persona_stamp_unix_test.go:168), 1fcac54c23291c17 (cmd/changelog/main.go:115), e3998d528c5fdcd3 (.github/workflows/ci.yml:172)
- **File scope:** internal/registry/persona_stamp_unix_test.go, cmd/changelog/main.go, cmd/changelog/main_test.go, .github/workflows/ci.yml
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.

## Why

Three independent small defects: a test hook that can double-close a channel and abort the whole test binary, a flag that accepts a path it later rejects, and a required CI step that depends on a live EOL Alpine repo.

## Current State

Written on 2026-12-01 from the rows, against atcr `origin/main` (0e003641); the refine checks it again. The tasks share no file, so they have no order.

## Proposed Solution

Wrap the `lstated` close in `sync.OnceFunc`; document or enforce containment in `pathList.Set`; pin a checksum-verified static busybox in the heavy-shard step.

## Scope

### In Scope

The files in the File scope line.

### Out of Scope

`CHANGELOG.md`, `changelog.d/`, `docs/`, other workflows, the technical-debt list and store, and any file outside the File scope.

## Tasks (canonical)

- **T1** — `swapToFIFOAfterLstat`: close `lstated` once · `internal/registry/persona_stamp_unix_test.go` · depends: none · tier: junior · success: the lstat hook closes via `sync.OnceFunc(func() { close(lstated) })`, and a test calling the hook twice fails one test rather than panicking the binary. Row `8b7070b23095d7e2`; never by weakening or deleting a test.
- **T2** — `pathList.Set`: reject (or document) a value outside the changelog dir · `cmd/changelog/main.go`, tests in `cmd/changelog/main_test.go` · depends: none · tier: junior · success: failing-first test: `--allow-consumed=/etc/added-x.md` is refused at the flag (or the flag's help and `Set` comment state that `releasedFragments` enforces containment, with a test pinning the downstream error); in-dir values still pass. Row `1fcac54c23291c17`; never by weakening or deleting a test.
- **T3** — heavy-shard BusyBox step: stop resolving `busybox-static` from the live Alpine repo · `.github/workflows/ci.yml` · depends: none · tier: standard · success: the step takes busybox from a digest-pinned supported image or a checksum-verified artifact and asserts the checksum (`sha256sum -c`), with no `apk add` from the live repo; the existing workflow tests (`go test ./cmd/changelog/ -run Workflow` and any ci.yml lint test) pass. Row `e3998d528c5fdcd3`; never by weakening or deleting a test.

## Acceptance Criteria

- [ ] AC1: T1's success criterion holds on `main`.
- [ ] AC2: T2's success criterion holds on `main`.
- [ ] AC3: T3's success criterion holds on `main`, and CI's heavy shard is green.
- [ ] `go test ./internal/registry/ ./cmd/changelog/`, `gofmt -s -l .` and `go vet ./...` are clean.

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.
