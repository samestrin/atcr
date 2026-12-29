package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	goaxi "github.com/samestrin/go-axi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/report"
)

// tdGroupItem is one row of testdata/debt_group/fixture_items.json, in the
// shape `llm-support group-td` reads. The golden_*.json files were captured by
// running `llm-support group-td --file fixture_items.json --json
// --validate-lines=false` (v1.5.0) with each case's flags over that file. The
// rows are in file:line order, the order debt group reads the store in, so the
// original's input order and ours agree and the goldens compare item for item.
type tdGroupItem struct {
	Severity   string `json:"SEVERITY"`
	FileLine   string `json:"FILE_LINE"`
	Problem    string `json:"PROBLEM"`
	Fix        string `json:"FIX"`
	Category   string `json:"CATEGORY"`
	EstMinutes string `json:"EST_MINUTES"`
}

type tdGroupGolden struct {
	Groups []struct {
		Theme        string        `json:"theme"`
		PathPattern  string        `json:"path_pattern"`
		Items        []tdGroupItem `json:"items"`
		Count        int           `json:"count"`
		TotalMinutes int           `json:"total_minutes"`
		Frontend     bool          `json:"frontend"`
	} `json:"groups"`
	Ungrouped []tdGroupItem    `json:"ungrouped"`
	Summary   debtGroupSummary `json:"summary"`
}

func readDebtGroupJSON(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "debt_group", name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, v))
}

func debtGroupRecord(status string, it tdGroupItem) localdebt.Record {
	file, line := it.FileLine, 0
	if i := strings.LastIndex(file, ":"); i > 0 {
		line, _ = strconv.Atoi(file[i+1:])
		file = file[:i]
	}
	est, _ := strconv.Atoi(it.EstMinutes)
	r := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
		Status: status, Severity: it.Severity, File: file, Line: line, EstMinutes: est,
		Confidence: "high", Problem: it.Problem, Fix: it.Fix, Category: it.Category,
	}
	r.StampID()
	return r
}

// debtGroupStore is the store twin of fixture_items.json, plus one resolved
// CRITICAL item group-td never saw: debt group reads the open items only, so it
// must not reach the critical group.
func debtGroupStore(t *testing.T) string {
	t.Helper()
	var items []tdGroupItem
	readDebtGroupJSON(t, "fixture_items.json", &items)
	return debtGroupStoreOf(t, items)
}

func debtGroupStoreOf(t *testing.T, items []tdGroupItem) string {
	t.Helper()
	recs := []localdebt.Record{debtGroupRecord(localdebt.StatusResolved, tdGroupItem{
		Severity: "CRITICAL", FileLine: "internal/db/old.go:1", Problem: "resolved", Fix: "f", Category: "security", EstMinutes: "99",
	})}
	for _, it := range items {
		recs = append(recs, debtGroupRecord("", it))
	}
	return writeLocalDebt(t, recs...)
}

func runDebtGroupJSON(t *testing.T, dir string, args ...string) debtGroupDoc {
	t.Helper()
	out, err := runDebt(t, append([]string{"group", "--dir", dir}, args...)...)
	require.NoError(t, err)
	var got debtGroupDoc
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	return got
}

func problemsOfItems(items []tdGroupItem) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.Problem)
	}
	return out
}

func problemsOf(recs []localdebt.Record) []string {
	out := []string{}
	for _, r := range recs {
		out = append(out, r.Problem)
	}
	return out
}

