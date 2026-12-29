// Package cli owns the atcr command tree and its process lifecycle: it builds
// the cobra command tree (NewRootCmd/NewRootCmdWithClient), wires signal
// handling, telemetry draining, and exit-code mapping, and exposes a single
// end-to-end entry point (Main) that cmd/atcr's thin shim calls.
//
// This package is deliberately TOP-LEVEL (github.com/samestrin/atcr/cli), NOT
// under internal/. The private atcr-enterprise repository is a SEPARATE Go
// module, and Go's internal-package rule forbids a different module from
// importing anything under github.com/samestrin/atcr/internal/... — so an
// internal/cli seam could never be imported by the enterprise wrapper (verified:
// `go build` reports "use of internal package ... not allowed"). Keeping the
// seam here lets that second module import it and construct the same tree,
// injecting enterprise hooks without vendoring or copy-pasting cmd/atcr. Do not
// move this back under internal/ (Sprint 34.0 Task 03).
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/telemetry"
	"github.com/spf13/cobra"
)

// gracefulShutdownTimeout bounds how long the process waits for cooperative
// shutdown after the first interrupt signal before forcing exit. Hardcoded per
// epic 4.1 (no flag — a --shutdown-timeout would collide with review's
// --timeout); a package var only so tests can shrink it.
var gracefulShutdownTimeout = 10 * time.Second

// forceExit terminates the process when the grace period elapses. A package var
// so tests can substitute a capture and assert the exit code without the test
// binary actually exiting.
var forceExit = os.Exit

// telemetryDrainTimeout bounds how long main waits for in-flight telemetry
// sends to flush before exiting. Hardcoded like gracefulShutdownTimeout (no
// flag — an internal safety bound, not operator surface); a package var only so
// tests can shrink it.
//
// PAIRED WITH internal/telemetry's defaultRequestTimeout, which must stay at or
// below this value. The two bound the same send from opposite ends: this one is
// how long the process will wait, that one is how long the request believes it
// may run. When the request budget was the larger of the two (3s against this
// 2s), every send slower than 2s was guaranteed to be abandoned here after the
// user had already paid the full wait — the extra budget could not produce a
// delivery. Change either constant and revisit the other;
// TestDrainTelemetry_NoSendOutlivesTheDrain and
// TestDefaultRequestTimeout_FitsWithinCallerDrainBound both fail if they diverge.
var telemetryDrainTimeout = 2 * time.Second

