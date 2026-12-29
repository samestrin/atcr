package verify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	reclib "github.com/samestrin/atcr/reconcile"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/gitexec"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// initGitRepo creates a one-commit git repo in a temp dir and returns its path,
// so buildDispatcher's snapshot path can be exercised against a real SHA.
func initGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := gitexec.FixtureCommandContext(context.Background(), dir, args...)
		cmd.Env = append(cmd.Env,
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t.invalid",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t.invalid",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
	}
	run("init", "-q")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
	run("add", "a.go")
	run("commit", "-q", "-m", "init")
	return dir
}

// gitHeadSHA returns the full HEAD commit SHA of repo.
func gitHeadSHA(t *testing.T, repo string) string {
	t.Helper()
	cmd := gitexec.FixtureCommandContext(context.Background(), repo, "rev-parse", "HEAD")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git rev-parse: %s", out)
	return strings.TrimSpace(string(out))
}

// pipelineReview writes a completed, reconciled review dir (reconciled/findings.json,
// reconciled/summary.json, manifest.json) under a temp dir and returns its path.
func pipelineReview(t *testing.T, findings []reconcile.JSONFinding) string {
	t.Helper()
	dir := t.TempDir()
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.MkdirAll(recon, 0o755))
	data, err := json.MarshalIndent(findings, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(recon, reconcile.FindingsJSON), append(data, '\n'), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(recon, reconcile.SummaryJSON), []byte(`{"total_findings":0}`+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, manifestFile),
		[]byte(`{"base":"a","head":"deadbeef","roster":["rev"],"partial":false,"stages":["review"]}`), 0o644))
	return dir
}

// skepticRegistry builds an in-memory registry with one reviewer (model m-rev)
// and one skeptic (model m-skep, function-calling capable), so a finding credited
// to "rev" has an eligible different-model skeptic.
func skepticRegistry() *registry.Registry {
	return &registry.Registry{
		Providers: map[string]registry.Provider{"p": {BaseURL: "http://x.invalid", APIKeyEnv: "K"}},
		Agents: map[string]registry.AgentConfig{
			"rev":  {Provider: "p", Model: "m-rev", Role: registry.RoleReviewer},
			"skep": {Provider: "p", Model: "m-skep", Role: registry.RoleSkeptic, SupportsFC: true},
		},
	}
}

// scriptedHarness returns a harnessFunc serving a scripted completer + fake
// dispatcher, so the pipeline runs end to end without a provider or git snapshot.
func scriptedHarness(content string) harnessFunc {
	return func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return finalChat(content), okDispatcher(), nil, nil
	}
}

// alwaysChat answers every Chat/Complete turn with the same content, so a single
// shared completer serves every skeptic in a multi-vote run identically.
type alwaysChat struct{ content string }

func (a alwaysChat) Complete(_ context.Context, _ llmclient.Invocation) (string, error) {
	return a.content, nil
}

func (a alwaysChat) Chat(_ context.Context, _ llmclient.Invocation, _ []llmclient.Message, _ []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	c := a.content
	return &llmclient.ChatResponse{Message: llmclient.Message{Role: "assistant", Content: &c}, FinishReason: "stop"}, nil
}

// byModelChat answers each skeptic according to its Invocation.Model, so a
// multi-skeptic run can script a different verdict per skeptic (e.g. 2-confirm/
// 1-refute) — unlike alwaysChat, which answers every skeptic identically.
type byModelChat struct{ byModel map[string]string }

func (b byModelChat) Complete(_ context.Context, inv llmclient.Invocation) (string, error) {
	return b.byModel[inv.Model], nil
}

func (b byModelChat) Chat(_ context.Context, inv llmclient.Invocation, _ []llmclient.Message, _ []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	c := b.byModel[inv.Model]
	return &llmclient.ChatResponse{Message: llmclient.Message{Role: "assistant", Content: &c}, FinishReason: "stop"}, nil
}

func readFindings(t *testing.T, dir string) []reconcile.JSONFinding {
	t.Helper()
	f, err := reconcile.ReadReconciledFindings(dir)
	require.NoError(t, err)
	return f
}

// TestRunVerify_ConfirmedPromotesToVerified: a skeptic that confirms a finding
// promotes it to VERIFIED and records a confirmed verdict (AC 03-01 / 04-01).
func TestRunVerify_ConfirmedPromotesToVerified(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"confirmed","reasoning":"checked the line"}`))
	require.NoError(t, err)
	assert.Equal(t, 1, res.FindingsProcessed)
	assert.Equal(t, VerdictCounts{Confirmed: 1}, res.VerdictCounts)

	got := readFindings(t, dir)
	require.NotNil(t, got[0].Verification)
	assert.Equal(t, "confirmed", got[0].Verification.Verdict)
	assert.Equal(t, ConfidenceVerified, got[0].Confidence)
	assert.FileExists(t, filepath.Join(dir, reconciledSubdir, "verification.json"))
}

// TestRunVerify_CancelledContextStopsDispatch: when ctx is already cancelled, the
// skeptic worker pool must bail before enqueuing any job (mirroring the ctx.Err()
// guard in executor.go and debate.go), so no finding is verified or promoted.
func TestRunVerify_CancelledContextStopsDispatch(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before runVerify dispatches any skeptic job

	res, err := runVerify(ctx, dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"confirmed","reasoning":"checked the line"}`))
	require.NoError(t, err)

	// No job should have been dispatched: no verdict recorded and the finding keeps
	// its pre-verification confidence rather than being promoted to VERIFIED.
	assert.Equal(t, VerdictCounts{}, res.VerdictCounts)
	got := readFindings(t, dir)
	assert.Nil(t, got[0].Verification)
	assert.NotEqual(t, ConfidenceVerified, got[0].Confidence)
}

