package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/validation"
)

// newDebtCmd builds `atcr debt`: query, capture, aggregate, resolve, and compact
// the local technical-debt store. As of Plan 35.13 all subcommands read and
// write ONE store — the .atcr/-scoped, month-sharded JSONL backlog under
// .atcr/debt/ that `atcr reconcile` populates — resolved through a --store flag
// with a shared default. backfill-justifications joins them as a one-off repair
// for excerpts persisted before the extractor that produced them was corrected. The previous .planning/-scoped README+shard store that
// list/add/dashboard used is no longer read or written by any atcr code.
func newDebtCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "debt",
		Short: "Query, capture, and report on technical debt",
		Long: "atcr debt reads and writes the local technical-debt store under\n" +
			".atcr/debt/ (month-sharded, append-only JSONL) that atcr reconcile\n" +
			"populates. Its subcommands — list, filter, validate, import, clean, group,\n" +
			"add, dashboard, report, resolve, recluster, compact, convert,\n" +
			"backfill-justifications, sync-outcomes, lock, unlock, and locks — operate\n" +
			"on that one store, so an item filed by add is visible\n" +
			"to list and closeable by resolve. Use --store to point them at a store\n" +
			"other than the current repo's.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newDebtListCmd(), newDebtFilterCmd(), newDebtValidateCmd(), newDebtImportCmd(), newDebtCleanCmd(), newDebtGroupCmd(), newDebtAddCmd(), newDebtDashboardCmd(), newDebtReportCmd(), newDebtResolveCmd(), newDebtReclusterCmd(), newDebtCompactCmd(), newDebtConvertCmd(), newDebtBackfillCmd(), newDebtSyncOutcomesCmd(), newDebtLockCmd(), newDebtUnlockCmd(), newDebtLocksCmd())
	return cmd
}

// addDebtStoreFlag registers the --store flag every debt subcommand shares, with
// the one default that makes them a single namespace over a single store.
// --dir is a deprecated hidden alias resolving identically.
//
// The DISPLAYED default is cleared after registration: cobra appends
// "(default X)" to --help whenever DefValue is non-zero, and here X would be the
// relative ".atcr/debt" — a path no command actually uses, since an unset
// --store resolves to <repo root>/.atcr/debt at run time (debtStoreDir). Clearing
// DefValue touches only the help rendering; the flag's actual default value is
// unchanged, so Changed("store")-based resolution is unaffected.
//
// A set-but-empty --store is rejected here, at the shared registration point, via
// a chained PreRunE (prev-first, matching addRangeFlags in cli/flags.go): an
// explicit `--store ""` is the shape an unset shell variable produces, and letting
// it through made `debt list` report an empty backlog (exit 0) and `debt add`
// die on a low-level mkdir error — an invocation mistake masquerading as store
// state. One hook covers every consumer with no change to debtStoreDir's
// signature or its call sites.
//
// The same hook runs the value through validation.FilePath, which is what the
// sibling --output on this command family already does. Without it --store went
// verbatim to localdebt.Append, which MkdirAlls it: `--store <repo>/../../escaped`
// silently created and wrote a store outside the repo, and a system directory
// failed only as a raw mkdir permission error. Only the absolute form is
// checked, so a relative path that lands in /etc is caught however it is
// spelled. The raw value is deliberately NOT checked: its `..` rule refused an
// ordinary `--store ../x` (TD e4df8eca24b13ec2), and a `..` segment is no
// escape for a flag that accepts any absolute path. Containment inside the repo
// root is deliberately NOT required either: pointing at another repo's store
// is --store's documented purpose.
func addDebtStoreFlag(cmd *cobra.Command) {
	cmd.Flags().String("store", defaultDebtResolveDir, "path to the local TD store; unset resolves debt.store from .atcr/config.yaml or ~/.config/atcr/registry.yaml, else <repo root>/.atcr/debt")
	cmd.Flags().Lookup("store").DefValue = ""
	cmd.Flags().String("dir", defaultDebtResolveDir, "deprecated alias for --store")
	cmd.Flags().Lookup("dir").DefValue = ""
	// Hidden rather than MarkDeprecated: --dir has hundreds of live call sites
	// (including this repo's own tooling), and pflag's parse-time deprecation
	// warning pollutes captured stdout in merged-stream harnesses. The alias
	// stays invisible in --help; docs carry the deprecation. Resolution keys on
	// Changed(), so the alias's default value is inert.
	_ = cmd.Flags().MarkHidden("dir")
	prev := cmd.PreRunE
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if prev != nil {
			if err := prev(cmd, args); err != nil {
				return err
			}
		}
		name, dir := debtStoreFlagValue(cmd)
		if name == "" {
			return nil
		}
		if strings.TrimSpace(dir) == "" {
			return usageError(fmt.Errorf("--%s must not be empty; omit it to resolve the configured store or <repo root>/.atcr/debt", name))
		}
		if _, err := validation.ExpandHome(dir); err != nil {
			return usageError(fmt.Errorf("--%s: %w", name, err))
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			return usageError(fmt.Errorf("--%s %q: %w", name, dir, err))
		}
		if err := validation.FilePath(abs); err != nil {
			return usageError(fmt.Errorf("--%s %q: %w", name, dir, err))
		}
		return nil
	}
}

