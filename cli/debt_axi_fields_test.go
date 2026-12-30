package cli

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/report"
)

// --fields on the debt renderers (epic 165.1.1 T2, owner decision 2026-11-27,
// EST-9320 Q3): debt clean, filter and group items default to
// id,severity,file:line,problem; debt validate items to
// id,file:line,status,reason; group rows to theme,path_pattern,count,
// total_minutes; clean by_severity rows to severity,open,deferred,
// unreproducible. A secondary row kind is selected as <key>.<name>.

const (
	debtItemsAllHeader     = "{id,severity,confidence,status,file,line,category,est_minutes,problem,fix}:"
	debtItemsDefaultHeader = `{id,severity,"file:line",problem}:`
)

// assertUnknownDebtField runs args with an unknown --fields name and pins the
// structured usage error naming every valid field.
func assertUnknownDebtField(t *testing.T, valid []string, args ...string) {
	t.Helper()
	code, out, errOut := mainPiped(t, append(args, "--axi", "--fields", "id,sevrity")...)
	require.Equal(t, exitUsage, code, out)
	msg, _ := errorDoc(t, out, exitUsage)["message"].(string)
	assert.Contains(t, msg, "sevrity")
	for _, f := range valid {
		assert.Contains(t, msg, f, "the error names valid field %q", f)
	}
	assert.Empty(t, errOut)
}

// assertDebtFieldsRefusedOffAXI pins that --fields never half applies: the
// JSON document always carries every field, so --fields is refused there.
func assertDebtFieldsRefusedOffAXI(t *testing.T, args ...string) {
	t.Helper()
	code, out := execCmdCapture(t, append(args, "--json", "--fields", "id")...)
	require.Equal(t, exitUsage, code, out)
	assert.Contains(t, out, "--fields")
}

func TestDebtFilterFields_Default(t *testing.T) {
	dir := debtFilterStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--max", "3")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[3]"+debtItemsDefaultHeader, firstLine(stdout))
	rows := axiItems(t, decodeAXI(t, stdout))
	require.Len(t, rows, 3)
	assert.Regexp(t, `^[^:]+\.go:\d+$`, rows[0]["file:line"], "file:line joins file and line")
	assert.Contains(t, stdout, "matched: 7", "the summary is not projected")
}

func TestDebtFilterFields_CallerOrderAndAll(t *testing.T) {
	dir := debtFilterStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--max", "3", "--fields", "problem,est_minutes,id")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[3]{problem,est_minutes,id}:", firstLine(stdout))

	code, stdout, _ = execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--max", "3", "--fields", "all")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[3]"+debtItemsAllHeader, firstLine(stdout))
}

func TestDebtFilterFields_UnknownAndOffAXI(t *testing.T) {
	dir := debtFilterStore(t)
	assertUnknownDebtField(t, debtItemFieldsValid, "debt", "filter", "--dir", dir)
	assertDebtFieldsRefusedOffAXI(t, "debt", "filter", "--dir", dir)
}

func TestDebtCleanFields_Default(t *testing.T) {
	dir := debtCleanStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "clean", "--dir", dir, "--axi")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[5]"+debtItemsDefaultHeader, firstLine(stdout))
	assert.Contains(t, stdout, "by_severity[4]{severity,open,deferred,unreproducible}:")
	assert.Contains(t, stdout, "excluded_resolved: 3", "the summary scalars are not projected")
}

func TestDebtCleanFields_CallerOrderAndAll(t *testing.T) {
	dir := debtCleanStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "clean", "--dir", dir, "--axi", "--fields", "by_severity.resolved,problem,by_severity.severity,id")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[5]{problem,id}:", firstLine(stdout))
	assert.Contains(t, stdout, "by_severity[4]{resolved,severity}:")

	// A selection naming only one row kind leaves the other at its default.
	code, stdout, _ = execCmdSplit(t, "debt", "clean", "--dir", dir, "--axi", "--fields", "by_severity.open")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[5]"+debtItemsDefaultHeader, firstLine(stdout))
	assert.Contains(t, stdout, "by_severity[4]{open}:")

	code, stdout, _ = execCmdSplit(t, "debt", "clean", "--dir", dir, "--axi", "--fields", "all")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[5]"+debtItemsAllHeader, firstLine(stdout))
	assert.Contains(t, stdout, "by_severity[4]{severity,open,deferred,resolved,unreproducible,attempts_exhausted}:")
}

