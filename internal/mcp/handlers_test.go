package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samestrin/atcr/internal/benchmark"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/gitexec"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/scorecard"
	reclib "github.com/samestrin/atcr/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReviewHandler_AttachesReviewIDToFanoutContext verifies the MCP review path
// seeds the detached fan-out context with the server logger tagged by review_id,
// so AC9 (every review log line carries review_id) holds under `atcr serve`,
// matching the CLI path. Phase 4 fan-out reads this logger via log.FromContext.
func TestReviewHandler_AttachesReviewIDToFanoutContext(t *testing.T) {
	var buf bytes.Buffer
	logger, err := log.New("info", "text", &buf)
	require.NoError(t, err)
	e := &engine{log: logger}

	ctx := e.reviewContext(context.Background(), "2026-06-17_rid")
	log.FromContext(ctx).Info("fan-out line")

	assert.Contains(t, buf.String(), "review_id=2026-06-17_rid",
		"the detached fan-out context must carry the server logger tagged with review_id")
}

// TestReviewContext_RedactsSecretsAndPaths verifies the serve-mode fan-out
// context enforces sink-level redaction (AC5 secret scrub, AC6 path
// relativization) even with the default root ".", which reviewContext resolves
// to an absolute path so paths under it relativize.
func TestReviewContext_RedactsSecretsAndPaths(t *testing.T) {
	var buf bytes.Buffer
	logger, err := log.New("info", "text", &buf)
	require.NoError(t, err)
	e := &engine{log: logger, root: "."} // serve-mode default root

	ctx := e.reviewContext(context.Background(), "rid-1")

	cwd, err := filepath.Abs(".")
	require.NoError(t, err)
	abs := filepath.Join(cwd, "internal", "secret.go")
	log.FromContext(ctx).Info("loaded "+abs, "key", "sk-leakedvalue123")

	out := buf.String()
	assert.Contains(t, out, "review_id=rid-1")
	assert.NotContains(t, out, "sk-leakedvalue123", "secret must be redacted at the sink (AC5)")
	assert.NotContains(t, out, cwd+string(filepath.Separator), "absolute root must be relativized (AC6)")
	assert.Contains(t, out, filepath.Join("internal", "secret.go"), "path must render relative to root")
}

// TestReviewContext_ScrubsConfiguredNonSkKey is the serve-mode half of epic 4.9
// AC2: a non-sk-/non-Bearer-shaped provider key (Google AIzaSy…) resolved from
// the prepared review's slots and threaded into reviewContext is scrubbed at the
// sink. Before 4.9 reviewContext passed no secrets to NewRedactor, so this key —
// lacking the sk-/Bearer token shapes — would leak verbatim in serve-mode logs.
func TestReviewContext_ScrubsConfiguredNonSkKey(t *testing.T) {
	const key = "AIzaSyServeModeNonSkKeyValue1234567890"
	t.Setenv("ATCR_MCP_REDACT_KEY", key)

	var buf bytes.Buffer
	logger, err := log.New("info", "json", &buf)
	require.NoError(t, err)
	e := &engine{log: logger, root: "."}

	prep := &fanout.PreparedReview{
		ID:    "2026-06-20_serve",
		Slots: []fanout.Slot{{Primary: fanout.Agent{Invocation: llmclient.Invocation{APIKeyEnv: "ATCR_MCP_REDACT_KEY"}}}},
	}
	secrets, _ := prep.SecretValues()
	ctx := e.reviewContext(context.Background(), prep.ID, secrets...)
	log.FromContext(ctx).Info("provider rejected request", "header", "x-goog-api-key: "+key)

	out := buf.String()
	assert.Contains(t, out, "2026-06-20_serve", "review_id must stay greppable (AC9)")
	assert.NotContains(t, out, key, "AC2: a configured non-sk provider key must be scrubbed in serve-mode logs")
	assert.Contains(t, out, "[redacted]", "AC2: the scrubbed key must be replaced with the redaction marker")
}

// gitRepo creates a temp git repo with a base and head commit, returning the
// repo dir and the two full SHAs.
func gitRepo(t *testing.T) (dir, base, head string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
		cmd := gitexec.FixtureCommandContext(context.Background(), dir, args...)
		cmd.Env = append(cmd.Env,
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=test@example.invalid")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "commit.gpgsign", "false")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "auth.go"), []byte("package main\n\nfunc a() {}\n"), 0o644))
	run("add", ".")
	run("commit", "-q", "-m", "base")
	base = run("rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "auth.go"), []byte("package main\n\nfunc a() { b() }\n\nfunc b() {}\n"), 0o644))
	run("add", ".")
	run("commit", "-q", "-m", "head")
	head = run("rev-parse", "HEAD")
	return dir, base, head
}

// writeReviewConfig redirects HOME to a temp dir and writes a registry (one
// provider, two agents) plus a project config rostering them, so
// fanout.LoadReviewConfig resolves a valid two-agent roster hermetically.
func writeReviewConfig(t *testing.T, root string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	regDir := filepath.Join(home, ".config", "atcr")
	require.NoError(t, os.MkdirAll(regDir, 0o755))
	regYAML := `providers:
  p:
    api_key_env: ATCR_TEST_KEY
    base_url: https://example.invalid/v1
agents:
  greta:
    provider: p
    model: m-greta
  kai:
    provider: p
    model: m-kai
`
	require.NoError(t, os.WriteFile(filepath.Join(regDir, "registry.yaml"), []byte(regYAML), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"),
		[]byte("agents:\n  - greta\n  - kai\npayload_mode: diff\n"), 0o644))
}

// validFindings is a fakeCompleter response in v1 model-output form (7 cols;
// the engine stamps REVIEWER), so a review produces one CRITICAL finding.
const validFindings = "CRITICAL|auth.go:3|Unchecked call to b()|Add a guard|security|15|b() unchecked"

// writeFindingsFile writes a v1 per-source findings.txt at path.
func writeFindingsFile(t *testing.T, path string, rows ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	body := "# atcr-findings/v1\n" + strings.Join(rows, "\n") + "\n"
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

// reviewFixture builds a review directory with a host source and a pool-agent
// source that both report the same CRITICAL finding (so reconcile merges them to
// HIGH confidence), a manifest, a pool summary, and the .atcr/latest pointer.
// Returns the review id.
func reviewFixture(t *testing.T, root string) string {
	t.Helper()
	id := "2026-06-10_fix"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "host", "findings.txt"),
		"CRITICAL|auth.go:3|Unchecked call to b()|Guard the call|security|15|b() unchecked|host")
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"CRITICAL|auth.go:3|Unchecked call to b|Add a guard|security|15|b() unchecked|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":1}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	return id
}

// inProgressFixture builds a review whose fan-out is still running: manifest
// and a host source exist, but the pool summary.json (the completion signal)
// has not been written. Returns the review id.
func inProgressFixture(t *testing.T, root string) string {
	t.Helper()
	id := "2026-06-10_running"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "host", "findings.txt"),
		"CRITICAL|auth.go:3|Unchecked call to b()|Guard the call|security|15|b() unchecked|host")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	return id
}

// pollStatus polls atcr_status until the review leaves the in_progress state
// (the background fan-out writes summary.json on completion).
func pollStatus(t *testing.T, cs *mcpsdk.ClientSession, id string) StatusResult {
	t.Helper()
	for i := 0; i < 400; i++ {
		st := callOK[StatusResult](t, cs, ToolStatus, map[string]any{"id_or_path": id})
		if st.Status != fanout.RunInProgress {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("review %s did not complete", id)
	return StatusResult{}
}

// --- atcr_review ---------------------------------------------------------

func TestReviewHandler_ExplicitBaseHead(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)
	cs := connectTest(t, root, fakeCompleter{resp: validFindings})

	out := callOK[ReviewResult](t, cs, ToolReview, map[string]any{"base": base, "head": head})
	assert.Equal(t, runningStatus, out.Status)
	assert.Equal(t, 2, out.AgentCount)
	assert.NotEmpty(t, out.ReviewID)
	assert.DirExists(t, out.ReviewPath)

	// Fan-out runs in the background; poll status until it completes.
	st := pollStatus(t, cs, out.ReviewID)
	assert.Equal(t, fanout.RunCompleted, st.Status)
	assert.FileExists(t, filepath.Join(out.ReviewPath, "sources", "pool", "raw", "agent", "greta", "findings.txt"))
}

// TestReviewHandler_ExplicitIDCollisionUsesFlagNeutralMessage verifies that when
// an MCP client re-sends atcr_review with an explicit id whose review directory
// already exists, the collision error does NOT name the CLI-only --resume/--force
// flags (MCP clients have none) but still names the id so the client can recover.
func TestReviewHandler_ExplicitIDCollisionUsesFlagNeutralMessage(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)
	_, eng, err := buildServer(root, fakeCompleter{resp: validFindings}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { eng.drain(2 * time.Second) })

	const id = "fixed-id"
	_, res, err := eng.handleReview(context.Background(), nil, ReviewArgs{Base: base, Head: head, ID: id})
	require.NoError(t, err)
	require.Equal(t, runningStatus, res.Status)

	// Second call with the same explicit id collides at ScaffoldReviewDir.
	_, _, err = eng.handleReview(context.Background(), nil, ReviewArgs{Base: base, Head: head, ID: id})
	require.Error(t, err)
	assert.Contains(t, err.Error(), id, "collision error must name the id so the client can recover")
	assert.NotContains(t, err.Error(), "--resume", "MCP error must not name CLI-only flags")
	assert.NotContains(t, err.Error(), "--force", "MCP error must not name CLI-only flags")
}