func TestDebtGroup_GoldenMatchesGroupTd(t *testing.T) {
	dir := debtGroupStore(t)
	cases := map[string][]string{
		"path":             nil,
		"path_depth3_min2": {"--path-depth", "3", "--min-group-size", "2"},
		"path_depth1":      {"--path-depth", "1"},
		"category":         {"--group-by", "category"},
		"file_min2":        {"--group-by", "file", "--min-group-size", "2"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var want tdGroupGolden
			readDebtGroupJSON(t, "golden_"+name+".json", &want)
			got := runDebtGroupJSON(t, dir, args...)

			assert.Equal(t, want.Summary, got.Summary)
			require.Len(t, got.Groups, len(want.Groups))
			for i, wg := range want.Groups {
				g := got.Groups[i]
				assert.Equal(t, wg.Theme, g.Theme, "group %d", i)
				assert.Equal(t, wg.PathPattern, g.PathPattern, "group %s", wg.Theme)
				assert.Equal(t, wg.Count, g.Count, "group %s", wg.Theme)
				assert.Equal(t, wg.TotalMinutes, g.TotalMinutes, "group %s", wg.Theme)
				assert.Equal(t, wg.Frontend, g.Frontend, "group %s", wg.Theme)
				assert.Equal(t, problemsOfItems(wg.Items), problemsOf(g.Items), "group %s items", wg.Theme)
			}
			assert.Equal(t, problemsOfItems(want.Ungrouped), problemsOf(got.Ungrouped), "ungrouped")
		})
	}
}

func TestDebtGroup_NeverWritesTheStore(t *testing.T) {
	dir := debtGroupStore(t)
	before := snapshotStore(t, dir)
	require.NotEmpty(t, before)

	got := runDebtGroupJSON(t, dir)
	code, _, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--axi")
	require.Equal(t, 0, code)
	assert.Equal(t, before, snapshotStore(t, dir), "group is read-only: no store file is created, deleted or rewritten")

	// No stored group field: the items are the store records as they are, with
	// no group label injected (group-td's --assign-numbers is not ported).
	raw, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, strings.ToLower(string(raw)), `"group":`)
}

func TestDebtGroup_CriticalOverrideAndCase(t *testing.T) {
	// A lower-case critical still goes to the critical group, as group-td upper-
	// cases SEVERITY before comparing; a single CRITICAL forms a group below
	// --min-group-size.
	dir := writeLocalDebt(t,
		debtGroupRecord("", tdGroupItem{Severity: "critical", FileLine: "a/b/c.go:1", Problem: "c1", Category: "x", EstMinutes: "7"}),
		debtGroupRecord("", tdGroupItem{Severity: "LOW", FileLine: "a/b/d.go:1", Problem: "l1", Category: "x", EstMinutes: "3"}),
	)
	got := runDebtGroupJSON(t, dir)
	require.Len(t, got.Groups, 1)
	assert.Equal(t, "critical", got.Groups[0].Theme)
	assert.Equal(t, "CRITICAL severity items", got.Groups[0].PathPattern)
	assert.Equal(t, 7, got.Groups[0].TotalMinutes)
	assert.Equal(t, []string{"l1"}, problemsOf(got.Ungrouped))
}

func TestDebtGroup_EmptyStore(t *testing.T) {
	out, err := runDebt(t, "group", "--dir", t.TempDir())
	require.NoError(t, err)
	assert.Contains(t, out, `"groups": []`)
	assert.Contains(t, out, `"ungrouped": []`)

	got := runDebtGroupJSON(t, t.TempDir())
	assert.Equal(t, debtGroupSummary{}, got.Summary)
}

// debtGroupAXI is a debt group AXI payload split into the parts a test reads.
type debtGroupAXI struct {
	groups    []debtGroupAXIRow
	ungrouped []map[string]any
	summary   map[string]any
}

type debtGroupAXIRow struct {
	cols  map[string]any
	items []map[string]any
}

// decodeDebtGroupAXI decodes payload with the stock decoder. A payload of
// another shape is an error that names the part and carries the payload text,
// so a caller reports it instead of panicking on a type assertion.
func decodeDebtGroupAXI(payload string) (got debtGroupAXI, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w; payload:\n%s", err, payload)
		}
	}()
	v, err := goaxi.Decode(strings.NewReader(payload))
	if err != nil {
		return got, err
	}
	doc, ok := v.(map[string]any)
	if !ok {
		return got, fmt.Errorf("payload is %T, not an object", v)
	}
	groups, err := axiRows(doc, "groups")
	if err != nil {
		return got, err
	}
	for i, g := range groups {
		items, err := axiRows(g, "items")
		if err != nil {
			return got, fmt.Errorf("groups[%d]: %w", i, err)
		}
		got.groups = append(got.groups, debtGroupAXIRow{cols: g, items: items})
	}
	if got.ungrouped, err = axiRows(doc, "ungrouped"); err != nil {
		return got, err
	}
	if got.summary, ok = doc["summary"].(map[string]any); !ok {
		return got, fmt.Errorf("summary is %T, not an object", doc["summary"])
	}
	return got, nil
}

