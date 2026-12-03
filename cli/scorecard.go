package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/samestrin/atcr/internal/scorecard"
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// newScorecardCmd builds `atcr scorecard [id-or-path]`: render the per-reviewer
// eval table for a single reconcile run, resolved either by run_id or by the
// review directory that produced it. --json prints the rows the table renders
// (scorecardRows) as JSON instead (Epic 35.22).
func newScorecardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scorecard [id-or-path]",
		Short: "Display the per-reviewer scorecard for a single reconcile run",
		Long: "Display the per-reviewer scorecard for a single reconcile run.\n\n" +
			"The argument is either a run_id (e.g. 2026-06-14T10:00:00Z-abc123) or the\n" +
			"path to a review directory; a path is resolved to its run_id via\n" +
			"reconciled/summary.json. Records are read from the local monthly JSONL\n" +
			"store (~/.config/atcr/scorecard/). Read-only.",
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: runScorecard,
	}
	addJSONFlag(cmd)
	scorecardAXIColumns.addFlag(cmd)
	return markAXIDefault(cmd)
}

// scorecardAXIColumns are the AXI row columns (epic 165.1.1 fix AC5-E2): the
// default keeps the pair, what it raised and its corroboration rate; the
// corroborated count is behind --fields.
var scorecardAXIColumns = axiListColumns{
	all:      []string{"reviewer", "model", "findings_raised", "findings_corroborated", "corroboration_rate"},
	defaults: []string{"reviewer", "model", "findings_raised", "corroboration_rate"},
}

// scorecardJSON is the `scorecard --json` document: the run the records were
// found under and the same per-reviewer rows the table renders.
type scorecardJSON struct {
	RunID     string             `json:"run_id"`
	Reviewers []scorecard.Record `json:"reviewers"`
}

func runScorecard(cmd *cobra.Command, args []string) error {
	arg := ""
	if len(args) == 1 {
		arg = strings.TrimSpace(args[0])
	}
	if arg == "" {
		return usageError(errors.New("requires a run_id or path argument"))
	}
	cols, err := scorecardAXIColumns.names(cmd, axiFromContext(cmd.Context()))
	if err != nil {
		return err
	}

	runID, legacyRunID, err := resolveScorecardRunID(arg)
	if err != nil {
		return err // already exit-coded by the resolver
	}

	dir, err := scorecard.DefaultDir()
	if err != nil {
		return fmt.Errorf("cannot determine scorecard store path: %w", err)
	}

	recs, err := scorecard.FindByRunID(dir, runID, scorecard.ReadOpts{Writer: cmd.ErrOrStderr()})
	if err != nil {
		// The run_id is already validated upstream (resolveScorecardRunID), so an
		// error here is a real store read failure (e.g. an unreadable month file),
		// not a usage error — surface it as a failure (exit 1).
		return fmt.Errorf("failed to read scorecard store: %w", err)
	}

	reviewers := reviewerRecords(recs)
	found := runID
	// A run reconciled before the run id gained its path hash is stored under
	// the bare ReconciledAt-basename form; look that up before reporting none.
	if len(reviewers) == 0 && legacyRunID != "" {
		recs, err = scorecard.FindByRunID(dir, legacyRunID, scorecard.ReadOpts{Writer: cmd.ErrOrStderr()})
		if err != nil {
			return fmt.Errorf("failed to read scorecard store: %w", err)
		}
		reviewers = reviewerRecords(recs)
		found = legacyRunID
	}
	if len(reviewers) == 0 {
		// No matching records is a real failure (exit 1), not a usage error.
		return fmt.Errorf("no scorecard records found for run %s: run 'atcr reconcile' to generate data", runID)
	}

	if boolFlag(cmd, "json") {
		return writeJSON(cmd.OutOrStdout(), scorecardJSON{RunID: found, Reviewers: scorecardRows(reviewers)})
	}
	// The agent-path default (epic 165.2 T4): the same rows the table renders,
	// projected onto cols; cost, latency and the verification
	// columns stay behind --json and the human table. No records is the exit-1
	// failure above, never an empty list.
	if axiFromContext(cmd.Context()) {
		rows := scorecardRows(reviewers)
		items := make([]toon.Object, 0, len(rows))
		for _, r := range rows {
			items = append(items, toon.NewObject(
				toon.Field{Key: "reviewer", Value: r.Reviewer},
				toon.Field{Key: "model", Value: r.Model},
				toon.Field{Key: "findings_raised", Value: r.FindingsRaised},
				toon.Field{Key: "findings_corroborated", Value: r.FindingsCorroborated},
				toon.Field{Key: "corroboration_rate", Value: r.CorroborationRate},
			))
		}
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			Summary:   []toon.Field{{Key: "run_id", Value: found}},
			List:      true,
			Items:     projectAXIItems(items, cols),
			EmptyHelp: "atcr reconcile",
			Help:      renderSuggestions(suggestScorecard, invocation{}),
		})
	}
	return renderScorecard(cmd.OutOrStdout(), reviewers)
}