// drainTelemetry waits for the process telemetry client's in-flight sends to
// complete, bounded by timeout so a slow or hung endpoint can never unbound run
// completion. Client.Wait has no bounded variant and internal/telemetry stays
// untouched, so the bound is enforced caller-side: Wait runs on a goroutine and
// the timeout path abandons the remaining sends — the process is exiting
// anyway, so the detached goroutines die with it. Nil-safe, matching
// telemetry's fail-open contract. Callers must invoke it only after dispatch
// has quiesced (here: after ExecuteContext returns — every send originates
// inside a subcommand RunE), the only state in which Client.Wait is safe.
func drainTelemetry(client *telemetry.Client, timeout time.Duration) {
	if client == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		client.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// Main runs the atcr CLI end to end: it installs SIGINT/SIGTERM handling,
// constructs the process telemetry client and root command, executes the
// command tree, drains telemetry, and maps the result to a process exit code.
// It returns the code rather than calling os.Exit so it stays testable and so
// both cmd/atcr's shim and the private atcr-enterprise wrapper own the final
// os.Exit.
//
// A caller that needs to observe model invocations (the private atcr-enterprise
// wrapper's audit gateway) uses MainWithHooks instead — see hooks.go. Main and
// MainWithHooks share one lifecycle implementation (runMain) rather than a
// forked copy, which is what makes "no behaviour change when hooks are unset" a
// structural property rather than a promise: Main is MainWithHooks with a zero
// Hooks, so the local call log is the only observer on this path (Epic 35.0).
func Main(ctx context.Context, stdout, stderr io.Writer) int {
	return runMain(withHooks(ctx, Hooks{}, stderr), stdout, stderr)
}

// runMain is the single CLI lifecycle implementation shared by Main and
// MainWithHooks. Hooks, when registered, travel on ctx (see hooks.go) and are
// read at the point the fan-out completer is constructed, so this function is
// unaware of them.
func runMain(ctx context.Context, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Intercept SIGINT/SIGTERM and cancel the root context so the fanout engine
	// drains cooperatively (no new agents start; in-flight ones finish or time
	// out) and partial results are preserved. Buffer 1 so the signal is never
	// dropped if it arrives before the goroutine blocks on the channel.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	// Bound the handler's lifecycle to this call. Defers run LIFO, so Stop runs
	// first and the runtime can no longer send on sigCh by the time close does
	// (a send on a closed channel panics); the close then lets handleSignals'
	// goroutine return instead of leaking blocked on the receive.
	defer close(sigCh)
	defer signal.Stop(sigCh)

	// Publish the shutdown moment separately from cancellation. A hook observing
	// a cancelled context cannot tell a shutdown from an ordinary per-agent
	// --timeout, because the context it receives is the agent's; this channel
	// closes only when a signal actually arrived. Closed alongside cancel() so a
	// consumer bounding its own cleanup sees the shutdown at the same instant the
	// engine does. See ShutdownSignal in hooks.go.
	shutdownCh := make(chan struct{})
	ctx = withShutdownSignal(ctx, (<-chan struct{})(shutdownCh))
	handleSignals(sigCh, func() {
		close(shutdownCh)
		cancel()
	}, stderr)

	// The process client is built inside the root PersistentPreRunE, once the
	// --telemetry-endpoint flag has been parsed and validated, so this handle is
	// nil on paths that never reach it (--help, --version, a rejected flag);
	// drainTelemetry is nil-safe.
	var telemetryClient *telemetry.Client
	root := newRootCmd(func(usageOverride string) (*telemetry.Client, bool) {
		telemetryClient = newProcessTelemetryClient(usageOverride)
		return telemetryClient, true
	})
	out := &payloadWriter{w: stdout}
	root.SetOut(out)
	root.SetErr(stderr)
	cmd, err := root.ExecuteContextC(ctx)
	// Best-effort drain before exit: the passive ping and the quality signal
	// share this one process client (injected into every subcommand's context
	// by the root PersistentPreRunE), and their sends are fire-and-forget
	// goroutines that os.Exit would strand. Draining here — on the success and
	// error paths alike — lets delivery usually reach the endpoint, bounded so
	// a hung endpoint can never unbound run completion.
	drainTelemetry(telemetryClient, telemetryDrainTimeout)
	if err != nil {
		code := exitCode(err)
		if code != 0 {
			// AXI mode reports the error as one document on stdout, unless a
			// payload is already there (a --fail-on gate exit keeps its result
			// and gets the stderr line, not a second document). cobra read its
			// args from os.Args, so the mode re-resolution reads them too.
			if !out.wrote && errorModeIsAXI(cmd, os.Args[1:], stdout) {
				if werr := writeErrorDocument(stdout, err, code, errorHelp(cmd, err)); werr == nil {
					return code
				}
			}
			_, _ = fmt.Fprintln(stderr, "atcr:", terminalErrorLine(err))
		}
		return code
	}
	return 0
}

// terminalErrorLine renders a returned error for the terminal print above.
//
// It exists because that print is the ONE error path that never passes through
// the redactor setupLogger installs: the logger is request-scoped (built per
// invocation in cobra's PersistentPreRunE) and is long gone by the time
// ExecuteContext returns its error here. Every structured log line is scrubbed
// and this line was not, so a secret-shaped token echoed by a subprocess — the
// docker daemon's raw stderr is the measured case (TD, internal/verify/exec.go)
// — reached stderr and CI logs verbatim.
//
// The redactor is built with an EMPTY review root: this call site has no review
// to relativize paths against, and NewRedactor's bearer/sk- shape scrubbing
// applies regardless of configured secrets.
//
// KNOWN LIMIT, recorded rather than implied away: the request-scoped redactor is
// constructed WITH the registry's configured secrets, and this one cannot be —
// those values live on a config the command already tore down. So an exact
// configured key echoed back in a genuinely novel shape is scrubbed here only if
// it matches bearer/sk-. That is strictly more than the nothing this path did
// before, and the shape patterns are what the measured leak (a daemon echoing a
// token) actually produces.
//
// Bounding the message length is a
// separate concern handled at the point the cause is wrapped, not here — this
// function must not truncate, or a legitimate multi-line usage error would lose
// its tail.
func terminalErrorLine(err error) string {
	if err == nil {
		return ""
	}
	return log.NewRedactor("").Redact(err.Error())
}

// handleSignals starts a goroutine that, on the first SIGINT/SIGTERM, prints a
// graceful-shutdown notice to out, cancels the root context, and then force-exits
// with code 1 if cooperative shutdown overruns gracefulShutdownTimeout. SIGTERM
// and SIGINT are treated identically — both mean "shut down". Closing sigCh
// instead makes the goroutine return quietly; the returned channel closes when
// it has returned.
//
// Only the first signal is handled and a buffered second signal is intentionally
// never drained: forcing exit on a second Ctrl-C would race the in-flight
// partial-result write (driven cooperatively by cancel() deep inside the fanout
// engine), aborting exactly the partial results epic 4.1 exists to preserve.
// main() has no flush-done seam to gate such a force-quit on, so the grace timer
// is the bounded backstop against a genuine hang.
func handleSignals(sigCh <-chan os.Signal, cancel context.CancelFunc, out io.Writer) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A closed channel is runMain tearing the handler down on return, not a
		// signal: the receive yields nil with ok=false. Return without cancelling,
		// printing the notice or starting the grace timer, so a run that finished
		// normally can never be force-exited by a stray timer.
		if _, ok := <-sigCh; !ok {
			return
		}
		// Notices go to out (os.Stderr in production), not the structured logger, by
		// design: that logger is request-scoped (built per-invocation in cobra's
		// PersistentPreRunE) and is absent on the early --help/--version signal paths
		// where PersistentPreRunE never runs, so the signal handler must not depend on
		// it. These are plain interactive UX strings, not structured events.
		_, _ = fmt.Fprintln(out, "\nReceived interrupt, shutting down gracefully...")
		cancel()
		<-time.After(gracefulShutdownTimeout)
		_, _ = fmt.Fprintln(out, "Graceful shutdown timed out, forcing exit")
		forceExit(1)
	}()
	return done
}

