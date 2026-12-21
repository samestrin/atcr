package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/audit"
	"github.com/samestrin/atcr/internal/debate"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/verify"
	"github.com/samestrin/atcr/internal/webhook"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// perAgentMockProvider returns an httptest server speaking the OpenAI
// chat-completions shape that replies with a DIFFERENT finding per model, so a
// multi-agent roster produces a panel of uncorroborated singletons rather than
// the same finding N times. byModel is keyed by the model id liveReviewConfig
// assigns each agent ("m-<agent>"); an unknown model yields no findings.
func perAgentMockProvider(t *testing.T, byModel map[string]string) *httptest.Server {
	t.Helper()
	return perAgentMock(t, byModel, false)
}

// perAgentMockProviderWithUsage is perAgentMockProvider reporting token usage,
// as real providers do. The pool summary records an agent's model only when
// usage is reported, and trust priors are scored against that model.
func perAgentMockProviderWithUsage(t *testing.T, byModel map[string]string) *httptest.Server {
	t.Helper()
	return perAgentMock(t, byModel, true)
}

func perAgentMock(t *testing.T, byModel map[string]string, usage bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		resp := map[string]any{"choices": []map[string]any{
			{"message": map[string]string{"role": "assistant", "content": byModel[req.Model]}},
		}}
		if usage {
			resp["usage"] = map[string]int{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// initGitRepoWithWideChange seeds a repo whose HEAD commit adds a single wide
// file, so a review over HEAD^..HEAD has many grounded lines to cite. The stock
// initGitRepoWithChange only touches one line, which the fan-out's grounding
// filter would reject every finding against but the one on that exact line —
// too narrow for a panel of three findings that must stay far enough apart not
// to cluster together.
func initGitRepoWithWideChange(t *testing.T) {
	t.Helper()
	wd := requireTempWorkdir(t)
	run := func(args ...string) { runFixtureGit(t, wd, args...) }
	run("init", "-q")
	require.NoError(t, os.WriteFile("seed.txt", []byte("seed\n"), 0o644))
	run("add", "seed.txt")
	run("commit", "-q", "-m", "init")

	var b bytes.Buffer
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	require.NoError(t, os.WriteFile("wide.go", b.Bytes(), 0o644))
	run("add", "wide.go")
	run("commit", "-q", "-m", "wide")
}

// TestReviewCmd_OneShotAppliesScorecardTrustPrior covers the one-shot half of the
// epic-35.9 wiring that TestReconcileCmd_AppliesScorecardTrustPrior covers for
// `atcr reconcile`: runReview's in-process reconcile (cli/review.go) must resolve
// and attach scorecard.ResolveTrustPriors() to reclib.Options, not merely tolerate
// its absence. A --fail-on gate is what routes the run into that one-shot block;
// CRITICAL is chosen so the MEDIUM panel never trips the gate and the exit code
// stays 0. "trusted" clears DefaultTrustMinRuns at a 1.0 rate, so its otherwise
// uncorroborated singleton must survive the consensus filter while the two
// no-history reviewers' singletons are sidecarred. All three cite the same file
// at widely separated lines (the only file in the patch), so the assertions key
// on line number. Deleting the TrustPriors line from the one-shot RunReconcile
// call drops the wide.go:10 finding and fails this test.
func TestReviewCmd_OneShotAppliesScorecardTrustPrior(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithWideChange(t)
	// History on the model liveReviewConfig binds "trusted" to: trust priors
	// are scored against the model a persona runs on in this review.
	seedTrustedReviewerOn(t, "trusted", "m-trusted")

	srv := perAgentMockProviderWithUsage(t, map[string]string{
		"m-trusted":  "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
		"m-stranger": "MEDIUM|wide.go:30|unused import lingers in this file|Drop it|style|10|ev",
		"m-third":    "MEDIUM|wide.go:50|request body is not validated|Validate it|correctness|10|ev",
	})
	liveReviewConfig(t, srv.URL, "trusted", "stranger", "third")

	require.Equal(t, 0, execCmd(t, "review", "--base", "HEAD^", "--fail-on", "CRITICAL"),
		"a MEDIUM-only panel does not trip a CRITICAL gate")

	id, err := os.ReadFile(filepath.Join(".atcr", "latest"))
	require.NoError(t, err)
	dir := filepath.Join(".atcr", "reviews", strings.TrimSpace(string(id)))

	lines := reconciledLines(t, dir)
	require.Contains(t, lines, 10,
		"the one-shot reconcile threads the reviewer trust prior into RunReconcile")
	require.NotContains(t, lines, 30,
		"a singleton from a reviewer with no scorecard history is still sidecarred")
}

// TestReviewCmd_OneShotAttachesOpportunityScopedFlag (epic 35.16.11.3.2 T2):
// the one-shot reconcile carries the per-reviewer denominator marker into
// summary.json — sasha (mapped) opportunity-scoped, vera (unmapped) not, and
// "stranger" (no prior) absent. Dropping the OpportunityScoped line from the
// one-shot RunReconcile call in cli/review.go fails this test.
func TestReviewCmd_OneShotAttachesOpportunityScopedFlag(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithWideChange(t)
	seedTrustedReviewerOn(t, "sasha", "m-sasha")
	seedTrustedReviewerOn(t, "vera", "m-vera")

	srv := perAgentMockProviderWithUsage(t, map[string]string{
		"m-sasha":    "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
		"m-vera":     "MEDIUM|wide.go:30|unused import lingers in this file|Drop it|style|10|ev",
		"m-stranger": "MEDIUM|wide.go:50|request body is not validated|Validate it|correctness|10|ev",
	})
	liveReviewConfig(t, srv.URL, "sasha", "vera", "stranger")

	require.Equal(t, 0, execCmd(t, "review", "--base", "HEAD^", "--fail-on", "CRITICAL"))

	id, err := os.ReadFile(filepath.Join(".atcr", "latest"))
	require.NoError(t, err)
	dir := filepath.Join(".atcr", "reviews", strings.TrimSpace(string(id)))
	assert.Equal(t, map[string]bool{"sasha": true, "vera": false}, reconciledOpportunityScoped(t, dir))
}

// TestReviewCmd_OneShotHonorsConfiguredConsensusOff covers the review half of
// epic 35.9.1's widened T1: runReview must thread the RESOLVED consensus level
// into its in-process reconcile, not just resolve it. No reviewer has scorecard
// history here, so under the strict default all three uncorroborated singletons
// are sidecarred and findings.json is empty — with `consensus: off` in
// .atcr/config.yaml all three must survive at consensus_filtered 0. Replacing
// `Consensus: consensusLevel` with `Consensus: ""` at the one-shot RunReconcile
// call site (cli/review.go) fails this test.
func TestReviewCmd_OneShotHonorsConfiguredConsensusOff(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithWideChange(t)

	srv := perAgentMockProvider(t, map[string]string{
		"m-one":   "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
		"m-two":   "MEDIUM|wide.go:30|unused import lingers in this file|Drop it|style|10|ev",
		"m-three": "MEDIUM|wide.go:50|request body is not validated|Validate it|correctness|10|ev",
	})
	liveReviewConfig(t, srv.URL, "one", "two", "three")
	appendProjectConfig(t, "consensus: off\n")

	// --fail-on is what routes the run into the one-shot reconcile block; CRITICAL
	// keeps the MEDIUM-only panel from tripping the gate, so exit stays 0.
	require.Equal(t, 0, execCmd(t, "review", "--base", "HEAD^", "--fail-on", "CRITICAL"))

	dir := latestReviewDir(t)
	require.ElementsMatch(t, []int{10, 30, 50}, reconciledLines(t, dir),
		"off keeps every uncorroborated singleton on the one-shot path")
	require.Equal(t, 0, consensusSummary(t, filepath.Base(dir)),
		"off must leave consensus_filtered at 0")
}

// TestResolveRedactRoot_ReturnsAbsolute verifies the happy path resolves the
// repo root to an absolute path used for AC6 path relativization.
func TestResolveRedactRoot_ReturnsAbsolute(t *testing.T) {
	got := resolveRedactRoot(context.Background(), ".")
	require.True(t, filepath.IsAbs(got), "resolveRedactRoot(\".\") should return an absolute path, got %q", got)
}

// TestResolveRedactRoot_LogsWarnOnAbsError verifies that when absolute
// resolution fails the silent loss of AC6 path redaction is made observable via
// a warning, and the original root is returned unchanged (fail-open, not silent).
func TestResolveRedactRoot_LogsWarnOnAbsError(t *testing.T) {
	orig := absFn
	absFn = func(string) (string, error) { return "", errors.New("boom") }
	defer func() { absFn = orig }()

	var buf bytes.Buffer
	logger, err := log.New("debug", "text", &buf)
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), logger)

	got := resolveRedactRoot(ctx, "some/rel/path")
	require.Equal(t, "some/rel/path", got, "on Abs failure the input root is returned unchanged")
	require.Contains(t, buf.String(), "path redaction may be incomplete", "a warning must make the silent failure observable")
}

// TestResolveRedactRoot_ResolvesSymlinks verifies the review root is symlink-
// resolved so a path logged in its real form (e.g. macOS resolves /tmp ->
// /private/var/...) still matches the review-root prefix for AC6 relativization.
func TestResolveRedactRoot_ResolvesSymlinks(t *testing.T) {
	realResolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(realResolved, link))

	got := resolveRedactRoot(context.Background(), link)
	require.Equal(t, realResolved, got, "resolveRedactRoot should resolve the symlinked root to its real path")
}

