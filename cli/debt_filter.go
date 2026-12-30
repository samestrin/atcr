package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	goaxi "github.com/samestrin/go-axi"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/report"
	reclib "github.com/samestrin/atcr/reconcile"
)

// Mode thresholds, in est_minutes, as `llm-support td-filter` defines them:
// quick-wins is est < 30, backlog is 30 <= est < 2880, all is unbounded.
const (
	filterModeQuickWins = "quick-wins"
	filterModeBacklog   = "backlog"
	filterModeAll       = "all"

	filterQuickWinsCeil = 30
	filterBacklogCeil   = 2880
)

// debtFilterSummary is the `summary` half of the {items, summary} document. Its
// keys are td-filter's, minus the group counter (the store carries no group);
// total_unchecked is named total here because "unchecked" is README
// vocabulary — it counts the records in the chosen --status.
type debtFilterSummary struct {
	Total                int    `json:"total"`
	Matched              int    `json:"matched"`
	Max                  int    `json:"max"`
	Mode                 string `json:"mode"`
	ExcludedBySeverity   int    `json:"excluded_by_severity"`
	ExcludedByConfidence int    `json:"excluded_by_confidence"`
	ExcludedByAttempts   int    `json:"excluded_by_attempts"`
}

type debtFilterDoc struct {
	Items   []localdebt.Record `json:"items"`
	Summary debtFilterSummary  `json:"summary"`
}

// newDebtFilterCmd is the deterministic selection step td-filter was: status,
// mode, severity, confidence, attempts, then the --max cap. It is a command of its own, not
// flags on `debt list`, so list's defaults (no cap, a table) stay untouched; it
// shares debtFilter and the severity order with it.
func newDebtFilterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "filter",
		Short: "Select technical-debt items by severity, confidence, status and mode; emits {items, summary}",
		Args:  usageArgs(cobra.NoArgs),
		RunE:  runDebtFilter,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().String("severity", "", "comma list of severities to keep (CRITICAL|HIGH|MEDIUM|LOW; empty = all)")
	cmd.Flags().String("confidence", "", "comma list of confidences to keep ("+debtFilterConfidenceList+"; empty = all)")
	cmd.Flags().String("status", statusOpen, "status to select (exact: "+debtListStatusList()+")")
	cmd.Flags().String("mode", filterModeQuickWins, "quick-wins (est < 30) | backlog (30 <= est < 2880) | all")
	cmd.Flags().Int("min-attempts", 0, "keep items with at least this many fix attempts (omit = no floor)")
	cmd.Flags().Int("max-attempts", 0, "keep items with at most this many fix attempts (0 = never tried; omit = no ceiling)")
	cmd.Flags().Int("max", 10, "cap on how many items are returned, most severe first (0 = no cap)")
	cmd.Flags().Bool("json", false, "emit {items, summary} as JSON (the default output)")
	// The root PersistentPreRunE propagates this into the command context, as it
	// does for `atcr review`; there is no legacy pipe encoder for this command.
	cmd.Flags().Bool("axi", false, "emit {items, summary} as a token-dense TOON payload for agent consumption")
	addDebtFieldsFlag(cmd, debtItemFieldsDefault)
	addDebtFullFlag(cmd)
	// Registered because every --axi command must carry it (TestAxiImpliesLegacyPipeFlag),
	// but rejected: the pipe encoder is frozen and deprecated, and this command is new.
	cmd.Flags().Bool("legacy-pipe", false, "not supported by this command; rejected")
	_ = cmd.Flags().MarkHidden("legacy-pipe")
	cmd.Annotations = map[string]string{noLegacyPipeAnnotation: "true"}
	return cmd
}

// noLegacyPipeAnnotation marks a command whose --axi has no legacy pipe encoding,
// so the root does not announce a deprecated encoder that will never run.
const noLegacyPipeAnnotation = "atcr.noLegacyPipe"

// debtFilterConfidences are the --confidence words, lower-cased: the tiers a
// record carries, VERIFIED included (reclib.ConfidenceVerified, which reconcile
// writes for a skeptic-confirmed finding and `debt add` accepts).
var debtFilterConfidences = []string{
	strings.ToLower(reclib.ConfLow), strings.ToLower(reclib.ConfMedium),
	strings.ToLower(reclib.ConfHigh), strings.ToLower(reclib.ConfidenceVerified),
}