func TestReviewHandler_NoGitRepo(t *testing.T) {
	cs := connectTest(t, t.TempDir(), fakeCompleter{})
	msg := callErr(t, cs, ToolReview, map[string]any{})
	assert.Contains(t, msg, "not a git repository")
}

// TestReviewHandler_EmptyRangeErrors verifies an empty range is rejected before
// any scaffolding/fan-out (it must NOT silently scaffold a no-op review).
func TestReviewHandler_EmptyRangeErrors(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, _, head := gitRepo(t)
	writeReviewConfig(t, root)
	cs := connectTest(t, root, fakeCompleter{resp: validFindings})
	msg := callErr(t, cs, ToolReview, map[string]any{"base": head, "head": head})
	assert.Contains(t, msg, "nothing to review")
	assert.NoDirExists(t, filepath.Join(root, ".atcr", "reviews"), "no review dir for an empty range")
}

// TestReviewHandler_MergeCommitWithBaseHeadRejected verifies the argument
// combination the CLI forbids in validateRangeFlags is also rejected at the MCP
// layer instead of silently ignoring merge_commit (explicit base/head wins in
// gitrange.Resolve), and that the error speaks json field names, not CLI flags.
func TestReviewHandler_MergeCommitWithBaseHeadRejected(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)
	cs := connectTest(t, root, fakeCompleter{resp: validFindings})
	msg := callErr(t, cs, ToolReview, map[string]any{"base": base, "head": head, "merge_commit": head})
	assert.Contains(t, msg, "merge_commit")
	assert.NotContains(t, msg, "--base", "error must use json field names, not CLI flags")
	assert.NoDirExists(t, filepath.Join(root, ".atcr", "reviews"), "no review dir for rejected args")
}

// isolateUserConfig redirects HOME/XDG so file-tier config probes (the
// user-global registry) never read the developer's real ~/.config/atcr.
func isolateUserConfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

// --- atcr_reconcile ------------------------------------------------------

func TestReconcileHandler_LatestMergesToHighConfidence(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})
	assert.True(t, out.Pass, "no fail_on threshold means pass")
	assert.Equal(t, 1, out.TotalFindings, "the two CRITICAL findings merge into one")
}

// TestReconcileHandler_ScorecardDiagnosticRoutesToInjectedDiag locks Epic 3.4
// AC4: handleReconcile must pass the engine's diagnostics sink (engine.diag) into
// EmitOpts.Diag, not the process-global os.Stderr. Forcing a scorecard
// write-failure — the resolved store path is a regular file, so Append's
// MkdirAll(dir) fails — makes Emit write its "scorecard: write
// failed" diagnostic; with the writer wired, that diagnostic lands in the
// injected buffer. A regression passing os.Stderr (or nil) routes it to the real
// stderr and fails this test. The scorecard failure is best-effort, so it must
// NOT fail the reconcile. The write-failure is induced cross-platform: Go's
// os.MkdirAll returns ENOTDIR on any OS when a regular file occupies the target
// path, and the test asserts only the diagnostic + exit 0, never the errno (cf.
// store.go TD-004 for the genuinely POSIX-specific O_APPEND append caveat).
func TestReconcileHandler_ScorecardDiagnosticRoutesToInjectedDiag(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root)

	storeDir, err := scorecard.DefaultDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(storeDir), 0o755))
	require.NoError(t, os.WriteFile(storeDir, []byte("x"), 0o600))

	var buf bytes.Buffer
	e := &engine{root: root, diag: &buf}
	_, _, err = e.handleReconcile(context.Background(), nil, ReconcileArgs{})
	require.NoError(t, err, "a best-effort scorecard failure must not fail the reconcile")
	require.Contains(t, buf.String(), scorecard.MsgWriteFailed,
		"handleReconcile must wire engine.diag into EmitOpts.Diag")
}

func TestReconcileHandler_FailOnGate(t *testing.T) {
	isolateUserConfig(t) // a successful reconcile now emits a scorecard; keep it out of real ~/.config
	root := t.TempDir()
	reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{"fail_on": "HIGH"})
	assert.False(t, out.Pass, "a surviving CRITICAL fails a HIGH gate")
	require.NotEmpty(t, out.Findings, "failing findings are returned inline")
	assert.Equal(t, "CRITICAL", out.Findings[0].Severity)
}

// TestReconcileHandler_ProjectConfigFailOnGatesByDefault verifies the MCP
// layer honors the same file-tier gate precedence as the CLI: with no explicit
// fail_on argument, a project config fail_on gates the reconcile instead of
// silently reporting pass=true.
func TestReconcileHandler_ProjectConfigFailOnGatesByDefault(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root) // one CRITICAL finding
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"),
		[]byte("agents:\n  - greta\nfail_on: HIGH\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})
	assert.False(t, out.Pass, "project-config fail_on must gate through MCP like the CLI")
	assert.Equal(t, "HIGH", out.FailOn)
	require.NotEmpty(t, out.Findings, "failing findings are returned inline")
}

func TestReconcileHandler_InvalidFailOn(t *testing.T) {
	root := t.TempDir()
	reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReconcile, map[string]any{"fail_on": "SEVERE"})
	assert.Contains(t, msg, "invalid severity")
}

// TestReconcileHandler_InProgressRejected verifies reconciling a review whose
// fan-out has not finished (summary.json absent) is rejected before any
// reconcile work, instead of silently emitting a verdict from a partial agent
// set or the misleading "no agent results found" error.
func TestReconcileHandler_InProgressRejected(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	id := inProgressFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReconcile, map[string]any{})
	assert.Contains(t, msg, "still in_progress")
	assert.NoDirExists(t, filepath.Join(root, ".atcr", "reviews", id, "reconciled"),
		"an in-progress review must not get reconciled artifacts")
}