// Exit-code semantics, centralized: 0 success, 1 failure (including
// --fail-on threshold violations), 2 usage or configuration errors, 3 a
// --sync-cloud authentication failure (missing/empty key or a remote 401/403),
// distinct from exitUsage so scripts/CI can detect an auth failure specifically.
// One code is deliberately NOT centralized here: `debt dashboard --check` and
// `debt report --check` report drift or a missing target as exit 4 (exitDrift),
// so a hook can regenerate-and-restage on 4 without conflating it with a real
// failure (1) or a usage error (2).
// Ordering caveat: the --sync-cloud destination is validated in PreRunE before
// the credential, so a run that omits --cloud-endpoint yields 2, not 3, even
// when ATCR_API_KEY is also absent.
//
// --axi (Agent eXperience Interface) mode reuses this exact 0/1/2/3 contract
// UNCHANGED — it governs stdout payload shape only, never the exit code (there is
// no --axi branch in exitCode). A new AXI-introduced flag-combination error
// (--axi + --auto-fix) classifies as 2 (usageError); an internal AXI render fault
// classifies as 1 (unwrapped generic failure). The epic's original proposal to
// repurpose 2 as a distinct "internal/syntax error" code was considered and
// REJECTED: 2 is already reserved for usage/config errors CI depends on, so AXI
// introduces no new code and repurposes none. An AXI-mode failure prints one
// `error: true` document on stdout carrying this same code (axi.md Principle 6,
// epic 165 T2; see writeErrorDocument), with nothing on stderr, so the exit code
// stays the branch signal and the document says why. Cross-validated by `atcr
// verify`'s independently-derived 0/1/2 table.
const (
	exitFailure = 1
	exitUsage   = 2
	exitAuth    = 3
)

// codedError carries an explicit process exit code through the error chain.
type codedError struct {
	code int
	err  error
}

func (e *codedError) Error() string { return e.err.Error() }
func (e *codedError) Unwrap() error { return e.err }
func (e *codedError) ExitCode() int { return e.code }

// usageError marks err as a usage/configuration error (exit 2).
func usageError(err error) error {
	return &codedError{code: exitUsage, err: err}
}

// authError marks err as a --sync-cloud authentication failure (exit 3), the
// dedicated code distinct from exitUsage/exitFailure so scripts can detect a
// missing/invalid ATCR_API_KEY specifically. Resolved through the same errors.As
// dispatch in exitCode as every other coded error.
func authError(err error) error {
	return &codedError{code: exitAuth, err: err}
}

// exitCode maps an error returned by a subcommand to a process exit code.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	return exitFailure
}

// usageArgs wraps a cobra positional-args validator so violations map to
// exit code 2 instead of the generic failure code.
func usageArgs(v cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := v(cmd, args); err != nil {
			return usageError(err)
		}
		return nil
	}
}

// NewRootCmd constructs the atcr command tree. All subcommands use RunE so
// errors bubble up to main() for centralized exit-code mapping.
//
// EMBEDDERS, READ THIS. This constructor emits NO TELEMETRY. It hands the tree a
// client with no destinations (newNoTelemetryClient), so embedding the command
// tree never transmits and never prints the first-run disclosure — there is
// nothing to disclose.
//
// That is deliberate. This path has no drainTelemetry counterpart (runMain owns
// the drain), so a live client here would have been both undisclosed AND largely
// undelivered — its sends stranded at process exit. Defaulting to silence is the
// only posture that is honest in both directions.
//
// To opt in, construct the client yourself:
//
//	cli.NewRootCmdWithClient(telemetry.NewWithQualitySignal(usageURL, qualityURL))
//
// and call Client.Wait before exiting, or use Main/MainWithHooks, which run the
// full lifecycle — live client, disclosure, and drain — exactly as the shipped
// `atcr` binary does. The compiled-in destinations remain overridable for that
// case (they are vars, not consts — assign them before constructing, or set them
// with `-ldflags -X`; see cli/telemetry.go).
func NewRootCmd() *cobra.Command {
	return NewRootCmdWithClient(newNoTelemetryClient())
}