// TestResolveRedactRoot_FailsOpenOnEvalSymlinksError verifies that when symlink
// resolution fails (e.g. the root is not yet on disk) the absolute form is used,
// so relativization of the un-resolved path still works.
func TestResolveRedactRoot_FailsOpenOnEvalSymlinksError(t *testing.T) {
	orig := evalSymlinksFn
	evalSymlinksFn = func(string) (string, error) { return "", errors.New("boom") }
	defer func() { evalSymlinksFn = orig }()

	got := resolveRedactRoot(context.Background(), ".")
	require.True(t, filepath.IsAbs(got), "on EvalSymlinks failure the absolute root is returned, got %q", got)
}

// TestReviewIDSurvivesRedaction locks the AC9-vs-AC5/6 contract: binding
// review_id BEFORE the redactor (review.go:168 then :172) stores it in the inner
// handler, so a correlation key that itself looks secret-shaped (sk-...) is NOT
// scrubbed and stays greppable by review_id. Guards against a future reorder that
// would bind review_id on top of the redactor and silently redact it.
func TestReviewIDSurvivesRedaction(t *testing.T) {
	var buf bytes.Buffer
	base, err := log.New("info", "json", &buf)
	require.NoError(t, err)

	reviewID := "2026-06-17_sk-feature-branch" // a correlation key with an sk--shaped substring
	logger := log.WithReviewID(base, reviewID)
	logger = log.WithRedactor(logger, log.NewRedactor("/tmp/repo"))

	logger.Info("review started")

	require.Contains(t, buf.String(), reviewID,
		"review_id must survive redaction so logs stay greppable by review_id (AC9)")
}

// slotWithKeys builds a one-slot chain whose agents read the given env vars.
func slotWithKeys(envs ...string) fanout.Slot {
	s := fanout.Slot{Primary: fanout.Agent{Invocation: llmclient.Invocation{APIKeyEnv: envs[0]}}}
	for _, e := range envs[1:] {
		s.Fallbacks = append(s.Fallbacks, fanout.Agent{Invocation: llmclient.Invocation{APIKeyEnv: e}})
	}
	return s
}

// --- Review correlation (sprint 4.0, task 3.4) ----------------------------

// TestRunReview_AttachesReviewID verifies correlateReviewID tags the context
// logger so every subsequent log line carries review_id=<id> (AC9).
func TestRunReview_AttachesReviewID(t *testing.T) {
	var buf bytes.Buffer
	base, err := log.New("info", "text", &buf)
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), base)

	ctx = correlateReviewID(ctx, "2026-06-17_feat")
	log.FromContext(ctx).Info("executing review")

	assert.Contains(t, buf.String(), "review_id=2026-06-17_feat",
		"every log line after correlation must carry the review id")
}

// TestRunReview_ContextLoggerFlowsToExecuteReview verifies the correlated logger
// is reachable via log.FromContext on the returned context — the same access
// path ExecuteReview/RunReconcile/Verify use — and differs from the base logger.
func TestRunReview_ContextLoggerFlowsToExecuteReview(t *testing.T) {
	base, err := log.New("info", "text", &bytes.Buffer{})
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), base)

	correlated := correlateReviewID(ctx, "rev-1")
	require.NotSame(t, base, log.FromContext(correlated),
		"correlation must store a derived logger reachable by downstream stages")
}

// TestRunReview_NoLocalLogger verifies correlateReviewID builds on the existing
// context logger rather than constructing a new one: an attribute attached
// upstream survives alongside review_id.
func TestRunReview_NoLocalLogger(t *testing.T) {
	var buf bytes.Buffer
	base, err := log.New("info", "text", &buf)
	require.NoError(t, err)
	// Attribute attached upstream (e.g. a future agent/source tag).
	base = base.With("upstream", "present")
	ctx := log.NewContext(context.Background(), base)

	ctx = correlateReviewID(ctx, "rev-2")
	log.FromContext(ctx).Info("line")

	out := buf.String()
	assert.Contains(t, out, "upstream=present", "must preserve the upstream context logger, not replace it")
	assert.Contains(t, out, "review_id=rev-2", "must also attach the review id")
}

// --- Graceful-shutdown interrupt notice (epic 4.1) ------------------------

// TestInterruptMessage_NilResultFallsBackToPrep verifies the warning is rendered
// from the PreparedReview when ExecuteReview returned no result (interrupted
// before producing one), reports 0/0, and points at both `atcr status` and the
// `atcr review --resume` flow that finishes the remaining agents (epic 4.1.1
// makes --resume real, so the notice now advertises it — AC5/AC6).
func TestInterruptMessage_NilResultFallsBackToPrep(t *testing.T) {
	prep := &fanout.PreparedReview{ID: "2026-06-17_feat", Dir: "/x/.atcr/reviews/2026-06-17_feat"}
	msg := interruptMessage(nil, prep)
	assert.Contains(t, msg, "Review interrupted", "AC5: clear interrupt notice")
	assert.Contains(t, msg, "0/0 agents completed", "nil result falls back to a zero tally")
	assert.Contains(t, msg, "/x/.atcr/reviews/2026-06-17_feat", "AC6: prints the review directory")
	assert.Contains(t, msg, "atcr status 2026-06-17_feat", "AC6: points at a command that exists")
	assert.Contains(t, msg, "atcr review --resume 2026-06-17_feat", "epic 4.1.1: advertises the resume flow")
}

// TestInterruptMessage_UsesResultCounts verifies that when a partial result is
// present the warning reports its succeeded/total tally and its on-disk dir.
func TestInterruptMessage_UsesResultCounts(t *testing.T) {
	prep := &fanout.PreparedReview{ID: "rev", Dir: "/fallback"}
	result := &fanout.ReviewResult{ID: "rev", Dir: "/real/dir", Summary: fanout.Summary{Total: 5, Succeeded: 2, Failed: 1, Partial: true}}
	msg := interruptMessage(result, prep)
	assert.Contains(t, msg, "2/5 agents completed", "reports the partial tally")
	assert.Contains(t, msg, "/real/dir", "uses the result's dir when present")
}

// TestInterruptedBeforeFanout_ExitOneWithNotice verifies an interrupt that lands
// before the fan-out starts exits 1 with a graceful notice — not the misleading
// exit-2 "review failed" usage error (independent-review MED).
func TestInterruptedBeforeFanout_ExitOneWithNotice(t *testing.T) {
	cmd := newReviewCmd()
	var buf bytes.Buffer
	cmd.SetErr(&buf)

	err := interruptedBeforeFanout(cmd)
	require.Error(t, err)
	assert.Equal(t, exitFailure, exitCode(err), "interrupt before fan-out exits 1, not the exit-2 usage error")
	assert.Contains(t, buf.String(), "Review interrupted before it started")
	assert.NotContains(t, err.Error(), "review failed", "must not surface as a range/usage failure")
}

func TestCLIOverrides_MaxParallelSet(t *testing.T) {
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--max-parallel", "3"}))
	o := cliOverrides(cmd)
	require.NotNil(t, o.MaxParallel, "--max-parallel must populate the override")
	require.Equal(t, 3, *o.MaxParallel)
}

func TestCLIOverrides_MaxParallelUnset(t *testing.T) {
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags(nil))
	o := cliOverrides(cmd)
	require.Nil(t, o.MaxParallel, "an unset flag must not override lower tiers")
}

func TestPreflightAPIKeys_AllChainsKeylessIsUsageError(t *testing.T) {
	// AC 03-02 Error Scenario 1: a missing API key is a configuration error
	// (exit 2) naming the env var — never the gate's exit 1.
	err := preflightAPIKeys([]fanout.Slot{
		slotWithKeys("ATCR_TEST_KEY_A", "ATCR_TEST_KEY_B"),
		slotWithKeys("ATCR_TEST_KEY_C"),
	})
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, err.Error(), "API key env var not set")
	require.Contains(t, err.Error(), "ATCR_TEST_KEY_A")
	require.Contains(t, err.Error(), "ATCR_TEST_KEY_C")
}

func TestPreflightAPIKeys_KeyedFallbackRescuesRun(t *testing.T) {
	// Partial success is binding (original-requirements: exit 0 if ≥1 agent
	// succeeds), so the pre-flight must pass when ANY agent in any slot's
	// chain can authenticate — keys resolve per-invocation at run time.
	t.Setenv("ATCR_TEST_KEY_FB", "k")
	require.NoError(t, preflightAPIKeys([]fanout.Slot{
		slotWithKeys("ATCR_TEST_KEY_A", "ATCR_TEST_KEY_FB"),
	}))
}