// TestReconcileHandler_PreCancelledContext verifies the handler passes its ctx
// through to RunReconcile instead of discarding it: a pre-cancelled context
// aborts the reconcile pipeline (risk profile: handlers honor ctx cancellation).
func TestReconcileHandler_PreCancelledContext(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root)
	e := &engine{root: root}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := e.handleReconcile(ctx, nil, ReconcileArgs{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestReconcileHandler_NoResults(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	id := "2026-06-10_empty"
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr", "reviews", id, "sources"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReconcile, map[string]any{})
	assert.Contains(t, msg, "no agent results found")
	assert.NoDirExists(t, filepath.Join(root, ".atcr", "reviews", id, "reconciled"),
		"fail-before-emit: an empty review must not get reconciled artifacts as a side effect")
}

// trustPanelFixture builds a review whose three pool agents each raise a
// distinct, uncorroborated MEDIUM finding. That is the exact shape the epic-14.2
// consensus filter acts on: the panel clears consensusMinReviewers (3 distinct
// reviewers), nothing is corroborated in-run, and no finding is severity- or
// category-exempt, so every singleton is dropped unless a reviewer's scorecard
// trust prior exempts it. Returns the review id.
func trustPanelFixture(t *testing.T, root string) string {
	t.Helper()
	id := "2026-07-30_trust"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	for _, a := range []struct{ name, row string }{
		{"trusted", "MEDIUM|foo.go:10|possible nil deref on this path|Guard it|correctness|10|ev|trusted"},
		{"stranger", "MEDIUM|bar.go:20|unused import lingers in this file|Drop it|style|10|ev|stranger"},
		{"third", "MEDIUM|baz.go:30|request body is not validated|Validate it|correctness|10|ev|third"},
	} {
		writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", a.name, "findings.txt"), a.row)
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["trusted","stranger","third"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		// Agents on model "m", the model seedTrustedReviewer writes history on:
		// trust priors are scored against the model each persona runs on now.
		[]byte(`{"agents":[{"agent":"trusted","model":"m","status":"ok","findings_count":1},{"agent":"stranger","model":"m","status":"ok","findings_count":1},{"agent":"third","model":"m","status":"ok","findings_count":1}],"total":3,"succeeded":3,"failed":0,"partial":false,"total_findings":3}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	return id
}

// seedTrustedReviewer appends DefaultTrustMinRuns scorecard records for reviewer
// at a 1.0 corroboration rate, so scorecard.ResolveTrustPriors() resolves it at
// or above the reconcile-time high-trust threshold.
func seedTrustedReviewer(t *testing.T, reviewer string) {
	t.Helper()
	dir, err := scorecard.DefaultDir()
	require.NoError(t, err)
	// The run_id timestamp decides which month file the record lands in, and
	// scorecard.ResolveTrustPriors reads only the month files inside
	// defaultTrustWindow (epic 35.11). A hardcoded date would silently fall out
	// of that window as it aged, disabling the prior this fixture exists to
	// exercise — so stamp "now" and take it once so a loop crossing midnight on
	// the 1st cannot split the fixture across two month files.
	stamp := time.Now().UTC().Format(time.RFC3339)
	for i := 0; i < scorecard.DefaultTrustMinRuns; i++ {
		require.NoError(t, scorecard.Append(dir, scorecard.Record{
			SchemaVersion:        1,
			RecordType:           scorecard.RecordTypeReviewer,
			Outcome:              benchmark.OutcomeFindings,
			RunID:                fmt.Sprintf("%s-r%02d", stamp, i),
			Reviewer:             reviewer,
			Model:                "m",
			Role:                 "reviewer",
			FindingsRaised:       1,
			FindingsCorroborated: 1,
		}))
	}
}

// reconciledFiles reads the reconciled findings.json for review id and returns
// the File field of every surviving finding.
func reconciledFiles(t *testing.T, root, id string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".atcr", "reviews", id, "reconciled", "findings.json"))
	require.NoError(t, err)
	var findings []struct {
		File string `json:"file"`
	}
	require.NoError(t, json.Unmarshal(data, &findings))
	files := make([]string, 0, len(findings))
	for _, f := range findings {
		files = append(files, f.File)
	}
	return files
}

// TestReconcileHandler_AppliesScorecardTrustPrior covers the MCP half of the
// epic-35.9 wiring that cli/reconcile.go's TestReconcileCmd_AppliesScorecardTrustPrior
// covers for the CLI: handleReconcile (internal/mcp/handlers.go) must resolve and
// attach scorecard.ResolveTrustPriors() to reclib.Options, not merely tolerate its
// absence. "trusted" clears DefaultTrustMinRuns at a 1.0 rate, so its otherwise
// uncorroborated singleton must survive the consensus filter while the two
// no-history reviewers' singletons are sidecarred. Deleting the TrustPriors line
// from handleReconcile drops foo.go and fails this test.
func TestReconcileHandler_AppliesScorecardTrustPrior(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	seedTrustedReviewer(t, "trusted")
	id := trustPanelFixture(t, root)

	e := &engine{root: root, diag: io.Discard}
	_, _, err := e.handleReconcile(context.Background(), nil, ReconcileArgs{})
	require.NoError(t, err)

	files := reconciledFiles(t, root, id)
	assert.Contains(t, files, "foo.go",
		"handleReconcile threads the reviewer trust prior into RunReconcile")
	assert.NotContains(t, files, "bar.go",
		"a singleton from a reviewer with no scorecard history is still sidecarred")
}

// TestReconcileHandler_AttachesOpportunityScopedFlag (epic 35.16.11.3.2 T2):
// handleReconcile carries the per-reviewer denominator marker into
// summary.json — sasha (mapped) opportunity-scoped, vera (unmapped) not, and
// "stranger" (no prior) absent. Dropping the OpportunityScoped line from
// handleReconcile fails this test.
func TestReconcileHandler_AttachesOpportunityScopedFlag(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	seedTrustedReviewer(t, "sasha")
	seedTrustedReviewer(t, "vera")
	id := trustPanelFixture(t, root)
	dir := filepath.Join(root, ".atcr", "reviews", id)
	// Re-place the panel so the two seeded lenses run on model "m".
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"agents":[{"agent":"sasha","model":"m","status":"ok","findings_count":1},{"agent":"vera","model":"m","status":"ok","findings_count":1},{"agent":"stranger","model":"m","status":"ok","findings_count":1}],"total":3,"succeeded":3}`), 0o644))

	e := &engine{root: root, diag: io.Discard}
	_, _, err := e.handleReconcile(context.Background(), nil, ReconcileArgs{})
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(dir, "reconciled", "summary.json"))
	require.NoError(t, err)
	var summary struct {
		OpportunityScoped map[string]bool `json:"opportunity_scoped"`
	}
	require.NoError(t, json.Unmarshal(data, &summary))
	assert.Equal(t, map[string]bool{"sasha": true, "vera": false}, summary.OpportunityScoped)
}

// --- atcr_report ---------------------------------------------------------

func TestReportHandler_Formats(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	id := reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	// Reconcile first so reconciled/findings.json exists.
	callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})

	md := callOK[ReportResult](t, cs, ToolReport, map[string]any{"id_or_path": id})
	assert.Equal(t, "md", md.Format)
	assert.Contains(t, md.Content, "atcr Review Report")

	js := callOK[ReportResult](t, cs, ToolReport, map[string]any{"format": "json"})
	assert.Equal(t, "json", js.Format)
	assert.Contains(t, js.Content, "\"severity\"")

	cl := callOK[ReportResult](t, cs, ToolReport, map[string]any{"format": "checklist"})
	assert.Contains(t, cl.Content, "- [ ]")
}

func TestReportHandler_InvalidFormatRejected(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})
	// xml is not in the enum: the schema rejects it before the handler runs
	// (transport-level error); the handler's own enum check is the in-process
	// backstop. Accept either surfacing.
	res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: ToolReport, Arguments: map[string]any{"format": "xml"}})
	// The schema enum rejects it (tool-level error result); the message names the
	// rejected value. Either a transport error or an IsError result is acceptable.
	if err == nil {
		require.True(t, res.IsError, "invalid format must be rejected")
		assert.Contains(t, contentText(res), "xml")
	} else {
		assert.Contains(t, err.Error(), "xml")
	}
}

// TestReportHandler_InProgressRejected verifies the missing-findings path
// distinguishes "fan-out still running" from "reconcile not run yet".
func TestReportHandler_InProgressRejected(t *testing.T) {
	root := t.TempDir()
	inProgressFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReport, map[string]any{})
	assert.Contains(t, msg, "still in_progress")
}

func TestReportHandler_NoReconciliation(t *testing.T) {
	root := t.TempDir()
	id := reviewFixture(t, root) // sources only, no reconciled/
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReport, map[string]any{"id_or_path": id})
	assert.Contains(t, msg, "run atcr_reconcile first")
}

// --- atcr_range ----------------------------------------------------------

func TestRangeHandler_Explicit(t *testing.T) {
	root, base, head := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	out := callOK[RangeResult](t, cs, ToolRange, map[string]any{"base": base, "head": head})
	assert.Equal(t, 1, out.CommitCount)
	assert.Equal(t, 1, out.FileCount)
}

func TestRangeHandler_EmptyDiffNoError(t *testing.T) {
	root, _, head := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	out := callOK[RangeResult](t, cs, ToolRange, map[string]any{"base": head, "head": head})
	assert.Equal(t, 0, out.CommitCount)
	assert.Equal(t, 0, out.FileCount)
}

func TestRangeHandler_NoGit(t *testing.T) {
	cs := connectTest(t, t.TempDir(), fakeCompleter{})
	msg := callErr(t, cs, ToolRange, map[string]any{})
	assert.Contains(t, msg, "not a git repository")
}

// TestRangeHandler_BaseOnlyDefaultsHeadToHEAD verifies base-only mirrors the
// CLI contract: head defaults to HEAD (the natural CI-gate invocation).
func TestRangeHandler_BaseOnlyDefaultsHeadToHEAD(t *testing.T) {
	root, base, _ := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	out := callOK[RangeResult](t, cs, ToolRange, map[string]any{"base": base})
	assert.Equal(t, 1, out.CommitCount)
	assert.Equal(t, 1, out.FileCount)
}

// TestRangeHandler_HeadWithoutBaseRejected verifies the pairing rule the CLI
// enforces in validateRangeFlags is also enforced at the MCP layer, in json
// field vocabulary.
func TestRangeHandler_HeadWithoutBaseRejected(t *testing.T) {
	root, _, head := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolRange, map[string]any{"head": head})
	assert.Contains(t, msg, "head requires base")
	assert.NotContains(t, msg, "--head", "error must use json field names, not CLI flags")
}

// TestRangeHandler_MergeCommitWithHeadRejected verifies merge_commit combined
// with head is rejected with an error phrased in the MCP json arg vocabulary —
// not the "--base and --head must be provided together" CLI flag wording that
// gitrange surfaces when the first decision-tree branch fires.
func TestRangeHandler_MergeCommitWithHeadRejected(t *testing.T) {
	root, _, head := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolRange, map[string]any{"head": head, "merge_commit": head})
	assert.Contains(t, msg, "merge_commit")
	assert.NotContains(t, msg, "--base", "error must use json field names, not CLI flags")
}

// --- atcr_status ---------------------------------------------------------

func TestStatusHandler_Completed(t *testing.T) {
	root := t.TempDir()
	id := reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	out := callOK[StatusResult](t, cs, ToolStatus, map[string]any{"id_or_path": id})
	assert.Equal(t, fanout.RunCompleted, out.Status)
	assert.Equal(t, 1, out.AgentsDone)
}

// TestStatusHandler_Stale verifies the inferred `stale` state passes through
// atcr_status unchanged: StatusResult is a type alias of fanout.ReviewStatus, so
// the new enum value reaches MCP clients with no schema or shape change (Epic 1.5).
func TestStatusHandler_Stale(t *testing.T) {
	root := t.TempDir()
	id := "2026-06-10_dead"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"a","head":"b","roster":["greta"],"started_at":"2020-01-01T00:00:00Z","timeout_secs":600,"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})
	out := callOK[StatusResult](t, cs, ToolStatus, map[string]any{"id_or_path": id})
	assert.Equal(t, fanout.RunStale, out.Status)
}

