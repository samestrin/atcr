package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/verify"
)

// Epic 165.2.1 T3: the CI-facing commands on the agent path. github prints a
// TOON receipt of the check run it posted; diff-smell (and the hidden verify
// diff alias) prints its verdict and smells, with every exit code unchanged;
// dedupe is a written exception whose {merged, summary} JSON is the protocol.

func init() {
	suggestionSources[suggestGithub] = []string{"github"}
	suggestionSources[suggestDiffSmell] = []string{"diff-smell"}
	suggestionSources[suggestDiffSmellFound] = []string{"diff-smell"}
}

// TestCIAXI_ModeMatrix: github, diff-smell and the verify diff alias take the
// agent-path default, and --human restores the human output.
func TestCIAXI_ModeMatrix(t *testing.T) {
	for _, path := range []string{"github", "diff-smell", "verify diff"} {
		t.Run(path, func(t *testing.T) {
			isolate(t)
			clearOutputModeEnv(t)
			got, code, stderr := probeAXI(t, path)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assert.True(t, got, "piped is AXI")
			got, code, _ = probeAXI(t, path, "--human")
			require.Equal(t, 0, code)
			assert.False(t, got, "--human is the human output")
		})
	}
}

// --- github ---

// githubCheckServer is a fake GitHub that answers the check-run POST with id
// and counts the POSTs it received.
func githubCheckServer(t *testing.T, id string) (url string, posts func() int) {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/check-runs") {
			n++
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":` + id + `}`))
			return
		}
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() int { return n }
}

func TestGithubAXI_ReceiptReportsTheCheckRun(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fixtureReconciled(t, "2026-12-01_g", twoFindings)
	url, posts := githubCheckServer(t, "4242")

	code, stdout, stderr := mainPiped(t, "github",
		"--repo", "samestrin/atcr", "--sha", "abc123", "--token", "s3cr3t-tok",
		"--api-url", url, "--check-name", "atcr-ci", "2026-12-01_g")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	require.Equal(t, 1, posts())
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "neutral", m["conclusion"], "findings without --fail-on are neutral")
	assert.EqualValues(t, 2, m["findings"])
	assert.Equal(t, "samestrin/atcr", m["repo"])
	assert.Equal(t, "abc123", m["sha"])
	assert.Equal(t, "atcr-ci", m["check_name"])
	assert.EqualValues(t, 4242, m["check_run_id"], "the id GitHub assigned (CreateCheckRunWithID)")
	assert.NotContains(t, m, "url", "the receipt carries no URL")
	assert.Equal(t, []string{"atcr report"}, helpLines(t, m))
	assert.NotContains(t, stdout, "s3cr3t-tok", "the token never reaches stdout")
	assert.NotContains(t, stdout, url, "the --api-url never reaches stdout")
}

// A tripped --fail-on gate keeps its receipt as ok: false and exit 1; the gate
// reason is the stderr line, not a second document.
func TestGithubAXI_GateFailureIsOKFalseExit1(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fixtureReconciled(t, "2026-12-01_f", highFinding)
	url, _ := githubCheckServer(t, "7")

	code, stdout, stderr := mainPiped(t, "github",
		"--repo", "samestrin/atcr", "--sha", "abc123", "--token", "tok",
		"--api-url", url, "--fail-on", "high", "2026-12-01_f")
	require.Equal(t, 1, code)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	assert.Equal(t, "failure", m["conclusion"])
	assert.EqualValues(t, 1, m["findings"])
	assert.EqualValues(t, 7, m["check_run_id"])
	assert.Contains(t, stderr, "1 finding(s) at or above HIGH")
}

// --inline-comments' progress lines move to stderr on the agent path, so stdout
// stays one document.
func TestGithubAXI_InlineNotesStayOffStdout(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fixtureReconciled(t, "2026-12-01_i", highFinding)
	url, _ := githubCheckServer(t, "9")

	code, stdout, stderr := mainPiped(t, "github",
		"--repo", "samestrin/atcr", "--sha", "abc123", "--token", "tok",
		"--api-url", url, "--inline-comments", "--pr", "5", "2026-12-01_i")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 9, m["check_run_id"])
	assert.NotContains(t, stdout, "inline comment")
	assert.Contains(t, stderr, "posted 1 inline comment(s) to samestrin/atcr#5")
}

func TestGithubAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fixtureReconciled(t, "2026-12-01_h", twoFindings)
	url, _ := githubCheckServer(t, "1")

	code, stdout, stderr := mainPiped(t, "github",
		"--repo", "samestrin/atcr", "--sha", "abc123", "--token", "tok",
		"--api-url", url, "--human", "2026-12-01_h")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "posted check \"atcr\" to samestrin/atcr @ abc123: neutral (2 finding(s))\n", stdout)
}

// --- diff-smell ---

func writeSmellDiff(t *testing.T, diff string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "change.diff")
	require.NoError(t, os.WriteFile(p, []byte(diff), 0o644))
	return p
}

func TestDiffSmellAXI_Clean(t *testing.T) {
	p := writeSmellDiff(t, smellCleanDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "diff-smell", "--diff", p)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "clean", m["verdict"])
	assert.EqualValues(t, 0, m["hard"])
	assert.EqualValues(t, 0, m["soft"])
	assert.EqualValues(t, 0, m["count"], "a clean scan is the definitive empty state")
	assert.NotContains(t, m, "dropped", "an uncapped scan carries no dropped field")
	assert.Equal(t, []string{"atcr review"}, helpLines(t, m))
}

func TestDiffSmellAXI_SoftOnly(t *testing.T) {
	p := writeSmellDiff(t, smellSoftDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "diff-smell", "--diff", p, "--fields", "all")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "soft_only", m["verdict"])
	assert.EqualValues(t, 1, m["count"])
	items := m["items"].([]any)
	row := items[0].(map[string]any)
	assert.Equal(t, "soft", row["severity"])
	assert.Equal(t, "suppression", row["type"])
	assert.Equal(t, "foo.go", row["file"])
	assert.EqualValues(t, 2, row["line"])
	assert.Equal(t, []string{"atcr diff-smell --json"}, helpLines(t, m))
}

func TestDiffSmellAXI_Hard(t *testing.T) {
	p := writeSmellDiff(t, smellHardDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "diff-smell", "--diff", p)
	require.Equal(t, 0, code, "without --fail-on a hard verdict still exits 0: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"], "advisory without --fail-on")
	assert.Equal(t, "hard", m["verdict"])
	assert.GreaterOrEqual(t, m["hard"], any(float64(1)))
	types := map[string]bool{}
	for _, it := range m["items"].([]any) {
		types[it.(map[string]any)["type"].(string)] = true
	}
	assert.True(t, types["test_deleted"], "items: %v", m["items"])
	assert.NotContains(t, m, "dropped", "an uncapped scan carries no dropped field")
}

// A scan capped at maxSmells reports how many rows it dropped, so an agent
// does not read the list as complete; the counts stay uncapped.
func TestDiffSmellAXI_CappedScanReportsDropped(t *testing.T) {
	cmd := newDiffSmellCmdNamed("diff-smell")
	var out bytes.Buffer
	cmd.SetOut(&out)
	res := &verify.SmellResult{
		Smells:  []verify.Smell{{Type: "suppression", Severity: "soft", File: "foo.go", Line: 2, Evidence: "//nolint"}},
		Summary: verify.SmellSummary{Soft: 1001, Verdict: "soft_only", Dropped: 1000},
	}

	require.NoError(t, renderSmellAXI(cmd, res, false, smellAXIColumns.all))
	m := decodeAXI(t, out.String())
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1000, m["dropped"])
	assert.EqualValues(t, 1001, m["soft"], "the counts are not capped")
	assert.EqualValues(t, 1, m["count"])
}

