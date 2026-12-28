package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/reconcile"
)

// isRecordedRationale reports whether a justification can stand in for --reason on a
// wontfix — the terminal, backlog-suppressing status whose record localdebt then
// preserves through compaction precisely because it holds reasoning that exists
// nowhere else in the tree.
//
// Non-emptiness is not the bar. A reconcile-enriched justification is an EXCERPT of
// the reviewer's review.md, and a quoted example inside that excerpt carries zero
// reviewer content however it is rendered — which the old `!= ""` guard accepted as a
// permanent dismissal's entire audit trail. Reviewer prose anywhere beside a quote
// still qualifies; the quote is only ever discounted, never disqualifying.
//
// The two quote shapes are NOT on the same footing, and the difference is worth
// stating so a future reader does not delete the wrong guard:
//
//   - A TERMINATED fence is replaced by reconcile.ElidedQuotePlaceholder, and an
//     excerpt of nothing but placeholders is UNREACHABLE from reconcile: extractSection
//     returns "" when its wroteProse flag is false, and matchNarrative then treats the
//     candidate as no match, so every non-empty reconcile-produced justification holds
//     at least one non-blank prose line. Discounting the placeholder here is therefore
//     DEFENCE IN DEPTH — a backstop for a hand-edited or imported store, and for the
//     documented collision where a reviewer types the literal themselves. It is not
//     closing a live hole, and the guard that actually closes it is upstream.
//
//   - A DANGLING opener is a live hole. extractSection releases the whole quoted tail
//     as prose (see the elidedLine branch), so wroteProse is true and the excerpt
//     reaches this function as 100% tool-visible quoted example text. This is the
//     shape the fence scan below catches.
//
//     It catches it only because extractSection is made to GUARANTEE the marker. The
//     real opener survives on its own just when the block walk-up reaches it, and the
//     walk-up stops early on exactly the shape reviewers write: itemAt/headingAt read
//     the released view, so a quoted body starting with a list item or a heading is a
//     genuine block start and the opener stays one line above the excerpt. That
//     excerpt used to arrive marker-free and was accepted here as a permanent
//     dismissal's whole audit trail. extractSection now emits a synthetic ``` at the
//     head of any block that begins inside a released tail, which is what makes the
//     scan below unconditional rather than dependent on where the anchor happened to
//     land. Do not delete that emission on the theory that the document's own opener
//     covers it — usually it does not.
//
// Both are discounted on the same terms regardless: whether a permanent dismissal is
// auditable must not depend on whether the reviewing model closed its fence.
//
// SCOPE — the synthetic-marker guarantee is NOT RETROACTIVE, and cannot be made so
// from here. Record.StampID (internal/localdebt/record.go) hashes only
// file\x00line\x00problem; Justification is excluded, so a re-detected finding hashes
// to the same id, PersistForReconcile seeds seen[id] for every open and suppressing
// id, and the corrected record is never appended. Every excerpt persisted before the
// emission existed therefore keeps its marker-free text permanently, and this
// function still returns true for those — a permanent dismissal whose whole audit
// trail is quoted example text.
//
// That gap is repaired by DATA, not by code: `atcr debt backfill-justifications`
// replays each stored excerpt from its source review.md (cli/debt_backfill.go). It is
// a one-off command rather than a hook in the write path on purpose — refreshing on
// every reconcile would re-append a record whenever a reviewer reworded its narrative,
// and store growth would stop being bounded by finding count, which is the whole
// reason PersistForReconcile dedupes. So: this function is correct for records written
// after the emission landed, and correct for older ones only once the backfill has
// been run against a tree that still holds their review.md files.
//
// That "still holds their review.md files" clause is necessary but NOT sufficient,
// and the backfill now says so: a record whose review.md the producer's POLICY
// excludes — over the size cap, a symlink, a wholly-salvaged reply, a desynced bin
// list, or an anchor line the model discarded — is declined by the replay EVEN WITH
// THE TREE INTACT, so no backfill run can ever repair it. Those records keep their
// marker-free excerpt permanently and this function still returns false for them,
// exactly as for a pruned tree. The two are distinguishable in the backfill's report:
// `unresolved` counts both, and `policy unrepairable` names the half that restoring a
// file cannot fix.
//
// That second count is a PROVABLE SUBSET, not the whole class. It carries only the
// FILE-level refusals — a non-regular file, over the size cap, a wholly-salvaged
// reply, a desynced bin list — because those hold wherever the candidate sits and the
// record's own review dir is not derivable from the record. A record-level refusal,
// chiefly an anchor line the model discarded, is equally unrepairable but lands in the
// absent-tree half; the alternative read every namesake as a policy refusal and told
// the operator not to restore a file that restoring would fix
// (BackfillResult.PolicyUnrepairable, TD internal/localdebt/backfill.go:389).
func isRecordedRationale(justification string) bool {
	inFence := false
	var openC byte
	var openN int
	for _, line := range strings.Split(justification, "\n") {
		// Mirrors reconcile's fence grammar (internal/reconcile/justification.go:
		// isFenceMarker/fenceRun/closesFence) — the producer of the text being
		// read. The opener is tracked so an INNER fence (``` inside a ````md
		// quote) does not toggle the state off, and ~~~ fences are honored. An
		// unterminated opener leaves inFence set for the rest of the excerpt,
		// which is exactly the released tail that must not count.
		if c, n := fenceRunMarker(line); n >= 3 {
			if !inFence {
				inFence, openC, openN = true, c, n
			} else if c == openC && n >= openN {
				inFence = false
			}
			continue
		}
		if inFence {
			continue
		}
		if line = strings.TrimSpace(line); line != "" && line != reconcile.ElidedQuotePlaceholder {
			return true
		}
	}
	return false
}