// writeReviewFixtureConfig writes a user registry (under the isolated HOME)
// and a project .atcr/config.yaml with a single agent whose provider key env
// is never set.
func writeReviewFixtureConfig(t *testing.T) {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	regDir := filepath.Join(home, ".config", "atcr")
	require.NoError(t, os.MkdirAll(regDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(regDir, "registry.yaml"), []byte(`providers:
  testprov:
    api_key_env: ATCR_TEST_REVIEW_KEY
    base_url: http://127.0.0.1:1/v1
agents:
  bruce:
    provider: testprov
    model: test-model
`), 0o644))
	require.NoError(t, os.MkdirAll(".atcr", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "config.yaml"), []byte("agents: [bruce]\n"), 0o644))
}

// initGitRepoWithChange creates a repo in the current dir with two commits
// that differ in file content, so payload building has a real diff.
func initGitRepoWithChange(t *testing.T) {
	t.Helper()
	wd := requireTempWorkdir(t)
	run := func(args ...string) { runFixtureGit(t, wd, args...) }
	run("init", "-q")
	require.NoError(t, os.WriteFile("a.txt", []byte("one\n"), 0o644))
	run("add", "a.txt")
	run("commit", "-q", "-m", "init")
	require.NoError(t, os.WriteFile("a.txt", []byte("one\ntwo\n"), 0o644))
	run("add", "a.txt")
	run("commit", "-q", "-m", "second")
}

func TestReviewCmd_MissingAPIKeyIsUsageError(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t)
	require.Equal(t, 2, execCmd(t, "review", "--base", "HEAD^"))
}

// A review that fails its key preflight has already scaffolded its directory, so
// `atcr status` must report it failed with the start error rather than
// in_progress with every agent pending until the stale deadline (EST-8137).
// Reconcile must refuse it the same way, naming the cause.
func TestReviewCmd_MissingAPIKeyRecordsFailedStart(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t)
	require.Equal(t, 2, execCmd(t, "review", "--base", "HEAD^"))

	code, out := execCmdCapture(t, "status")
	require.Equal(t, 0, code, out)
	var st fanout.ReviewStatus
	end := strings.Index(out, "\n}")
	require.Positive(t, end, out)
	require.NoError(t, json.Unmarshal([]byte(out[:end+2]), &st), out)
	assert.Equal(t, fanout.RunFailed, st.Status)
	assert.Equal(t, fanout.RunFailed, st.CurrentStage)
	assert.Contains(t, st.StartError, "API key env var not set: ATCR_TEST_REVIEW_KEY")

	code, out = execCmdCapture(t, "status", "--axi")
	require.Equal(t, 0, code, out)
	assert.Contains(t, out, "status: failed\n")
	assert.Contains(t, out, "current_stage: failed\n")
	assert.Contains(t, out, `start_error: "API key env var not set: ATCR_TEST_REVIEW_KEY"`)

	code, out = execCmdCapture(t, "reconcile")
	assert.Equal(t, 2, code, out)
	assert.Contains(t, out, "failed to start")
}

// Resuming a failed-start review once the key is set clears its start_error, so
// the fan-out that now runs is reported from its own summary (EST-8137).
func TestResume_ClearsStartError(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)
	srv := liveMockProvider(t)
	liveReviewConfig(t, srv.URL, "bruce")
	require.Equal(t, 2, execCmd(t, "review", "--base", "HEAD^"))

	t.Setenv(testReviewKeyEnv, "secret")
	code, out := execCmdCapture(t, "review", "--resume", "latest", "--base", "HEAD^")
	require.Equal(t, 0, code, out)

	id, err := os.ReadFile(filepath.Join(".atcr", "latest"))
	require.NoError(t, err)
	st, err := fanout.ReadReviewStatus(filepath.Join(".atcr", "reviews", strings.TrimSpace(string(id))), "x")
	require.NoError(t, err)
	assert.Equal(t, fanout.RunCompleted, st.Status)
	m, err := fanout.ReadManifest(filepath.Join(".atcr", "reviews", strings.TrimSpace(string(id))))
	require.NoError(t, err)
	assert.Empty(t, m.StartError)
}

// TestReviewCmd_ForceFlagRegistered verifies the --force flag exists on the
// review command and defaults to false (Epic 4.7 AC2).
func TestReviewCmd_ForceFlagRegistered(t *testing.T) {
	cmd := newReviewCmd()
	require.NotNil(t, cmd.Flags().Lookup("force"), "review must define --force")
	v, err := cmd.Flags().GetBool("force")
	require.NoError(t, err)
	require.False(t, v, "--force defaults to false")
}

// TestReviewCmd_NoCacheFlagRegistered verifies the --no-cache flag exists on the
// review command and defaults to false (Epic 5.2: caching on unless opted out).
func TestReviewCmd_NoCacheFlagRegistered(t *testing.T) {
	cmd := newReviewCmd()
	require.NotNil(t, cmd.Flags().Lookup("no-cache"), "review must define --no-cache")
	v, err := cmd.Flags().GetBool("no-cache")
	require.NoError(t, err)
	require.False(t, v, "--no-cache defaults to false (caching active)")
}

// TestReviewCmd_NoIgnoreFlagRegistered verifies the --no-ignore flag exists on
// the review command and defaults to false (Epic 26.0: ignore filtering on
// unless opted out).
func TestReviewCmd_NoIgnoreFlagRegistered(t *testing.T) {
	cmd := newReviewCmd()
	require.NotNil(t, cmd.Flags().Lookup("no-ignore"), "review must define --no-ignore")
	v, err := cmd.Flags().GetBool("no-ignore")
	require.NoError(t, err)
	require.False(t, v, "--no-ignore defaults to false (ignore filtering active)")
}

// TestReviewCmd_SprintPlanFlagRegistered verifies the --sprint-plan flag exists
// on the review command and defaults to empty (diff-wide review when unset), per
// Epic 12.2 AC1.
func TestReviewCmd_SprintPlanFlagRegistered(t *testing.T) {
	cmd := newReviewCmd()
	require.NotNil(t, cmd.Flags().Lookup("sprint-plan"), "review must define --sprint-plan")
	v, err := cmd.Flags().GetString("sprint-plan")
	require.NoError(t, err)
	require.Equal(t, "", v, "--sprint-plan defaults to empty (diff-wide review)")
}

// TestSprintPlanPath_MapsFlag verifies the flag value is read (and trimmed) so it
// can populate ReviewRequest.SprintPlanPath; an unset flag yields empty.
func TestSprintPlanPath_MapsFlag(t *testing.T) {
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--sprint-plan", "  plans/sprint.md  "}))
	require.Equal(t, "plans/sprint.md", sprintPlanPath(cmd), "value is read and trimmed")

	cmd2 := newReviewCmd()
	require.NoError(t, cmd2.ParseFlags(nil))
	require.Equal(t, "", sprintPlanPath(cmd2), "unset flag yields empty")
}

// TestSprintPlanPath_UndefinedFlagPanics verifies sprintPlanPath asserts flag
// existence — an undefined "sprint-plan" flag is a programming error that must
// fail loudly rather than silently returning empty (mirrors boolFlag).
func TestSprintPlanPath_UndefinedFlagPanics(t *testing.T) {
	cmd := &cobra.Command{}
	require.Panics(t, func() {
		sprintPlanPath(cmd)
	})
}

// TestReviewCmd_ResumeAndForceMutuallyExclusive locks AC1b: passing both
// --resume and --force is a usage error (exit 2) regardless of a git repo,
// because the guard fires at the resume branch before any range resolution.
func TestReviewCmd_ResumeAndForceMutuallyExclusive(t *testing.T) {
	isolate(t)
	code, out := execCmdCapture(t, "review", "--resume", "latest", "--force")
	require.Equal(t, 2, code, "AC1b: --resume + --force is a usage error (exit 2)")
	require.Contains(t, out, "--resume and --force are mutually exclusive")
}

func TestOutputDirFromFlags_Unset(t *testing.T) {
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags(nil))
	dir, err := outputDirFromFlags(cmd)
	require.NoError(t, err)
	require.Equal(t, "", dir, "unset --output-dir must yield empty (default review dir)")
}

func TestOutputDirFromFlags_MutuallyExclusiveWithID(t *testing.T) {
	// AC: --output-dir and --id together are a usage error (exit 2).
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--output-dir", "/tmp/x", "--id", "y"}))
	_, err := outputDirFromFlags(cmd)
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
}

func TestOutputDirFromFlags_RelativeResolvedToAbs(t *testing.T) {
	// A relative --output-dir resolves against CWD at flag-parse time.
	isolate(t)
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--output-dir", "out/review"}))
	dir, err := outputDirFromFlags(cmd)
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(dir), "relative path must resolve to absolute, got %q", dir)
	cwd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(cwd, "out", "review"), dir)
}

func TestOutputDirFromFlags_EmptyValueIsUsageError(t *testing.T) {
	// An explicit empty --output-dir is a usage error, not a scaffold into CWD.
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--output-dir", ""}))
	_, err := outputDirFromFlags(cmd)
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
}

func TestOutputDirFromFlags_WhitespacePaddedResolvesTrimmed(t *testing.T) {
	// The validated value (TrimSpace) must equal the resolved absolute path;
	// a leading-space input must not produce a path with a literal space component.
	isolate(t)
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--output-dir", "  out"}))
	dir, err := outputDirFromFlags(cmd)
	require.NoError(t, err)
	cwd, _ := os.Getwd()
	require.Equal(t, filepath.Join(cwd, "out"), dir, "leading spaces must be trimmed before filepath.Abs")
}

