package cli

import (
	"context"
	"errors"
	"fmt"
	reclib "github.com/samestrin/atcr/reconcile"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/samestrin/atcr/internal/audit"
	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/debate"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/gitrange"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/metrics"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/sandbox"
	"github.com/samestrin/atcr/internal/scorecard"
	"github.com/samestrin/atcr/internal/telemetry"
	"github.com/samestrin/atcr/internal/validation"
	"github.com/samestrin/atcr/internal/verify"
	"github.com/spf13/cobra"

	goaxi "github.com/samestrin/go-axi"
)

// writeAuditRecord appends one audit record for the review at reviewDir to
// auditPath. On failure it logs the error and writes a visible stderr warning so
// a systematically failing compliance ledger is not silent. It returns the number
// of records appended (0 on failure).
func writeAuditRecord(stderr io.Writer, ctx context.Context, auditPath, reviewDir string, ts time.Time, pr int, base, head string) int {
	n, err := audit.RecordReview(auditPath, reviewDir, ts, pr, base, head)
	if err != nil {
		log.FromContext(ctx).Warn("failed to append audit record", "error", err)
		if stderr != nil {
			_, _ = fmt.Fprintf(stderr, "warning: failed to append audit record: %v\n", err)
		}
		return 0
	}
	if n > 0 {
		log.FromContext(ctx).Debug("appended audit record", "records", n, "pr", pr, "path", auditPath)
	}
	return n
}

// newReviewReport builds the ReviewComplete payload for a finished fan-out,
// shared by `atcr review` and `atcr resume` so the two cannot drift on which
// summary fields they report. Reconciled stays false until withReconciledCounts
// fills the finding counts.
func newReviewReport(result *fanout.ReviewResult, pr int, base, head string) hookobs.ReviewReport {
	return hookobs.ReviewReport{
		RunID:           result.ID,
		ReviewDir:       result.Dir,
		Base:            base,
		Head:            head,
		PRNumber:        pr,
		Partial:         result.Summary.Partial,
		AgentsTotal:     result.Summary.Total,
		AgentsSucceeded: result.Summary.Succeeded,
		AgentsFailed:    result.Summary.Failed,
	}
}

// withReconciledCounts returns rep with the in-process reconcile's finding
// counts filled and Reconciled set.
func withReconciledCounts(rep hookobs.ReviewReport, total int, bySeverity map[string]int64) hookobs.ReviewReport {
	rep.Reconciled = true
	rep.Findings = total
	rep.FindingsBySeverity = make(map[string]int, len(bySeverity))
	for sev, n := range bySeverity {
		rep.FindingsBySeverity[sev] = int(n)
	}
	return rep
}

// findingsBySeverity counts the reconciled findings per normalized severity.
func findingsBySeverity(rec reconcile.Result) map[string]int64 {
	bySeverity := make(map[string]int64, len(severityOrder))
	for _, f := range rec.Findings {
		bySeverity[reconcile.NormalizeSeverity(f.Severity)]++
	}
	return bySeverity
}

// reviewReverifyRequested reports whether the verify stage should re-verify
// findings that already carry a verdict: the intent-named --reverify, or the
// deprecated polysemous --fresh resolving by context (--fresh + --verify).
func reviewReverifyRequested(cmd *cobra.Command) bool {
	if boolFlag(cmd, "reverify") {
		return true
	}
	return boolFlag(cmd, "fresh") && boolFlag(cmd, "verify")
}

// reviewNoFileCacheRequested reports whether a baseline scan should bypass the
// file-hash skip: the intent-named --no-file-cache, or the deprecated
// polysemous --fresh resolving by context (--fresh with --all/--scope, --dir
// being --scope's own deprecated alias).
func reviewNoFileCacheRequested(cmd *cobra.Command) bool {
	if boolFlag(cmd, "no-file-cache") {
		return true
	}
	return boolFlag(cmd, "fresh") &&
		(cmd.Flags().Changed("all") || cmd.Flags().Changed("scope") || cmd.Flags().Changed("dir"))
}

// newReviewCmd builds `atcr review`: resolve the git range, build payloads,
// create the review directory, and fan out to the persona pool.
func newReviewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Fan a code change out to the reviewer pool",
		// --dry-run short-circuits near the top of runReview, after only the
		// --preview-url, --fields and --log-calls checks (see the comment there), above the --resume/--force mutual-exclusion check and the
		// --auto-fix handling — document that silent precedence here, in the
		// command's Long help, since the flag's own usage string lives in the
		// shared addQualitySignalFlags registration.
		Long: "Fan a code change out to the reviewer pool.\n\n" +
			"--dry-run prints the content-free quality-signal payload and exits before any\n" +
			"review work begins. It takes precedence over every action flag: when --dry-run\n" +
			"is set, flags such as --auto-fix, --resume, and --force are ignored (no resume,\n" +
			"no overwrite, no fixes — the preview renders and the command exits).\n" +
			"--preview is a deprecated alias for --dry-run.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runReviewWithHelp,
	}
	cmd.Flags().String("id", "", "review id (default: <YYYY-MM-DD>_<branch-slug>)")
	cmd.Flags().String("output-dir", "", "write the review tree to this path instead of .atcr/reviews/<id>/ (mutually exclusive with --id; does not update .atcr/latest)")
	cmd.Flags().String("payload", "", "payload mode override: diff, blocks, or files")
	cmd.Flags().Int("timeout", 0, "global timeout in seconds (overrides config)")
	cmd.Flags().Int64("byte-budget", 0, "per-payload byte budget, 0 = unlimited (overrides config)")
	cmd.Flags().Int("max-tokens", 0, "output-token cap per reviewer call (overrides each agent's max_tokens and the built-in default). Raise it for reasoning/thinking models, which spend output budget on chain-of-thought and otherwise finish mid-reasoning and return an empty review. Note the cap is also reserved out of the context window when sizing the payload, so raising it narrows each agent's input budget. Like every CLI-tier override (--timeout, --max-parallel, --byte-budget, --payload), it is re-resolved from live config on a --resume rather than replayed from the interrupted run: retype it there to apply it to the pending agents, or they are sized from config alone.")
	cmd.Flags().Int("max-units", registry.DefaultMaxUnits, "with --all/--scope: the most bins one persona's plan may hold; a larger plan is refused before anything is sent. Raise it, or narrow --scope, to review a bigger tree. The diff path keeps its own 64-chunk ceiling")
	cmd.Flags().Int("max-parallel", 0, "max concurrent parallel-lane agent calls, 0 = unbounded (default when unset: 10 from config, not unbounded)")
	cmd.Flags().String("fail-on", "", "one-shot: review + reconcile, then exit 1 if any finding at/above this severity survives")
	cmd.Flags().Bool("verify", false, "one-shot: chain review -> reconcile -> verify (adversarial skeptics) in a single run")
	cmd.Flags().Float64(requireCoverageFlag, 0, "exit 1 (after the artifacts and summary are written) when fewer than this percentage (0-100) of in-scope files were reviewed by at least one persona, read from the run's chunks.json; applies to multi-chunk --all/--scope runs and to --resume")
	cmd.Flags().Bool("require-verified", false, "with --verify and --fail-on: gate counts only skeptic-confirmed (VERIFIED) findings — the strictest gate")
	cmd.Flags().Bool("reverify", false, "with --verify: re-verify findings that already carry a verdict (the verify meaning of the deprecated --fresh)")
	cmd.Flags().Bool("no-file-cache", false, "with --all/--scope: bypass the file-hash skip and re-review every in-scope file (the baseline meaning of the deprecated --fresh)")
	cmd.Flags().Bool("fresh", false, "with --verify: re-verify findings that already carry a verdict; with --all/--scope: bypass the file-hash skip and re-review every in-scope file (deprecated: resolves to --reverify with --verify, to --no-file-cache with --all/--scope)")
	// Hidden like the other deprecated aliases: the inventory lists it as one.
	_ = cmd.Flags().MarkHidden("fresh")
	cmd.Flags().Bool("thorough", false, "with --verify: use 3 skeptics per finding with majority rule")
	cmd.Flags().Bool("exec", false, "with --verify: let skeptics reproduce findings in a sandbox (requires a [sandbox] block in .atcr/config.yaml that passes preflight); refuses otherwise")
	cmd.Flags().String("min-severity", "", "with --verify: skip findings below this severity floor (default MEDIUM)")
	cmd.Flags().Bool("debate", false, "one-shot: chain a cross-examination stage (proposer/challenger/judge) after reconcile/verify, settling disputed findings")
	cmd.Flags().Bool("single-model", false, "with --debate: allow the same-model persona fallback when fewer than 3 distinct models are available")
	cmd.Flags().String("resume", "", "resume an interrupted/failed review (latest | <id> | <path>): run only pending agents into the existing directory, then reconcile")
	cmd.Flags().Bool("force", false, "overwrite an existing review directory, backing it up to <dir>.bak first (applies to --id and --output-dir collisions; mutually exclusive with --resume)")
	cmd.Flags().Bool("no-cache", false, "bypass the diff cache read and force a fresh review; fresh results are still written back to .atcr/cache")
	cmd.Flags().Bool(threatMapFlag, false, "before the review, ask the threat_map.agent (a cheap mapper using the nora persona; the old threat_mapper key still works but is deprecated) which changed files are security relevant, and send only those to the reviewers; the rest are listed in each status.json as threat_map_dropped. If the mapper fails, every file is reviewed. Git-range reviews only")
	cmd.Flags().Bool("no-ignore", false, "review files matched by the repo-root .gitignore/.atcrignore that are normally filtered out of the payload")
	cmd.Flags().String("scope", "", "review every non-ignored, git-tracked file under this repo-root-relative directory as a scoped baseline scan (no diff range; mutually exclusive with --base/--head/--merge-commit/--all)")
	cmd.Flags().String("dir", "", "deprecated alias for --scope")
	// Hidden rather than MarkDeprecated — see addDebtStoreFlag for why (the
	// parse-time warning pollutes merged-stream output consumers).
	_ = cmd.Flags().MarkHidden("dir")
	cmd.Flags().String("sprint-plan", "", "path to a sprint/epic plan (markdown); its content is injected as a SCOPE CONSTRAINT before the diff so reviewers suppress findings unrelated to the plan's work items and report each plan item the diff does not implement (\"Unmet plan item:\", category contract); a missing or empty plan is ignored")
	cmd.Flags().Int("pr", 0, "pull-request number to stamp on this run's audit record; falls back to GITHUB_REF (refs/pull/<n>/...) when unset")
	cmd.Flags().Bool("axi", false, "emit a token-dense, ANSI/Markdown-free TOON payload on stdout for agent consumption; diagnostics and progress stay on stderr (Agent eXperience Interface)")
	cmd.Flags().Bool("legacy-pipe", false, "with --axi, emit the deprecated pipe-delimited payload instead of standard TOON (also ATCR_LEGACY_PIPE=1)")
	cmd.Flags().String("fields", "", "with --axi, the comma-separated review_summary columns to emit, in your order (default "+strings.Join(report.ReviewSummaryFieldsDefault, ",")+"); "+report.FieldsAllKeyword+" restores every column")
	cmd.Flags().String(previewURLFlag, "", "the page a visual-verification spec opens (https://, or http:// on a loopback host: localhost, 127.0.0.0/8, ::1); with felix in the roster, felix writes e2e/felix-<review id>.spec.ts, the browser runs it in the sandbox, and the visual_review.agent reviews the screenshots")
	cmd.Flags().Bool(allowCloudVisionFlag, false, "with --preview-url: let the visual_review.agent sit on a non-loopback host; the screenshot pixels then leave this machine, and secret_guard does not scan pixels")
	cmd.Flags().String(configDirFlag, "", "load the project config (.atcr/config.yaml, .atcr/registry.yaml and .atcr/personas, including auto_fix.validate_command and sandbox:) from this directory instead of the reviewed tree; the current directory is still the tree under review. The reviewed tree's .atcr/config.yaml, registry.yaml, personas and ignore.yaml are not read, and the one-time telemetry notice reads and records its marker in this directory too")
	addLogCallsFlag(cmd)
	addRangeFlags(cmd)
	addBaselineFlags(cmd)
	addAutoFixFlags(cmd)
	addSyncCloudFlags(cmd)
	addQualitySignalFlags(cmd)
	return cmd
}

