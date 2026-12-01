# Tech Debt: 173 Community-persona install rollback identity in `atcr init`

- **Estimated time**: ~3 hours
- **Tasks/Components**: 1 task(s), 1 component
- **Depends on:** none
- **Vision fit**: 100% (16/16 tests) — 2026-12-01
- **Source:** technical-debt rows (atcr debt store technical-debt/store): 446c452ee279f432 (cli/init.go:395), 9530cd0b80802757 (cli/init.go:429), 321902f8c333ab91 (cli/init.go:456), 5aec315905cd48c6 (cli/init.go:459)
- **File scope:** cli/init.go, cli/init_test.go, cli/init_symlink_test.go
- **Runs in parallel:** yes. On 2026-12-01, no file in the scope was in another open epic or open PR.
- **Vision check**: not covered -- an internal rollback-safety fix in `atcr init` (content hash with file identity); neither the "aligns when" nor the "resisted when" line speaks to it (2026-12-01)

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

- **T1** — `installCommunityPersonasReport`/`lstatIdentity`: record a content hash of each regular file with its identity and require both at rollback; warn on `errOut` when an identity cannot be loaded; correct the "Known window" comment; add a `sameFile = os.SameFile` seam used by both `lstatIdentity` and the rollback · `cli/init.go`, tests in `cli/init_test.go`, `cli/init_symlink_test.go` · depends: none · tier: senior · success: failing-first tests: a recorded file overwritten in place with different bytes and its mtime restored (`os.Chtimes`; same dev+inode, same mtime, different content) is not removed by rollback, while an untouched recorded file still is; an `errIdentityUnavailable` (or unreadable-for-hash) result writes a warning naming the path on errOut, and a binding-only persona with no `.md` (a plain not-exist) writes no warning; a test replacing the `sameFile` seam asserts it is called before `lstatIdentity` returns (deleting the guard fails it); the "Known window" comment ends the window at the identity load and hash, not at InstallUnit's return. Rows `446c452ee279f432`, `9530cd0b80802757`, `321902f8c333ab91`, `5aec315905cd48c6`; never by weakening or deleting a test.

## Acceptance Criteria

- [x] AC1: T1's success criterion holds on `main`. _(verified 2026-12-01: cli/init_test.go `TestInstallCommunityPersonas_RollbackSparesInPlaceRewriteWithSameMtime` (os.Chtimes rewrite not removed; untouched files still removed by the existing rollback tests), `TestInstallCommunityPersonas_WarnsWhenIdentityUnavailable` (warning names the path; binding-only persona's missing .md is no warning, one warning total), `TestLstatIdentity_LoadsIdentityBeforeReturn` (sameFile seam), the "Known window" comment at cli/init.go ends at identity load and hash; PR #1041, Go CI green on 9139ea58)_
- [x] `go test ./cli/ -run 'Init'`, `gofmt -s -l .` and `go vet ./...` are clean (`TestAXICitations` too, if any `cli/init.go` line above a pinned citation moves). _(verified 2026-12-01: Go CI green on 9139ea58 (Go Test shard cli-1/cli-2, Go Lint, which runs gofmt and vet); the init.go:83 citation pin moved to :84 in `cli/docs_audit_test.go` and `docs/axi-audit.md` in the same PR)_

## Repo rules

- No task weakens or deletes a test.
- No edit to `CHANGELOG.md` or the technical-debt list in this epic's PRs; `close-epic` writes the store.
- CI must be green; run targeted tests locally first.

<!-- refine-epic:begin -->
## Refinements (2026-12-01)
### Auto-applied corrections (4)
- Added the `- **Vision fit**` header line (step 7c).
- T1 `tier: standard` is not a tier (`epic-checks --width` refuses it: expected senior, junior, intern). Set `senior`: rollback deletes files, so a wrong match destroys foreign data (data integrity).
- T1's first criterion ("same mtime and size-independent identity") could not be turned into a test. Reworded to the case the plan's Why names, a reused inode: same dev+inode and mtime, different content. The existing `TestInstallCommunityPersonas_RollbackSparesSwappedFileWithSameMtime` (`cli/init_test.go:1709`) only covers a different inode, so the hash is what the new test proves.
- T1 now says the warning fires only on `errIdentityUnavailable` or a hash read failure, never on a plain not-exist: `cli/init.go:532` loops over the `.md` path that a binding-only persona does not have, so an unconditional warning would fire on every one.
### Items needing user confirmation (0)
### Advisory observations (3)
- Still true on `origin/main` (0e003641): `cli/init.go` rollback (`:487`) uses `os.SameFile` plus mtime only; `lstatIdentity` (`:554`) returns `errIdentityUnavailable` and the caller (`:533`) drops the path silently; the "Known window" comment is at `:528`; the only identity tests are `TestLstatIdentity_CapturesIdentityAtCallTime` and the swap test above, neither of which covers the `os.SameFile(info, info)` guard on Linux. `git log` shows no commit touching `cli/init.go` since the plan was written (last: e959a061, 4a9a0331).
- T1 has four outcomes, over the "two independent outcomes" guideline, but all sit in one function in one file. Splitting would force a chain on shared logic, so it stays one task. The hash read must only run on a regular file (`info.Mode().IsRegular()`); a symlink at the path is not hashed (follows the link) and takes the unavailable-identity warning path. `cli/init_symlink_test.go` is the place to pin it.
- `docs/axi-audit.md:39` and `cli/docs_audit_test.go:2947` pin `cli/init.go:83`; all T1 edits are below line 428, so it does not move. Run `TestAXICitations` anyway.
### Verification context
- Code repo: atcr at 0e003641. Plan written: 2026-12-01. Commits reviewed since: 0
- Parallel width: single task, nothing to chain. Removed edges: none
- Parallel exception checked 2026-12-01: File scope (`cli/init.go`, `cli/init_test.go`, `cli/init_symlink_test.go`) appears in no other `.planning/epics/active/` plan task line (172, 174, nor the planning repo's 165.x, 36.3 that only mentions `init` in prose), in no open Paperclip epic's tasks (165.2.1 T3-T6 touch benchmark/github/debt/docs), and in no open PR (#1038, #1037, #1034, #955, #910, #816).
- Tasks: 1 (limit 7). Components: 1 (limit 3): cli
- Claims checked: 9. Discovery searches: `lstatIdentity`, `errIdentityUnavailable`, `os.SameFile`, `Known window`, `init.go:` citations
- Failure modes: none apply: no network route, login, money or deploy; local file rollback only, covered above (symlink, not-exist)
- Fresh eyes: unavailable: LITELLM_MASTER_KEY is not set
- Vision fit: 100% (16/16): no "aligns when" clause applies to an internal rollback fix, and no "resisted when" clause is triggered
<!-- refine-epic:end -->