func TestStatusHandler_NoReviews(t *testing.T) {
	cs := connectTest(t, t.TempDir(), fakeCompleter{})
	msg := callErr(t, cs, ToolStatus, map[string]any{})
	assert.Contains(t, msg, "no reviews found")
}

// TestStatusHandler_CorruptLatestPointer verifies a corrupt/tampered
// .atcr/latest pointer is not misreported as "no reviews found": ReadLatest
// distinguishes a missing file from an invalid pointer, and resolveReviewDir
// must wrap that cause rather than discard it.
func TestStatusHandler_CorruptLatestPointer(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte("../escape\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolStatus, map[string]any{})
	assert.Contains(t, msg, "invalid review id")
}

func TestStatusHandler_CorruptManifest(t *testing.T) {
	root := t.TempDir()
	id := "2026-06-10_corrupt"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{not json"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolStatus, map[string]any{"id_or_path": id})
	assert.Contains(t, msg, "corrupt")
}

func TestStatusHandler_PathContainment(t *testing.T) {
	cs := connectTest(t, t.TempDir(), fakeCompleter{})
	msg := callErr(t, cs, ToolStatus, map[string]any{"id_or_path": "../../etc/passwd"})
	assert.Contains(t, msg, "invalid review id")
}

// TestLoadVerifyRegistry_CanonicalContainment checks that balanced traversal
// paths are rejected. "a/.." resolves to root and slips through the current
// string-matching check (Contains("a/..", "../") is false); canonical
// path containment must catch all three cases.
func TestLoadVerifyRegistry_CanonicalContainment(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	e := &engine{root: root}
	cases := []string{
		"a/..",          // resolves to root — slips through string-matching check
		"../x",          // resolves above root
		"sub/../../etc", // balanced traversal escaping root
	}
	for _, p := range cases {
		p := p
		t.Run(filepath.ToSlash(p), func(t *testing.T) {
			t.Parallel()
			_, _, err := e.loadVerifyRegistry(p)
			require.Error(t, err, "path %q must be rejected", p)
			assert.Contains(t, err.Error(), "invalid registryPath", "path %q must return invalid registryPath error", p)
		})
	}
}

// TestEngine_LoggerNilSafe verifies logger() returns a usable logger when
// engine.log is nil, matching the nil-guard buildServer provides at construction.
func TestEngine_LoggerNilSafe(t *testing.T) {
	e := &engine{}
	require.NotPanics(t, func() { e.logger().Info("nil-log probe") })
}

// TestReportHandler_PreCancelledContext verifies handleReport honors ctx
// cancellation up front: a pre-cancelled context aborts before any report work.
func TestReportHandler_PreCancelledContext(t *testing.T) {
	e := &engine{root: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := e.handleReport(ctx, nil, ReportArgs{})
	require.ErrorIs(t, err, context.Canceled)
}

// TestReportHandler_InvalidFormatInProcess verifies the handler's own enum check
// (defense in depth for in-process/programmatic callers that bypass the JSON
// Schema enum the transport enforces): an unknown format is a structured error.
func TestReportHandler_InvalidFormatInProcess(t *testing.T) {
	e := &engine{root: t.TempDir()}
	_, _, err := e.handleReport(context.Background(), nil, ReportArgs{Format: "xml"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid format")
	assert.Contains(t, err.Error(), "sarif")
}

// TestReportHandler_RejectsAXIInProcess verifies the handler's defense-in-depth
// rejects format:"axi" for programmatic callers that bypass the JSON Schema enum
// (which already omits axi at the transport layer): FormatAXI is CLI-only and must
// not render through the MCP surface even when the enum is sidestepped (AC 01-05
// Edge Case 1 / Story-Specific DoD). report.ValidFormat("axi") is true, so the
// handler needs its own explicit exclusion beyond the ValidFormat backstop.
func TestReportHandler_RejectsAXIInProcess(t *testing.T) {
	e := &engine{root: t.TempDir()}
	_, _, err := e.handleReport(context.Background(), nil, ReportArgs{Format: report.FormatAXI})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid format")
	// The message echoes the rejected input ("...: axi"), but the supported-format
	// list it offers must NOT include axi.
	_, supported, found := strings.Cut(err.Error(), "must be one of:")
	require.True(t, found, "error must list the supported formats")
	assert.NotContains(t, supported, "axi", "the supported-format list must not advertise axi")
	assert.Contains(t, supported, "sarif")
}

// TestReportHandler_InvalidReviewID verifies a path-traversal id_or_path is
// rejected by resolveReviewDir before any report work (path-containment).
func TestReportHandler_InvalidReviewID(t *testing.T) {
	root := t.TempDir()
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolReport, map[string]any{"id_or_path": "../../etc/passwd"})
	assert.Contains(t, msg, "invalid review id")
}

// TestStatusHandler_NotFound verifies a well-formed review id that resolves to no
// on-disk review is the "review not found" error (the os.ErrNotExist branch),
// distinct from the corrupt-pointer and corrupt-manifest cases.
func TestStatusHandler_NotFound(t *testing.T) {
	root := t.TempDir()
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolStatus, map[string]any{"id_or_path": "2026-06-10_ghost"})
	assert.Contains(t, msg, "review not found")
}

// TestStatusHandler_PreCancelledContext verifies handleStatus honors ctx
// cancellation before resolving any review directory.
func TestStatusHandler_PreCancelledContext(t *testing.T) {
	e := &engine{root: t.TempDir()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := e.handleStatus(ctx, nil, StatusArgs{IDOrPath: "2026-06-10_x"})
	require.ErrorIs(t, err, context.Canceled)
}

// TestRangeHandler_InvalidBaseRef verifies a resolution failure that is NOT
// "not a git repository" (here: an unresolvable base ref in a real repo) maps to
// the generic "failed to resolve range" client error via rangeError.
func TestRangeHandler_InvalidBaseRef(t *testing.T) {
	root, _, _ := gitRepo(t)
	cs := connectTest(t, root, fakeCompleter{})
	msg := callErr(t, cs, ToolRange, map[string]any{"base": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"})
	assert.Contains(t, msg, "failed to resolve range")
}

// TestReportHandler_SarifParity verifies SARIF reaches MCP callers via the shared
// Render() path (AC 01-04 Scenario 3), both in-process and over the transport
// (the report tool's format enum now includes sarif), and that both are
// byte-identical to a direct report.Render(..., FormatSarif).
func TestReportHandler_SarifParity(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	id := reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})
	callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})

	e := &engine{root: root}
	_, res, err := e.handleReport(context.Background(), nil, ReportArgs{IDOrPath: id, Format: report.FormatSarif})
	require.NoError(t, err)
	assert.Equal(t, report.FormatSarif, res.Format)
	assert.Contains(t, res.Content, `"version": "2.1.0"`)

	// Shape: compare in-process output against a golden fixture so the
	// assertion validates SARIF structure rather than handler==Render tautology.
	fixturePath := filepath.Join("testdata", "sarif_report.golden.json")
	fixture, err := os.ReadFile(fixturePath)
	require.NoError(t, err)
	assert.Equal(t, string(fixture), res.Content)

	// Transport parity: an over-the-wire sarif request is now accepted by the
	// schema enum and yields the same bytes as the in-process handler.
	wire := callOK[ReportResult](t, cs, ToolReport, map[string]any{"id_or_path": id, "format": "sarif"})
	assert.Equal(t, report.FormatSarif, wire.Format)
	assert.Equal(t, res.Content, wire.Content)
}

// ctxRecordingCompleter captures the audit call identity from the context the
// detached fan-out actually runs under, then signals so the test can proceed.
type ctxRecordingCompleter struct {
	entered chan struct{}
	once    sync.Once
	mu      sync.Mutex
	seen    hookobs.Call
}

func (c *ctxRecordingCompleter) Complete(ctx context.Context, _ llmclient.Invocation) (string, error) {
	c.mu.Lock()
	c.seen = hookobs.CallFrom(ctx)
	c.mu.Unlock()
	c.once.Do(func() { close(c.entered) })
	return "HIGH: a finding", nil
}

func (c *ctxRecordingCompleter) call() hookobs.Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

// TestHandleReview_StampsAuditIdentity covers the one identity site that
// previously shipped missing entirely. `atcr serve` runs concurrent detached
// reviews in a single process against the same persona roster, so without the
// run id an observer cannot tell two in-flight reviews apart — the agent name
// repeats and only the sequence differs.
func TestHandleReview_StampsAuditIdentity(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)

	rec := &ctxRecordingCompleter{entered: make(chan struct{})}
	_, eng, err := buildServer(root, rec, nil)
	require.NoError(t, err)

	_, res, err := eng.handleReview(context.Background(), nil, ReviewArgs{Base: base, Head: head})
	require.NoError(t, err)
	require.Equal(t, runningStatus, res.Status)

	select {
	case <-rec.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("detached fan-out never started")
	}
	// Let the detached fan-out finish before the test returns: it writes into
	// the temp root, and t.TempDir's cleanup races a goroutine still writing.
	if eng.shutdownCancel != nil {
		eng.shutdownCancel()
	}
	eng.bg.Wait()

	got := rec.call()
	assert.Equal(t, res.ReviewID, got.RunID,
		"a detached review's invocations must carry the review id that identifies them")
	assert.Equal(t, "review", got.Stage)
	assert.NotEmpty(t, got.AgentName, "the fan-out engine must still attach the persona")
}

// overlapCompleter records the audit identity of every call and holds each one
// until two distinct reviews have a call in flight, so the reviews are proven
// to overlap rather than run one after the other.
type overlapCompleter struct {
	overlapped chan struct{}
	mu         sync.Mutex
	dirs       map[string][]string // RunID -> ReviewDir of each call
}

func (c *overlapCompleter) Complete(ctx context.Context, _ llmclient.Invocation) (string, error) {
	call := hookobs.CallFrom(ctx)
	c.mu.Lock()
	_, known := c.dirs[call.RunID]
	c.dirs[call.RunID] = append(c.dirs[call.RunID], call.ReviewDir)
	if !known && len(c.dirs) == 2 {
		close(c.overlapped)
	}
	c.mu.Unlock()

	select {
	case <-c.overlapped:
		return validFindings, nil
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(5 * time.Second):
		return "", errors.New("the two reviews never overlapped")
	}
}

// TestHandleReview_ConcurrentReviewsCarryOwnReviewDir: two reviews in flight in
// one `atcr serve` process each stamp their own folder on their model calls, so
// a per-review record of those calls never lands in the other review's folder.
func TestHandleReview_ConcurrentReviewsCarryOwnReviewDir(t *testing.T) {
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)

	rec := &overlapCompleter{overlapped: make(chan struct{}), dirs: map[string][]string{}}
	_, eng, err := buildServer(root, rec, nil)
	require.NoError(t, err)
	t.Cleanup(eng.bg.Wait)

	paths := map[string]string{} // review id -> review folder
	for _, id := range []string{"review-one", "review-two"} {
		_, res, err := eng.handleReview(context.Background(), nil, ReviewArgs{Base: base, Head: head, ID: id})
		require.NoError(t, err)
		paths[res.ReviewID] = res.ReviewPath
	}
	require.Len(t, paths, 2)
	eng.bg.Wait()

	select {
	case <-rec.overlapped:
	default:
		t.Fatal("the two reviews never had calls in flight at the same time")
	}
	require.Len(t, rec.dirs, 2, "every call must belong to one of the two reviews")
	for id, path := range paths {
		require.NotEmpty(t, rec.dirs[id], "review %s made no model call", id)
		for _, dir := range rec.dirs[id] {
			assert.Equal(t, path, dir, "a call of review %s must carry that review's folder", id)
		}
	}
}

