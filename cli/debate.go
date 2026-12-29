package cli

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/debate"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/spf13/cobra"

	goaxi "github.com/samestrin/go-axi"
	toon "github.com/toon-format/toon-go"
)

// newDebateCmd builds `atcr debate`: cross-examine a review's disputed findings
// (severity splits, gray-zone clusters, verification disagreements) through a
// bounded proposer/challenger/judge debate and integrate the rulings. It is the
// standalone counterpart to `atcr review --verify --debate` and shares the same
// internal/debate.Debate orchestration as the atcr_debate MCP tool. Runs after
// `atcr reconcile` (and, for verification disagreements, after `atcr verify`).
func newDebateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "debate [id-or-path]",
		Short: "Cross-examine disputed findings (proposer/challenger/judge)",
		Long: "Resolve reviewer disagreements through a bounded cross-examination: where reviewers " +
			"dispute severity, the reconciler leaves a gray-zone cluster, or a skeptic vote ties, a " +
			"proposer defends the finding, a challenger (a different model) attacks, and a judge (a third " +
			"distinct model) rules. The ruling replaces severity-max and settles the finding; survivors " +
			"are marked challenge-survived. Reads reconciled/findings.json; writes reconciled/debate.json " +
			"and per-item transcripts under debate/.",
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: runDebateCmd,
	}
	cmd.Flags().Bool("single-model", false,
		"allow the same-model persona fallback when fewer than 3 distinct models are available across the proposer/challenger/judge roles (default: skip and record unresolved)")
	addLogCallsFlag(cmd)
	// The root PersistentPreRunE propagates this into the command context; there
	// is no legacy pipe encoder for this command.
	cmd.Flags().Bool("axi", false, "emit the run values and next steps as a token-dense TOON payload on stdout for agent consumption")
	// Registered because every --axi command must carry it (TestAxiImpliesLegacyPipeFlag),
	// but rejected: the pipe encoder is frozen and deprecated.
	cmd.Flags().Bool("legacy-pipe", false, "not supported by this command; rejected")
	_ = cmd.Flags().MarkHidden("legacy-pipe")
	cmd.Annotations = map[string]string{noLegacyPipeAnnotation: "true"}
	return cmd
}

func runDebateCmd(cmd *cobra.Command, args []string) error {
	if legacy, _ := cmd.Flags().GetBool("legacy-pipe"); legacy {
		return usageError(errors.New("--legacy-pipe is not supported by debate; --axi emits standard TOON"))
	}
	// Checked before any I/O; its value is used once the config is loaded.
	if _, err := logCallsMode(cmd, ""); err != nil {
		return err
	}

	arg := ""
	if len(args) == 1 {
		arg = args[0]
	}
	reviewDir, err := resolveReviewDir(arg)
	if err != nil {
		return debateFailureError(err) // missing/incomplete review → exit 2
	}

	cfg, err := fanout.LoadReviewConfig(".", registry.CLIOverrides{})
	if err != nil {
		return usageError(err) // missing/invalid registry → exit 2
	}
	logMode, err := logCallsMode(cmd, cfg.Project.LogCalls)
	if err != nil {
		return err
	}
	ctx := calllog.WithMode(cmd.Context(), logMode)
	// The call log is scrubbed by the context's redactor. Without this one a full
	// log would hold a configured key that a provider echoed back.
	redactor := newRedactor(resolveRedactRoot(ctx, "."), fanout.RegistrySecretValues(cfg.Registry)...)
	ctx = log.NewContext(ctx, log.WithRedactor(log.FromContext(ctx), redactor))

	res, err := debate.Debate(ctx, ".", reviewDir, cfg.Registry, debate.Options{
		SingleModel: boolFlag(cmd, "single-model"),
	})
	if err != nil {
		if errors.Is(err, debate.ErrNoReconciledFindings) {
			return fmt.Errorf("no reconciled findings found in %s — run 'atcr reconcile' first", reviewDir)
		}
		return usageError(err)
	}

	// Under --axi the same values close the run as one TOON object plus the
	// suggestDebate help[] block on stdout (writeAXIHelp), so stdout carries no
	// prose line and no Next: line is written anywhere. Otherwise the prose line
	// and the stderr Next: lines print exactly as before --axi existed, in every
	// log format (writeNextLines, not the NDJSON-logging writeNextStepsCmd).
	reconciledDir := filepath.Join(reviewDir, "reconciled")
	inv := invocation{Flags: invocationFlags(cmd)}
	if !axiFromContext(cmd.Context()) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"debated %d item(s): %d upheld, %d overturned, %d split, %d unresolved (%d overflow, %d withheld) -> %s\n",
			res.Selected, res.Upheld, res.Overturned, res.Split, res.Unresolved, res.Overflow, res.Withheld,
			reconciledDir)
		writeNextLines(cmd, suggestDebate, inv)
		return nil
	}
	axiPayload := toon.NewObject(
		toon.Field{Key: "selected", Value: res.Selected},
		toon.Field{Key: "upheld", Value: res.Upheld},
		toon.Field{Key: "overturned", Value: res.Overturned},
		toon.Field{Key: "split", Value: res.Split},
		toon.Field{Key: "unresolved", Value: res.Unresolved},
		toon.Field{Key: "overflow", Value: res.Overflow},
		toon.Field{Key: "withheld", Value: res.Withheld},
		toon.Field{Key: "reconciled_dir", Value: goaxi.SanitizeString(reconciledDir)},
	)
	return writeAXIHelp(cmd.OutOrStdout(), axiPayload, renderSuggestions(suggestDebate, inv))
}

// debateFailureError wraps a non-ErrNoReconciledFindings error from debate.Debate
// with a consistent "debate failed:" prefix so `atcr debate` and
// `atcr review --debate` produce identical stderr shapes. Both map to exit 2.
func debateFailureError(err error) error {
	return usageError(fmt.Errorf("debate failed: %w", err))
}