func TestOutputDirFromFlags_SystemDirRejected(t *testing.T) {
	// Epic 4.3: --output-dir resolving to a system directory is rejected by the
	// input-validation layer (usage error, exit 2) before any review work — not
	// left to the filesystem to refuse mid-run.
	cmd := newReviewCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--output-dir", "/etc/atcr"}))
	_, err := outputDirFromFlags(cmd)
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, err.Error(), "must not reference system directories")
}

// TestReviewCmd_VerifyFlagsRegistered verifies the --verify chaining flags exist
// on reviewCmd with the documented defaults (AC 04-02).
func TestReviewCmd_VerifyFlagsRegistered(t *testing.T) {
	cmd := newReviewCmd()
	for _, name := range []string{"verify", "fresh", "thorough", "min-severity"} {
		require.NotNil(t, cmd.Flags().Lookup(name), "review must define --%s", name)
	}
	v, err := cmd.Flags().GetBool("verify")
	require.NoError(t, err)
	require.False(t, v, "--verify defaults to false")
}

// TestReviewCmd_VerifyInvalidMinSeverity verifies `review --verify` validates
// --min-severity before any review work, failing fast as a usage error (exit 2).
func TestReviewCmd_VerifyInvalidMinSeverity(t *testing.T) {
	isolate(t) // empty CWD: no git repo, but validation runs before range resolution
	code, out := execCmdCapture(t, "review", "--verify", "--min-severity", "BLOCKER")
	require.Equal(t, 2, code)
	require.Contains(t, out, "CRITICAL")
}

// TestReviewCmd_RequireVerifiedNeedsVerifyAndFailOn verifies `review
// --require-verified` is a usage error (exit 2) without both --verify and
// --fail-on: a strict gate with no verdicts would silently pass everything.
func TestReviewCmd_RequireVerifiedNeedsVerifyAndFailOn(t *testing.T) {
	isolate(t)
	// --require-verified alone (no --verify, no --fail-on) → exit 2.
	code, out := execCmdCapture(t, "review", "--require-verified")
	require.Equal(t, 2, code)
	require.Contains(t, out, "--require-verified requires --fail-on and --verify")
	// --require-verified --verify but no --fail-on → exit 2.
	code, _ = execCmdCapture(t, "review", "--require-verified", "--verify")
	require.Equal(t, 2, code)
}

// TestReviewCmd_RequireVerifiedAllowedWithDebate verifies the CLI guard no longer
// rejects --require-verified when --debate is set without --verify. A debate
// uphold/split writes verdict "confirmed" (promoted to VERIFIED), so debate alone
// genuinely produces verified findings — matching the MCP handleDebate, which
// requires only a threshold. The earlier guard made the CLI a usage error while the
// equivalent MCP call worked (a CLI-vs-MCP divergence).
func TestReviewCmd_RequireVerifiedAllowedWithDebate(t *testing.T) {
	isolate(t)
	// --require-verified --debate --fail-on HIGH must NOT fire the precondition
	// error (it will fail later for unrelated reasons in this bare workspace, but
	// not with the require-verified usage message).
	_, out := execCmdCapture(t, "review", "--require-verified", "--debate", "--fail-on", "HIGH")
	require.NotContains(t, out, "--require-verified requires",
		"--require-verified must be allowed with --debate alone (parity with MCP handleDebate)")

	// Still a usage error without a threshold: a strict gate with nothing to gate on.
	code, out2 := execCmdCapture(t, "review", "--require-verified", "--debate")
	require.Equal(t, 2, code)
	require.Contains(t, out2, "--require-verified requires")
}

// TestReviewCmd_SingleModelNeedsDebate verifies `review --single-model` without
// --debate is a usage error (exit 2): the flag only affects the debate stage's
// casting, so set alone it is silently a no-op with no feedback — mirroring the
// --require-verified guard.
func TestReviewCmd_SingleModelNeedsDebate(t *testing.T) {
	isolate(t)
	code, out := execCmdCapture(t, "review", "--single-model")
	require.Equal(t, 2, code)
	require.Contains(t, out, "--single-model requires --debate")

	// With --debate it is accepted (fails later for unrelated reasons in this bare
	// workspace, but not with the single-model usage message).
	_, out2 := execCmdCapture(t, "review", "--single-model", "--debate")
	require.NotContains(t, out2, "--single-model requires --debate")
}

// TestReviewCmd_AllRejectsAutoFix verifies `review --all --auto-fix` is a usage
// error (exit 2): a baseline scan resolves no diff range, so auto-fix has no base
// branch to open its fix PR against. Rejecting up front avoids running (and paying
// for) a full repository review and reconcile only to fail at the auto-fix step
// (Sprint 35.0 task 2.11.A finding).
func TestReviewCmd_AllRejectsAutoFix(t *testing.T) {
	isolate(t)
	code, out := execCmdCapture(t, "review", "--all", "--auto-fix")
	require.Equal(t, 2, code)
	require.Contains(t, out, "--all cannot be combined with --auto-fix")
}

// TestReviewCmd_DirRejectsAutoFix pins the baseline+auto-fix rejection wording
// for the --dir path: the message must name --dir (the flag the user actually
// passed), not --all (TD: the rejection was hardcoded to --all even though
// baseline := Changed("all") || Changed("dir")).
func TestReviewCmd_DirRejectsAutoFix(t *testing.T) {
	isolate(t)
	require.NoError(t, os.Mkdir("sub", 0o755))
	code, out := execCmdCapture(t, "review", "--dir", "sub", "--auto-fix")
	require.Equal(t, 2, code)
	require.Contains(t, out, "--dir cannot be combined with --auto-fix")
}

// TestBoolFlag_UndefinedFlagPanics verifies that boolFlag panics when called
// with an undefined flag name — a programming error that must fail loudly
// rather than silently returning false.
func TestBoolFlag_UndefinedFlagPanics(t *testing.T) {
	cmd := newReviewCmd()
	require.Panics(t, func() {
		boolFlag(cmd, "nonexistent-flag")
	})
}

// TestRunReview_ProjectConfigGateActivatedWithoutFlag reproduces the bug where
// runReview calls failOnThreshold (flag-only) instead of resolveGateThreshold
// (flag > project config > registry). A project with fail_on:HIGH must gate
// atcr review even without --fail-on, just as atcr reconcile does.
//
// Observable: --require-verified --verify with project fail_on:HIGH must NOT
// fire the precondition error ("--require-verified requires --fail-on and
// --verify"), because the config-supplied threshold satisfies the gate check.
// TestReviewCmd_InvalidConfigReportsAllErrors is the Epic 4.2 command-boundary
// acceptance test: `atcr review` with an invalid registry fails fast as a usage
// error (exit 2 — AC5) before any provider call or review-directory creation
// (AC7), and the message lists every validation fault at once (AC6), so the user
// fixes them in one edit (AC9 — fails fast with a clear error).
func TestReviewCmd_InvalidConfigReportsAllErrors(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	regDir := filepath.Join(home, ".config", "atcr")
	require.NoError(t, os.MkdirAll(regDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(regDir, "registry.yaml"), []byte(`timeout_secs: -1
payload_mode: bogus
providers:
  testprov:
    api_key_env: ATCR_TEST_REVIEW_KEY
agents:
  bruce:
    provider: testprov
    min_severity: BOGUS
`), 0o644))
	require.NoError(t, os.MkdirAll(".atcr", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "config.yaml"), []byte("agents: [bruce]\n"), 0o644))

	code, out := execCmdCapture(t, "review", "--base", "HEAD^")
	require.Equal(t, 2, code, "AC5: invalid config is a usage error (exit 2)")
	// AC6: all faults reported together, not one-at-a-time.
	assert.Contains(t, out, "timeout_secs", "AC3 fault must surface")
	assert.Contains(t, out, "payload_mode", "AC2 fault must surface")
	assert.Contains(t, out, "required field 'model'", "AC1 fault must surface")
	assert.Contains(t, out, "min_severity", "AC2/AC4 fault must surface")
	// AC7: validation must fail BEFORE any review directory is scaffolded. Exit 2
	// above only proves the run aborted; assert no filesystem side effect by
	// proving the managed reviews root was never created on the invalid path. A
	// future regression that validated late (after scaffolding) but still exited 2
	// would pass the checks above yet leave this directory behind.
	_, statErr := os.Stat(filepath.Join(".atcr", "reviews"))
	assert.True(t, os.IsNotExist(statErr),
		"AC7: no review output directory may be created on the invalid-config fail-fast path")
}

func TestRunReview_ProjectConfigGateActivatedWithoutFlag(t *testing.T) {
	isolate(t)
	require.NoError(t, os.MkdirAll(".atcr", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "config.yaml"),
		[]byte("fail_on: HIGH\n"), 0o644))

	_, out := execCmdCapture(t, "review", "--require-verified", "--verify")
	require.NotContains(t, out, "--require-verified requires --fail-on and --verify",
		"project config fail_on must satisfy --require-verified gate precondition without --fail-on flag")
}