// --- Configurable consensus filter (epic 35.9.1) ---------------------------

// consensusPanelFixture writes a review whose three distinct reviewers each
// raise one uncorroborated MEDIUM singleton — the shape the epic-14.2 consensus
// filter sidecars wholesale under strict, so any survivor is attributable
// solely to the configured level.
func consensusPanelFixture(t *testing.T, root string) string {
	t.Helper()
	id := "2026-07-30_consensus"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "host", "findings.txt"),
		"MEDIUM|foo.go:10|possible nil deref on this path|Guard it|correctness|10|ev|host")
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"MEDIUM|bar.go:20|unused import lingers in this file|Drop it|style|10|ev|greta")
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "bruce", "findings.txt"),
		"MEDIUM|baz.go:30|request body is not validated|Validate it|correctness|10|ev|bruce")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta","bruce"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		// Agents on model "m", the model the seed helpers write history on.
		[]byte(`{"agents":[{"agent":"greta","model":"m","status":"ok","findings_count":1},{"agent":"bruce","model":"m","status":"ok","findings_count":1}],"total":2,"succeeded":2,"failed":0,"partial":false,"total_findings":2}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	return id
}

// mcpConsensusFiltered reads a reconciled run's summary.json consensus_filtered
// count from the MCP server's review root.
func mcpConsensusFiltered(t *testing.T, root, id string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".atcr", "reviews", id, "reconciled", "summary.json"))
	require.NoError(t, err)
	var s struct {
		ConsensusFiltered int `json:"consensus_filtered"`
	}
	require.NoError(t, json.Unmarshal(data, &s))
	return s.ConsensusFiltered
}

// TestReconcileHandler_ConsensusLevels (AC1) drives the MCP consensus argument
// through all three levels, proving the tool surface is wired to the same engine
// knob as the CLI rather than silently ignoring the argument.
func TestReconcileHandler_ConsensusLevels(t *testing.T) {
	cases := []struct {
		level        string
		wantFiltered int
		wantEcho     string
	}{
		{"", 3, "strict"},         // unset → strict
		{"strict", 3, "strict"},   // explicit strict is identical
		{"lenient", 0, "lenient"}, // MEDIUM singletons survive
		{"off", 0, "off"},         // filter inert
	}
	for _, tc := range cases {
		t.Run("level="+tc.level, func(t *testing.T) {
			isolateUserConfig(t)
			root := t.TempDir()
			id := consensusPanelFixture(t, root)
			cs := connectTest(t, root, fakeCompleter{})

			args := map[string]any{}
			if tc.level != "" {
				args["consensus"] = tc.level
			}
			// Wire-level map (not the typed struct) so the echo key itself is
			// asserted: a client sees the JSON, not the Go field.
			out := callOK[map[string]any](t, cs, ToolReconcile, args)

			assert.Equal(t, tc.wantFiltered, mcpConsensusFiltered(t, root, id))
			assert.Equal(t, tc.wantEcho, out["consensus"],
				"the result must echo the resolved consensus level")
		})
	}

	// Wire-level (not the typed struct) so the key itself is asserted: a client
	// sees the JSON, not the Go field. unresolved_filtered must be present even
	// at 0 — like DebtPersisted, the zero is the answer worth transmitting,
	// because the whole point of the field is explaining a smaller finding count.
	t.Run("unresolved_filtered always present", func(t *testing.T) {
		isolateUserConfig(t)
		root := t.TempDir()
		id := consensusPanelFixture(t, root)
		cs := connectTest(t, root, fakeCompleter{})

		out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{})

		v, ok := out["unresolved_filtered"]
		require.True(t, ok, "ReconcileResult must always carry unresolved_filtered")

		data, err := os.ReadFile(filepath.Join(root, ".atcr", "reviews", id, "reconciled", "summary.json"))
		require.NoError(t, err)
		var s struct {
			UnresolvedFiltered int `json:"unresolved_filtered"`
		}
		require.NoError(t, json.Unmarshal(data, &s))
		assert.Equal(t, float64(s.UnresolvedFiltered), v,
			"the result field must match the run's summary.json count")
	})

	// The count alone cannot tell "the check ran and routed nothing" from "the
	// check never ran", and an agent reading a bare 0 will read it as the former.
	// The state must reach the agentic path exactly as it reaches the CLI.
	t.Run("unresolved_state accompanies the count", func(t *testing.T) {
		isolateUserConfig(t)
		root := t.TempDir()
		id := consensusPanelFixture(t, root)
		cs := connectTest(t, root, fakeCompleter{})

		out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{})

		state, ok := out["unresolved_state"]
		require.True(t, ok,
			"the key must be present even when empty: an absent key is indistinguishable from a check that ran, which is the ambiguity this field removes")
		assert.Contains(t,
			[]any{
				"", // content resolution did not run: no store root resolved
				reclib.UnresolvedStateApplied,
				reclib.UnresolvedStateDisabled,
				reclib.UnresolvedStateUnavailable,
				reclib.UnresolvedStateIncomplete,
			},
			state, "the state must be a canonical value or empty, never a raw echo")

		data, err := os.ReadFile(filepath.Join(root, ".atcr", "reviews", id, "reconciled", "summary.json"))
		require.NoError(t, err)
		var s struct {
			UnresolvedState string `json:"unresolved_state"`
		}
		require.NoError(t, json.Unmarshal(data, &s))
		assert.Equal(t, s.UnresolvedState, state,
			"the result field must match the run's summary.json state")
	})

	// A case-variant is rejected by the input schema's enum — JSON Schema enums
	// are exact-match, so the rejection fires before the handler's
	// case-insensitive normalization can run. The MCP surface is stricter than
	// the CLI flag here, and the description documents the lowercase vocabulary.
	t.Run("level=STRICT rejected by schema enum", func(t *testing.T) {
		isolateUserConfig(t)
		root := t.TempDir()
		consensusPanelFixture(t, root)
		cs := connectTest(t, root, fakeCompleter{})
		msg := callErr(t, cs, ToolReconcile, map[string]any{"consensus": "STRICT"})
		assert.Contains(t, msg, "enum",
			"a case-variant must be rejected by the schema enum before the handler runs")
	})
}

// seedUntrustedReviewer is seedTrustedReviewer's counterpart: it appends
// DefaultTrustMinRuns scorecard records at a 0.0 corroboration rate, so
// scorecard.ResolveTrustPriors() resolves the reviewer at or below the
// reconcile-time LOW-trust threshold and demoteByTrust demotes its singleton to
// ConfLow. That is the only way to produce a ConfLow finding at this layer,
// which is what makes lenient distinguishable from off end-to-end.
func seedUntrustedReviewer(t *testing.T, reviewer string) {
	t.Helper()
	dir, err := scorecard.DefaultDir()
	require.NoError(t, err)
	// The run_id timestamp decides which month file the record lands in, and
	// scorecard.ResolveTrustPriors reads only the month files inside
	// defaultTrustWindow (epic 35.11). A hardcoded date would silently fall out
	// of that window as it aged, disabling the prior this fixture exists to
	// exercise — so stamp "now" and take it once so a loop crossing midnight on
	// the 1st cannot split the fixture across two month files.
	stamp := time.Now().UTC().Format(time.RFC3339)
	for i := 0; i < scorecard.DefaultTrustMinRuns; i++ {
		require.NoError(t, scorecard.Append(dir, scorecard.Record{
			SchemaVersion:        1,
			RecordType:           scorecard.RecordTypeReviewer,
			Outcome:              benchmark.OutcomeFindings,
			RunID:                fmt.Sprintf("%s-u%02d", stamp, i),
			Reviewer:             reviewer,
			Model:                "m",
			Role:                 "reviewer",
			FindingsRaised:       1,
			FindingsCorroborated: 0,
		}))
	}
}

// TestReconcileHandler_ConsensusLenientSidecarsDemotedSingleton (AC1) is the
// assertion that separates lenient from off on the MCP surface.
// TestReconcileHandler_ConsensusLevels above cannot: every finding in
// consensusPanelFixture resolves to ConfMedium, so lenient's ConfMedium floor
// filters nothing and off's inert filter filters nothing — an identical
// observable, which a wiring bug mapping lenient to off would pass. Seeding
// greta (bar.go's reviewer) as low-trust makes demoteByTrust demote its
// singleton to ConfLow, the only ConfLow-producing path at this layer, so
// lenient must now sidecar exactly one finding. Mirrors the CLI-layer
// TestReconcileCmd_ConsensusLenientKeepsMediumSingletons.
func TestReconcileHandler_ConsensusLenientSidecarsDemotedSingleton(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	seedUntrustedReviewer(t, "greta") // owns bar.go in consensusPanelFixture
	id := consensusPanelFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})

	callOK[map[string]any](t, cs, ToolReconcile, map[string]any{"consensus": "lenient"})

	assert.ElementsMatch(t, []string{"foo.go", "baz.go"}, reconciledFiles(t, root, id),
		"lenient keeps the two ConfMedium singletons")
	assert.Equal(t, 1, mcpConsensusFiltered(t, root, id),
		"and sidecars exactly the demoted ConfLow one — the assertion that separates lenient from off")
}

// TestReconcileHandler_ConsensusOffKeepsDemotedSingleton (AC6, MCP layer) is the
// other half of the pair: the same low-trust panel under off keeps ALL three
// findings, proving off is not merely an alias for lenient. The two tests share
// a fixture and disagree on the count by construction, so no implementation can
// satisfy both while treating the levels as equivalent.
func TestReconcileHandler_ConsensusOffKeepsDemotedSingleton(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	seedUntrustedReviewer(t, "greta")
	id := consensusPanelFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})

	callOK[map[string]any](t, cs, ToolReconcile, map[string]any{"consensus": "off"})

	assert.ElementsMatch(t, []string{"foo.go", "bar.go", "baz.go"}, reconciledFiles(t, root, id),
		"off keeps the demoted ConfLow singleton that lenient sidecars")
	assert.Equal(t, 0, mcpConsensusFiltered(t, root, id))
}

// TestReconcileHandler_InvalidConsensus (AC2): an out-of-vocabulary consensus
// value is a tool error naming the valid levels — the MCP analogue of the
// CLI's exit-2 usage error. An explicit argument is rejected by the input
// schema's enum before the handler runs; a bad config-tier value (which no
// argument schema can see) still hits the handler's own check.
func TestReconcileHandler_InvalidConsensus(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	reviewFixture(t, root)
	cs := connectTest(t, root, fakeCompleter{})

	// Explicit argument: rejected by JSON Schema validation up front.
	msg := callErr(t, cs, ToolReconcile, map[string]any{"consensus": "bogus"})
	for _, level := range reclib.ConsensusLevels() {
		assert.Contains(t, msg, level, "the schema rejection must name every valid level")
	}

	// Config tier: the argument schema cannot see it, so the handler's
	// defense-in-depth check fires with its own message.
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"),
		[]byte("agents:\n  - greta\nconsensus: bogus\n"), 0o644))
	msg = callErr(t, cs, ToolReconcile, map[string]any{})
	assert.Contains(t, msg, "invalid consensus level")
	for _, level := range reclib.ConsensusLevels() {
		assert.Contains(t, msg, level, "the handler error must name every valid level")
	}
}

// TestReconcileHandler_ProjectConfigConsensusHonored (AC3): with no explicit
// argument, the project config's consensus is honored through MCP exactly as it
// is through the CLI — the same precedence chain, not a forked default.
func TestReconcileHandler_ProjectConfigConsensusHonored(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	id := consensusPanelFixture(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"),
		[]byte("agents:\n  - greta\nconsensus: off\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	callOK[ReconcileResult](t, cs, ToolReconcile, map[string]any{})
	assert.Equal(t, 0, mcpConsensusFiltered(t, root, id),
		"project-config consensus must apply through MCP like the CLI")
}

// TestReconcileHandler_InvalidConsensusInConfig (AC2/AC3): an invalid level from
// the config tier is rejected with a message naming the resolved value, not the
// empty argument the caller passed.
func TestReconcileHandler_InvalidConsensusInConfig(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	consensusPanelFixture(t, root)
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"),
		[]byte("agents:\n  - greta\nconsensus: bogus\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	msg := callErr(t, cs, ToolReconcile, map[string]any{})
	assert.Contains(t, msg, "bogus", "the error must echo the resolved value, not the empty argument")
}

// TestReconcileHandler_LogsResolvedConsensusLevel is the MCP half of the
// resolve-time consensus log the CLI emits on every reconcile write path. The
// level reaches an MCP-driven reconcile from .atcr/config.yaml or the
// machine-wide registry with no argument passed at all, and the persisted
// summary.json records only consensus_filtered (0 under both "off" and "strict
// with nothing to filter") — so without this line a serve-mode operator cannot
// tell which configuration produced the artifacts on disk.
func TestReconcileHandler_LogsResolvedConsensusLevel(t *testing.T) {
	isolateUserConfig(t)
	root := t.TempDir()
	consensusPanelFixture(t, root)

	var buf bytes.Buffer
	logger, err := log.New("info", "text", &buf)
	require.NoError(t, err)
	e := &engine{log: logger, root: root}

	_, _, err = e.handleReconcile(context.Background(), nil, ReconcileArgs{Consensus: "off"})
	require.NoError(t, err)

	assert.Contains(t, buf.String(), "consensus filter level resolved",
		"the MCP reconcile path must record the level it resolved")
	assert.Contains(t, buf.String(), "off", "the log must name the level that was in effect")
}

// TestReconcileHandler_UnresolvedSidecarSurfaced closes the Epic 35.16.6.5 TD
// row that reconciled/unresolved.json had no read path: a finding Tier 4 routes
// out of the primary stream must come back in the atcr_reconcile result as
// `unresolved`, so a wrongly-routed finding is discoverable without opening
// the sidecar file by hand.
func TestReconcileHandler_UnresolvedSidecarSurfaced(t *testing.T) {
	isolateUserConfig(t)
	root, _, _ := gitRepo(t) // tracked: auth.go declaring funcs a and b
	id := "2026-08-29_unresolved"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	// A ghost path whose PROBLEM anchor is declared nowhere in the tracked
	// tree: Tier 4 no-match, routed to the sidecar.
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"HIGH|internal/ghost/phantom.go:9|`quantumFlux` leaks a handle on every retry|close it in `quantumFlux`|correctness|10|ev|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":1}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{
		"consensus": "off", // keep the consensus filter from sidecar-ing the singleton first
		"repo":      root,
	})

	require.Equal(t, float64(1), out["unresolved_filtered"], "the ghost finding must route to the sidecar")
	routed, ok := out["unresolved"].([]any)
	require.True(t, ok, "ReconcileResult must carry the routed records as `unresolved`")
	require.Len(t, routed, 1)
	rec, ok := routed[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "internal/ghost/phantom.go", rec["file"])
}

// TestReconcileHandler_UnresolvedMatchesPersistedSidecar is the equality pin that
// makes the switch below safe to make.
//
// `unresolved` used to be re-read from reconciled/unresolved.json; it is now
// taken from res.Unresolved, the same records the run just routed. The two are
// the same set on every ordinary run — the sidecar is written FROM res.Unresolved
// moments earlier — and this asserts exactly that, so the switch is provably a
// change of SOURCE and not of content. It must pass both before and after.
func TestReconcileHandler_UnresolvedMatchesPersistedSidecar(t *testing.T) {
	isolateUserConfig(t)
	root, _, _ := gitRepo(t)
	id := "2026-09-02_unresolved_equality"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"HIGH|internal/ghost/phantom.go:9|`quantumFlux` leaks a handle on every retry|close it in `quantumFlux`|correctness|10|ev|greta\n"+
			"LOW|internal/ghost/wraith.go:20|`spectralLock` never releases on timeout|defer the unlock in `spectralLock`|concurrency|5|ev|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":2}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{
		"consensus": "off",
		"repo":      root,
	})

	require.Equal(t, float64(2), out["unresolved_filtered"], "the fixture must actually route something")
	reported, ok := out["unresolved"].([]any)
	require.True(t, ok, "the routed record must be reported")
	require.Len(t, reported, 2)

	onDisk, err := reconcile.ReadUnresolvedFindings(dir)
	require.NoError(t, err)
	require.Len(t, onDisk, 2, "the sidecar must hold the same two records")

	// Field-for-field equality, not a two-field sample: the switch from re-reading
	// the sidecar to reporting res.Unresolved is provably content-preserving only
	// if EVERY field survives — severity, reviewers, unresolved_reason included.
	// Round-tripping the persisted record through JSON normalizes both sides to
	// the wire shape the client actually sees.
	for i := range onDisk {
		wantJSON, err := json.Marshal(onDisk[i])
		require.NoError(t, err)
		var want map[string]any
		require.NoError(t, json.Unmarshal(wantJSON, &want))
		got, ok := reported[i].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, want, got, "reported record %d must equal the persisted one field-for-field", i)
	}

	// Self-proof that the comparison above discriminates: dropping one field from
	// the persisted side must turn it red.
	var tampered map[string]any
	droppedJSON, err := json.Marshal(onDisk[0])
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(droppedJSON, &tampered))
	delete(tampered, "severity")
	assert.NotEqual(t, tampered, reported[0], "a dropped field must be detected — else the equality pin asserts nothing")

	assert.Empty(t, out["unresolved_read_error"], "nothing failed to read on an ordinary run")
}

// TestReconcileHandler_UnresolvedSurvivesConcurrentSidecarRewrite pins AC5.
//
// Nothing serializes two atcr_reconcile calls on the same review directory. A
// second call atomically rewrites unresolved.json — to [] when it routes nothing
// — and it can land between this call's reconcile and its result assembly. While
// `unresolved` was re-read from disk, that produced a result reporting
// unresolved_filtered > 0, no `unresolved`, and no unresolved_read_error: a third
// producer of a combination the field's own contract tells clients it can
// distinguish.
//
// The seam stands in for the racing writer, which is the only way to place the
// rewrite inside the window deterministically. Reporting from res.Unresolved
// closes the window: the records are already in hand and no longer depend on what
// disk says a moment later.
//
// What this pins, precisely: the handler no longer DERIVES `unresolved` from the
// sidecar. It is the regression guard for exactly that line — restoring the old
// `unresolved, uerr := readUnresolvedSidecar(dir)` turns it red, because the seam
// then supplies the records and returns none. It also asserts the seam is still
// invoked, so the read-error channel stays reachable; without that, the test
// could not tell "records no longer come from the sidecar" from "the sidecar is
// no longer read at all", and those are different contracts.
func TestReconcileHandler_UnresolvedSurvivesConcurrentSidecarRewrite(t *testing.T) {
	isolateUserConfig(t)
	prev := readUnresolvedSidecar
	var sidecarReads atomic.Int32
	// Exactly what a concurrent `atcr reconcile` that routes nothing leaves
	// behind: a readable, valid, EMPTY sidecar. Not an error — an error would be
	// reported, and it is the silent case that is the defect.
	readUnresolvedSidecar = func(string) ([]reconcile.JSONFinding, error) {
		sidecarReads.Add(1)
		return nil, nil
	}
	t.Cleanup(func() { readUnresolvedSidecar = prev })

	root, _, _ := gitRepo(t)
	id := "2026-09-02_unresolved_rewrite"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"HIGH|internal/ghost/phantom.go:9|`quantumFlux` leaks a handle on every retry|close it in `quantumFlux`|correctness|10|ev|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":1}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{
		"consensus": "off",
		"repo":      root,
	})

	require.Equal(t, float64(1), out["unresolved_filtered"],
		"the count comes from this run's own summary and is unaffected by the rewrite")
	reported, ok := out["unresolved"].([]any)
	require.True(t, ok,
		"a racing rewrite must not erase the records THIS run routed — they are already in hand")
	assert.Len(t, reported, 1)
	assert.Empty(t, out["unresolved_read_error"],
		"nothing failed to read; reporting an error here would be a second wrong answer")
	assert.NotEmpty(t, out["unresolved_stale"],
		"but the divergence IS signalled on its own field: the persisted sidecar (0 records) no longer matches this run's routing (1)")
	assert.Equal(t, int32(1), sidecarReads.Load(),
		"the sidecar is still read once, for the read-error channel — the records just no longer come from it")
}

// TestReconcileHandler_UnresolvedSidecarReadErrorSurfaced pins the read-error
// branch of the sidecar read: a client must be told when the PERSISTED sidecar
// could not be parsed, because the Warn goes only to the server logger a stdio
// client never sees.
//
// INTENDED CHANGE (Epic 35.16.6.8 T4): this test used to also assert that a
// failed read yields no `unresolved` key. That coupling is gone. `unresolved` is
// now reported from res.Unresolved, so an unreadable sidecar no longer erases
// the records this run routed — the client gets the records AND the reason the
// on-disk copy is unreadable. Strictly more information, and the assertion is
// inverted here on purpose rather than deleted.
//
// The reader is swapped rather than the file corrupted: the handler writes the
// sidecar immediately before reading it, so any on-disk fixture that breaks the
// read also breaks the write. Do not run this in parallel — it mutates a
// package-level seam.
func TestReconcileHandler_UnresolvedSidecarReadErrorSurfaced(t *testing.T) {
	isolateUserConfig(t)
	prev := readUnresolvedSidecar
	readUnresolvedSidecar = func(string) ([]reconcile.JSONFinding, error) {
		return nil, errors.New("parsing unresolved.json: unexpected end of JSON input")
	}
	t.Cleanup(func() { readUnresolvedSidecar = prev })

	root, _, _ := gitRepo(t)
	id := "2026-08-29_unresolved_readerr"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"HIGH|internal/ghost/phantom.go:9|`quantumFlux` leaks a handle on every retry|close it in `quantumFlux`|correctness|10|ev|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":1}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{
		"consensus": "off",
		"repo":      root,
	})

	require.Equal(t, float64(1), out["unresolved_filtered"],
		"the reconcile itself must still succeed — the sidecar read is best-effort")
	reported, present := out["unresolved"].([]any)
	require.True(t, present,
		"an unreadable sidecar must no longer cost the client the records this run routed")
	assert.Len(t, reported, 1)
	assert.Contains(t, out["unresolved_read_error"], "unexpected end of JSON input",
		"the reason must ride in the result, not only in the server log")
}

// TestReconcileHandler_UnresolvedStaleDetectsASameCountRewrite closes the gap
// between what unresolved_stale PROMISES and what it detected.
//
// tools.go documents the field as reporting that the persisted sidecar "no longer
// matches the records THIS run routed". A length comparison cannot support that
// claim: a concurrent atcr_reconcile that routes the same NUMBER of DIFFERENT
// findings leaves the field empty, so a client concluding "empty means the
// on-disk artifact equals what I was handed" is wrong — which is the entire
// question this field exists to answer.
//
// The seam stands in for the racing writer, as in the AC5 test above. Do not run
// in parallel — it mutates a package-level seam.
func TestReconcileHandler_UnresolvedStaleDetectsASameCountRewrite(t *testing.T) {
	isolateUserConfig(t)
	prev := readUnresolvedSidecar
	// One record, exactly as many as this run routes, but a different finding —
	// precisely what a concurrent run on a different diff leaves behind.
	readUnresolvedSidecar = func(string) ([]reconcile.JSONFinding, error) {
		return []reconcile.JSONFinding{{
			Severity: "HIGH", File: "internal/other/elsewhere.go", Line: 42,
			Problem: "a different finding entirely", Reviewers: []string{"greta"},
		}}, nil
	}
	t.Cleanup(func() { readUnresolvedSidecar = prev })

	root, _, _ := gitRepo(t)
	id := "2026-09-02_unresolved_same_count"
	dir := filepath.Join(root, ".atcr", "reviews", id)
	writeFindingsFile(t, filepath.Join(dir, "sources", "pool", "raw", "agent", "greta", "findings.txt"),
		"HIGH|internal/ghost/phantom.go:9|`quantumFlux` leaks a handle on every retry|close it in `quantumFlux`|correctness|10|ev|greta")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"aaa","head":"bbb","roster":["greta"],"partial":false}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sources", "pool", "summary.json"),
		[]byte(`{"total":1,"succeeded":1,"failed":0,"partial":false,"total_findings":1}`), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "latest"), []byte(id+"\n"), 0o644))
	cs := connectTest(t, root, fakeCompleter{})

	out := callOK[map[string]any](t, cs, ToolReconcile, map[string]any{
		"consensus": "off",
		"repo":      root,
	})

	require.Equal(t, float64(1), out["unresolved_filtered"])
	assert.Empty(t, out["unresolved_read_error"], "nothing failed to read")
	assert.NotEmpty(t, out["unresolved_stale"],
		"the counts agree but the CONTENT does not: a length check reports nothing here, and the field's contract is about the records")
}

// TestUnresolvedDigest_SurvivesTheJSONRoundTrip is the false-positive guard on
// the content comparison behind unresolved_stale.
//
// The persisted side of that comparison has been through json.Marshal and
// json.Unmarshal; the reported side has not. If any digested field failed to
// round-trip, EVERY reconcile would report a rewrite that never happened — a
// louder and more misleading defect than the same-count rewrite the digest was
// introduced to catch. An unchanged sidecar must digest equal to the records it
// was written from.
func TestUnresolvedDigest_SurvivesTheJSONRoundTrip(t *testing.T) {
	inMemory := []reconcile.JSONFinding{
		{
			Severity: "HIGH", File: "internal/ghost/phantom.go", Line: 9,
			Problem: "(quantumFlux) leaks a handle on every retry", Fix: "close it",
			Category: "correctness", EstMinutes: 10, Evidence: "ev",
			Reviewers: []string{"greta", "bruce"}, Confidence: "MEDIUM",
			PathWarning: "no such file", UnresolvedReason: reconcile.UnresolvedReasonDocShield,
		},
		{
			Severity: "LOW", File: "docs/guide.md", Line: 1,
			Problem: "second record, so ordering is exercised too", Reviewers: []string{"greta"},
		},
	}

	data, err := json.Marshal(inMemory)
	require.NoError(t, err)
	var persisted []reconcile.JSONFinding
	require.NoError(t, json.Unmarshal(data, &persisted))

	assert.Equal(t, unresolvedDigest(inMemory), unresolvedDigest(persisted),
		"an unchanged sidecar must not read as rewritten")

	t.Run("a reordering IS a rewrite", func(t *testing.T) {
		swapped := []reconcile.JSONFinding{persisted[1], persisted[0]}
		assert.NotEqual(t, unresolvedDigest(inMemory), unresolvedDigest(swapped))
	})

	t.Run("a same-count content change IS a rewrite", func(t *testing.T) {
		changed := append([]reconcile.JSONFinding(nil), persisted...)
		changed[0].Line = 10
		assert.NotEqual(t, unresolvedDigest(inMemory), unresolvedDigest(changed))
	})

	t.Run("empty and nil digest alike", func(t *testing.T) {
		assert.Equal(t, unresolvedDigest(nil), unresolvedDigest([]reconcile.JSONFinding{}),
			"a sidecar written as [] and one read back as nil are the same routing")
	})
}

// TestUnresolvedDigest_InvalidUTF8SurvivesTheRoundTrip closes the one field
// transform the round-trip test above cannot see, because all its fixtures are
// valid UTF-8.
//
// encoding/json replaces every INVALID UTF-8 BYTE with U+FFFD on the way out, and
// nothing on the routing path sanitises beforehand (no utf8.Valid / ToValidUTF8
// call exists in internal/stream, internal/reconcile, or reconcile). So a routed
// record carrying an invalid byte in File, Severity or Problem digests one way in
// memory and another on disk, and unresolved_stale fires as a FALSE POSITIVE on
// every reconcile for that review dir — telling each client its artifact was
// raced when nothing raced it. That is the LOUDER failure the digest was
// introduced to avoid, not the quieter one it replaced.
//
// The two-consecutive-bytes case is the one that constrains the fix: json emits
// ONE U+FFFD per invalid BYTE, so anything that collapses a RUN of them
// (strings.ToValidUTF8 does exactly that) still disagrees with the artifact.
func TestUnresolvedDigest_InvalidUTF8SurvivesTheRoundTrip(t *testing.T) {
	for name, bad := range map[string]string{
		"one invalid byte":        "internal/gh\xffost/a.go",
		"two consecutive":         "internal/gh\xff\xfeost/a.go",
		"invalid at end":          "internal/ghost/a.go\xff",
		"truncated multi-byte":    "internal/gh\xe2\x82ost/a.go",
		"lone surrogate encoding": "internal/gh\xed\xa0\x80ost/a.go",
	} {
		t.Run(name, func(t *testing.T) {
			inMemory := []reconcile.JSONFinding{{
				Severity: "HIGH", File: bad, Line: 9,
				Problem: "`quantumFlux` " + bad, UnresolvedReason: bad,
			}}

			data, err := json.Marshal(inMemory)
			require.NoError(t, err)
			var persisted []reconcile.JSONFinding
			require.NoError(t, json.Unmarshal(data, &persisted))
			require.NotEqual(t, inMemory[0].File, persisted[0].File,
				"the premise: json really does rewrite this field, so the digest has to account for it")

			assert.Equal(t, unresolvedDigest(inMemory), unresolvedDigest(persisted),
				"an unchanged sidecar must not read as rewritten just because a field held an invalid byte")
		})
	}
}

// TestJSONRoundTripString_MatchesEncodingJSON is the anti-drift pin on the
// sanitiser. jsonRoundTripString reimplements encoding/json's replacement rule
// rather than calling it, so this asserts the reimplementation against the real
// thing for every shape that exercises the rule — including the valid strings it
// must leave untouched.
func TestJSONRoundTripString_MatchesEncodingJSON(t *testing.T) {
	for _, s := range []string{
		"", "plain ascii", "unicode é ✓ 世界",
		"\xff", "a\xffb", "a\xff\xfeb", "\xff\xff\xff", "trailing\xff",
		"\xe2\x82", "\xed\xa0\x80", "\xf0\x9f\x98", "\xc0\x80",
		"mixed é\xffworld\xe2\x82ok",
	} {
		data, err := json.Marshal(s)
		require.NoError(t, err)
		var back string
		require.NoError(t, json.Unmarshal(data, &back))

		assert.Equal(t, back, jsonRoundTripString(s),
			"jsonRoundTripString must reproduce encoding/json exactly for %q", s)
	}
}

// --- Review-complete observer (epic 41.0 T4) --------------------------------

// recordingReviewObserver records every OnReviewComplete call.
type recordingReviewObserver struct {
	mu      sync.Mutex
	reports []hookobs.ReviewReport
}

func (o *recordingReviewObserver) OnReviewComplete(_ context.Context, rep hookobs.ReviewReport) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reports = append(o.reports, rep)
}

func (o *recordingReviewObserver) calls() []hookobs.ReviewReport {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]hookobs.ReviewReport(nil), o.reports...)
}

// runDetachedReview starts an MCP review with ctx and waits for its detached
// fan-out to finish, so the observer has had its chance to fire.
func runDetachedReview(t *testing.T, ctx context.Context, completer fanout.Completer) (ReviewResult, string, string) {
	t.Helper()
	t.Setenv("ATCR_TEST_KEY", "secret")
	root, base, head := gitRepo(t)
	writeReviewConfig(t, root)

	_, eng, err := buildServer(root, completer, nil)
	require.NoError(t, err)

	_, res, err := eng.handleReview(ctx, nil, ReviewArgs{Base: base, Head: head})
	require.NoError(t, err)
	require.Equal(t, runningStatus, res.Status)
	eng.bg.Wait()
	return res, base, head
}

// TestHandleReview_FiresReviewObserverOnceOnSuccess: a registered ctx observer
// sees exactly one call after a successful review, carrying the review's
// identity, range and fan-out counts.
func TestHandleReview_FiresReviewObserverOnceOnSuccess(t *testing.T) {
	obs := &recordingReviewObserver{}
	ctx := hookobs.WithReviewObserver(context.Background(), obs, io.Discard)

	res, base, head := runDetachedReview(t, ctx, fakeCompleter{resp: validFindings})

	got := obs.calls()
	require.Len(t, got, 1, "a successful MCP review must fire the observer exactly once")
	rep := got[0]
	assert.Equal(t, res.ReviewID, rep.RunID)
	assert.Equal(t, res.ReviewPath, rep.ReviewDir)
	assert.Equal(t, base, rep.Base)
	assert.Equal(t, head, rep.Head)
	assert.Zero(t, rep.PRNumber, "an MCP review is not run for a pull request")
	assert.False(t, rep.Partial)
	assert.Equal(t, 2, rep.AgentsTotal)
	assert.Equal(t, 2, rep.AgentsSucceeded)
	assert.Zero(t, rep.AgentsFailed)
	assert.False(t, rep.Reconciled, "the MCP review handler does not reconcile, so findings are not counted")
}

// TestHandleReview_DoesNotFireReviewObserverOnFailure: a review whose agents all
// fail is not a completed review, so the observer is not called.
func TestHandleReview_DoesNotFireReviewObserverOnFailure(t *testing.T) {
	obs := &recordingReviewObserver{}
	ctx := hookobs.WithReviewObserver(context.Background(), obs, io.Discard)

	runDetachedReview(t, ctx, fakeCompleter{err: errors.New("provider down")})

	assert.Empty(t, obs.calls(), "a failed MCP review must not fire the observer")
}

type panickingReviewObserver struct{}

func (panickingReviewObserver) OnReviewComplete(context.Context, hookobs.ReviewReport) {
	panic("observer boom")
}

// TestHandleReview_PanickingReviewObserverIsContained: a broken hook is
// reported on the writer it was registered with and leaves the review's
// on-disk outcome untouched.
func TestHandleReview_PanickingReviewObserverIsContained(t *testing.T) {
	var stderr bytes.Buffer
	ctx := hookobs.WithReviewObserver(context.Background(), panickingReviewObserver{}, &stderr)

	res, _, _ := runDetachedReview(t, ctx, fakeCompleter{resp: validFindings})

	assert.Contains(t, stderr.String(), "review-complete hook panicked")
	assert.FileExists(t, filepath.Join(res.ReviewPath, "sources", "pool", "summary.json"))
}