// reviewerRecords keeps only the per-reviewer records of one run.
func reviewerRecords(recs []scorecard.Record) []scorecard.Record {
	reviewers := make([]scorecard.Record, 0, len(recs))
	for _, r := range recs {
		if r.RecordType == scorecard.RecordTypeReviewer {
			reviewers = append(reviewers, r)
		}
	}
	return reviewers
}

// resolveScorecardRunID maps the id-or-path argument to a run_id. A path (mirrors
// the anchorDir contract: absolute, contains a separator, or ".") is resolved
// through its reconciled/summary.json; a bare argument must already be a
// well-formed run_id, so a typo fails fast as a usage error rather than a silent
// empty table. legacyRunID is non-empty only for a path: the id the same run
// carried before the path hash was added, for the caller to fall back to.
func resolveScorecardRunID(arg string) (runID, legacyRunID string, err error) {
	if looksLikePath(arg) {
		runID, legacyRunID, err := runIDFromReviewDir(arg)
		// A slash-bearing arg that is also a well-formed run_id is ambiguous:
		// looksLikePath sent it down the review-dir branch, but if that resolution
		// fails, retry it as a run_id rather than surfacing the confusing "no
		// reconciled/summary.json" error. A real review-dir path is never run_id
		// shaped, so this never masks a genuine path-resolution failure.
		if err != nil && scorecard.IsRunID(arg) {
			return arg, "", nil
		}
		return runID, legacyRunID, err
	}
	if !scorecard.IsRunID(arg) {
		return "", "", usageError(fmt.Errorf("invalid run_id %q: expected a timestamp-prefixed id like 2026-06-14T10:00:00Z-abc123, or a review directory path", arg))
	}
	return arg, "", nil
}