// TestRunReview_SummaryPrintsOnAllAgentsFailed verifies the end-of-review metrics
// summary (Epic 4.4 AC3) is emitted even when every agent fails (exit 1, artifacts
// preserved) — the run an operator most needs the breakdown for. The agent points at
// an unreachable URL so the fan-out fails completely.
func TestRunReview_SummaryPrintsOnAllAgentsFailed(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t) // bruce -> http://127.0.0.1:1/v1, unreachable

	code, out := execCmdCapture(t, "review", "--base", "HEAD^")
	require.Equal(t, 1, code, "all agents failed -> exit 1")
	require.Contains(t, out, "Total elapsed:", "AC3 summary must print on the all-agents-failed path")
	require.Contains(t, out, "Agents: 0/", "summary reports zero successes when every agent failed")
}

// TestWriteAuditRecord_EmitsStderrWarningOnFailure verifies that a compliance-
// ledger write failure is surfaced on stderr in addition to the structured log,
// so a systematically failing audit trail cannot be missed in log-only output.
func TestWriteAuditRecord_EmitsStderrWarningOnFailure(t *testing.T) {
	var stderr bytes.Buffer
	dir := t.TempDir()
	// Make the audit path's parent directory read-only so Append cannot create
	// the ledger file, forcing a write failure without relying on platform specifics.
	badDir := filepath.Join(dir, "readonly")
	require.NoError(t, os.Mkdir(badDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(badDir, 0o755) })

	auditPath := filepath.Join(badDir, "audit.log.jsonl")
	n := writeAuditRecord(&stderr, context.Background(), auditPath, dir, time.Now(), 1, "base", "head")
	require.Equal(t, 0, n, "a failed audit write appends zero records")
	assert.Contains(t, stderr.String(), "warning: failed to append audit record:",
		"stderr must carry a visible warning when the audit ledger cannot be written")
}

// TestRunReview_AllAgentsFailedAppendsNoAudit pins the wiring contract documented
// in internal/audit/record.go: the audit hook sits after the all-agents-failed
// error guard, so a review where every agent failed (exit 1, artifacts preserved)
// stamps no compliance-ledger record. A future refactor that moved the hook above
// the guard — recording failed runs — would break this and must be a deliberate
// choice, not an accident.
func TestRunReview_AllAgentsFailedAppendsNoAudit(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t) // bruce -> unreachable URL, so every agent fails

	code, _ := execCmdCapture(t, "review", "--base", "HEAD^")
	require.Equal(t, 1, code, "all agents failed -> exit 1")

	recs, err := audit.Load(filepath.Join(".", ".atcr", "audit.log.jsonl"))
	require.NoError(t, err)
	require.Empty(t, recs, "an all-agents-failed review must append no audit record")
}

// TestReviewCmd_SyncCloud_MissingKey_FailFast covers AC 04-03: `review
// --sync-cloud` with an unset ATCR_API_KEY exits exitAuth (3) — and fails fast,
// before any review work, so the check needs no git range or roster.
//
// The explicit --cloud-endpoint is load-bearing (Epic 35.12): there is no default
// destination any more, and leaving it off would make the absent-destination
// refusal (exit 2) fire first, testing that instead of this test's actual subject.
// It points at a local httptest server rather than a public hostname: the only
// thing keeping this off the network was the incidental ordering of the key check
// ahead of the push, and the server turns that from unreached into provably
// not-reached.
func TestReviewCmd_SyncCloud_MissingKey_FailFast(t *testing.T) {
	isolate(t)
	t.Setenv("ATCR_API_KEY", "")
	srv, pushed := recordingCloudEndpoint(t)
	require.Equal(t, exitAuth, execCmd(t, "review", "--sync-cloud", "--cloud-endpoint", srv.URL))
	assert.Zero(t, atomic.LoadInt32(pushed), "a missing key must fail before any scorecard leaves the machine")
}

// recordingCloudEndpoint returns a hermetic --sync-cloud destination plus a
// counter of the pushes it received, so a test can assert that a run which must
// NOT push genuinely did not. Loopback http is deliberate and permitted:
// scorecard.ValidateCloudEndpoint exempts loopback hosts from the https-only rule
// precisely so tests need not hand a real hostname to a code path that carries an
// Authorization: Bearer header.
func recordingCloudEndpoint(t *testing.T) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// TestReviewCmd_SyncCloud_InvalidEndpoint_ExitsUsage covers AC 04-02 EC4: a
// non-URL --cloud-endpoint with --sync-cloud set is a usage error (2), before any
// request or review work.
func TestReviewCmd_SyncCloud_InvalidEndpoint_ExitsUsage(t *testing.T) {
	isolate(t)
	t.Setenv("ATCR_API_KEY", "valid-key")
	require.Equal(t, exitUsage, execCmd(t, "review", "--sync-cloud", "--cloud-endpoint", "not-a-url"))
}

// TestReviewCmd_SyncCloud_PushesAfterRunOnFailure is the 4.2.A MEDIUM regression:
// the review-path push is DEFERRED to run after the fan-out outcome is finalized.
// Even on an all-agents-failed review (exit 1, artifacts preserved), the push
// still fires (AC 04-02 EC2) with run_outcome="failure" (the gate-aware outcome),
// and a non-auth-successful (200) push preserves the run's exit code.
func TestReviewCmd_SyncCloud_PushesAfterRunOnFailure(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t)
	t.Setenv("ATCR_TEST_REVIEW_KEY", "k") // preflight passes; agents then fail on the unreachable URL

	got := false
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = true
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("ATCR_API_KEY", "valid-key")
	code := execCmd(t, "review", "--base", "HEAD^", "--sync-cloud", "--cloud-endpoint", srv.URL)
	require.Equal(t, 1, code, "all agents failed → exit 1; a successful push preserves it")
	require.True(t, got, "review --sync-cloud must push even when the run failed")
	require.Contains(t, string(body), `"run_outcome":"failure"`)
	// Privacy allowlist: CloudSyncRecord must never carry raw reviewer identities
	// or source file paths — those are hashed/omitted at the boundary.
	assert.NotContains(t, string(body), `"reviewer"`)
	assert.NotContains(t, string(body), `"file"`)
	assert.NotContains(t, string(body), `"path"`)
}

// TestReviewCmd_SyncCloud_AuthRejectionOverridesExit covers AC 04-04 on the
// review path: a 401 from the endpoint overrides the run's own exit code with
// exitAuth (3) — the push runs after the run, so bookkeeping is not skipped, but
// the auth failure wins the final code.
// TestReviewCmd_SyncCloud_WarnsWhenNoResult verifies that when --sync-cloud is
// enabled but the run exits before producing a result, the user sees a clear
// stderr notice instead of a silently skipped push.
func TestReviewCmd_SyncCloud_WarnsWhenNoResult(t *testing.T) {
	isolate(t)
	t.Setenv("ATCR_API_KEY", "valid-key")
	root := NewRootCmd()
	var stderr bytes.Buffer
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	// Explicit --cloud-endpoint (Epic 35.12): without it the absent-destination
	// refusal aborts in PreRunE and RunE never runs, so the notice under test
	// would never be emitted. A local httptest server rather than a public
	// hostname — this run carries a plausible ATCR_API_KEY through a code path
	// whose only protection against a real POST is that it produces no result.
	srv, pushed := recordingCloudEndpoint(t)
	root.SetArgs([]string{"review", "--sync-cloud", "--cloud-endpoint", srv.URL, "--require-verified"})
	_ = root.ExecuteContext(context.Background())
	require.Contains(t, stderr.String(), "--sync-cloud push skipped because the run did not produce a result")
	assert.Zero(t, atomic.LoadInt32(pushed), "a run with no result must push nothing, not merely warn about it")
}

func TestReviewCmd_SyncCloud_AuthRejectionOverridesExit(t *testing.T) {
	isolate(t)
	initGitRepoWithChange(t)
	writeReviewFixtureConfig(t)
	t.Setenv("ATCR_TEST_REVIEW_KEY", "k")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	t.Setenv("ATCR_API_KEY", "bad-key")
	require.Equal(t, exitAuth, execCmd(t, "review", "--base", "HEAD^", "--sync-cloud", "--cloud-endpoint", srv.URL))
}

// TestReviewHelpDocumentsPreviewPrecedence pins the --preview precedence
// documentation (TD cli/review.go:runReview): --preview short-circuits at
// the very top of runReview — above the --resume/--force mutual-exclusion check
// and the --auto-fix handling — so combining it with an action flag silently
// ignores that flag. The flag's own usage string lives in flags.go (shared with
// reconcile), so the precedence note must live in the review command's Long help
// text where a user reading `atcr review --help` will see it.
func TestReviewHelpDocumentsPreviewPrecedence(t *testing.T) {
	cmd := newReviewCmd()
	help := cmd.Long + "\n" + cmd.Example

	assert.Contains(t, help, "--preview", "review help must describe --preview")
	assert.Contains(t, help, "precedence", "review help must state that --preview takes precedence")
	for _, action := range []string{"--auto-fix", "--resume", "--force"} {
		assert.Contains(t, help, action, "review help must name the action flag %s that --preview ignores", action)
	}
	assert.Contains(t, help, "ignored", "review help must state the action flags are ignored when --preview is set")
}