// debtStoreFlagValue reports the explicitly set store selector: the canonical
// --store wins over the deprecated --dir alias when both are given. It returns
// ("", "") when neither flag was supplied.
func debtStoreFlagValue(cmd *cobra.Command) (string, string) {
	if cmd.Flags().Changed("store") {
		return "store", expandHomeOrRaw(mustFlag(cmd, "store"))
	}
	if cmd.Flags().Changed("dir") {
		return "dir", expandHomeOrRaw(mustFlag(cmd, "dir"))
	}
	return "", ""
}

// expandHomeOrRaw expands a leading "~" or "~/" (a quoted '~' reaches atcr
// unexpanded). A "~user" form it cannot expand is returned as given, and the
// PreRunE check refuses it before anything is written.
func expandHomeOrRaw(v string) string {
	if e, err := validation.ExpandHome(v); err == nil {
		return e
	}
	return v
}

// debtStoreDir resolves the store directory for a debt subcommand: an explicit
// --store (or its deprecated --dir alias) verbatim, otherwise the store under
// the repo root that cli/root.go's existing .git/.atcr marker walk finds.
// Without the walk a bare `atcr debt
// list` run from a subdirectory reads a DIFFERENT (usually empty) store than the
// one `atcr reconcile` wrote at the repo root — silently, with no error and no
// hint. That is the reader half of the split T6 opened when it moved the writer
// to a manifest-recorded root.
//
// Resolution happens here, at RUN time, and deliberately not in the package-level
// flag default: localdebt.DefaultDir(".") is a RELATIVE path that re-resolves
// against the working directory at each use, whereas an absolute root computed
// at package-var init would capture the process's start directory and outlive
// any later chdir (which is what the test suite does).
//
// repoRoot falls back to the working directory when it finds no marker, so a
// caller outside a repo keeps exactly today's behavior.
//
// Below --store, the store under that root is whatever localdebt.StoreDir
// resolves (Epic 92 T4): a debt.store setting in the project config, then the
// user registry, then <root>/.atcr/debt. It is the same resolver reconcile
// persistence, the quality signal and the next-step suggestions use, so a
// configured store is read and written by all of them. An invalid setting is
// an error here, not a quiet fall back to the default store.
func debtStoreDir(cmd *cobra.Command) (string, error) {
	_, dir := debtStoreFlagValue(cmd)
	if cmd.Flags().Changed("store") || cmd.Flags().Changed("dir") {
		return dir, nil
	}
	root, err := debtRepoRoot()
	if err != nil {
		// Getwd failed — there is no better root to offer than the relative
		// default, which is what every caller used before this walk existed.
		root = "."
	}
	store, err := localdebt.StoreDir(root)
	if err != nil {
		return "", fmt.Errorf("resolve the local debt store: %w", err)
	}
	return store, nil
}

// debtGetwdFn reads the working directory for debtRepoRoot. It is a package
// var so a test can substitute a failing Getwd: removing the cwd does not make
// os.Getwd fail on macOS, which answers from $PWD (mirrors the absFn seam).
var debtGetwdFn = os.Getwd

// debtRepoRoot finds the repository root for the debt store, using the marker
// rules of the store's WRITER — literally, by calling the same predicate the
// writer's validateRepoRoot calls (localdebt.HasRepoRootMarker): `.git` counts
// as a directory OR a regular file, because a linked worktree and a submodule
// both record their root with a `.git` file; `.atcr` counts only as a directory,
// since that is the only form atcr itself creates; a SYMLINK is neither. With no
// marker anywhere up the tree it falls back to the working directory.
//
// It deliberately does NOT reuse cli/root.go's repoRoot(), even though the walk
// is the same shape. repoRoot() requires `.git` to be a directory, and its eight
// other consumers (config, telemetry consent, history, audit, resume, review)
// depend on that strictness: widening it there would treat a submodule as its
// own atcr repo and silently relocate their state, including a recorded
// telemetry opt-out. The debt readers are the only callers that must agree with
// localdebt's writer, so the broader rule is scoped to them.
//
// A `.git` SYMLINK is not a marker on either side — the shared predicate uses
// Lstat, matching repoRoot()'s hardening: a link pointing at an arbitrary
// directory must not pass as a repository root, and git never creates one.
func debtRepoRoot() (string, error) {
	cwd, err := debtGetwdFn()
	if err != nil {
		return "", err
	}
	// The walk itself lives in localdebt (FindRepoRoot), shared with the store's
	// WRITER: a second copy of the loop here is exactly how the reader and writer
	// halves came to resolve different roots (TD internal/localdebt/root.go:89).
	if root, found := localdebt.FindRepoRoot(cwd); found {
		return root, nil
	}
	return cwd, nil
}

