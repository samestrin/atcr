package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/telemetry"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// execute runs the root command with args and returns combined output.
func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRootCmd()
	buf := &bytes.Buffer{}
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

func TestRootCmd_Use(t *testing.T) {
	root := NewRootCmd()
	assert.Equal(t, "atcr", root.Use)
}

func TestRootCmd_HelpListsAllSubcommands(t *testing.T) {
	out, err := execute(t, "--help")
	require.NoError(t, err)

	for _, sub := range []string{"review", "reconcile", "verify", "debate", "report", "github", "range", "status", "trace", "init", "serve", "doctor", "trust", "scorecard", "leaderboard", "personas"} {
		assert.Contains(t, out, sub, "help output must list subcommand %q", sub)
	}
}

func TestRootCmd_HasExactlyThirtyOneSubcommands(t *testing.T) {
	// The twenty-two prior commands plus `config`, the project-config mutation
	// namespace (Sprint 28.0), plus `quality-report`, the maintainer-facing
	// community prompt quality signal (Sprint 30.0), plus `skill`, which installs
	// the embedded Agent Skill (Epic 35.5), plus `diff-smell`, the top-level
	// promotion of the scanner formerly at `atcr verify diff`, plus `ignore`, the
	// local false-positive feedback loop (Epic 40.0), plus `webhook`, the
	// Slack-triggered review daemon (Epic 49.0), plus `dedupe`, the reviewer
	// stream merge that replaces llm-support td-dedupe (Epic 110), plus `setup`,
	// the agent-harness session integration (Epic 165.1), plus `trace`, the
	// summary of a review's call log (Epic 186.2).
	root := NewRootCmd()
	names := map[string]bool{}
	for _, c := range root.Commands() {
		if c.Hidden || c.Name() == "help" || c.Name() == "completion" {
			continue
		}
		assert.False(t, names[c.Name()], "subcommand %q is registered more than once", c.Name())
		names[c.Name()] = true
	}
	assert.Len(t, names, 31)
	for _, sub := range []string{"review", "reconcile", "dedupe", "verify", "diff-smell", "debate", "report", "quality-report", "github", "range", "status", "init", "quickstart", "serve", "webhook", "doctor", "trust", "scorecard", "leaderboard", "benchmark", "personas", "models", "debt", "ignore", "history", "audit-report", "version", "config", "skill", "setup", "trace"} {
		assert.True(t, names[sub], "subcommand %q must be registered", sub)
	}
}

func TestVersion_FlagAndSubcommandAgree(t *testing.T) {
	// The --version flag (cobra, from root.Version) and the version subcommand
	// must report the same non-empty version so tooling can use either form.
	// Since epic 165 T3 the flag prints the BARE version (axi.md Principle 10)
	// while the subcommand keeps its conventional `atcr version <ver>` line.
	flagOut, err := execute(t, "--version")
	require.NoError(t, err)
	assert.Equal(t, atcrVersion()+"\n", flagOut)

	subOut, err := execute(t, "version")
	require.NoError(t, err)
	assert.Equal(t, "atcr version "+atcrVersion()+"\n", subOut)

	assert.NotEmpty(t, atcrVersion())
}

func TestRootCmd_UnknownSubcommandErrors(t *testing.T) {
	_, err := execute(t, "no-such-command")
	assert.Error(t, err)
}

func TestRootCmd_UnknownSubcommandIsUsageError(t *testing.T) {
	// A typo'd subcommand is a usage error (exit 2) — in CI, exit 1 means
	// "findings at/above threshold", so the two must never conflate.
	_, err := execute(t, "no-such-command")
	require.Error(t, err)
	assert.Equal(t, 2, exitCode(err))
}

func TestRootCmd_BareInvocationShowsHomeView(t *testing.T) {
	// AC1/AC2: a bare `atcr` (no subcommand) now renders the live home view — the
	// one-line description — instead of the static help/usage text. Formerly
	// TestRootCmd_BareInvocationShowsHelp, updated for epic 31.1 (Content First).
	//
	// Isolate from the real filesystem: an empty temp working directory has no
	// .atcr/latest, pinning the deterministic first-run home state regardless of
	// where the suite runs (matches the t.Chdir(t.TempDir()) pattern in home_test.go).
	t.Chdir(t.TempDir())
	out, err := execute(t)
	require.NoError(t, err)
	assert.Contains(t, out, "Agent Team Code Review — a review panel, not a reviewer",
		"bare atcr must show the one-line description")
	assert.NotContains(t, out, "Usage:", "bare atcr must show the home view, not help text")
}

