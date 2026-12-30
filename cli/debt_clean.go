package cli

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	goaxi "github.com/samestrin/go-axi"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/report"
)

// debtCleanSeverities is the fixed head of td-clean's Stats table, in its order.
var debtCleanSeverities = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW"}

// debtCleanSeverityRow is one row of td-clean's regenerated "## Stats" table.
// Resolved is always 0, as it is in the cleaned README: the view holds no
// resolved item. It stays so the table keeps td-clean's columns.
// AttemptsExhausted is store-only: the README legend has no marker for it.
type debtCleanSeverityRow struct {
	Severity          string `json:"severity"`
	Open              int    `json:"open"`
	Deferred          int    `json:"deferred"`
	Resolved          int    `json:"resolved"`
	Unreproducible    int    `json:"unreproducible"`
	AttemptsExhausted int    `json:"attempts_exhausted"`
}

// The by_severity columns (epic 165.1.1 T2): resolved is always 0 in the view,
// so the four-field default drops it and --fields by_severity.resolved or all
// restores it. attempts_exhausted (epic 190 T2) is selected the same way, to
// keep the default at four; the summary always carries its total.
var (
	debtCleanSeverityFieldsAll     = []string{"severity", "open", "deferred", "resolved", "unreproducible", "attempts_exhausted"}
	debtCleanSeverityFieldsDefault = []string{"severity", "open", "deferred", "unreproducible"}
	debtCleanFieldsValid           = append(slices.Clone(debtItemFieldsValid), scopedFields("by_severity", debtCleanSeverityFieldsAll)...)
)

// debtCleanSummary is td-clean's --json counts with the README vocabulary
// replaced: removed_rows is excluded_resolved, because nothing is removed;
// removed_sections is gone, because the store has no sections. The wontfix and
// attempts-exhausted counters are store-only: the README legend has no marker
// for either. ExcludedAttemptsExhausted is always 0, since the view lists those
// items; it stays so a consumer that reads the key still finds it.
type debtCleanSummary struct {
	Open                      int                    `json:"open"`
	Deferred                  int                    `json:"deferred"`
	Resolved                  int                    `json:"resolved"`
	Unreproducible            int                    `json:"unreproducible"`
	AttemptsExhausted         int                    `json:"attempts_exhausted"`
	Total                     int                    `json:"total"`
	ExcludedResolved          int                    `json:"excluded_resolved"`
	ExcludedWontfix           int                    `json:"excluded_wontfix"`
	ExcludedAttemptsExhausted int                    `json:"excluded_attempts_exhausted"`
	BySeverity                []debtCleanSeverityRow `json:"by_severity"`
}

type debtCleanDoc struct {
	Items   []localdebt.Record `json:"items"`
	Summary debtCleanSummary   `json:"summary"`
}

// newDebtCleanCmd is td-clean as a view. td-clean rewrote the README without its
// resolved rows and regenerated the Stats section; the store is append-only and
// keeps every event (epic 92), so clean reads it and emits what td-clean would
// have left — the open, deferred and unreproducible items — with the counts it
// would have written, plus the attempts-exhausted items, which are unfinished
// work the README could not mark. It never writes to the store.
func newDebtCleanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "View the open, deferred, unreproducible and attempts-exhausted technical-debt items with regenerated counts; writes nothing",
		Args:  usageArgs(cobra.NoArgs),
		RunE:  runDebtClean,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().Bool("json", false, "emit {items, summary} as JSON (the default output)")
	cmd.Flags().Bool("axi", false, "emit {items, summary} as a token-dense TOON payload for agent consumption")
	addDebtFieldsFlag(cmd, debtItemFieldsDefault, debtFieldsScope{"by_severity", debtCleanSeverityFieldsDefault})
	addDebtFullFlag(cmd)
	// Registered and rejected for the reason debt filter gives.
	cmd.Flags().Bool("legacy-pipe", false, "not supported by this command; rejected")
	_ = cmd.Flags().MarkHidden("legacy-pipe")
	cmd.Annotations = map[string]string{noLegacyPipeAnnotation: "true"}
	return cmd
}

func runDebtClean(cmd *cobra.Command, _ []string) error {
	if legacy, _ := cmd.Flags().GetBool("legacy-pipe"); legacy {
		return usageError(fmt.Errorf("--legacy-pipe is not supported by debt clean; --axi emits standard TOON"))
	}
	fields, err := fieldsFlag(cmd, debtCleanFieldsValid, axiFromContext(cmd.Context()))
	if err != nil {
		return err
	}
	full, err := debtFullFlag(cmd)
	if err != nil {
		return err
	}
	cols, err := resolveDebtCleanColumns(fields)
	if err != nil {
		return err
	}
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	opts := localdebt.ReadOpts{Writer: cmd.ErrOrStderr()}

	// The two-pass read selectDebtForList uses: classify and count over folded
	// summaries, then hydrate full records only for the kept ids. Only pass 1
	// reports the read result, as in readDebtForList; an unfinished conversion is
	// told on stderr so stdout stays one document.
	var res localdebt.ReadResult
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{Writer: opts.Writer, Result: &res})
	if err != nil {
		return fmt.Errorf("read local debt store: %w", err)
	}
	if res.ConversionUnfinished {
		noteConversionUnfinished(cmd.ErrOrStderr())
	}
	summary, kept := summarizeDebtClean(localdebt.FoldSummaries(sums))
	if err := sortDebtSummaries(kept, sortKeySeverity); err != nil {
		return err
	}
	ids := make([]string, 0, len(kept))
	for _, s := range kept {
		ids = append(ids, s.ID)
	}
	recs, err := hydrateDebtListIDs(dir, ids, opts, nil)
	if err != nil {
		return err
	}
	doc := debtCleanDoc{Items: recs, Summary: summary}

	out := cmd.OutOrStdout()
	if axiFromContext(cmd.Context()) {
		return renderDebtCleanAXI(out, doc, cols, full, renderSuggestions(suggestDebtClean, axiInvocation(cmd)))
	}
	return renderDebtDocJSON(out, doc)
}

