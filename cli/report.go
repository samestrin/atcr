package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/samestrin/atcr/internal/debate"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/validation"
	"github.com/spf13/cobra"

	goaxi "github.com/samestrin/go-axi"
)

// newReportCmd builds `atcr report`: render the supported views (report.Formats())
// over the reconciled findings.json.
func newReportCmd() *cobra.Command {
	// Derive the Short + --format help from report.Formats() — the single source of
	// truth the enum/validation already use — so adding a format (e.g. axi in Sprint
	// 31.0) can never leave the help text advertising a stale subset that the
	// invalid-format error and --format validation contradict (TD-001; mirrors the
	// MCP descReport/tools.go dynamic pattern).
	cmd := &cobra.Command{
		Use:   "report [id-or-path]",
		Short: "Render " + report.Formats() + " views over reconciled findings",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE:  runReport,
		// The root resolves the agent-path output mode for report too; runReport
		// uses it only to pick the default --format for stdout (epic 165 T1).
		Annotations: map[string]string{axiDefaultAnnotation: "format"},
	}
	cmd.Flags().String("format", "md", "output format: "+formatHelp())
	addJSONFlag(cmd)
	cmd.Flags().String("output", "", "write to a file instead of stdout")
	cmd.Flags().String("fields", "", "with axi output, the comma-separated findings columns to emit, in your order (default "+strings.Join(report.FindingsFieldsDefault, ",")+"); "+report.FieldsAllKeyword+" restores every column")
	cmd.Flags().Bool("full", false, "with axi output, print every findings cell whole instead of cutting it at 500 characters")
	cmd.Flags().Bool("disagreements", false, "render the disagreement radar: a ranked view of the highest-tension spots (severity splits, solo findings, gray-zone clusters) instead of the standard report")
	return cmd
}

// reportFormatText is report's --format alias of md: the human-format name the
// ATCR_FORMAT=text switch uses, accepted here and on no other command.
const reportFormatText = "text"

// formatHelp is report.Formats() with the legacy pipe format marked deprecated,
// so --help does not advertise it on equal footing while the fallback exists,
// followed by the text alias and the agent-path default (epic 165 T1).
func formatHelp() string {
	formats := report.FormatList()
	for i, f := range formats {
		if f == report.FormatPipe {
			formats[i] = f + " (deprecated)"
		}
	}
	return strings.Join(formats, ", ") + "; text is an alias of md. With no --format, stdout gets axi when it is not a terminal or an agent is detected (--human or ATCR_FORMAT=text keep md)"
}