// axiRows is the list of objects m holds under key.
func axiRows(m map[string]any, key string) ([]map[string]any, error) {
	list, ok := m[key].([]any)
	if !ok {
		return nil, fmt.Errorf("%s is %T, not a list", key, m[key])
	}
	rows := make([]map[string]any, len(list))
	for i, v := range list {
		if rows[i], ok = v.(map[string]any); !ok {
			return nil, fmt.Errorf("%s[%d] is %T, not an object", key, i, v)
		}
	}
	return rows, nil
}

func TestDecodeDebtGroupAXI_WrongShapeIsAnError(t *testing.T) {
	const (
		groups  = "groups[1]:\n  - items[1]{id}:\n    a\n    theme: x\n"
		rest    = "ungrouped[1]{id}:\n  b\n"
		summary = "summary:\n  group_count: 1\n"
	)
	got, err := decodeDebtGroupAXI(groups + rest + summary)
	require.NoError(t, err)
	require.Len(t, got.groups, 1)
	assert.Equal(t, "x", got.groups[0].cols["theme"])
	assert.Equal(t, []map[string]any{{"id": "a"}}, got.groups[0].items)
	assert.Equal(t, []map[string]any{{"id": "b"}}, got.ungrouped)

	for name, c := range map[string]struct{ payload, want string }{
		"undecodable":           {"groups[2]:\n  - theme: x\n", "toon:"},
		"not an object":         {"[1]: a\n", "not an object"},
		"groups missing":        {rest + summary, "groups is <nil>, not a list"},
		"groups not a list":     {"groups: x\n" + rest + summary, "groups is string, not a list"},
		"group not an object":   {"groups[1]: x\n" + rest + summary, "groups[0] is string, not an object"},
		"items missing":         {"groups[1]{theme}:\n  x\n" + rest + summary, "groups[0]: items is <nil>, not a list"},
		"item not an object":    {"groups[1]:\n  - items[1]: a\n" + rest + summary, "groups[0]: items[0] is string, not an object"},
		"ungrouped missing":     {groups + summary, "ungrouped is <nil>, not a list"},
		"ungrouped not a list":  {groups + "ungrouped: 1\n" + summary, "ungrouped is float64, not a list"},
		"summary missing":       {groups + rest, "summary is <nil>, not an object"},
		"summary not an object": {groups + rest + "summary: 4\n", "summary is float64, not an object"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeDebtGroupAXI(c.payload)
			require.Error(t, err)
			assert.ErrorContains(t, err, c.want)
			assert.ErrorContains(t, err, c.payload)
		})
	}
}