// fenceRunMarker mirrors reconcile's fenceRun (internal/reconcile/justification.go):
// the character (` or ~) and length of the run that begins a line, after leading
// whitespace. Ported rather than shared because exporting it from reconcile
// would widen that package's API for one consumer; the mirror comment pins the
// two to each other.
func fenceRunMarker(line string) (c byte, n int) {
	t := strings.TrimLeft(line, " \t")
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return 0, 0
	}
	c = t[0]
	for n < len(t) && t[n] == c {
		n++
	}
	return c, n
}

// defaultDebtResolveDir is the .atcr/-scoped local TD store, rooted at the current
// working directory (localdebt's Root: "." convention). Since Plan 35.13 it is the
// shared --dir default for ALL FIVE debt subcommands, not just resolve: list, add,
// and dashboard used to read a separate .planning/-scoped store, and no atcr code
// reads that store any more.
var defaultDebtResolveDir = localdebt.DefaultDir(".")

// resolveSeverities is the validated --severity enum, matching the set used
// elsewhere in cli/debt.go.
var resolveSeverities = map[string]bool{"CRITICAL": true, "HIGH": true, "MEDIUM": true, "LOW": true}

// resolveStatuses is the validated --status enum for a mark action. Every value is
// terminal (isClosedStatus folds them out): "resolved" means the code was actually
// fixed; "wontfix" (Epic 24.0) dismisses a false-positive/accepted pattern so agents
// stop re-surfacing it; "unreproducible" records that the finding was investigated
// and could not be reproduced; "attempts-exhausted" records that the fix attempts ran
// out without a resolution. "deferred" is intentionally excluded — it is written by
// other paths, not by an explicit resolve.
//
// The last two are Story 36.0's ground-truth outcomes. They exist because
// "confirmed real and fixed", "was never real" and "real but unfixed" are three
// different facts about the reviewer that raised the finding, and a store that
// recorded only the first could not tell them apart. The `--reason` text is that
// signal's payload, which is why the gate below requires it for both.
var resolveStatuses = map[string]bool{
	localdebt.StatusResolved:          true,
	localdebt.StatusWontfix:           true,
	localdebt.StatusUnreproducible:    true,
	localdebt.StatusAttemptsExhausted: true,
}

// resolveStatusList renders the accepted values for an error message, derived
// from the map rather than retyped. A hand-written "resolved|wontfix" literal is
// exactly what went stale when this enum grew: the value was accepted while the
// rejection message still named two.
func resolveStatusList() string {
	out := make([]string, 0, len(resolveStatuses))
	for s := range resolveStatuses {
		out = append(out, s)
	}
	sort.Strings(out)
	return strings.Join(out, "|")
}

// newDebtResolveCmd builds `atcr debt resolve [id]`: the .atcr/-scoped resolver surface
// the debt-resolve skill route shells out to. It lists open items from the local TD
// store (deterministically sorted for the skill's selection rule) and records
// resolution outcomes as append-only status records. The actual fix cycle
// (RED→GREEN→ADVERSARIAL→REFACTOR) is agent-driven in skills/atcr/debt-resolve.md;
// this subcommand is the store's read/mark-resolved contract, never a code editor.
func newDebtResolveCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resolve [id]",
		Short: "List and mark-resolve items in the local TD store",
		Long: "atcr debt resolve reads the local technical-debt store (.atcr/debt/,\n" +
			"populated by atcr reconcile and atcr debt add) and lists open items for the\n" +
			"debt-resolve skill route to fix — the same store list, add, dashboard, and\n" +
			"compact read. Pass the id positionally to record a resolution\n" +
			"(`atcr debt resolve <id>`); the id is the leading column of `atcr debt list`,\n" +
			"which is also the command to use for browsing the full backlog.",
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: runDebtResolve,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().Bool("json", false, "emit the selected items as a JSON array")
	cmd.Flags().String("severity", "", "filter by severity (exact, case-insensitive: CRITICAL|HIGH|MEDIUM|LOW)")
	cmd.Flags().Int("max", 10, "action cap: how many items are selected to act on (0 = no cap). Distinct from debt dashboard --top, which is a ranked-display cutoff over a full aggregation — and where 0 suppresses the list rather than removing the cap")
	cmd.Flags().String("status", "resolved", "terminal status to record for the positional id ("+resolveStatusList()+")")
	cmd.Flags().String("reason", "", "justification recorded on the resolution record; replaces any existing justification. Required for every status other than resolved")
	// The retired flags fail with guidance, not a bare pflag "unknown flag":
	// --resolve <id> stuttered against the subcommand name and is now the
	// positional form; --list duplicated `atcr debt list`.
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		msg := err.Error()
		switch {
		case strings.Contains(msg, "unknown flag: --resolve"):
			return usageError(fmt.Errorf("--resolve was removed: pass the id positionally — `atcr debt resolve <id>`"))
		case strings.Contains(msg, "unknown flag: --list"):
			return usageError(fmt.Errorf("--list was removed: browse the backlog with `atcr debt list`"))
		default:
			return usageError(err)
		}
	})
	return markAXIDefault(cmd)
}

