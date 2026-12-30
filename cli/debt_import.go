package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/gitexec"
	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/registry"
)

// importRunSuffix ends the run id of every imported record, so an import's
// records are legible in the raw store beside reconcile's and add's.
const importRunSuffix = "-import"

// importSectionDate reads the date of a `### [<date>] From: ...` heading.
var importSectionDate = regexp.MustCompile(`^###\s+\[([^\]]+)\]`)

// importDateLayouts are the section-date spellings in use: ISO, and the long
// form a few older sections carry ("September 17, 2026").
var importDateLayouts = []string{"2006-01-02", "January 2, 2006"}

// importAppend writes one imported record; a test replaces it to stop a run
// part way through.
var importAppend = localdebt.Append

func newDebtImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import <README>",
		Short: "Import a technical-debt README table into the local TD store",
		Long: "atcr debt import reads every item row of a technical-debt README table\n" +
			"and writes it to the local TD store (either layout) with its status\n" +
			"([ ] open, [/] deferred, [x] resolved, [-] unreproducible) and attempts.\n\n" +
			"A record's time and run id come from the date of the row's\n" +
			"`### [date]` section, never the clock, so importing the same table\n" +
			"again writes nothing. Rows that hash to one id are merged (the newest\n" +
			"section's row is kept); rows that cannot be imported as written are\n" +
			"rejected and listed. imported + merged + rejected is every item row.\n" +
			"Control characters in a cell are stripped. --dry-run writes nothing.",
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: runDebtImport,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().Bool("dry-run", false, "report what would be imported without changing the store")
	// AXI-capable (epic 165.2.1 T4): the agent path prints the counts and the
	// rows not imported as written as TOON; the human report is unchanged.
	return markAXIDefault(cmd)
}

// debtImportRow is one parsed item row and what the import made of it.
type debtImportRow struct {
	Item localdebt.TDItem
	// Record is the record the row imports as (Imported and Merged rows).
	Record localdebt.Record
	// Reason says why a Rejected row was rejected.
	Reason string
	// KeptLine is the README line of the row a Merged row was merged into.
	KeptLine int
}

// debtImportPlan sorts every parsed item row into exactly one of three lists.
type debtImportPlan struct {
	Imported, Merged, Rejected []debtImportRow
}