// newNoTelemetryClient builds a client with NO destinations: every Send is a
// silent per-path no-op. It is what the zero-argument NewRootCmd hands the tree,
// so embedding the command tree never transmits unless the embedder asks for it.
//
// WHY THE DEFAULT IS OFF HERE BUT ON IN THE BINARY. runMain — the path every real
// `atcr` invocation takes — still uses newProcessTelemetryClient, so the shipped
// CLI keeps its documented default-on posture, its first-run disclosure, and its
// drain. What changed is the LIBRARY default: NewRootCmd is an exported seam a
// downstream module builds the same tree from, and on that path the telemetry was
// undisclosed (the disclosure and the drain both live on the runMain lifecycle)
// AND largely undelivered (nothing ever calls drainTelemetry there, so its sends
// were stranded at exit). Emitting to a live host with neither disclosure nor
// delivery is the worst of both worlds; an embedder that wants telemetry now says
// so via NewRootCmdWithClient with its own client.
//
// RECONCILIATION WITH EPIC 35.12's T2ab. That task required cli/main.go:121 AND
// :242 to both construct the process client, because "missing :242 leaves
// NewRootCmd() single-destination, and because the send path is fail-open that
// failure is silent" — i.e. the hazard it names is a client that routes the
// quality-signal ARRAY at the usage-ping handler for a silently-dropped 400. A
// no-destination client cannot produce that failure: it sends nothing at all, so
// there is no misroute to be silent about. The two-destination invariant T2ab
// actually protects now lives on newProcessTelemetryClient, the single shared
// constructor, and is covered on the shipping path by
// TestRunMain_RoutesPingAndQualitySignalToDistinctEndpoints.
//
// It also supersedes (rather than contradicts) the earlier documentation-only
// resolution of the same TD row: the doc warning stays true, and is now backed by
// behavior instead of relying on an embedder reading it.
func newNoTelemetryClient() *telemetry.Client {
	return telemetry.NewWithQualitySignal("", "")
}

// newProcessTelemetryClient builds the process telemetry client from the two
// compiled-in destinations. It is the SINGLE construction site for the shipped
// binary's client.
//
// usageOverride is the validated --telemetry-endpoint value, or "" when the flag
// was not given. It replaces the usage-ping destination ONLY: the quality signal
// always keeps defaultQualitySignalEndpoint, because the two surfaces are not
// interchangeable and one operator URL cannot serve both.
//
// The two used to construct the client independently, with the same expression
// written twice — and only NewRootCmd was covered by a test. runMain is the entry
// point every real atcr invocation takes via Main/MainWithHooks, so a revert there
// to a single-destination client (telemetry.NewSingleDestination(defaultTelemetryEndpoint)) would
// route the quality-signal ARRAY at the usage-ping handler, earning a 400 that the
// fail-open send path drops silently — invisible in production and invisible to
// the test that exists to catch exactly that. Collapsing the duplication means
// there is now one place to get it wrong, and it is covered.
func newProcessTelemetryClient(usageOverride string) *telemetry.Client {
	usage := defaultTelemetryEndpoint
	if usageOverride != "" {
		usage = usageOverride
	}
	return telemetry.NewWithQualitySignal(usage, defaultQualitySignalEndpoint)
}

// NewRootCmdWithClient is NewRootCmd with the single opt-in process telemetry
// client supplied by the caller, so main() keeps a handle on the same client
// the root PersistentPreRunE injects into every subcommand's context and can
// drain it before exit. The client is constructed once per process and injected
// via PersistentPreRunE (deliberately not a package-level singleton). The client
// carries SEPARATE compiled-in destinations for the usage ping and the quality
// signal (see defaultTelemetryEndpoint). Both constants are currently non-empty,
// so the transport no longer suppresses either surface; whether anything is
// transmitted is decided by the consent gates at the call sites plus the
// per-path endpoint check (an empty endpoint is a silent no-op in dispatch).
//
// The supplied client is authoritative: --telemetry-endpoint is still validated
// (a bad value is a usage error on every tree), but it does not replace the
// destinations of a client the embedder chose. Only runMain, which builds the
// client itself, honors the override. A given flag is logged here as ignored,
// never as overridden.
func NewRootCmdWithClient(telemetryClient *telemetry.Client) *cobra.Command {
	return newRootCmd(func(string) (*telemetry.Client, bool) { return telemetryClient, false })
}