func runDebtResolve(cmd *cobra.Command, args []string) error {
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}

	var id string
	if len(args) > 0 {
		id = strings.TrimSpace(args[0])
		// An empty positional (`atcr debt resolve ""`) is a mark attempt with no
		// id, not a list request: reject it rather than silently falling through
		// to the list view.
		if id == "" {
			return usageError(fmt.Errorf("atcr debt resolve requires a non-empty id"))
		}
	}
	// --status/--reason only mean something for a mark action; without an id they
	// would be silently ignored (dropping the user's dismissal intent and skipping
	// --status validation). Reject that combination rather than fall through to list.
	if id == "" {
		var provided []string
		if cmd.Flags().Changed("status") {
			provided = append(provided, "--status")
		}
		if cmd.Flags().Changed("reason") {
			provided = append(provided, "--reason")
		}
		if len(provided) == 1 {
			return usageError(fmt.Errorf("%s requires an id: atcr debt resolve <id>", provided[0]))
		}
		if len(provided) > 1 {
			return usageError(fmt.Errorf("%s require an id: atcr debt resolve <id>", strings.Join(provided, ", ")))
		}
	}
	if id != "" {
		// --json/--severity/--max only affect the list renderer, which the mark branch
		// never reaches; combined with an id they would be silently ignored. Reject
		// the combination, symmetric with --status/--reason without an id above.
		var listOnly []string
		for _, name := range []string{"json", "severity", "max"} {
			if cmd.Flags().Changed(name) {
				listOnly = append(listOnly, "--"+name)
			}
		}
		if len(listOnly) > 0 {
			return usageError(fmt.Errorf("%s cannot be used when marking an item (atcr debt resolve <id>)", strings.Join(listOnly, ", ")))
		}
		status := strings.ToLower(strings.TrimSpace(mustFlag(cmd, "status")))
		if !resolveStatuses[status] {
			return usageError(fmt.Errorf("invalid --status %q: expected %s", status, resolveStatusList()))
		}
		return markDebtResolved(cmd, dir, id, status, mustFlag(cmd, "reason"))
	}

	sev := strings.ToUpper(mustFlag(cmd, "severity"))
	if sev != "" && !resolveSeverities[sev] {
		return usageError(fmt.Errorf("invalid --severity %q: expected CRITICAL|HIGH|MEDIUM|LOW", mustFlag(cmd, "severity")))
	}
	limit, _ := cmd.Flags().GetInt("max")
	// --max documents only "0 = no cap"; a negative value would otherwise fall
	// through the `limit > 0` cap check as a silent no-cap. Reject it the way
	// debt add rejects a negative --est.
	if limit < 0 {
		return usageError(fmt.Errorf("invalid --max %d: expected a non-negative number", limit))
	}

	// An unfinished conversion is told on stderr so stdout stays the worklist.
	var res localdebt.ReadResult
	open, err := selectOpenDebt(dir, sev, limit, localdebt.ReadOpts{Writer: cmd.ErrOrStderr(), Result: &res})
	if err != nil {
		return fmt.Errorf("atcr debt resolve: failed to read local debt store: %w", err)
	}
	if res.ConversionUnfinished {
		noteConversionUnfinished(cmd.ErrOrStderr())
	}

	if jsonOut, _ := cmd.Flags().GetBool("json"); jsonOut {
		return renderDebtJSON(cmd.OutOrStdout(), open)
	}
	if axiFromContext(cmd.Context()) {
		return renderResolveListAXI(cmd, dir, open)
	}
	return renderResolveList(cmd.OutOrStdout(), dir, open)
}

// renderResolveListAXI writes the resolve worklist's agent-path result: one
// row per open item with the minimal default fields (id, severity, file,
// line — the location a fix needs), the store read named, and the definitive
// empty state. Every item is open by construction, so no status column.
func renderResolveListAXI(cmd *cobra.Command, dir string, recs []localdebt.Record) error {
	items := make([]toon.Object, 0, len(recs))
	for _, r := range recs {
		items = append(items, toon.NewObject(
			toon.Field{Key: "id", Value: r.ID},
			toon.Field{Key: "severity", Value: r.Severity},
			toon.Field{Key: "file", Value: r.File},
			toon.Field{Key: "line", Value: r.Line},
		))
	}
	return writeAXIResult(cmd.OutOrStdout(), axiResult{
		Summary:   []toon.Field{{Key: "store", Value: dir}},
		List:      true,
		Items:     items,
		EmptyHelp: "atcr review",
		Help:      renderSuggestions(suggestDebtResolveList, debtAXIInvocation(cmd)),
	})
}

// isClosedStatus reports whether a record CARRIES a terminal status marker. The
// reconcile hook writes records with an empty status (open); a
// resolution/deferral/dismissal record carries an explicit terminal status.
// Applied to the record FoldRecords selected for an id, it answers whether the
// ITEM is currently closed — which is not the same as closed forever, since only
// wontfix survives a re-detection (localdebt.IsSuppressingStatus).
func isClosedStatus(status string) bool {
	return localdebt.IsClosedStatus(status)
}