func runDebtImport(cmd *cobra.Command, args []string) error {
	readme := args[0]
	f, err := os.Open(readme)
	if err != nil {
		return fmt.Errorf("atcr debt import: %w", localdebt.RedactPathErr(err))
	}
	items, err := localdebt.ParseTDItems(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("atcr debt import: reading %s: %w", filepath.Base(readme), err)
	}
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	source, err := importSource(cmd.Context(), readme, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	plan, err := planDebtImport(items, source)
	if err != nil {
		return err
	}

	// Skip every record the store already holds, so a rerun (or the rest of an
	// interrupted run) writes only what is missing and changes no file.
	stored, err := storedImportSources(dir, cmd.ErrOrStderr())
	if err != nil {
		return fmt.Errorf("atcr debt import: reading the store: %w", err)
	}
	pending, earlier := pendingImports(plan, stored)
	// The rest of an interrupted run is written with the source its first records
	// carry, or not at all, so one import never holds two sources. This is decided
	// before the first append, so a refusal writes nothing.
	if len(pending) > 0 {
		use, err := retrySource(source, earlier)
		if err != nil {
			return err
		}
		if use != source {
			if plan, err = planDebtImport(items, use); err != nil {
				return err
			}
			pending, _ = pendingImports(plan, stored)
		}
	}

	dryRun, _ := cmd.Flags().GetBool("dry-run")
	written := 0
	if !dryRun {
		for _, rec := range pending {
			if err := importAppend(dir, rec); err != nil {
				return fmt.Errorf("atcr debt import: wrote %d of %d records: %w", written, len(pending), err)
			}
			written++
		}
	}
	if axiFromContext(cmd.Context()) {
		return writeDebtImportAXI(cmd, plan, len(items), len(pending), written, dryRun)
	}
	writeDebtImportReport(cmd.OutOrStdout(), plan, len(items), len(pending), written, dryRun)
	return nil
}

// planDebtImport turns parsed rows into records and sorts each row into
// Imported, Merged or Rejected. It reads no clock and touches no file: a row's
// time comes from its section, so the same table always plans the same records.
func planDebtImport(items []localdebt.TDItem, source localdebt.SourceReport) (debtImportPlan, error) {
	var plan debtImportPlan
	var valid []debtImportRow
	for _, it := range items {
		rec, reason, err := importRecord(it, source)
		if err != nil {
			return plan, err
		}
		if reason != "" {
			plan.Rejected = append(plan.Rejected, debtImportRow{Item: it, Reason: reason})
			continue
		}
		valid = append(valid, debtImportRow{Item: it, Record: rec})
	}

	// Rows hashing to one id are one finding. The newest section's row is kept,
	// the later row in the file on a tie, so the kept row is its latest state.
	kept := map[string]int{} // id -> index into valid
	for i, row := range valid {
		j, seen := kept[row.Record.ID]
		if !seen || row.Record.Timestamp >= valid[j].Record.Timestamp {
			kept[row.Record.ID] = i
		}
	}
	for i, row := range valid {
		j := kept[row.Record.ID]
		if i == j {
			plan.Imported = append(plan.Imported, row)
			continue
		}
		row.KeptLine = valid[j].Item.Line
		plan.Merged = append(plan.Merged, row)
	}
	return plan, nil
}

// importRecord builds the record a row imports as, or says why it cannot be
// imported. Every text cell is stripped of control characters first, so the id
// is a hash of the text the store keeps.
func importRecord(it localdebt.TDItem, source localdebt.SourceReport) (localdebt.Record, string, error) {
	if it.Invalid != "" {
		return localdebt.Record{}, it.Invalid, nil
	}
	status, _, known := localdebt.TDMarkerStatus(it.Marker)
	if !known {
		return localdebt.Record{}, fmt.Sprintf("unknown marker %q", it.Marker), nil
	}
	ts, reason := importSectionTime(it.Section)
	if reason != "" {
		return localdebt.Record{}, reason, nil
	}
	clean := func(s string) string { return strings.TrimSpace(stripTerminalDrivers(s)) }
	rec := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion,
		RunID:         ts + importRunSuffix,
		Timestamp:     ts,
		Severity:      normalizeSeverity(clean(it.Severity)),
		File:          clean(it.File),
		Line:          it.FileLine,
		LineEnd:       it.FileLineEnd,
		Problem:       clean(it.Problem),
		Fix:           clean(it.Fix),
		Category:      clean(it.Category),
		EstMinutes:    it.EstMinutes,
		Confidence:    clean(it.Confidence),
		Origin:        localdebt.OriginManual,
		Attempts:      it.Attempts,
		ReportedBy:    clean(it.Source),
		Status:        status,
		// The README path (and commit, see importSource) and section are kept so a
		// report can group by section. The row's line is not: inserting a row
		// above it would change every record below and defeat the rerun check.
		SourceReport: &localdebt.SourceReport{Path: source.Path, Commit: source.Commit, Section: clean(it.Section)},
	}
	for _, r := range it.Reviewers {
		if r = clean(r); r != "" {
			rec.Reviewers = append(rec.Reviewers, r)
		}
	}
	if localdebt.IsClosedStatus(status) && status != localdebt.StatusDeferred {
		rec.ResolvedAt = ts
	}
	switch {
	case !resolveSeverities[rec.Severity]:
		return localdebt.Record{}, fmt.Sprintf("severity %q is not CRITICAL, HIGH, MEDIUM or LOW", rec.Severity), nil
	case rec.File == "":
		return localdebt.Record{}, "the File cell is empty", nil
	case rec.Problem == "":
		return localdebt.Record{}, "the Problem cell is empty", nil
	case rec.EstMinutes > registry.MaxExecutorEstimatedMinutes:
		return localdebt.Record{}, fmt.Sprintf("Est Minutes %d is over %d", rec.EstMinutes, registry.MaxExecutorEstimatedMinutes), nil
	}
	rec.StampID()
	line, err := json.Marshal(rec)
	if err != nil {
		return localdebt.Record{}, "", fmt.Errorf("atcr debt import: encoding line %d: %w", it.Line, err)
	}
	if len(line)+1 > localdebt.MaxRecordBytes {
		return localdebt.Record{}, fmt.Sprintf("the record is %d bytes encoded, over the store's %d", len(line)+1, localdebt.MaxRecordBytes), nil
	}
	return rec, "", nil
}

