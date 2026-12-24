package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/benchmark"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/scorecard"
)

// Epic 165.2.1 T2: the benchmark commands and the public exports on the agent
// path. verify and fit print TOON; run, benchmark export and leaderboard export
// keep their JSON document byte-identical on stdout and print a TOON receipt
// only when --output writes the document to a file. Each is tested under a pipe
// and under --human.

func init() {
	suggestionSources[suggestBenchmarkVerify] = []string{"benchmark", "verify"}
	suggestionSources[suggestBenchmarkRun] = []string{"benchmark", "run"}
	suggestionSources[suggestBenchmarkFit] = []string{"benchmark", "fit"}
	suggestionSources[suggestBenchmarkExport] = []string{"benchmark", "export"}
	suggestionSources[suggestLeaderboardExport] = []string{"leaderboard", "export"}
}

// absPath resolves a repo-relative fixture path before isolate moves the cwd.
func absPath(t *testing.T, rel string) string {
	t.Helper()
	p, err := filepath.Abs(rel)
	require.NoError(t, err)
	return p
}

// TestBenchmarkAXI_ModeMatrix: each command takes the agent-path default and
// --human restores the human output. The probe replaces RunE, so the required
// flags only need to parse.
func TestBenchmarkAXI_ModeMatrix(t *testing.T) {
	for path, extra := range map[string][]string{
		"benchmark verify":   {"--suite-path", "x"},
		"benchmark run":      {"--suite-path", "x"},
		"benchmark fit":      {"--in", "x"},
		"benchmark export":   {"--in", "x"},
		"leaderboard export": nil,
	} {
		t.Run(path, func(t *testing.T) {
			isolate(t)
			clearOutputModeEnv(t)
			got, code, stderr := probeAXI(t, path, extra...)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assert.True(t, got, "piped is AXI")
			got, code, _ = probeAXI(t, path, append(append([]string{}, extra...), "--human")...)
			require.Equal(t, 0, code)
			assert.False(t, got, "--human is the human output")
		})
	}
}

// --- verify ---

func TestBenchmarkAXI_VerifyStandard(t *testing.T) {
	dir := writeValidSuite(t)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "verify", "--suite-path", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "mini", m["suite"])
	assert.Equal(t, "1.2.0", m["suite_version"])
	assert.EqualValues(t, 1, m["cases"])
	assert.Equal(t, true, m["valid"])
	assert.Regexp(t, `^[0-9a-f]{64}$`, m["reproducibility_hash"])
	assert.Equal(t, []string{"atcr benchmark run --suite-path <dir>"}, helpLines(t, m))
}

func TestBenchmarkAXI_VerifyRepoStateNamesTheMissingHash(t *testing.T) {
	suite := absPath(t, repoStateMiniPath)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "verify", "--suite-path", suite)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["valid"])
	assert.Equal(t, "not defined for "+benchmark.FormatRepoStateV1+" (standard-v1 only)", m["reproducibility_hash"],
		"the not-defined state is explicit, never an absent key")
}

func TestBenchmarkAXI_VerifyHumanUnchanged(t *testing.T) {
	dir := writeValidSuite(t)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "verify", "--suite-path", dir, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Regexp(t, `^suite "mini" version "1\.2\.0": 1 case, valid\nreproducibility hash: [0-9a-f]{64}\n$`, stdout)
}

// An invalid suite is the error document on stdout, not a half result.
func TestBenchmarkAXI_VerifyInvalidSuiteIsTheErrorDocument(t *testing.T) {
	dir := t.TempDir()
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "verify", "--suite-path", dir)
	require.NotEqual(t, 0, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, code)
	assert.NotEmpty(t, doc["message"])
}

// --- fit ---

