package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
)

// The severity-by-group matrix of `debt dashboard` (epic 190 T3).

const matrixHeading = "## Open Items by Severity and Group\n\n"

// matrixJSON is the part of the --json document the matrix tests read.
type matrixJSON struct {
	Totals struct {
		Open int `json:"open"`
	} `json:"totals"`
	BySeverity []struct {
		Severity string `json:"severity"`
		Open     int    `json:"open"`
	} `json:"by_severity"`
	Matrix struct {
		Groups []string `json:"groups"`
		Rows   []struct {
			Severity string `json:"severity"`
			Open     []int  `json:"open"`
			Total    int    `json:"total"`
		} `json:"rows"`
		Totals struct {
			Open  []int `json:"open"`
			Total int   `json:"total"`
		} `json:"totals"`
	} `json:"open_by_severity_and_group"`
}

// renderMatrix runs the production command over recs in both formats and returns
// the Markdown matrix section, without its heading, and the parsed JSON.
func renderMatrix(t *testing.T, recs ...localdebt.Record) (string, matrixJSON) {
	t.Helper()
	dir := writeLocalDebt(t, recs...)
	md, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	_, section, ok := strings.Cut(md, matrixHeading)
	require.True(t, ok, "the dashboard has the matrix section:\n%s", md)
	section, _, _ = strings.Cut(section, "\n## ")

	out, _, err := runDebtSplit(t, "dashboard", "--dir", dir, "--json")
	require.NoError(t, err)
	var doc matrixJSON
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	return section, doc
}

// assertMatrixAgrees pins the matrix to the counts the dashboard already shows:
// one row per By Severity row, whose cells and total are that row's Open count,
// and column totals that are the sums of their columns and add up to Open.
func assertMatrixAgrees(t *testing.T, doc matrixJSON) {
	t.Helper()
	require.Len(t, doc.Matrix.Rows, len(doc.BySeverity))
	columns := make([]int, len(doc.Matrix.Groups))
	for i, row := range doc.Matrix.Rows {
		want := doc.BySeverity[i]
		assert.Equal(t, want.Severity, row.Severity)
		require.Len(t, row.Open, len(columns))
		sum := 0
		for c, n := range row.Open {
			sum += n
			columns[c] += n
		}
		assert.Equal(t, want.Open, sum, "%s cells", row.Severity)
		assert.Equal(t, want.Open, row.Total, "%s total", row.Severity)
	}
	assert.Equal(t, columns, doc.Matrix.Totals.Open, "column totals")
	sum := 0
	for _, n := range doc.Matrix.Totals.Open {
		sum += n
	}
	assert.Equal(t, doc.Totals.Open, sum, "the column totals add up to Open")
	assert.Equal(t, doc.Totals.Open, doc.Matrix.Totals.Total)
}

func TestDebtDashboard_SeverityByGroupMatrix(t *testing.T) {
	const ts = "2026-06-13T09:00:00Z"
	line := 0
	item := func(status, sev, file string) localdebt.Record {
		line++
		return mkDebtRecord(status, sev, file, line, ts)
	}
	recs := []localdebt.Record{
		// Exactly the minimum of 3, one of them CRITICAL: it counts in its path
		// theme, since the severity already has a row.
		item("", "CRITICAL", "internal/cli/a.go"),
		item("", "HIGH", "internal/cli/deep/b.go"),
		item("", "LOW", "./Internal/cli/c.go"),
		// The largest theme, so the first column.
		item("", "HIGH", "cmd/atcr/a.go"),
		item("", "HIGH", "cmd/atcr/b.go"),
		item("", "MEDIUM", "cmd/atcr/c.go"),
		item("", "BLOCKER", "cmd/atcr/d.go"), // off-enum: the (unknown) row
		// Two open items: under the minimum, and items that are not open do not
		// raise the theme to it.
		item("", "HIGH", "pkg/small/a.go"),
		item("", "LOW", "pkg/small/b.go"),
		item(localdebt.StatusDeferred, "HIGH", "pkg/small/c.go"),
		item(localdebt.StatusAttemptsExhausted, "HIGH", "pkg/small/d.go"),
		item(localdebt.StatusResolved, "HIGH", "pkg/small/e.go"),
		// No path, so no path theme, however many share a category.
		item("", "MEDIUM", ""),
		item("", "MEDIUM", ""),
		item("", "MEDIUM", ""),
	}
	// The fold decides: this id was open and is resolved now.
	closed := item("", "CRITICAL", "cmd/atcr/e.go")
	resolved := closed
	resolved.Status, resolved.RunID, resolved.Timestamp = localdebt.StatusResolved, "2026-07-run", "2026-07-01T00:00:00Z"
	recs = append(recs, closed, resolved)

	md, doc := renderMatrix(t, recs...)
	assert.Equal(t, `| Severity | cmd-atcr | internal-cli | Other | Total |
|----------|------|------|------|-------|
| CRITICAL | 0 | 1 | 0 | 1 |
| HIGH | 2 | 1 | 1 | 4 |
| MEDIUM | 1 | 0 | 3 | 4 |
| LOW | 0 | 1 | 1 | 2 |
| (unknown) | 1 | 0 | 0 | 1 |
| Total | 4 | 3 | 5 | 12 |
`, md)

	assert.Equal(t, []string{"cmd-atcr", "internal-cli", "Other"}, doc.Matrix.Groups)
	assertMatrixAgrees(t, doc)
	for i, want := range [][]int{{0, 1, 0}, {2, 1, 1}, {1, 0, 3}, {0, 1, 1}, {1, 0, 0}} {
		assert.Equal(t, want, doc.Matrix.Rows[i].Open, doc.Matrix.Rows[i].Severity)
	}
	assert.Equal(t, []int{4, 3, 5}, doc.Matrix.Totals.Open)
}