// looksLikePath reports whether arg is an explicit filesystem path rather than a
// bare run_id. Both separators are checked so the contract is platform-uniform.
func looksLikePath(arg string) bool {
	return filepath.IsAbs(arg) || strings.ContainsAny(arg, `/\`) || arg == "."
}

// runIDFromReviewDir reconstructs the run_id the emitter wrote for a review
// directory from reconciled_at (in reconciled/summary.json) through
// scorecard.RunIDForReviewDir, the helper EmitForReconcile itself uses, plus the
// pre-hash reconciled_at + "-" + base(dir) form as a legacy fallback. A missing summary.json is a usage error
// (exit 2, "run reconcile first"); a present-but-unreadable/corrupt one is a real
// failure (exit 1). Error messages echo the user-provided path, not the resolved
// absolute path, so no internal path leaks. An arbitrary review-dir path is
// accepted by design — this is a local, read-only CLI running with the user's own
// permissions (mirroring anchorDir's verbatim-path contract), so there is no
// trusted root to confine the read to and reaching any user-readable file grants
// no escalation; no bounds check is enforced.
func runIDFromReviewDir(arg string) (runID, legacyRunID string, err error) {
	clean := filepath.Clean(arg)
	summaryPath := filepath.Join(clean, "reconciled", "summary.json")
	data, err := os.ReadFile(summaryPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", usageError(fmt.Errorf("no reconciled/summary.json in %s: run 'atcr reconcile' first", arg))
		}
		// Strip the PathError wrapper (which carries the resolved absolute path)
		// so only the OS reason is exposed to the user.
		sanitized := err
		if inner := errors.Unwrap(err); inner != nil {
			sanitized = inner
		}
		return "", "", fmt.Errorf("failed to read summary.json in %s: %s", arg, sanitized)
	}
	var s struct {
		ReconciledAt string `json:"reconciled_at"`
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return "", "", fmt.Errorf("failed to parse summary.json in %s: %w", arg, err)
	}
	if s.ReconciledAt == "" {
		return "", "", fmt.Errorf("summary.json in %s has no reconciled_at timestamp", arg)
	}
	return scorecard.RunIDForReviewDir(s.ReconciledAt, clean), s.ReconciledAt + "-" + filepath.Base(clean), nil
}

// scorecardRows is the struct behind the scorecard table: one record per
// reviewer, sorted by reviewer name. Duplicate reviewer records (a retried emit)
// collapse last-write-wins (AC 02-01 EC3).
func scorecardRows(recs []scorecard.Record) []scorecard.Record {
	byRev := make(map[string]scorecard.Record, len(recs))
	for _, r := range recs {
		byRev[r.Reviewer] = r
	}
	rows := make([]scorecard.Record, 0, len(byRev))
	for _, r := range byRev {
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Reviewer < rows[j].Reviewer })
	return rows
}

// renderScorecard writes the per-reviewer table of scorecardRows(recs) to w via
// text/tabwriter. The verification columns (VERIFIED/REFUTED/SURV%) appear only
// when at least one record carries verification data; reviewers without it
// show "-". The whole table is
// built in a buffer and written once so a flush error cannot emit a half table.
// The single stdout write's error is propagated so a broken pipe is not silently
// reported as success.
func renderScorecard(w io.Writer, recs []scorecard.Record) error {
	rows := scorecardRows(recs)

	hasVer := false
	for _, r := range rows {
		if r.FindingsVerified != nil {
			hasVer = true
			break
		}
	}
	// RAISED excludes doc-shield-routed findings, so this column is the only place
	// this table says how many there were. Conditional, like the verification
	// columns above: a run with nothing shielded renders unchanged.
	hasShielded := false
	for _, r := range rows {
		if r.FindingsDocShielded > 0 {
			hasShielded = true
			break
		}
	}

	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
	header := "REVIEWER\tMODEL\tRAISED\tCORROBORATED\tSOLO\tCORR%\tCOST\tLATENCY"
	if hasVer {
		header += "\tVERIFIED\tREFUTED\tSURV%"
	}
	if hasShielded {
		header += "\tDOC-SHIELDED"
	}
	_, _ = fmt.Fprintln(tw, header)
	for _, r := range rows {
		row := fmt.Sprintf("%s\t%s\t%d\t%d\t%d\t%s\t$%.4f\t%dms",
			sanitizeCell(r.Reviewer), sanitizeCell(r.Model),
			r.FindingsRaised, r.FindingsCorroborated, r.FindingsSolo,
			formatPercent(r.CorroborationRate), r.CostUSD, r.LatencyMS)
		if hasVer {
			if r.FindingsVerified != nil {
				refuted := 0
				if r.FindingsRefuted != nil {
					refuted = *r.FindingsRefuted
				}
				// SURV% follows its OWN pointer, not FindingsVerified's. Emit sets
				// both counts whenever verification ran but omits the rate when no
				// countable verdict survived it, precisely so a reviewer that was
				// never measured cannot be read as one whose findings were all
				// refuted. Defaulting the absent rate to 0.0 here printed 0% and put
				// that ambiguity straight back on the one surface a human reads.
				surv := "-"
				if r.SurvivedSkepticRate != nil {
					surv = formatPercent(*r.SurvivedSkepticRate)
				}
				row += fmt.Sprintf("\t%d\t%d\t%s", *r.FindingsVerified, refuted, surv)
			} else {
				row += "\t-\t-\t-"
			}
		}
		if hasShielded {
			row += fmt.Sprintf("\t%d", r.FindingsDocShielded)
		}
		_, _ = fmt.Fprintln(tw, row)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// formatPercent renders a 0..1 rate as a rounded integer percentage ("58%"). The
// rate is clamped to [0,1] first so a corrupt stored value outside that range
// renders a sane bound rather than nonsense (e.g. 500%) or a negative percent,
// matching the export path's clampRate (internal/scorecard/export.go).
func formatPercent(rate float64) string {
	if rate < 0 {
		rate = 0
	} else if rate > 1 {
		rate = 1
	}
	return fmt.Sprintf("%d%%", int(rate*100+0.5))
}

// sanitizeCell strips control characters from a JSONL string field before it is
// rendered, so a crafted reviewer/model value cannot inject terminal control
// sequences (ANSI/C1) or row-fracturing line separators into the table output.
func sanitizeCell(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20, r == 0x7f: // C0 controls (incl. ESC) + DEL
			return -1
		case r >= 0x80 && r <= 0x9f: // C1 controls
			return -1
		case r == '\u2028' || r == '\u2029': // line/paragraph separators
			return -1
		}
		return r
	}, s)
}