func TestDebtCleanFields_UnknownAndOffAXI(t *testing.T) {
	dir := debtCleanStore(t)
	assertUnknownDebtField(t, debtCleanFieldsValid, "debt", "clean", "--dir", dir)
	assertDebtFieldsRefusedOffAXI(t, "debt", "clean", "--dir", dir)
	// An item column is not a by_severity column.
	code, out, _ := mainPiped(t, "debt", "clean", "--dir", dir, "--axi", "--fields", "by_severity.problem")
	require.Equal(t, exitUsage, code, out)
	assert.Contains(t, out, "by_severity.problem")
}

// groupRowKeys returns the keys of the first groups[] entry in emitted order.
func groupRowKeys(t *testing.T, stdout string) []string {
	t.Helper()
	lines := strings.Split(stdout, "\n")
	for i, l := range lines {
		if !strings.HasPrefix(l, "groups[") {
			continue
		}
		var keys []string
		for j := i + 1; j < len(lines); j++ {
			l := strings.TrimLeft(lines[j], " ")
			if l == lines[j] || j > i+1 && strings.HasPrefix(l, "- ") {
				break
			}
			l = strings.TrimPrefix(l, "- ")
			// items[N]{...}: is a key whose N rows follow it.
			var rows int
			if _, err := fmt.Sscanf(l, "items[%d]", &rows); err == nil {
				keys = append(keys, "items")
				j += rows
				continue
			}
			k, _, ok := strings.Cut(l, ":")
			if !ok {
				break
			}
			keys = append(keys, k)
		}
		return keys
	}
	t.Fatalf("no groups[] block:\n%s", stdout)
	return nil
}

func TestDebtGroupFields_Default(t *testing.T) {
	dir := debtGroupStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--axi")
	require.Equal(t, 0, code)
	assert.Equal(t, []string{"items", "theme", "path_pattern", "count", "total_minutes"}, groupRowKeys(t, stdout))
	assert.NotContains(t, stdout, "frontend:")
	assert.Contains(t, stdout, "items[4]"+debtItemsDefaultHeader)
	assert.Contains(t, stdout, "ungrouped[3]"+debtItemsDefaultHeader)
	assert.Contains(t, stdout, "group_count: 4", "the summary is not projected")
}

func TestDebtGroupFields_CallerOrderAndAll(t *testing.T) {
	dir := debtGroupStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "group", "--dir", dir, "--axi", "--fields", "groups.count,file:line,groups.theme,id")
	require.Equal(t, 0, code)
	assert.Equal(t, []string{"items", "count", "theme"}, groupRowKeys(t, stdout))
	assert.Contains(t, stdout, `items[4]{"file:line",id}:`)
	assert.Contains(t, stdout, `ungrouped[3]{"file:line",id}:`)

	code, stdout, _ = execCmdSplit(t, "debt", "group", "--dir", dir, "--axi", "--fields", "all")
	require.Equal(t, 0, code)
	assert.Equal(t, []string{"items", "theme", "path_pattern", "count", "total_minutes", "frontend"}, groupRowKeys(t, stdout))
	assert.Contains(t, stdout, "items[4]"+debtItemsAllHeader)
	assert.Contains(t, stdout, "ungrouped[3]"+debtItemsAllHeader)
}

func TestDebtGroupFields_UnknownAndOffAXI(t *testing.T) {
	dir := debtGroupStore(t)
	assertUnknownDebtField(t, debtGroupFieldsValid, "debt", "group", "--dir", dir)
	assertDebtFieldsRefusedOffAXI(t, "debt", "group", "--dir", dir)
}

func TestDebtValidateFields_Default(t *testing.T) {
	dir, root := debtValidateStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "validate", "--dir", dir, "--root", root, "--axi")
	require.Equal(t, 0, code)
	assert.Equal(t, `items[3]{id,"file:line",status,reason}:`, firstLine(stdout))
	cells := map[any]bool{}
	for _, r := range axiItems(t, decodeAXI(t, stdout)) {
		cells[r["file:line"]] = true
	}
	assert.Equal(t, map[any]bool{"a.go:0": true, "a.go:3": true, "a.go:4": true}, cells)
	assert.Contains(t, stdout, "reason: not-requested", "the coherence block is not projected")
}

func TestDebtValidateFields_CallerOrderAndAll(t *testing.T) {
	dir, root := debtValidateStore(t)
	code, stdout, _ := execCmdSplit(t, "debt", "validate", "--dir", dir, "--root", root, "--axi", "--fields", "reason,line,symbol")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[3]{reason,line,symbol}:", firstLine(stdout))

	code, stdout, _ = execCmdSplit(t, "debt", "validate", "--dir", dir, "--root", root, "--axi", "--fields", "all")
	require.Equal(t, 0, code)
	assert.Equal(t, "items[3]{id,file,line,symbol,status,reason}:", firstLine(stdout))
}