// TestRootCmd_AXIFlagRegisteredOnRoot verifies the --axi flag exists on the root
// command itself (a LOCAL flag, reachable on the bare invocation but not inherited
// by subcommands) so `atcr --axi` renders the home view through the shared AXI
// context plumbing (AC4/T3). Today --axi lives only on `atcr review`.
func TestRootCmd_AXIFlagRegisteredOnRoot(t *testing.T) {
	root := NewRootCmd()
	f := root.Flags().Lookup("axi")
	require.NotNil(t, f, "root must declare a local --axi flag")
	assert.Equal(t, "false", f.DefValue, "--axi defaults to false")
}

// TestRootCmd_HelpAndVersionUnaffected pins AC2: --help, -h, and --version still
// short-circuit before RunE and print their usage/version text — the home-view
// branch (epic 31.1) replaces ONLY the bare no-subcommand path, not these.
func TestRootCmd_HelpAndVersionUnaffected(t *testing.T) {
	helpOut, err := execute(t, "--help")
	require.NoError(t, err)
	assert.Contains(t, helpOut, "Usage:", "--help must still print usage")

	shortHelpOut, err := execute(t, "-h")
	require.NoError(t, err)
	assert.Contains(t, shortHelpOut, "Usage:", "-h must still print usage")

	verOut, err := execute(t, "--version")
	require.NoError(t, err)
	assert.Contains(t, verOut, atcrVersion(), "--version must still print the version")
}

// TestRootCmd_AXINotInheritedBySubcommands pins that the root-local --axi flag is
// NOT inherited by subcommands (AC2): only `atcr review` defines its own --axi, so
// a subcommand that never declared it (e.g. status) must still reject --axi as an
// unknown flag (exit 2) — the root flag must not leak onto the subcommand surface.
func TestRootCmd_AXINotInheritedBySubcommands(t *testing.T) {
	_, err := execute(t, "status", "--axi")
	require.Error(t, err)
	assert.Equal(t, 2, exitCode(err), "--axi is unknown on status; the root-local flag must not leak")
}

func TestExitCode(t *testing.T) {
	plain := errors.New("boom")
	coded := usageError(plain)

	tests := []struct {
		name string
		err  error
		want int
	}{
		{"nil error", nil, 0},
		{"plain error", plain, 1},
		{"coded usage error", coded, 2},
		{"wrapped coded error", fmt.Errorf("context: %w", coded), 2},
		{"joined coded error", errors.Join(plain, coded), 2},
		{"explicit zero code", &codedError{code: 0, err: plain}, 0},
		{"coded auth error", authError(plain), 3},
		{"wrapped coded auth error", fmt.Errorf("context: %w", authError(plain)), 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, exitCode(tt.err))
		})
	}
}

// TestExitAuth_ResolvesToThree covers AC 04-03: the dedicated auth exit code is 3
// and is distinct from exitUsage (2) and exitFailure (1).
func TestExitAuth_ResolvesToThree(t *testing.T) {
	err := authError(errors.New("ATCR_API_KEY is not set"))
	assert.Equal(t, 3, exitCode(err))
	assert.Equal(t, exitAuth, exitCode(err))
	assert.NotEqual(t, exitUsage, exitCode(err))
	assert.NotEqual(t, exitFailure, exitCode(err))
}

func TestFlagRelationships(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"review head without base", []string{"review", "--head", "def"}},
		{"review base with merge-commit", []string{"review", "--base", "abc", "--head", "def", "--merge-commit", "fff"}},
		{"review head with merge-commit", []string{"review", "--head", "def", "--merge-commit", "fff"}},
		{"range head without base", []string{"range", "--head", "def"}},
		{"range head with merge-commit", []string{"range", "--head", "def", "--merge-commit", "fff"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := execute(t, tt.args...)
			require.Error(t, err)
			assert.Equal(t, 2, exitCode(err), "flag-group violations are usage errors")
		})
	}
}