// TestRunVerify_RefutedDemotesToLow: a skeptic that refutes a finding demotes it
// to LOW but retains it (AC 03-01).
func TestRunVerify_RefutedDemotesToLow(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "HIGH", Reviewers: []string{"rev"}},
	})
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"refuted","reasoning":"unreachable"}`))
	require.NoError(t, err)
	assert.Equal(t, VerdictCounts{Refuted: 1}, res.VerdictCounts)
	got := readFindings(t, dir)
	assert.Equal(t, "refuted", got[0].Verification.Verdict)
	assert.Equal(t, reclib.ConfLow, got[0].Confidence)
}

// TestRunVerify_BelowFloorSkipped: a finding below the min-severity floor keeps
// its v1 confidence and never reaches a skeptic (cost control, AC 02-07).
func TestRunVerify_BelowFloorSkipped(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "LOW", File: "a.go", Line: 1, Problem: "nit", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{MinSeverity: "MEDIUM"},
		scriptedHarness(`{"verdict":"confirmed"}`))
	require.NoError(t, err)
	assert.Equal(t, 0, res.FindingsProcessed)
	assert.Nil(t, readFindings(t, dir)[0].Verification)
}

// TestRunVerify_NoEligibleSkeptic: a finding whose only skeptic shares the
// reviewer's model is unverifiable with no_eligible_skeptic, no harness built.
func TestRunVerify_NoEligibleSkeptic(t *testing.T) {
	reg := skepticRegistry()
	reg.Agents["skep"] = registry.AgentConfig{Provider: "p", Model: "m-rev", Role: registry.RoleSkeptic, SupportsFC: true} // same model as rev
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	res, err := runVerify(context.Background(), dir, reg, Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("harness must not be built when no skeptic is eligible")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.FindingsProcessed, "no eligible skeptic: finding must not count as processed")
	assert.Equal(t, VerdictCounts{Unverifiable: 1}, res.VerdictCounts)
	got := readFindings(t, dir)
	assert.Equal(t, "unverifiable", got[0].Verification.Verdict)
	assert.Equal(t, "no_eligible_skeptic", got[0].Verification.Notes)
}

// TestRunVerify_ToolHarnessUnavailable: when the harness cannot be built, an
// eligible finding degrades to unverifiable rather than failing the run.
func TestRunVerify_ToolHarnessUnavailable(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return nil, nil, nil, errors.New("snapshot failed")
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.FindingsProcessed, "harness unavailable: no finding was sent through a live skeptic")
	assert.Equal(t, VerdictCounts{Unverifiable: 1}, res.VerdictCounts)
	assert.Equal(t, "tool_harness_unavailable", readFindings(t, dir)[0].Verification.Notes)
}

func TestRunVerify_ToolHarnessUnavailable_RedactsDetail(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	// Route diagnostics through an injected debug-level logger; even at debug the
	// harness error detail (which carries a path) must not leak to the sink.
	var buf bytes.Buffer
	logger, err := log.New("debug", "text", &buf)
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), logger)

	_, err = runVerify(ctx, dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return nil, nil, nil, errors.New("snapshot failed: /secret/repo/path")
	})
	require.NoError(t, err)

	output := buf.String()
	assert.Contains(t, output, "tool harness unavailable")
	assert.NotContains(t, output, "/secret/repo/path")
}

// TestRunVerify_SkipsAlreadyVerified: without Fresh, a finding that already
// carries a verdict is skipped; with Fresh it is re-verified (AC 04-05).
func TestRunVerify_SkipsAlreadyVerified(t *testing.T) {
	mk := func() string {
		return pipelineReview(t, []reconcile.JSONFinding{{
			Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
			Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "prior"},
		}})
	}

	// Without Fresh: skipped, prior verdict preserved, harness never built.
	dir := mk()
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.FindingsProcessed)
	assert.Equal(t, "confirmed", readFindings(t, dir)[0].Verification.Verdict)

	// With Fresh: re-verified (here refuted), prior verdict overwritten.
	dir = mk()
	res, err = runVerify(context.Background(), dir, skepticRegistry(), Options{Fresh: true},
		scriptedHarness(`{"verdict":"refuted","reasoning":"stale"}`))
	require.NoError(t, err)
	assert.Equal(t, 1, res.FindingsProcessed)
	assert.Equal(t, "refuted", readFindings(t, dir)[0].Verification.Verdict)
}

// TestRunVerify_ThoroughUsesThreeSkeptics: --thorough raises the vote count, so a
// majority of confirms yields confirmed across three skeptics.
func TestRunVerify_ThoroughUsesThreeSkeptics(t *testing.T) {
	reg := skepticRegistry()
	// Three eligible skeptics, all different models from the reviewer.
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return alwaysChat{content: `{"verdict":"confirmed","reasoning":"ok"}`}, okDispatcher(), nil, nil
	}
	res, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)
	assert.Equal(t, VerdictCounts{Confirmed: 1}, res.VerdictCounts)
}

// TestRunVerify_ThoroughMultiSkepticRecordsAllModels: in a --thorough run with
// multiple eligible skeptics, the verification.json model field must name every
// participating skeptic's model, not just the lead (skeptics[0]) model.
func TestRunVerify_ThoroughMultiSkepticRecordsAllModels(t *testing.T) {
	reg := skepticRegistry()
	// skep=m-skep is already in skepticRegistry; add s2=m-s2. Alphabetically
	// SelectEligibleSkeptics returns ["s2","skep"], so the joined Model string is
	// the two winners in selection order: "m-s2, m-skep".
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return alwaysChat{content: `{"verdict":"confirmed","reasoning":"ok"}`}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, readErr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, readErr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	// Exact equality (not substring Contains) pins the full joined value: it locks
	// selection-order, proves dedup, and catches a stray or duplicated model.
	assert.Equal(t, "m-s2, m-skep", vf.Findings[0].Model,
		"every winning skeptic model, joined in selection order and deduped")
}

// TestVerifyFinding_EarlyReturnsRecordEmptyModel locks AC3: neither early-return
// path reaches a skeptic execution, so VerificationResult.Model is "" — a model is
// attributed only to what actually ran (epic 3.1 clarification). Candidate skeptic
// models present on the tool_harness_unavailable path are deliberately NOT recorded.
func TestVerifyFinding_EarlyReturnsRecordEmptyModel(t *testing.T) {
	t.Parallel()
	f := reconcile.JSONFinding{File: "a.go", Line: 1, Problem: "boom"}

	// no_eligible_skeptic: no skeptics at all.
	_, vr, _ := verifyFinding(context.Background(), f, nil, finalChat("{}"), okDispatcher(), false, "")
	assert.Equal(t, "unverifiable", vr.Verdict)
	assert.Equal(t, "no_eligible_skeptic", vr.Reasoning)
	assert.Empty(t, vr.Model, "no skeptic ran → no model attributed")

	// tool_harness_unavailable: skeptics eligible but the dispatcher never built.
	_, vr, _ = verifyFinding(context.Background(), f, []Skeptic{testSkeptic()}, finalChat("{}"), nil, false, "")
	assert.Equal(t, "unverifiable", vr.Verdict)
	assert.Equal(t, "tool_harness_unavailable", vr.Reasoning)
	assert.Empty(t, vr.Model, "skeptics selected but none executed → no model attributed")
}

// TestRunVerify_WinningModelAttribution_TwoConfirmOneRefute locks AC2: in a
// 3-skeptic run where two confirm and one refutes, VerificationResult.Model must
// name only the two winning (confirming) skeptics' models — never the losing
// (refuting) skeptic's model, and never default to skeptics[0].
func TestRunVerify_WinningModelAttribution_TwoConfirmOneRefute(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	// Alphabetical selection: s2(m-s2), s3(m-s3), skep(m-skep). s3 refutes; the
	// other two confirm → winner=confirmed, winners={m-s2, m-skep}.
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byModelChat{byModel: map[string]string{
			"m-s2":   `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-skep": `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-s3":   `{"verdict":"refuted","reasoning":"no"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict)
	// Exact equality (not substring Contains/NotContains) is robust to model-name
	// overlaps (e.g. m-s vs m-s3), locks selection-order dedup, and still proves the
	// refuting skeptic (m-s3) is excluded — it is absent from the pinned full value.
	assert.Equal(t, "m-s2, m-skep", vf.Findings[0].Model)
	// Skeptic names the winning voters in selection order (joinSkeptics over winners).
	assert.Equal(t, "s2, skep", vf.Findings[0].Skeptic)
}

// TestRunVerify_ThreeWayTieRecordsAllParticipantModels locks the tie branch of
// winningAttribution: when three skeptics split 1 confirmed / 1 refuted / 1
// unverifiable, the aggregate is a tie → unverifiable, and Model must name every
// participant — not just the lone unverifiable voter (independent-review MED).
func TestRunVerify_ThreeWayTieRecordsAllParticipantModels(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	// Selection s2(m-s2), s3(m-s3), skep(m-skep): confirmed / refuted / unverifiable.
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byModelChat{byModel: map[string]string{
			"m-s2":   `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-s3":   `{"verdict":"refuted","reasoning":"no"}`,
			"m-skep": `{"verdict":"unverifiable","reasoning":"dunno"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "unverifiable", vf.Findings[0].Verdict, "a 1/1/1 split is a tie → unverifiable")
	for _, m := range []string{"m-s2", "m-s3", "m-skep"} {
		assert.Contains(t, vf.Findings[0].Model, m, "tie must record every participant's model")
	}
	// A tie's Skeptic field names every participant in selection order (joinSkeptics).
	assert.Equal(t, "s2, s3, skep", vf.Findings[0].Skeptic)
}

// TestRunVerify_SkipDropsMismatchedPriorMetadata locks the carry-forward guard: a
// prior verification.json whose verdict no longer matches the current findings.json
// block must NOT lend its Model/DurationMs/TrippedBudgets to the now-different
// outcome (independent-review LOW).
func TestRunVerify_SkipDropsMismatchedPriorMetadata(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "s1"},
	}})
	// Prior verdict is "refuted" — a stale/hand-edited mismatch against the current
	// "confirmed" block; its rich metadata must be dropped, not carried.
	require.NoError(t, WriteVerification(dir, []VerificationResult{{
		File: "a.go", Line: 1, Problem: "boom", Verdict: "refuted", Skeptic: "s1",
		Model: "m-stale", DurationMs: 9999, TrippedBudgets: []string{"timeout_secs"},
	}}))

	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict)
	assert.Empty(t, vf.Findings[0].Model, "mismatched prior verdict must not carry its model")
	assert.Zero(t, vf.Findings[0].DurationMs, "mismatched prior verdict must not carry its duration")
	assert.Empty(t, vf.Findings[0].TrippedBudgets, "mismatched prior verdict must not carry its tripped budgets")
}

// TestRunVerify_SkipPreservesPriorMetadata locks AC4: a finding skipped on a
// re-run (already-verified, no --fresh) must carry Model/DurationMs/TrippedBudgets
// forward from the prior on-disk verification.json rather than re-synthesizing a
// lossy compact record from the findings.json block (which lacks those fields).
func TestRunVerify_SkipPreservesPriorMetadata(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "s1"},
	}})
	// Seed a prior verification.json carrying rich metadata for that finding.
	require.NoError(t, WriteVerification(dir, []VerificationResult{{
		File: "a.go", Line: 1, Problem: "boom", Verdict: "confirmed", Skeptic: "s1",
		Model: "m-prior", Reasoning: "checked the line", DurationMs: 4242, TrippedBudgets: []string{"max_turns"},
	}}))

	// Without --fresh the finding is skipped: the harness must never build, and the
	// rewritten verification.json must retain the prior metadata.
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.FindingsProcessed)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict)
	assert.Equal(t, "m-prior", vf.Findings[0].Model, "skip path must carry prior model")
	assert.Equal(t, 4242, vf.Findings[0].DurationMs, "skip path must carry prior duration")
	assert.Equal(t, []string{"max_turns"}, vf.Findings[0].TrippedBudgets, "skip path must carry prior tripped budgets")
}

// TestRunVerify_StandaloneReVerifyBacksUpVerificationJSONOnly locks Epic 4.7's
// deliberate backup scope (recorded Clarifications: per-file .bak for the
// reconcile-owned findings.json/summary.json is OUT of scope — verify only
// annotates them). A standalone re-verify (atcr verify on an already-reconciled
// review, no reconcile re-run in the same command, so reconciled.bak/ from
// RunReconcile may not exist) rewrites all three reconciled files as one atomic
// group but snapshots ONLY verification.json to verification.json.bak before the
// flush; findings.json/summary.json are overwritten in place with no .bak.
func TestRunVerify_StandaloneReVerifyBacksUpVerificationJSONOnly(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "s1"},
	}})
	// Seed a prior verification.json so the re-verify has something to snapshot.
	// A first-ever write has no prior file, so it leaves no .bak.
	require.NoError(t, WriteVerification(dir, []VerificationResult{{
		File: "a.go", Line: 1, Problem: "boom", Verdict: "confirmed", Skeptic: "s1",
	}}))
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoFileExists(t, filepath.Join(recon, "verification.json.bak"))

	// Standalone re-verify: the already-verified finding is skipped (the harness must
	// never build), but runVerify still rewrites the full reconciled artifact group.
	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)

	// Only verification.json — the verify stage's own output — is snapshotted.
	assert.FileExists(t, filepath.Join(recon, "verification.json.bak"),
		"re-verify must snapshot prior verification.json to verification.json.bak")
	// The reconcile-owned files are overwritten in place with no verify-stage backup.
	assert.NoFileExists(t, filepath.Join(recon, reconcile.FindingsJSON+".bak"),
		"verify must NOT back up reconcile-owned findings.json (Epic 4.7: out of scope)")
	assert.NoFileExists(t, filepath.Join(recon, reconcile.SummaryJSON+".bak"),
		"verify must NOT back up reconcile-owned summary.json (Epic 4.7: out of scope)")
}

// TestRunVerify_MissingReconciledFindings: a review with no findings.json returns
// ErrNoReconciledFindings (the caller renders the reconcile-first guidance).
func TestRunVerify_MissingReconciledFindings(t *testing.T) {
	dir := t.TempDir()
	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, scriptedHarness(`{}`))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNoReconciledFindings))
}

// TestVerify_BuildsProductionHarness: the exported Verify wires the production
// harness; with a finding whose snapshot head is bogus, the harness fails to
// build and the finding degrades to unverifiable — exercising the public entry.
func TestVerify_BuildsProductionHarness(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	res, err := Verify(context.Background(), t.TempDir(), dir, skepticRegistry(), Options{})
	require.NoError(t, err)
	// "deadbeef" is not a resolvable commit in the empty repoRoot, so the snapshot
	// fails and the finding degrades to unverifiable rather than erroring.
	assert.Equal(t, VerdictCounts{Unverifiable: 1}, res.VerdictCounts)
}

// TestVerify_ProductionHarnessSuccess exercises the exported Verify with a real
// git snapshot so the production harness builds a dispatcher successfully; the
// skeptic call then fails against the unreachable provider and the finding
// degrades to unverifiable — covering Verify's harness-success closure.
func TestVerify_ProductionHarnessSuccess(t *testing.T) {
	repo := initGitRepo(t)
	sha := gitHeadSHA(t, repo)
	rev := filepath.Join(repo, "review")
	recon := filepath.Join(rev, reconciledSubdir)
	require.NoError(t, os.MkdirAll(recon, 0o755))
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	}
	data, err := json.MarshalIndent(findings, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(recon, reconcile.FindingsJSON), append(data, '\n'), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(recon, reconcile.SummaryJSON), []byte(`{"total_findings":1}`+"\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(rev, manifestFile),
		[]byte(`{"base":"a","head":"`+sha+`","stages":["review"]}`), 0o644))

	res, err := Verify(context.Background(), repo, rev, skepticRegistry(), Options{})
	require.NoError(t, err)
	assert.Equal(t, VerdictCounts{Unverifiable: 1}, res.VerdictCounts)
}

// TestReadManifestHead covers the manifest head reader's success and error paths.
func TestReadManifestHead(t *testing.T) {
	dir := pipelineReview(t, nil)
	head, err := readManifestHead(dir)
	require.NoError(t, err)
	assert.Equal(t, "deadbeef", head)

	_, err = readManifestHead(t.TempDir()) // no manifest
	assert.Error(t, err)

	bad := t.TempDir() // malformed manifest
	require.NoError(t, os.WriteFile(filepath.Join(bad, manifestFile), []byte("{not json"), 0o644))
	_, err = readManifestHead(bad)
	assert.Error(t, err)
}

// TestRunVerify_EmptyVerdictReverified: a finding whose existing verdict is empty
// (a contract violation, not a trusted cache) is re-verified (AC 04-05 EC2/ES1).
func TestRunVerify_EmptyVerdictReverified(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: ""},
	}})
	res, err := runVerify(context.Background(), dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"confirmed","reasoning":"ok"}`))
	require.NoError(t, err)
	assert.Equal(t, 1, res.FindingsProcessed, "empty verdict is not trusted, finding re-verified")
	assert.Equal(t, "confirmed", readFindings(t, dir)[0].Verification.Verdict)
}

