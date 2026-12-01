# Tech Debt: 173 Community-persona install rollback identity in `atcr init`

- **Estimated time**: ~3 hours
- **Tasks/Components**: 1 task(s), 1 component
- **Depends on:** none
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 446c452ee279f432 (cli/init.go:395), 9530cd0b80802757 (cli/init.go:429), 321902f8c333ab91 (cli/init.go:456), 5aec315905cd48c6 (cli/init.go:459)
- **File scope:** cli/init.go, cli/init_test.go, cli/init_symlink_test.go
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.

## Why

`installCommunityPersonas` rolls back its own writes by file identity (dev+inode plus mtime), which can match a reused inode and delete a foreign file; its "Known window" comment is wrong on Windows; an identity-load failure silently degrades the all-or-nothing rollback; and the eager-capture guard has no test.

## Current State

Written on 2026-12-01 from the rows, against atcr `origin/main` (0e003641); the refine checks it again. `cli/init.go` records paths after `InstallUnit` (~line 515) using `lstatIdentity` (~line 554), which returns `errIdentityUnavailable` and skips the path when the identity cannot be loaded; the "Known window" comment is at ~line 528. Row `b2f695a19db0d65e` (make `InstallUnit` return what it wrote) needs a signature change reaching `cli/personas.go`, which another open plan holds, so it stays open and is not in this epic.

## Proposed Solution

Record a content hash with the identity and require it at rollback; warn on `errOut` when an identity cannot be loaded (naming the path); correct the window comment; add a `sameFile = os.SameFile` seam with a test.

## Scope

### In Scope

The files in the File scope line.

### Out of Scope

`internal/personas/`, `cli/personas.go`, `CHANGELOG.md`, `docs/`, the technical-debt list and store, and any file outside the File scope.

## Tasks (canonical)

- **T1** — `installCommunityPersonas`/`lstatIdentity`: hash-checked rollback, a warning on an unreadable identity, a corrected window comment, a `sameFile` seam · `cli/init.go`, tests in `cli/init_test.go`, `cli/init_symlink_test.go` · depends: none · tier: standard · success: failing-first tests: a recorded file replaced by a different file with the same mtime and size-independent identity is not removed by rollback; an identity-load failure writes a warning naming the path on errOut; a test replacing the `sameFile` seam asserts it is called before `lstatIdentity` returns (deleting the guard fails it); the "Known window" comment ends the window at the identity load. Rows `446c452ee279f432`, `9530cd0b80802757`, `321902f8c333ab91`, `5aec315905cd48c6`; never by weakening or deleting a test.

## Acceptance Criteria

- [ ] AC1: T1's success criterion holds on `main`.
- [ ] `go test ./cli/ -run 'Init'`, `gofmt -s -l .` and `go vet ./...` are clean (`TestAXICitations` too, if any `cli/init.go` line above a pinned citation moves).

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.