// newRootCmd builds the command tree. resolveClient is called exactly once, from
// the root PersistentPreRunE, with the validated --telemetry-endpoint value (""
// when the flag is absent). It returns the client the tree injects into every
// subcommand's context, and whether that client honors a non-empty override, so
// the audit log never claims a redirect that did not happen.
func newRootCmd(resolveClient func(usageOverride string) (client *telemetry.Client, overrideApplied bool)) *cobra.Command {
	root := &cobra.Command{
		Use:   "atcr",
		Short: "Agent Team Code Review — a review panel, not a reviewer",
		// Setting Version makes cobra auto-register the --version flag, which
		// short-circuits before PersistentPreRunE (matching the comments on that
		// hook below). initVersionFlags below adds the -V alias and the bare
		// version template (epic 165 T3). A peer `version` subcommand is also
		// registered for the `atcr version` convention; both report the same
		// version string, the flags bare and the subcommand prefixed.
		Version: atcrVersion(),
		Long: "atcr fans a code change out to a panel of heterogeneous LLM reviewer personas,\n" +
			"then deterministically reconciles their findings into a single deduplicated,\n" +
			"confidence-scored deliverable.\n\n" +
			"Working directory:\n" +
			"  Run atcr from the repository root. Subcommands resolve project config\n" +
			"  (.atcr/config.yaml), the git range, and the history/audit ledgers (.atcr/)\n" +
			"  relative to the current working directory; running from a subdirectory can\n" +
			"  write ledger records that `atcr audit-report` and `atcr history` (which walk\n" +
			"  up to the repo root) will not find.\n\n" +
			"Logging:\n" +
			"  ATCR_LOG_LEVEL environment variable: debug, info, warn, error (default info).\n" +
			"                 Set ATCR_LOG_LEVEL=debug to diagnose a failing review.\n" +
			"                 (Bare LOG_LEVEL is honored as a deprecated fallback.)\n" +
			"  --log-format   log output format: text or json (default text).\n" +
			"                 Use json for machine-readable, newline-delimited logs in CI.\n\n" +
			"Config keys -> review flags (.atcr/config.yaml; flag > project config > registry):\n" +
			"  payload_mode -> --payload, timeout_secs -> --timeout,\n" +
			"  payload_byte_budget -> --byte-budget. fail_on -> --fail-on and\n" +
			"  max_parallel -> --max-parallel match. See docs/registry.md for the full reference.",
		SilenceUsage:  true,
		SilenceErrors: true,
		// An unknown subcommand is a usage error (exit 2), not the generic
		// failure code: in CI, exit 1 specifically means "findings at/above
		// threshold". Setting Args bypasses cobra's legacyArgs path (which
		// returns an uncoded error from Find), and the RunE renders the
		// home view for a bare `atcr` invocation with exit 0.
		Args: usageArgs(cobra.NoArgs),
		// PersistentPreRunE is inherited by every subcommand, so it is the single
		// point where the root logger is constructed (from LOG_LEVEL and
		// --log-format) and stored in the command context. No subcommand builds
		// its own logger after this; they retrieve it via log.FromContext.
		// Note: cobra's --help/-h and --version flags short-circuit before
		// PersistentPreRunE runs, so no logger is stored in context on those
		// paths. All consumers must use log.FromContext, which falls back to a
		// shared discard logger on a miss — never assert logger presence directly.
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if err := setupLogger(cmd); err != nil {
				return err
			}
			// Validate --telemetry-endpoint before the client exists, so a rejected
			// value stops the run before anything can transmit or be disclosed. The
			// flag is the operator's explicit opt-in; there is deliberately no env
			// var or config key that can choose the destination.
			usageOverride := ""
			if f := cmd.Flags().Lookup("telemetry-endpoint"); f != nil && f.Changed {
				usageOverride = strings.TrimSpace(f.Value.String())
				if err := ValidateTelemetryEndpoint(usageOverride); err != nil {
					return usageError(err)
				}
			}
			telemetryClient, overrideApplied := resolveClient(usageOverride)
			// Audit the flag: whenever it is given, log the destination the client
			// will actually use, so a redirected ping is never silent. Read from the
			// client, not the flag. Only a resolver that applied the override may
			// say "overridden"; an embedder's client is authoritative, so on that
			// tree the line says the flag was ignored instead. Both lines go through
			// auditLogger, not the leveled context logger: ATCR_LOG_LEVEL=warn or
			// =error (common in CI) would drop an Info line and make it silent.
			if usageOverride != "" {
				msg := telemetryOverrideIgnoredLogMsg
				if overrideApplied {
					msg = telemetryOverrideLogMsg
				}
				auditLogger(cmd).Info(msg,
					"endpoint", displayTelemetryEndpoint(telemetryClient.UsageEndpoint()))
			}
			// Disclose the default-on usage ping once per repository, before any
			// subcommand work and on this synchronous path — never from the async
			// send path. Silent and non-fatal by construction; see
			// maybeDiscloseTelemetry. Placed after the logger so its stderr writer
			// is the one the caller wired, and before the client injection so the
			// user is told before anything can transmit.
			maybeDiscloseTelemetry(cmd, telemetryClient)
			// Inject the single process telemetry client into the command context
			// alongside the logger, so runReview/runReconcile retrieve it via
			// telemetry.FromContext without a signature change.
			cmd.SetContext(telemetry.NewContext(cmd.Context(), telemetryClient))
			// Propagate the --axi output mode once, at this single flag-parse point,
			// so review.go/resume.go read it via axiFromContext rather than re-parsing
			// the flag at each stdout call site (AC 01-04). Only commands with an AXI
			// mode (hasAXIMode) get it; every other command is unaffected.
			// Resolve the legacy-pipe choice ONCE, at this single flag-parse point,
			// for every command that can consume it: AXI surfaces (flag or env), report
			// among them via axiDefaultAnnotation. Non-consuming commands skip the env read
			// so an invalid ATCR_LEGACY_PIPE value does not warn on unrelated surfaces.
			// Consumers read the resolved choice via legacyPipeFromContext — report
			// included — so the resolution rule lives in exactly one place.
			legacyFlag := false
			legacy := false
			if hasAXIMode(cmd) {
				if cmd.Flags().Lookup("legacy-pipe") != nil {
					legacyFlag, _ = cmd.Flags().GetBool("legacy-pipe")
				}
				legacy = legacyFlag || legacyPipeFromEnv(cmd.ErrOrStderr())
			}
			cmd.SetContext(newLegacyPipeContext(cmd.Context(), legacy))
			// A command with an AXI mode renders it by default on the agent path
			// (epic 165 T1): resolveAXIMode weighs --axi/--human, ATCR_FORMAT, the
			// agent markers and whether stdout is a terminal. Commands without an
			// AXI mode keep their text and never consult it.
			if hasAXIMode(cmd) {
				axi, err := resolveAXIMode(cmd, cmd.ErrOrStderr())
				if err != nil {
					return err
				}
				cmd.SetContext(newAXIContext(cmd.Context(), axi))
				// Fail-closed like --exec requires --verify: an explicit --legacy-pipe
				// without --axi is inert, so a legacy consumer who forgets --axi gets a
				// diagnostic instead of silence. The ATCR_LEGACY_PIPE env switch is NOT
				// rejected — it is a documented global switch that non-AXI output ignores.
				if legacyFlag && !axi {
					return usageError(errors.New("--legacy-pipe requires --axi"))
				}
				// The flag or ATCR_LEGACY_PIPE selects the deprecated pipe encoder;
				// the notice is written here, once per invocation, and only when
				// AXI output is actually requested. --dry-run (or its --preview alias,
				// via dryRunFlagSet) is skipped: it short-circuits to the quality-signal
				// preview in runReview before any pipe renderer is selected, so the
				// notice would describe output that never happens (TD: cli/review.go:295).
				// A command annotated noLegacyPipeAnnotation (debt filter) has no pipe
				// encoder, so the notice would describe output that never happens.
				// report has no --axi flag and writes its own notice once it knows the
				// format (runReport), so it is skipped here.
				if axi && legacy && cmd.Flags().Lookup("axi") != nil && !dryRunFlagSet(cmd) && cmd.Annotations[noLegacyPipeAnnotation] == "" {
					if legacyFlag {
						warnLegacyPipe(cmd.Context(), "--legacy-pipe")
					} else {
						warnLegacyPipe(cmd.Context(), "ATCR_LEGACY_PIPE")
					}
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runHome(cmd)
		},
	}

	// Version-flag surface (epic 165 T3): -v, -V and --version print the bare
	// version, exit 0, in both modes, short-circuiting before PersistentPreRunE.
	// See initVersionFlags in version.go.
	initVersionFlags(root)

	// --log-format is a persistent flag so every subcommand inherits it; LOG_LEVEL
	// is read from the environment (see logLevelFromEnv). Both feed setupLogger.
	root.PersistentFlags().String("log-format", "text", "log output format: text or json")
	// --telemetry-endpoint redirects the anonymous usage ping (never the quality
	// signal) to an operator's collector without a rebuild. Validated in the root
	// PersistentPreRunE by ValidateTelemetryEndpoint.
	// --human forces the human output on every command, overriding the agent-path
	// AXI default (non-TTY stdout, ATCR_FORMAT=axi, an agent marker); see
	// resolveAXIMode. Commands without an AXI mode accept it as a no-op.
	root.PersistentFlags().Bool("human", false, "force human-readable output even when stdout is not a terminal or an agent is detected (also ATCR_FORMAT=text)")
	root.PersistentFlags().String("telemetry-endpoint", "", "send the anonymous usage ping to this URL instead of the built-in one (https://, or http:// on a loopback host)")

	// --axi is a LOCAL flag on the root command (not persistent): it is reachable
	// only on the bare `atcr` invocation, so `atcr --axi` renders the home view as
	// a token-dense TOON payload (Content First, epic 31.1). Being local, it is not
	// inherited by subcommands and cannot collide with `atcr review`'s own --axi.
	// The root PersistentPreRunE's Lookup("axi") then propagates it into the command
	// context (newAXIContext), so runHome reads it via axiFromContext — the same
	// context-propagation plumbing review/resume already reuse (Epic 31.0).
	root.Flags().Bool("axi", false, "emit the home view as a token-dense, ANSI/Markdown-free TOON payload on stdout for agent consumption (Agent eXperience Interface)")
	root.Flags().Bool("legacy-pipe", false, "with --axi, emit the deprecated pipe-delimited payload instead of standard TOON (also ATCR_LEGACY_PIPE=1; report uses --format pipe instead)")

	// Flag-parse errors (unknown flags, bad values, violated flag groups)
	// are usage errors: exit 2.
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return usageError(err)
	})

	// The reporting entry points share one root-help heading (cobra help groups,
	// epic 35.22 T6; the shape decision is docs/decisions/2026-10-22-reporting-entry-point-shape.md).
	// Grouping renames nothing: every command keeps its path. `debt dashboard` is
	// nested, and cobra groups only direct children, so the heading names it.
	// AddGroup must run before any GroupID is assigned — cobra panics on a
	// GroupID that names an undefined group.
	root.AddGroup(&cobra.Group{ID: reportingGroupID, Title: "Reporting Commands (also: atcr debt dashboard):"})

	root.AddCommand(
		newReviewCmd(),
		newReconcileCmd(),
		newDedupeCmd(),
		newVerifyCmd(),
		newDiffSmellCmd(),
		newDebateCmd(),
		newReportCmd(),
		newQualityReportCmd(),
		newGithubCmd(),
		newRangeCmd(),
		newStatusCmd(),
		newTraceCmd(),
		newInitCmd(),
		newQuickstartCmd(),
		newServeCmd(),
		newWebhookCmd(),
		newDoctorCmd(),
		newTrustCmd(),
		newScorecardCmd(),
		newLeaderboardCmd(),
		newBenchmarkCmd(),
		newPersonasCmd(),
		newModelsCmd(),
		newDebtCmd(),
		newIgnoreCmd(),
		newHistoryCmd(),
		newAuditReportCmd(),
		newConfigCmd(),
		newSkillCmd(),
		newSetupCmd(),
		newVersionCmd(),
	)
	for _, c := range root.Commands() {
		if reportingCommands[c.Name()] {
			c.GroupID = reportingGroupID
		}
	}
	applyHelpExamples(root)
	return root
}