// loadLocalDebt reads the store named by --dir and folds it by id, so list and
// dashboard see one effective record per finding — the same precedence rule
// selectOpenDebt, Compact, and AggregateQualitySignal share. Without the fold a
// re-raised finding would render once per append.
//
// Sharing that rule means sharing its lifetimes: only `wontfix` survives a
// re-detection. An id that was resolved or deferred and has since been detected
// again folds to the newer open record, so it renders here as open (and counts as
// open in the dashboard) rather than staying in the terminal bucket. That is the
// point — a re-detection at the same file, line, and problem text is a
// regression, because the line number is part of the finding id.
//
// A missing store is not an error: localdebt.ReadAll reports the "no backlog
// yet" state as an empty result, which renders as the empty-result message.
//
// res is filled by the read (see localdebt.ReadResult).
func loadLocalDebt(cmd *cobra.Command, res *localdebt.ReadResult) ([]localdebt.Record, error) {
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return nil, err
	}
	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{Writer: cmd.ErrOrStderr(), Result: res})
	if err != nil {
		return nil, fmt.Errorf("read local debt store: %w", err)
	}
	return localdebt.FoldRecords(recs), nil
}

// hydrateDebtListIDs is the pass-2 hydration selectDebtForList calls. It is a
// var only so a test can count how many records a capped list materializes
// (AC10); production code never reassigns it.
var hydrateDebtListIDs = hydrateDebtIDs

// selectDebtForList is `debt list`'s two-pass read, the one `debt resolve`
// already uses (cli/debt_resolve.go's selectOpenDebt) and the one
// cli/debt_resolve.go:174-179 tells callers not to collapse back into a single
// full-record read.
//
// Pass 1 folds SUMMARIES — id, status, severity, ts, file, line, category, est —
// and applies the whole selection: filter, then sort. Pass 2 hydrates full
// Records only for the ids that survived, in pass 1's order. Peak retained memory
// becomes O(distinct ids x Summary) + O(selected ids x Record) instead of
// O(all history x Record) twice over, which is what ReadAll + FoldRecords cost:
// measured at 327 MB RSS for `debt list --severity CRITICAL` on a 100k-record /
// 49 MB store against 145 MB for `debt resolve` on the same store.
//
// The filter therefore runs BEFORE materialization rather than after it, so a
// query returning 25 rows no longer holds all 100k records to produce them.
//
// Unlike the resolve worklist this keeps every selected id: `debt list` renders
// closed and location-less records too (that is what --status resolved is for).
//
// limit is --max: when positive, the sorted selection is truncated to its first
// limit ids BEFORE pass 2, so at most limit records are hydrated — the same
// place selectOpenIDs applies `debt resolve --max`. 0 is no cap.
//
// A read that could not finish a conversion is told on stderr by the command
// (noteConversionUnfinished), so a JSON stdout (`debt group`, `debt validate`)
// stays one document. `debt list` calls readDebtForList and writes the note to
// stderr itself, skipping it for an empty listing.
func selectDebtForList(cmd *cobra.Command, f debtFilter, sortKey string, limit int) ([]localdebt.Record, error) {
	var res localdebt.ReadResult
	recs, err := readDebtForList(cmd, f, sortKey, limit, &res)
	if err != nil {
		return nil, err
	}
	if res.ConversionUnfinished {
		noteConversionUnfinished(cmd.ErrOrStderr())
	}
	return recs, nil
}

// noteConversionUnfinished is the command's own word that a read could not
// finish a conversion (TD dec3579b5ad9cce8). localdebt writes one diagnostic
// line when that happens, but a reader of the listing need not see it, and the
// items it shows may count a record twice.
func noteConversionUnfinished(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Note: this store holds a conversion that could not be finished, so some items may be counted twice; run `atcr debt convert` on it to finish the conversion.")
}

// readDebtForList is selectDebtForList with the read result handed back in res.
func readDebtForList(cmd *cobra.Command, f debtFilter, sortKey string, limit int, res *localdebt.ReadResult) ([]localdebt.Record, error) {
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return nil, err
	}
	opts := localdebt.ReadOpts{Writer: cmd.ErrOrStderr()}

	// A pass-through filter selects every id, so pass 1 would fold the whole store
	// only to hand pass 2 the whole store — paying for both projections instead of
	// one. Measured on a 47 MB / 50k-record store: 170 MB peak RSS for the direct
	// read against 198 MB for the two-pass read. Selection only pays when it
	// NARROWS, so an unfiltered list reads records directly.
	//
	// This is the same comparator either way (debtLess), so the two branches cannot
	// order differently.
	//
	// A --max cap narrows even an unfiltered list, so a capped list always takes
	// the two-pass path: hydrating N ids beats materializing the whole store to
	// render N rows.
	if f == (debtFilter{}) && limit == 0 {
		recs, err := loadLocalDebt(cmd, res)
		if err != nil {
			return nil, err
		}
		if err := sortDebt(recs, sortKey); err != nil {
			return nil, usageError(err)
		}
		return recs, nil
	}

	// Only pass 1 reports the read result: it is the read that selects.
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{Writer: opts.Writer, Result: res})
	if err != nil {
		return nil, fmt.Errorf("read local debt store: %w", err)
	}

	if f.Component != "" {
		// Normalized once, exactly as applyDebtFilter does — see its doc block for
		// why the empty guard is load-bearing.
		f.Component = filepath.ToSlash(filepath.Clean(f.Component))
	}
	selected := make([]localdebt.Summary, 0, len(sums))
	for _, s := range localdebt.FoldSummaries(sums) {
		if f.matchView(viewOfSummary(s)) {
			selected = append(selected, s)
		}
	}
	if err := sortDebtSummaries(selected, sortKey); err != nil {
		return nil, usageError(err) // a bad --sort value is a usage error (exit 2)
	}
	if limit > 0 && len(selected) > limit {
		selected = selected[:limit]
	}

	ids := make([]string, 0, len(selected))
	for _, s := range selected {
		ids = append(ids, s.ID)
	}
	// Drop pass 1's working set before pass 2 allocates. Both slices are dead once
	// the ids are extracted, but they stay REACHABLE until this function returns,
	// so without this the peak is summaries + records rather than the larger of the
	// two — which measured as a net regression for an UNFILTERED `debt list`, where
	// every id survives and the summary pass buys nothing.
	sums, selected = nil, nil
	_, _ = sums, selected

	recs, err := hydrateDebtListIDs(dir, ids, opts, nil)
	if err != nil {
		return nil, fmt.Errorf("read local debt store: %w", err)
	}
	return recs, nil
}

func newDebtListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List technical-debt items as a table, with filtering and sorting",
		Args:  usageArgs(cobra.NoArgs),
		RunE:  runDebtList,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().String("severity", "", "filter by severity (exact, case-insensitive: CRITICAL|HIGH|MEDIUM|LOW)")
	cmd.Flags().String("status", "", "filter by status (exact: "+debtListStatusList()+")")
	cmd.Flags().String("category", "", "filter by category (substring match)")
	cmd.Flags().String("component", "", "filter by component (path prefix, e.g. internal/autofix)")
	cmd.Flags().String("origin", "", "filter by origin (exact: review|manual)")
	cmd.Flags().String("sort", sortKeySeverity, "sort key: severity|age|est|file")
	// Same flag name, type, and help string as `debt resolve --json`, so the two
	// machine-readable surfaces read identically to a caller.
	cmd.Flags().Bool("json", false, "emit the selected items as a JSON array")
	// Same name and value semantics as `debt resolve --max` (0 = no cap), but a
	// default of 0, not resolve's 10: list is a query surface, and any other
	// default would silently truncate every existing scripted call.
	cmd.Flags().Int("max", 0, "cap on how many items are listed, applied after the sort (0 = no cap)")
	return markAXIDefault(cmd)
}

// statusOpen is the CLI's word for the EMPTY on-disk status.
//
// It is deliberately NOT a localdebt.Status* constant, and that asymmetry is the
// point: internal/localdebt spells out the statuses a record can CARRY, and an
// open record carries "" — the value the reconcile hook writes. localdebt treats
// "" and "open" distinctly (normalizeStatus never yields "open"), so a
// localdebt.StatusOpen would name a value the store never stores, and would drag
// `debt resolve`'s vocabulary into documenting an exclusion for a status that is
// not a status.
//
// What it must not stay is a bare literal repeated across the CLI's own
// vocabularies: that put the one word `debt add`, `debt list` and add's
// open-to-empty translation all agree on outside every guard, where a typo in one
// of them is a runtime mismatch rather than a compile error. Spelled once here,
// it is the same kind of safety net record.go's constants give their own layer.
const statusOpen = "open"

// debtListStatuses is the accepted --status enum for `debt list`. It is the six
// buckets debtStatusBucket renders, NOT debt_add's narrower set: `wontfix`,
// `unreproducible` and `attempts-exhausted` cannot be FILED by add (each needs
// resolve's --reason) but a closed item is still viewable, so every one of them
// must stay filterable. A status that renders but cannot be filtered is worse
// than a hidden one — the operator can see the row and has no way to select it.
var debtListStatuses = map[string]bool{
	statusOpen:                        true,
	localdebt.StatusDeferred:          true,
	localdebt.StatusResolved:          true,
	localdebt.StatusWontfix:           true,
	localdebt.StatusUnreproducible:    true,
	localdebt.StatusAttemptsExhausted: true,
}