func runReport(cmd *cobra.Command, args []string) error {
	// Validate --format against the enum before any I/O (TD-003): a bad value is
	// a usage error (exit 2), consistent with the rest of the CLI. --json is
	// folded in first, so `--json --format md` is the same usage error class.
	format, err := formatWithJSON(cmd)
	if err != nil {
		return err
	}
	if format == reportFormatText {
		format = report.FormatMarkdown
	}
	output, _ := cmd.Flags().GetString("output")
	// On the agent path (axiFromContext; see resolveAXIMode) a report written to
	// stdout defaults to AXI. An explicit --format or --json, and --output, keep
	// their format: a file is read by whoever asked for it, not by this pipe. The
	// disagreement radar has no AXI view, so it keeps md too.
	if !cmd.Flags().Changed("format") && !boolFlag(cmd, "json") && output == "" &&
		!boolFlag(cmd, "disagreements") && axiFromContext(cmd.Context()) {
		format = report.FormatAXI
	}
	if !report.ValidFormat(format) {
		return usageError(fmt.Errorf("unknown format %q: supported formats are %s", format, report.Formats()))
	}
	standardAXI := format == report.FormatAXI && !legacyPipeFromContext(cmd.Context())
	fields, err := fieldsFlag(cmd, report.FindingsFields, standardAXI)
	if err != nil {
		return err
	}
	// --full restores the cells standard AXI cuts; no other format cuts them that
	// way, so elsewhere it is refused like --fields rather than silently ignored.
	full := boolFlag(cmd, "full")
	if full && !standardAXI {
		return usageError(errors.New("--full applies only to standard AXI output, not human, JSON or legacy pipe output"))
	}

	// Validate --output (when set) before any rendering: resolve it to an
	// absolute, symlink-resolved path so a path under a system directory — or a
	// symlink that points into one — is rejected at the input layer (exit 2). The
	// resolved path is also the path written below, so the value validated is the
	// value used (no link-follow bypass between check and write).
	var outputPath string
	if output != "" {
		var err error
		outputPath, err = resolveOutputPath(output)
		if err != nil {
			return usageError(err)
		}
		if err := validation.FilePath(outputPath); err != nil {
			return usageError(err)
		}
	}

	arg := ""
	if len(args) == 1 {
		arg = args[0]
	}
	reviewDir, err := anchorDir(arg)
	if err != nil {
		return usageError(err)
	}

	findings, err := readReconciledFindings(reviewDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return usageError(err) // absent data → exit 2 (usage: run reconcile first)
		}
		return &codedError{code: exitFailure, err: err} // present-but-malformed → exit 1
	}

	var buf bytes.Buffer
	disagreements, _ := cmd.Flags().GetBool("disagreements")
	// The disagreement radar is a focused, ranked view; it replaces the standard
	// report rather than layering onto a chosen --format. --format json is
	// honored (machine-contract DisagreementsFile); unsupported combinations
	// (e.g. --disagreements --format checklist) are usage errors.
	switch {
	case disagreements:
		clusters, err := reconcile.ReadAmbiguousClusters(reviewDir)
		if err != nil {
			return usageError(fmt.Errorf("failed to read ambiguous clusters: %w", err))
		}
		df := reconcile.BuildDisagreements(findings, clusters)
		switch format {
		case report.FormatJSON:
			if err := report.RenderDisagreementsJSON(&buf, df); err != nil {
				return usageError(err)
			}
		case report.FormatMarkdown:
			if err := report.RenderDisagreements(&buf, df); err != nil {
				return usageError(err)
			}
		default:
			return usageError(fmt.Errorf("--disagreements does not support --format %s", format))
		}
	case format == report.FormatMarkdown:
		// The standard markdown report carries the radar above its findings. A
		// corrupt ambiguous.json degrades to a findings-only radar rather than
		// failing the report (the dedicated --disagreements view above surfaces
		// such errors explicitly instead).
		df := reconcile.LoadDisagreements(reviewDir, findings)
		// Contested-findings section (Epic 6.0): a present-but-malformed debate.json
		// degrades to no section rather than failing the report, matching the
		// tolerant-read contract the radar uses for ambiguous.json.
		cr := loadContested(reviewDir)
		// Reviewers read `name (role)` from the roles the review recorded in
		// its dir (Epic 83.0 T5); a review without that record keeps bare names.
		roles := reconcile.ReadReviewerRoles(reviewDir)
		if err := report.RenderMarkdownWithRoles(&buf, findings, df, cr, roles); err != nil {
			return usageError(err)
		}
	case format == report.FormatPipe || (format == report.FormatAXI && legacyPipeFromContext(cmd.Context())):
		// The deprecated legacy pipe encoder: `--format pipe`, or `--format axi`
		// under the global ATCR_LEGACY_PIPE switch. The switch is resolved once in
		// the root PersistentPreRunE and read here via legacyPipeFromContext — the
		// same single-resolution-point contract the AXI surfaces use. Same pagination
		// knob and exit class as the standard AXI branch below; the notice goes to
		// stderr so stdout stays payload-only.
		if format == report.FormatPipe {
			warnLegacyPipe(cmd.Context(), "--format pipe")
		} else {
			warnLegacyPipe(cmd.Context(), "ATCR_LEGACY_PIPE")
		}
		if err := report.RenderPipeAXIPaginated(&buf, findings, axiMaxLinesFromEnv(cmd.ErrOrStderr())); err != nil {
			return fmt.Errorf("axi output rendering failed: %w", err)
		}
	case format == report.FormatAXI:
		// AXI routes through the single shared pagination wrapper (AC 03-04): the
		// same internal/report step atcr review --axi's findings path would use, so
		// neither command reimplements truncation. The line cap resolves once from
		// ATCR_AXI_MAX_LINES (AC 03-03); RenderAXIPaginated caps the rows, and emits
		// the total and truncated keys (AC 03-01/03-02, as amended by Epic 35.16.11.1).
		// --full swaps in the entry point that prints every cell whole.
		render := report.RenderAXIPaginated
		if full {
			render = report.RenderAXIPaginatedFull
		}
		maxLines := axiMaxLinesFromEnv(cmd.ErrOrStderr())
		if err := render(&buf, findings, maxLines, fields); err != nil {
			// An AXI serialization fault is an internal, non-operator-fixable rendering
			// fault → exit 1 (generic failure), left unwrapped so it defaults to
			// exitFailure (AC 02-02 Error Scenario 3, which names `atcr report --axi`).
			return fmt.Errorf("axi output rendering failed: %w", err)
		}
		// Next-step suggestions (Epic 42.0) follow the payload, after it rendered.
		// Standard AXI only: the document and machine formats, and the legacy pipe
		// encoder above, stay byte-identical. A row-capped payload leads with the
		// command that retrieves the remainder (Exception 4).
		steps := renderSuggestions(suggestReport, invocation{Flags: invocationFlags(cmd)})
		if len(findings) > report.AXIRowLimit(maxLines) {
			steps = append([]string{axiMaxLinesStep(len(findings), full)}, steps...)
		}
		if err := goaxi.WriteHelp(&buf, steps); err != nil {
			return fmt.Errorf("axi output rendering failed: %w", err)
		}
	default:
		if err := report.Render(&buf, findings, format); err != nil {
			// The non-AXI formats deliberately keep their legacy usage-error (exit 2)
			// classification for post-load render faults — preserved for compatibility:
			// AC 02-02 scoped exit-code reconciliation to AXI-introduced errors only,
			// and CI consumers key on exit 2 as the usage/config class for these
			// formats. The asymmetry with the AXI branch above (internal render fault →
			// exit 1) is intentional, not an unexamined gap.
			return usageError(err)
		}
	}

	if output == "" {
		_, err := cmd.OutOrStdout().Write(buf.Bytes())
		return err
	}
	if err := os.WriteFile(outputPath, buf.Bytes(), 0o644); err != nil {
		// A local I/O failure is an infrastructure/usage error (exit 2), the
		// same classification reconcile.go applies to its disk writes.
		return usageError(fmt.Errorf("failed to write report to %q: %w", outputPath, err))
	}
	return nil
}