// selectOpenDebt folds the append-only record stream by id into the open backlog.
// An id is open unless its effective record carries a terminal status; the displayed
// record is the effective occurrence FoldRecords keeps. It reuses
// localdebt.FoldRecords so this resolve list, Compact, and AggregateQualitySignal
// share ONE precedence rule — a finding re-raised across runs under the same id can
// no longer rank/filter on the first occurrence here while the quality signal
// aggregates the last.
//
// Closure is NOT permanent, and this function needs no special case to express
// that: FoldRecords is recency-aware, so a re-detection appended after a
// `resolved` or `deferred` record IS the effective record and passes the filter
// below as an ordinary open item. Only `wontfix` survives re-detection, because
// only it suppresses. The behavior therefore lives entirely in the fold, and the
// coupled write-side half is persistLocalDebt's dedup seed — without it no
// re-detection is ever appended and this filter has nothing new to admit.
//
// Records whose effective occurrence has no File are skipped (nothing to
// display/act on). Results are sorted severity DESC then ts ASC (oldest first) and
// capped at max — the deterministic selection rule the skill route documents.
//
// # Two passes, deliberately
//
// Pass 1 (selectOpenIDs) folds minimal localdebt.Summary values to decide WHICH
// ids are open, in what order, and where the --max cap falls. Pass 2
// (hydrateOpenDebt) re-reads the store retaining full Records only for those ids.
// Peak retained memory becomes O(distinct ids x Summary) + O(selected ids x
// Record) instead of O(all history x Record).
//
// This doubles read I/O, and that is an accepted trade rather than an oversight:
// Plan 35.13 Decision 5 establishes that the store's ceiling is MEMORY, not CPU —
// encoding/json sustains ~100 MB/s on records this size, so two streaming passes
// at the 100 MB auto-compaction threshold cost well under a second, while peak
// resident drops by roughly an order of magnitude. Do not "optimize" this back
// into a single full-record read.
func selectOpenDebt(dir string, severity string, limit int, opts localdebt.ReadOpts) ([]localdebt.Record, error) {
	sums, err := localdebt.ReadSummaries(dir, opts)
	if err != nil {
		return nil, err
	}
	return hydrateOpenDebt(dir, selectOpenIDs(sums, severity, limit), opts)
}

// selectOpenIDs is pass 1: the whole selection rule, pure and unit-testable. It
// returns the ids of the open backlog in final display order, so the sort applied
// here — not pass 2's read order — is authoritative.
//
// The closed test is isClosedStatus, NOT IsSettledStatus: the no-arg `debt resolve` list is
// the fix WORKLIST, and a deferred item is deliberately off it until something
// re-detects it — that is what deferring means. A deferred item remains live in
// `debt list`/`dashboard` and closeable by id; those are different questions,
// answered by different predicates (localdebt/record.go).
func selectOpenIDs(sums []localdebt.Summary, severity string, limit int) []string {
	folded := localdebt.FoldSummaries(sums)
	open := make([]localdebt.Summary, 0, len(folded))
	for _, s := range folded {
		if isClosedStatus(s.Status) || !s.HasFile {
			continue
		}
		if severity != "" && strings.ToUpper(s.Severity) != severity {
			continue
		}
		open = append(open, s)
	}

	sort.SliceStable(open, func(i, j int) bool {
		ri, rj := severityRank(open[i].Severity), severityRank(open[j].Severity)
		if ri != rj {
			return ri > rj
		}
		return open[i].Timestamp < open[j].Timestamp
	})
	if limit > 0 && len(open) > limit {
		open = open[:limit]
	}

	ids := make([]string, 0, len(open))
	for _, s := range open {
		ids = append(ids, s.ID)
	}
	return ids
}

// hydrateOpenDebt is pass 2: walk the store shard by shard and retain full records
// ONLY for the selected ids, then return them in the order pass 1 chose.
//
// Record files (month shards, then event files) are enumerated by the same
// localdebt.RecordFiles, in the same order, that ReadAll uses, so pass 2 sees
// exactly the file set pass 1 did. The retained records are re-folded, which is what preserves the documented
// display rule: the record shown is the effective occurrence FoldRecords keeps
// (the last open one for the id), not the first one encountered.
//
// A missing store directory is empty, not an error, matching ReadAll.
//
// When pass 2 materializes fewer records than pass 1 selected — a concurrent
// `debt resolve <id>` or `debt compact` landed between the two reads — it
// notes the shortfall count on opts.Writer (when set), so a short worklist is
// distinguishable from a short backlog.
func hydrateOpenDebt(dir string, ids []string, opts localdebt.ReadOpts) ([]localdebt.Record, error) {
	// Re-assert pass 1's predicate against pass 2's fold. Normally a no-op — both
	// folds see the same records and agree. It matters when they do NOT: the two
	// passes are separate reads, so a concurrent `debt resolve <id>` or
	// `reconcile` appending between them can make an id's effective record terminal
	// after pass 1 selected it, and without this the closed item would still be
	// printed as an open worklist row.
	return hydrateDebtIDs(dir, ids, opts, func(r localdebt.Record) bool {
		return !isClosedStatus(r.Status) && r.File != ""
	})
}

