package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// telemetry_report.go implements `atcr quality-report`: the maintainer-facing view
// of the community prompt quality signal (Sprint 30.0, Story 4). It sources
// EXCLUSIVELY from Story 1's content-free localdebt.AggregateQualitySignal — never
// internal/reconcile or the raw reconciled findings (TestTelemetryReport_NoReconcileImport
// locks that at the import-graph level) — so nothing it renders can carry code,
// file paths, or finding text. It is a distinct command from `atcr report` (which
// renders reconciled findings) and never modifies or aliases it.

// qualityReportRow is one rendered row: an aggregated per-(persona, model) pair
// with its computed dismissal rate. Its seven fields are the whole allowlist the
// report exposes in either format — persona and model identifiers plus content-free
// counts and the derived rate. The unreproducible/attempts-exhausted counters are
// content-free too (adjudicated by /clarifications 2026-09-22): the LOCAL report
// renders them so a pair whose only outcomes are unmeasured-on-this-axis no longer
// masquerades as flawless — the reader sees where the outcomes went. The OUTBOUND
// payload keeps dropping those pairs (C2, qualitysignal.go) — only this local
// surface extends.
type qualityReportRow struct {
	Persona                string  `json:"persona"`
	Model                  string  `json:"model"`
	DismissedCount         int     `json:"dismissed_count"`
	ConfirmedCount         int     `json:"confirmed_count"`
	UnreproducibleCount    int     `json:"unreproducible_count"`
	AttemptsExhaustedCount int     `json:"attempts_exhausted_count"`
	DismissalRate          float64 `json:"dismissal_rate"`
}

const qualityReportHeading = "# Prompt Quality Signal\n\n" +
	"Persona+model reviewer prompts ranked by dismissal rate (descending): the prompts " +
	"whose findings maintainers most often dismiss (wontfix) surface first as over-reporting " +
	"candidates; the best-calibrated prompts (lowest dismissal / highest confirmation) sit at " +
	"the bottom. Derived only from local content-free outcome counters (dismissed, confirmed, " +
	"unreproducible, attempts-exhausted) — no code, file paths, or finding text.\n\n"

const qualityReportNoData = "No quality-signal data yet. Dismissed/confirmed counters accrue " +
	"as findings are resolved or dismissed (see `atcr debt resolve`).\n"

// newQualityReportCmd builds `atcr quality-report`. It is a structurally independent
// command with its own RunE — never a wrapper or alias of newReportCmd/runReport —
// and its help cross-references `atcr report` so the two similarly-named commands
// are not confused (the story's documented name-collision risk).
func newQualityReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "quality-report",
		Short: "Render the aggregate persona+model dismissed/confirmed quality signal",
		Long: "Render the community prompt quality signal: per-(persona, model) reviewer prompts\n" +
			"ranked by dismissal rate, aggregated from the local .atcr/debt store's dismissed\n" +
			"and confirmed outcomes. It is content-free — persona, model, and counts only,\n" +
			"never code or finding text.\n\n" +
			"This is DISTINCT from `atcr report`, which renders md/json/checklist/sarif views\n" +
			"over a run's reconciled findings. Use `atcr report` for one run's findings; use\n" +
			"`atcr quality-report` for which prompts over-report across many runs.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runQualityReport,
	}
	// --dir comes from the same helper the debt subcommands use, so every
	// store-reading command scripts identically and tests can point
	// quality-report at a fixture store without chdir.
	addDebtStoreFlag(cmd)
	cmd.Flags().String("format", "md", "output format: md or json")
	addJSONFlag(cmd)
	qualityReportAXIColumns.addFlag(cmd)
	return markAXIDefault(cmd)
}

// qualityReportAXIColumns are the AXI row columns (epic 165.1.1 fix AC5-E2):
// the default keeps the pair, its dismissals and the rate they rank by; the
// other outcome counts are behind --fields.
var qualityReportAXIColumns = axiListColumns{
	all: []string{
		"persona", "model", "dismissed_count", "confirmed_count", "unreproducible_count",
		"attempts_exhausted_count", "dismissal_rate",
	},
	defaults: []string{"persona", "model", "dismissed_count", "dismissal_rate"},
}