// previewURLFlag names `atcr review --preview-url` (Epic 36.0.1): the page a
// visual-verification spec opens. This slice only validates it; 36.0.2 reads it.
const previewURLFlag = "preview-url"

// configDirFlag names `atcr review --config-dir` (Epic 49.2): the directory whose
// .atcr project config the run loads while it reviews the current directory, so
// a webhook auto-fix of an untrusted PR head runs the operator's
// validate_command and sandbox rather than the PR's.
const configDirFlag = "config-dir"

// configRootFromFlags returns the directory the project config is loaded from:
// "." when --config-dir is unset, else its value made absolute. A blank value
// or one that is not an existing directory is a usage error (exit 2).
func configRootFromFlags(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed(configDirFlag) {
		return ".", nil
	}
	v, _ := cmd.Flags().GetString(configDirFlag)
	v = strings.TrimSpace(v)
	if v == "" {
		return "", usageError(errors.New("--config-dir must not be empty"))
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		return "", usageError(fmt.Errorf("--config-dir %q: %w", v, err))
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", usageError(fmt.Errorf("--config-dir %q is not an existing directory", v))
	}
	return abs, nil
}

// ValidatePreviewURL vets a --preview-url value with the --telemetry-endpoint
// rule: https:// always, http:// only for a loopback host (localhost,
// 127.0.0.0/8, ::1), and anything else rejected without echoing the value.
func ValidatePreviewURL(previewURL string) error {
	return validateHTTPSOrLoopbackURL("--"+previewURLFlag, previewURL)
}

// outputDirFromFlags resolves the --output-dir override for `atcr review`. It
// returns "" when the flag is unset (the default .atcr/reviews/<id>/ layout). An
// explicit value is mutually exclusive with --id (the id is meaningless when the
// path is explicit) and must be non-empty; a relative path is resolved against
// CWD here, at flag-parse time, so PrepareReview receives an absolute path.
// Every rejection is a usageError so it maps to exit 2.
func outputDirFromFlags(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("output-dir") {
		return "", nil
	}
	if cmd.Flags().Changed("id") {
		return "", usageError(errors.New("--output-dir and --id are mutually exclusive"))
	}
	dir, _ := cmd.Flags().GetString("output-dir")
	if strings.TrimSpace(dir) == "" {
		return "", usageError(errors.New("--output-dir must not be empty"))
	}
	expanded, err := validation.ExpandHome(strings.TrimSpace(dir))
	if err != nil {
		return "", usageError(fmt.Errorf("--output-dir: %w", err))
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", usageError(fmt.Errorf("resolving --output-dir: %w", err))
	}
	// Validate the resolved (absolute, cleaned) path, not the raw value: a
	// legitimate relative path like ../reviews resolves clean and passes, while
	// a path under a system directory (/etc, /proc, /sys) is rejected by the
	// input-validation layer (exit 2) before any review work begins.
	if err := validation.FilePath(abs); err != nil {
		return "", usageError(err)
	}
	return abs, nil
}

// sprintPlanPath returns the --sprint-plan flag value (trimmed). Empty when the
// flag is unset, which leaves the review diff-wide (Epic 12.2). The path is
// passed through verbatim (relative paths resolve against CWD when the engine
// reads the file); a missing/unreadable plan is handled in the engine, not here,
// so a bad path never blocks flag parsing.
func sprintPlanPath(cmd *cobra.Command) string {
	v, err := cmd.Flags().GetString("sprint-plan")
	if err != nil {
		panic(fmt.Sprintf("sprintPlanPath: undefined flag %q: %v", "sprint-plan", err))
	}
	return strings.TrimSpace(v)
}

// prNumberFromFlags resolves the pull-request number to stamp on this run's
// audit record. The explicit --pr flag wins (when set to a positive value);
// otherwise it falls back to parsing the CI-provided GITHUB_REF, which GitHub
// sets to refs/pull/<n>/merge (or /head) on pull-request events. This mirrors
// atcr's flag-wins/env-fallback convention (--repo/GITHUB_REPOSITORY,
// --token/GITHUB_TOKEN). A local run with neither yields 0 (no PR), which the
// audit record omits — the run is still recorded, just without a PR.
func prNumberFromFlags(cmd *cobra.Command) int {
	if cmd.Flags().Changed("pr") {
		n, _ := cmd.Flags().GetInt("pr")
		if n < 0 {
			n = 0
		}
		return n
	}
	return prFromGitHubRef(os.Getenv("GITHUB_REF"))
}

// prFromGitHubRef extracts the PR number from a GitHub pull-request ref of the
// form refs/pull/<n>/merge or refs/pull/<n>/head. Any other ref shape (a branch
// ref, a tag, a malformed pull ref) yields 0 — atcr never guesses a PR number
// from an ambiguous ref.
func prFromGitHubRef(ref string) int {
	const prefix = "refs/pull/"
	if !strings.HasPrefix(ref, prefix) {
		return 0
	}
	rest := ref[len(prefix):]
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return 0
	}
	n, err := strconv.Atoi(rest[:slash])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// commitBaselineWriteback persists the baseline (--all/--scope) incremental