// importSectionTime reads a section heading's date as midnight UTC in RFC3339,
// or says why the row cannot be dated from it.
func importSectionTime(section string) (ts, reason string) {
	const undated = "the row is under no dated `### [date]` section"
	m := importSectionDate.FindStringSubmatch(section)
	if m == nil {
		return "", undated
	}
	date := strings.TrimSpace(m[1])
	for _, layout := range importDateLayouts {
		if t, err := time.Parse(layout, date); err == nil {
			// time.Parse accepts year 0000, which the store cannot shard; the row
			// is rejected here rather than failing the whole import at Append.
			if _, err := localdebt.ManualRunID(t); err != nil {
				return "", fmt.Sprintf("section date %q is outside the years the store can file (1-9999)", date)
			}
			return t.UTC().Format(time.RFC3339), ""
		}
	}
	return "", undated
}

// importSource names the README a record was read from. When the README is
// the destination of a rename staged in its git repository (the migration
// recipe's `git mv README.md README.import.md`), the record names the original
// path and the HEAD commit that holds it, since the renamed copy is deleted once
// imported. Otherwise it names the README as importSourcePath does, with no
// commit. The original path is taken from git, never from the file's name.
//
// No repository, no commit yet and no staged move are the documented fallbacks
// and pass silently. Any other git failure is written to warn, so the user knows
// the records may lack the original path, and the import goes on. A done
// context (cancelled, or past its deadline) stops the import instead.
func importSource(ctx context.Context, readme string, warn io.Writer) (localdebt.SourceReport, error) {
	orig, head, err := stagedRenameSource(ctx, readme)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return localdebt.SourceReport{}, fmt.Errorf("atcr debt import: reading %s's staged move: %w", filepath.Base(readme), ctxErr)
	}
	if err != nil {
		_, _ = fmt.Fprintf(warn, "atcr debt import: warning: could not tell whether %s is a staged move, so its records name it as given, with no commit: %s\n",
			filepath.Base(readme), stripTerminalDrivers(err.Error()))
	}
	if orig != "" {
		return localdebt.SourceReport{Path: orig, Commit: head}, nil
	}
	return localdebt.SourceReport{Path: importSourcePath(readme)}, nil
}

// stagedRenameSource returns the repo-relative path readme was renamed from in
// its repository's index, and the HEAD commit holding that path. orig is empty
// with a nil error when readme is not a staged rename's destination, including
// when it is in no git repository or the repository has no commit yet. Any other
// git failure is returned as the error, with git's message.
func stagedRenameSource(ctx context.Context, readme string) (orig, head string, err error) {
	dir, name := filepath.Split(readme)
	if dir == "" {
		dir = "."
	}
	git := func(args ...string) (string, error) {
		gc := gitexec.CommandContextFn(ctx, append([]string{"--literal-pathspecs", "-C", dir}, args...)...)
		// LC_ALL=C keeps git's messages in English, so "not a git repository"
		// is matched in any locale.
		gc.Env = append(gc.Environ(), "LC_ALL=C", "LANG=C")
		var stderr bytes.Buffer
		gc.Stderr = &stderr
		out, err := gc.Output()
		if err != nil {
			msg, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
			if msg == "" {
				return "", fmt.Errorf("git %s: %w", args[0], err)
			}
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, msg)
		}
		return string(out), nil
	}
	// The README's path from the repository root, as the index spells it.
	out, err := git("ls-files", "-z", "--full-name", "--", name)
	if err != nil {
		// "(or any" is git's wording when no repository is found above dir; a
		// .git file naming a missing repository says "not a git repository: <path>"
		// and is reported.
		if strings.Contains(err.Error(), "not a git repository (or any") {
			return "", "", nil
		}
		return "", "", err
	}
	self, _, _ := strings.Cut(out, "\x00")
	if self == "" {
		return "", "", nil
	}
	// HEAD is read once and the index is diffed against that hash, so a commit
	// landing between the two calls cannot pair this diff with a later commit
	// whose tree no longer holds the original path.
	out, err = git("rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		// --verify --quiet exits 1, saying nothing, when HEAD names no commit:
		// the repository has none yet. It does the same when HEAD names a
		// commit whose object cannot be read, so HEAD itself is resolved too:
		// only an unborn HEAD fails that as well.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return "", "", err
		}
		ref, refErr := git("rev-parse", "--verify", "--quiet", "HEAD")
		if refErr != nil {
			if errors.As(refErr, &exitErr) && exitErr.ExitCode() == 1 {
				return "", "", nil
			}
			return "", "", refErr
		}
		return "", "", fmt.Errorf("HEAD names commit %s, which cannot be read", strings.TrimSpace(ref))
	}
	head = strings.TrimSpace(out)
	if head == "" {
		return "", "", nil
	}
	out, err = git("diff", "--cached", "--no-ext-diff", "--no-textconv", "--no-color",
		"--name-status", "-z", "--find-renames", head, "--")
	if err != nil {
		return "", "", err
	}
	// -z output is a status, then one NUL-terminated path, or two for a rename
	// (R<score> NUL <from> NUL <to> NUL). --find-renames reports no copies.
	fields := strings.Split(out, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if !strings.HasPrefix(fields[i], "R") {
			continue
		}
		if i+2 < len(fields) && fields[i+2] == self {
			return fields[i+1], head, nil
		}
		i++ // the rename's second path
	}
	return "", "", nil
}

