package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/sandbox"
	"github.com/samestrin/atcr/internal/verify"
	"github.com/spf13/cobra"

	goaxi "github.com/samestrin/go-axi"
	toon "github.com/toon-format/toon-go"
)

// newVerifyCmd builds `atcr verify`: run skeptics over a review's reconciled,
// deduplicated findings and re-emit the artifacts with verdicts and confidence
// v2. It is the standalone counterpart to `atcr review --verify` and shares the
// same internal/verify.Verify orchestration as the atcr_verify MCP tool.
func newVerifyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "verify [id-or-path]",
		Short: "Run adversarial skeptics over reconciled findings",
		Long: "Run adversarial verification over a review's reconciled findings: a skeptic " +
			"(a different model than any reviewer credited on the finding) tries to refute " +
			"each finding using the read-only tool loop, then verdicts are written back as " +
			"confidence-v2 tiers. Runs after `atcr reconcile`; reads reconciled/findings.json.",
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: runVerify,
	}
	cmd.Flags().String("repo-root", ".", "repo root skeptics inspect and validate finding file paths against (default: current directory)")
	cmd.Flags().String("repo", ".", "deprecated alias for --repo-root")
	_ = cmd.Flags().MarkDeprecated("repo", "use --repo-root instead")
	cmd.Flags().Bool("reverify", false, "re-verify findings that already carry a verdict")
	cmd.Flags().Bool("fresh", false, "deprecated alias for --reverify")
	// Hidden rather than MarkDeprecated — see addDebtStoreFlag for why. runVerify
	// writes the one deprecation warning to stderr itself.
	_ = cmd.Flags().MarkHidden("fresh")
	cmd.Flags().Bool("thorough", false, "use 3 skeptics per finding with majority rule (default 1)")
	cmd.Flags().String("min-severity", "", "skip findings below this severity floor: CRITICAL, HIGH, MEDIUM, LOW (default MEDIUM)")
	cmd.Flags().Bool("exec", false, "opt-in: let skeptics reproduce findings by running tests/scripts in a sandbox; refuses without a configured [sandbox] block in .atcr/config.yaml that passes a preflight check")
	addLogCallsFlag(cmd)
	// The root PersistentPreRunE propagates this into the command context; there
	// is no legacy pipe encoder for this command.
	cmd.Flags().Bool("axi", false, "emit the run values and next steps as a token-dense TOON payload on stdout for agent consumption")
	// Registered because every --axi command must carry it (TestAxiImpliesLegacyPipeFlag),
	// but rejected: the pipe encoder is frozen and deprecated.
	cmd.Flags().Bool("legacy-pipe", false, "not supported by this command; rejected")
	_ = cmd.Flags().MarkHidden("legacy-pipe")
	cmd.Annotations = map[string]string{noLegacyPipeAnnotation: "true"}
	// `diff` is a SUBCOMMAND of a command that is also a leaf (verify takes an
	// optional [id-or-path]). Cobra resolves a matching child before positional
	// args, so a review id or path literally named "diff" is shadowed here and
	// must be passed as `atcr verify -- diff` (stripFlags terminates the child
	// search at "--"). Accepted deliberately: no real review id is "diff", and
	// grouping the diff scanner under `verify` keeps every adversarial surface
	// under one noun.
	cmd.AddCommand(newVerifyDiffCmd())
	return cmd
}