// reportingGroupID is the root help group the reporting entry points render under.
const reportingGroupID = "reporting"

// reportingCommands names the top-level reporting entry points placed in the
// reporting help group. The seventh, `debt dashboard`, is a `debt` subcommand
// and is named in the group's title instead.
var reportingCommands = map[string]bool{
	"report":         true,
	"history":        true,
	"leaderboard":    true,
	"scorecard":      true,
	"quality-report": true,
	"audit-report":   true,
}

// logLevelFromEnv returns the configured log level, defaulting to "info" when
// neither variable is set. ATCR_LOG_LEVEL is the canonical variable — every
// other atcr-owned env var is ATCR_*-namespaced, and a bare LOG_LEVEL in a CI
// environment may belong to unrelated tooling. Bare LOG_LEVEL is honored as a
// deprecated fallback (for one minor version); ATCR_LOG_LEVEL wins when both
// are set. The value is read from the environment (not a flag) so operators can
// raise verbosity per-invocation without changing the command line;
// log.LevelFromString validates the value in setupLogger.
func logLevelFromEnv() string {
	if v := strings.TrimSpace(os.Getenv("ATCR_LOG_LEVEL")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("LOG_LEVEL")); v != "" {
		return v
	}
	return "info"
}

// telemetryEnabledFromEnv reports whether the ATCR_TELEMETRY env var permits the
// anonymous usage ping. Read once per emitting run (via telemetryGate); the
// value is process-stable so every subcommand resolves it identically.
//
// IMPORTANT — inverse boolean direction: ATCR_TELEMETRY names the ENABLED state
// directly, the opposite of ATCR_DISABLE_AST_GROUPING (which names a DISABLE
// flag). A recognized falsy value (0, false, f, F, False, FALSE) disables the
// ping; unset, blank, or any unparseable value fails OPEN to enabled — matching
// the documented default-on posture. Parsing is strict via strconv.ParseBool and
// never errors: an invalid value is the "default enabled" case, not a usage
// error. This footgun is called out in `atcr config set`'s help and docs/telemetry.md.
func telemetryEnabledFromEnv(w io.Writer) bool {
	v := strings.TrimSpace(os.Getenv("ATCR_TELEMETRY"))
	if v == "" {
		return true
	}
	enabled, err := strconv.ParseBool(v)
	if err != nil {
		// Unparseable values fail open to the documented default (enabled), but
		// warn once so a misspelled opt-out (e.g. "flase") is visible rather than
		// silently ignored. This function is read once per run via telemetryGate,
		// so the warning is inherently one-time. The warning goes to the injected
		// writer — cmd.ErrOrStderr() at the production call sites, matching
		// axiMaxLinesFromEnv — so it routes through the same redirectable seam as
		// the logger instead of escaping a caller-supplied stderr.
		_, _ = fmt.Fprintf(w, "warning: unrecognized ATCR_TELEMETRY value %q; treating as enabled\n", v)
		return true
	}
	return enabled
}

