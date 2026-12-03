# Release Process

How `atcr` binaries are versioned, tagged, built, and published.

> **Status:** This document is built up across Sprint 21.0. The
> **Versioning & Tagging Convention** below is the decided foundation; the
> release-cutting procedure (what triggers a release, who cuts one, and the
> exact commands) is documented in later sections added by Task 04.

## Versioning & Tagging Convention

### The convention

A release is cut by pushing a **bare `vX.Y.Z` git tag** — no prefix, no
suffix (e.g. `v0.1.0`, not `release/v0.1.0` or `atcr-v0.1.0`).

App release tags use **standard, independent semantic versioning starting at
`v0.1.0`**, decoupled from the epic/sprint numbers that head
[`CHANGELOG.md`](../CHANGELOG.md).

| Release                              | Git tag  |
|--------------------------------------|----------|
| First tagged release (Sprint 34.0)   | `v0.1.0` |
| Subsequent patch / minor (pre-1.0)   | `v0.1.1` / `v0.2.0` / … |

**Why not epic-number-as-semver (the previous convention):** earlier drafts of
this doc mapped each tag onto the matching `CHANGELOG.md` heading (`## [20.1.0]`
→ `v20.1.0`), an "epic-number-as-semver" scheme. That is now **invalid for a
tagged release**: as of Sprint 34.0 the `atcr` command tree is an importable Go
module (`github.com/samestrin/atcr/cli`, consumed by the private
`atcr-enterprise` repo). Under Go semantic-import versioning, any tag with a
**major version ≥ 2** (`v20.1.0`, `v33.2.0`, …) requires a matching `/vN` suffix
on the module path — which `github.com/samestrin/atcr` does not have — so such a
tag cannot be `require`d by another module (`go` rejects it). The tag series
therefore restarts at `v0.1.0` and stays in the import-compatible `v0.x` / `v1.x`
range. Reaching `v2.0.0` later would require adding a `/v2` module-path suffix
repo-wide — a deliberate, separate decision, not an automatic bump.

