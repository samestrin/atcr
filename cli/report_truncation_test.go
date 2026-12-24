package cli

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/reconcile"
)

// longFindingJSON is one finding whose problem is n runes long.
func longFindingJSON(t *testing.T, n int) string {
	t.Helper()
	data, err := json.Marshal([]reconcile.JSONFinding{{Severity: "HIGH", File: "a.go", Line: 1,
		Problem: strings.Repeat("p", n), Category: "bug", Confidence: "HIGH"}})
	require.NoError(t, err)
	return string(data)
}

// TestReportCmd_AXICutCellCarriesSizeAndFullRestoresIt is Exception 3: a long
// finding is cut with its full size, and --full prints it whole.
func TestReportCmd_AXICutCellCarriesSizeAndFullRestoresIt(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", longFindingJSON(t, 1200))

	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "r")
	require.Equal(t, 0, code)
	assert.Contains(t, out, strings.Repeat("p", 497)+"... (truncated: true, full size: 1200 runes; --full prints it whole)")
	assert.NotContains(t, out, strings.Repeat("p", 498))

	code, out, _ = execCmdSplit(t, "report", "--format", "axi", "--full", "r")
	require.Equal(t, 0, code)
	assert.Contains(t, out, strings.Repeat("p", 1200))
	assert.NotContains(t, out, "full size:")
}

// TestReportCmd_FullRefusedOutsideStandardAXI: --full changes only standard AXI
// cells, so on md, JSON or legacy pipe output it is a usage error rather than a
// flag that silently does nothing (the --fields rule).
func TestReportCmd_FullRefusedOutsideStandardAXI(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", longFindingJSON(t, 10))
	for _, format := range []string{"md", "json", "pipe"} {
		root := NewRootCmd()
		root.SetArgs([]string{"report", "--format", format, "--full", "r"})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		err := root.ExecuteContext(context.Background())
		assert.Equalf(t, 2, exitCode(err), "--format %s --full", format)
		assert.ErrorContainsf(t, err, "--full applies only to standard AXI output", "--format %s", format)
	}
}

// TestReportCmd_AXICappedHelpNamesMaxLines is Exception 4: a row-capped report
// ends with a help[] step that names ATCR_AXI_MAX_LINES at a value that emits
// every row, ahead of the usual next steps.
func TestReportCmd_AXICappedHelpNamesMaxLines(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", manyFindingsJSON(t, 20))
	t.Setenv("ATCR_AXI_MAX_LINES", "5")

	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "r")
	require.Equal(t, 0, code)
	assert.True(t, strings.HasSuffix(out, "\ntruncated: true\n"+
		"help[3]: ATCR_AXI_MAX_LINES=21 atcr report <id> --format axi,atcr debt list,atcr verify <id>\n"), "%q", out)

	// --full is part of the remainder's command when this run asked for it.
	code, out, _ = execCmdSplit(t, "report", "--format", "axi", "--full", "r")
	require.Equal(t, 0, code)
	assert.Contains(t, out, "help[3]: ATCR_AXI_MAX_LINES=21 atcr report <id> --format axi --full,")

	// --fields is carried too, so the remainder comes back in the same columns.
	code, out, _ = execCmdSplit(t, "report", "--format", "axi", "--fields=id,problem", "r")
	require.Equal(t, 0, code)
	assert.Contains(t, out, `help[3]: "ATCR_AXI_MAX_LINES=21 atcr report <id> --format axi --fields=id,problem",`)
}

// TestReportCmd_AXIUncutCarriesNoHints: a report that fits its cap and has no
// long cell carries neither hint.
func TestReportCmd_AXIUncutCarriesNoHints(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", manyFindingsJSON(t, 3))
	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "r")
	require.Equal(t, 0, code)
	assert.NotContains(t, out, "ATCR_AXI_MAX_LINES")
	assert.NotContains(t, out, "truncated: true")
	assert.NotContains(t, out, "full size:")
	assert.True(t, strings.HasSuffix(out, "\ntruncated: false\n"+wantReportHelp))
}

// TestAXIMaxLinesStep_CarriesFieldsSanitized: the carried --fields value goes
// through carryValue, so one that is not a plain shell word is quoted, and an
// invocation without --fields or --full gives the bare rerun.
func TestAXIMaxLinesStep_CarriesFieldsSanitized(t *testing.T) {
	assert.Equal(t, "ATCR_AXI_MAX_LINES=21 atcr report <id> --format axi",
		axiMaxLinesStep(20, invocation{Flags: map[string]string{}}))
	assert.Equal(t, "ATCR_AXI_MAX_LINES=21 atcr report <id> --format axi --fields='id, problem' --full",
		axiMaxLinesStep(20, invocation{Flags: map[string]string{"fields": "id,\tproblem", "full": "true"}}))
}