// TestDebtGroup_AXI: the TOON payload decodes with the stock decoder to the
// groups, their items and ungrouped the JSON document holds, under the default
// columns and under --fields all. Every fix is over the cell cap, so --fields
// all prints its preview and --full the whole text.
func TestDebtGroup_AXI(t *testing.T) {
	var items []tdGroupItem
	readDebtGroupJSON(t, "fixture_items.json", &items)
	for i := range items {
		items[i].Fix += strings.Repeat(" long fix", 60)
		require.NotEqual(t, items[i].Fix, report.AXICell(items[i].Fix, false), "the fix is cut")
	}
	dir := debtGroupStoreOf(t, items)
	code, stdout, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--json")
	require.Equal(t, 0, code, stdout)
	var want debtGroupDoc
	require.NoError(t, json.Unmarshal([]byte(stdout), &want), stdout)
	require.Len(t, want.Groups, 4)

	column := func(rows []map[string]any, key string) []any {
		out := make([]any, len(rows))
		for i, r := range rows {
			out[i] = r[key]
		}
		return out
	}
	recColumn := func(recs []localdebt.Record, cell func(localdebt.Record) string) []any {
		out := make([]any, len(recs))
		for i, r := range recs {
			out[i] = cell(r)
		}
		return out
	}
	id := func(r localdebt.Record) string { return r.ID }
	for _, c := range []struct {
		name string
		args []string
		fix  func(localdebt.Record) string // nil when the fix column is not selected
	}{
		{"default", nil, nil},
		{"fields all", []string{"--fields", "all"}, func(r localdebt.Record) string { return report.AXICell(r.Fix, false) }},
		{"fields all full", []string{"--fields", "all", "--full"}, func(r localdebt.Record) string { return r.Fix }},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, stdout, _ := execCmdSplit(t, append([]string{"debt", "group", "--dir", dir, "--axi"}, c.args...)...)
			require.Equal(t, 0, code, stdout)
			got, err := decodeDebtGroupAXI(stdout)
			require.NoError(t, err)
			require.Len(t, got.groups, len(want.Groups), stdout)
			for i, g := range got.groups {
				wg := want.Groups[i]
				assert.Equal(t, wg.Theme, g.cols["theme"], stdout)
				assert.Equal(t, wg.PathPattern, g.cols["path_pattern"], stdout)
				assert.EqualValues(t, wg.Count, g.cols["count"], stdout)
				assert.EqualValues(t, wg.TotalMinutes, g.cols["total_minutes"], stdout)
				assert.Equal(t, recColumn(wg.Items, id), column(g.items, "id"), "group %d:\n%s", i, stdout)
				if c.fix != nil {
					assert.Equal(t, wg.Frontend, g.cols["frontend"], stdout)
					assert.Equal(t, recColumn(wg.Items, c.fix), column(g.items, "fix"), "group %d:\n%s", i, stdout)
				}
			}
			assert.Equal(t, recColumn(want.Ungrouped, id), column(got.ungrouped, "id"), stdout)
			assert.EqualValues(t, 4, got.summary["group_count"], stdout)
			assert.EqualValues(t, want.Summary.GroupedCount, got.summary["grouped_count"], stdout)
		})
	}
}

// TestDebtGroup_AXICellsWithColonsDecode: a group's item rows share the indent
// of the group's own keys, so the decoder tells them apart by a colon outside
// quotes; a problem or fix that reads like a key must still decode as a cell.
func TestDebtGroup_AXICellsWithColonsDecode(t *testing.T) {
	item := func(p string) localdebt.Record {
		return debtGroupRecord("", tdGroupItem{Severity: "HIGH", FileLine: "a/b/x.go:1", Problem: p, Fix: "count: 9", Category: "c", EstMinutes: "5"})
	}
	dir := writeLocalDebt(t, item("theme: x"), item("- dash"), item("key: value"))
	code, stdout, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--axi", "--fields", "all")
	require.Equal(t, 0, code, stdout)
	groups := decodeAXI(t, stdout)["groups"].([]any)
	require.Len(t, groups, 1)
	g := groups[0].(map[string]any)
	assert.Equal(t, "a-b", g["theme"])
	assert.EqualValues(t, 3, g["count"])
	var problems []any
	for _, r := range g["items"].([]any) {
		row := r.(map[string]any)
		assert.Equal(t, "count: 9", row["fix"])
		problems = append(problems, row["problem"])
	}
	assert.ElementsMatch(t, []any{"theme: x", "- dash", "key: value"}, problems)
}

func TestDebtGroup_UsageErrors(t *testing.T) {
	dir := debtGroupStore(t)
	for _, args := range [][]string{
		{"extra"},
		{"--group-by", "severity"},
		{"--path-depth", "0"},
		{"--min-group-size", "0"},
	} {
		_, err := runDebt(t, append([]string{"group", "--dir", dir}, args...)...)
		require.Error(t, err, "%v", args)
		assert.Equal(t, exitUsage, exitCode(err), "%v", args)
	}

	code, _, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--axi", "--legacy-pipe")
	assert.Equal(t, 2, code)
}

func TestDebtGroupFrontend(t *testing.T) {
	// The three OR'd rules of group-td's detectFrontendItem.
	cases := []struct {
		file, category string
		want           bool
	}{
		{"web/App.TSX", "logic", true},
		{"app/page.py", "UX polish", true},
		{"app/page.py", "logic", false},
		{"svc/x.go", "Responsive layout", true},
		{"svc/x.go", "security", false},
		{"", "", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, debtGroupFrontend(localdebt.Record{File: c.file, Category: c.category}), "%+v", c)
	}
}