var debtFilterConfidenceList = strings.Join(debtFilterConfidences, "|")

func runDebtFilter(cmd *cobra.Command, _ []string) error {
	if legacy, _ := cmd.Flags().GetBool("legacy-pipe"); legacy {
		return usageError(fmt.Errorf("--legacy-pipe is not supported by debt filter; --axi emits standard TOON"))
	}
	mode := strings.ToLower(strings.TrimSpace(mustFlag(cmd, "mode")))
	var floor, ceil int
	switch mode {
	case filterModeQuickWins:
		ceil = filterQuickWinsCeil
	case filterModeBacklog:
		floor, ceil = filterQuickWinsCeil, filterBacklogCeil
	case filterModeAll:
	default:
		return usageError(fmt.Errorf("invalid --mode %q: expected quick-wins|backlog|all", mustFlag(cmd, "mode")))
	}
	for _, s := range splitFilterList(mustFlag(cmd, "severity")) {
		if !resolveSeverities[strings.ToUpper(s)] {
			return usageError(fmt.Errorf("invalid --severity %q: expected CRITICAL|HIGH|MEDIUM|LOW", s))
		}
	}
	for _, c := range splitFilterList(mustFlag(cmd, "confidence")) {
		if !slices.Contains(debtFilterConfidences, strings.ToLower(c)) {
			return usageError(fmt.Errorf("invalid --confidence %q: expected %s", c, debtFilterConfidenceList))
		}
	}
	if st := strings.ToLower(strings.TrimSpace(mustFlag(cmd, "status"))); !debtListStatuses[st] {
		return usageError(fmt.Errorf("invalid --status %q: expected %s", mustFlag(cmd, "status"), debtListStatusList()))
	}
	limit, _ := cmd.Flags().GetInt("max")
	if limit < 0 {
		return usageError(fmt.Errorf("invalid --max %d: expected a non-negative number", limit))
	}
	minAttempts, err := attemptsBound(cmd, "min-attempts")
	if err != nil {
		return err
	}
	maxAttempts, err := attemptsBound(cmd, "max-attempts")
	if err != nil {
		return err
	}
	if minAttempts != nil && maxAttempts != nil && *minAttempts > *maxAttempts {
		return usageError(fmt.Errorf("--min-attempts %d is greater than --max-attempts %d: no item can match both", *minAttempts, *maxAttempts))
	}
	fields, err := fieldsFlag(cmd, debtItemFieldsValid, axiFromContext(cmd.Context()))
	if err != nil {
		return err
	}
	full, err := debtFullFlag(cmd)
	if err != nil {
		return err
	}

	f := debtFilter{
		SeverityList: mustFlag(cmd, "severity"),
		Status:       mustFlag(cmd, "status"),
		Confidence:   mustFlag(cmd, "confidence"),
		EstFloor:     floor,
		EstCeil:      ceil,
		MinAttempts:  minAttempts,
		MaxAttempts:  maxAttempts,
	}
	// One summary read feeds the count and the selection, so a writer landing
	// mid-command cannot make summary.matched disagree with what was selected.
	// The selected ids are then hydrated by a second read (hydrateDebtIDs, whose
	// walkDebtIDRecords skips the conversion finish this first read did),
	// so a concurrent compaction can still leave items shorter than matched.
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	// Only this first read reports the read result, as in readDebtForList; an
	// unfinished conversion is told on stderr so stdout stays one document.
	opts := localdebt.ReadOpts{Writer: cmd.ErrOrStderr()}
	var res localdebt.ReadResult
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{Writer: opts.Writer, Result: &res})
	if err != nil {
		return fmt.Errorf("read local debt store: %w", err)
	}
	if res.ConversionUnfinished {
		noteConversionUnfinished(cmd.ErrOrStderr())
	}
	summary, selected := summarizeDebtFilter(localdebt.FoldSummaries(sums), f)
	summary.Max, summary.Mode = limit, mode
	if err := sortDebtSummaries(selected, sortKeySeverity); err != nil {
		return err
	}
	capped := limit > 0 && len(selected) > limit
	if capped {
		selected = selected[:limit]
	}
	ids := make([]string, 0, len(selected))
	for _, s := range selected {
		ids = append(ids, s.ID)
	}
	recs, err := hydrateDebtListIDs(dir, ids, opts, nil)
	if err != nil {
		return fmt.Errorf("read local debt store: %w", err)
	}
	if recs == nil {
		recs = []localdebt.Record{}
	}
	doc := debtFilterDoc{Items: recs, Summary: summary}

	out := cmd.OutOrStdout()
	if axiFromContext(cmd.Context()) {
		// A cap that hid matched items leads help[] with the uncapped rerun.
		inv := axiInvocation(cmd)
		help := renderSuggestions(suggestDebtFilter, inv)
		if capped {
			help = append([]string{debtFilterMaxZeroStep(inv)}, help...)
		}
		return renderDebtFilterAXI(out, doc, fields, full, help)
	}
	return renderDebtDocJSON(out, doc)
}