The epic/sprint headings from before `v0.1.0` (`## [1.0.0]` … `## [33.2.0]`) are
kept verbatim in [`CHANGELOG-history.md`](../CHANGELOG-history.md) as the
historical **development** changelog; they were never git tags. Since 2026-10-11,
`CHANGELOG.md` has one `## [X.Y.Z]` section per release tag, plus `## [Unreleased]`.
Since epic 85.0, changes not yet tagged are not listed under `## [Unreleased]`:
each PR adds its own fragment file under [`changelog.d/`](../changelog.d/), and
cutting a release assembles the fragments into the new tag's section (step 2 of
[Cutting a Release](#cutting-a-release)). `## [Unreleased]` keeps only a pointer
line to `changelog.d/`.

### Forward-only — no retroactive backfill

**No git tag was ever cut** against any of the 20+ historical changelog entries
(`git tag -l 'v*'` returned nothing before `v0.1.0`). The convention is
**forward-only**: the tag series starts fresh at `v0.1.0` (Sprint 34.0), and the
past epic-numbered changelog entries are **not** retroactively tagged. There is
intentionally no `v1.0.0 … v33.2.0` backfill.

### Disjoint from the `reconcile/vX.Y.Z` module namespace

Bare `vX.Y.Z` is free to use as the `atcr` **app** release namespace because
Epic 8.0 deliberately reserved a *separate* namespace for the standalone
`./reconcile` module. [`.github/workflows/reconcile-module.yml`](../.github/workflows/reconcile-module.yml)
scopes its release gate to `reconcile/v*` tags specifically so that app tags
never fire it (lines 14-16):

```yaml
      # Scoped to the module's release-tag convention so ATCR app tags (e.g.
      # v1.2.3) do NOT trigger this release gate. Only reconcile/vX.Y.Z fires it.
      - 'reconcile/v*'
```

The two namespaces are provably disjoint: no tag can match both `v*` and
`reconcile/v*`. An `atcr` app release (`v0.1.0`) triggers only the app release
workflow; a module release (`reconcile/v1.2.3`) triggers only the module gate.

goreleaser does not know about the namespaces: left alone it takes the newest tag
of *any* namespace as the current tag, so a `reconcile/v0.12.0` tag newer than
`v0.4.0` made a snapshot binary report `atcr version reconcile/v0.12.0` and would
have built the `v0.5.0` GitHub notes from `reconcile/v0.12.0`, dropping every
change in between. [`.goreleaser.yaml`](../.goreleaser.yaml) therefore sets
`git: ignore_tags: ["reconcile/*"]`, so both the current and the previous tag come
from the app's `v*` series. Keep that entry when adding another tag namespace.

### Build-time stamping contract (implemented by Task 02)

A single pushed tag stamps **two independent version variables** at link time
via goreleaser `-ldflags`. This section only *declares* the contract; the
`.goreleaser.yaml` that fulfills it is added in Task 02.

| Variable | Location | Value stamped from the tag `vX.Y.Z` | Rationale |
|----------|----------|--------------------------------------|-----------|
| `github.com/samestrin/atcr/cli.version` | [`cli/version.go`](../cli/version.go) | **`vX.Y.Z`** (v-prefixed) | `atcr --version` / `atcr version` reports `vX.Y.Z`, matching a `go install github.com/samestrin/atcr/cmd/atcr@vX.Y.Z` build. (The `version` var moved from package `main` in `cmd/atcr` into the importable `cli` package in Sprint 34.0 Task 03; the `-ldflags -X` target moved with it.) |
| `github.com/samestrin/atcr/internal/version.Version` | [`internal/version/version.go`](../internal/version/version.go) | **`X.Y.Z`** (v-stripped) | The public leaderboard submission envelope (Epic 10.0) reports the bare `X.Y.Z` form; it currently defaults to the neutral `"0.0.0"` placeholder. |

Both targets **agree on the numeric `X.Y.Z`** portion of the tag — the leading
`v` prefix is the only permitted difference between them. A tag of `v0.1.0`
therefore yields `cli.version = v0.1.0` and `internal/version.Version =
0.1.0`.

## Stability Promise (1.x)

Starting at `v1.0.0`, the documented compatibility surface of `atcr` is the
inventory in [`docs/stable-surface.md`](stable-surface.md): every command,
flag, config key, `ATCR_*` environment variable, and persona name. That file
is generated from the code and enforced by a drift test
(`cli/stable_surface_test.go` fails CI when the code and the inventory
differ), so it always reflects what a release actually ships.

**What 1.x promises:** no breaking change to anything in the inventory —
renaming or removing a command, flag, config key, environment variable, or
persona, or changing a flag's type or meaning — without a deprecation release
first. A deprecation release keeps the old name working as a deprecated alias
that warns once per run, and only a later release may remove it. Users'
configs and scripts keep working across every 1.x upgrade.

**What 1.x does not promise:**

- Output wording. Human-readable and report text may change between releases;
  do not parse prose output in scripts. Structured output (JSON flags) is
  covered by the inventory where it is documented as stable.
- Internal seams and tuning switches, even though they appear in the
  inventory: `ATCR_CATALOG_URL` and `ATCR_CATALOG_SNAPSHOT` (test seams),
  `ATCR_TIER4_INDEX_MAX_FILES` and `ATCR_DISABLE_AST_GROUPING` (tuning
  switches), and the `telemetry_notice_shown` config entry (state atcr
  writes, not a user setting). They may change or disappear in any release
  without a deprecation step.
- Undocumented surface: anything not listed in `docs/stable-surface.md`
  (internal commands, test-only flags) is not covered.

## What Triggers a Release

A release is triggered by **pushing a bare `vX.Y.Z` git tag** to the
repository — nothing else. That tag push fires
[`.github/workflows/release.yml`](../.github/workflows/release.yml) (scoped to
`push: tags: ['v*']`, disjoint from the module's `reconcile/v*` namespace as
described above), which runs goreleaser against
[`.goreleaser.yaml`](../.goreleaser.yaml) to cross-compile the binaries and
publish a GitHub Release.

**Merging a PR to `main` does _not_ produce a release.** The only CI on `main`
is [`ci.yml`](../.github/workflows/ci.yml), which formats, vets, lints, and
tests — it never builds or publishes a release. A release happens only when a
maintainer explicitly pushes a `vX.Y.Z` tag.

## Who Cuts a Release

`atcr` currently has a single maintainer, Sam Estrin, and cutting a release is a
solo maintainer decision — there is no formal release-manager rotation or
multi-party approval step. Whoever holds the maintainer role inherits this
responsibility as-is. The one required review is the no-mistakes pass on the
release-prep branch (step 3 of [Cutting a Release](#cutting-a-release)), which
the maintainer starts or delegates.

## Cutting a Release

Install goreleaser locally first (`go install github.com/goreleaser/goreleaser/v2@latest` or `brew install goreleaser`) — the project uses the v2 configuration line, matching [`.goreleaser.yaml`](../.goreleaser.yaml) and [`.github/workflows/release.yml`](../.github/workflows/release.yml).

1. **Pick the next semver tag.** Per the convention above, app tags are
   independent semver in the `v0.x` / `v1.x` range (starting at `v0.1.0`), **not**
   the epic/sprint number. Increment from the latest `v*` tag
   (`git tag -l 'v*' | sort -V | tail -1`) per the change's scope
   (patch/minor/major, staying `< v2` unless the module path gains a `/vN`
   suffix). The changelog heading is the tag's number without the `v`
   (`v0.6.0` → `## [0.6.0]`).

2. **Assemble the changelog before tagging.** On a branch from an up-to-date
   `main`, turn the fragments in [`changelog.d/`](../changelog.d/) into the
   release's `CHANGELOG.md` section, with the version (no `v`) and today's date:

   ```sh
   go run ./cmd/changelog assemble --version 0.6.0 --date 2026-11-02 --dry-run
   go run ./cmd/changelog assemble --version 0.6.0 --date 2026-11-02
   ```

   The `--dry-run` prints the section and changes nothing; read it first. It
   also warns about each fragment bullet already in `CHANGELOG.md` that would
   make the real run refuse. The real run inserts `## [0.6.0] - 2026-11-02`
   below `## [Unreleased]`, grouped Added, Changed, Deprecated, Removed, Fixed,
   Security, and deletes the fragments it used (`changelog.d/README.md` stays).
   It fails, writing nothing, if a fragment name has no valid category, if
   `changelog.d/` has no fragments, if the version already has a section, or if
   a fragment bullet is already in `CHANGELOG.md`. It names each such fragment:
   if an earlier run could not delete it, delete it by hand and re-run; if the
   bullet repeats an earlier release's entry on purpose, re-run with
   `--allow-consumed=<fragment-path>`, repeating the flag once per deliberate
   repeat. Only the named fragments are allowed; the bare flag is a usage error
   and any unnamed consumed fragment is still refused. Then update the compare links at
   the end of `CHANGELOG.md` by hand: point `[Unreleased]` at `v0.6.0...HEAD`
   and add `[0.6.0]: https://github.com/samestrin/atcr/compare/v0.5.0...v0.6.0`
   (previous tag on the left). Do not merge that PR yet: it first goes through
   the no-mistakes pass in step 3. Merge it to `main` **before** pushing the
   tag: `TestChangelogHasSectionForEveryReleaseTag`
   ([`cli/changelog_tags_test.go`](../cli/changelog_tags_test.go)) fails CI on
   every branch once a `v*` tag exists with no matching `## [X.Y.Z]` heading.
   Do not rename the `## [Unreleased]` heading or add entries under it.
   The `Changelog` CI check (`go run ./cmd/changelog check`) fails a PR that
   edits that section, except one that only moves entries out of it: every
   removed `- ` bullet appears word for word in a `changelog.d/` fragment the
   same PR adds, and nothing else under the heading changes but blank lines and
   `### ` headings left empty.

3. **Run no-mistakes on the release-prep branch (required for every release).**
   `atcr` is listed on [axi.md](https://github.com/kunchenguid/axi/pull/291),
   so since 2026-11-25 every release passes a no-mistakes review before its
   tag. The branch from step 2 (the assembled `CHANGELOG.md` and any version
   bump, open as a PR but **not merged**) goes through the pipeline, so it
   reviews the release diff itself:

   ```sh
   no-mistakes axi run --intent "<release vX.Y.Z: what the release carries>"
   ```

   It runs on the owner's Mac with Kimi K3.1. The operator starts the run for
   every release without a per-run word from the owner (owner decision
   2026-12-03), and after a pass merges the PR and pushes the tag. Record the run id in the release PR description. Only after the
   run reports `outcome: passed` is the PR merged (step 2) and the tag cut
   (step 5). If it reports anything else, fix the branch and run it again; the
   PR records the id of the run that passed.

4. **Dry-run locally first (non-optional — run it for every cut).** From an
   up-to-date `main`, run:

   ```sh
   goreleaser release --snapshot --clean
   ```

   This builds the full cross-platform matrix into `dist/` **without** pushing a
   tag or publishing anything. Confirm the build succeeds and that both `-X`
   ldflags targets resolve and agree with each other — `cli.version`
   (`github.com/samestrin/atcr/cli`) reports the v-prefixed form and
   `internal/version.Version` reports the v-stripped form. Only a real tag build stamps the exact `vX.Y.Z`; the snapshot verifies
   the mechanism, not the final release number. The first real tag publishes a **public,
   hard-to-retract** GitHub Release, so this dry run is a required step, not a
   convenience.

5. **Cut the real tag.** Only after the no-mistakes run in step 3 passed and
   the release PR merged. From an up-to-date `main`:

   ```sh
   git tag v0.1.0
   git push origin v0.1.0
   ```

   Substitute the actual version being released. Push **only** that single tag
   by name — do _not_ use `git push --tags`, which pushes every local tag at
   once and could fire an unintended release (or the disjoint `reconcile/v*`
   module gate).

6. **Let the workflow publish.** The tag push fires
   [`release.yml`](../.github/workflows/release.yml), which runs
   `goreleaser release --clean` and publishes the GitHub Release automatically —
   no further manual step is required. Watch the workflow run to confirm it
   succeeds.

## Cutting a Reconcile Module Release

The nested `./reconcile` module (extracted in Epic 8.0) is released in its own
`reconcile/vX.Y.Z` tag namespace — **disjoint** from the app's bare `vX.Y.Z`
namespace described above (a tag can never match both `v*` and `reconcile/v*`).
For the app release, see [Cutting a Release](#cutting-a-release).

Unlike the app release, there is **no goreleaser / GitHub Release step** for the
module: the tag push plus its CI gate *is* the entire release. The tag makes the
module fetchable through the public Go proxy; consuming code pins it via a normal
`require github.com/samestrin/atcr/reconcile vX.Y.Z` in the root `go.mod`.

### Merging a `reconcile/` change does not ship it

The root module consumes `./reconcile` **through the Go proxy at the pinned
version**, not from the working tree — there is deliberately no `replace`
directive. So a merged change to `reconcile/` has no effect on the `atcr` binary
until BOTH of the following land:

1. a `reconcile/vX.Y.Z` tag is cut (steps 1–3 below), and
2. the root `go.mod` pin is bumped to it (step 4 below).

Between merge and step 2, `atcr` still runs the OLD library. A behavioral fix in
`reconcile/` — a changed predicate, a widened exemption — is therefore inert in
production while its own tests pass on every run, which reads as "shipped" and is
not. Plan the tag and the pin bump as part of landing the change, not as
housekeeping to do later; if the fix corrects a live defect, the gap is a window
in which the defect is still reachable.

Additive changes (a new exported symbol nothing consumes yet) can wait for the
next release. Behavioral changes should not.

#### Where the tag is cut from: the branch tip, not `main`

Both module releases so far were tagged from the *branch tip, before merge*, and
the pin bump was committed onto that same branch so the same PR's CI built
against the published module:

| Tag | Commit | Cut from | Pin bump |
|---|---|---|---|
| `reconcile/v0.4.0` | `40af8fa` (2026-07-31) | a feature branch — the commit is reachable from no branch today; the branch squash-merged as `67bca8a` (PR #212) | `67bca8a` |
| `reconcile/v0.5.0` | `f55f25a` (2026-08-09 21:16) | the epic 35.16.4 branch | `1bfd465`, same branch, four minutes later |

Do it that way. Tagging from the branch closes the shipping window to zero
length: the pin bump rides the same PR, so the branch never merges in a state
where the binary runs the old library. Tagging from `main` after merge is the
alternative, and it opens a window — bounded by however long the follow-up PR
takes — during which a merged behavioral fix is inert in production while its own
tests pass on every run.

The cost is real and worth stating: under squash-merge the tagged commit is
orphaned, reachable only by the tag. `reconcile/v0.4.0` is already in that state.
The tag still resolves and the proxy still serves the module, but `git branch
--contains` finds nothing and the published subtree has no place in the linear
history of `main`. That is the accepted trade for a zero-length window.

**Precondition — the repository must be public.** `proxy.golang.org` returns 404
for a private module, so `go install`/`go mod download` cannot resolve
`github.com/samestrin/atcr/reconcile` until the repo is public (see Sprint 33.2 /
TD-002). Do not cut a module tag against a private repo.

### The PR-time checks and the tag gate are deliberately identical

The nested module runs the same three checks in both places:

| Check | PR-time (`ci.yml` → `reconcile-module`) | Tag push (`reconcile-module.yml`) |
|---|---|---|
| `gofmt -l .` | ✅ | ✅ |
| `golangci-lint` (root `.golangci.yml`, v2.12.2) | ✅ | ✅ |
| `go test -race ./...` | ✅ | ✅ |

This matters because neither the root `ci` job's `go test ./...` nor its
`golangci-lint` crosses the nested `go.mod` boundary — `./reconcile` is invisible
to both. Its only coverage is the pair above, so if a check exists in one and not
the other, that check effectively runs *after* merge.

That is not hypothetical. Until 2026-08-10 the PR-time job ran `go test` alone,
on the rationale that skipping lint kept feedback fast. A deprecated
`parser.ParseDir` call added in epic 35.16.4 passed PR CI, merged clean, and was
caught only by running the gate by hand before tagging. Measured afterward, the
skipped checks cost about two seconds on this module.

**Keep the two in lockstep.** Adding a check to the release gate without adding
it to the PR job does not produce a stricter release — it produces a defect that
merges clean and surfaces mid-release. Both files carry a `mirrors:` comment
pointing at the other.

Step 1 below runs the same checks locally, so a tag is never the first place they
execute against the commit being published.

1. **Run the tag gate locally and confirm `reconcile/go.mod` is unchanged.** From
   the exact commit you are about to publish — normally the branch tip, per
   "Where the tag is cut from" above — run the same three checks the gate runs,
   not just the build:

   ```sh
   (
     cd reconcile
     gofmt -l .                                             # must print nothing
     golangci-lint run --timeout 5m --config ../.golangci.yml
     go test -race ./...
   )
   ```

   These are the same checks the PR job already ran (see the table above), so on
   an unchanged subtree this should be a formality — but run it anyway: it is the
   only thing that verifies the exact subtree you are about to publish, and
   `go build ./... && go test ./...` alone does not.

2. **Cut the module tag.** From the commit whose `reconcile/` subtree you are
   publishing:

   ```sh
   git tag reconcile/v0.1.1
   git push origin reconcile/v0.1.1
   ```

   Substitute the actual version. Push **only** that single tag by name — do
   _not_ use `git push --tags`, which would also push every app `v*` tag and fire
   the app release workflow.

   [`.githooks/pre-push`](../.githooks/pre-push) exempts this push from its
   pinned-reconcile build: when every ref being pushed matches
   `refs/tags/reconcile/*`, the `GOWORK=off go build ./...` gate is skipped. It
   has to be — the pin is not bumped until step 4 below, so at this moment the
   root module by construction does not build against the pinned reconcile, and
   the only other way through would be `git push --no-verify`, which also
   disables gofmt, golangci-lint, the suite and the reconcile module checks. The
   tag is still gated: `reconcile-module.yml` runs the module's own three checks
   on it (step 3). A push that carries a branch **alongside** the tag runs the
   pin gate as usual.

   **Known gap — a force-update of an EXISTING `reconcile/vX.Y.Z` tag.** The hook
   matches on the refspec shape alone, so `git push --force origin
   reconcile/v0.1.1` is indistinguishable from the fresh tag push above and is
   exempted too. That is the one shape where the gate would matter most: the root
   `go.mod` may already pin exactly that version, so the build the gate would run
   is the meaningful one. The compensating control does not cover it either —
   `reconcile-module.yml` runs only the module's own `gofmt`/`golangci-lint`/`go
   test`, never `GOWORK=off go build ./...` on the root.

   Impact is bounded, not zero: the Go proxy caches an immutable version, so a
   moved tag largely cannot change what an existing pin resolves to. Treat a tag
   force-update as a manual step and run `GOWORK=off go build ./...` yourself
   before it. (A tag **delete** is still gated — git sends the literal `(delete)`
   as the local ref, which fails the pattern — and several reconcile tags in one
   push behave like one.)

3. **Let the module CI gate run.** The `reconcile/v*` tag push fires
   [`reconcile-module.yml`](../.github/workflows/reconcile-module.yml) on
   `ubuntu-latest` (`gofmt`, `golangci-lint`, `go test -race`
   inside `./reconcile`). Confirm it is green with no `could not read Username`
   or other module-fetch/auth error. That green run is the module release —
   there is no further publish step.

4. **(When bumping the consumed version) pin the new version in the root module.**
   Update `require github.com/samestrin/atcr/reconcile vX.Y.Z` in the root
   `go.mod`, run `go mod tidy` so `go.sum` records the real `h1:` hashes from the
   proxy, and land the change through a normal PR to `main` (never a direct
   push). The root [Go CI](../.github/workflows/ci.yml) run on that PR verifies
   the whole repo builds against the real tagged module rather than a local
   `replace`.

### Careful: a local `go.work` hides the pin

This repo is commonly used with a gitignored workspace file:

```
go 1.25.0
use (
    .
    ./reconcile
)
```

Under it, the root module resolves `github.com/samestrin/atcr/reconcile` from the
**working tree**, not from the version in `go.mod`. That is convenient for
iterating on both at once, and it means a local `go build ./...` proves nothing
about the pin: root code can compile against a `reconcile` symbol that does not
exist in the pinned release and fail only in CI, which has no `go.work`.

To see what CI sees, disable the workspace:

```sh
GOWORK=off go build ./...
GOWORK=off go test ./...
```

`.githooks/pre-push` runs the `GOWORK=off` build automatically, so pin drift is
caught before the push rather than in CI. The workspace also does **not** list
the four `internal/astgroup/parsers/src/*` modules, so any command run inside one
of those needs `GOWORK=off` too — otherwise Go reports `directory prefix . does
not contain modules listed in go.work`.