func TestBenchmarkAXI_FitOneRowPerPair(t *testing.T) {
	in := absPath(t, filepath.Join("testdata", "benchmark_fit", "t1-json-mode.json"))
	human := runFitReport(t, "t1-json-mode.json")
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "fit", "--in", in, "--fields", "all")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"], "fit is advisory: an unfit pair is not a failed command")
	rows := axiItems(t, m)
	require.Len(t, rows, len(human), "one row per persona + model pair")
	assert.EqualValues(t, len(rows), m["count"])
	assert.Equal(t, []string{
		"calls", "chunks", "failed", "findings_per_replicate", "model", "persona", "reasons",
		"silent_chunks", "timed_out", "tokens_out_per_replicate", "truncated", "unparseable", "verdict",
	}, rowKeys(rows[0]), "verdict and call-health fields; no file or hash field")
	for _, r := range rows {
		want, ok := human[r["persona"].(string)+" + "+r["model"].(string)]
		require.True(t, ok, "row %v is a pair the human report prints", r)
		assert.Equal(t, want.verdict, r["verdict"])
		assert.Equal(t, want.findings, r["findings_per_replicate"])
	}
	assert.NotContains(t, m, "in")
	assert.Equal(t, []string{"atcr benchmark run --suite-path <dir> --replicates <n>"}, helpLines(t, m))
}

func TestBenchmarkAXI_FitHumanUnchanged(t *testing.T) {
	in := absPath(t, filepath.Join("testdata", "benchmark_fit", "t1-json-mode.json"))
	_, want, _ := execCmdSplit(t, "benchmark", "fit", "--in", in)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "benchmark", "fit", "--in", in, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, stdout)
	assert.True(t, strings.HasPrefix(stdout, "PERSONA"))
}

// --- run ---

// stubBenchmarkRun points the run seams at a fixed config, a stub completer and a
// pinned clock, so two runs write the same bytes.
func stubBenchmarkRun(t *testing.T) {
	t.Helper()
	restoreCfg, restoreCompleter, restoreClock := benchmarkLoadConfig, benchmarkNewCompleter, benchmarkRunClock
	t.Cleanup(func() {
		benchmarkLoadConfig, benchmarkNewCompleter, benchmarkRunClock = restoreCfg, restoreCompleter, restoreClock
	})
	cfg := benchCfg([3]string{"greta", "m-greta", "greta"})
	benchmarkLoadConfig = func(string) (*fanout.ReviewConfig, error) { return cfg, nil }
	benchmarkNewCompleter = func(context.Context) fanout.Completer { return stubCompleter{} }
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	benchmarkRunClock = func() time.Time { return at }
}

// Without --output the run-result JSON is stdout, byte-identical under a pipe
// and under --human: no receipt, no TOON.
func TestBenchmarkAXI_RunStdoutIsTheRunResult(t *testing.T) {
	suite := absPath(t, suiteValidPath)
	stubBenchmarkRun(t)
	isolate(t)
	clearOutputModeEnv(t)

	code, piped, stderr := mainPiped(t, "benchmark", "run", "--suite-path", suite)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	code, human, stderr := mainPiped(t, "benchmark", "run", "--suite-path", suite, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, human, piped, "the run-result is the same bytes in both modes")

	var rr benchmark.RunResult
	require.NoError(t, json.Unmarshal([]byte(piped), &rr), "stdout is the run-result JSON: %s", piped)
	want, err := json.MarshalIndent(rr, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(want)+"\n", piped, "today's encoding: two-space indent and a trailing newline")
	assert.Equal(t, "2026-12-01T12:00:00Z", rr.GeneratedAt)
}