// importSourcePath names the README in a record: relative to the repo root when
// it is inside it, its base name otherwise, so no absolute path (and the user
// name in it) is written to a shared store.
func importSourcePath(readme string) string {
	abs, err := filepath.Abs(readme)
	if err != nil {
		return filepath.Base(readme)
	}
	if root, err := debtRepoRoot(); err == nil {
		if rel, err := filepath.Rel(root, abs); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.Base(readme)
}

// importKey is the identity of a record for the rerun check: its encoding with
// the counters a fold or compaction stamps zeroed, so a compacted copy of an
// imported record still matches the record the row imports as. The README's
// path and commit are left out too: they name where a row was read from, not
// the finding, so the same table read from a renamed copy, or again once its
// staged rename is committed, writes nothing new.
func importKey(rec localdebt.Record) string {
	rec.Occurrences, rec.CountedThrough, rec.FirstSeen = 0, "", ""
	if rec.SourceReport != nil {
		src := *rec.SourceReport
		src.Path, src.Commit = "", ""
		rec.SourceReport = &src
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return ""
	}
	return string(b)
}

// storedImportSources maps the import key of every record in the store to the
// sources (path and commit) the records with that key carry. A store that does
// not exist yet holds none.
func storedImportSources(dir string, diag io.Writer) (map[string][]localdebt.SourceReport, error) {
	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{Writer: diag})
	if err != nil && !os.IsNotExist(err) {
		return nil, localdebt.RedactPathErr(err)
	}
	stored := make(map[string][]localdebt.SourceReport, len(recs))
	for _, r := range recs {
		var src localdebt.SourceReport
		if r.SourceReport != nil {
			src = localdebt.SourceReport{Path: r.SourceReport.Path, Commit: r.SourceReport.Commit}
		}
		k := importKey(r)
		stored[k] = append(stored[k], src)
	}
	return stored, nil
}