// The golden corpus has every status, an off-enum severity and an id with
// history, and no theme with three open items: everything is in Other.
func TestDebtDashboard_MatrixAgreesOnTheGoldenCorpus(t *testing.T) {
	_, doc := renderMatrix(t, debtDashboardGoldenCorpus()...)
	assert.Equal(t, []string{"Other"}, doc.Matrix.Groups)
	assertMatrixAgrees(t, doc)
}

// Other is a column even when every open item is in a theme, and equally large
// themes are ordered by name, so the render does not depend on map order. A
// directory called other keeps its own column.
func TestDebtDashboard_MatrixColumnOrder(t *testing.T) {
	var recs []localdebt.Record
	for i := 1; i <= 3; i++ {
		for _, dir := range []string{"b/x", "other", "a/x"} {
			recs = append(recs, mkDebtRecord("", "LOW", fmt.Sprintf("%s/f%d.go", dir, i), i, "2026-06-13T09:00:00Z"))
		}
	}
	md, doc := renderMatrix(t, recs...)
	assert.Equal(t, []string{"a-x", "b-x", "other", "Other"}, doc.Matrix.Groups)
	assert.Contains(t, md, "| LOW | 3 | 3 | 3 | 0 | 9 |\n")
	assertMatrixAgrees(t, doc)
}

// With nothing open there are no columns to show; the arrays are [] and not null.
func TestDebtDashboard_MatrixWithNothingOpen(t *testing.T) {
	dir := writeLocalDebt(t, mkDebtRecord(localdebt.StatusDeferred, "HIGH", "a/b/c.go", 1, "2026-06-13T09:00:00Z"))
	md, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, md, matrixHeading+"_No open items._\n\n## By Component")

	out, _, err := runDebtSplit(t, "dashboard", "--dir", dir, "--json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.Equal(t, map[string]any{
		"groups": []any{},
		"rows":   []any{},
		"totals": map[string]any{"open": []any{}, "total": float64(0)},
	}, doc["open_by_severity_and_group"])
}

// A column name is store text, so it is scrubbed and escaped like every other
// cell. The scrub runs on the path, before a theme joins its directories with
// "-": joined, disk/cache reads as the secret shape "sk-cache", and the "://" of
// a URL credential is gone.
func TestDebtDashboard_MatrixColumnNamesAreScrubbed(t *testing.T) {
	var recs []localdebt.Record
	for i := 1; i <= 3; i++ {
		for _, dir := range []string{"disk/cache", "a|b", "keys/sk-live0000SECRET111", "https://bob:hunter2@host"} {
			recs = append(recs, mkDebtRecord("", "HIGH", fmt.Sprintf("%s/f%d.go", dir, i), i, "2026-06-13T09:00:00Z"))
		}
	}
	md, doc := renderMatrix(t, recs...)
	header, _, _ := strings.Cut(md, "\n")
	for _, got := range []string{header, strings.Join(doc.Matrix.Groups, " ")} {
		assert.Contains(t, got, "disk-cache")
		assert.Contains(t, got, "keys-[redacted]")
		assert.NotContains(t, strings.ToLower(got), "secret111")
		assert.NotContains(t, got, "hunter2")
	}
	assert.Contains(t, header, `| a\|b |`)
	assert.Contains(t, doc.Matrix.Groups, "a|b")
	assertMatrixAgrees(t, doc)
}