// The exit codes are the same in both modes, with and without --fail-on; a
// tripped gate is ok: false on the agent path.
func TestDiffSmellAXI_ExitCodesUnchanged(t *testing.T) {
	cases := []struct {
		name   string
		diff   string
		failOn []string
		code   int
	}{
		{"clean no gate", smellCleanDiff, nil, 0},
		{"soft no gate", smellSoftDiff, nil, 0},
		{"hard no gate", smellHardDiff, nil, 0},
		{"clean fail-on soft", smellCleanDiff, []string{"--fail-on", "soft"}, 0},
		{"soft fail-on hard", smellSoftDiff, []string{"--fail-on", "hard"}, 0},
		{"soft fail-on soft", smellSoftDiff, []string{"--fail-on", "soft"}, 1},
		{"hard fail-on hard", smellHardDiff, []string{"--fail-on", "hard"}, 1},
		{"hard fail-on none", smellHardDiff, []string{"--fail-on", "none"}, 0},
		{"bad fail-on", smellHardDiff, []string{"--fail-on", "HIGH"}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeSmellDiff(t, tc.diff)
			isolate(t)
			clearOutputModeEnv(t)
			args := append([]string{"diff-smell", "--diff", p}, tc.failOn...)

			hCode, _, _ := mainPiped(t, append(args, "--human")...)
			assert.Equal(t, tc.code, hCode, "human exit code")

			code, stdout, stderr := mainPiped(t, args...)
			assert.Equal(t, tc.code, code, "agent-path exit code; stderr: %s", stderr)
			switch tc.code {
			case 2:
				errorDoc(t, stdout, 2)
			case 1:
				m := decodeAXI(t, stdout)
				assert.Equal(t, false, m["ok"], "a tripped gate is ok: false")
				assert.Contains(t, stderr, "at or above --fail-on=")
			default:
				assert.Equal(t, true, decodeAXI(t, stdout)["ok"])
			}
		})
	}
}

// The documented agent form `atcr diff-smell --staged --json` keeps its JSON:
// an explicit --json wins over the agent-path default.
func TestDiffSmellAXI_ExplicitJSONWins(t *testing.T) {
	p := writeSmellDiff(t, smellHardDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "diff-smell", "--diff", p, "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	_, hStdout, _ := runSmell(t, "", "--diff", p, "--json")
	assert.Equal(t, hStdout, stdout, "piped --json is byte-identical to today's JSON")
}

func TestDiffSmellAXI_HumanUnchanged(t *testing.T) {
	p := writeSmellDiff(t, smellSoftDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, _ := mainPiped(t, "diff-smell", "--diff", p, "--human")
	require.Equal(t, 0, code)
	_, want, _ := runSmell(t, "", "--diff", p)
	assert.Equal(t, want, stdout)
	assert.True(t, strings.HasPrefix(stdout, "verdict: soft_only"), stdout)
}

// The hidden verify diff alias shares the command, so it shares the receipt;
// its deprecation note stays on stderr.
func TestDiffSmellAXI_VerifyDiffAlias(t *testing.T) {
	p := writeSmellDiff(t, smellHardDiff)
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := mainPiped(t, "verify", "diff", "--diff", p, "--fail-on", "hard")
	require.Equal(t, 1, code)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	assert.Equal(t, "hard", m["verdict"])
	assert.Contains(t, stderr, "'atcr verify diff' is deprecated")
}

// --- dedupe ---

// dedupe is a written exception: its {merged, summary} JSON is the protocol, so
// a piped run prints the same JSON as an unpiped one and no TOON mode exists.
func TestDedupeAXI_WrittenExceptionKeepsJSON(t *testing.T) {
	clearOutputModeEnv(t)
	root := NewRootCmd()
	c, _, err := root.Find([]string{"dedupe"})
	require.NoError(t, err)
	assert.False(t, hasAXIMode(c), "dedupe has no TOON mode")
	assert.Contains(t, axiExceptions["atcr dedupe"], "{merged, summary} JSON is the protocol")
	def := c.Flags().Lookup("json")
	require.NotNil(t, def)
	assert.Equal(t, "true", def.DefValue, "--json stays the default")

	streams := absPath(t, dedupeClaudeStream) + "," + absPath(t, dedupeGPTStream)
	_, want, _ := execCmdSplit(t, "dedupe", "--streams", streams)
	code, stdout, stderr := mainPiped(t, "dedupe", "--streams", streams)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, stdout, "piped output is byte-identical")
	assert.True(t, strings.HasPrefix(stdout, "{"), stdout)
}