// resolveOutputPath returns the --output target in absolute, SYMLINK-resolved
// form so validation and the subsequent write both act on the same on-disk
// location. Resolving symlinks first closes a bypass where --output is a symlink
// into a system directory: filepath.Abs would validate the link path while
// os.WriteFile follows the link to its target.
//
// The guarantee is scoped to symlinks by construction. A HARDLINK is a second
// name for the same inode with nothing to resolve — no path-level check can see
// it — so `--output` pointing at a hardlink writes through to the shared inode
// wherever it also lives. That is not an escalation: writing still requires the
// invoking user's own write permission on that inode, so protected files stay
// unreachable, and rejecting multiply-linked targets would reject legitimate ones. A not-yet-created output file has
// no on-disk form to resolve, so it falls open to the absolute path (mirrors
// resolveRedactRoot's fail-open in review.go).
func resolveOutputPath(output string) (string, error) {
	output, err := validation.ExpandHome(output)
	if err != nil {
		return "", fmt.Errorf("--output: %w", err)
	}
	abs, err := absFn(output)
	if err != nil {
		return "", fmt.Errorf("resolving --output: %w", err)
	}
	abs, err = followDanglingLinkLeaf(abs)
	if err != nil {
		return "", err
	}
	resolved, err := evalSymlinksFn(abs)
	if err == nil {
		return resolved, nil
	}
	// EvalSymlinks resolves only a path whose components all exist, so a
	// not-yet-created leaf fails the whole-path resolve above. Resolve the parent
	// directory (which does exist for any valid write target) and rejoin the leaf,
	// so a symlinked PARENT pointing into a system location is still caught before
	// validation and os.WriteFile act — closing the new-file case of the bypass.
	// Fall open to the absolute path only when the parent is genuinely absent too.
	dir, base := filepath.Split(abs)
	resolvedDir, dirErr := evalSymlinksFn(filepath.Clean(dir))
	if dirErr != nil {
		return abs, nil
	}
	return filepath.Join(resolvedDir, base), nil
}

// maxOutputLinkHops bounds the dangling-symlink chain followDanglingLinkLeaf will
// walk, so a link cycle terminates instead of spinning.
const maxOutputLinkHops = 8