// debtListStatusList renders the accepted filter values for an error message,
// derived from the map rather than retyped, for the reason resolveStatusList
// gives: the retyped literal is what went stale when the enum grew.
func debtListStatusList() string {
	out := make([]string, 0, len(debtListStatuses))
	for s := range debtListStatuses {
		out = append(out, s)
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}

// validateDebtListFilters rejects an unrecognized --severity or --status.
//
// Both used to be permissive: a typo matched nothing and exited 0, which is
// byte-for-byte what a genuinely empty backlog looks like, while
// `debt resolve --severity BOGUS` rejected the same value as a usage error. That
// is the same class of silent failure debtStoreDir's repo-root walk exists to
// prevent, and the enums are the ones resolve and add already validate against.
// An empty value stays a pass-through: it is the unset filter.
//
// BREAKING: a script passing an unrecognized value now exits 2 instead of 0.
func validateDebtListFilters(cmd *cobra.Command) error {
	if sev := strings.ToUpper(strings.TrimSpace(mustFlag(cmd, "severity"))); sev != "" && !resolveSeverities[sev] {
		return usageError(fmt.Errorf("invalid --severity %q: expected CRITICAL|HIGH|MEDIUM|LOW", mustFlag(cmd, "severity")))
	}
	if st := strings.ToLower(strings.TrimSpace(mustFlag(cmd, "status"))); st != "" && !debtListStatuses[st] {
		return usageError(fmt.Errorf("invalid --status %q: expected %s", mustFlag(cmd, "status"), debtListStatusList()))
	}
	if o := strings.ToLower(strings.TrimSpace(mustFlag(cmd, "origin"))); o != "" &&
		o != localdebt.OriginReview && o != localdebt.OriginManual {
		return usageError(fmt.Errorf("invalid --origin %q: expected review|manual", mustFlag(cmd, "origin")))
	}
	return nil
}

func runDebtList(cmd *cobra.Command, _ []string) error {
	if err := validateDebtListFilters(cmd); err != nil {
		return err
	}
	limit, _ := cmd.Flags().GetInt("max")
	// As in `debt resolve`: a negative value would otherwise fall through the
	// `limit > 0` cap check as a silent no-cap.
	if limit < 0 {
		return usageError(fmt.Errorf("invalid --max %d: expected a non-negative number", limit))
	}

	var res localdebt.ReadResult
	recs, err := readDebtForList(cmd, debtFilter{
		Severity:  mustFlag(cmd, "severity"),
		Status:    mustFlag(cmd, "status"),
		Category:  mustFlag(cmd, "category"),
		Component: mustFlag(cmd, "component"),
		Origin:    mustFlag(cmd, "origin"),
	}, mustFlag(cmd, "sort"), limit, &res)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	// The JSON branch comes before the empty-result message: a consumer parsing
	// the stream must get [] for an empty store, never a human-readable line it
	// would have to special-case. For the same reason its unfinished-conversion
	// note goes to stderr.
	if jsonOut, _ := cmd.Flags().GetBool("json"); jsonOut {
		if res.ConversionUnfinished {
			noteConversionUnfinished(cmd.ErrOrStderr())
		}
		return renderDebtJSON(out, recs)
	}
	// The agent-path default (epic 165.2 T5): one TOON document with the minimal
	// default fields. The unfinished-conversion note goes to stderr, as in the
	// JSON branch, so stdout stays one document.
	if axiFromContext(cmd.Context()) {
		if res.ConversionUnfinished {
			noteConversionUnfinished(cmd.ErrOrStderr())
		}
		return renderDebtListAXI(cmd, out, recs)
	}
	if err := renderDebtListing(cmd, out, recs, res.ConversionUnfinished); err != nil {
		return err
	}
	return nil
}

// renderDebtListing writes `debt list`'s human-readable output: the table, or
// the empty-result message.
//
// The unfinished-conversion note is decided HERE, with the table, and not by the
// caller after this returns (TD d3571b531ada3206): the note says "some items may
// be counted twice", which is a statement about the rows of the table. Hung off
// the whole non-JSON branch it was printed on the EMPTY path too — "No matching
// technical-debt items in <dir>." followed by a note about items, prose that
// contradicts the line above and reads like a bug. It is written to stderr, as
// in the --json and AXI branches (TD fbfd7372b8af644b), so stdout carries the
// listing and no diagnostic in every mode.
func renderDebtListing(cmd *cobra.Command, out io.Writer, recs []localdebt.Record, unfinishedConversion bool) error {
	if len(recs) == 0 {
		// Name the store the way `debt add` does ("Added ... to <dir>."): an
		// undifferentiated "nothing here" from the WRONG store reads exactly like
		// an empty backlog, with exit code 0 either way — the silent failure
		// debtStoreDir exists to prevent.
		dir, _ := debtStoreDir(cmd) // resolved without error by readDebtForList
		_, _ = fmt.Fprintf(out, "No matching technical-debt items in %s.\n", dir)
		return nil
	}
	if err := renderDebtTable(out, recs); err != nil {
		return err
	}
	if unfinishedConversion {
		noteConversionUnfinished(cmd.ErrOrStderr())
	}
	return nil
}

// renderDebtListAXI writes `debt list`'s agent-path result: one row per item
// with the minimal default fields (id, severity, file, status), the store read
// named as in the human empty message, and the definitive empty state. The
// encoder sanitizes every cell, so a store field carrying a newline or TOON
// punctuation stays one value.
func renderDebtListAXI(cmd *cobra.Command, w io.Writer, recs []localdebt.Record) error {
	dir, _ := debtStoreDir(cmd) // resolved without error by readDebtForList
	items := make([]toon.Object, 0, len(recs))
	for _, r := range recs {
		items = append(items, toon.NewObject(
			toon.Field{Key: "id", Value: r.ID},
			toon.Field{Key: "severity", Value: r.Severity},
			toon.Field{Key: "file", Value: r.File},
			toon.Field{Key: "status", Value: debtStatusBucket(r.Status)},
		))
	}
	return writeAXIResult(w, axiResult{
		Summary:   []toon.Field{{Key: "store", Value: dir}},
		List:      true,
		Items:     items,
		EmptyHelp: "atcr review",
		Help:      renderSuggestions(suggestDebtList, axiInvocation(cmd)),
	})
}

// renderDebtJSON writes records as a JSON array (never null, so an empty store
// yields [] for a scripting consumer). It is the ONE encoder behind both
// `debt list --json` and `debt resolve --json`: a second encoder is how the two
// surfaces would drift apart on field ordering or indent, breaking a downstream
// consumer that reads one and is tested against the other.
func renderDebtJSON(w io.Writer, recs []localdebt.Record) error {
	if recs == nil {
		recs = []localdebt.Record{}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(recs)
}

// mustFlag reads a string flag, returning "" if it was not registered. The
// error is impossible for flags this command declares, so it is intentionally
// discarded to keep call sites readable.
func mustFlag(cmd *cobra.Command, name string) string {
	v, _ := cmd.Flags().GetString(name)
	return v
}

// debtFilter selects records by exact/substring field matches. A zero-value
// field (empty string) matches anything, so a zero debtFilter is a pass-through.
//
// There is deliberately no Group field: group is cadence workflow vocabulary,
// excluded from the record schema by the atcr<->cadence seam.
type debtFilter struct {
	Severity  string // ONE exact value, case-insensitive (CRITICAL|HIGH|MEDIUM|LOW); the comma-list form is SeverityList
	Status    string // exact (see debtListStatuses); "open" matches an empty status
	Category  string // substring, case-insensitive
	Component string // path-prefix match against the record's File
	Origin    string // exact, case-insensitive (review|manual); matches the EFFECTIVE origin

	// The remaining fields serve `debt filter` only; `debt list` leaves them zero.
	// All stay comparable so selectDebtForList's pass-through check holds (a set
	// bound is a non-nil pointer, so it never reads as the zero filter).
	SeverityList string // comma list, case-insensitive (CRITICAL|HIGH|MEDIUM|LOW); `debt list` matches Severity exactly (board answer filter-only, EST-8439)
	Confidence   string // comma list, case-insensitive (low|medium|high|verified)
	EstFloor     int    // keep est_minutes >= EstFloor
	EstCeil      int    // keep est_minutes < EstCeil; 0 = no ceiling
	MinAttempts  *int   // keep attempts >= *MinAttempts; nil = no floor
	MaxAttempts  *int   // keep attempts <= *MaxAttempts; nil = no ceiling (0 is a bound: never tried)
}

// debtView is the projection filtering and sorting act on. A full
// localdebt.Record and the localdebt.Summary the streaming path decodes both
// convert to it, so `debt list`'s SUMMARY-stage selection and any record-stage
// filtering are one implementation rather than two that can drift — a filter
// that disagreed between the passes would select an id in pass 1 and render
// something else in pass 2.
type debtView struct {
	Severity   string
	Status     string
	Category   string
	File       string
	Line       int
	EstMinutes int
	Date       string // YYYY-MM-DD, the sort key's date component
	Origin     string // EFFECTIVE origin (localdebt.EffectiveOrigin normalization)
	Confidence string
	Attempts   int
}

// viewOfRecord and viewOfSummary trim the stored severity (TD f97107c387a0d9b5):
// the store keeps it verbatim, and a " HIGH " from a hand-edited or
// foreign-written line would otherwise match no --severity and sort below LOW.
// Both trim, so the two passes of `debt list` still select alike.
func viewOfRecord(r localdebt.Record) debtView {
	return debtView{
		Severity: strings.TrimSpace(r.Severity), Status: r.Status, Category: r.Category,
		File: r.File, Line: r.Line, EstMinutes: r.EstMinutes, Date: debtRecordDate(r),
		Origin: r.EffectiveOrigin(), Confidence: r.Confidence, Attempts: r.Attempts,
	}
}

func viewOfSummary(s localdebt.Summary) debtView {
	date := ""
	if len(s.Timestamp) >= 10 {
		date = s.Timestamp[:10]
	}
	return debtView{
		Severity: strings.TrimSpace(s.Severity), Status: s.Status, Category: s.Category,
		File: s.File, Line: s.Line, EstMinutes: s.EstMinutes, Date: date,
		Origin: s.EffectiveOrigin(), Confidence: s.Confidence, Attempts: s.Attempts,
	}
}

// match reports whether r satisfies every non-empty field of f.
func (f debtFilter) match(r localdebt.Record) bool { return f.matchView(viewOfRecord(r)) }

func (f debtFilter) matchView(r debtView) bool {
	// Severity is ONE exact value: `debt list` never accepted a comma list
	// (Epic 94; validateDebtListFilters rejects one as a usage error), so the
	// shared matcher must not quietly implement list semantics for it. The
	// comma-list form lives in SeverityList, which only `debt filter` sets.
	if f.Severity != "" && !strings.EqualFold(strings.TrimSpace(f.Severity), r.Severity) {
		return false
	}
	if f.SeverityList != "" && !inFoldedList(f.SeverityList, r.Severity) {
		return false
	}
	if f.Confidence != "" && !inFoldedList(f.Confidence, r.Confidence) {
		return false
	}
	if r.EstMinutes < f.EstFloor || (f.EstCeil > 0 && r.EstMinutes >= f.EstCeil) {
		return false
	}
	if f.MinAttempts != nil && r.Attempts < *f.MinAttempts {
		return false
	}
	if f.MaxAttempts != nil && r.Attempts > *f.MaxAttempts {
		return false
	}
	// The store's canonical open record carries an EMPTY status, so a literal
	// --status open must match it; comparing the raw fields would silently return
	// nothing for the most common query in the namespace. The comparison is
	// bucket-vs-LITERAL, not bucket-vs-bucket: bucketing the filter value too
	// would map an unrecognized --status onto "open" and quietly return the open
	// backlog instead of nothing. It also keeps the filter agreeing with the
	// STATUS column the table just rendered.
	if f.Status != "" && debtStatusBucket(r.Status) != strings.ToLower(strings.TrimSpace(f.Status)) {
		return false
	}
	if f.Category != "" && !strings.Contains(strings.ToLower(r.Category), strings.ToLower(f.Category)) {
		return false
	}
	// The view already carries the EFFECTIVE origin (absent/unrecognized means
	// review), so the filter compares against exactly what the ORIGIN column
	// renders — a v1/v2 record matches --origin review without carrying the key.
	if f.Origin != "" && r.Origin != strings.ToLower(strings.TrimSpace(f.Origin)) {
		return false
	}
	if f.Component != "" {
		// Require an exact component match or a path-segment prefix so that
		// "cmd" does not also match "cmder/...". The record side is cleaned
		// before comparing (the filter side is cleaned once in applyDebtFilter):
		// an uncleaned "./internal/foo.go" record would miss a plain "internal"
		// filter, and an uncleaned "internal/" filter — the shape shell
		// tab-completion produces — would miss every record, with exit code 0
		// either way, indistinguishable from an empty backlog.
		file := filepath.ToSlash(filepath.Clean(r.File))
		if file != f.Component && !strings.HasPrefix(file, f.Component+"/") {
			return false
		}
	}
	return true
}

// inFoldedList reports whether v equals one element of the comma-separated list,
// case-insensitively. It serves `debt filter`'s comma-list fields (SeverityList,
// Confidence); `debt list`'s Severity is matched exactly in matchView.
func inFoldedList(list, v string) bool {
	for _, e := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(e), v) {
			return true
		}
	}
	return false
}