// TestRunVerify_EmitErrorPropagates: a missing summary.json surfaces as an error
// from the summary-update emitter rather than a silent partial success.
func TestRunVerify_EmitErrorPropagates(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	require.NoError(t, os.Remove(filepath.Join(dir, reconciledSubdir, reconcile.SummaryJSON)))
	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"confirmed"}`))
	assert.Error(t, err)
}

// TestRunVerify_ManifestUpdateErrorPropagates: a missing manifest.json surfaces
// as an error from the manifest-stage emitter (no skeptic runs, so the manifest
// is untouched until the stage update).
func TestRunVerify_ManifestUpdateErrorPropagates(t *testing.T) {
	reg := skepticRegistry()
	reg.Agents["skep"] = registry.AgentConfig{Provider: "p", Model: "m-rev", Role: registry.RoleSkeptic} // same model -> no eligible skeptic
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	require.NoError(t, os.Remove(filepath.Join(dir, manifestFile)))
	_, err := runVerify(context.Background(), dir, reg, Options{}, scriptedHarness(`{}`))
	assert.Error(t, err)
}

// TestBuildDispatcher covers the snapshot/jail success path (a real git repo) and
// the missing-head and missing-manifest error paths.
// TestRunVerify_WorkerPoolPreservesOrder verifies that a MaxParallel>1 run
// produces the same per-finding verdict ordering as a serial run.
// byProblemChat answers each skeptic by matching the finding's Problem text in the
// prompt, so a multi-finding pipeline run gets a distinct verdict per finding —
// unlike alwaysChat, which answers identically and so cannot detect a pool that
// mis-routes a result to the wrong finding key.
type byProblemChat struct{ byProblem map[string]string }

func (b byProblemChat) Complete(_ context.Context, _ llmclient.Invocation) (string, error) {
	return "", nil
}

func (b byProblemChat) Chat(_ context.Context, inv llmclient.Invocation, _ []llmclient.Message, _ []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	verdict := `{"verdict":"unverifiable","reasoning":"no matching problem"}`
	for needle, v := range b.byProblem {
		if strings.Contains(inv.Prompt, needle) {
			verdict = v
			break
		}
	}
	c := verdict
	return &llmclient.ChatResponse{Message: llmclient.Message{Role: "assistant", Content: &c}, FinishReason: "stop"}, nil
}

func TestRunVerify_WorkerPoolPreservesOrder(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
		{Severity: "HIGH", File: "b.go", Line: 2, Problem: "leak", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
		{Severity: "HIGH", File: "c.go", Line: 3, Problem: "race", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	}
	reg := skepticRegistry()
	reg.Verify.MaxParallel = 2 // exercise the bounded pool path
	dir := pipelineReview(t, findings)
	// Distinct per-finding verdicts keyed on the finding's Problem text in the prompt:
	// a pool bug that swapped result indices would land a verdict on the wrong file.
	handle := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byProblemChat{byProblem: map[string]string{
			"boom": `{"verdict":"confirmed","reasoning":"ok"}`,
			"leak": `{"verdict":"refuted","reasoning":"no"}`,
			"race": `{"verdict":"unverifiable","reasoning":"dunno"}`,
		}}, okDispatcher(), nil, nil
	}
	res, err := runVerify(context.Background(), dir, reg, Options{}, handle)
	require.NoError(t, err)
	assert.Equal(t, 3, res.FindingsProcessed)
	updated := readFindings(t, dir)
	require.Len(t, updated, 3)
	byFile := map[string]string{}
	for _, f := range updated {
		require.NotNil(t, f.Verification, "every finding must carry a verdict")
		byFile[f.File] = f.Verification.Verdict
	}
	// Each distinct verdict must land on its own finding key — only distinguishable
	// results can catch a mis-ordered pool.
	assert.Equal(t, "confirmed", byFile["a.go"], "a.go's confirmed verdict must land on a.go")
	assert.Equal(t, "refuted", byFile["b.go"], "b.go's refuted verdict must land on b.go")
	assert.Equal(t, "unverifiable", byFile["c.go"], "c.go's unverifiable verdict must land on c.go")
}

func TestBuildDispatcher(t *testing.T) {
	repo := initGitRepo(t)
	sha := gitHeadSHA(t, repo)

	// Success: manifest head = a real commit SHA → snapshot + jail + dispatcher.
	rev := filepath.Join(repo, "review")
	require.NoError(t, os.MkdirAll(rev, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rev, manifestFile),
		[]byte(`{"base":"a","head":"`+sha+`","stages":["review"]}`), 0o644))
	disp, cleanup, err := buildDispatcher(repo, rev, nil, nil, 0)
	require.NoError(t, err)
	require.NotNil(t, disp)
	require.NotNil(t, cleanup)
	cleanup()

	// Error: manifest with an empty head.
	rev2 := filepath.Join(repo, "review2")
	require.NoError(t, os.MkdirAll(rev2, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(rev2, manifestFile),
		[]byte(`{"base":"a","head":"","stages":["review"]}`), 0o644))
	_, _, err = buildDispatcher(repo, rev2, nil, nil, 0)
	assert.Error(t, err)

	// Error: no manifest at all.
	_, _, err = buildDispatcher(repo, t.TempDir(), nil, nil, 0)
	assert.Error(t, err)
}

// TestRunVerify_CorruptPriorNoWarningWhenNoSkippedFindings: a corrupt prior
// verification.json must not print a spurious stderr warning when every finding
// gets a fresh verdict this run (no skipped findings, so the prior is never
// consulted — the warning was firing unconditionally on the eager load).
func TestRunVerify_CorruptPriorNoWarningWhenNoSkippedFindings(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	// Write a corrupt prior verification.json.
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte("{not json"), 0o644))

	// Route diagnostics through an injected debug-level logger so the absence of a
	// prior-unreadable warning is observable on the buffer.
	var buf bytes.Buffer
	logger, err := log.New("debug", "text", &buf)
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), logger)

	_, runErr := runVerify(ctx, dir, skepticRegistry(), Options{},
		scriptedHarness(`{"verdict":"confirmed","reasoning":"checked"}`))
	require.NoError(t, runErr)

	assert.NotContains(t, buf.String(), "class=prior_unreadable",
		"corrupt prior must not warn when no findings are skipped")
}

// TestLogSkepticFailure_SanitizesNewlines verifies that a newline embedded in
// detail does not forge an extra log line (log injection). With the migration to
// the injected logger, the Warn summary and the Debug detail are the only two
// records emitted at debug level; the sanitized detail must not produce a third.
func TestLogSkepticFailure_SanitizesNewlines(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	logSkepticFailure(logger, "sk", "class", "line1\natcr: verify: injected")

	lines := strings.Split(strings.TrimRight(buf.String(), "\n"), "\n")
	require.Len(t, lines, 2, "newline in detail must not forge extra log lines (warn + debug only)")
	for _, ln := range lines {
		assert.Contains(t, ln, "skeptic=sk")
	}
}

// TestRunVerify_CancelledContextSkipsCompleter verifies that a pre-cancelled
// context causes all findings to record unverifiable/context_cancelled without
// ever invoking the chat completer.
func TestRunVerify_CancelledContextSkipsCompleter(t *testing.T) {
	t.Parallel()
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	cc := &fakeChatCompleter{turns: []chatTurn{{content: `{"verdict":"confirmed"}`}}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel before runVerify

	_, err := runVerify(ctx, dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return cc, okDispatcher(), nil, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 0, cc.chatCalls, "pre-cancelled context must not invoke completer")
}

// TestVerifyFinding_TrippedBudgetsNeverNil verifies that TrippedBudgets is
// always initialized to an empty slice (not nil) so JSON serialization emits
// [] rather than null for findings with no tripped budgets.
func TestVerifyFinding_TrippedBudgetsNeverNil(t *testing.T) {
	t.Parallel()
	f := reconcile.JSONFinding{File: "a.go", Line: 1, Problem: "boom"}
	_, vr, _ := verifyFinding(context.Background(), f, []Skeptic{testSkeptic()},
		finalChat(`{"verdict":"confirmed"}`), okDispatcher(), false, "")
	assert.NotNil(t, vr.TrippedBudgets, "TrippedBudgets must be [] not nil")
}

// TestWinningAttribution_MismatchedSlicesNoPanic guards the bounds safety
// invariant: winningAttribution must not panic when perSkeptic is longer than
// skeptics or perTripped (TD-379 / TD-482).
func TestWinningAttribution_MismatchedSlicesNoPanic(t *testing.T) {
	t.Parallel()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("winningAttribution panicked with mismatched slices: %v", r)
		}
	}()
	confirmed := &reclib.Verification{Verdict: "confirmed"}
	// perSkeptic has 2 entries; skeptics has only 1.
	// Without the bounds guard, skeptics[1] causes an index-out-of-range panic.
	_, _ = winningAttribution(
		[]Skeptic{testSkeptic()},
		[]*reclib.Verification{confirmed, confirmed},
		[][]string{nil, nil},
		"confirmed",
	)
}

// TestVerifyFinding_ProgrammingFaultLogged verifies that when invokeSkeptic
// returns a programming-fault error (here: a nil ChatCompleter), verifyFinding
// emits a structured log line through the injected context logger so the
// impossible nil-ctx/cc/disp case is visible if it ever fires, rather than
// silently becoming an ordinary unverifiable record indistinguishable from a
// real budget trip.
func TestVerifyFinding_ProgrammingFaultLogged(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	ctx := log.NewContext(context.Background(), logger)

	// cc=nil with a non-nil dispatcher and an eligible skeptic drives invokeSkeptic
	// into its nil-ChatCompleter programming-fault return inside the vote loop.
	_, vr, _ := verifyFinding(ctx,
		reconcile.JSONFinding{File: "a.go", Line: 1, Problem: "boom"},
		[]Skeptic{testSkeptic()}, nil, okDispatcher(), false, "")

	out := buf.String()
	assert.Equal(t, "unverifiable", vr.Verdict, "a programming fault still yields an unverifiable verdict")
	assert.Contains(t, out, "class=programming_fault",
		"a programming fault must emit a structured log line")
}

// TestRunVerify_MultiSkepticNonFCDegradeParticipates exercises the single-shot
// Complete (degrade) path under multi-vote aggregation: an eligible skeptic with
// SupportsFC=false answers via Complete rather than the Chat tool loop, and its
// verdict must still participate in the fold. Here the non-FC skeptic confirms
// while the FC skeptic refutes → a 1/1 tie → unverifiable (not the FC skeptic's
// lone refuted), and both participants' models are attributed.
func TestRunVerify_MultiSkepticNonFCDegradeParticipates(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep, SupportsFC=true → Chat path
	// s2=m-s2 with SupportsFC=false → engine degrades it to the single-shot
	// Complete path instead of the Chat tool loop.
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic}
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	// byModelChat answers Complete (non-FC s2) and Chat (FC skep) by model: s2
	// confirms via Complete, skep refutes via Chat → 1 confirmed + 1 refuted tie.
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byModelChat{byModel: map[string]string{
			"m-s2":   `{"verdict":"confirmed","reasoning":"degrade path ran"}`,
			"m-skep": `{"verdict":"refuted","reasoning":"chat path ran"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "unverifiable", vf.Findings[0].Verdict,
		"non-FC skeptic's confirmed vote must participate: 1 confirmed + 1 refuted is a tie")
	assert.Contains(t, vf.Findings[0].Model, "m-s2", "degraded non-FC skeptic's model must be attributed")
	assert.Contains(t, vf.Findings[0].Model, "m-skep", "FC skeptic's model must be attributed")
}