// --output (and its --out alias) writes the same bytes to the file and prints a
// TOON receipt on the agent path; --human keeps stdout empty, as today.
func TestBenchmarkAXI_RunOutputPrintsAReceipt(t *testing.T) {
	suite := absPath(t, suiteValidPath)
	stubBenchmarkRun(t)
	isolate(t)
	clearOutputModeEnv(t)

	_, want, _ := mainPiped(t, "benchmark", "run", "--suite-path", suite)
	for _, flag := range []string{"--output", "--out"} {
		t.Run(flag, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "run-result.json")
			code, stdout, stderr := mainPiped(t, "benchmark", "run", "--suite-path", suite, flag, dest)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			data, err := os.ReadFile(dest)
			require.NoError(t, err)
			assert.Equal(t, strings.TrimSuffix(want, "\n"), string(data), "the file is the run-result stdout carries, without its newline, as today")

			m := decodeAXI(t, stdout)
			assert.Equal(t, true, m["ok"])
			assert.Equal(t, dest, m["output"])
			assert.Equal(t, "fixture-mini", m["suite"])
			assert.Equal(t, "1.0.0", m["suite_version"])
			assert.EqualValues(t, 2, m["cases"])
			assert.EqualValues(t, 1, m["reviewers"])
			assert.EqualValues(t, 0, m["case_failures"])
			assert.Equal(t, []string{
				"atcr benchmark export --in <run-result.json>",
				"atcr benchmark fit --in <run-result.json>",
			}, helpLines(t, m))
		})
	}
	t.Run("--human", func(t *testing.T) {
		dest := filepath.Join(t.TempDir(), "run-result.json")
		code, stdout, stderr := mainPiped(t, "benchmark", "run", "--suite-path", suite, "--output", dest, "--human")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Empty(t, stdout)
		data, err := os.ReadFile(dest)
		require.NoError(t, err)
		assert.Equal(t, strings.TrimSuffix(want, "\n"), string(data))
	})
}

// A strict exit gate that trips after the file is written keeps the receipt,
// marked ok: false; the gate error goes to stderr since stdout has a payload.
func TestBenchmarkRunReceipt_GateFailureIsNotOK(t *testing.T) {
	rr := &benchmark.RunResult{Suite: "s", SuiteVersion: "1", SuiteCaseIDs: []string{"a", "b"},
		CaseFailures: []benchmark.CaseFailure{{CaseID: "a"}}}
	r := benchmarkRunReceipt(invocation{}, "/x/rr.json", rr, assert.AnError)
	assert.True(t, r.Failed)
	r = benchmarkRunReceipt(invocation{}, "/x/rr.json", rr, nil)
	assert.False(t, r.Failed)
}

// --- benchmark export ---

func TestBenchmarkAXI_ExportStdoutIsTheSubmission(t *testing.T) {
	in := writeRunResult(t)
	isolate(t)
	clearOutputModeEnv(t)

	code, piped, stderr := mainPiped(t, "benchmark", "export", "--in", in)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	code, human, _ := mainPiped(t, "benchmark", "export", "--in", in, "--human")
	require.Equal(t, 0, code)
	assert.Equal(t, human, piped, "the submission is the same bytes in both modes")
	_, buffered, _ := execCmdSplit(t, "benchmark", "export", "--in", in)
	assert.Equal(t, buffered, piped, "and the same bytes as a non-AXI run")
	assert.True(t, json.Valid([]byte(piped)), piped)
}

func TestBenchmarkAXI_ExportOutputPrintsAReceipt(t *testing.T) {
	in := writeRunResult(t)
	isolate(t)
	clearOutputModeEnv(t)
	_, want, _ := mainPiped(t, "benchmark", "export", "--in", in)

	dest := filepath.Join(t.TempDir(), "nested", "submission.json")
	code, stdout, stderr := mainPiped(t, "benchmark", "export", "--in", in, "--output", dest)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	data, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSuffix(want, "\n"), string(data), "the file is the document stdout carries, as today")

	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, dest, m["output"])
	assert.Equal(t, "mini", m["suite"])
	assert.Equal(t, "1.2.0", m["suite_version"])
	assert.EqualValues(t, 2, m["submission_schema"])
	assert.EqualValues(t, 1, m["reviewers"])
	assert.Equal(t, []string{"atcr benchmark verify --suite-path <dir>"}, helpLines(t, m))

	code, stdout, _ = mainPiped(t, "benchmark", "export", "--in", in, "--output", dest, "--human")
	require.Equal(t, 0, code)
	assert.Empty(t, stdout, "--human keeps today's silent --output")
}

// --- leaderboard export ---

func TestLeaderboardAXI_ExportStdoutIsTheSubmission(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	storeLeaderboardRec(t, 1, "bruce", "claude-sonnet-4-6")
	pinLeaderboardExportClock(t, time.Now().UTC().Truncate(time.Second))

	code, piped, stderr := mainPiped(t, "leaderboard", "export")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	code, human, _ := mainPiped(t, "leaderboard", "export", "--human")
	require.Equal(t, 0, code)
	assert.Equal(t, human, piped)
	_, buffered, _ := execCmdSplit(t, "leaderboard", "export")
	assert.Equal(t, buffered, piped)
	assert.True(t, json.Valid([]byte(piped)), piped)
}

