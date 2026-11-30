package cli

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/samestrin/atcr/internal/audit"
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// newAuditReportCmd builds `atcr audit-report --pr <n>`: read the append-only
// audit ledger at .atcr/audit.log.jsonl, select the review runs recorded for the
// given PR, and print a one-page markdown compliance report (Epic 19.1). A PR
// with no recorded runs exits non-zero with a clear message (AC3).
func newAuditReportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "audit-report",
		Short: "Render a one-page compliance report for a PR's review runs",
		Args:  usageArgs(cobra.NoArgs),
		RunE:  runAuditReport,
	}
	cmd.Flags().Int("pr", 0, "pull-request number to report on (required)")
	return markAXIDefault(cmd)
}

func runAuditReport(cmd *cobra.Command, _ []string) error {
	if !cmd.Flags().Changed("pr") {
		return usageError(fmt.Errorf("--pr is required"))
	}
	pr, _ := cmd.Flags().GetInt("pr")
	if pr <= 0 {
		return usageError(fmt.Errorf("--pr must be a positive PR number, got %d", pr))
	}

	root, err := repoRoot()
	if err != nil {
		return usageError(fmt.Errorf("resolving repo root: %w", err))
	}
	auditPath := filepath.Join(root, ".atcr", "audit.log.jsonl")
	recs, err := audit.Load(auditPath)
	if err != nil {
		return usageError(err) // corrupt/unreadable ledger (exit 2)
	}

	forPR := make([]audit.Record, 0, len(recs))
	for _, r := range recs {
		if r.PR == pr {
			forPR = append(forPR, r)
		}
	}
	if len(forPR) == 0 {
		// AC3: an unknown --pr (a PR with no recorded runs, or an absent ledger)
		// exits non-zero with a clear, actionable message.
		return usageError(fmt.Errorf("no audit records found for PR #%d — run 'atcr review --pr %d' first, or verify the PR number", pr, pr))
	}

	// The agent-path default (epic 165.2 T4): one row per recorded run with the
	// minimal default fields (the per-severity breakdown stays in the human
	// report). An unknown PR is the exit-2 failure above, never an empty list.
	if axiFromContext(cmd.Context()) {
		items := make([]toon.Object, 0, len(forPR))
		for _, r := range forPR {
			total := 0
			for _, n := range r.Findings {
				total += n
			}
			items = append(items, toon.NewObject(
				toon.Field{Key: "ts", Value: r.Timestamp.UTC().Format(time.RFC3339)},
				toon.Field{Key: "base", Value: r.Base},
				toon.Field{Key: "head", Value: r.Head},
				toon.Field{Key: "findings", Value: total},
			))
		}
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			Summary:   []toon.Field{{Key: "pr", Value: pr}},
			List:      true,
			Items:     items,
			EmptyHelp: fmt.Sprintf("atcr review --pr %d", pr),
			Help:      renderSuggestions(suggestAuditReport, invocation{}),
		})
	}
	_, _ = fmt.Fprint(cmd.OutOrStdout(), audit.RenderReport(forPR, pr, time.Now()))
	return nil
}