// file-hash index after a completed run, so the NEXT run can skip files whose
// content has not changed (Sprint 35.0 Story 4/5). No-op for a diff-range review.
//
// This is the single implementation of the write-back gate, shared by the fresh
// (runReview) and resumed (runResume) paths so the two cannot drift.
//
// Gated on Succeeded > 0 so a run where every agent failed does not record its
// files as "reviewed" (which would wrongly skip them forever). Partial chunk
// coverage does NOT discard the write-back (Epic 35.2 / TD-013; pre-35.2 one
// failed chunk of up to 64 threw away every successfully-reviewed file's hash):
// CommitBaselineIndex records only the files covered by SUCCEEDED chunks and
// excludes the failed chunks' files, so the next run re-reviews the uncovered
// ones — or the whole repository when coverage was zero and nothing was
// recorded. The uncovered set is attributed inside the engine (runEngine,
// pre-merge) because Summary collapses per-chunk outcomes into a bare count.
// Still fail-open: an uncovered file is re-scanned, never silently skipped.
//
// The coverage log is driven by prep.BaselineCoverage — what the write-back
// ACTUALLY recorded — and deliberately NOT by Summary.UnreviewedChunks.
// mergeResultGroup sets that field only for a persona with a MIX of succeeded and
// failed chunks (internal/fanout/chunker.go), so a persona that failed WHOLLY
// contributes 0 and a run can record nothing at all while the summary reads clean.
// Keying the operator signal off it left exactly that run silent.
//
// An index-write failure is logged, never fatal (AC 04-01 ES1). The
// cancelled-context early return enforces the interrupt precondition: the
// write-back never fires on a cancelled run.
func commitBaselineWriteback(ctx context.Context, baseline bool, prep *fanout.PreparedReview, result *fanout.ReviewResult) {
	if !baseline || prep == nil || result == nil || result.Summary.Succeeded == 0 {
		return
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if ierr := prep.CommitBaselineIndex(result.ID); ierr != nil {
		log.FromContext(ctx).Warn("baseline scan: could not persist the file-hash index (review is unaffected; next run does a full scan)", "err", ierr)
	}
	recorded, excluded := prep.BaselineCoverage()
	switch {
	case recorded == 0 && excluded > 0:
		// Nothing was covered: CommitBaselineIndex skipped the write entirely, so the
		// index is frozen at its prior state and the next scan re-reads the whole
		// scope. Without this line that outcome is indistinguishable from a clean run.
		//
		// "unreviewed_chunks" alone MISLEADS here: a salvaged or think-suppressed slot
		// is StatusOK and reported nothing, so it is not an unreviewed chunk, and a run
		// can reach this arm with every chunk OK and that counter at zero. Naming the
		// cause is the difference between the operator turning off inline reasoning and
		// the operator raising a budget that was never the problem.
		log.FromContext(ctx).Warn("baseline scan: no file was covered by a succeeded chunk, so the file-hash index was left untouched and the next run re-scans the whole scope",
			"excluded_files", excluded, "unreviewed_chunks", result.Summary.UnreviewedChunks, "deferred_files", result.Summary.DeferredFiles,
			"contributed_nothing_slots", result.Summary.ContributedNothingCount,
			"cause", baselineWithheldCause(result.Summary))
	case excluded > 0:
		log.FromContext(ctx).Warn("baseline scan: partial coverage; only the files covered by succeeded chunks were recorded, so the next run re-scans the rest",
			"recorded_files", recorded, "excluded_files", excluded, "unreviewed_chunks", result.Summary.UnreviewedChunks, "deferred_files", result.Summary.DeferredFiles,
			"contributed_nothing_slots", result.Summary.ContributedNothingCount,
			"cause", baselineWithheldCause(result.Summary))
	default:
		log.FromContext(ctx).Debug("baseline scan: file-hash index updated",
			"recorded_files", recorded, "excluded_files", excluded)
	}
}

// baselineWithheldCause names WHY the baseline write-back withheld a coverage set,
// so the operator is pointed at the remedy that actually applies.
//
// It is selected, not constant. The two arms above previously hard-coded the salvage
// wording whenever excluded > 0, so a run whose exclusion came purely from failed
// chunks, or from a slot that re-packed its payload and reviewed only a subset,
// still told the operator to turn off inline reasoning — the opposite of the
// comment's stated intent, and on every partial-coverage run (TD cli/review.go:281).
//
// Ordered by the counter the caller publishes beside it: when a slot really did
// contribute nothing the salvage remedy is right, and that wins over the others
// because it is the cause the surrounding comment exists to name. UnreviewedChunks
// counts only a persona with a MIX of succeeded and failed chunks, so a persona that
// failed WHOLLY reaches this selector with both counters at zero; Summary.Failed is
// the counter that names it, and it must be read before the default, or a failed
// slot is reported as a re-pack (TD cli/review.go:314). DeferredFiles names the
// maxChunksPerAgent ceiling (Epic 35.16.13 T6): every dispatched slot can report ok
// while the deferred files went to no slot at all. With none of the four set,
// every slot reported ok, which leaves the re-packed subset as the only reason a
// file can go uncovered.
func baselineWithheldCause(s fanout.Summary) string {
	switch {
	case s.ContributedNothingCount > 0:
		return "a salvaged or think-suppressed reply contributed nothing while still reporting ok"
	case s.UnreviewedChunks > 0:
		return "failed chunks left files unreviewed while the persona still reported ok"
	case s.Failed > 0:
		return "a slot failed, so none of its tagged files were reviewed"
	case s.DeferredFiles > 0:
		return "the chunk ceiling deferred files that no slot was sent"
	default:
		return "a slot re-packed its payload and reviewed only a subset of its tagged files"
	}
}

// runReview resolves the range, loads config, and runs the full review flow.
// Range/config problems are usage errors (exit 2); an all-agents-failed review
// is a plain failure (exit 1) with the artifacts preserved on disk.
func runReview(cmd *cobra.Command, _ []string) (err error) {
	// --preview-url is a usage error (exit 2) when set to anything the rule
	// rejects, checked first so a bad value never starts any review work.
	if cmd.Flags().Changed(previewURLFlag) {
		v, _ := cmd.Flags().GetString(previewURLFlag)
		if verr := ValidatePreviewURL(v); verr != nil {
			return usageError(verr)
		}
	}

	// --dry-run renders the outbound quality-signal payload locally and sends
	// nothing (Story 3). It short-circuits at the top of RunE — before the --resume
	// branch, the --sync-cloud precondition, the opt-in gate, and any
	// transport/credential resolution — so it works for an undecided user with no
	// ATCR_API_KEY and never runs a review (AC 03-01/03-02). (Cobra's pure
	// range-flag PreRunE still validates flag combinations before RunE, but does no
	// I/O, network, gate, or credential access.) Its output is the marshal of the
	// shared buildQualitySignalPayload, identical to what a real send would transmit.
	// --axi gates every human-oriented stdout write below behind a single mode
	// value propagated by the root PersistentPreRunE (AC 01-03). Read once here,
	// before the --dry-run short-circuit so --fields can be checked against it;
	// the auto-fix guard below and every later write site consult axiMode rather
	// than re-reading the context.
	axiMode := axiFromContext(cmd.Context())
	// Snapshot the resolved legacy-pipe choice once, like axiMode, so the
	// summary renderer reads one local rather than re-reading the wrapped
	// context at each call site (TD: cli/review_summary.go:103).
	legacyMode := legacyPipeFromContext(cmd.Context())
	// --fields is checked before --dry-run and any review work, so a typo is a
	// usage error on a dry run too and costs no fan-out.
	summaryFields, err := fieldsFlag(cmd, report.ReviewSummaryFields, axiMode && !legacyMode)
	if err != nil {
		return err
	}
	// So is --log-calls; its value is used once the config is loaded.
	if _, err := logCallsMode(cmd, ""); err != nil {
		return err
	}

	if handled, perr := maybePreviewQualitySignal(cmd); handled {
		return perr
	}

	// --axi and --auto-fix are mutually exclusive (exit 2): --auto-fix drives an
	// interactive write-back/PR flow whose stdout handoff (orchestrateAutoFix) is not
	// a consumable findings payload, so the combination is rejected up front rather
	// than silently leaking human text onto the axi stream (fresh path) or silently
	// dropping --auto-fix (resume path). Placed ABOVE the --resume dispatch so the
	// guard fires for `review --resume --axi --auto-fix` too (AC 01-03 Edge Case 3,
	// AC 02-02 Error Scenario 2). --dry-run wins over both and short-circuits above.
	if axiMode && boolFlag(cmd, "auto-fix") {
		return usageError(errors.New("--axi and --auto-fix are mutually exclusive: --auto-fix drives an interactive write-back/PR flow, not a consumable findings payload"))
	}

	// --resume targets an existing review directory and runs only its pending
	// agents (epic 4.1.1); it is a distinct flow from a fresh review, so branch
	// before any new-review flag handling.
	if cmd.Flags().Changed("resume") {
		// --resume (continue an existing review non-destructively) and --force
		// (back up and overwrite it) are opposite collision resolutions; passing
		// both is a usage error (Epic 4.7 AC1b). Checked here, before the resume
		// short-circuit, so the conflict fires regardless of flag order.
		if cmd.Flags().Changed("force") {
			return usageError(errors.New("--resume and --force are mutually exclusive"))
		}
		// A resume reuses the original run's threat map from its manifest and never
		// re-maps (Epic 37.0), so the flag has nothing to change here.
		if boolFlag(cmd, threatMapFlag) {
			return usageError(errors.New("--threat-map cannot be combined with --resume: a resume reuses the threat map recorded by the original run"))
		}
		// --sync-cloud is not wired into the resume recovery flow, and this return
		// is upstream of both resolveSyncCloud and the result==nil warning below —
		// so without this notice the flag is dropped in total silence, whether or
		// not a --cloud-endpoint was supplied. Say it here rather than refusing in
		// PreRunE (which addSyncCloudFlags deliberately suppresses for --resume):
		// a documented no-op should be disclosed, not fatal.
		if boolFlag(cmd, "sync-cloud") {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: --sync-cloud is ignored on --resume: the resume recovery flow pushes no scorecard")
		}
		anchor, _ := cmd.Flags().GetString("resume")
		return runResume(cmd, anchor)
	}

	// Resolve --sync-cloud preconditions before any review work so a missing/empty
	// ATCR_API_KEY (exit 3) or a bad --cloud-endpoint (exit 2) fails fast — before
	// gitrange resolution, config load, and any paid agent call (Story 4). Placed
	// after the --resume short-circuit: --sync-cloud is not wired into the resume
	// recovery flow this sprint.
	syncPlan, err := resolveSyncCloud(cmd)
	if err != nil {
		return err
	}

	// result is assigned later by fanout.ExecuteReview. It is declared up front so
	// an early return (before any result exists) can still observe whether a
	// --sync-cloud push was skipped and warn the user instead of dropping it silently.
	var result *fanout.ReviewResult
	if syncPlan.enabled {
		defer func() {
			if result == nil {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: --sync-cloud push skipped because the run did not produce a result")
			}
		}()
	}

	ctx := cmd.Context()
	base, _ := cmd.Flags().GetString("base")
	head, _ := cmd.Flags().GetString("head")
	mergeCommit, _ := cmd.Flags().GetString("merge-commit")
	idOverride, _ := cmd.Flags().GetString("id")

	// Resolve --output-dir (mutually exclusive with --id, relative→absolute)
	// before any review work, so a bad flag combination is a usage error (exit 2)
	// with no wasted API calls.
	outputDir, err := outputDirFromFlags(cmd)
	if err != nil {
		return err
	}

	// --config-dir (Epic 49.2) moves every project-config read below — the gate
	// and consensus tiers, the roster, the registry overlay, personas, auto_fix
	// and sandbox — to the named directory; "." (the reviewed tree) otherwise.
	configRoot, err := configRootFromFlags(cmd)
	if err != nil {
		return err
	}

	// Resolve the gate threshold (--fail-on flag > project config > registry)
	// before any review work; a bad configured value is a usage error (exit 2).
	// The consensus level rides the SAME tier load — `review` has no --consensus
	// flag, so its value is purely configured — but comes back RAW: its enum
	// check is deferred to the reconcile-only branch below, because a plain
	// `atcr review` never reconciles and must not abort on a level it cannot
	// use. A broken project config still fails here, via the gate.
	threshold, rawConsensus, err := resolveGateAndRawConsensus(cmd, configRoot)
	if err != nil {
		return err
	}
	// --require-coverage (Epic 35.16.13 T5): validated before any review work so a
	// bad percentage is a usage error with no wasted API calls; applied last.
	coveragePct, requireCoverage, err := requireCoverageThreshold(cmd)
	if err != nil {
		return err
	}

	// --verify chains review -> reconcile -> verify (AC 04-02). Validate its
	// --min-severity here too, before any API calls, so a bad value fails fast.
	verifyFlag, _ := cmd.Flags().GetBool("verify")
	// --exec only has consumers in the verify stage (skeptics/repro); reject the
	// silent no-op of `review --exec` without --verify (Epic 11.0).
	if execFlag, _ := cmd.Flags().GetBool("exec"); execFlag && !verifyFlag {
		return usageError(errors.New("--exec requires --verify (execution reproduction runs in the adversarial verify stage)"))
	}
	verifyMinSev := ""
	if verifyFlag {
		if verifyMinSev, err = verifyMinSeverity(cmd); err != nil {
			return err
		}
	}
	// execBackend is resolved AFTER gitrange.Resolve and LoadReviewConfig so that
	// cheap local validation (bad range, invalid registry) fails fast without paying
	// for a sandbox preflight container spawn. It is still resolved before any paid
	// review API calls.
	var execBackend sandbox.Backend
	var execTestCmd []string
	var execTimeout time.Duration

	// --debate chains the cross-examination stage after reconcile (and verify, when
	// present). It needs no extra validation: it runs on reconciled findings and is
	// independent of --verify, though the canonical chain is --verify --debate.
	debateFlag, _ := cmd.Flags().GetBool("debate")

	// --require-verified hardens the one-shot gate to count only VERIFIED findings.
	// It needs a gate (--fail-on) and a stage that produces confirmed verdicts:
	// --verify, or --debate (a debate uphold/split writes verdict "confirmed",
	// promoted to VERIFIED — debate alone genuinely yields verified findings, the
	// same semantics the MCP handleDebate gates on). Without any verdict-producing
	// stage a strict gate would silently pass everything, so fail fast as a usage
	// error (parity with `atcr reconcile` and the MCP debate handler).
	requireVerified, _ := cmd.Flags().GetBool("require-verified")
	if requireVerified && (threshold == "" || (!verifyFlag && !debateFlag)) {
		return usageError(errors.New("--require-verified requires --fail-on and --verify or --debate"))
	}

	// --single-model only affects the debate stage's casting (it opts into the
	// same-model persona fallback). Without --debate it is silently a no-op, so a
	// user setting it alone gets no effect and no feedback; fail fast as a usage
	// error, mirroring the --require-verified guard.
	singleModel, _ := cmd.Flags().GetBool("single-model")
	if singleModel && !debateFlag {
		return usageError(errors.New("--single-model requires --debate"))
	}

	// --auto-fix (Sprint 17.0, Story 6) is the opt-in write-back flow. Its
	// refuse-without-backend gate is resolved after config load (it needs the
	// project config) but before any fix is applied; afBackend carries the
	// resolved backend forward to the post-reconcile orchestration.
	autoFix := boolFlag(cmd, "auto-fix")
	var afBackend autoFixBackend
	// --auto-fix-base (Epic 49.2) names the branch the fix PR targets instead of
	// the resolved default branch; checked here so a bad value fails before any
	// review work.
	afBase, err := autoFixBaseOverride(cmd)
	if err != nil {
		return err
	}

	// Resolve the consensus level only when this run will actually reconcile —
	// the one-shot in-process reconcile below is its only consumer, and a plain
	// `atcr review` never reaches it, so a bad config-tier value must not abort
	// a run the setting cannot influence. On a reconciling run it is still
	// resolved before any review work: a bad configured value is a usage error
	// (exit 2), and resolving it late would burn a full (paid) fan-out before
	// failing. There is deliberately no --consensus flag on `review` (epic
	// 35.9.1 scope), so this reads the config/registry tiers only; threading it
	// at all is what keeps `consensus:` from being honored by `atcr reconcile`
	// yet silently ignored on the one-shot path.
	consensusLevel := ""
	if threshold != "" || verifyFlag || debateFlag || autoFix {
		consensusLevel, err = validateConsensus(rawConsensus)
		if err != nil {
			return err
		}
		// Record the effective level for the same reason cli/reconcile.go does:
		// it can come from ~/.config/atcr/registry.yaml with nothing local naming
		// it, and ConsensusFiltered == 0 alone cannot distinguish "off" from
		// "strict with nothing to filter". Logged at resolve time, not post-run,
		// so the level is still recorded when the fan-out or reconcile below fails.
		log.FromContext(cmd.Context()).Info("consensus filter level resolved", "consensus", consensusLevel)
	}

	// --scope (Sprint 35.0, Story 2; deprecated alias --dir) scopes a baseline
	// scan to a subtree. Validate
	// the path against the repo root here — before any payload work — so a bad path
	// is a usage error (exit 2); returns the canonical repo-root-relative scope (""
	// when unset). The mutual-exclusion check (PreRunE) has already run, so a
	// --scope combined with a range flag or --all never reaches this point.
	dirScope, err := validateDirFlag(cmd, ".")
	if err != nil {
		return err
	}

	// --all (Sprint 35.0, Story 1) and --scope (Story 2) are both full-repository /
	// subtree baseline scans: they have no diff range, so branch before
	// gitrange.Resolve and skip range resolution entirely when either is set. A
	// zero-valued Resolution stands in so the downstream request builder never
	// dereferences nil; the baseline dispatch to PrepareReviewFromRepo runs below.
	// When neither is set the existing range-resolution path runs unchanged.
	baseline := cmd.Flags().Changed("all") || cmd.Flags().Changed("scope") || cmd.Flags().Changed("dir")
	// --auto-fix needs a base branch to open its fix PR against, which it derives
	// from the resolved range's DefaultBranch. A baseline scan resolves no range,
	// so auto-fix would fail only AFTER a full (paid) repo review and reconcile —
	// reject the combination up front instead (exit 2). Baseline auto-fix can be a
	// follow-up once a range-less default-branch resolution exists.
	if baseline && autoFix {
		if cmd.Flags().Changed("scope") || cmd.Flags().Changed("dir") {
			scopeName := "--scope"
			if !cmd.Flags().Changed("scope") {
				scopeName = "--dir"
			}
			return usageError(fmt.Errorf("%s cannot be combined with --auto-fix: a scoped baseline scan has no diff range to derive an auto-fix base branch from", scopeName))
		}
		return usageError(errors.New("--all cannot be combined with --auto-fix: a full-repository baseline scan has no diff range to derive an auto-fix base branch from"))
	}
	// The threat-map phase (Epic 37.0) scopes a git-range review; a baseline scan
	// has no change set to map.
	if baseline && boolFlag(cmd, threatMapFlag) {
		return usageError(errors.New("--threat-map applies to git-range reviews only; it cannot be combined with --all or --scope"))
	}
	res := &gitrange.Resolution{}
	if !baseline {
		res, err = gitrange.Resolve(ctx, ".", gitrange.Options{Base: base, Head: head, MergeCommit: mergeCommit})
		if err != nil {
			// A SIGINT/SIGTERM during range resolution surfaces as context.Canceled
			// here; route it to the graceful interrupt path (exit 1 + notice) rather
			// than a confusing "review failed: context canceled" usage error (exit 2).
			if errors.Is(ctx.Err(), context.Canceled) {
				return interruptedBeforeFanout(cmd)
			}
			// A range failure aborts the pipeline before any agent runs — a usage
			// error (exit 2), per AC 03-02 Error Scenario 2 ("review failed: ...").
			return usageError(fmt.Errorf("review failed: %w", err))
		}
	}

	cfg, err := fanout.LoadReviewConfig(configRoot, cliOverrides(cmd))
	if err != nil {
		return usageError(err) // missing/invalid config → exit 2
	}
	logMode, err := logCallsMode(cmd, cfg.Project.LogCalls)
	if err != nil {
		return err
	}
	ctx = calllog.WithMode(ctx, logMode)
	if banner := cfg.Registry.ProjectProviderBanner(); banner != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), banner)
	}

	// The --auto-fix backend must be fully configured before any review work so a
	// half-configured run refuses fast (exit 2) instead of reviewing, applying,
	// and stalling mid-flow. The gate is shape-only (no network/exec); "." is the
	// working-tree root every review runs against.
	if autoFix {
		if afBackend, err = validateAutoFixBackend(cmd, cfg.Project, "."); err != nil {
			return err
		}
	}

	if verifyFlag {
		if execBackend, execTestCmd, execTimeout, err = resolveExec(cmd, cfg.Project); err != nil {
			return err // refuse-without-backend / preflight failure (exit 2)
		}
	}
	threatMapper, err := threatMapperFromFlags(ctx, cmd, cfg)
	if err != nil {
		return err
	}
	visual, err := visualStageFromFlags(ctx, cmd, cfg, baseline)
	if err != nil {
		return err
	}

	now := time.Now()
	req := fanout.ReviewRequest{
		Repo: ".",
		Root: ".",
		Range: fanout.ReviewRange{
			Base:          res.Base,
			Head:          res.Head,
			DetectionMode: res.DetectionMode,
			DefaultBranch: res.DefaultBranch,
			CommitCount:   res.CommitCount,
		},
		Branch:         gitrange.CurrentBranch(ctx, "."),
		Date:           now.Format("2006-01-02"),
		TimeSuffix:     now.Format("150405"),
		StartedAt:      now,
		IDOverride:     idOverride,
		OutputDir:      outputDir,
		Force:          boolFlag(cmd, "force"),
		NoCache:        boolFlag(cmd, "no-cache"),
		NoIgnore:       boolFlag(cmd, "no-ignore"),
		Dir:            dirScope,
		SprintPlanPath: sprintPlanPath(cmd),
		PRNumber:       prNumberFromFlags(cmd),
		// --no-file-cache (or its deprecated --fresh alias on a baseline scan)
		// bypasses the incremental file-hash skip on a baseline scan (Sprint
		// 35.0 Story 5). ONLY that flag does this: --force keeps its unrelated
		// overwrite-existing-review-directory meaning and is never a skip-bypass alias
		// (AC 05-03 EC1). Read unconditionally; only the baseline prepare paths consume
		// it, so it is an inert no-op on a diff-range review (AC 04-04 S2).
		Fresh: reviewNoFileCacheRequested(cmd),
		// --threat-map (Epic 37.0): nil unless the flag is set.
		ThreatMapper: threatMapper,
		// --preview-url (Epic 36.0.2): nil unless felix is in the roster and the flag is set.
		Visual: visual,
		// --verify snapshots the review head for its skeptics, so a baseline
		// scan refuses a dirty tree under its scope (EST-5102).
		Verify: verifyFlag,
	}

	// Run the two review phases separately so build-phase failures (persona
	// resolution, unknown provider, prompt render — configuration errors per
	// AC 03-02) map to exit 2, while an all-agents-failed execution stays the
	// plain exit 1 with artifacts preserved on disk. --all (Sprint 35.0) prepares
	// from the whole tracked repository instead of a git range; every later phase
	// (ExecuteReview, RunReconcile) is unchanged.
	var prep *fanout.PreparedReview
	if baseline {
		prep, err = fanout.PrepareReviewFromRepo(ctx, cfg, req)
	} else {
		prep, err = fanout.PrepareReview(ctx, cfg, req)
	}
	if err != nil {
		// An interrupt during payload build / scaffolding cancels the context; no
		// review directory exists yet, so route to the graceful no-results path
		// instead of a usage error.
		if errors.Is(ctx.Err(), context.Canceled) {
			return interruptedBeforeFanout(cmd)
		}
		// TD-010: a baseline re-scan whose every in-scope file is unchanged since
		// the last completed review is a successful no-op (the common CI re-run
		// path), not the exit-2 usage error an empty repository gets. Exit 0 with
		// a notice pointing at the --no-file-cache escape hatch; nothing was scaffolded.
		// Under --axi the notice goes to stderr so stdout stays payload-only.
		if errors.Is(err, fanout.ErrAllFilesUnchanged) {
			w := cmd.OutOrStdout()
			if axiMode {
				w = cmd.ErrOrStderr()
			}
			_, _ = fmt.Fprintf(w, "%v; nothing to review (use --no-file-cache to force a full re-scan)\n", err)
			// No review was created, so the next-step help must not point at one
			// (writeReviewHelp reads this mark).
			cmd.SetContext(context.WithValue(cmd.Context(), nothingToReviewKey{}, true))
			return nil
		}
		return usageError(err)
	}
	// --auto-fix reports the review's token usage (writeAutoFixUsage) as the last
	// stdout line of every exit from here on: the review directory now exists,
	// and a fan-out, verify, debate or auto-fix failure has spent tokens the
	// webhook runner must charge. Registered as soon as PrepareReview succeeds,
	// ahead of every defer registered after it, so LIFO runs those first and this
	// line still prints last. It is not the function's first defer: the
	// conditional --sync-cloud skip warning (cli/review.go:499) is registered
	// earlier, so it runs after this one, but it writes to stderr only and cannot
	// displace the stdout usage line. A failure above this point created no review
	// and spent no review tokens, so it reports none.
	if autoFix {
		defer writeAutoFixUsage(cmd.OutOrStdout(), prep.Dir)
	}
	// Record each reviewer's persona role for the markdown reports' `name
	// (role)` labels (Epic 83.0 T5), from the registry and persona dirs this
	// review already loaded. Display metadata: a failed write leaves bare names.
	_ = reconcile.WriteReviewerRoles(prep.Dir, registry.ReviewerRoles(cfg.Registry.Agents, cfg.PersonaDirs))

	// The review id is the earliest correlation anchor (it exists only after
	// PrepareReview). correlateAndRedact attaches it to the context logger so every
	// downstream stage — execute, reconcile, verify — emits log lines greppable by
	// review_id (AC9), and installs sink-level redaction (AC5/AC6) for the whole
	// review — including the resolved registry key values (epic 4.9) so non-sk-/
	// non-Bearer keys are scrubbed by exact value, not only by token shape. Shared
	// with runResume so the contract can't drift between paths. From here on use
	// this correlated ctx, never cmd.Context() again.
	secrets, secretWarnings := prep.SecretValues()
	ctx = correlateAndRedact(ctx, prep.ID, prep.Repo, secrets...)
	// Audit identity (Epic 35.0): stamp the review id and stage so an observer
	// can group this run's invocations, including the --verify/--debate/
	// --auto-fix stages, which refine Stage further downstream.
	ctx = hookobs.WithCall(ctx, hookobs.Call{RunID: prep.ID, ReviewDir: prep.Dir, Stage: "review"})
	for _, w := range secretWarnings {
		log.FromContext(ctx).Debug(w)
	}

	if err := preflightAPIKeys(prep.Slots); err != nil {
		// The review dir is already scaffolded: record the cause so `atcr status`
		// reports failed, not in_progress until the stale deadline (EST-8137).
		// Best-effort; the exit-2 error is the primary signal.
		_ = prep.MarkStartFailed(err)
		return err // no slot can authenticate → exit 2 before any provider call
	}

	// Snapshot the summary counters before fan-out so the end-of-review summary can
	// diff against this baseline and report only this review's contribution, not the
	// process-cumulative registry totals (correct even if a future process runs more
	// than one review against the shared DefaultRegistry).
	metricsBaseline := snapshotSummaryMetrics(metrics.DefaultRegistry)

	result, err = fanout.ExecuteReview(ctx, newCompleter(ctx), prep)

	// Graceful interrupt (SIGINT/SIGTERM cancelled the root context): completed
	// agents are already persisted by WritePool and the manifest is marked
	// interrupted, so report what was saved and stop — running reconcile/verify on
	// a cancelled context would only fail. The check is on the parent ctx, the one
	// signal that survives the engine's per-agent timeout classification. Exit 1
	// (consistent with the 10s force-exit path); skips the normal success line so
	// an interrupted run is never reported as "succeeded".
	if errors.Is(ctx.Err(), context.Canceled) {
		return reportInterrupt(cmd, ctx, result, prep)
	}

	// The interrupt path returned above, so this never fires on a cancelled run.
	commitBaselineWriteback(ctx, baseline, prep, result)

	// End-of-review status + metrics summary (Epic 4.4 AC3): the one-line outcome
	// plus duration, agent outcome, API calls, and findings. Both are emitted before
	// the all-agents-failed error guard below, so an exit-1 review (every agent
	// failed, artifacts preserved) still prints the breakdown an operator most needs
	// on a failure. The summary diffs the post-review registry against metricsBaseline
	// so the counts reflect this review alone — the same metrics the MCP server exports.
	// Note: time.Since(now) is CLI-level elapsed time (includes range resolution,
	// config load, and scaffolding overhead); atcr_review_duration_seconds is
	// engine-level (starts inside fanout.ExecuteReview). The two values measure
	// slightly different spans and will rarely agree exactly — this is intentional.
	// axiWerr captures a broken-stdout run-summary payload write (axi mode only) so
	// the history/audit ledgers below are recorded before the fault is surfaced.
	var axiWerr error
	if result != nil {
		// writeReviewHelp reads this dir for the review's state, including on
		// the all-agents-failed exit below.
		cmd.SetContext(context.WithValue(cmd.Context(), reviewDirKey{}, result.Dir))
		summaryDelta := snapshotSummaryMetrics(metrics.DefaultRegistry).sub(metricsBaseline)
		// Chunk coverage (Epic 35.16.13 T5), read back from the chunks.json records
		// the fan-out just finished writing; reported on success, partial and
		// all-failed alike, since it is emitted before the error guard below.
		cov := readRunCoverage(ctx, result.Dir, result.ChunkRecordErr)
		// --axi replaces the one-line outcome + the four human summary lines with a
		// single token-dense TOON run-summary payload on stdout; the human lines are
		// gated off entirely (AC 01-03). An axi render fault is left unwrapped so it
		// defaults to exitFailure (1), never a usageError — an internal serialization
		// fault is not operator-fixable (AC 02-02 Error Scenario 3).
		if axiMode {
			// A write failure here (only reachable if stdout itself is broken, e.g. a
			// closed pipe) is captured, not returned: the history/audit ledgers below
			// must still record the run before the fault is surfaced (the payload is
			// undeliverable either way, but the compliance record is not). The fault
			// stays unwrapped → exitFailure (1), never a usageError (AC 02-02 Error
			// Scenario 3).
			if werr := writeReviewSummaryAXI(cmd.OutOrStdout(), legacyMode, summaryFields, result.ID, result.Dir, summaryDelta, cov); werr != nil {
				axiWerr = fmt.Errorf("axi output rendering failed: %w", werr)
			}
		} else {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "review %s: %d/%d agents succeeded (%s)\n",
				result.ID, result.Summary.Succeeded, result.Summary.Total, result.Dir)
			writeReviewSummary(cmd.OutOrStdout(), summaryDelta, time.Since(now))
			writeCoverageLine(cmd.OutOrStdout(), cov)
		}

		// --sync-cloud push (Story 4): an explicit, user-invoked action, DEFERRED so
		// it fires once runReview's full outcome is finalized — the history/audit
		// ledgers below and the one-shot reconcile/verify/debate/gate all run first.
		// This mirrors reconcile.go's push-last ordering: an optional cloud auth
		// rejection must never skip core bookkeeping or the --fail-on gate (AC 04-04
		// EC2 — the finalized run outcome must not be corrupted). The outcome is read
		// from the FINAL err (so a gate failure records "failure", aligned with
		// reconcile); an auth rejection overrides err with exitAuth (AC 04-04); any
		// other push failure is a non-fatal warning that preserves err (AC 04-02).
		// Registered inside `result != nil` so an interrupted/no-result run pushes
		// nothing. Gated only by the explicit flag + key, never telemetryGate.
		if syncPlan.enabled {
			defer func() {
				// Only push for a finalized review outcome (success or a plain exit-1
				// findings-gate / all-agents-failed error). An already-coded exit-2 infra
				// failure (a usageError from the in-process reconcile/verify/debate paths)
				// means the tooling broke: pushing would make a needless network call and
				// send a misleading CloudSyncRecord(outcome="failure"). This matches
				// reconcile.go, which returns before its push on the same I/O-failure path
				// (TD review.go:428).
				if !cloudSyncPushable(err) {
					return
				}
				outcome := "success"
				if err != nil {
					outcome = "failure"
				}
				// resolveSyncCloudOutcome bounds the auth override so a post-run 401 can
				// supersede a success or a plain findings-gate failure, but never masks
				// an already-coded exit-2 pipeline failure (reconcile/verify/debate I/O).
				err = resolveSyncCloudOutcome(err, runSyncCloud(ctx, cmd.ErrOrStderr(), syncPlan, result.Dir, outcome))
			}()
		}

		// Fire the anonymous usage ping on run completion as a DEFERRED side effect so
		// its status reflects the FINALIZED outcome — including the
		// --fail-on/--verify/--debate gate below: a run whose agents all succeed but
		// whose findings survive the gate exits 1 and must then report "failure",
		// mirroring reconcile.go's post-gate Send (TD-009). A pre-gate Send (computing
		// status from the fanout error alone) misreported that case as "success".
		// Registered AFTER the --sync-cloud defer above so LIFO runs THIS one FIRST,
		// reading the review's own findings outcome — never a cloud-sync auth override
		// the sync defer may layer onto err (matching reconcile.go, which sends from the
		// findings gateErr, not the auth-overridden return). The opt-out gate (Story 2)
		// is checked at fire time so a disabled run spawns no goroutine; a nil client
		// no-ops. It reads the opt-out from the cfg.Project this run already loaded,
		// not from a second parse of .atcr/config.yaml. It never blocks or changes
		// this command's outcome (Story 1).
		defer func() {
			if telemetryGateFromConfig(cmd.ErrOrStderr(), cfg.Project.Telemetry) {
				status := "success"
				if err != nil {
					status = "failure"
				}
				telemetry.FromContext(ctx).Send(ctx, reviewTelemetryEvent(prep, status))
			}
		}()

		// Fire the gated, content-free community prompt quality signal (Story 6)
		// adjacent to the passive ping above, DEFERRED so it fires at run completion.
		// Its own independent opt-in gate is resolved fresh inside — short-circuiting
		// before any payload construction when disabled — and it is fail-open: a
		// transport failure never changes this command's outcome. --dry-run (Story 3)
		// short-circuits at the top of runReview, so it is never reached on that path.
		// The gate's unrecognized-env-value warning goes to this command's stderr.
		// Under --config-dir the opt-in is read from that directory, never the
		// reviewed tree; unset keeps the repo-root discovery.
		qsConfigRoot := ""
		if cmd.Flags().Changed(configDirFlag) {
			qsConfigRoot = configRoot
		}
		defer maybeSendQualitySignalFrom(ctx, cmd.ErrOrStderr(), "", qsConfigRoot)

		// --require-coverage gate (Epic 35.16.13 T5), DEFERRED so it fires only after
		// every artifact, ledger and the one-shot stages have run, and registered
		// LAST so LIFO runs it FIRST: the telemetry and --sync-cloud defers above then
		// read the gated outcome. It never overrides an earlier failure, and without
		// the flag the exit code is exactly what it was.
		if requireCoverage {
			defer func() {
				if err == nil {
					err = coverageGate(cmd.ErrOrStderr(), cov, coveragePct)
				}
			}()
		}
	}
	if err != nil {
		return err // all-agents-failed → exit 1, artifacts preserved
	}

	// Persist this run's findings to the append-only history ledger (Epic 19.0)
	// so `atcr history` can answer per-package trend queries later. It runs on
	// every successful review — before the conditional in-process reconcile
	// below — reading the pool findings WritePool always writes (findings.toon,
	// else findings.txt), and always targets <root>/.atcr/history regardless of
	// --output-dir (the ledger is a repo-level accumulator, not part of the
	// redirected review tree).
	// Findings are appended to the current month's shard (Epic 19.4; relocated
	// under .atcr/ by Epic 35.14), which both bounds per-file growth and lets a
	// --since query skip whole months by filename. A history write failure is
	// non-fatal: it must never fail an otherwise-successful review, so it is
	// logged and swallowed.
	histRoot, rerr := repoRoot()
	if rerr != nil {
		histRoot = req.Root // fall back to the review root on resolution failure
	}
	recordHistory(ctx, histRoot, result.Dir, now)

	// Append this run's audit record to the append-only compliance ledger (Epic
	// 19.1): run timestamp, resolved base/head SHAs, PR number (0 = none), and a
	// findings-by-severity summary. Like the history ledger it always targets
	// <root>/.atcr regardless of --output-dir (a repo-level accumulator) and its
	// failure is non-fatal — a compliance write must never fail an otherwise
	// successful review, so it is logged and swallowed.
	auditPath := filepath.Join(req.Root, ".atcr", "audit.log.jsonl")
	writeAuditRecord(cmd.ErrOrStderr(), ctx, auditPath, result.Dir, now, req.PRNumber, req.Range.Base, req.Range.Head)

	// Surface a captured broken-stdout payload write only now that the ledgers are
	// recorded: exit 1 with the render fault (never usageError), keeping the
	// telemetry/sync-cloud outcome reads consistent with the exit code. The
	// one-shot gate below is skipped exactly as it was when this path returned at
	// the emit site.
	if axiWerr != nil {
		err = axiWerr
		return err
	}

	// The review is complete and its ledgers are written, so report it to a
	// registered ReviewComplete hook (Epic 41.0). When the in-process reconcile
	// runs below, the call waits for it so the report carries its finding counts;
	// otherwise it fires here. The gates after it (--fail-on, --require-coverage)
	// judge a completed review, so a gate failure does not withdraw the call.
	report := newReviewReport(result, req.PRNumber, req.Range.Base, req.Range.Head)
	reconcileInline := threshold != "" || verifyFlag || debateFlag || autoFix
	if !reconcileInline {
		hookobs.ReviewComplete(ctx, report)
	}

	// One-shot mode: reconcile in-process and gate on the threshold. Review
	// artifacts are already on disk, so a reconcile failure (exit 2) preserves
	// them for inspection (AC 03-02 Error Scenario 3).
	//
	// result.Summary.Partial is used directly (not ReadManifestPartial) because
	// the `if err != nil { return err }` guard above ensures this block is only
	// reached when ExecuteReview succeeded — a WritePool fault returns a non-nil
	// error and short-circuits before this line. The FailureMarker correction in
	// ReadManifestPartial is only needed by the out-of-process `atcr reconcile`
	// path that runs after the fact against the on-disk summary.json.
	if reconcileInline {
		trustPriors, opportunityScoped, unmeasured := scorecard.ResolveTrustPriorsForReview(result.Dir)
		rec, rerr := reconcile.RunReconcile(ctx, result.Dir, nil, reclib.Options{
			ReconciledAt:      time.Now(),
			Partial:           result.Summary.Partial,
			Root:              ".",        // repo root = CWD; validate finding file paths (Epic 5.0)
			IgnoreRoot:        configRoot, // ignore.yaml follows --config-dir, so a reviewed PR cannot suppress its own findings
			TrustPriors:       trustPriors,
			OpportunityScoped: opportunityScoped,
			Consensus:         consensusLevel,
		})
		if rerr != nil {
			return usageError(fmt.Errorf("review failed: %w", rerr))
		}
		// Mirrors the `atcr reconcile` line: the priors come from a 180d windowed
		// store read (epic 35.11), so a reviewer with no runs inside the window
		// drops out of the map and silently loses trust exemption/demotion. A drop
		// in this count between runs is the signal. Logged (not printed) so the
		// --axi stdout contract is untouched.
		log.FromContext(ctx).Info("trust priors resolved", "reviewers", rec.Summary.TrustPriorsResolved, "unmeasured_outcome", unmeasured)
		// Mirrors the `atcr reconcile` line: the Tier 4 routing count must be as
		// visible on this primary CI invocation as on the standalone command.
		// Carries the state alongside the count, exactly as `atcr reconcile` does:
		// a 0 is ambiguous between "ran and routed nothing" and "never ran".
		log.FromContext(ctx).Info("tier-4 content resolution", "state", rec.Summary.UnresolvedState, "unresolved_filtered", rec.Summary.UnresolvedFiltered)
		// Mirrors the `atcr reconcile` line: an ignore rule from the reviewed
		// checkout can shrink what this gate sees, so the count rides stderr.
		writeSuppressedNotice(cmd.ErrOrStderr(), len(rec.Suppressed))
		// Persist the inline reconcile's findings to the local TD store, mirroring
		// `atcr reconcile`'s persistLocalDebt through the same shared bridge (TD
		// cli/review.go:759): this one-shot --fail-on/--verify/--debate/--auto-fix
		// path is the primary CI invocation, and before the fix it persisted
		// nothing — a user whose whole workflow is this path accumulated an empty
		// backlog forever. No suppression flag exists on this command (the same
		// asymmetry as the MCP handler), and AutoCompact stays zero (production
		// thresholds). Best-effort: persistence never fails the review or changes
		// its exit code. Placed BEFORE the verify/debate chain below so the
		// recorded set is the reconciled one — exactly what a later standalone
		// `atcr reconcile` of this review dir would persist.
		if root, ok := localdebt.ResolveStoreRoot(localdebt.RootOpts{
			ReviewDir: result.Dir, AllowCWD: true, Diag: cmd.ErrOrStderr(),
		}); ok {
			localdebt.PersistForReconcile(result.Dir, rec, localdebt.PersistOpts{Root: root, Diag: cmd.ErrOrStderr()})
		}
		// Gated under --axi. The axi run-summary payload carries findings_total (the
		// raw per-agent fanout metric, mirroring writeReviewSummary's "Findings:"
		// line); the deduplicated reconciled count and the verify/debate verdict
		// counts are intentionally omitted from the summary — an agent that needs the
		// reconciled findings themselves reads them via `atcr report --axi`.
		if !axiMode {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "reconciled %d finding(s)\n", rec.Summary.TotalFindings)
		}
		// Fired before --verify/--debate/--auto-fix: those stages act on the
		// completed review, and a failure in one of them does not undo it.
		hookobs.ReviewComplete(ctx, withReconciledCounts(report, rec.Summary.TotalFindings, findingsBySeverity(rec)))

		// --verify chains the adversarial verify stage after the single reconcile
		// (AC 04-02). --debate then chains the cross-examination stage. Both mutate
		// the on-disk findings, so the one-shot gate runs LAST, on the post-chain
		// findings — a refuted or overturned finding never blocks the gate.
		if verifyFlag {
			vres, verr := verifyRun(ctx, ".", result.Dir, cfg.Registry, verify.Options{
				Fresh:             reviewReverifyRequested(cmd),
				Thorough:          boolFlag(cmd, "thorough"),
				MinSeverity:       verifyMinSev,
				SharedTimeoutSecs: cfg.Settings.TimeoutSecs,
				ExecBackend:       execBackend,
				ExecTestCmd:       execTestCmd,
				ExecTimeout:       execTimeout,
				// Scrub the same review secrets the log sink redacts from reproduced
				// exec evidence before it is persisted into findings.json (Epic 11.0).
				Redactor: log.NewRedactor(resolveRedactRoot(ctx, prep.Repo), secrets...),
			})
			if verr != nil {
				return verifyFailureError(verr)
			}
			if !axiMode { // gated under --axi: stdout stays payload-only
				_, _ = fmt.Fprintf(cmd.OutOrStdout(),
					"verified %d finding(s): %d confirmed, %d refuted, %d unverifiable\n",
					vres.FindingsProcessed, vres.VerdictCounts.Confirmed, vres.VerdictCounts.Refuted,
					vres.VerdictCounts.Unverifiable)
			}
			if herr := harnessUnavailableError(vres); herr != nil {
				return herr
			}
		}
		// A debate failure here intentionally leaves the verify findings already
		// written to disk: they are valid artifacts the operator can still inspect,
		// and re-running --debate resumes from them. There is no cross-stage rollback;
		// the failure is surfaced via debateFailureError. The debate stage's own
		// internal write durability is tracked separately as TD at
		// internal/debate/debate.go:146.
		if debateFlag {
			dres, derr := debateRun(ctx, ".", result.Dir, cfg.Registry, debate.Options{
				SingleModel: boolFlag(cmd, "single-model"),
			})
			if derr != nil {
				return debateFailureError(derr)
			}
			if !axiMode { // gated under --axi: stdout stays payload-only
				_, _ = fmt.Fprintf(cmd.OutOrStdout(),
					"debated %d item(s): %d upheld, %d overturned, %d split, %d unresolved (%d overflow, %d withheld)\n",
					dres.Selected, dres.Upheld, dres.Overturned, dres.Split, dres.Unresolved, dres.Overflow, dres.Withheld)
			}
		}

		// --auto-fix consumes the reconciled (and, when chained, verified/debated)
		// findings: apply each selected fix, validate locally, and open a PR only
		// if validation passes. It runs LAST so it operates on the post-chain
		// findings, and it is terminal — the fail-on exit gate below is bypassed
		// because the intent under --auto-fix is to remediate, not to fail CI.
		if autoFix {
			return orchestrateAutoFix(ctx, cmd.OutOrStdout(), afBackend, result.Dir, threshold, autoFixBaseBranch(afBase, localBranchName(res.DefaultBranch)))
		}

		// Gate on the post-chain findings.json when a stage rewrote it; otherwise
		// gate the reconcile result directly.
		if verifyFlag || debateFlag {
			if threshold != "" {
				findings, ferr := reconcile.ReadReconciledFindings(result.Dir)
				if ferr != nil {
					return usageError(ferr)
				}
				if n := reconcile.CountFailingJSON(findings, threshold, requireVerified); n > 0 {
					// Keep the verify-only message stable (operators/CI may match on it);
					// name cross-examination only when --debate actually ran.
					stage := "verification"
					if debateFlag {
						stage = "cross-examination"
					}
					return fmt.Errorf("%d finding(s) at or above %s survived %s", n, threshold, stage)
				}
			}
			return nil
		}
		return gateFindings(rec, threshold, false)
	}
	return nil
}