// attemptsBound reads one attempts flag: nil when it was not given, so an
// explicit 0 stays a bound (td-filter reads 0 as unbounded; this does not).
func attemptsBound(cmd *cobra.Command, name string) (*int, error) {
	if !cmd.Flags().Changed(name) {
		return nil, nil
	}
	n, err := cmd.Flags().GetInt(name)
	if err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, usageError(fmt.Errorf("invalid --%s %d: expected a non-negative number", name, n))
	}
	return &n, nil
}

func splitFilterList(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// summarizeDebtFilter counts the filter pipeline stage by stage, as td-filter's
// summary does: total (the status scope), then rows the mode drops, then rows the
// severity filter drops, then rows the confidence filter drops, then rows the
// attempts bounds drop; matched is what survives all of them, before the --max
// cap. It returns those survivors too, so the selection is the same set the count
// describes.
func summarizeDebtFilter(folded []localdebt.Summary, f debtFilter) (debtFilterSummary, []localdebt.Summary) {
	scope := debtFilter{Status: f.Status}
	inMode := debtFilter{Status: f.Status, EstFloor: f.EstFloor, EstCeil: f.EstCeil}
	inSev := inMode
	inSev.SeverityList = f.SeverityList
	inConf := inSev
	inConf.Confidence = f.Confidence
	var s debtFilterSummary
	var matched []localdebt.Summary
	for _, sum := range folded {
		v := viewOfSummary(sum)
		if !scope.matchView(v) {
			continue
		}
		s.Total++
		if !inMode.matchView(v) {
			continue
		}
		if !inSev.matchView(v) {
			s.ExcludedBySeverity++
			continue
		}
		if !inConf.matchView(v) {
			s.ExcludedByConfidence++
			continue
		}
		if !f.matchView(v) {
			s.ExcludedByAttempts++
			continue
		}
		s.Matched++
		matched = append(matched, sum)
	}
	return s, matched
}

func renderDebtDocJSON(w io.Writer, doc any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(doc)
}

// renderDebtFilterAXI emits the same {items, summary} as standard TOON: items as
// a tabular array of the selection fields, projected onto fields, summary as an
// object, then help as the help[] next steps. Text cells are sanitized as every
// other --axi payload's are; full prints problem and fix whole.
func renderDebtFilterAXI(w io.Writer, doc debtFilterDoc, fields report.Fields, full bool, help []string) error {
	names, err := debtItemAXIColumns(fields)
	if err != nil {
		return err
	}
	rows := debtItemAXIRows(doc.Items, names, full)
	s := doc.Summary
	summary := toon.NewObject(
		toon.Field{Key: "total", Value: s.Total},
		toon.Field{Key: "matched", Value: s.Matched},
		toon.Field{Key: "max", Value: s.Max},
		toon.Field{Key: "mode", Value: s.Mode},
		toon.Field{Key: "excluded_by_severity", Value: s.ExcludedBySeverity},
		toon.Field{Key: "excluded_by_confidence", Value: s.ExcludedByConfidence},
		toon.Field{Key: "excluded_by_attempts", Value: s.ExcludedByAttempts},
	)
	payload := toon.NewObject(
		toon.Field{Key: "items", Value: rows},
		toon.Field{Key: "summary", Value: summary},
	)
	return writeAXIHelp(w, payload, help)
}

// Field selection for the debt rows (epic 165.1.1 T2, owner decision
// 2026-11-27, EST-9320 Q3), on T1's report.Fields. An item row defaults to four
// fields; file:line is a composite of file and line that only a selection
// emits; all restores the ten columns the rows carried before the default. A
// payload with a second row kind (clean's by_severity, group's groups) names
// its columns as <key>.<name> in the same --fields list.
var (
	debtItemFieldsAll     = []string{"id", "severity", "confidence", "status", "file", "line", "category", "est_minutes", "problem", "fix"}
	debtItemFieldsDefault = []string{"id", "severity", "file:line", "problem"}
	debtItemFieldsValid   = append(slices.Clone(debtItemFieldsAll), "file:line")
)

// addDebtFieldsFlag registers --fields on a debt AXI command: defaults is the
// item row default, and each scoped entry is a secondary row kind's key and
// default.
func addDebtFieldsFlag(cmd *cobra.Command, defaults []string, scoped ...debtFieldsScope) {
	usage := "with axi output, the comma-separated item columns to emit, in your order (default " + strings.Join(defaults, ",") + ")"
	for _, sc := range scoped {
		usage += "; name the " + sc.key + " columns " + sc.key + ".<column> (default " + strings.Join(sc.defaults, ",") + ")"
	}
	cmd.Flags().String("fields", "", usage+"; "+report.FieldsAllKeyword+" restores every column")
}

// debtFieldsScope is a secondary row kind --fields selects as <key>.<column>.
type debtFieldsScope struct {
	key      string
	defaults []string
}

// scopedFields returns cols written as key.<col>, the --fields names of a
// secondary row kind.
func scopedFields(key string, cols []string) []string {
	out := make([]string, len(cols))
	for i, c := range cols {
		out[i] = key + "." + c
	}
	return out
}

// debtItemAXIColumns resolves the item columns fields selects, once per run:
// the default four, all ten, or the caller's names in their order.
func debtItemAXIColumns(fields report.Fields) ([]string, error) {
	return fields.Select(debtItemFieldsDefault, debtItemFieldsAll, debtItemFieldsValid)
}

// debtItemAXIRows is the items tabular array debt filter, clean and group
// share: the selection fields projected onto names, text cells sanitized as
// every other --axi payload's are. problem and fix are previews (Exception 5):
// report.AXICell cuts one over 500 characters and names its full size, as the
// findings cells are cut; full (--full) prints them whole.
func debtItemAXIRows(items []localdebt.Record, names []string, full bool) []toon.Object {
	rows := make([]toon.Object, 0, len(items))
	for _, r := range items {
		rows = append(rows, toon.NewObject(report.Project([]toon.Field{
			{Key: "id", Value: goaxi.SanitizeString(r.ID)},
			{Key: "severity", Value: goaxi.SanitizeString(r.Severity)},
			{Key: "confidence", Value: goaxi.SanitizeString(r.Confidence)},
			{Key: "status", Value: debtStatusBucket(r.Status)},
			{Key: "file", Value: goaxi.SanitizeString(r.File)},
			{Key: "line", Value: r.Line},
			{Key: "file:line", Value: goaxi.SanitizeString(fmt.Sprintf("%s:%d", r.File, r.Line))},
			{Key: "category", Value: goaxi.SanitizeString(r.Category)},
			{Key: "est_minutes", Value: r.EstMinutes},
			{Key: "problem", Value: report.AXICell(r.Problem, full)},
			{Key: "fix", Value: report.AXICell(r.Fix, full)},
		}, names)...))
	}
	return rows
}

// addDebtFullFlag registers --full on a debt view whose items carry problem
// and fix previews.
func addDebtFullFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("full", false, "with axi output, print every problem and fix cell whole instead of cutting it at 500 characters")
}

// debtFullFlag reads --full on a debt view; off AXI it is refused like --fields.
func debtFullFlag(cmd *cobra.Command) (bool, error) {
	return fullFlag(cmd, axiFromContext(cmd.Context()), "--full applies only to axi output, not JSON output")
}