// TestRunVerify_WinningModelAttribution_TwoRefuteOneConfirm locks the opposite
// polarity of AC2 from TwoConfirmOneRefute: two refute and one confirms → the
// verdict is refuted and Model names only the two refuters, excluding the
// confirmer. The confirmer here is skeptics[0] (s2, selected first), so this
// also proves attribution never defaults to skeptics[0].
func TestRunVerify_WinningModelAttribution_TwoRefuteOneConfirm(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	// Alphabetical selection: s2(m-s2), s3(m-s3), skep(m-skep). s2 (skeptics[0])
	// confirms and loses; s3 and skep refute → winner=refuted, winners={m-s3, m-skep}.
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byModelChat{byModel: map[string]string{
			"m-s2":   `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-s3":   `{"verdict":"refuted","reasoning":"no"}`,
			"m-skep": `{"verdict":"refuted","reasoning":"no"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "refuted", vf.Findings[0].Verdict)
	assert.Contains(t, vf.Findings[0].Model, "m-s3", "winning (refuting) skeptic model must be recorded")
	assert.Contains(t, vf.Findings[0].Model, "m-skep", "winning (refuting) skeptic model must be recorded")
	assert.NotContains(t, vf.Findings[0].Model, "m-s2", "losing (confirming) skeptics[0] model must NOT be attributed")
	// Skeptic names the winning refuters in selection order (joinSkeptics over winners).
	assert.Equal(t, "s3, skep", vf.Findings[0].Skeptic)
}

// budgetTripChat drives the skeptic whose model == tripModel into an endless
// tool-call loop, so it trips its MaxTurns budget (→ unverifiable with a tripped
// budget), while every other model gets its scripted final verdict. It lets a
// pipeline test place exactly one budget-tripped voter into a multi-skeptic fold.
type budgetTripChat struct {
	tripModel string
	verdicts  map[string]string
}

func (b budgetTripChat) Complete(_ context.Context, inv llmclient.Invocation) (string, error) {
	return b.verdicts[inv.Model], nil
}

func (b budgetTripChat) Chat(_ context.Context, inv llmclient.Invocation, _ []llmclient.Message, _ []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	if inv.Model == b.tripModel {
		// Always request another tool call — the loop never concludes, so the
		// skeptic exhausts its MaxTurns budget.
		return &llmclient.ChatResponse{
			Message: llmclient.Message{Role: "assistant", ToolCalls: []llmclient.ToolCall{{
				ID: "call_1", Type: "function",
				Function: llmclient.FunctionCall{Name: "read_file", Arguments: json.RawMessage(`{}`)},
			}}},
			FinishReason: "tool_calls",
		}, nil
	}
	c := b.verdicts[inv.Model]
	return &llmclient.ChatResponse{Message: llmclient.Message{Role: "assistant", Content: &c}, FinishReason: "stop"}, nil
}

// TestRunVerify_TieRecordsTrippedBudgetFromUnverifiableVoter locks the pipeline
// rule that a tripped budget is surfaced in verification.json when its voter's
// unverifiable verdict is part of the recorded outcome. s2 trips max_turns
// (→ unverifiable), s3 refutes, skep confirms → 1/1/1 tie → unverifiable, and a
// tie attributes every participant, so TrippedBudgets carries s2's max_turns.
func TestRunVerify_TieRecordsTrippedBudgetFromUnverifiableVoter(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true, MaxTurns: intPtr(2)}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return budgetTripChat{tripModel: "m-s2", verdicts: map[string]string{
			"m-s3":   `{"verdict":"refuted","reasoning":"no"}`,
			"m-skep": `{"verdict":"confirmed","reasoning":"yes"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "unverifiable", vf.Findings[0].Verdict, "1 tripped + 1 refuted + 1 confirmed is a tie")
	assert.Contains(t, vf.Findings[0].TrippedBudgets, "max_turns",
		"a tie surfaces the tripped budget of its unverifiable voter")
}

// TestRunVerify_ConfirmedWinnerDropsLoserTrippedBudget locks the converse: when
// the decisive winner is confirmed, a LOSING skeptic's tripped budget is not
// attributed. s2 trips max_turns (→ unverifiable, a loser); s3 and skep confirm
// → confirmed wins, so TrippedBudgets is empty (only winners are credited).
func TestRunVerify_ConfirmedWinnerDropsLoserTrippedBudget(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true, MaxTurns: intPtr(2)}
	reg.Agents["s3"] = registry.AgentConfig{Provider: "p", Model: "m-s3", Role: registry.RoleSkeptic, SupportsFC: true}
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return budgetTripChat{tripModel: "m-s2", verdicts: map[string]string{
			"m-s3":   `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-skep": `{"verdict":"confirmed","reasoning":"yes"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict, "2 confirmed beats 1 tripped-unverifiable")
	assert.Empty(t, vf.Findings[0].TrippedBudgets,
		"a confirmed winner drops a losing skeptic's tripped budget")
}

// TestRunVerify_SkipWithCorruptPriorDropsMetadataAndWarns covers the carry-forward
// guard's priorLoadFailed branch: an already-verified finding (skipped, no --fresh)
// whose prior verification.json is corrupt must keep its verdict but drop all rich
// audit metadata (empty Model / zero DurationMs / empty TrippedBudgets) rather than
// carrying garbage, and the prior-unreadable warning MUST fire — the opposite branch
// of TestRunVerify_CorruptPriorNoWarningWhenNoSkippedFindings (where nothing skips).
func TestRunVerify_SkipWithCorruptPriorDropsMetadataAndWarns(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "s1"},
	}})
	// Corrupt prior verification.json: the finding is skipped, so loadPrior fires and
	// fails — exercising the priorLoadFailed guard rather than a verdict mismatch.
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte("{not json"), 0o644))

	var buf bytes.Buffer
	logger, err := log.New("debug", "text", &buf)
	require.NoError(t, err)
	ctx := log.NewContext(context.Background(), logger)

	_, runErr := runVerify(ctx, dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)
	stderrOutput := buf.String()

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict, "a skipped finding keeps its verdict")
	assert.Empty(t, vf.Findings[0].Model, "a corrupt prior must not lend a model")
	assert.Zero(t, vf.Findings[0].DurationMs, "a corrupt prior must not lend a duration")
	assert.Empty(t, vf.Findings[0].TrippedBudgets, "a corrupt prior must not lend tripped budgets")
	assert.Contains(t, stderrOutput, "class=prior_unreadable",
		"a corrupt prior on the skip path must fire the prior-unreadable warning")
}