// resolveExec implements the `--exec` opt-in gate (Epic 11.0) for both `verify`
// and `review --verify`. When --exec is absent it is a no-op (nil backend). When
// present it REQUIRES a configured sandbox backend that passes a preflight check;
// any failure is a usage error (exit 2) so the command refuses without executing.
func resolveExec(cmd *cobra.Command, proj *registry.ProjectConfig) (sandbox.Backend, []string, time.Duration, error) {
	execFlag, _ := cmd.Flags().GetBool("exec")
	if !execFlag {
		return nil, nil, 0, nil
	}
	if proj == nil || proj.Sandbox == nil {
		return nil, nil, 0, usageError(errors.New("--exec requires a project config with a sandbox block"))
	}
	// cmd.Context() is nil on a bare command that was never executed (cobra does
	// not default it); production always arrives via ExecuteContext. The sibling
	// call site guards this already (autofix.go), and an unguarded nil reaches
	// exec.CommandContext(nil, …) inside the docker preflight and panics rather
	// than refusing — so the two sites guard it identically.
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	// The same TD-019 pre-check --auto-fix runs as its gate check (5), applied
	// here so the two resolvers do not drift: under the os-level fallback a repo
	// at $HOME, at /tmp, or at a path carrying a sandbox-exec profile
	// metacharacter is rejected by the generators, and without this it surfaces
	// only when a skeptic's first run_tests call faults — which the reviewing
	// model can misread as a failing test and turn into a false finding.
	//
	// writable is false: --exec's call sites leave RunSpec.Writable false, and
	// the read-only and writable shapes accept different paths, so checking the
	// other one here would validate a run that never happens.
	//
	// normalizeRepoFlag is the same resolution runVerify uses — but only on a
	// command that registers --repo-root. `atcr review` registers --repo as the
	// GitHub owner/name target and no --repo-root at all, and normalizeRepoFlag
	// treats --repo as the deprecated PATH alias, so calling it on that call
	// site either hard-refuses `--repo owner/name` as a nonexistent path or
	// silently stats an unrelated directory. On a repo-root-less command the
	// root is "." — the working tree, which is the root the review run itself
	// uses.
	root := "."
	if cmd.Flags().Lookup("repo-root") != nil {
		var rootErr error
		root, rootErr = normalizeRepoFlag(cmd)
		if rootErr != nil {
			return nil, nil, 0, rootErr
		}
	}
	absRoot, absErr := filepath.Abs(root)
	if absErr != nil {
		return nil, nil, 0, usageError(absErr)
	}
	backend, testCmd, timeout, err := resolveExecBackendFn(ctx, true, proj.Sandbox)
	if err != nil {
		// Deliberately unchanged: every resolver error — the pre-existing
		// single-backend refusal and the combined neither-usable one alike — is a
		// usage error here. The resolver already decided WHICH refusal this is and
		// said so in the message; re-deciding it at this layer would duplicate that
		// judgement in a second place, and branching on the sentinel to print
		// something different is exactly the divergence AC 03-04 forbids. The
		// sentinel travels intact because codedError implements Unwrap.
		return nil, nil, 0, usageError(err)
	}
	if err := checkOSLevelSnapshotFn(backend, proj.Sandbox, absRoot, false); err != nil {
		return nil, nil, 0, usageError(err)
	}
	// absRoot is NOT necessarily the directory the run is handed. buildDispatcher
	// takes the run's root from tools.NewSnapshotManager(repoRoot).SnapshotFor(head),
	// and that returns the live worktree ONLY on the clean-tree fast path
	// (internal/tools/snapshot.go). Any dirty worktree gets a detached copy under
	// os.MkdirTemp("", "atcr-snapshot-"), whose path is unrelated to absRoot — so
	// gating absRoot alone could false-refuse (a repo under $HOME rejected even
	// though the sandboxed dir is an OS temp path) and false-pass (a TMPDIR the
	// generators would reject, never inspected).
	//
	// Both roots are gated, which is what makes the check right on BOTH paths
	// without needing to know which one this invocation will take.
	//
	// os.TempDir() itself, not a predicted leaf: checkSnapshotUsableFor calls
	// filepath.EvalSymlinks, which errors on a path that does not exist yet, so a
	// synthesized "atcr-snapshot-XXXX" name would fail for the wrong reason. This
	// is sound because the containment checks involved are pure path-prefix logic
	// with no dependence on directory contents, and os.MkdirTemp always nests
	// under os.TempDir() with a random suffix carrying no profile metacharacters —
	// so a safe os.TempDir() implies every snapshot leaf beneath it is safe too.
	//
	// Deliberately NOT moved into buildDispatcher, which is where SnapshotDir is
	// finally known: a failure there is returned into the pipeline and degrades
	// affected findings to unverifiable, whereas a refusal here is a fail-fast
	// usage error before the review starts — which is the entire reason this
	// pre-check exists rather than letting the first run_tests call fault.
	if err := checkOSLevelSnapshotFn(backend, proj.Sandbox, os.TempDir(), false); err != nil {
		return nil, nil, 0, usageError(err)
	}
	// The sandbox sanitizes the workload's PATH, so a test_command the operator
	// runs fine on the host can be unreachable inside the run. Unchecked, that is
	// a `command not found` arriving mid-review, which a skeptic can misread as a
	// genuine validation failure rather than a missing tool. Same fail-fast
	// position and same usage-error class as the snapshot gates above.
	if err := checkOSLevelToolchainFn(backend, testCmd); err != nil {
		return nil, nil, 0, usageError(err)
	}
	// Every gate has now accepted the run, so the isolation-model-changed notice
	// is finally true. The resolver DEFERS it (verify.pendingFallbackWarning)
	// precisely because the refusals above can still fire: warning first meant an
	// operator read "fallback engaged ... runs_as invoking user" about a run that
	// never executed anything. A no-op for docker and for any backend carrying no
	// pending notice, so it is called unconditionally.
	emitPendingFallbackWarningFn(ctx, backend)
	return backend, testCmd, timeout, nil
}