// debateRun is the seam through which the one-shot review invokes the debate
// stage (verifyRun is its verify counterpart), so a test can fail the stage
// without a live debate panel.
var debateRun = debate.Debate

// interruptedBeforeFanout handles a SIGINT/SIGTERM that arrived before the
// fan-out started (during range resolution, config load, or scaffolding). No
// review directory exists yet, so there are no partial results to preserve — the
// notice just confirms the interrupt and exits 1, consistent with the post-fan-out
// interrupt path (and never the misleading exit-2 "review failed" usage error).
func interruptedBeforeFanout(cmd *cobra.Command) error {
	_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "\n⚠️ Review interrupted before it started; no partial results to save.")
	return &codedError{code: exitFailure, err: errors.New("review interrupted")}
}

// interruptMessage renders the user-facing notice for a signal-interrupted
// review (epic 4.1 AC5/AC6). result may be nil when ExecuteReview was cancelled
// before producing one, so the review id and directory fall back to the
// PreparedReview, which is always available before the fan-out starts. It points
// at `atcr status <id>` to inspect and `atcr review --resume <id>` to finish the
// remaining agents (epic 4.1.1 makes --resume real, completing the partial run
// without re-spending tokens on the already-completed agents).
func interruptMessage(result *fanout.ReviewResult, prep *fanout.PreparedReview) string {
	done, total, dir := 0, 0, prep.Dir
	if result != nil {
		done, total, dir = result.Summary.Succeeded, result.Summary.Total, result.Dir
	}
	// The two commands come from the review:interrupted registry entry (Epic
	// 42.0). The id here is the interrupted review's own, not a guess, so it
	// fills the <id> placeholder; the resume carries the recorded range.
	steps := renderSuggestions(suggestReviewInterrupted, invocation{ResumeRange: recordedRangeFlags(prep.Dir)})
	for i, s := range steps {
		steps[i] = strings.ReplaceAll(s, idPlaceholder, prep.ID)
	}
	// A registry entry shorter than the two-step hint must not panic the
	// interrupt path: fall back to the plain commands.
	if len(steps) < 2 {
		steps = []string{"atcr status " + prep.ID, "atcr review --resume " + prep.ID}
	}
	return fmt.Sprintf(
		"\n⚠️ Review interrupted. %d/%d agents completed; partial results saved to %s.\n"+
			"   Run '%s' to inspect, or '%s' to finish the remaining agents.\n",
		done, total, dir, steps[0], steps[1])
}