// TestRunVerify_LivePathRecordsPositiveDuration locks live duration attribution:
// the live (non-skip) verify path must record a strictly positive DurationMs in
// verification.json. Scripted completers normally return sub-millisecond, so a
// regression hardcoding DurationMs=0 on the live path would pass every other test;
// a deliberate completer delay makes the measured wall-clock provably non-zero.
func TestRunVerify_LivePathRecordsPositiveDuration(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	// A 5ms completer delay guarantees the skeptic call (and thus verifyFinding's
	// measured wall-clock) takes at least 5ms, so DurationMs is reliably >= 5.
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return &fakeChatCompleter{turns: []chatTurn{{delay: 5 * time.Millisecond, content: `{"verdict":"confirmed","reasoning":"ok"}`}}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "confirmed", vf.Findings[0].Verdict)
	assert.Positive(t, vf.Findings[0].DurationMs, "the live verify path must record a non-zero wall-clock duration")
}

// TestRunVerify_OneConfirmOneRefuteTieNamesBothParticipants covers the 1+1 tie
// (1 confirmed + 1 refuted) — the simplest disagreement — which collapses to
// unverifiable. Both Model and Skeptic must name every participant (joinSkeptics
// over all voters on a tie), locking the docstring contract that a tie records
// the full disagreement rather than a lone voter.
func TestRunVerify_OneConfirmOneRefuteTieNamesBothParticipants(t *testing.T) {
	reg := skepticRegistry() // skep=m-skep
	reg.Agents["s2"] = registry.AgentConfig{Provider: "p", Model: "m-s2", Role: registry.RoleSkeptic, SupportsFC: true}
	// Selection s2(m-s2), skep(m-skep): one confirms, one refutes → 1/1 tie.
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return byModelChat{byModel: map[string]string{
			"m-s2":   `{"verdict":"confirmed","reasoning":"yes"}`,
			"m-skep": `{"verdict":"refuted","reasoning":"no"}`,
		}}, okDispatcher(), nil, nil
	}
	_, err := runVerify(context.Background(), dir, reg, Options{Thorough: true}, harness)
	require.NoError(t, err)

	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "unverifiable", vf.Findings[0].Verdict, "a 1 confirmed + 1 refuted split is a tie")
	assert.Equal(t, "s2, skep", vf.Findings[0].Skeptic, "a tie names every participant in selection order")
	assert.Equal(t, "m-s2, m-skep", vf.Findings[0].Model, "a tie attributes every participant's model")
}