// followDanglingLinkLeaf resolves a write target whose LEAF is a symlink pointing
// at something that does not exist yet. EvalSymlinks fails on such a path — every
// component must exist — so without this the caller would validate the LINK's own
// path while os.WriteFile follows the link and creates its TARGET. Planting a
// dangling link is the cheapest form of the escape the resolver exists to stop.
//
// A path with no leaf symlink is returned unchanged, so this is a no-op for the
// ordinary case.
//
// It fails CLOSED. Running out of hops, or failing to read a link, means the real
// destination is UNKNOWN — and an unknown destination must not be handed to a
// validator that would then vet the link's own path while the write follows the
// rest of the chain. Falling open here is a bypass with a chain one link longer
// than the budget, so the budget must end in an error, not a guess.
func followDanglingLinkLeaf(abs string) (string, error) {
	for i := 0; i <= maxOutputLinkHops; i++ {
		info, err := os.Lstat(abs)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			// Not a link (or gone): this is the real destination. Checking at the
			// TOP of each pass, including the pass after the last follow, is what
			// makes a chain of exactly maxOutputLinkHops links resolve rather than
			// trip the budget.
			return abs, nil
		}
		if i == maxOutputLinkHops {
			break
		}
		target, err := os.Readlink(abs)
		if err != nil {
			return "", fmt.Errorf("resolving --output: cannot read the symlink %q: %w", abs, err)
		}
		if !filepath.IsAbs(target) {
			// A relative target resolves against the link's REAL directory, not the
			// lexical one. When the link is reached through a symlinked ancestor
			// those differ, and joining lexically would name a third location —
			// neither the link nor its target — which is then what gets created.
			parent, perr := evalSymlinksFn(filepath.Dir(abs))
			if perr != nil {
				return "", fmt.Errorf("resolving --output: cannot resolve the directory of the symlink %q: %w", abs, perr)
			}
			target = filepath.Join(parent, target)
		}
		abs = filepath.Clean(target)
	}
	return "", fmt.Errorf("resolving --output: more than %d chained symlinks; refusing to write to an unresolvable target",
		maxOutputLinkHops)
}

// loadContested reads the debate stage's reconciled/debate.json (Epic 6.0) and
// maps it onto the report's presentation-only Contested view. It is the seam that
// keeps the report package decoupled from the debate package: the command (the
// composition root) owns the artifact read and the mapping. A missing debate.json
// (the stage never ran) or a malformed one degrades to an empty report — the
// contested section is then omitted — matching the radar's tolerant-read contract.
func loadContested(reviewDir string) report.ContestedReport {
	df, found, err := debate.ReadDebateFile(reviewDir)
	if err != nil || !found {
		return report.ContestedReport{}
	}
	items := make([]report.Contested, 0, len(df.Items))
	for _, it := range df.Items {
		items = append(items, report.Contested{
			File:               it.File,
			Line:               it.Line,
			Outcome:            it.Outcome,
			OriginalSeverity:   it.OriginalSeverity,
			SettledSeverity:    it.SettledSeverity,
			Judge:              it.Judge,
			Reasoning:          it.Reasoning,
			Reason:             it.Reason,
			ChallengeSurvived:  it.ChallengeSurvived,
			SingleModel:        it.SingleModel,
			ClusterDecision:    it.ClusterDecision,
			UnresolvedAttempts: it.UnresolvedAttempts,
		})
	}
	// Split the overflow list by cause, so the report can give each its own remedy:
	// a cap overflow is recoverable by raising debate.max_items, a withheld item is
	// not (withholdExhausted runs before selection). The withheld half is also
	// LISTED, not merely counted: on the run that withholds an item it has no
	// ItemResult, so without the listing its diagnosis vanishes and a conflated
	// integer is all that is left (TD cli/report.go:284).
	overflow, withheld := 0, 0
	var withheldItems []report.Withheld
	var overflowItems []report.Overflow
	for _, ov := range df.Overflow {
		if ov.Reason == debate.OverflowAttemptsExhausted {
			withheld++
			withheldItems = append(withheldItems, report.Withheld{
				File: ov.File, Line: ov.Line, Severity: ov.Severity,
				Problem: ov.Problem, Reason: ov.Reason,
				UnresolvedAttempts: ov.UnresolvedAttempts,
			})
			continue
		}
		overflow++
		// The cap-overflow half is LISTED too. Its recorded attempt count is what the
		// carry onto debate.json exists to preserve, so an item already partway to
		// the withholding ceiling stays visible on the run whose cap dropped it
		// (TD cli/report.go:321).
		overflowItems = append(overflowItems, report.Overflow{
			File: ov.File, Line: ov.Line, Severity: ov.Severity,
			Problem: ov.Problem, UnresolvedAttempts: ov.UnresolvedAttempts,
		})
	}
	return report.ContestedReport{
		Items: items, Overflow: overflow, Withheld: withheld,
		WithheldItems:             withheldItems,
		OverflowItems:             overflowItems,
		UnresolvedAttemptsCeiling: debate.MaxUnresolvedAttempts,
	}
}

// readReconciledFindings wraps the shared reconcile loader with the CLI's
// guidance: a missing findings.json is the "run reconcile first" usage error.
func readReconciledFindings(reviewDir string) ([]reconcile.JSONFinding, error) {
	findings, err := reconcile.ReadReconciledFindings(reviewDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no reconciled data found: run 'atcr reconcile' first: %w", err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to parse findings: %w", err)
	}
	return findings, nil
}