// applyDebtFilter returns the subset of recs matching f, preserving order. It
// always returns a non-nil slice so callers can range/marshal without nil checks.
//
// The component filter is normalized ONCE here rather than per record:
// filepath.Clean strips the trailing slash shell tab-completion appends
// ("internal/" -> "internal") and a leading ./, so both spellings match the
// plain component. The empty-string guard is load-bearing — filepath.Clean("")
// returns ".", which must never become an active filter.
func applyDebtFilter(recs []localdebt.Record, f debtFilter) []localdebt.Record {
	if f.Component != "" {
		f.Component = filepath.ToSlash(filepath.Clean(f.Component))
	}
	out := make([]localdebt.Record, 0, len(recs))
	for _, r := range recs {
		if f.match(r) {
			out = append(out, r)
		}
	}
	return out
}

// Sort keys accepted by sortDebt.
const (
	sortKeySeverity = "severity" // CRITICAL first, then age within a severity
	sortKeyAge      = "age"      // oldest first
	sortKeyEst      = "est"      // largest est_minutes first
	sortKeyFile     = "file"     // lexicographic by file:line
)

// sortDebt orders recs in place by the given key. An unknown key is a hard error
// so a typo'd --sort flag fails loudly instead of silently returning unsorted
// data. Every ordering is total so output is deterministic across runs; the
// tiebreak chain is key-specific: severity breaks ties by date then location,
// age by date then location, est by location, and file by location then date.
//
// Location (file, then line) rather than file alone is what keeps the orderings
// total now that the line number is a separate field — two findings in one file
// would otherwise tie.
func sortDebt(recs []localdebt.Record, key string) error {
	less, err := debtLess(key)
	if err != nil {
		return err
	}
	sort.SliceStable(recs, func(i, j int) bool {
		return less(viewOfRecord(recs[i]), viewOfRecord(recs[j]))
	})
	return nil
}