// axiMaxLinesFromEnv resolves the --axi line cap from ATCR_AXI_MAX_LINES,
// mirroring logLevelFromEnv/telemetryEnabledFromEnv's read-once, fail-open shape
// (AC 03-03). It must be called once per run and the resolved value threaded into
// every AXI emission point, so the warning below is inherently one-time.
//
//   - unset            -> report.AXIMaxLinesDefault, no warning (Scenario 1)
//   - valid positive N -> N, no warning (Scenario 2; a huge value is the
//     operator's explicit choice to disable practical truncation)
//   - set-but-blank / non-numeric / zero / negative -> default + exactly one
//     warning on w (Edge Cases 1-3)
//
// The resolved value is a header-inclusive physical-line cap: the array header
// consumes line 1, so a cap of N emits at most N-1 finding rows (see
// report.PaginateAXI). The knob maps to physical lines, not findings shown.
//
// A malformed value is NEVER a fatal error or usageError — this is the reconciled
// Story-2 decision (AC 02-02 Edge Case 1): the cap fails open, the run continues,
// exit code unaffected. LookupEnv distinguishes unset (silent) from set-but-blank
// (warned), the one behavioral split from telemetryEnabledFromEnv.
//
// The warning goes to the injected writer — cmd.ErrOrStderr() at the production
// call site — so it routes through the same redirectable seam as the logger and
// stays assertable in tests; the message prints the trimmed token so an
// all-whitespace value doesn't log invisible characters.
func axiMaxLinesFromEnv(w io.Writer) int {
	raw, ok := os.LookupEnv("ATCR_AXI_MAX_LINES")
	if !ok {
		return report.AXIMaxLinesDefault
	}
	trimmed := strings.TrimSpace(raw)
	if n, err := strconv.Atoi(trimmed); err == nil && n > 0 {
		return n
	}
	// Blank, non-numeric, zero, or negative: fail open to the default and warn
	// once so a misconfigured value is visible rather than silently ignored.
	_, _ = fmt.Fprintf(w, "warning: unrecognized ATCR_AXI_MAX_LINES value %q; using default %d\n", trimmed, report.AXIMaxLinesDefault)
	return report.AXIMaxLinesDefault
}