func TestUsageErrors_ExitCodeTwo(t *testing.T) {
	t.Run("unknown flag", func(t *testing.T) {
		_, err := execute(t, "review", "--no-such-flag")
		require.Error(t, err)
		assert.Equal(t, 2, exitCode(err))
	})
	t.Run("unexpected positional arg", func(t *testing.T) {
		_, err := execute(t, "init", "unexpected")
		require.Error(t, err)
		assert.Equal(t, 2, exitCode(err))
	})
}

// --- Logging wiring (sprint 4.0, tasks 3.1–3.2) ---------------------------

// TestRootCmd_LogFormatDefault verifies the persistent --log-format flag exists
// on the root command and defaults to "text" (AC2), inherited by all subcommands.
func TestRootCmd_LogFormatDefault(t *testing.T) {
	root := NewRootCmd()
	f := root.PersistentFlags().Lookup("log-format")
	require.NotNil(t, f, "root must declare a persistent --log-format flag")
	assert.Equal(t, "text", f.DefValue, "--log-format defaults to text")
}

// TestRootCmd_LogLevelFromEnv verifies LOG_LEVEL is read from the environment.
func TestRootCmd_LogLevelFromEnv(t *testing.T) {
	t.Setenv("LOG_LEVEL", "debug")
	assert.Equal(t, "debug", logLevelFromEnv())
}

// TestRootCmd_LogLevelEnvEmptyDefaultsToInfo verifies an unset/blank LOG_LEVEL
// defaults to info (AC1).
func TestRootCmd_LogLevelEnvEmptyDefaultsToInfo(t *testing.T) {
	t.Setenv("LOG_LEVEL", "")
	assert.Equal(t, "info", logLevelFromEnv())
	t.Setenv("LOG_LEVEL", "   ")
	assert.Equal(t, "info", logLevelFromEnv(), "whitespace-only LOG_LEVEL is treated as unset")
}

// ATCR_LOG_LEVEL is the canonical, namespaced variable (every atcr-owned env
// var is ATCR_*); bare LOG_LEVEL remains a deprecated fallback, and the
// namespaced variable wins when both are set.
func TestRootCmd_ATCRLogLevelPrecedence(t *testing.T) {
	t.Setenv("LOG_LEVEL", "debug")
	t.Setenv("ATCR_LOG_LEVEL", "warn")
	assert.Equal(t, "warn", logLevelFromEnv(), "ATCR_LOG_LEVEL wins when both are set")

	t.Setenv("ATCR_LOG_LEVEL", "")
	assert.Equal(t, "debug", logLevelFromEnv(), "a blank ATCR_LOG_LEVEL falls back to LOG_LEVEL")

	t.Setenv("ATCR_LOG_LEVEL", "   ")
	assert.Equal(t, "debug", logLevelFromEnv(), "a whitespace-only ATCR_LOG_LEVEL falls back to LOG_LEVEL")
}

// The root help text names the canonical variable.
func TestRootCmd_HelpNamesATCRLogLevel(t *testing.T) {
	_, out := execCmdCapture(t, "--help")
	assert.Contains(t, out, "ATCR_LOG_LEVEL", "root help must name the canonical ATCR_LOG_LEVEL variable")
}

// unsetEnvForTest removes key for the duration of the test, restoring the prior
// state on cleanup (t.Setenv alone cannot express "unset"). It is the ONE helper
// for this in package cli — a bare os.Unsetenv is never correct here, and the
// consent-surface variables are the reason why: TestMain pins ATCR_TELEMETRY=0,
// ATCR_QUALITY_SIGNAL=0, and ATCR_API_KEY="" precisely so no test can transmit at
// the now-live production endpoints, and an unrestored unset silently discards
// that pin for every test ordered after it. Today's leak direction happens to be
// safe, which is exactly why an inverted default would go unnoticed.
//
// The t.Setenv call is load-bearing twice over and is not redundant with the
// os.Unsetenv that follows it: Go records the prior state and restores it in its
// own cleanup (so no hand-rolled save/restore can drift out of sync), and it
// PANICS when the test has called t.Parallel — turning package cli's no-parallel
// precondition from a comment into an enforced check. The explicit unset then
// reaches the genuinely-absent state these tests are actually about.
func unsetEnvForTest(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	require.NoError(t, os.Unsetenv(key))
}