// collectDebtIDRecords is the shared shard-walk behind the two-pass debt reads:
// it streams every record file in dir (month shards and event files) one file at
// a time and retains the RAW (unfolded) records for the wanted ids, so peak memory
// is one file plus the wanted ids' own history rather than the whole store. hydrateDebtIDs folds
// the same walk (walkDebtIDRecords) for the worklist; markDebtResolved calls it directly for its single
// target id.
//
// Every error leaving this function is redacted, the way localdebt.ReadAll
// redacts the read path this replaced: an EACCES here carries the absolute,
// username-bearing shard path, and reaching the user unredacted would be a
// regression against the store package's SECURITY contract.
//
// Like ReadAll, it first finishes a committed conversion (EST-13224), filling
// opts.Result when set, even for an empty ids. It writes noteConversionUnfinished
// to opts.Writer when the conversion stays unfinished; a nil Writer skips the note.
// hydrateDebtIDs, whose pass 1 already did both, walks the files through
// walkDebtIDRecords instead, so the note is said once.
func collectDebtIDRecords(dir string, ids []string, opts localdebt.ReadOpts) ([]localdebt.Record, error) {
	if opts.Result == nil {
		opts.Result = &localdebt.ReadResult{}
	}
	if err := localdebt.FinishPendingConversionForRead(dir, opts); err != nil {
		return nil, redactFinishErr(err)
	}
	if opts.Result.ConversionUnfinished && opts.Writer != nil {
		noteConversionUnfinished(opts.Writer)
	}
	return walkDebtIDRecords(dir, ids, opts)
}

// redactFinishErr is localdebt.RedactPathErr for a conversion-finish error.
// RedactPathErr keeps only the path error, so an error whose path is already a base
// name is returned as it is: its wrapping carries the advice on removing .convert.
func redactFinishErr(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) && pe.Path == filepath.Base(pe.Path) {
		return err
	}
	return localdebt.RedactPathErr(err)
}

// walkDebtIDRecords is collectDebtIDRecords's shard walk without the conversion
// finish, for a pass 2 whose pass 1 already ran it.
func walkDebtIDRecords(dir string, ids []string, opts localdebt.ReadOpts) ([]localdebt.Record, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	wanted := make(map[string]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}

	files, err := localdebt.RecordFiles(dir)
	if err != nil {
		return nil, err
	}
	var retained []localdebt.Record
	for _, f := range files {
		recs, err := localdebt.ReadRecords(f, opts)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, localdebt.RedactPathErr(err)
		}
		for _, r := range recs {
			if wanted[r.ID] {
				retained = append(retained, r)
			}
		}
	}
	return retained, nil
}

// hydrateDebtIDs is the shared pass 2 for every two-pass debt read: the resolve
// worklist (hydrateOpenDebt), `debt list` (selectDebtForList) and the
// dashboard's Top Priority rows (runDebtDashboard).
//
// keep re-asserts the caller's pass-1 predicate against pass 2's fold; nil keeps
// every hydrated id, which is what `debt list` needs — it renders closed and
// location-less records, so dropping them here would silently shorten the table.
func hydrateDebtIDs(dir string, ids []string, opts localdebt.ReadOpts, keep func(localdebt.Record) bool) ([]localdebt.Record, error) {
	retained, err := walkDebtIDRecords(dir, ids, opts)
	if err != nil {
		return nil, err
	}

	byID := make(map[string]localdebt.Record, len(ids))
	for _, r := range localdebt.FoldRecords(retained) {
		if keep != nil && !keep(r) {
			continue
		}
		byID[r.ID] = r
	}
	out := make([]localdebt.Record, 0, len(ids))
	for _, id := range ids {
		// An id selected by pass 1 and absent here was closed or removed between
		// the passes; dropping it is correct — the worklist must not offer it.
		if r, ok := byID[id]; ok {
			out = append(out, r)
		}
	}
	// But it must not be dropped SILENTLY: a worklist shortened by a concurrent
	// close/compact between the passes reads exactly like a short backlog, with
	// exit code 0 either way. Say on stderr how many selected ids could not be
	// hydrated. Best-effort: a nil Writer (unit callers) skips the note.
	if missing := len(ids) - len(out); missing > 0 && opts.Writer != nil {
		_, _ = fmt.Fprintf(opts.Writer,
			"note: %d selected item(s) were not found when re-reading the store (closed or compacted between passes)\n",
			missing)
	}
	return out, nil
}

// severityRank orders severities for selection: CRITICAL > HIGH > MEDIUM > LOW.
// Unknown severities sort last (rank 0).
func severityRank(s string) int {
	switch strings.ToUpper(s) {
	case "CRITICAL":
		return 4
	case "HIGH":
		return 3
	case "MEDIUM":
		return 2
	case "LOW":
		return 1
	default:
		return 0
	}
}