func TestLeaderboardAXI_ExportOutputPrintsAReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	storeLeaderboardRec(t, 1, "bruce", "claude-sonnet-4-6")
	storeLeaderboardRec(t, 2, "diana", "gpt-4o")
	pinLeaderboardExportClock(t, time.Now().UTC().Truncate(time.Second))
	_, want, _ := mainPiped(t, "leaderboard", "export")

	dest := filepath.Join(t.TempDir(), "submission.json")
	code, stdout, stderr := mainPiped(t, "leaderboard", "export", "--output", dest)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	data, err := os.ReadFile(dest)
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSuffix(want, "\n"), string(data))

	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, dest, m["output"])
	assert.EqualValues(t, 2, m["submission_schema"])
	assert.EqualValues(t, 2, m["reviewers"])
	assert.Equal(t, []string{"atcr leaderboard"}, helpLines(t, m))

	code, stdout, _ = mainPiped(t, "leaderboard", "export", "--output", dest, "--human")
	require.Equal(t, 0, code)
	assert.Empty(t, stdout)
}

// The empty store stays a failure: on the agent path it is the error document.
func TestLeaderboardAXI_ExportEmptyStoreIsTheErrorDocument(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := mainPiped(t, "leaderboard", "export")
	require.Equal(t, 1, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 1)
	assert.Regexp(t, regexp.MustCompile(`no scorecard data yet`), doc["message"])
}

// receiptFromValues calls writeExportReceipt directly on a bare command in AXI
// mode, with the --in/--output flags the command run set so the help line matches.
func receiptFromValues(t *testing.T, key suggestionKey, flags map[string]string, output string, schema, reviewers int, identity ...toon.Field) string {
	t.Helper()
	cmd := &cobra.Command{Use: "export"}
	for name, v := range flags {
		cmd.Flags().String(name, "", "")
		require.NoError(t, cmd.Flags().Set(name, v))
	}
	cmd.SetContext(newAXIContext(context.Background(), true))
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	require.NoError(t, writeExportReceipt(cmd, key, output, schema, reviewers, identity...))
	return buf.String()
}

// The receipt is built from the value that was encoded, never by re-parsing the
// written file: with a document at --output that is not JSON at all, the receipt
// writer still prints the receipt the real export printed for the same fixture.
func TestExportReceipt_DoesNotReparseTheWrittenDocument(t *testing.T) {
	t.Run("benchmark", func(t *testing.T) {
		in := writeRunResult(t)
		isolate(t)
		clearOutputModeEnv(t)
		dest := filepath.Join(t.TempDir(), "submission.json")
		code, want, stderr := mainPiped(t, "benchmark", "export", "--in", in, "--output", dest)
		require.Equal(t, 0, code, "stderr: %s", stderr)

		require.NoError(t, os.WriteFile(dest, []byte("not json {"), 0o600))
		got := receiptFromValues(t, suggestBenchmarkExport,
			map[string]string{"in": in, "output": dest}, dest, 2, 1,
			toon.Field{Key: "suite", Value: "mini"},
			toon.Field{Key: "suite_version", Value: "1.2.0"})
		assert.Equal(t, want, got)
	})
	t.Run("leaderboard", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		storeLeaderboardRec(t, 1, "bruce", "claude-sonnet-4-6")
		storeLeaderboardRec(t, 2, "diana", "gpt-4o")
		pinLeaderboardExportClock(t, time.Now().UTC().Truncate(time.Second))
		dest := filepath.Join(t.TempDir(), "submission.json")
		code, want, stderr := mainPiped(t, "leaderboard", "export", "--output", dest)
		require.Equal(t, 0, code, "stderr: %s", stderr)

		require.NoError(t, os.WriteFile(dest, []byte("not json {"), 0o600))
		got := receiptFromValues(t, suggestLeaderboardExport,
			map[string]string{"output": dest}, dest, scorecard.SubmissionSchema, 2)
		assert.Equal(t, want, got)
	})
}