func TestDebtGroup_CriticalThemeKeepsItsItems(t *testing.T) {
	// group-td sorts a theme named "critical" first; with CRITICAL items present
	// its map lets their group overwrite the theme and it exits on "Data loss
	// detected". Intended difference: the theme follows the CRITICAL group.
	item := func(sev, fl, p string) localdebt.Record {
		return debtGroupRecord("", tdGroupItem{Severity: sev, FileLine: fl, Problem: p, Category: "x", EstMinutes: "1"})
	}
	dir := writeLocalDebt(t,
		item("CRITICAL", "a/x.go:1", "c"),
		item("LOW", "critical/a.go:1", "1"),
		item("LOW", "critical/b.go:1", "2"),
		item("LOW", "critical/c.go:1", "3"),
		item("LOW", "b/a.go:1", "b1"),
		item("LOW", "b/b.go:1", "b2"),
		item("LOW", "b/c.go:1", "b3"),
	)
	got := runDebtGroupJSON(t, dir)
	require.Len(t, got.Groups, 3)
	assert.Equal(t, []string{"c"}, problemsOf(got.Groups[0].Items))
	assert.Equal(t, "critical", got.Groups[1].Theme)
	assert.Equal(t, "critical/*", got.Groups[1].PathPattern)
	assert.Equal(t, []string{"1", "2", "3"}, problemsOf(got.Groups[1].Items))
	assert.Equal(t, "b", got.Groups[2].Theme)
	assert.Equal(t, 7, got.Summary.GroupedCount)
}

func TestDebtGroup_MiscFallbacks(t *testing.T) {
	// Captured from `llm-support group-td --group-by category|path
	// --min-group-size 1` (v1.5.0): an empty CATEGORY is misc under category;
	// under path, a record with neither file nor category, and a file of "/" or
	// "\" (no directory segment left), are misc too.
	item := func(fl, p, cat string) localdebt.Record {
		return debtGroupRecord("", tdGroupItem{Severity: "LOW", FileLine: fl, Problem: p, Category: cat, EstMinutes: "1"})
	}
	dir := writeLocalDebt(t,
		item("a/b.go:1", "1", ""),
		item("c/d.go:1", "2", ""),
		item("", "3", ""),
		item("/", "4", "z"),
		item(`\`, "5", "z"),
	)
	themes := func(doc debtGroupDoc) map[string][]string {
		out := map[string][]string{}
		for _, g := range doc.Groups {
			out[g.Theme] = problemsOf(g.Items)
		}
		return out
	}
	byCategory := runDebtGroupJSON(t, dir, "--group-by", "category", "--min-group-size", "1")
	assert.ElementsMatch(t, []string{"1", "2", "3"}, themes(byCategory)["misc"])
	assert.ElementsMatch(t, []string{"4", "5"}, themes(byCategory)["z"])

	byPath := runDebtGroupJSON(t, dir, "--min-group-size", "1")
	assert.ElementsMatch(t, []string{"3", "4", "5"}, themes(byPath)["misc"])
	assert.Equal(t, []string{"1"}, themes(byPath)["a"])
	assert.Equal(t, []string{"2"}, themes(byPath)["c"])
}

func TestDebtGroupPathTheme_NoSegments(t *testing.T) {
	for _, file := range []string{".", "", "/", `\`, "main.go", "./main.go"} {
		assert.Equal(t, "misc", debtGroupPathTheme(file, 2), "%q", file)
	}
	assert.Equal(t, "src-auth", debtGroupPathTheme(`src\auth\h\x.go`, 2))
}

func TestDebtGroup_GroupByIsCaseInsensitive(t *testing.T) {
	// Intended difference #9: group-td rejects "PATH"; debt group accepts any case.
	dir := debtGroupStore(t)
	want := runDebtGroupJSON(t, dir)
	assert.Equal(t, want, runDebtGroupJSON(t, dir, "--group-by", "PATH"))
	assert.Equal(t, runDebtGroupJSON(t, dir, "--group-by", "category"), runDebtGroupJSON(t, dir, "--group-by", " Category "))
}