// sortDebtSummaries is sortDebt over the SUMMARY projection, so `debt list` can
// order its selection before it hydrates anything. Both call debtLess, so pass 1
// and pass 2 cannot order differently.
func sortDebtSummaries(sums []localdebt.Summary, key string) error {
	less, err := debtLess(key)
	if err != nil {
		return err
	}
	sort.SliceStable(sums, func(i, j int) bool {
		return less(viewOfSummary(sums[i]), viewOfSummary(sums[j]))
	})
	return nil
}

// debtLess returns the comparator for a sort key, or an error for an unknown one.
func debtLess(key string) (func(a, b debtView) bool, error) {
	byLocation := func(a, b debtView) (bool, bool) {
		if a.File != b.File {
			return a.File < b.File, true
		}
		if a.Line != b.Line {
			return a.Line < b.Line, true
		}
		return false, false
	}

	switch key {
	case sortKeySeverity:
		return func(a, b debtView) bool {
			// severityRank is most-severe-HIGHEST (cli/debt_resolve.go), so the
			// most-severe-first ordering is a descending compare.
			if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
				return ra > rb
			}
			if a.Date != b.Date {
				return a.Date < b.Date // older first within a severity
			}
			ok, decided := byLocation(a, b)
			return decided && ok
		}, nil
	case sortKeyAge:
		return func(a, b debtView) bool {
			if a.Date != b.Date {
				return a.Date < b.Date // older first
			}
			ok, decided := byLocation(a, b)
			return decided && ok
		}, nil
	case sortKeyEst:
		return func(a, b debtView) bool {
			if a.EstMinutes != b.EstMinutes {
				return a.EstMinutes > b.EstMinutes // largest first
			}
			ok, decided := byLocation(a, b)
			return decided && ok
		}, nil
	case sortKeyFile:
		return func(a, b debtView) bool {
			if ok, decided := byLocation(a, b); decided {
				return ok
			}
			return a.Date < b.Date
		}, nil
	default:
		return nil, fmt.Errorf("unknown sort key %q (want severity|age|est|file)", key)
	}
}