// TestRunVerify_StampsStageAndRunID asserts the identity the verify pipeline
// puts on the context that every skeptic and the fix executor inherit.
func TestRunVerify_StampsStageAndRunID(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})

	// Asserted through a completer that records the ctx it is invoked with:
	// that is the ctx every skeptic and the fix executor actually inherit.
	var seen hookobs.Call
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return &ctxRecordingChat{seen: &seen}, okDispatcher(), nil, nil
	}

	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, harness)
	require.NoError(t, err)

	assert.Equal(t, "verify", seen.Stage, "skeptic calls must be attributable to the verify stage")
	assert.Equal(t, filepath.Base(dir), seen.RunID, "a standalone verify supplies its own run id")
	assert.Equal(t, dir, seen.ReviewDir, "a standalone verify supplies the folder it was given, not its basename")
}

// TestRunVerify_DoesNotStealAnOuterRunID: `atcr review --verify` stamps the
// review id first; verify must refine only the stage. Under --output-dir the
// review id and the directory basename genuinely differ, so an overwrite here
// would split one run's records across two ids.
func TestRunVerify_DoesNotStealAnOuterRunID(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "MEDIUM", Reviewers: []string{"rev"}},
	})

	var seen hookobs.Call
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		return &ctxRecordingChat{seen: &seen}, okDispatcher(), nil, nil
	}
	outer := hookobs.WithCall(context.Background(), hookobs.Call{RunID: "2026-07-25_main", Stage: "review"})

	_, err := runVerify(outer, dir, skepticRegistry(), Options{}, harness)
	require.NoError(t, err)

	assert.Equal(t, "2026-07-25_main", seen.RunID, "verify must not resplit the review's records under the dir name")
	assert.Equal(t, dir, seen.ReviewDir, "a chained verify still carries the folder it was given")
	assert.Equal(t, "verify", seen.Stage)
}

// ctxRecordingChat records the call identity on the context of the first turn
// it serves, then answers like finalChat.
type ctxRecordingChat struct {
	seen *hookobs.Call
	mu   sync.Mutex
}

func (c *ctxRecordingChat) record(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen.Stage == "" {
		*c.seen = hookobs.CallFrom(ctx)
	}
}

func (c *ctxRecordingChat) Complete(ctx context.Context, _ llmclient.Invocation) (string, error) {
	c.record(ctx)
	return `{}`, nil
}

func (c *ctxRecordingChat) Chat(ctx context.Context, _ llmclient.Invocation, _ []llmclient.Message, _ []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	c.record(ctx)
	content := `{}`
	return &llmclient.ChatResponse{Message: llmclient.Message{Role: "assistant", Content: &content}, FinishReason: "stop"}, nil
}

// TestRunVerify_SkipDoesNotLendSkepticMetadataToAJudgeVerdict covers the case the
// verdict-equality guard stopped catching.
//
// The guard's stated rule is that "a stale or hand-edited prior with a different
// verdict must not lend its audit metadata to a now-different outcome", and it
// enforced it with EqualFold(prior.Verdict, block.Verdict). That worked while an
// overturned finding left the two artifacts disagreeing: verification.json still
// held the verify verdict, findings.json held the judge's, so the guard fired.
// internal/debate now writes the judge's verdict into verification.json too, which
// makes the two equal BY CONSTRUCTION on an overturn — so on a re-verify without
// --fresh the finding is skipped, the carry-forward fires, and the record again
// claims the judge's refuted was produced by the skeptic's model in the skeptic's
// wall-clock. The mis-attribution becomes self-perpetuating across re-verifies
// instead of being cleared on the first one.
//
// debateJudge is what the rewrite does NOT equalise: it is empty on every record
// the verify stage alone produced.
func TestRunVerify_SkipDoesNotLendSkepticMetadataToAJudgeVerdict(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	// The artifact internal/debate leaves behind after an overturn: the judge's
	// verdict, the superseded skeptic run's model/durationMs, and the judge
	// attribution that says which is which.
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"refuted","skeptic":"otto",
		 "model":"claude-sonnet-4-6","reasoning":"read token.go:42","durationMs":1840,
		 "trippedBudgets":[],"debateJudge":"greta","debateReasoning":"the call site guards the parse"}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "refuted", vf.Findings[0].Verdict, "a skipped finding keeps its verdict")
	assert.Empty(t, vf.Findings[0].Model,
		"the model in the prior ran the skeptic verdict the judge REPLACED — lending it to the judge's outcome is the mis-attribution this guard exists to stop")
	assert.Zero(t, vf.Findings[0].DurationMs,
		"the wall-clock in the prior measured the superseded skeptic run, not the ruling")
	assert.Equal(t, "greta", vf.Findings[0].DebateJudge,
		"the judge attribution is the one piece of the prior that DOES describe the standing verdict, so it carries forward")
}