// resolveExecBackendFn is the seam through which resolveExec reaches the
// resolver, mirroring autofix.go's `var resolveAutoFixSandboxFn`. It exists so a
// test can produce the neither-backend-usable outcome, which cannot be staged
// with real binaries: on a host that HAS a working sandbox-exec or bwrap the
// fallback succeeds, so the very case that must be surfaced correctly is the one
// a real-binary test can never reach.
var resolveExecBackendFn = verify.ResolveExecBackend

// newRedactor is the seam through which runVerify constructs the exec-evidence
// redactor. A package var (not a direct log.NewRedactor call) so a test can
// capture the absolute base actually threaded in — proving
// --repo -> filepath.Abs -> NewRedactor hermetically, without a live skeptic
// model. Catches an absRoot/repoRoot swap or dropped redactor wiring (Epic 22.1).
var newRedactor = log.NewRedactor

// verifyRun is the seam through which runVerify invokes the verify orchestration.
// A package var (not a direct verify.Verify call) so a test can capture the
// repoRoot threaded into buildDispatcher's snapshot root — the root skeptics
// inspect against — hermetically, without a live model. Catches a refactor that
// silently drops or swaps the --repo -> snapshot-root wiring (Epic 22.1).
var verifyRun = verify.Verify

func runVerify(cmd *cobra.Command, args []string) error {
	if legacy, _ := cmd.Flags().GetBool("legacy-pipe"); legacy {
		return usageError(errors.New("--legacy-pipe is not supported by verify; --axi emits standard TOON"))
	}

	// Validate --min-severity against the closed enum BEFORE any I/O so a bad
	// value fails fast as a usage error (exit 2), per AC 04-01 Error Scenario 2.
	minSev, err := verifyMinSeverity(cmd)
	if err != nil {
		return err
	}
	// So is --log-calls; its value is used once the config is loaded.
	if _, err := logCallsMode(cmd, ""); err != nil {
		return err
	}

	arg := ""
	if len(args) == 1 {
		arg = args[0]
	}
	reviewDir, err := resolveReviewDir(arg)
	if err != nil {
		return verifyFailureError(err) // missing/incomplete review → exit 2
	}

	cfg, err := fanout.LoadReviewConfig(".", registry.CLIOverrides{})
	if err != nil {
		return usageError(err) // missing/invalid registry → exit 2 (AC 04-01 Error Scenario 3)
	}
	logMode, err := logCallsMode(cmd, cfg.Project.LogCalls)
	if err != nil {
		return err
	}
	cmd.SetContext(calllog.WithMode(cmd.Context(), logMode))

	// The reviewed-repo root skeptics inspect and the redactor relativizes
	// absolute paths against (Epic 22.1). Defaults to "." (the CWD == repo-root
	// operating assumption), preserving pre-22.1 behavior; --repo <other-repo>
	// threads a repo other than the CWD. Shared with `atcr reconcile` via
	// normalizeRepoFlag so empty/unset normalization and the nonexistent-root
	// guard stay identical across both commands (rather than passing a bad root
	// into the snapshot, where every finding silently degrades to unverifiable).
	//
	// Resolved BEFORE resolveExec, deliberately. resolveExec's last act is the
	// os-level fallback-engaged notice, and that notice carries the docker
	// preflight cause — the daemon's raw stderr and the joined `docker run` argv,
	// with absolute host paths. Installing the redactor after that call would
	// leave the one line most worth scrubbing unscrubbed. resolveExec already
	// calls normalizeRepoFlag itself, so this is a reordering, not new work.
	repoRoot, err := normalizeRepoFlag(cmd)
	if err != nil {
		return err
	}
	// With --repo validated upstream (normalizeRepoFlag), a filepath.Abs failure
	// means os.Getwd failed (deleted/unreadable CWD) — a genuine environment fault
	// worth reporting, not swallowing. An empty absRoot would silently disable the
	// redactor's path relativization, leaking absolute reviewed-repo paths into the
	// persisted findings.json (Epic 22.1 security hardening).
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return usageError(err)
	}

	// ONE redactor, two sinks. It scrubs the persisted exec evidence
	// (verify.Options.Redactor, below) AND every log line this command emits.
	//
	// The log half was missing entirely: newRedactor was wired only into Options,
	// and nothing installed a redactor on the CONTEXT, so `atcr verify` ran under
	// setupLogger's base log.NewRedactor("") — no review root, therefore no path
	// relativization — for its whole lifetime. `atcr review` had this via
	// correlateAndRedact; the standalone path did not. Absolute reviewed-repo
	// paths reached stderr and CI logs as a result.
	//
	// Built once and shared rather than constructed twice: two redactors could
	// drift to different roots or secret sets, leaving log lines and findings.json
	// scrubbed to different standards with nothing to catch it.
	redactor := newRedactor(absRoot, fanout.RegistrySecretValues(cfg.Registry)...)
	cmd.SetContext(log.NewContext(cmd.Context(), log.WithRedactor(log.FromContext(cmd.Context()), redactor)))

	execBackend, execTestCmd, execTimeout, err := resolveExec(cmd, cfg.Project)
	if err != nil {
		return err // refuse-without-backend / preflight failure (exit 2)
	}

	reverify, _ := cmd.Flags().GetBool("reverify")
	fresh, _ := cmd.Flags().GetBool("fresh")
	if cmd.Flags().Changed("fresh") {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "warning: --fresh is deprecated; use --reverify")
	}
	fresh = fresh || reverify
	thorough, _ := cmd.Flags().GetBool("thorough")
	res, err := verifyRun(cmd.Context(), repoRoot, reviewDir, cfg.Registry, verify.Options{
		Fresh:             fresh,
		Thorough:          thorough,
		MinSeverity:       minSev,
		SharedTimeoutSecs: cfg.Settings.TimeoutSecs,
		ExecBackend:       execBackend,
		ExecTestCmd:       execTestCmd,
		ExecTimeout:       execTimeout,
		// Scrub configured registry secrets from reproduced exec evidence before it
		// is persisted into findings.json (Epic 11.0). This path holds only the
		// registry, so secrets resolve via RegistrySecretValues, not a PreparedReview.
		// The SAME instance now also backs the context logger — see above.
		Redactor: redactor,
	})
	if err != nil {
		if errors.Is(err, verify.ErrNoReconciledFindings) {
			// Plain error (exit 1) with the cross-entry-point guidance (AC 04-04
			// Error Scenario 1): no stack trace, names the path, suggests reconcile.
			return fmt.Errorf("no reconciled findings found in %s — run 'atcr reconcile' first", reviewDir)
		}
		return usageError(err)
	}

	// Under --axi the same values close the run as one TOON object plus the
	// suggestVerify help[] block (writeAXIHelp below), so stdout carries no
	// prose line. Otherwise the prose line and the stderr Next: lines print
	// exactly as before --axi existed, in every log format (writeNextLines, not
	// the NDJSON-logging writeNextStepsCmd).
	reconciledDir := filepath.Join(reviewDir, "reconciled")
	axiPayload := toon.NewObject(
		toon.Field{Key: "findings", Value: res.FindingsProcessed},
		toon.Field{Key: "confirmed", Value: res.VerdictCounts.Confirmed},
		toon.Field{Key: "refuted", Value: res.VerdictCounts.Refuted},
		toon.Field{Key: "unverifiable", Value: res.VerdictCounts.Unverifiable},
		toon.Field{Key: "reconciled_dir", Value: goaxi.SanitizeString(reconciledDir)},
	)
	if !axiFromContext(cmd.Context()) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"verified %d finding(s): %d confirmed, %d refuted, %d unverifiable -> %s\n",
			res.FindingsProcessed, res.VerdictCounts.Confirmed, res.VerdictCounts.Refuted,
			res.VerdictCounts.Unverifiable, reconciledDir)
	}
	// The harness-unavailable refusal stays a plain error (exit 1) on both
	// paths: the check the operator asked for did not happen, so neither the
	// TOON payload nor a help[] block is written (EST-5102, Epic 104.1 T2).
	if herr := harnessUnavailableError(res); herr != nil {
		return herr
	}
	inv := invocation{Flags: invocationFlags(cmd)}
	if !axiFromContext(cmd.Context()) {
		writeNextLines(cmd, suggestVerify, inv)
		return nil
	}
	return writeAXIHelp(cmd.OutOrStdout(), axiPayload, renderSuggestions(suggestVerify, inv))
}

