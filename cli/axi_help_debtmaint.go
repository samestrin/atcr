package cli

import (
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// The debt maintenance group's help[] keys (epic 165.2.1 T4): debt import,
// sync-outcomes, compact, convert, backfill-justifications and recluster, plus
// the --output receipts of debt report and debt dashboard. They register their
// next steps here, through registerSuggestions, so cli/suggestions.go stays
// untouched.
//
// The steps are bare commands: --store is not on carryAllowlist, so a typed
// store value never rides into agent-facing help (as in cli/axi_help_debt.go).
// A dry run's next step is the real run; a real run's is the store it changed.
const (
	suggestDebtImport             suggestionKey = "debt:import"
	suggestDebtImportDryRun       suggestionKey = "debt:import:dry-run"
	suggestDebtSyncOutcomes       suggestionKey = "debt:sync-outcomes"
	suggestDebtSyncOutcomesReport suggestionKey = "debt:sync-outcomes:report"
	suggestDebtCompact            suggestionKey = "debt:compact"
	suggestDebtCompactDryRun      suggestionKey = "debt:compact:dry-run"
	suggestDebtConvert            suggestionKey = "debt:convert"
	suggestDebtConvertDryRun      suggestionKey = "debt:convert:dry-run"
	suggestDebtBackfill           suggestionKey = "debt:backfill-justifications"
	suggestDebtBackfillDryRun     suggestionKey = "debt:backfill-justifications:dry-run"
	suggestDebtRecluster          suggestionKey = "debt:recluster"
	// suggestDebtReport and suggestDebtDashboard follow a written --output file:
	// --check is what keeps the committed copy fresh. A passing --check has
	// nothing left to regenerate, so its next step is the store itself.
	suggestDebtReport         suggestionKey = "debt:report"
	suggestDebtReportCheck    suggestionKey = "debt:report:check"
	suggestDebtDashboard      suggestionKey = "debt:dashboard"
	suggestDebtDashboardCheck suggestionKey = "debt:dashboard:check"
)

// The placeholders the maintenance steps carry: the CLI cannot know which
// README or output file the agent wants next.
const (
	debtReadmePlaceholder = "<README>"
	debtOutputPlaceholder = "<file>"
)

func init() {
	registerSuggestions(suggestDebtImport, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtImportDryRun,
		nextStep{Command: "debt import", Args: []string{debtReadmePlaceholder}},
	)
	registerSuggestions(suggestDebtSyncOutcomes,
		nextStep{Command: "debt sync-outcomes", Args: []string{"--report"}},
	)
	registerSuggestions(suggestDebtSyncOutcomesReport,
		nextStep{Command: "debt sync-outcomes", Args: []string{"--td", debtReadmePlaceholder}},
	)
	registerSuggestions(suggestDebtCompact, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtCompactDryRun, nextStep{Command: "debt compact"})
	registerSuggestions(suggestDebtConvert, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtConvertDryRun, nextStep{Command: "debt convert"})
	registerSuggestions(suggestDebtBackfill, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtBackfillDryRun, nextStep{Command: "debt backfill-justifications"})
	registerSuggestions(suggestDebtRecluster, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtReport,
		nextStep{Command: "debt report", Args: []string{"--check", "--output", debtOutputPlaceholder}},
	)
	registerSuggestions(suggestDebtReportCheck, nextStep{Command: "debt list"})
	registerSuggestions(suggestDebtDashboard,
		nextStep{Command: "debt dashboard", Args: []string{"--check", "--output", debtOutputPlaceholder}},
	)
	registerSuggestions(suggestDebtDashboardCheck, nextStep{Command: "debt list"})
}

// writeDebtMaintResult writes r with key's steps as its help[]. For a list
// result with no rows the first step is the empty state's line, as diff-smell's
// clean scan does: every maintenance key has at least one step.
func writeDebtMaintResult(cmd *cobra.Command, key suggestionKey, r axiResult) error {
	help := renderSuggestions(key, debtAXIInvocation(cmd))
	if r.List && len(r.Items) == 0 {
		r.EmptyHelp, help = help[0], help[1:]
	}
	r.Help = help
	return writeAXIResult(cmd.OutOrStdout(), r)
}

// debtDryRunKey picks a command's dry-run key when --dry-run is set.
func debtDryRunKey(dryRun bool, real, dry suggestionKey) suggestionKey {
	if dryRun {
		return dry
	}
	return real
}

// writeDebtFileReceipt is debt report's and debt dashboard's agent-path receipt
// for a run that wrote (or, with --check, verified) the --output file: the
// document went to the file, so stdout is this one TOON document instead of
// nothing. output is the path as the user typed it, never the resolved one,
// which may carry a username. A human run writes nothing here.
func writeDebtFileReceipt(cmd *cobra.Command, key suggestionKey, output, content string, fields ...toon.Field) error {
	if !axiFromContext(cmd.Context()) {
		return nil
	}
	summary := append([]toon.Field{{Key: "output", Value: output}}, fields...)
	summary = append(summary, toon.Field{Key: "bytes", Value: len(content)})
	return writeDebtMaintResult(cmd, key, axiResult{Summary: summary})
}