// setupLogger constructs the single root logger from LOG_LEVEL and --log-format
// and stores it in the command context, where every subcommand retrieves it via
// log.FromContext. The sink is cmd.ErrOrStderr() — os.Stderr in production, so
// MCP serve mode keeps stdout protocol-only, while tests can capture output by
// redirecting the command's error writer. An invalid level or format is a usage
// error (exit 2) returned before any subcommand handler runs.
func setupLogger(cmd *cobra.Command) error {
	format, _ := cmd.Flags().GetString("log-format")
	logger, err := log.New(logLevelFromEnv(), format, cmd.ErrOrStderr())
	if err != nil {
		return usageError(err)
	}
	// Scrub secret-shaped tokens (bearer/sk-) at the single root-logger
	// construction point so EVERY command's log lines — CLI, serve, MCP — are
	// covered by AC5 without each call site opting in. NewRedactor("") applies
	// only the token regexes (empty root = no path work); per-review AC6 path
	// relativization stays layered in review.go/handlers.go where the review root
	// is known. Wrapping here (not in serve) preserves AC3 — serve still forwards
	// the context logger unchanged.
	logger = log.WithRedactor(logger, log.NewRedactor(""))
	cmd.SetContext(log.NewContext(cmd.Context(), logger))
	return nil
}

// auditLogger returns a logger for lines no log level may suppress, such as the
// telemetry-redirect audit line. It writes to the same sink in the same
// --log-format as the root logger, with the same secret redaction, but is fixed
// at info so ATCR_LOG_LEVEL=warn or =error cannot drop it. Call it only after
// setupLogger, which has already validated the format.
func auditLogger(cmd *cobra.Command) *slog.Logger {
	format, _ := cmd.Flags().GetString("log-format")
	logger, err := log.New("info", format, cmd.ErrOrStderr())
	if err != nil {
		return log.FromContext(cmd.Context())
	}
	return log.WithRedactor(logger, log.NewRedactor(""))
}