// TestRunVerify_SkipPreservesUnmodelledPriorKeys pins the pipeline half of the
// unmodelled-key preservation. computeVerificationBytes writes what the pipeline
// hands it, and the pipeline builds each record FRESH from the findings.json block
// and then carries selected fields forward from the prior file — so a key the
// struct does not model is dropped here even once the codec keeps it. The keys
// travel with trippedBudgets: like it, they describe the run the prior recorded,
// not who produced the verdict.
func TestRunVerify_SkipPreservesUnmodelledPriorKeys(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"refuted","skeptic":"otto",
		 "model":"m-x","reasoning":"read token.go:42","durationMs":1840,
		 "trippedBudgets":[],"escalationTier":"tier-2"}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	var doc struct {
		Findings []map[string]any `json:"findings"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	require.Len(t, doc.Findings, 1)
	assert.Equal(t, "tier-2", doc.Findings[0]["escalationTier"],
		"a key the prior carried and this struct does not model must survive the re-emit, not be dropped on every re-verify")
}

// TestRunVerify_NamesWhyTheSkepticModelWasWithheld pins the disambiguator for an
// empty `model`.
//
// Three unrelated histories all leave the field blank: no skeptic ever ran for the
// finding; a debate replaced the verdict, so the carry-forward is withheld on
// purpose (debateJudge says so); or the guard rejected a prior whose verdict no
// longer matches. The third had no marker at all, so it was indistinguishable from
// the first — an absent attribution and a REJECTED one read the same to every
// consumer of the file.
func TestRunVerify_NamesWhyTheSkepticModelWasWithheld(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	// The prior records a DIFFERENT verdict, so its model/durationMs describe a run
	// that no longer produced the recorded outcome and the guard rejects them.
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-x","reasoning":"otto read token.go:42","durationMs":1840,"trippedBudgets":[]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	require.Empty(t, vf.Findings[0].Model, "precondition: the guard rejected the prior, so no model is carried")
	assert.Equal(t, "verdict_shifted", vf.Findings[0].ModelWithheldReason,
		"a REJECTED attribution must be distinguishable from one that never existed")
}

// TestRunVerify_LeavesTheWithheldReasonUnsetWhenThereWasNoPrior is the scope guard
// for the marker above. A first-ever verify withheld nothing — there was no
// attribution to reject — and stamping a reason there would make the field mean
// "blank" rather than "blank for this reason", which is the ambiguity it exists to
// remove.
func TestRunVerify_LeavesTheWithheldReasonUnsetWhenThereWasNoPrior(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	// No verification.json at all: nothing was carried, and nothing was withheld.
	recon := filepath.Join(dir, reconciledSubdir)
	_ = os.Remove(filepath.Join(recon, "verification.json"))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	assert.NotContains(t, string(data), "modelWithheldReason",
		"omitempty must keep the field off a record that withheld nothing, or its presence stops meaning anything")
}

// TestRunVerify_NamesAnUnreadablePriorSeparately keeps the two withheld reasons
// distinct. Collapsing them would move the ambiguity one level down: a prior that
// DISAGREES with the standing verdict and a prior that could not be read at all
// are different facts about the run, and docs/verification.md documents both
// values by name.
func TestRunVerify_NamesAnUnreadablePriorSeparately(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte("{not json"), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	data, rerr := os.ReadFile(filepath.Join(recon, "verification.json"))
	require.NoError(t, rerr)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.Len(t, vf.Findings, 1)
	assert.Equal(t, "prior_unreadable", vf.Findings[0].ModelWithheldReason,
		"an unreadable prior withheld every attribution in the run — saying 'verdict_shifted' would assert a comparison that never happened")
}

// TestRunVerify_TheWithheldReasonSurvivesTheNextReVerify pins the marker's
// lifetime.
//
// A marker that lasts one generation removes no ambiguity: the run that stamps it
// also writes the file the NEXT run reads, and by then the prior's verdict matches
// the block by construction. The carry-forward branch takes over, copies an empty
// model, and — without carrying the reason with it — emits a record byte-identical
// to "no skeptic ever ran". The history is a REJECTED attribution; the bytes say
// there was none. That is the exact confusion this field was added to end, one
// generation later.
func TestRunVerify_TheWithheldReasonSurvivesTheNextReVerify(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-x","reasoning":"otto read token.go:42","durationMs":1840,"trippedBudgets":[]}
	]}`), 0o644))

	noHarness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	}

	// Run B rejects the prior and stamps the reason.
	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, noHarness)
	require.NoError(t, runErr)
	require.Equal(t, "verdict_shifted", readVerificationRecords(t, recon)[0].ModelWithheldReason,
		"precondition: the guard rejected the prior")

	// Run C reads run B's own output. The verdict now matches, so this is the
	// ordinary carry-forward path.
	_, runErr = runVerify(context.Background(), dir, skepticRegistry(), Options{}, noHarness)
	require.NoError(t, runErr)

	got := readVerificationRecords(t, recon)[0]
	require.Empty(t, got.Model, "precondition: there is still no model to carry")
	assert.Equal(t, "verdict_shifted", got.ModelWithheldReason,
		"the model is still empty for the same reason — dropping the marker returns the record to the ambiguity it was added to remove")
}

// readVerificationRecords decodes reconciled/verification.json's findings.
func readVerificationRecords(t *testing.T, reconDir string) []VerificationResult {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(reconDir, "verification.json"))
	require.NoError(t, err)
	var vf VerificationFile
	require.NoError(t, json.Unmarshal(data, &vf))
	require.NotEmpty(t, vf.Findings)
	return vf.Findings
}

// TestRunVerify_ARejectedPriorStillRecordsTheTruncatedRead keeps the truncation
// caveat on the record the SCORE reads.
//
// internal/scorecard excludes a truncated verdict from the reviewer's durable
// survived_skeptic_rate, and it keys that exclusion on trippedBudgets in
// reconciled/verification.json — deliberately, because RunReconcile strips
// findings.json's verification blocks before the scorecard is emitted
// (scorecard.go:543-551). On both reject arms this record was rebuilt with no
// budgets at all, so a confirmed verdict reached from a shortened read was
// republished as a clean one and credited to the reviewer, permanently, with
// nothing left on disk saying otherwise.
//
// The prior's own list is not the answer — it describes a run this guard just
// rejected. The findings.json block's Truncated flag describes THIS verdict, and
// internal/verify sets it from the same voter set it credits budgets from
// (votes.go:64,72), so re-deriving the entry from it restores the same fact.
func TestRunVerify_ARejectedPriorStillRecordsTheTruncatedRead(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"},
		Verification: &reclib.Verification{
			Verdict: "confirmed", Skeptic: "otto", Truncated: true,
		},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	// A prior whose verdict no longer matches: the guard rejects its attribution.
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"refuted","skeptic":"otto",
		 "model":"m-x","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":["tool_budget_bytes"]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	got := readVerificationRecords(t, recon)[0]
	require.Equal(t, "verdict_shifted", got.ModelWithheldReason,
		"precondition: this is the reject arm")
	assert.Contains(t, got.TrippedBudgets, budgetToolBytes,
		"the block still says the verdict was answered from a shortened read — dropping the entry credits a partial read to the reviewer as a full-confidence one")
}

// TestRunVerify_ARejectedPriorAddsNoCaveatToAnUntruncatedVerdict is the scope
// guard for the re-derivation above. The flag is the whole evidence: a block that
// does not carry it describes a verdict reached from a complete read, and
// inventing a budget entry there would exclude a sound verdict from the ratio.
func TestRunVerify_ARejectedPriorAddsNoCaveatToAnUntruncatedVerdict(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers:    []string{"rev"},
		Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"refuted","skeptic":"otto",
		 "model":"m-x","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":["tool_budget_bytes"]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	assert.Empty(t, readVerificationRecords(t, recon)[0].TrippedBudgets,
		"the rejected prior's list belongs to the run this guard rejected — carrying it would caveat a verdict that was never truncated")
}