// localBranchName strips the origin/ remote-tracking prefix from a resolved
// default branch (origin/main -> main): GitHub refuses a PR base spelled as a
// remote-tracking ref.
func localBranchName(ref string) string {
	return strings.TrimPrefix(ref, "origin/")
}

// runReviewWithHelp is the review command's RunE: runReview (fresh or
// --resume), then the next-step suggestions (Epic 42.0, axi.md Principle 9).
// They are appended after every other line, so the existing output is
// unchanged. A run that produced a review and then failed (every agent failed,
// a gate, a later stage) gets them too, after its run summary, so a failed
// review --axi still names its next step (status, resume); a run that failed
// before producing one has no review to suggest anything for.
func runReviewWithHelp(cmd *cobra.Command, args []string) error {
	if err := runReview(cmd, args); err != nil {
		if dir, _ := cmd.Context().Value(reviewDirKey{}).(string); dir != "" {
			_ = writeReviewHelp(cmd)
		}
		return err
	}
	// --dry-run ran no review, so there is nothing to report or verify.
	if dryRunFlagSet(cmd) {
		return nil
	}
	return writeReviewHelp(cmd)
}

// writeReviewHelp emits review's next steps. Under --axi they are a help[]
// block on stdout, after the run-summary payload; the legacy pipe payload gets
// none, so it stays byte-identical for the parsers it exists for. In human mode
// they are Next: lines on stderr, leaving stdout unchanged.
//
// A baseline re-run that found nothing to review created no review, so its one
// next step is the same scan with --no-file-cache, never a report or verify of
// an id that does not exist. A review that did not reconcile in-process (no
// reconciled/findings.json in its dir) gets `reconcile <id>` instead of report
// and verify, which would exit 2 without reconciled data. A failed review gets
// status and a resume carrying its recorded range (recordedRangeFlags).
func writeReviewHelp(cmd *cobra.Command) error {
	ctx := cmd.Context()
	var lines []string
	if nothing, _ := ctx.Value(nothingToReviewKey{}).(bool); nothing {
		lines = []string{noFileCacheRescanLine(cmd)}
	} else {
		dir, _ := ctx.Value(reviewDirKey{}).(string)
		inv := invocation{
			Flags:       invocationFlags(cmd),
			Reconciled:  reviewReconciled(dir),
			ResumeRange: recordedRangeFlags(dir),
		}
		if dir != "" {
			if st, err := fanout.ReadReviewStatus(dir, filepath.Base(dir)); err == nil {
				inv.Pending = st.AgentsPending > 0
				inv.Failed = st.Status == fanout.RunFailed
			}
		}
		lines = renderSuggestions(suggestReview, inv)
	}
	if !axiFromContext(ctx) {
		for _, l := range lines {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Next: "+l)
		}
		return nil
	}
	if legacyPipeFromContext(ctx) {
		return nil
	}
	if err := goaxi.WriteHelp(cmd.OutOrStdout(), lines); err != nil {
		return fmt.Errorf("axi output rendering failed: %w", err)
	}
	return nil
}