func runQualityReport(cmd *cobra.Command, _ []string) error {
	// Validate --format against the enum BEFORE any I/O: a bad value is a usage
	// error (exit 2), never conflated with a read failure (exit 1). This mirrors
	// runReport's format-first ordering, and folds in --json the same way.
	format, err := formatWithJSON(cmd)
	if err != nil {
		return err
	}
	if format != "md" && format != "json" {
		return usageError(fmt.Errorf("unknown format %q: supported formats are md, json", format))
	}
	axiMode, _ := axiModeFromContext(cmd.Context())
	axi := axiMode && !cmd.Flags().Changed("format")
	cols, err := qualityReportAXIColumns.names(cmd, axi)
	if err != nil {
		return err
	}

	// Warnings go to stderr like every other store reader: a malformed or
	// over-long line must never silently under-report the quality signal, and
	// stderr keeps the --format json stdout stream clean.
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	records, err := localdebt.ReadAll(dir, localdebt.ReadOpts{Writer: cmd.ErrOrStderr()})
	if err != nil {
		// A present-but-unreadable store is a genuine failure (exit 1), distinct
		// from the empty "no data" state below (a missing store reads as nil, nil).
		return &codedError{code: exitFailure, err: fmt.Errorf("reading local debt store: %w", err)}
	}
	rows := localdebt.AggregateQualitySignal(records)
	// The agent-path default (epic 165.2 T4, owner Q3): TOON only when the mode
	// is AXI and --format was NOT set — the flag's default is md, so an explicit
	// --format md|json (Changed) wins, as does --json (which already resolved the
	// mode to human). No axi format value exists. axiModeFromContext tolerates a
	// nil context: the existing tests drive this RunE without Execute.
	if axi {
		ranked := qualityReportRows(rows)
		items := make([]toon.Object, 0, len(ranked))
		for _, r := range ranked {
			items = append(items, toon.NewObject(
				toon.Field{Key: "persona", Value: r.Persona},
				toon.Field{Key: "model", Value: r.Model},
				toon.Field{Key: "dismissed_count", Value: r.DismissedCount},
				toon.Field{Key: "confirmed_count", Value: r.ConfirmedCount},
				toon.Field{Key: "unreproducible_count", Value: r.UnreproducibleCount},
				toon.Field{Key: "attempts_exhausted_count", Value: r.AttemptsExhaustedCount},
				toon.Field{Key: "dismissal_rate", Value: r.DismissalRate},
			))
		}
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			List:      true,
			Items:     projectAXIItems(items, cols),
			EmptyHelp: "atcr debt resolve <id>",
			Help:      renderSuggestions(suggestQualityReport, invocation{}),
		})
	}
	return renderQualityReport(cmd.OutOrStdout(), rows, format)
}