// renderResolveList writes an aligned table of open items for the skill route to
// select from. An empty selection prints a clear "no items" line naming the
// store dir it read — the same hint `debt add` prints on a write — so reading
// the wrong store is distinguishable from an empty backlog. Exits 0 either way.
//
// Every column passes through the same sanitizers renderDebtTable uses
// (debtIDCell, cell, listProblem): a stray tab or CR in a store field must not tear
// a tabwriter row, and an empty id (a hand-edited store is the only source)
// renders as "-" rather than a blank leading column.
func renderResolveList(w io.Writer, dir string, recs []localdebt.Record) error {
	if len(recs) == 0 {
		_, err := fmt.Fprintf(w, "No items to resolve (no open items in %s).\n", dir)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "ID\tSEVERITY\tFILE\tLINE\tPROBLEM"); err != nil {
		return err
	}
	for _, r := range recs {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			debtIDCell(r.ID), cell(r.Severity), cell(r.File), r.Line, cell(listProblem(r))); err != nil {
			return err
		}
	}
	return tw.Flush()
}

// maxReasonBytes bounds a --reason justification. It sits well under the store's 1 MiB
// per-line read cap (internal/localdebt maxLineBytes) so a justification can never push
// a record over the limit and be silently dropped on read.
const maxReasonBytes = 4 << 10 // 4 KiB