// reviewDirKey carries the finished review's directory on cmd's context.
type reviewDirKey struct{}

// nothingToReviewKey marks cmd's context when a baseline re-run found every
// in-scope file unchanged and so created no review.
type nothingToReviewKey struct{}

// noFileCacheRescanLine is the baseline scan the user ran (--all, or --scope
// and its deprecated --dir alias) re-run with --no-file-cache.
func noFileCacheRescanLine(cmd *cobra.Command) string {
	scopeFlag := ""
	for _, name := range []string{"scope", "dir"} {
		if cmd.Flags().Changed(name) {
			scopeFlag = name
			break
		}
	}
	if scopeFlag == "" {
		return "atcr review --all --no-file-cache"
	}
	v, _ := cmd.Flags().GetString(scopeFlag)
	return "atcr review --scope=" + carryValue(v) + " --no-file-cache"
}

// absFn resolves a path to absolute form. It is a package var so a test can
// substitute a failing resolver — filepath.Abs only fails when os.Getwd fails on
// a relative path, which cannot be forced in-process (mirrors the serveFn seam).
var absFn = filepath.Abs

// evalSymlinksFn resolves symlinks in a path. It is a package var so a test can
// stub it to exercise the fail-open branch.
var evalSymlinksFn = filepath.EvalSymlinks