// TestUnsetEnvForTest_RestoresPriorValue pins the property every bare os.Unsetenv
// in this package used to violate: the variable is genuinely absent inside the
// test and its prior value is back afterwards, so a later test still observes
// TestMain's consent-surface pins.
func TestUnsetEnvForTest_RestoresPriorValue(t *testing.T) {
	const key = "ATCR_TEST_UNSET_PROBE"
	t.Setenv(key, "sentinel")

	t.Run("absent inside", func(t *testing.T) {
		unsetEnvForTest(t, key)
		_, ok := os.LookupEnv(key)
		require.False(t, ok, "the variable must be genuinely unset, not set to empty")
	})

	got, ok := os.LookupEnv(key)
	require.True(t, ok, "the prior value must be restored once the inner test ends")
	require.Equal(t, "sentinel", got)
}

// TestAXIMaxLinesFromEnv is AC 03-03: ATCR_AXI_MAX_LINES resolution mirrors the
// logLevelFromEnv/telemetryEnabledFromEnv fail-open structure — unset uses the
// default silently; a valid positive integer overrides; blank/whitespace/
// non-numeric/zero/negative fall open to the default with exactly one stderr
// warning and never a fatal error.
func TestAXIMaxLinesFromEnv(t *testing.T) {
	cases := []struct {
		name     string
		set      bool
		val      string
		want     int
		wantWarn bool
		wantVal  string
	}{
		{"unset uses default, no warning", false, "", report.AXIMaxLinesDefault, false, ""},
		{"valid override", true, "50", 50, false, ""},
		{"large valid override accepted", true, "999999999", 999999999, false, ""},
		{"blank falls open with warning", true, "", report.AXIMaxLinesDefault, true, `""`},
		{"whitespace falls open with warning", true, "   ", report.AXIMaxLinesDefault, true, `""`},
		{"non-numeric falls open with warning", true, "notanumber", report.AXIMaxLinesDefault, true, `"notanumber"`},
		{"zero falls open with warning", true, "0", report.AXIMaxLinesDefault, true, `"0"`},
		{"negative falls open with warning", true, "-10", report.AXIMaxLinesDefault, true, `"-10"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.set {
				t.Setenv("ATCR_AXI_MAX_LINES", tc.val)
			} else {
				unsetEnvForTest(t, "ATCR_AXI_MAX_LINES")
			}
			var warn bytes.Buffer
			got := axiMaxLinesFromEnv(&warn)
			stderr := warn.String()
			assert.Equal(t, tc.want, got, "resolved cap")
			if tc.wantWarn {
				assert.Contains(t, stderr, "ATCR_AXI_MAX_LINES", "warning names the env var")
				assert.Contains(t, stderr, "using default", "warning states the fallback")
				assert.Containsf(t, stderr, "value "+tc.wantVal+";", "warning prints the trimmed token, got: %q", stderr)
				assert.Equalf(t, 1, strings.Count(stderr, "\n"), "exactly one warning line, got: %q", stderr)
			} else {
				assert.Emptyf(t, strings.TrimSpace(stderr), "no warning expected, got: %q", stderr)
			}
		})
	}
}

// TestAXIMaxLinesFromEnv_InvalidNeverFatal is AC 03-03 Error Scenario 1: a
// malformed value must never produce a fatal error/panic — the function returns
// the default and the run continues (exit 0 semantics preserved).
func TestAXIMaxLinesFromEnv_InvalidNeverFatal(t *testing.T) {
	t.Setenv("ATCR_AXI_MAX_LINES", "garbage")
	require.NotPanics(t, func() {
		assert.Equal(t, report.AXIMaxLinesDefault, axiMaxLinesFromEnv(io.Discard))
	})
}

// TestSetupLogger_RedactsSecrets verifies the root logger constructed in
// setupLogger scrubs secret-shaped tokens (AC5) at the single construction point,
// so EVERY command (CLI, serve, MCP) inherits one already-redacted logger.
func TestSetupLogger_RedactsSecrets(t *testing.T) {
	var buf bytes.Buffer
	root := NewRootCmd()
	root.SetContext(context.Background())
	root.SetErr(&buf)
	require.NoError(t, setupLogger(root))

	log.FromContext(root.Context()).Info("token leak", "key", "sk-secret123")

	out := buf.String()
	require.NotContains(t, out, "sk-secret123", "secret-shaped token must be scrubbed at the root logger (AC5)")
	require.Contains(t, out, "[redacted]")
}

// TestPersistentPreRunE_ValidLevelAndFormat verifies setupLogger constructs a
// logger and stores it in the command context (replacing the discard fallback).
func TestPersistentPreRunE_ValidLevelAndFormat(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	root := NewRootCmd()
	root.SetContext(context.Background())
	root.SetErr(io.Discard)

	before := log.FromContext(root.Context())
	require.NoError(t, setupLogger(root))
	after := log.FromContext(root.Context())

	require.NotSame(t, before, after, "setupLogger must store a new logger in the context")
}

// TestPersistentPreRunE_InvalidLevel verifies an unparseable LOG_LEVEL is a usage
// error (exit 2) surfaced before any subcommand runs.
func TestPersistentPreRunE_InvalidLevel(t *testing.T) {
	t.Setenv("LOG_LEVEL", "bogus")
	root := NewRootCmd()
	root.SetContext(context.Background())
	root.SetErr(io.Discard)

	err := setupLogger(root)
	require.Error(t, err)
	assert.Equal(t, 2, exitCode(err), "an invalid LOG_LEVEL is a usage error")
}

// TestPersistentPreRunE_InvalidFormat verifies an unknown --log-format value is a
// usage error (exit 2).
func TestPersistentPreRunE_InvalidFormat(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	root := NewRootCmd()
	root.SetContext(context.Background())
	root.SetErr(io.Discard)
	require.NoError(t, root.ParseFlags([]string{"--log-format", "bogus"}))

	err := setupLogger(root)
	require.Error(t, err)
	assert.Equal(t, 2, exitCode(err), "an invalid --log-format is a usage error")
}

// --- Graceful shutdown / signal handling (epic 4.1) -----------------------

// stubForceExit replaces the package forceExit and gracefulShutdownTimeout for a
// test, returning a pointer to the captured exit code (-1 until forceExit fires)
// and registering cleanup. The shrunk timeout keeps the handler goroutine from
// blocking for the real 10s grace period.
func stubForceExit(t *testing.T, timeout time.Duration) *int32 {
	t.Helper()
	origExit, origTimeout := forceExit, gracefulShutdownTimeout
	t.Cleanup(func() { forceExit = origExit; gracefulShutdownTimeout = origTimeout })
	var code int32 = -1
	forceExit = func(c int) { atomic.StoreInt32(&code, int32(c)) }
	gracefulShutdownTimeout = timeout
	return &code
}

// TestHandleSignals_CancelsContextOnSignal verifies a single SIGINT cancels the
// root context (AC2/AC3 — the fanout engine drains cooperatively off this signal)
// and prints the graceful-shutdown notice to the writer (AC1).
func TestHandleSignals_CancelsContextOnSignal(t *testing.T) {
	code := stubForceExit(t, 15*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	var buf bytes.Buffer
	handleSignals(sigCh, cancel, &buf)

	sigCh <- syscall.SIGINT

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not cancelled after SIGINT")
	}
	assert.ErrorIs(t, ctx.Err(), context.Canceled)

	// Once the grace timer fires forceExit, the goroutine has returned, so reading
	// buf is race-free.
	require.Eventually(t, func() bool { return atomic.LoadInt32(code) == 1 }, time.Second, 5*time.Millisecond)
	assert.Contains(t, buf.String(), "shutting down gracefully", "AC1: graceful notice printed")
}

// TestHandleSignals_ForceExitsAfterGracePeriod verifies that when cooperative
// shutdown overruns the grace period the handler force-exits with code 1 and
// prints the timeout notice (AC7).
func TestHandleSignals_ForceExitsAfterGracePeriod(t *testing.T) {
	code := stubForceExit(t, 10*time.Millisecond)

	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 1)
	var buf bytes.Buffer
	handleSignals(sigCh, cancel, &buf)

	sigCh <- syscall.SIGTERM // SIGTERM behaves identically to SIGINT

	require.Eventually(t, func() bool { return atomic.LoadInt32(code) == 1 }, time.Second, 5*time.Millisecond)
	assert.Equal(t, int32(1), atomic.LoadInt32(code), "AC7: force-exit code 1 after grace period")
	assert.Contains(t, buf.String(), "forcing exit", "AC7: timeout notice printed")
}

// TestHandleSignals_ClosedChannelReturnsQuietly verifies the bounded lifecycle
// runMain relies on: closing sigCh (runMain's deferred close, after
// signal.Stop) makes the handler goroutine return without treating the
// closed-channel nil as a signal — no cancel, no notice, no grace timer and so
// no forceExit.
func TestHandleSignals_ClosedChannelReturnsQuietly(t *testing.T) {
	grace := 10 * time.Millisecond
	code := stubForceExit(t, grace)

	var cancelled int32
	sigCh := make(chan os.Signal, 1)
	var buf bytes.Buffer
	done := handleSignals(sigCh, func() { atomic.StoreInt32(&cancelled, 1) }, &buf)

	close(sigCh)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler goroutine did not exit after sigCh was closed")
	}

	// Wait well past the grace period: a goroutine that had started the grace
	// timer would have fired forceExit by now.
	time.Sleep(5 * grace)
	assert.Equal(t, int32(0), atomic.LoadInt32(&cancelled), "cancel must not be called on a closed channel")
	assert.Empty(t, buf.String(), "no notice may be printed on a closed channel")
	assert.Equal(t, int32(-1), atomic.LoadInt32(code), "forceExit must not be called on a closed channel")
}

// TestMain_RepeatedRunsDoNotLeakGoroutines is the end-to-end gate for runMain's
// bounded signal lifecycle (Epic 46.0): driving Main and MainWithHooks many
// times in one binary, the way TestMainWithHooks_ZeroHooks_MatchesMain does,
// must leave the goroutine count at its pre-run baseline. Without runMain's
// deferred signal.Stop + close(sigCh), every run strands one handleSignals
// goroutine parked on <-sigCh, so the count climbs by one per run and never
// settles.
//
// The first signal.Notify in the process starts the runtime's signal-watching
// goroutine, which lives for the life of the binary and is not a per-run leak,
// so a bare Notify/Stop pair starts it before the baseline. It is deliberately
// not a warm-up Main run: runMain closes sigCh but does not wait for the
// handler goroutine to see the close, so a baseline read right after a run
// counted that goroutine or not depending on scheduling, and the gate failed
// whenever it had already gone.
//
// Every count is read on this goroutine. assert.Eventually runs its condition
// on a goroutine of its own, which a count taken inside it includes, so it
// reads one above the true count on every poll.
//
// The comparison is <= rather than == so a goroutine from an earlier test that
// exits during this one cannot fail it; a per-run leak still overshoots by the
// run count.
func TestMain_RepeatedRunsDoNotLeakGoroutines(t *testing.T) {
	origArgs := os.Args
	t.Cleanup(func() { os.Args = origArgs })
	os.Args = []string{"atcr", "--version"}

	run := func(withHooks bool) {
		var out, errOut bytes.Buffer
		var code int
		if withHooks {
			code = MainWithHooks(context.Background(), &out, &errOut, Hooks{})
		} else {
			code = Main(context.Background(), &out, &errOut)
		}
		require.Equal(t, 0, code, "--version must succeed; stderr: %s", errOut.String())
	}

	primeCh := make(chan os.Signal, 1)
	signal.Notify(primeCh, syscall.SIGINT)
	signal.Stop(primeCh)
	baseline := runtime.NumGoroutine()

	const runs = 20
	for i := 0; i < runs; i++ {
		run(i%2 == 1)
	}

	// Each run's handler goroutine returns shortly after runMain does, so poll
	// until the count is back down.
	last := runtime.NumGoroutine()
	for deadline := time.Now().Add(2 * time.Second); last > baseline && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		last = runtime.NumGoroutine()
	}
	require.LessOrEqual(t, last, baseline,
		"goroutines must return to baseline after %d runs", runs)
}

// TestCommandTree_QualityReportDistinctFromReport covers AC 04-04: the new
// quality-report subcommand is a structurally independent command registered
// alongside `atcr report`, with a distinct name and its own RunE (not a wrapper or
// alias of newReportCmd/runReport), and its help cross-references `atcr report` so
// the two are not confused. `atcr report`'s own definition is left untouched (its
// Short is byte-identical to before this story — the story's explicit
// MUST-NOT-modify constraint on report.go).
func TestCommandTree_QualityReportDistinctFromReport(t *testing.T) {
	root := NewRootCmd()
	var reportCmd, qualityCmd *cobra.Command
	for _, c := range root.Commands() {
		switch c.Name() {
		case "report":
			reportCmd = c
		case "quality-report":
			qualityCmd = c
		}
	}
	require.NotNil(t, reportCmd, "report must remain registered")
	require.NotNil(t, qualityCmd, "quality-report must be registered")

	assert.NotSame(t, reportCmd, qualityCmd, "distinct *cobra.Command instances")
	assert.NotEqual(t, reportCmd.Name(), qualityCmd.Name(), "distinct Use names, no collision")
	require.NotNil(t, qualityCmd.RunE, "quality-report must define its own RunE")

	// report's Short is derived from report.Formats() (Sprint 31.0 TD-001, so it
	// can never advertise a stale format subset); it stays a "Render <formats>
	// views over reconciled findings" sentence distinct from quality-report's Short.
	assert.Equal(t, "Render "+report.Formats()+" views over reconciled findings", reportCmd.Short,
		"atcr report's Short is the report.Formats()-derived sentence")

	// The new command's help cross-references `atcr report` to prevent confusion.
	qualityHelp := strings.ToLower(qualityCmd.Short + " " + qualityCmd.Long)
	assert.Contains(t, qualityHelp, "report", "quality-report help must reference atcr report")

	// No name collision with any existing registered subcommand.
	seen := map[string]int{}
	for _, c := range root.Commands() {
		seen[c.Name()]++
	}
	assert.Equal(t, 1, seen["quality-report"], "quality-report name must not collide")
}

func TestRootCmd_SubcommandsUseRunE(t *testing.T) {
	// Handlers must return errors (RunE) so exit codes are mapped centrally
	// in main() — no os.Exit inside handlers.
	root := NewRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "help" || c.Name() == "completion" {
			continue
		}
		assert.Nil(t, c.Run, "%s must not use Run", c.Name())
		assert.NotNil(t, c.RunE, "%s must define RunE", c.Name())
	}
}

// --- Telemetry drain on process exit ---------------------------------------

// TestDrainTelemetry_FlushesInFlightSend covers the TD fix: main() must give
// in-flight telemetry sends a bounded window to complete before os.Exit —
// otherwise the fire-and-forget goroutine is stranded and the ping never
// reaches the endpoint.
func TestDrainTelemetry_FlushesInFlightSend(t *testing.T) {
	sent := make(chan struct{})
	restore := telemetry.SetDoRequestForTest(func(_ *http.Client, _ *http.Request) (*http.Response, error) {
		close(sent)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	defer restore()

	client := telemetry.NewSingleDestination("https://telemetry.test/ingest")
	client.Send(context.Background(), telemetry.Event{Event: "review_run", Lang: "go", Lines: 1, Status: "success"})

	drainTelemetry(client, 2*time.Second)

	select {
	case <-sent:
	default:
		t.Fatal("drainTelemetry returned before the in-flight send reached the endpoint")
	}
}

// TestDrainTelemetry_BoundedWhenSendHangs proves the drain is capped: a hung
// endpoint must never unbound run completion, so drainTelemetry returns at its
// timeout even though the send goroutine is still blocked.
func TestDrainTelemetry_BoundedWhenSendHangs(t *testing.T) {
	release := make(chan struct{})
	restore := telemetry.SetDoRequestForTest(func(_ *http.Client, _ *http.Request) (*http.Response, error) {
		<-release // hang until the test lets the send finish
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	defer func() {
		close(release) // unblock the stranded send goroutine before restoring the seam
		restore()
	}()

	client := telemetry.NewSingleDestination("https://telemetry.test/ingest")
	client.Send(context.Background(), telemetry.Event{Event: "reconcile_run", Lang: "go", Lines: 1, Status: "success"})

	start := time.Now()
	drainTelemetry(client, 50*time.Millisecond)
	elapsed := time.Since(start)

	assert.Less(t, elapsed, 2*time.Second, "a hung send must not unbound the drain")
}

// TestDrainTelemetry_NilClient pins fail-open symmetry with telemetry's own
// contract (a nil Client's Send/Wait are no-ops): the drain must not panic.
func TestDrainTelemetry_NilClient(t *testing.T) {
	drainTelemetry(nil, time.Second) // must return, not panic
}

// TestNewRootCmdWithClient_InjectsProvidedClient proves main() drains the SAME
// client the subcommands send through: NewRootCmdWithClient must inject exactly
// the caller-supplied client into the command context via PersistentPreRunE.
func TestNewRootCmdWithClient_InjectsProvidedClient(t *testing.T) {
	t.Setenv("LOG_LEVEL", "info")
	client := telemetry.NewSingleDestination("")
	root := NewRootCmdWithClient(client)
	root.SetContext(context.Background())
	root.SetErr(io.Discard)

	require.NoError(t, root.PersistentPreRunE(root, nil))
	assert.Same(t, client, telemetry.FromContext(root.Context()),
		"main's drain target must be the client subcommands send through")
}

// reportingEntryPoints is the seven reporting entry points epic 35.22 T6 groups
// under one root-help heading, as command paths below the root. `debt dashboard`
// is nested, so it cannot carry a root GroupID; it is named in the heading.
var reportingEntryPoints = [][]string{
	{"report"},
	{"history"},
	{"leaderboard"},
	{"scorecard"},
	{"quality-report"},
	{"audit-report"},
	{"debt", "dashboard"},
}

// helpSection returns the command names listed under the help heading that
// starts with prefix, reading entry lines until the blank line that ends the
// section, plus the full heading line. ok is false when no such heading exists.
func helpSection(out, prefix string) (heading string, names []string, ok bool) {
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		for _, entry := range lines[i+1:] {
			if strings.TrimSpace(entry) == "" {
				break
			}
			names = append(names, strings.Fields(entry)[0])
		}
		return line, names, true
	}
	return "", nil, false
}

// TestRootCmd_HelpGroupsTheReportingEntryPoints pins epic 35.22 T6: `atcr
// --help` lists the seven reporting entry points under one group heading, and
// none of the top-level six is left under "Additional Commands".
func TestRootCmd_HelpGroupsTheReportingEntryPoints(t *testing.T) {
	out, err := execute(t, "--help")
	require.NoError(t, err)

	heading, names, ok := helpSection(out, "Reporting Commands")
	require.True(t, ok, "root help must carry a Reporting Commands heading:\n%s", out)
	assert.Contains(t, heading, "debt dashboard", "the nested seventh entry point is named in the heading")

	var topLevel []string
	for _, path := range reportingEntryPoints {
		if len(path) == 1 {
			topLevel = append(topLevel, path[0])
		}
	}
	assert.ElementsMatch(t, topLevel, names, "the reporting group lists exactly the top-level reporting entry points")

	_, additional, ok := helpSection(out, "Additional Commands")
	require.True(t, ok, "ungrouped commands still render under Additional Commands")
	for _, name := range topLevel {
		assert.NotContains(t, additional, name, "%q must move out of Additional Commands", name)
	}
	assert.Contains(t, additional, "debt", "`debt` itself is not a reporting entry point and stays ungrouped")
}

// TestRootCmd_ReportingEntryPointsKeepTheirNames pins the other half of T6:
// help groups rename nothing, so every old command path still resolves to the
// same command and runs.
func TestRootCmd_ReportingEntryPointsKeepTheirNames(t *testing.T) {
	for _, path := range reportingEntryPoints {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			cmd, rest, err := NewRootCmd().Find(path)
			require.NoError(t, err)
			assert.Empty(t, rest)
			assert.Equal(t, path[len(path)-1], cmd.Name())
			assert.Equal(t, strings.Join(append([]string{"atcr"}, path...), " "), cmd.CommandPath())
			assert.False(t, cmd.Hidden)

			out, err := execute(t, append(path, "--help")...)
			require.NoError(t, err)
			assert.Contains(t, out, "Usage:")
		})
	}
}

// TestReportingShapeDecisionRecord pins that the dated decision record exists
// and names both shapes and the reasons the `report` group was rejected.
func TestReportingShapeDecisionRecord(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRootDir(t), "docs", "decisions", "2026-10-22-reporting-entry-point-shape.md"))
	require.NoError(t, err)
	record := string(b)
	for _, want := range []string{
		"Date: 2026-10-22",
		"AddGroup",
		"GroupID",
		"report [id-or-path]",
		"leaf",
		"aliases do not cross nesting",
		"Chosen",
		"Rejected",
	} {
		assert.Contains(t, record, want)
	}
}