// AC 05-01 Scenario 1 / Edge Case 2: `atcr review --fresh` documents BOTH its
// --verify meaning (preserved verbatim) and its new --all/--scope hash-skip-bypass
// meaning, on a single line.
func TestReviewFreshFlag_UsageDocumentsBothMeanings(t *testing.T) {
	usage := newReviewCmd().Flags().Lookup("fresh").Usage
	assert.Contains(t, usage, "with --verify: re-verify findings that already carry a verdict",
		"the preserved --verify clause must remain verbatim")
	assert.Contains(t, usage, "with --all/--scope:", "a new clause must name the baseline hash-skip bypass")
	assert.NotContains(t, usage, "\n", "the usage string must stay single-line (cobra flag-table style)")
}

// AC 05-01 Scenario 2: `--force`'s usage string is unchanged — no baseline-scan
// wording leaks into it (it is never a skip-bypass alias).
func TestReviewForceFlag_UsageUnchanged(t *testing.T) {
	const want = "overwrite an existing review directory, backing it up to <dir>.bak first (applies to --id and --output-dir collisions; mutually exclusive with --resume)"
	assert.Equal(t, want, newReviewCmd().Flags().Lookup("force").Usage)
}

// AC 05-01 Edge Case 1: --fresh is registered exactly once on `atcr review` (a
// duplicate cmd.Flags().Bool("fresh", ...) would panic at construction), and --fresh
// and --force are distinct flag instances.
func TestReviewFreshFlag_SingleRegistrationDistinctFromForce(t *testing.T) {
	assert.NotPanics(t, func() { _ = newReviewCmd() }, "duplicate --fresh registration would panic")
	cmd := newReviewCmd()
	fresh := cmd.Flags().Lookup("fresh")
	force := cmd.Flags().Lookup("force")
	require.NotNil(t, fresh)
	require.NotNil(t, force)
	assert.NotSame(t, fresh, force, "--fresh and --force must be distinct *pflag.Flag instances")
}

// `atcr verify --fresh` is the hidden deprecated alias of --reverify (epic 84.0 R1),
// a separate flag instance from review's --fresh.
func TestVerifyFreshFlag_DeprecatedAliasOfReverify(t *testing.T) {
	cmd := newVerifyCmd()
	verifyFresh := cmd.Flags().Lookup("fresh")
	require.NotNil(t, verifyFresh)
	assert.True(t, verifyFresh.Hidden, "verify --fresh is a hidden deprecated alias")
	assert.Contains(t, verifyFresh.Usage, "--reverify")
	require.NotNil(t, cmd.Flags().Lookup("reverify"))
	assert.False(t, cmd.Flags().Lookup("reverify").Hidden)
	assert.NotSame(t, verifyFresh, newReviewCmd().Flags().Lookup("fresh"),
		"review and verify --fresh are separate flag instances")
}

// TestRunReview_InvalidConsensusIgnoredWhenNoReconcile: the config-tier
// consensus value is consumed only by the one-shot in-process reconcile, so a
// plain `atcr review` (no --fail-on/--verify/--debate/--auto-fix) must not
// abort on a bad value — the setting cannot influence that run. A reconciling
// run must still fail fast on it, before any paid fan-out. (Errors are
// asserted on the ExecuteContext return value: the root command silences
// error output and main() does the printing.)
func TestRunReview_InvalidConsensusIgnoredWhenNoReconcile(t *testing.T) {
	isolate(t)
	writeProjectConfig(t, "consensus: bogus\n")

	exec := func(args ...string) error {
		root := NewRootCmd()
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		return root.ExecuteContext(context.Background())
	}

	// No reconcile-triggering flag: the run fails later for other reasons in
	// this bare fixture (no git range), but never with the consensus error.
	err := exec("review", "--base", "HEAD^")
	require.Error(t, err, "the bare fixture cannot complete a review")
	require.NotContains(t, err.Error(), "invalid consensus level",
		"a run that never reconciles must not be aborted by the consensus value")

	// A reconciling run (--verify) still fails fast on the bad value, before
	// any review work.
	err = exec("review", "--base", "HEAD^", "--verify")
	require.Error(t, err)
	require.Equal(t, 2, exitCode(err))
	require.Contains(t, err.Error(), "invalid consensus level",
		"a reconciling run must fail fast on the bad config-tier value")
}

// TestReviewCmd_LogsResolvedConsensusLevel is the one-shot-review half of the
// resolve-time consensus log that cli/reconcile.go already emits. The level can
// come from ~/.config/atcr/registry.yaml with nothing local naming it, and
// consensus_filtered == 0 cannot distinguish "off" from "strict with nothing to
// filter" — so a review that reconciles under a non-default level must say so.
// Logged at resolve time, not post-reconcile, so the record survives a run that
// fails after the level was resolved.
func TestReviewCmd_LogsResolvedConsensusLevel(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithWideChange(t)

	srv := perAgentMockProvider(t, map[string]string{
		"m-one": "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
	})
	liveReviewConfig(t, srv.URL, "one")
	appendProjectConfig(t, "consensus: off\n")

	// --fail-on is what routes the run into the one-shot reconcile block (the
	// only path that resolves a consensus level at all); CRITICAL keeps the
	// MEDIUM-only finding from tripping the gate, so exit stays 0.
	code, _, stderr := execCmdSplit(t, "review", "--base", "HEAD^", "--fail-on", "CRITICAL")
	require.Equal(t, 0, code, stderr)
	require.Contains(t, stderr, "consensus filter level resolved",
		"the one-shot review path must record the level it resolved")
	require.Contains(t, stderr, "off", "the log must name the level that was in effect")
}

// TestReviewCmd_LogsUnresolvedFiltered mirrors
// TestReviewCmd_LogsResolvedConsensusLevel for the Tier 4 content-resolution
// count: the one-shot reconcile block is the primary CI invocation, so it must
// surface unresolved_filtered the same way `atcr reconcile` does.
func TestReviewCmd_LogsUnresolvedFiltered(t *testing.T) {
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithWideChange(t)

	srv := perAgentMockProvider(t, map[string]string{
		"m-one": "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
	})
	liveReviewConfig(t, srv.URL, "one")

	code, _, stderr := execCmdSplit(t, "review", "--base", "HEAD^", "--fail-on", "CRITICAL")
	require.Equal(t, 0, code, stderr)
	require.Contains(t, stderr, "tier-4 content resolution",
		"the one-shot review path must surface the unresolved sidecar count")
	// Pinned to the exact value: this path runs against a real checked-out tree,
	// so the content check IS in force and its 0 count is a genuine clean result
	// — the one case a bare 0 is allowed to be read as such.
	require.Contains(t, stderr, "state=applied",
		"and the state that disambiguates a zero count, exactly as `atcr reconcile` does")
}

// TestRunReview_ResolvesSharedSettingsInOneLoad is the review half of the
// single-load contract. It is written as a differential rather than an absolute
// count because the roster load is a separate, legitimate consumer of the same
// user registry: the property under test is that entering the RECONCILING
// branch — the only branch that needs the consensus level — costs no ADDITIONAL
// user-registry load, because the gate and the consensus level come from one
// tier read. Resolving them independently makes the reconciling run pay one
// extra HTTP GET, and (since the tier is swallowed best-effort) lets the two
// settings land on different tiers within a single run.
func TestRunReview_ResolvesSharedSettingsInOneLoad(t *testing.T) {
	// countFetches runs one `atcr review` against a served user registry built
	// from the roster registry plus extra, returning how many times the registry
	// was fetched.
	countFetches := func(t *testing.T, extra string) int32 {
		t.Helper()
		isolate(t)
		t.Setenv(testReviewKeyEnv, "secret")
		initGitRepoWithWideChange(t)
		srv := perAgentMockProvider(t, map[string]string{
			"m-one": "MEDIUM|wide.go:10|possible nil deref on this path|Guard it|correctness|10|ev",
		})
		liveReviewConfig(t, srv.URL, "one")

		// The user registry IS the roster source here, so the served copy must be
		// the real one liveReviewConfig wrote, plus the settings under test.
		regDir := filepath.Join(os.Getenv("HOME"), ".config", "atcr")
		local, err := os.ReadFile(filepath.Join(regDir, "registry.yaml"))
		require.NoError(t, err)
		remote := string(local) + extra
		require.NoError(t, os.WriteFile(filepath.Join(regDir, "registry.yaml"), []byte(remote), 0o644))

		var fetches int32
		regSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&fetches, 1)
			_, _ = w.Write([]byte(remote))
		}))
		t.Cleanup(regSrv.Close)
		t.Setenv("ATCR_REGISTRY_URL", regSrv.URL+"/registry.yaml")

		require.Equal(t, 0, execCmd(t, "review", "--base", "HEAD^"))
		return atomic.LoadInt32(&fetches)
	}

	// Control: nothing configured, so the run never reaches the reconcile branch.
	var baseline int32
	t.Run("no gate configured", func(t *testing.T) { baseline = countFetches(t, "") })

	// A configured gate routes the same run into the one-shot reconcile, which
	// needs the consensus level too. That must come from the load the gate
	// already paid for.
	t.Run("configured gate reconciles", func(t *testing.T) {
		got := countFetches(t, "fail_on: CRITICAL\nconsensus: off\n")
		assert.Equal(t, baseline, got,
			"entering the reconciling branch must not cost an extra user-registry load")
	})
}