// resolveRedactRoot returns root in absolute, symlink-resolved form for AC6 path
// relativization (relativizePaths no-ops on the CLI default "."). Symlink
// resolution matters on macOS, where the temp/repo root is reached through a
// symlink (e.g. /tmp -> /private/var/...) but paths are logged in their real
// form — without resolving, the real-form path lacks the un-resolved root prefix
// and leaks. When absolute resolution fails it returns root unchanged; when only
// symlink resolution fails it falls open to the absolute form.
func resolveRedactRoot(ctx context.Context, root string) string {
	abs, err := absFn(root)
	if err != nil {
		// Fail open (keep redacting with the relative root) but make the silent
		// loss of path relativization observable instead of swallowing the error.
		log.FromContext(ctx).Warn("path redaction may be incomplete: could not resolve absolute repo root",
			"root", root, "error", err)
		return root
	}
	resolved, err := evalSymlinksFn(abs)
	if err != nil {
		// The path may not be on disk yet; relativizing the absolute (un-resolved)
		// form still works, so fall open to abs rather than dropping relativization.
		return abs
	}
	return resolved
}

// correlateReviewID returns ctx carrying a logger tagged with the review id, so
// every downstream review stage (execute, reconcile, verify) emits log lines a
// reviewer can grep by review_id (AC9). It builds on the context logger (never a
// freshly constructed one), preserving any attributes already attached upstream.
func correlateReviewID(ctx context.Context, reviewID string) context.Context {
	logger := log.WithReviewID(log.FromContext(ctx), reviewID)
	return log.NewContext(ctx, logger)
}