func TestDebtValidateFields_UnknownAndOffAXI(t *testing.T) {
	dir, root := debtValidateStore(t)
	assertUnknownDebtField(t, debtValidateFieldsValid, "debt", "validate", "--dir", dir, "--root", root)
	assertDebtFieldsRefusedOffAXI(t, "debt", "validate", "--dir", dir, "--root", root)
}

// TestDebtFields_RendererRejectsForeignSelection pins each renderer's own
// guard, as TestAXIFields_RendererRejectsForeignSelection does for the
// findings renderer: a selection parsed for another row kind is an
// *UnknownFieldError, and nothing is written. Clean and group resolve their
// columns before rendering (epic 180 T3), so their guard is the resolver; group
// items and ungrouped share one resolved item list.
func TestDebtFields_RendererRejectsForeignSelection(t *testing.T) {
	parse := func(spec string, valid []string) report.Fields {
		f, err := report.ParseFields(spec, valid)
		require.NoError(t, err)
		return f
	}
	validateSel := parse("symbol", debtValidateFieldsValid)
	itemSel := parse("severity", debtItemFieldsValid)
	scopedItems := func(key string) []string {
		return append(slices.Clone(debtItemFieldsValid), scopedFields(key, debtItemFieldsAll)...)
	}
	item := []localdebt.Record{{ID: "TD-1", File: "a.go", Line: 1}}

	cases := []struct {
		name   string
		render func(w *bytes.Buffer) error
	}{
		{"filter items", func(w *bytes.Buffer) error {
			return renderDebtFilterAXI(w, debtFilterDoc{Items: item}, validateSel, false, nil)
		}},
		{"clean items", func(*bytes.Buffer) error {
			_, err := resolveDebtCleanColumns(validateSel)
			return err
		}},
		{"clean by_severity", func(*bytes.Buffer) error {
			_, err := resolveDebtCleanColumns(parse("by_severity.problem", scopedItems("by_severity")))
			return err
		}},
		{"group rows", func(*bytes.Buffer) error {
			_, err := resolveDebtGroupColumns(parse("groups.problem", scopedItems("groups")))
			return err
		}},
		{"group items", func(*bytes.Buffer) error {
			_, err := resolveDebtGroupColumns(validateSel)
			return err
		}},
		{"validate items", func(w *bytes.Buffer) error {
			return renderDebtValidateAXI(w, debtValidateDoc{}, itemSel, nil)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			var uf *report.UnknownFieldError
			require.ErrorAs(t, tc.render(&b), &uf)
			assert.Empty(t, b.String(), "nothing is written on a selection error")
		})
	}
}

// TestDebtCleanGroupColumns_ResolvedOnce pins epic 180 T3: debt clean and
// debt group resolve every column list from --fields once, after flag parsing,
// and their renderers take the resolved lists, so no row re-resolves them.
func TestDebtCleanGroupColumns_ResolvedOnce(t *testing.T) {
	parse := func(spec string, valid []string) report.Fields {
		f, err := report.ParseFields(spec, valid)
		require.NoError(t, err)
		return f
	}
	cases := []struct {
		name   string
		fields report.Fields
		clean  debtCleanColumns
		group  debtGroupColumns
	}{
		{name: "default", fields: report.Fields{},
			clean: debtCleanColumns{items: debtItemFieldsDefault, bySeverity: debtCleanSeverityFieldsDefault},
			group: debtGroupColumns{items: debtItemFieldsDefault, groups: debtGroupFieldsDefault}},
		{name: "all", fields: parse(report.FieldsAllKeyword, debtItemFieldsValid),
			clean: debtCleanColumns{items: debtItemFieldsAll, bySeverity: debtCleanSeverityFieldsAll},
			group: debtGroupColumns{items: debtItemFieldsAll, groups: debtGroupFieldsAll}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clean, err := resolveDebtCleanColumns(tc.fields)
			require.NoError(t, err)
			assert.Equal(t, tc.clean, clean)
			group, err := resolveDebtGroupColumns(tc.fields)
			require.NoError(t, err)
			assert.Equal(t, tc.group, group)
		})
	}

	t.Run("scoped and item names split in caller order", func(t *testing.T) {
		clean, err := resolveDebtCleanColumns(parse("fix,by_severity.open,id,by_severity.severity", debtCleanFieldsValid))
		require.NoError(t, err)
		assert.Equal(t, debtCleanColumns{items: []string{"fix", "id"}, bySeverity: []string{"open", "severity"}}, clean)
		group, err := resolveDebtGroupColumns(parse("groups.count,file:line,groups.theme", debtGroupFieldsValid))
		require.NoError(t, err)
		assert.Equal(t, debtGroupColumns{items: []string{"file:line"}, groups: []string{"count", "theme"}}, group)
	})
}