// olderImportKeys returns the keys rec's row can be stored under by an import
// from before line_end, reported_by or both existed. It is empty for a row that
// fills neither field.
func olderImportKeys(rec localdebt.Record) []string {
	var keys []string
	add := func(older localdebt.Record) {
		if k := importKey(older); k != importKey(rec) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	noEnd, noReporter := rec, rec
	noEnd.LineEnd = 0
	noReporter.ReportedBy = ""
	add(noEnd)
	add(noReporter)
	noEnd.ReportedBy = ""
	add(noEnd)
	return keys
}

// pendingImports returns the plan's records the store does not hold yet, and the
// sources carried by the earlier records of this import: the stored records of
// the rows it does hold, and of the pending rows it holds in an older form.
func pendingImports(plan debtImportPlan, stored map[string][]localdebt.SourceReport) (pending []localdebt.Record, earlier []localdebt.SourceReport) {
	for _, row := range plan.Imported {
		srcs, have := stored[importKey(row.Record)]
		if !have {
			pending = append(pending, row.Record)
			for _, k := range olderImportKeys(row.Record) {
				earlier = append(earlier, stored[k]...)
			}
			continue
		}
		earlier = append(earlier, srcs...)
	}
	return pending, earlier
}

// retrySource is the source the pending rows of an import are written with,
// given source, the one this run reads, and earlier, the sources on the
// import's records already in the store. With no earlier record, or earlier
// records that agree with this run, it is source. When the staged move the
// earlier records were read from is gone (this run reads no commit) and they
// all carry one source with a commit, it is that stored source. Any other
// disagreement would leave the import with two sources, so it is refused.
func retrySource(source localdebt.SourceReport, earlier []localdebt.SourceReport) (localdebt.SourceReport, error) {
	var distinct []localdebt.SourceReport
	for _, src := range earlier {
		if !slices.Contains(distinct, src) {
			distinct = append(distinct, src)
		}
	}
	switch {
	case len(distinct) == 0:
		return source, nil
	case len(distinct) > 1:
		names := make([]string, len(distinct))
		for i, src := range distinct {
			names[i] = describeImportSource(src)
		}
		slices.Sort(names)
		return localdebt.SourceReport{}, fmt.Errorf("atcr debt import: refusing to mix sources: the %d records already in the store from this table carry %d different sources (%s), so the rest cannot be written with one of them",
			len(earlier), len(distinct), strings.Join(names, "; "))
	}
	stored := distinct[0]
	if stored == source {
		return source, nil
	}
	if source.Commit == "" && stored.Commit != "" {
		return stored, nil
	}
	return localdebt.SourceReport{}, fmt.Errorf("atcr debt import: refusing to mix sources: the %d records already in the store from this table name it as %s, and this run reads it as %s",
		len(earlier), describeImportSource(stored), describeImportSource(source))
}

// describeImportSource names a source in a message: its path, and its commit or
// "with no commit".
func describeImportSource(src localdebt.SourceReport) string {
	path := stripTerminalDrivers(src.Path)
	if src.Commit == "" {
		return path + " with no commit"
	}
	return path + " at commit " + stripTerminalDrivers(src.Commit)
}

// writeDebtImportAXI is the agent-path result: read, imported, merged,
// rejected and written (on a dry run, would_write instead of written), then one
// row per merged or rejected row, the rows the store did not take as written.
// A table whose every row imported is the definitive empty state.
func writeDebtImportAXI(cmd *cobra.Command, plan debtImportPlan, parsed, pending, written int, dryRun bool) error {
	summary := []toon.Field{
		{Key: "read", Value: parsed},
		{Key: "imported", Value: len(plan.Imported)},
		{Key: "merged", Value: len(plan.Merged)},
		{Key: "rejected", Value: len(plan.Rejected)},
	}
	if dryRun {
		summary = append(summary,
			toon.Field{Key: "dry_run", Value: true},
			toon.Field{Key: "would_write", Value: pending})
	} else {
		summary = append(summary, toon.Field{Key: "written", Value: written})
	}
	items := make([]toon.Object, 0, len(plan.Merged)+len(plan.Rejected))
	for _, row := range plan.Merged {
		items = append(items, toon.NewObject(
			toon.Field{Key: "line", Value: row.Item.Line},
			toon.Field{Key: "outcome", Value: "merged"},
			toon.Field{Key: "detail", Value: fmt.Sprintf("id %s, kept line %d", row.Record.ID, row.KeptLine)},
		))
	}
	for _, row := range plan.Rejected {
		items = append(items, toon.NewObject(
			toon.Field{Key: "line", Value: row.Item.Line},
			toon.Field{Key: "outcome", Value: "rejected"},
			toon.Field{Key: "detail", Value: sanitizeCell(row.Reason)},
		))
	}
	return writeDebtMaintResult(cmd, debtDryRunKey(dryRun, suggestDebtImport, suggestDebtImportDryRun),
		axiResult{Summary: summary, List: true, Items: items})
}

// writeDebtImportReport prints the counts, then each merged and rejected row.
func writeDebtImportReport(w io.Writer, plan debtImportPlan, parsed, pending, written int, dryRun bool) {
	_, _ = fmt.Fprintf(w, "%d item rows: %d imported, %d merged, %d rejected.\n",
		parsed, len(plan.Imported), len(plan.Merged), len(plan.Rejected))
	already := len(plan.Imported) - pending
	if dryRun {
		_, _ = fmt.Fprintf(w, "Dry run: would write %d records (%d already in the store).\n", pending, already)
	} else {
		_, _ = fmt.Fprintf(w, "Import: wrote %d records (%d already in the store).\n", written, already)
	}
	for _, row := range plan.Merged {
		_, _ = fmt.Fprintf(w, "  merged   line %d: id %s, kept line %d\n", row.Item.Line, row.Record.ID, row.KeptLine)
	}
	for _, row := range plan.Rejected {
		_, _ = fmt.Fprintf(w, "  rejected line %d: %s\n", row.Item.Line, sanitizeCell(row.Reason))
	}
}
