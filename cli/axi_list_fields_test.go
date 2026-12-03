package cli

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --fields on the eleven remaining AXI lists (epic 165.1.1 fix AC5-E2, axi.md
// Principle 2): each list defaults to three or four fields; --fields names any
// column in the caller's order, `all` restores every column the rows carried
// before the default, and an unknown name is the structured usage error naming
// every valid one. JSON and human output are unchanged, so --fields is refused
// there. The expected columns are written out here rather than read from the
// renderers' variables, so a changed default fails this test.

type axiListFieldsCase struct {
	name string
	// setup lays down the fixture and returns the command's arguments.
	setup func(t *testing.T) []string
	// code is the command's exit code with a populated list.
	code     int
	defaults []string
	all      []string
	// extra are selectable columns `all` does not emit (a composite).
	extra []string
	order []string
}

func axiListFieldsCases() []axiListFieldsCase {
	return []axiListFieldsCase{
		{
			name: "benchmark fit",
			setup: func(t *testing.T) []string {
				in := absPath(t, filepath.Join("testdata", "benchmark_fit", "t1-json-mode.json"))
				isolate(t)
				return []string{"benchmark", "fit", "--in", in}
			},
			defaults: []string{"persona", "model", "verdict", "reasons"},
			all: []string{
				"persona", "model", "verdict", "calls", "truncated", "unparseable", "failed", "timed_out",
				"silent_chunks", "chunks", "findings_per_replicate", "tokens_out_per_replicate", "reasons",
			},
			order: []string{"verdict", "timed_out", "persona"},
		},
		{
			name: "quality-report",
			setup: func(t *testing.T) []string {
				isolate(t)
				seedQualityRecord(t, "alpha", "gpt-4", "wontfix", "a.go")
				seedQualityRecord(t, "alpha", "gpt-4", "resolved", "b.go")
				return []string{"quality-report"}
			},
			defaults: []string{"persona", "model", "dismissed_count", "dismissal_rate"},
			all: []string{
				"persona", "model", "dismissed_count", "confirmed_count", "unreproducible_count",
				"attempts_exhausted_count", "dismissal_rate",
			},
			order: []string{"dismissal_rate", "confirmed_count", "persona"},
		},
		{
			name: "history",
			setup: func(t *testing.T) []string {
				isolate(t)
				seedHistoryForAXI(t)
				return []string{"history"}
			},
			defaults: []string{"package", "critical", "high", "total"},
			all:      []string{"package", "critical", "high", "medium", "low", "total"},
			order:    []string{"total", "low", "package"},
		},
		{
			name: "leaderboard",
			setup: func(t *testing.T) []string {
				isolate(t)
				storeLeaderboardRec(t, 1, "rev-a", "model-x")
				return []string{"leaderboard"}
			},
			defaults: []string{"reviewer", "model", "findings_raised", "corroboration_rate"},
			all:      []string{"reviewer", "model", "runs", "findings_raised", "findings_corroborated", "corroboration_rate"},
			order:    []string{"runs", "reviewer"},
		},
		{
			name: "debt sync-outcomes --report",
			setup: func(t *testing.T) []string {
				isolate(t)
				return []string{"debt", "sync-outcomes", "--store", gateStore(t, 2, 4), "--report"}
			},
			defaults: []string{"persona", "outcomes", "resolved", "wontfix"},
			all:      []string{"persona", "outcomes", "resolved", "wontfix", "unreproducible", "attempts_exhausted"},
			order:    []string{"attempts_exhausted", "persona"},
		},
		{
			name: "scorecard",
			setup: func(t *testing.T) []string {
				isolate(t)
				runID := "2026-06-14T10:00:00Z-abc123"
				storeRecord(t, reviewerRec(runID, "bruce", "claude-sonnet-4-6", 12, 7))
				return []string{"scorecard", runID}
			},
			defaults: []string{"reviewer", "model", "findings_raised", "corroboration_rate"},
			all:      []string{"reviewer", "model", "findings_raised", "findings_corroborated", "corroboration_rate"},
			order:    []string{"findings_corroborated", "reviewer"},
		},
		{
			name: "models check",
			setup: func(t *testing.T) []string {
				isolate(t)
				installDriftFixture(t)
				return []string{"models", "check"}
			},
			code:     1,
			defaults: []string{"persona", "condition", "current_slug", "suggested_slug"},
			all:      []string{"persona", "condition", "current_slug", "suggested_slug", "expiration_date"},
			order:    []string{"expiration_date", "persona"},
		},
		{
			name: "personas search",
			setup: func(t *testing.T) []string {
				isolate(t)
				withPersonasEnv(t, personasTestServer(t, map[string]string{"/index.json": cmdStructuredIndexJSON}))
				return []string{"personas", "search", "--model", "deepseek"}
			},
			defaults: []string{"name", "version", "model", "description"},
			all:      []string{"name", "version", "provider", "model", "description"},
			order:    []string{"provider", "name"},
		},
		{
			name: "personas upgrade",
			setup: func(t *testing.T) []string {
				isolate(t)
				installOwasp(t, withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": owaspV110})))
				return []string{"personas", "upgrade", "security/owasp", "--dry-run"}
			},
			defaults: []string{"name", "status", "from", "to"},
			all:      []string{"name", "status", "from", "to", "major_jump"},
			order:    []string{"major_jump", "name"},
		},
		{
			name: "debt locks",
			setup: func(t *testing.T) []string {
				isolate(t)
				_, stores := itemLockClones(t, 1)
				code, _, stderr := mainPiped(t, "debt", "lock", debtSampleRecords()[0].ID, "--store", stores[0], "--holder", "alice")
				require.Equal(t, 0, code, "stderr: %s", stderr)
				return []string{"debt", "locks", "--store", stores[0]}
			},
			defaults: []string{"id", "holder", "status", "flags"},
			all:      []string{"id", "holder", "locked_at", "status", "flags"},
			order:    []string{"locked_at", "id"},
		},
		{
			name: "diff-smell",
			setup: func(t *testing.T) []string {
				p := writeSmellDiff(t, smellSoftDiff)
				isolate(t)
				return []string{"diff-smell", "--diff", p}
			},
			defaults: []string{"severity", "type", "file:line", "evidence"},
			all:      []string{"severity", "type", "file", "line", "evidence"},
			extra:    []string{"file:line"},
			order:    []string{"line", "file", "severity"},
		},
	}
}

// axiItemsHeader is the TOON tabular header of the items block for cols; a
// column name with a colon is quoted.
func axiItemsHeader(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = c
		if strings.Contains(c, ":") {
			q[i] = strconv.Quote(c)
		}
	}
	return "]{" + strings.Join(q, ",") + "}:"
}

// assertAXIListColumns runs args on a pipe and pins that every row carries
// exactly cols, in that order.
func assertAXIListColumns(t *testing.T, wantCode int, cols []string, args ...string) {
	t.Helper()
	code, stdout, stderr := mainPiped(t, args...)
	require.Equal(t, wantCode, code, "stderr: %s\nstdout: %s", stderr, stdout)
	assert.Contains(t, stdout, "items["+strconv.Itoa(len(axiItems(t, decodeAXI(t, stdout))))+axiItemsHeader(cols), stdout)
	want := slices.Sorted(slices.Values(cols))
	for _, row := range axiItems(t, decodeAXI(t, stdout)) {
		assert.Equal(t, want, rowKeys(row))
	}
}

func TestAXIListFields(t *testing.T) {
	for _, tc := range axiListFieldsCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("default", func(t *testing.T) {
				clearOutputModeEnv(t)
				require.LessOrEqual(t, len(tc.defaults), 4, "principle 2: three or four fields")
				require.GreaterOrEqual(t, len(tc.defaults), 3, "principle 2: three or four fields")
				assertAXIListColumns(t, tc.code, tc.defaults, tc.setup(t)...)
			})
			t.Run("caller order", func(t *testing.T) {
				clearOutputModeEnv(t)
				args := append(tc.setup(t), "--fields", strings.Join(tc.order, ","))
				assertAXIListColumns(t, tc.code, tc.order, args...)
			})
			t.Run("all restores every column", func(t *testing.T) {
				clearOutputModeEnv(t)
				args := append(tc.setup(t), "--fields", "all")
				assertAXIListColumns(t, tc.code, tc.all, args...)
			})
			t.Run("unknown field is a structured error", func(t *testing.T) {
				clearOutputModeEnv(t)
				args := append(tc.setup(t), "--fields", tc.defaults[0]+",nosuchfield")
				code, stdout, stderr := mainPiped(t, args...)
				require.Equal(t, exitUsage, code, stdout)
				assert.Empty(t, stderr)
				msg, _ := errorDoc(t, stdout, exitUsage)["message"].(string)
				assert.Contains(t, msg, `unknown field "nosuchfield"`)
				for _, f := range append(slices.Clone(tc.all), tc.extra...) {
					assert.Contains(t, msg, f, "the error names valid field %q", f)
				}
			})
			t.Run("refused off the AXI path", func(t *testing.T) {
				clearOutputModeEnv(t)
				args := append(tc.setup(t), "--human", "--fields", tc.defaults[0])
				code, stdout, stderr := mainPiped(t, args...)
				require.Equal(t, exitUsage, code, "stdout: %s", stdout)
				assert.Contains(t, stderr, "--fields applies only to standard AXI output")
			})
		})
	}
}

// TestAXIListFields_SyncOutcomesWithoutReport: the sync's result rows already
// carry two fields; --fields selects the --report rows and is refused without
// --report rather than silently ignored.
func TestAXIListFields_SyncOutcomesWithoutReport(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeDebtStore(t, openRec("2026-10-01T00:00:00Z", "LOW", "a.go", 1, "x"))
	td := writeTD(t, tdTable())
	code, stdout, _ := mainPiped(t, "debt", "sync-outcomes", "--store", dir, "--td", td, "--fields", "persona")
	require.Equal(t, exitUsage, code, stdout)
	msg, _ := errorDoc(t, stdout, exitUsage)["message"].(string)
	assert.Contains(t, msg, "--fields applies only to --report")
}

// TestAXIListFields_DiffSmellFileLine: the composite file:line joins the file
// and line cells, as the debt rows' does.
func TestAXIListFields_DiffSmellFileLine(t *testing.T) {
	p := writeSmellDiff(t, smellSoftDiff)
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := mainPiped(t, "diff-smell", "--diff", p)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	rows := axiItems(t, decodeAXI(t, stdout))
	require.Len(t, rows, 1)
	assert.Equal(t, "foo.go:2", rows[0]["file:line"])
}