// summarizeDebtClean sorts each folded item into the view or one excluded
// counter, and builds the Stats table over the kept ones. Severity is folded to
// upper case, as td-clean's table does; a severity outside the four follows
// them, in name order (td-clean appends in README order, which the store lacks).
func summarizeDebtClean(folded []localdebt.Summary) (debtCleanSummary, []localdebt.Summary) {
	var s debtCleanSummary
	rows := map[string]*debtCleanSeverityRow{}
	for _, sev := range debtCleanSeverities {
		rows[sev] = &debtCleanSeverityRow{Severity: sev}
	}
	var extra []string
	var kept []localdebt.Summary
	for _, sum := range folded {
		bucket := debtStatusBucket(sum.Status)
		switch bucket {
		case localdebt.StatusResolved:
			s.ExcludedResolved++
			continue
		case localdebt.StatusWontfix:
			s.ExcludedWontfix++
			continue
		}
		sev := strings.ToUpper(strings.TrimSpace(sum.Severity))
		row, ok := rows[sev]
		if !ok {
			row = &debtCleanSeverityRow{Severity: sev}
			rows[sev] = row
			extra = append(extra, sev)
		}
		switch bucket {
		case localdebt.StatusDeferred:
			s.Deferred++
			row.Deferred++
		case localdebt.StatusUnreproducible:
			s.Unreproducible++
			row.Unreproducible++
		case localdebt.StatusAttemptsExhausted:
			s.AttemptsExhausted++
			row.AttemptsExhausted++
		default:
			s.Open++
			row.Open++
		}
		s.Total++
		kept = append(kept, sum)
	}
	sort.Strings(extra)
	for _, sev := range append(append([]string{}, debtCleanSeverities...), extra...) {
		s.BySeverity = append(s.BySeverity, *rows[sev])
	}
	return s, kept
}

// debtCleanColumns is the column lists debt clean's AXI payload projects onto,
// one per row kind.
type debtCleanColumns struct {
	items, bySeverity []string
}

// resolveDebtCleanColumns splits fields into the item columns and the
// by_severity columns, once after flag parsing, so no row re-resolves them.
func resolveDebtCleanColumns(fields report.Fields) (debtCleanColumns, error) {
	items, err := debtItemAXIColumns(fields.Unscoped("by_severity"))
	if err != nil {
		return debtCleanColumns{}, err
	}
	bySev, err := fields.Scope("by_severity").Select(debtCleanSeverityFieldsDefault, debtCleanSeverityFieldsAll, debtCleanSeverityFieldsAll)
	if err != nil {
		return debtCleanColumns{}, err
	}
	return debtCleanColumns{items: items, bySeverity: bySev}, nil
}

// renderDebtCleanAXI emits {items, summary} as standard TOON, items in the same
// tabular shape debt filter uses and the Stats table as a tabular array, each
// projected onto its columns in cols, then help as the help[] next steps.
func renderDebtCleanAXI(w io.Writer, doc debtCleanDoc, cols debtCleanColumns, full bool, help []string) error {
	rows := debtItemAXIRows(doc.Items, cols.items, full)
	s := doc.Summary
	bySev := make([]toon.Object, 0, len(s.BySeverity))
	for _, r := range s.BySeverity {
		bySev = append(bySev, toon.NewObject(report.Project([]toon.Field{
			{Key: "severity", Value: goaxi.SanitizeString(r.Severity)},
			{Key: "open", Value: r.Open},
			{Key: "deferred", Value: r.Deferred},
			{Key: "resolved", Value: r.Resolved},
			{Key: "unreproducible", Value: r.Unreproducible},
			{Key: "attempts_exhausted", Value: r.AttemptsExhausted},
		}, cols.bySeverity)...))
	}
	summary := toon.NewObject(
		toon.Field{Key: "open", Value: s.Open},
		toon.Field{Key: "deferred", Value: s.Deferred},
		toon.Field{Key: "resolved", Value: s.Resolved},
		toon.Field{Key: "unreproducible", Value: s.Unreproducible},
		toon.Field{Key: "attempts_exhausted", Value: s.AttemptsExhausted},
		toon.Field{Key: "total", Value: s.Total},
		toon.Field{Key: "excluded_resolved", Value: s.ExcludedResolved},
		toon.Field{Key: "excluded_wontfix", Value: s.ExcludedWontfix},
		toon.Field{Key: "excluded_attempts_exhausted", Value: s.ExcludedAttemptsExhausted},
		toon.Field{Key: "by_severity", Value: bySev},
	)
	payload := toon.NewObject(
		toon.Field{Key: "items", Value: rows},
		toon.Field{Key: "summary", Value: summary},
	)
	return writeAXIHelp(w, payload, help)
}