// renderDebtTable writes an aligned, tab-separated table of records. The id is
// the leading column and is never truncated, so a listed item is directly
// copy-pasteable into `atcr debt resolve <id>` — the visible half of "an item
// filed by add is closeable by resolve". Problem text is truncated so a long
// finding never wraps the terminal into an unreadable block; the full text lives
// in the store. The Problem cell is not capped at 60 runes, though: a
// discounted record appends its marker after the cut (listProblem), so the
// longest Problem cell is about 166 runes (60 of Problem, the 25-rune marker
// prefix, an 80-rune reason and the closing paren). Every cell passes through
// cell so a stray tab or newline in a free-text field cannot tear a row or
// misalign the tabwriter block.
func renderDebtTable(w io.Writer, recs []localdebt.Record) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "ID\tSEVERITY\tSTATUS\tORIGIN\tEST\tFILE\tCATEGORY\tPROBLEM"); err != nil {
		return err
	}
	for _, r := range recs {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
			debtIDCell(r.ID), cell(r.Severity), debtStatusBucket(r.Status), cell(r.EffectiveOrigin()), r.EstMinutes,
			cell(debtLocation(r)), cell(r.Category), cell(listProblem(r))); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// listProblem is the Problem cell of a `debt` listing (renderDebtTable and
// renderResolveList): Problem truncated to 60 runes, then the discount marker
// RowProblem carries in the TD table, " (confidence discounted: <reason>)", with
// the reason truncated to 80 runes so the 76-rune reconcile.PanelWideReason
// shows in full. The marker comes from localdebt.DiscountMarker, the helper
// RowProblem uses, so the listing and the TD table cannot spell it differently.
// Truncating RowProblem whole would cut the marker off any Problem of 60 runes
// or more, which is the row the reader most needs it on; the marker is appended
// after the cut so it always shows. An undiscounted row renders exactly as
// before the marker existed.
func listProblem(r localdebt.Record) string {
	p := truncate(r.Problem, 60)
	if r.ConfidenceDiscount == "" {
		return p
	}
	return p + localdebt.DiscountMarker(truncate(r.ConfidenceDiscount, 80))
}

// debtIDCell renders a record's id for a table or dashboard row. Every writer
// stamps the id (Record.StampID, persistLocalDebt, and markDebtResolved copying
// it forward), so an empty id only reaches a renderer from a hand-edited store;
// it renders as a literal "-" rather than a blank cell that would misalign the
// column and read as a missing value.
//
// It deliberately does NOT fall back to recomputing FindingID: markDebtResolved
// matches on the STORED id, so a computed display id would print a value
// `atcr debt resolve` cannot match. A copy-pasteable lie is worse than a
// visible gap.
func debtIDCell(id string) string {
	if id == "" {
		return "-"
	}
	return cell(id)
}

// cell makes a raw store field safe to interpolate into the tab-separated
// table: a literal newline would break the row and a literal tab would tear a
// column, so both collapse to spaces. The render layer enforces this
// structurally — the same line escapeMarkdownCell holds for the telemetry
// report — rather than trusting the fields to be single-line.
//
// The remaining control characters are then STRIPPED through sanitizeCell
// (cli/scorecard.go), not collapsed: ESC, the other C0 bytes, DEL, the C1 range
// and U+2028/U+2029 are not word separators, they are cursor commands. Store
// content is model-generated by the reconcile fan-out, so a finding carrying an
// ANSI sequence would otherwise emit it verbatim and erase or overwrite the row
// above it in `debt list` — and in `debt resolve`, which renders through
// this same helper. Whitespace collapse runs FIRST so a newline still separates
// words instead of joining them.
func cell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	return sanitizeCell(s)
}

// truncate shortens s to at most n runes, appending an ellipsis when it cut
// anything, and collapses newlines to spaces so a multi-line problem stays on
// one table row.
func truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", " "), "\n", " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