// boolFlag reads a bool flag, panicking on lookup error (an undefined flag is a
// programming error that must fail loudly, not silently return false).
func boolFlag(cmd *cobra.Command, name string) bool {
	v, err := cmd.Flags().GetBool(name)
	if err != nil {
		panic(fmt.Sprintf("boolFlag: undefined flag %q: %v", name, err))
	}
	return v
}

// preflightAPIKeys fails fast (exit 2, per AC 03-02 Error Scenario 1) when no
// slot's chain — primary plus fallbacks — has its API key env var set: the
// fan-out cannot possibly produce a single success. Any one keyed agent
// anywhere lets the run proceed, because keys resolve per-invocation and
// partial success (≥1 agent) is a binding exit-0 contract. Runs after
// PrepareReview (slots carry the resolved chains), so a doomed run leaves its
// scaffolded review dir behind — consistent with the artifacts-preserved
// contract. runReview records the error as the manifest's start_error, so
// status reports the review failed and reconcile rejects it.
func preflightAPIKeys(slots []fanout.Slot) error {
	seen := map[string]bool{}
	var missing []string
	for _, s := range slots {
		for _, a := range append([]fanout.Agent{s.Primary}, s.Fallbacks...) {
			env := a.Invocation.APIKeyEnv
			if os.Getenv(env) != "" {
				return nil
			}
			if !seen[env] {
				seen[env] = true
				missing = append(missing, env)
			}
		}
	}
	if len(missing) == 0 {
		return nil // empty roster is rejected earlier by PrepareReview
	}
	return usageError(fmt.Errorf("API key env var not set: %s", strings.Join(missing, ", ")))
}

// cliOverrides reads the shared-settings flags actually set on cmd.
func cliOverrides(cmd *cobra.Command) registry.CLIOverrides {
	var o registry.CLIOverrides
	if cmd.Flags().Changed("payload") {
		v, _ := cmd.Flags().GetString("payload")
		o.PayloadMode = &v
	}
	if cmd.Flags().Changed("timeout") {
		v, _ := cmd.Flags().GetInt("timeout")
		o.TimeoutSecs = &v
	}
	if cmd.Flags().Changed("byte-budget") {
		v, _ := cmd.Flags().GetInt64("byte-budget")
		o.PayloadByteBudget = &v
	}
	if cmd.Flags().Changed("max-parallel") {
		v, _ := cmd.Flags().GetInt("max-parallel")
		o.MaxParallel = &v
	}
	if cmd.Flags().Changed("max-tokens") {
		v, _ := cmd.Flags().GetInt("max-tokens")
		o.MaxTokens = &v
	}
	if cmd.Flags().Changed("max-units") {
		v, _ := cmd.Flags().GetInt("max-units")
		o.MaxUnits = &v
	}
	return o
}