// markDebtResolved records an append-only resolution for id: it copies the item's
// first open record, unions the Reviewers attribution of every open record for the
// id (and picks the most recent non-empty Model) so AggregateQualitySignal credits
// every persona that raised the finding, stamps a terminal status/timestamp, and
// appends it so the fold in selectOpenDebt drops the item from the open list. The
// stable id is preserved (never re-stamped) so the resolution lines up with the
// original finding.
func markDebtResolved(cmd *cobra.Command, dir, id, status, reason string) error {
	// A --reason is stored verbatim as the record's Justification. The store bounds a
	// single JSONL line at maxLineBytes (1 MiB) on read and silently drops any line
	// over that limit, so an unbounded reason could make a finding unreadable. Reject
	// oversized justifications up front, well under the read cap, before touching the
	// store.
	if len(reason) > maxReasonBytes {
		return usageError(fmt.Errorf("--reason too long: %d bytes exceeds the %d-byte limit", len(reason), maxReasonBytes))
	}
	// Hydrate only the target id's own records: collectDebtIDRecords streams the
	// shards one file at a time and retains just this id's history, so peak memory
	// stays one shard plus one id — the same MEMORY ceiling selectOpenDebt's
	// two-pass selection argues for — instead of ReadAll materializing the entire
	// store to answer a single-id question. Indexed or streaming ID lookup is
	// tracked separately by the compaction/GC work at localdebt.Compact
	// (internal/localdebt/store.go:1066).
	recs, err := collectDebtIDRecords(dir, []string{id}, localdebt.ReadOpts{Writer: cmd.ErrOrStderr()})
	if err != nil {
		return fmt.Errorf("atcr debt resolve: failed to read local debt store: %w", err)
	}
	rec, closedStatus, err := buildDebtResolution(recs, id, status, reason)
	if err != nil {
		return err
	}
	// Concurrency-tolerant, not lock-protected: the item is already settled, so this
	// invocation reports and no-ops instead of appending another terminal record.
	// Two concurrent invocations can each pass this check before either appends (the
	// accepted TD-004 no-lock stance). Since epic 24.0 those two records need not be
	// identical duplicates: one may be --status resolved and the other --status
	// wontfix, so the durable trail can carry divergent terminal claims for one id.
	// The reported status comes from localdebt.FoldRecords, which resolves divergent
	// terminals by precedence (wontfix outranks resolved) rather than by shard read
	// order — so it is well-defined, not order-dependent.
	if closedStatus != "" {
		if axiFromContext(cmd.Context()) {
			return writeDebtResolveMarkAXI(cmd, id, closedStatus, false)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s is already closed as %s; nothing to do.\n", id, closedStatus)
		return nil
	}
	if err := appendDebtResolution(dir, rec, "atcr debt resolve"); err != nil {
		return err
	}
	if axiFromContext(cmd.Context()) {
		return writeDebtResolveMarkAXI(cmd, id, status, true)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Marked %s %s.\n", id, status)
	return nil
}

// writeDebtResolveMarkAXI is the mark action's agent-path receipt: the id, the
// status it now carries, and whether this invocation wrote anything — a
// reported no-op on an already-settled item is changed: false, not a second
// success that reads like a second write.
func writeDebtResolveMarkAXI(cmd *cobra.Command, id, status string, changed bool) error {
	return writeAXIResult(cmd.OutOrStdout(), axiResult{
		Summary: []toon.Field{
			{Key: "id", Value: id},
			{Key: "status", Value: status},
			{Key: "changed", Value: changed},
		},
		Help: renderSuggestions(suggestDebtResolve, debtAXIInvocation(cmd)),
	})
}

// buildDebtResolution is the record-building half of markDebtResolved, shared with
// `atcr debt sync-outcomes` so both write an outcome the same way. recs is the
// id's raw history (collectDebtIDRecords). It returns the resolution record to
// append, or a non-empty closedStatus when the id is already settled and nothing
// should be appended.
func buildDebtResolution(recs []localdebt.Record, id, status, reason string) (rec localdebt.Record, closedStatus string, err error) {

	// The already-closed guard tests the FOLDED effective status, not the presence
	// of a terminal record somewhere in history. Scanning all history would refuse
	// to close a regressed id a second time — permanently, since a resolution
	// record for it always exists — so a finding that came back could never be
	// closed again.
	// FoldRecords emits exactly one record per id, so this both decides the guard
	// and supplies the record to copy. Divergent terminal records can coexist for
	// one id (the no-lock TD-004 window markDebtResolved documents); the fold
	// already resolves them by precedence rather than shard read order, so the
	// reported status is deterministic — wontfix outranks resolved/deferred.
	var effective *localdebt.Record
	for _, f := range localdebt.FoldRecords(recs) {
		if f.ID == id {
			r := f
			effective = &r
			break
		}
	}
	// Refusal is gated on SETTLED, not merely closed. `deferred` carries a terminal
	// marker but means "not now", and every other view treats it as live debt — so
	// gating on isClosedStatus would leave a deferred item permanently unactionable:
	// refused here as already closed, while `debt list` and the dashboard kept
	// showing it as outstanding work. Deciding to fix or dismiss a deferred item
	// later is exactly what deferring is for.
	var alreadyClosed bool
	if effective != nil && localdebt.IsSettledStatus(effective.Status) {
		alreadyClosed = true
		// Print the status the gate actually MATCHED, not the raw store text:
		// IsSettledStatus lowercases and trims before comparing, so a stored
		// "  ReSoLvEd  " settles the item — and the store is the world-appendable
		// .atcr/debt/, so its text is untrusted input that must never be echoed
		// verbatim to the terminal.
		closedStatus = strings.ToLower(strings.TrimSpace(effective.Status))
	}

	// The resolution copies the EFFECTIVE record — the same one the list rendered
	// and the user acted on — not the first open record in read order. After a
	// regression those differ: StampID excludes severity so a re-settled severity
	// keeps the id, and copying the original would stamp the resolution with the
	// superseded severity, fix, estimate and evidence. Compaction then makes that
	// stale record the id's live one. The copy happens below, once the id is
	// known to name a live, located item.
	var reviewers []string
	seenReviewer := make(map[string]bool)
	var model string
	for i := range recs {
		if recs[i].ID != id {
			continue
		}
		// SETTLED, not merely closed, matching the guard above: a `deferred` record is
		// live debt and its attribution counts. Skipping it here would resolve a
		// deferred item with an EMPTY reviewer union, denying every persona that
		// raised the finding its confirmed credit in the quality signal.
		if localdebt.IsSettledStatus(recs[i].Status) {
			continue
		}
		// Union attribution across every live record for the id: the same finding can
		// be re-raised by later reconcile runs as distinct open records under one
		// stable id, and AggregateQualitySignal reads only the terminal record
		// (foldTerminalByID) — stamping just the first open record's Reviewers would
		// deny the later runs' personas their dismissed/confirmed credit. Dedupe
		// first-seen so the order is deterministic.
		for _, rv := range recs[i].Reviewers {
			if !seenReviewer[rv] {
				seenReviewer[rv] = true
				reviewers = append(reviewers, rv)
			}
		}
		// The terminal record carries a single Model, and AggregateQualitySignal
		// buckets every credited persona by it — so the choice materially affects
		// attribution. Prefer the most recent open record's non-empty Model (stream
		// order is append order, so last non-empty wins): it reflects the latest
		// run's attribution, while a later attribution-less record never blanks an
		// earlier model (an empty Model is excluded from every signal row).
		if strings.TrimSpace(recs[i].Model) != "" {
			model = recs[i].Model
		}
	}
	if alreadyClosed {
		return localdebt.Record{}, closedStatus, nil
	}
	// A nil effective record is the true "no such id" case. An id that DOES
	// resolve but whose effective record carries no File is a different defect:
	// the item renders as live work in `debt list` and the dashboard, so
	// reporting it as nonexistent would send the operator hunting for an id
	// that is right there — name the actual problem instead.
	if effective == nil {
		return localdebt.Record{}, "", fmt.Errorf("no open technical-debt item with id %q in the local store", id)
	}
	if effective.File == "" {
		return localdebt.Record{}, "", fmt.Errorf("id %q has no file location and cannot be resolved; it must be corrected in the store", id)
	}
	orig := *effective
	// Every status other than `resolved` requires a rationale. The condition is
	// written against StatusResolved rather than as a list of the statuses that
	// DO need one, so a sixth status inherits the gate the moment it joins
	// resolveStatuses — with no edit here, which is where the old wontfix-only
	// literal would have silently let one through.
	//
	// `resolved` is the exception because the fix itself is the explanation and
	// the diff records it. For every other status the text is the only evidence
	// that survives: it is what makes the TD lifecycle usable as ground truth
	// for lens scoring rather than just a state flag.
	//
	// The isRecordedRationale escape hatch is scoped to `wontfix`, which is the
	// status it was written for (see its doc block). Letting it satisfy the two
	// Story 36.0 statuses would defeat the gate in the COMMON case, not an edge
	// one: reconcile enriches ordinary findings with a Justification, so an
	// operator could close an item as `attempts-exhausted` with no input at all
	// and the reviewer's own finding text would be persisted and later read back
	// as the operator's attempt trail. That is worse than an empty signal — it
	// is a fabricated one, and it is circular, since the ground-truth record
	// would then be quoting the very reviewer it is meant to score.
	//
	// The scoping is also what makes ClosedStatusRank's ordering rationale true:
	// that chain ranks by certainty of carrying a human-typed --reason, which is
	// only a real guarantee for these two statuses while this branch has no
	// bypass.
	storedRationaleStandsIn := status == localdebt.StatusWontfix && isRecordedRationale(orig.Justification)
	// A TYPED --reason clears the same content bar as a STORED justification
	// standing in for one. The typed path used to clear only a whitespace check,
	// so `--reason '(triple backtick)'` stored fence text as the ground-truth
	// rationale the lens scoring reads back — while the same text arriving via a
	// stored justification was rejected. isRecordedRationale takes a plain string
	// and needs no new plumbing, so the fence/placeholder discount applies
	// symmetrically, and the rejection is the same usage error the empty case gets.
	typedRationaleUsable := strings.TrimSpace(reason) != "" && isRecordedRationale(reason)
	if status != localdebt.StatusResolved && !typedRationaleUsable && !storedRationaleStandsIn {
		return localdebt.Record{}, "", usageError(fmt.Errorf("--status %s requires --reason <justification>", status))
	}

	now := time.Now().UTC().Format(time.RFC3339)
	rec = orig
	// Assign only a non-empty union, symmetric with Model below: an empty union
	// means no live record carried attribution, and blanking the copied record's
	// Reviewers would destroy credit rather than decline to add any.
	if len(reviewers) > 0 {
		rec.Reviewers = reviewers
	}
	if model != "" {
		rec.Model = model
	}
	rec.RunID = now + "-" + status
	rec.Timestamp = now
	rec.Status = status
	rec.ResolvedAt = now
	// The copied record is the FOLDED one, so it carries the id's aggregate
	// counters — which this record must not duplicate. A resolution is a status
	// marker, not an occurrence: leaving them set would let the fold count the
	// carried total AND the still-present detection record it was derived from,
	// inflating Occurrences on every resolve. The counters live on the id's
	// effective record alone, the same rule retainForCompaction applies to the
	// resolution trail it retains (internal/localdebt/store.go).
	rec.Occurrences = 0
	rec.FirstSeen = ""
	rec.CountedThrough = ""
	// A supplied --reason records why the finding was dismissed/resolved and
	// replaces any justification the item already carried (e.g. reconcile
	// enrichment); an empty reason preserves the existing justification, never
	// blanking it.
	if r := strings.TrimSpace(reason); r != "" {
		rec.Justification = r
		// Write-time fold for a REPEATED attempts-exhausted checkpoint. The
		// effective record is already attempts-exhausted, so this resolve is a
		// continuation of the SAME checkpoint, not a new finding — and compaction
		// retains exactly ONE superseded rationale-bearing record per id, so a
		// second AE record carrying only its own --reason would displace the
		// first checkpoint's typed rationale at the next compaction, silently.
		// Carrying the prior reason forward in the NEW record's Justification
		// means the single trail slot holds the whole AE trail. This is strictly
		// append-only: the prior record is never rewritten (the TD-004 no-lock
		// stance), and the whole-record MaxRecordBytes check below still bounds
		// the grown justification.
		//
		// LIMITATION, recorded deliberately: this fold covers the
		// attempts-exhausted -> attempts-exhausted continuation only. Other
		// multi-checkpoint sequences (AE -> resolved -> AE, or AE between two
		// different terminal statuses) still leave more rationale-bearing
		// records than the one trail slot retains, and compaction drops all but
		// the highest-ranked one. Universal preservation would be the honest
		// case for retaining N rationale records per id instead; that decision
		// belongs to the retention row, not here.
		if status == localdebt.StatusAttemptsExhausted &&
			strings.EqualFold(strings.TrimSpace(orig.Status), localdebt.StatusAttemptsExhausted) {
			if prior := strings.TrimSpace(orig.Justification); prior != "" && prior != r {
				rec.Justification = prior + "\n\n" + r
			}
		}
	}
	return rec, "", nil
}

// appendDebtResolution appends a resolution record built by buildDebtResolution.
// prefix names the command in the error text.
func appendDebtResolution(dir string, rec localdebt.Record, prefix string) error {
	// Bound the ENCODED record before appending, the same rule `debt add` enforces
	// (cli/debt_add.go): the resolution copies the finding verbatim and adds the
	// terminal fields, so a finding whose own record sits just under the read cap
	// tips its resolution line OVER localdebt.MaxRecordBytes. Every read path skips
	// a line that long — the resolution would be written, invisible forever, and
	// the item would stay open while the command reported success. maxReasonBytes
	// bounds only the --reason slice of the record; this bounds the whole thing.
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("%s: failed to encode resolution: %w", prefix, err)
	}
	if len(line)+1 > localdebt.MaxRecordBytes {
		return usageError(fmt.Errorf(
			"resolution record is too large to store: %d bytes encoded, cap is %d (the store skips longer lines on read, so the item would stay open while reported resolved)",
			len(line)+1, localdebt.MaxRecordBytes))
	}
	if err := localdebt.Append(dir, rec); err != nil {
		return fmt.Errorf("%s: failed to record resolution: %w", prefix, err)
	}
	return nil
}
