package cli

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
)

// Debt previews and help[] (epic 165.1.1 T4, Exceptions 5 and 10): debt clean,
// filter and group cut a long problem or fix with its full size and print it
// whole under --full; the four debt AXI renderers end with help[] next steps,
// and a capped debt filter leads them with the --max 0 rerun.

const debtPreviewSuffix = "... (truncated: true, full size: 1200 chars; --full prints it whole)"

// longDebtStore is a store of one open quick-win whose problem and fix are each
// 1200 runes long.
func longDebtStore(t *testing.T) string {
	t.Helper()
	r := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
		Severity: "HIGH", File: "internal/api/a.go", Line: 1, EstMinutes: 5, Confidence: "high",
		Problem: strings.Repeat("p", 1200), Fix: strings.Repeat("f", 1200), Category: "cat",
	}
	r.StampID()
	return writeLocalDebt(t, r)
}

func TestDebtPreviews_LongProblemAndFixCutWithSizeAndFullRestores(t *testing.T) {
	for _, sub := range []string{"filter", "clean", "group"} {
		t.Run(sub, func(t *testing.T) {
			dir := longDebtStore(t)
			args := []string{"debt", sub, "--dir", dir, "--axi", "--fields", "id,problem,fix"}
			if sub == "group" {
				args = append(args, "--min-group-size", "1")
			}
			code, out, _ := execCmdSplit(t, args...)
			require.Equal(t, 0, code, out)
			assert.Contains(t, out, strings.Repeat("p", 497)+debtPreviewSuffix)
			assert.Contains(t, out, strings.Repeat("f", 497)+debtPreviewSuffix)
			assert.NotContains(t, out, strings.Repeat("p", 498))

			code, out, _ = execCmdSplit(t, append(args, "--full")...)
			require.Equal(t, 0, code, out)
			assert.Contains(t, out, strings.Repeat("p", 1200))
			assert.Contains(t, out, strings.Repeat("f", 1200))
			assert.NotContains(t, out, "full size:")
		})
	}
}

// TestDebtPreviews_ShortCellsUncut: a cell within the cap carries no hint.
func TestDebtPreviews_ShortCellsUncut(t *testing.T) {
	code, out, _ := execCmdSplit(t, "debt", "filter", "--dir", debtFilterStore(t), "--axi", "--mode", "all")
	require.Equal(t, 0, code)
	assert.NotContains(t, out, "full size:")
}

// TestDebtPreviews_FullRefusedOffAXI: --full only changes AXI cells, so with
// JSON output it is a usage error rather than a flag that silently does nothing.
func TestDebtPreviews_FullRefusedOffAXI(t *testing.T) {
	dir := longDebtStore(t)
	for _, sub := range []string{"filter", "clean", "group"} {
		root := NewRootCmd()
		root.SetArgs([]string{"debt", sub, "--dir", dir, "--json", "--full"})
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		err := root.ExecuteContext(context.Background())
		assert.Equalf(t, exitUsage, exitCode(err), "debt %s --json --full", sub)
		assert.ErrorContainsf(t, err, "--full applies only to axi output", "debt %s", sub)
	}
}

// TestDebtAXIHelp_EachRendererEndsWithHelp: each debt view ends with its next
// steps. The steps are bare commands, as every debt step is: a store path is
// free text, not on carryAllowlist.
func TestDebtAXIHelp_EachRendererEndsWithHelp(t *testing.T) {
	filterDir := debtFilterStore(t)
	cleanDir := debtCleanStore(t)
	groupDir := debtGroupStore(t)
	validateDir, root := debtValidateStore(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"filter", []string{"debt", "filter", "--dir", filterDir, "--mode", "all"},
			"help[2]: atcr debt validate,atcr debt resolve <id>\n"},
		{"clean", []string{"debt", "clean", "--dir", cleanDir},
			"help[2]: atcr debt filter,atcr debt group\n"},
		{"group", []string{"debt", "group", "--dir", groupDir},
			"help[2]: atcr debt filter,atcr debt resolve <id>\n"},
		{"validate", []string{"debt", "validate", "--dir", validateDir, "--root", root},
			"help[2]: atcr debt resolve <id> --status unreproducible --reason <reason>,atcr debt filter\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out, _ := execCmdSplit(t, append(c.args, "--axi")...)
			require.Equal(t, 0, code, out)
			// Matched as text: goaxi.Decode cannot read debt group's nested
			// item tables (a decoder gap logged as tech debt), so the suffix
			// is the check every case shares.
			assert.True(t, strings.HasSuffix(out, c.want), "%q", out)
			assert.Equal(t, 1, strings.Count(out, "help["), "one help[] block")
			// Off AXI the JSON document stays one value with no help.
			code, out, _ = execCmdSplit(t, append(c.args, "--json")...)
			require.Equal(t, 0, code, out)
			assert.NotContains(t, out, "help")
		})
	}
}

// TestDebtFilterAXIHelp_CappedLeadsWithMaxZero: a filter whose --max cap hides
// matched items leads help[] with the same selection rerun under --max 0.
func TestDebtFilterAXIHelp_CappedLeadsWithMaxZero(t *testing.T) {
	dir := debtFilterStore(t)
	code, out, _ := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--severity", "HIGH,LOW", "--max", "3", "--full")
	require.Equal(t, 0, code, out)
	doc := decodeAXI(t, out)
	help := helpLines(t, doc)
	require.NotEmpty(t, help)
	assert.Equal(t, []string{
		"atcr debt filter --axi --max 0 --store <store> --mode=all --severity=HIGH,LOW --full",
		"atcr debt validate",
		"atcr debt resolve <id>",
	}, help)

	// Uncapped (--max 0, or a cap the matches fit): no rerun hint.
	for _, max := range []string{"0", "10"} {
		code, out, _ = execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--max", max)
		require.Equal(t, 0, code, out)
		assert.NotContains(t, out, "--max 0", "--max %s", max)
	}
}

// TestDebtFilterMaxZeroStep: the rerun repeats the validated selection flags in
// a fixed order, sanitized and quoted by carryValue; a store named by --store or
// the deprecated --dir is a placeholder, and --full=false is not carried.
func TestDebtFilterMaxZeroStep(t *testing.T) {
	assert.Equal(t, "atcr debt filter --axi --max 0", debtFilterMaxZeroStep(invocation{Flags: map[string]string{"max": "3"}}))
	assert.Equal(t, "atcr debt filter --axi --max 0 --store <store> --status=deferred --fields='id, problem'",
		debtFilterMaxZeroStep(invocation{Flags: map[string]string{
			"dir": "/s/x y", "fields": "id, problem", "status": "deferred", "full": "false",
		}}))
	assert.Equal(t, "atcr debt filter --axi --max 0 --store <store> --confidence=high",
		debtFilterMaxZeroStep(invocation{Flags: map[string]string{"store": "/s", "dir": "/t", "confidence": "high"}}))
}