// --- Epic 36.0.1 T5: --preview-url ------------------------------------------

// TestValidatePreviewURL pins the --preview-url acceptance rule: https:// always,
// plaintext http:// only for a loopback host (localhost, 127.0.0.0/8, ::1), and
// nothing else. It shares the rule with --telemetry-endpoint.
func TestValidatePreviewURL(t *testing.T) {
	cases := []struct {
		url string
		ok  bool
	}{
		{"https://example.com", true},
		{"http://127.0.0.1:3000", true},
		{"http://localhost:5173", true},
		{"http://[::1]:8080", true},
		{"http://127.0.0.2:3000", true}, // all of 127.0.0.0/8 is loopback
		{"http://example.com", false},
		{"http://op:s3cret@example.com", false},
		{"http://localhost.evil.test", false},
		{"ftp://x", false},
		{"https://", false}, // empty host
		{"http://:8080", false},
		{"", false},
	}
	for _, tc := range cases {
		err := ValidatePreviewURL(tc.url)
		if tc.ok {
			assert.NoError(t, err, "ValidatePreviewURL(%q)", tc.url)
			continue
		}
		if assert.Error(t, err, "ValidatePreviewURL(%q)", tc.url) {
			assert.Contains(t, err.Error(), "--preview-url")
			assert.NotContains(t, err.Error(), "s3cret", "the error must never echo the rejected value")
		}
	}
}

// TestReviewCmd_PreviewURL_RejectsRemoteHTTP_ExitsUsage: a plaintext URL to a
// remote host is a usage error (exit 2) before any review work begins.
func TestReviewCmd_PreviewURL_RejectsRemoteHTTP_ExitsUsage(t *testing.T) {
	isolate(t)
	root := NewRootCmd()
	root.SetArgs([]string{"review", "--preview-url", "http://example.com"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	err := root.ExecuteContext(context.Background())
	require.Equal(t, exitUsage, exitCode(err))
	assert.ErrorContains(t, err, "--preview-url must use https://")
}

// --- Epic 135 T3 (row bd204cf0ee0067a6): the auto-fix usage line on every exit
// after PrepareReview ---------------------------------------------------------

// autoFixUsageLines are the stdout lines that report a run's token usage: the
// usage line itself or the line saying it is unavailable.
func autoFixUsageLines(stdout string) []string {
	var got []string
	for _, l := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(l, webhook.AutoFixUsagePrefix) || strings.HasPrefix(l, "auto-fix: token usage unavailable") {
			got = append(got, l)
		}
	}
	return got
}

// requireUsageLineLast asserts stdout reports usage exactly once and that the
// report is its last line, returning that line.
func requireUsageLineLast(t *testing.T, stdout string) string {
	t.Helper()
	got := autoFixUsageLines(stdout)
	require.Len(t, got, 1, "exactly one usage report, got:\n%s", stdout)
	require.Equal(t, got[0], lastLine(stdout), "the usage report must end the output:\n%s", stdout)
	return got[0]
}

// runReviewAutoFixSplit is runReviewAutoFix against the provider at srvURL with
// stdout and stderr kept apart, so a test can read stdout's last line.
func runReviewAutoFixSplit(t *testing.T, srvURL string, extra ...string) (int, string, string) {
	t.Helper()
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	liveReviewConfig(t, srvURL, "solo")
	appendProjectConfig(t, "consensus: off\nauto_fix:\n  validate_command: [\"true\"]\n")

	oldResolve := resolveHeadSHAFn
	resolveHeadSHAFn = func(context.Context, string) (string, error) { return "deadbeef", nil }
	t.Cleanup(func() { resolveHeadSHAFn = oldResolve })
	oldClient := newAutoFixGitHubFn
	newAutoFixGitHubFn = func(string, string) autoFixGitHub { return &fakeGitHub{} }
	t.Cleanup(func() { newAutoFixGitHubFn = oldClient })

	args := append([]string{"review", "--base", "HEAD^", "--fail-on", "LOW",
		"--auto-fix", "--auto-fix-base", "main", "--no-sandbox", "--repo", "o/r", "--token", "tok"}, extra...)
	return execCmdSplit(t, args...)
}

// usageProvider is a live mock provider that reports 10 prompt and 5
// completion tokens per call, so the solo reviewer's usage line is nonzero.
func usageProvider(t *testing.T) *httptest.Server {
	return perAgentMockProviderWithUsage(t, map[string]string{"m-solo": "HIGH|a.txt:2|wrong word|fix it|correctness|5|two"})
}

const soloUsageLine = "atcr-auto-fix-usage: tokens_in=10 tokens_out=5 scope=review-fanout not_counted=verify,debate,reconcile"

// A successful auto-fix run prints the usage line once, last: orchestrateAutoFix
// no longer prints its own, so the run never reports usage twice.
func TestReviewAutoFix_UsageLineOnceOnSuccess(t *testing.T) {
	code, stdout, stderr := runReviewAutoFixSplit(t, usageProvider(t).URL)
	require.Equal(t, 0, code, stdout+stderr)
	require.Equal(t, soloUsageLine, requireUsageLineLast(t, stdout))
}

// A --verify failure after the fan-out spent its tokens still ends the output
// with the usage line.
func TestReviewAutoFix_UsageLineOnVerifyFailure(t *testing.T) {
	orig := verifyRun
	called := false
	verifyRun = func(context.Context, string, string, *registry.Registry, verify.Options) (verify.Result, error) {
		called = true
		return verify.Result{}, errors.New("skeptic exploded")
	}
	t.Cleanup(func() { verifyRun = orig })

	code, stdout, stderr := runReviewAutoFixSplit(t, usageProvider(t).URL, "--verify")
	require.True(t, called, "the verify stage ran")
	require.NotEqual(t, 0, code, stdout+stderr)
	require.NotContains(t, stdout, "auto-fix:", "the auto-fix stage never ran")
	require.Equal(t, soloUsageLine, requireUsageLineLast(t, stdout))
}

// A --debate failure after the fan-out still ends the output with the usage line.
func TestReviewAutoFix_UsageLineOnDebateFailure(t *testing.T) {
	orig := debateRun
	called := false
	debateRun = func(context.Context, string, string, *registry.Registry, debate.Options) (debate.Result, error) {
		called = true
		return debate.Result{}, errors.New("debate exploded")
	}
	t.Cleanup(func() { debateRun = orig })

	code, stdout, stderr := runReviewAutoFixSplit(t, usageProvider(t).URL, "--debate")
	require.True(t, called, "the debate stage ran")
	require.NotEqual(t, 0, code, stdout+stderr)
	require.NotContains(t, stdout, "auto-fix:", "the auto-fix stage never ran")
	require.Equal(t, soloUsageLine, requireUsageLineLast(t, stdout))
}

// A fan-out in which every agent fails exits before reconcile; the review dir
// exists, so the output still ends with a usage report (the failed agents'
// zero usage, or the unavailable line if the summary records none).
func TestReviewAutoFix_UsageLineOnFanoutFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		http.Error(w, "bad request", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	code, stdout, stderr := runReviewAutoFixSplit(t, srv.URL)
	require.NotEqual(t, 0, code, stdout+stderr)
	require.Contains(t, stdout, "0/1 agents succeeded")
	requireUsageLineLast(t, stdout)
}

// A failure before PrepareReview creates the review directory cannot report
// usage: there is no pool summary to read and no review tokens were spent, so
// no usage report is printed at all.
func TestReviewAutoFix_NoUsageLineBeforeReviewDirExists(t *testing.T) {
	code, stdout, stderr := runReviewAutoFixSplit(t, usageProvider(t).URL, "--base", "no-such-ref")
	require.Equal(t, 2, code, stdout+stderr)
	require.Empty(t, autoFixUsageLines(stdout+stderr), "no review dir, so no usage report:\n%s", stdout+stderr)
}

// runReviewAutoFixExit runs the auto-fix stage and then the usage report
// exactly as runReview's last two steps do (orchestrateAutoFix, then the
// deferred writeAutoFixUsage), asserting the stage printed no usage report of
// its own. The cases below moved here from TestOrchestrateAutoFix_UsageLine*
// when the usage line left orchestrateAutoFix (epic 135 T3).
func runReviewAutoFixExit(t *testing.T, buf *strings.Builder, reviewDir, threshold, baseBranch string) error {
	t.Helper()
	err := orchestrateAutoFix(context.Background(), buf, autoFixBackend{applyTarget: t.TempDir()}, reviewDir, threshold, baseBranch)
	require.Empty(t, autoFixUsageLines(buf.String()), "orchestrateAutoFix must not print the usage line itself")
	writeAutoFixUsage(buf, reviewDir)
	return err
}

// writeAgentUsage writes <reviewDir>/sources/pool/summary.json with the given
// agents' statuses, the file fanout.ReadPoolSummary reads.
func writeAgentUsage(t *testing.T, reviewDir string, agents []fanout.AgentStatus) {
	t.Helper()
	pool := filepath.Join(reviewDir, "sources", "pool")
	require.NoError(t, os.MkdirAll(pool, 0o755))
	data, err := json.Marshal(fanout.PoolSummary{Agents: agents, Total: len(agents), Succeeded: len(agents)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(pool, "summary.json"), data, 0o644))
}

// lastLine is the final non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return lines[len(lines)-1]
}