// renderQualityReport ranks the aggregated rows and writes them in the requested
// format. An empty row set is the "no data" state (exit 0): markdown prints a clear
// message, JSON prints a well-formed [] (never null). format is assumed already
// validated by the caller; any non-json value renders markdown.
func renderQualityReport(w io.Writer, rows []localdebt.QualityRow, format string) error {
	ranked := qualityReportRows(rows)
	if format == "json" {
		b, err := json.MarshalIndent(ranked, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(w, "%s\n", b)
		return err
	}
	return renderQualityReportMarkdown(w, ranked)
}

// qualityReportRows maps each aggregated row to a rendered row with its dismissal
// rate and sorts by rate descending, tie-broken by persona then model ascending
// (matching AggregateQualitySignal's own tie-break style). It always returns a
// non-nil slice so the JSON empty case marshals to [] rather than null.
//
// Persona and Model pass through cell HERE — the single funnel both renderers
// consume — because the report reads the shared public .atcr/debt/ store
// (debtStoreDir): world-appendable via `debt add`, MCP, and third-party tools,
// so these fields are attacker-influenceable text, not catalog-controlled
// slugs. cell flattens CR/LF/TAB to spaces (row structure) and strips the
// remaining control characters through sanitizeCell — covering the json
// renderer too: json.Marshal escapes the C0 range but emits C1
// (U+0080–U+009F) raw.
func qualityReportRows(rows []localdebt.QualityRow) []qualityReportRow {
	out := make([]qualityReportRow, 0, len(rows))
	for _, r := range rows {
		// NO 0/0 exclusion here, deliberately — and unlike buildQualitySignalPayload
		// (C2, qualitysignal.go), which keeps dropping these pairs. The outbound
		// payload has no columns for unreproducible/attempts-exhausted, so a pair
		// whose only outcomes are unmeasured-on-this-axis would print
		// `| 0 | 0 | 0.0% |` and read as a reviewer that has never been wrong.
		// This LOCAL report carries those counters as columns, so the same pair
		// now renders `| 0 | 0 | 3 | 0 | 0.0% |` and the reader sees where the
		// outcomes went (adjudicated by /clarifications 2026-09-22).
		//
		// A pair with NO outcome at all is a different shape: its only signal is
		// an Epic 36.1 reconciler-error count, which this report has no column
		// for, so it would render all zeros and read as a flawless reviewer.
		// Leave it out: the reconciler counts are a verdict on the grouping, not
		// on the reviewer, and the report's population stays what it was before
		// they existed.
		if r.DismissedCount+r.ConfirmedCount+r.UnreproducibleCount+r.AttemptsExhaustedCount == 0 {
			continue
		}
		out = append(out, qualityReportRow{
			Persona:                cell(r.Persona),
			Model:                  cell(r.Model),
			DismissedCount:         r.DismissedCount,
			ConfirmedCount:         r.ConfirmedCount,
			UnreproducibleCount:    r.UnreproducibleCount,
			AttemptsExhaustedCount: r.AttemptsExhaustedCount,
			DismissalRate:          dismissalRate(r.DismissedCount, r.ConfirmedCount),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].DismissalRate != out[j].DismissalRate {
			return out[i].DismissalRate > out[j].DismissalRate // over-reporting first
		}
		if out[i].Persona != out[j].Persona {
			return out[i].Persona < out[j].Persona
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// dismissalRate is dismissed / (dismissed + confirmed). A QualityRow no longer
// guarantees a non-zero denominator: Story 36.0 added the `unreproducible` and
// `attempts-exhausted` outcomes, which create a row without touching either of
// these two counters, so a 0/0 pair is a real shape. qualityReportRows no longer
// filters those pairs — the local report renders their counters in their own
// columns — so the zero-denominator arm below is the LIVE path for such rows,
// rendering 0.0% beside columns that say where the outcomes went.
func dismissalRate(dismissed, confirmed int) float64 {
	total := dismissed + confirmed
	if total == 0 {
		return 0
	}
	return float64(dismissed) / float64(total)
}

func renderQualityReportMarkdown(w io.Writer, rows []qualityReportRow) error {
	var b strings.Builder
	b.WriteString(qualityReportHeading)
	if len(rows) == 0 {
		b.WriteString(qualityReportNoData)
		_, err := io.WriteString(w, b.String())
		return err
	}
	b.WriteString("| Persona | Model | Dismissed | Confirmed | Unreproducible | Attempts Exhausted | Dismissal Rate |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- | --- |\n")
	for _, r := range rows {
		fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %d | %.1f%% |\n",
			escapeMarkdownCell(r.Persona), escapeMarkdownCell(r.Model),
			r.DismissedCount, r.ConfirmedCount, r.UnreproducibleCount, r.AttemptsExhaustedCount, r.DismissalRate*100)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// escapeMarkdownCell makes a persona/model identifier safe to interpolate into a
// markdown table cell: a literal pipe would break the column structure and a
// newline would break the row. Control characters (ESC, C0/C1, DEL, U+2028/9)
// are NOT this function's job — they are stripped upstream in qualityReportRows,
// the funnel every renderer reads, because the report's input is the shared,
// world-appendable .atcr/debt/ store and its text is untrusted. This guard holds
// the remaining markdown-structure line the render layer owns — enforced
// structurally, not left to input hygiene.
func escapeMarkdownCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "|", "\\|")
}