// TestRunVerify_ExtraPreservationIsScopedToTheSkipPath pins the boundary the Extra
// catch-all actually covers, so the contract on VerificationResult and the code
// cannot drift apart again.
//
// Extra is carried only where a prior record is both present and still describes
// the standing verdict — the skip path. A re-verified finding is rebuilt from this
// run's own vote and carries none, and it CANNOT: reading the prior there would
// fire loadPrior on every --fresh run, which is exactly the eager load
// TestRunVerify_CorruptPriorNoWarningWhenNoSkippedFindings exists to keep out. Nothing
// in-tree writes an unmodelled key today, so this is a documented boundary rather
// than a live loss — but a stage that starts writing one must widen this test
// deliberately, not discover the gap in production.
func TestRunVerify_ExtraPreservationIsScopedToTheSkipPath(t *testing.T) {
	prior := []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-x","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":[],"escalationTier":"tier-2"}
	]}`)
	mk := func() string {
		dir := pipelineReview(t, []reconcile.JSONFinding{{
			Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
			Reviewers: []string{"rev"}, Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto"},
		}})
		require.NoError(t, os.WriteFile(filepath.Join(dir, reconciledSubdir, "verification.json"), prior, 0o644))
		return dir
	}

	// Skip path: the prior stands, so its unmodelled key rides through the re-emit.
	dir := mk()
	_, err := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, err)
	data, rerr := os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	assert.Contains(t, string(data), `"escalationTier": "tier-2"`,
		"the skip path re-emits the record, so a key this struct does not model must survive it")

	// Rich path: this run produced the verdict, and no prior is consulted.
	dir = mk()
	_, err = runVerify(context.Background(), dir, skepticRegistry(), Options{Fresh: true},
		scriptedHarness(`{"verdict":"refuted","reasoning":"stale"}`))
	require.NoError(t, err)
	data, rerr = os.ReadFile(filepath.Join(dir, reconciledSubdir, "verification.json"))
	require.NoError(t, rerr)
	assert.NotContains(t, string(data), "escalationTier",
		"a re-verified record is built from this run's vote — widening this needs the eager prior load the lazy-load guard rules out")
}

// TestRunVerify_TheCarryArmSelfHealsADroppedTruncationCaveat closes the other half
// of the re-derivation above.
//
// The caveat was re-derived on the reject arms only, which makes it FORWARD-only: it
// repairs the record the next time a prior is rejected, and never repairs a record
// already on disk. Once a record carries an empty budget list beside a findings.json
// block saying Truncated:true, the two verdicts agree by construction on every later
// run, so the skip path takes the CARRY arm, `rec.TrippedBudgets = prior.TrippedBudgets`
// copies the empty list forward, and the record can never heal.
//
// internal/scorecard then reads truncatedRead([]) as false and credits a partial-read
// confirm to the reviewer's durable survived_skeptic_rate, permanently. Every artifact
// written by a binary that predates the re-derivation holds exactly that shape, as does
// one from a partly-completed publish, so the healing arm is what the fix is worth.
func TestRunVerify_TheCarryArmSelfHealsADroppedTruncationCaveat(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"},
		Verification: &reclib.Verification{
			Verdict: "confirmed", Skeptic: "otto", Truncated: true,
		},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	// A prior whose verdict MATCHES the block — so the guard accepts it and this is
	// the carry arm — but whose budget list is empty beside a truncated block. This is
	// the stuck shape: nothing on the carry path ever put the entry back.
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-prior","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":[]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	got := readVerificationRecords(t, recon)[0]
	require.Equal(t, "m-prior", got.Model,
		"precondition: the prior was ACCEPTED, so this is the carry arm and not a reject arm")
	assert.Contains(t, got.TrippedBudgets, budgetToolBytes,
		"the block says the verdict was answered from a shortened read; a carry arm that cannot restore the entry copies the empty list forward forever")
}

// The healing must ADD to the carried list, not replace it. max_turns and timeout trips
// are recorded nowhere else — the findings.json flag covers only the byte budget — so a
// re-derivation that overwrote the list would silently drop them on every re-verify.
func TestRunVerify_TheCarryArmAddsTheTruncationCaveatWithoutDroppingOtherTrips(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers: []string{"rev"},
		Verification: &reclib.Verification{
			Verdict: "confirmed", Skeptic: "otto", Truncated: true,
		},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-prior","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":["max_turns"]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	got := readVerificationRecords(t, recon)[0]
	assert.ElementsMatch(t, []string{"max_turns", budgetToolBytes}, got.TrippedBudgets,
		"the carried trips survive the heal: nothing else on disk records a max_turns trip")
}

// The scope guard for the carry-arm heal, matching the one on the reject arms: an
// untruncated block is the evidence that the read was complete, and inventing an entry
// there would exclude a sound verdict from the reviewer's ratio.
func TestRunVerify_TheCarryArmAddsNoCaveatToAnUntruncatedVerdict(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers:    []string{"rev"},
		Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-prior","reasoning":"otto read token.go:42","durationMs":1840,
		 "trippedBudgets":[]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	assert.Empty(t, readVerificationRecords(t, recon)[0].TrippedBudgets,
		"an untruncated block describes a complete read; a caveat invented here excludes a sound verdict from the ratio")
}

// TestRunVerify_TheCarryArmDoesNotPropagateAContradictoryWithheldReason enforces the
// invariant the carry actually relies on instead of assuming it.
//
// The carry's own comment states the precondition — "prior.Model is empty on exactly
// the records that carry a reason" — and then copies the reason without checking it.
// In-tree that holds: only the two reject arms originate a reason and both leave Model
// empty. A hand-edited or foreign verification.json carrying BOTH is outside that
// guarantee, and the copy propagates the contradiction forward on every re-verify —
// where the pre-change behaviour was to drop it, because the record was rebuilt from
// the findings.json block and the reason was simply never re-derived.
//
// A record naming a model AND claiming its attribution was withheld tells a reader two
// incompatible things about the same field, on the artifact the audit trail is read
// from. Self-healing is the safe direction: the model is real evidence, the reason
// contradicts it.
func TestRunVerify_TheCarryArmDoesNotPropagateAContradictoryWithheldReason(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers:    []string{"rev"},
		Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	// Verdict matches, so the guard accepts the prior and this is the carry arm — but
	// the record carries a model AND a withheld reason, which no in-tree arm produces.
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"m-prior","reasoning":"otto read token.go:42","durationMs":1840,
		 "modelWithheldReason":"verdict_shifted","trippedBudgets":[]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	got := readVerificationRecords(t, recon)[0]
	require.Equal(t, "m-prior", got.Model,
		"precondition: this is the carry arm, and the attribution itself still travels")
	assert.Empty(t, got.ModelWithheldReason,
		"a reason beside a named model is a contradiction the record must shed, not carry forward forever")
}

// The scope guard: the carry that the fix above narrows is load-bearing on the shape it
// was written for. A prior with NO model and a reason must still hand the reason on, or
// the marker lasts one generation and the record decays to bytes indistinguishable from
// "no skeptic ran".
func TestRunVerify_TheCarryArmStillCarriesAWithheldReasonBesideABlankModel(t *testing.T) {
	dir := pipelineReview(t, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "a.go", Line: 1, Problem: "boom", Confidence: "VERIFIED",
		Reviewers:    []string{"rev"},
		Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto"},
	}})
	recon := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, os.WriteFile(filepath.Join(recon, "verification.json"), []byte(`{"findings":[
		{"file":"a.go","line":1,"problem":"boom","verdict":"confirmed","skeptic":"otto",
		 "model":"","reasoning":"otto read token.go:42","durationMs":1840,
		 "modelWithheldReason":"verdict_shifted","trippedBudgets":[]}
	]}`), 0o644))

	_, runErr := runVerify(context.Background(), dir, skepticRegistry(), Options{}, func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		t.Fatal("already-verified finding must not invoke the harness")
		return nil, nil, nil, nil
	})
	require.NoError(t, runErr)

	assert.Equal(t, "verdict_shifted", readVerificationRecords(t, recon)[0].ModelWithheldReason,
		"the marker explains the blank it sits beside; dropping it here is the decay the carry exists to prevent")
}