// TestReviewAutoFixExit_UsageLineSumsPoolTokens: the run's last output line is
// the usage line, carrying the review fan-out agents' summed tokens and naming
// the stages it does not count.
func TestReviewAutoFixExit_UsageLineSumsPoolTokens(t *testing.T) {
	isolate(t)
	id := verifyFixture(t, "usage", []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "x", Confidence: "MEDIUM", Fix: ""},
	})
	reviewDir := filepath.Join(".atcr", "reviews", id)
	writeAgentUsage(t, reviewDir, []fanout.AgentStatus{
		{Agent: "bruce", TokensIn: 1200, TokensOut: 300},
		{Agent: "greta", TokensIn: 800, TokensOut: 45},
		{Agent: "failed"},
	})
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "main")
	require.NoError(t, err)
	require.Equal(t,
		"atcr-auto-fix-usage: tokens_in=2000 tokens_out=345 scope=review-fanout not_counted=verify,debate,reconcile",
		lastLine(buf.String()))
}

// TestReviewAutoFixExit_UsageLineZero: a run whose agents report no usage still
// prints the usage line, with zeros.
func TestReviewAutoFixExit_UsageLineZero(t *testing.T) {
	isolate(t)
	id := verifyFixture(t, "nousage", []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "x", Confidence: "MEDIUM", Fix: ""},
	})
	reviewDir := filepath.Join(".atcr", "reviews", id)
	writeAgentUsage(t, reviewDir, []fanout.AgentStatus{{Agent: "bruce"}})
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "main")
	require.NoError(t, err)
	require.Equal(t,
		"atcr-auto-fix-usage: tokens_in=0 tokens_out=0 scope=review-fanout not_counted=verify,debate,reconcile",
		lastLine(buf.String()))
}

// TestReviewAutoFixExit_UsageLineOnError: a run that fails still spent its
// review tokens, so the usage line is printed before the error is returned.
func TestReviewAutoFixExit_UsageLineOnError(t *testing.T) {
	isolate(t)
	reviewDir := t.TempDir()
	writeAgentUsage(t, reviewDir, []fanout.AgentStatus{{Agent: "bruce", TokensIn: 7, TokensOut: 3}})
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "")
	require.Error(t, err)
	require.Equal(t,
		"atcr-auto-fix-usage: tokens_in=7 tokens_out=3 scope=review-fanout not_counted=verify,debate,reconcile",
		lastLine(buf.String()))
}

// TestReviewAutoFixExit_UsageLineNoSummary: a review dir with no pool summary
// says the usage is unavailable and prints no usage line, so the webhook runner
// reports the job as unaccounted (ErrAutoFixNoUsage) instead of charging zero.
func TestReviewAutoFixExit_UsageLineNoSummary(t *testing.T) {
	isolate(t)
	id := verifyFixture(t, "nosummary", []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "x", Confidence: "MEDIUM", Fix: ""},
	})
	reviewDir := filepath.Join(".atcr", "reviews", id)
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "main")
	require.NoError(t, err)
	require.Contains(t, lastLine(buf.String()), "auto-fix: token usage unavailable")
	require.NotContains(t, buf.String(), webhook.AutoFixUsagePrefix)
}

// TestReviewAutoFixExit_UsageLineUnreadableSummary: a pool summary that exists
// but cannot be parsed is unavailable usage too, never a zero usage line.
func TestReviewAutoFixExit_UsageLineUnreadableSummary(t *testing.T) {
	isolate(t)
	reviewDir := t.TempDir()
	pool := filepath.Join(reviewDir, "sources", "pool")
	require.NoError(t, os.MkdirAll(pool, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pool, "summary.json"), []byte("{not json"), 0o644))
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "")
	require.Error(t, err)
	require.Contains(t, lastLine(buf.String()), "auto-fix: token usage unavailable")
	require.NotContains(t, buf.String(), webhook.AutoFixUsagePrefix)
}

// writeRawPoolSummary writes <reviewDir>/sources/pool/summary.json verbatim,
// for summaries writeAgentUsage cannot express (an empty object, a failure
// marker with no roster).
func writeRawPoolSummary(t *testing.T, reviewDir string, data []byte) {
	t.Helper()
	pool := filepath.Join(reviewDir, "sources", "pool")
	require.NoError(t, os.MkdirAll(pool, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(pool, "summary.json"), data, 0o644))
}

// TestReviewAutoFixExit_UsageLineEmptySummary: a `{}` summary parses but lists
// no agents, so it records no usage — it must be reported as unavailable, never
// as a zero usage line the webhook runner would charge as a free run
// (row f0ad465f0fd4883b).
func TestReviewAutoFixExit_UsageLineEmptySummary(t *testing.T) {
	isolate(t)
	id := verifyFixture(t, "emptysummary", []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "x", Confidence: "MEDIUM", Fix: ""},
	})
	reviewDir := filepath.Join(".atcr", "reviews", id)
	writeRawPoolSummary(t, reviewDir, []byte("{}"))
	var buf strings.Builder
	err := runReviewAutoFixExit(t, &buf, reviewDir, "", "main")
	require.NoError(t, err)
	require.Contains(t, lastLine(buf.String()), "auto-fix: token usage unavailable")
	require.NotContains(t, buf.String(), webhook.AutoFixUsagePrefix)
}

// TestReviewAutoFixExit_UsageLineFailureMarker: a summary carrying
// FailureMarker is writeFailureSummary's best-effort record of a write-phase
// fault — its per-agent token data never reached disk. It must be reported as
// unavailable usage, not summed into a zero (or partial) usage line
// (row f0ad465f0fd4883b).
func TestReviewAutoFixExit_UsageLineFailureMarker(t *testing.T) {
	isolate(t)
	id := verifyFixture(t, "failuremarker", []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "x", Confidence: "MEDIUM", Fix: ""},
	})
	reviewDir := filepath.Join(".atcr", "reviews", id)
	// The shape writeFailureSummary produces: tallies and the marker, no roster.
	data, err := json.Marshal(fanout.PoolSummary{Total: 2, Failed: 2, FailureMarker: true})
	require.NoError(t, err)
	writeRawPoolSummary(t, reviewDir, data)
	var buf strings.Builder
	err = runReviewAutoFixExit(t, &buf, reviewDir, "", "main")
	require.NoError(t, err)
	require.Contains(t, lastLine(buf.String()), "auto-fix: token usage unavailable")
	require.NotContains(t, buf.String(), webhook.AutoFixUsagePrefix)
}

// TestReviewAutoFixExit_UsageLineFailureMarkerWithAgents: the marker wins even
// if a roster with tokens somehow accompanies it — the record is untrustworthy
// by construction, so no usage line may be derived from it.
func TestReviewAutoFixExit_UsageLineFailureMarkerWithAgents(t *testing.T) {
	isolate(t)
	reviewDir := t.TempDir()
	data, err := json.Marshal(fanout.PoolSummary{
		Agents:        []fanout.AgentStatus{{Agent: "bruce", TokensIn: 100, TokensOut: 20}},
		Total:         1,
		FailureMarker: true,
	})
	require.NoError(t, err)
	writeRawPoolSummary(t, reviewDir, data)
	var buf strings.Builder
	err = runReviewAutoFixExit(t, &buf, reviewDir, "", "")
	require.Error(t, err) // no reconciled findings in a bare dir; usage is still the last line
	require.Contains(t, lastLine(buf.String()), "auto-fix: token usage unavailable")
	require.NotContains(t, buf.String(), webhook.AutoFixUsagePrefix)
}

// --fields is validated before the --dry-run short-circuit (row
// 5878ae24da254830): a typo exits 2 with the --fields error on a dry run too,
// instead of being caught only on a real review.
func TestReviewDryRun_ValidatesFields(t *testing.T) {
	isolate(t)

	_, _, code, err := runRootPreview(t, "review", "--dry-run", "--axi", "--fields", "bogus")
	require.Equal(t, 2, code, "an unknown --fields name must be a usage error under --dry-run")
	assert.Contains(t, errText(err), `unknown field "bogus" in --fields`)

	_, _, code, err = runRootPreview(t, "review", "--dry-run", "--fields", "bogus")
	require.Equal(t, 2, code, "--fields off standard AXI must be refused under --dry-run")
	assert.Contains(t, errText(err), "--fields applies only to standard AXI output")
}

// A valid --fields does not change the --dry-run render: the preview is the
// same bytes with or without it.
func TestReviewDryRun_ValidFieldsUnchanged(t *testing.T) {
	isolate(t)
	seedQualityRecord(t, "bruce", "claude-sonnet-4-6", "wontfix", "a.go")

	plain, _, code, err := runRootPreview(t, "review", "--dry-run", "--axi")
	require.NoError(t, err)
	require.Equal(t, 0, code)
	withFields, _, code, err := runRootPreview(t, "review", "--dry-run", "--axi", "--fields", "all")
	require.NoError(t, err)
	require.Equal(t, 0, code)
	assert.Equal(t, plain, withFields, "a valid --fields must leave the --dry-run render unchanged")
}