// verifyMinSeverity reads and validates the --min-severity flag, returning the
// canonical threshold or "" when unset (the pipeline then applies the registry
// verify.min_severity, defaulting to MEDIUM). An invalid value is a usage error
// (exit 2). Whitespace-only is treated as unset, matching the --fail-on readers.
func verifyMinSeverity(cmd *cobra.Command) (string, error) {
	v, _ := cmd.Flags().GetString("min-severity")
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	t, err := reconcile.ParseSeverity(v)
	if err != nil {
		return "", usageError(err)
	}
	return t, nil
}

// verifyFailureError wraps a non-ErrNoReconciledFindings error from verify.Verify
// with a consistent "verify failed:" prefix so that `atcr verify` and
// `atcr review --verify` produce identical stderr shapes for scripts keying on text.
// Both still map to exit 2 via usageError.
func verifyFailureError(err error) error {
	return usageError(fmt.Errorf("verify failed: %w", err))
}

// harnessUnavailableError fails a verify run whose skeptics could not read the
// code: when the tool harness could not be built, every finding sent to a
// skeptic came back unverifiable, and a normal summary would read as a run that
// checked them (EST-5102). A plain error (exit 1): the findings and verdicts
// are written, but the check the operator asked for did not happen.
func harnessUnavailableError(res verify.Result) error {
	if res.HarnessUnavailable == 0 {
		return nil
	}
	return fmt.Errorf("verification did not run: %d finding(s) came back unverifiable because the skeptics' tool harness could not be built: %s",
		res.HarnessUnavailable, res.HarnessReason)
}
