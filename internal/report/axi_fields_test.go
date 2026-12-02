package report

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	toon "github.com/toon-format/toon-go"

	reclib "github.com/samestrin/atcr/reconcile"
)

// fieldsSummary is a review summary with every count distinct, so a column
// landing in the wrong place shows as a wrong value.
func fieldsSummary() ReviewSummaryAXI {
	return ReviewSummaryAXI{
		ID: "2026-06-10_x", Dir: "/tmp/r", AgentsSucceeded: 3, AgentsTotal: 4,
		AgentsFailed: 1, AgentsTimedOut: 5, APICalls: 12, FindingsTotal: 7,
		FindingsCritical: 1, FindingsHigh: 2, FindingsMedium: 6, FindingsLow: 8,
	}
}

func mustParse(t *testing.T, spec string, valid []string) Fields {
	t.Helper()
	f, err := ParseFields(spec, valid)
	require.NoError(t, err)
	return f
}

// TestAXIFields_FindingsDefault is the owner's default (EST-9320 Q3): findings
// rows carry id, severity, file:line and problem, in that order, on both the
// paginated CLI path and the base Render(FormatAXI) encoder.
func TestAXIFields_FindingsDefault(t *testing.T) {
	want := []string{"id", "severity", "file:line", "problem"}
	assert.Equal(t, want, FindingsFieldsDefault)

	findings := withFindingIDs(sample())
	var paged, plain bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&paged, findings, AXIMaxLinesDefault, Fields{}))
	require.NoError(t, Render(&plain, findings, FormatAXI))
	for name, payload := range map[string][]byte{"paginated": paged.Bytes(), "Render": plain.Bytes()} {
		doc := decodeAXI(t, payload)
		assert.Equalf(t, want, doc.Fields, "%s: default findings columns", name)
		require.Lenf(t, doc.Rows, 2, "%s", name)
		assert.Equalf(t, findings[0].ID, doc.Rows[0]["id"], "%s", name)
		assert.Equalf(t, "auth.go:42", doc.Rows[0]["file:line"], "%s", name)
		assert.Equalf(t, findings[0].Problem, doc.Rows[0]["problem"], "%s", name)
	}
}

// TestAXIFields_FindingsDefaultIgnoresOptionalSignals pins that an optional
// signal (fix_warning here) no longer widens the default row: the default is a
// fixed four-column set, so the schema does not depend on the data.
func TestAXIFields_FindingsDefaultIgnoresOptionalSignals(t *testing.T) {
	f := sample()
	f[0].FixWarning = "w"
	var b bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&b, f, AXIMaxLinesDefault, Fields{}))
	assert.Equal(t, FindingsFieldsDefault, decodeAXI(t, b.Bytes()).Fields)
}

// TestAXIFields_ReviewSummaryDefault is the owner's summary default.
func TestAXIFields_ReviewSummaryDefault(t *testing.T) {
	want := []string{"id", "dir", "agents_succeeded", "findings_total"}
	assert.Equal(t, want, ReviewSummaryFieldsDefault)

	s := fieldsSummary()
	s.CoverageMeasured, s.BinsReviewed = true, 9
	var b bytes.Buffer
	require.NoError(t, RenderReviewSummaryAXI(&b, s, Fields{}))
	doc := decodeAXI(t, b.Bytes())
	assert.Equal(t, want, doc.Fields, "coverage columns are not in the default either")
	require.Len(t, doc.Rows, 1)
	assert.Equal(t, "3", doc.Rows[0]["agents_succeeded"])
	assert.Equal(t, "7", doc.Rows[0]["findings_total"])
}

// TestAXIFields_CallerOrder pins that --fields emits the named columns in the
// caller's order, not the renderer's.
func TestAXIFields_CallerOrder(t *testing.T) {
	sel := mustParse(t, "problem, est_minutes ,id", FindingsFields)
	var b bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&b, withFindingIDs(sample()), AXIMaxLinesDefault, sel))
	doc := decodeAXI(t, b.Bytes())
	assert.Equal(t, []string{"problem", "est_minutes", "id"}, doc.Fields)
	assert.Equal(t, "15", doc.Rows[0]["est_minutes"])

	ss := mustParse(t, "findings_low,dir", ReviewSummaryFields)
	var s bytes.Buffer
	require.NoError(t, RenderReviewSummaryAXI(&s, fieldsSummary(), ss))
	sd := decodeAXI(t, s.Bytes())
	assert.Equal(t, []string{"findings_low", "dir"}, sd.Fields)
	assert.Equal(t, "8", sd.Rows[0]["findings_low"])
}

// TestAXIFields_SelectedOptionalColumnIsDeclared pins that naming an optional
// column declares it even when no finding carries the signal: the schema
// follows --fields, and an absent typed cell is null (TOON's absence form), as
// in a mixed payload.
func TestAXIFields_SelectedOptionalColumnIsDeclared(t *testing.T) {
	sel := mustParse(t, "id,fix_warning,evidence_exec.exit_code", FindingsFields)
	var b bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&b, withFindingIDs(sample()), AXIMaxLinesDefault, sel))
	doc := decodeAXI(t, b.Bytes())
	assert.Equal(t, []string{"id", "fix_warning", "evidence_exec.exit_code"}, doc.Fields)
	assert.Equal(t, "", doc.Rows[0]["fix_warning"])
	assert.Contains(t, b.String(), ",null\n")
}

// TestAXIFields_SelectedCoverageColumn pins the summary's coverage columns
// under --fields: a measured run emits the real counts, and a run that measured
// no coverage emits null (not a 0 that would read as "nothing covered").
func TestAXIFields_SelectedCoverageColumn(t *testing.T) {
	sel := mustParse(t, "bins_reviewed,dir,files_in_scope", ReviewSummaryFields)

	s := fieldsSummary()
	s.CoverageMeasured, s.BinsReviewed, s.BinsPlanned, s.FilesCovered, s.FilesInScope = true, 68, 70, 41, 44
	var m bytes.Buffer
	require.NoError(t, RenderReviewSummaryAXI(&m, s, sel))
	doc := decodeAXI(t, m.Bytes())
	assert.Equal(t, []string{"bins_reviewed", "dir", "files_in_scope"}, doc.Fields)
	assert.Equal(t, "review_summary[1]{bins_reviewed,dir,files_in_scope}:\n  68,/tmp/r,44\n", m.String())

	var u bytes.Buffer
	require.NoError(t, RenderReviewSummaryAXI(&u, fieldsSummary(), sel))
	decodeAXI(t, u.Bytes())
	assert.Equal(t, "review_summary[1]{bins_reviewed,dir,files_in_scope}:\n  null,/tmp/r,null\n", u.String())
}

// TestAXIFields_AllRestoresPreviousColumns is the full restore: --fields all
// emits exactly the columns the renderers emitted before the four-field
// default, including the data-dependent optional columns.
func TestAXIFields_AllRestoresPreviousColumns(t *testing.T) {
	f := withFindingIDs(sample())
	f[0].Verification = &reclib.Verification{Verdict: "confirmed", ChallengeSurvived: true}
	f[1].FixReview = "r"
	sel := mustParse(t, "all", FindingsFields)
	var b bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&b, f, AXIMaxLinesDefault, sel))
	cols := axiColumnsFor(f)
	want := append(cols.header()[:9:9], "id")
	want = append(want, cols.header()[9:]...)
	assert.Equal(t, want, decodeAXI(t, b.Bytes()).Fields)

	s := fieldsSummary()
	s.CoverageMeasured = true
	var r bytes.Buffer
	require.NoError(t, RenderReviewSummaryAXI(&r, s, mustParse(t, "all", ReviewSummaryFields)))
	assert.Equal(t, s.header(), decodeAXI(t, r.Bytes()).Fields)
}

// TestAXIFields_ExplicitFullListRestoresBaseColumns pins the other restore
// route: naming every base column, in the old order, reproduces the old base
// row byte-for-byte.
func TestAXIFields_ExplicitFullListRestoresBaseColumns(t *testing.T) {
	f := withFindingIDs(sample())
	full := "severity,file:line,problem,fix,category,est_minutes,evidence,reviewers,confidence,id"
	var named, all bytes.Buffer
	require.NoError(t, RenderAXIPaginated(&named, f, AXIMaxLinesDefault, mustParse(t, full, FindingsFields)))
	require.NoError(t, RenderAXIPaginated(&all, f, AXIMaxLinesDefault, AllFields))
	assert.Equal(t, all.String(), named.String())
}

// TestAXIFields_UnknownFieldNamesTheValidOnes is the structured error: an
// unknown name is an *UnknownFieldError whose message lists every valid field
// (and the all keyword), with the bad name sanitized.
func TestAXIFields_UnknownFieldNamesTheValidOnes(t *testing.T) {
	_, err := ParseFields("id,sevrity", FindingsFields)
	var uf *UnknownFieldError
	require.ErrorAs(t, err, &uf)
	assert.Equal(t, "sevrity", uf.Field)
	assert.Equal(t, FindingsFields, uf.Valid)
	for _, v := range FindingsFields {
		assert.Contains(t, err.Error(), v)
	}
	assert.Contains(t, err.Error(), "all")

	_, err = ParseFields("bins\x1b[31m", ReviewSummaryFields)
	require.ErrorAs(t, err, &uf)
	assert.NotContains(t, err.Error(), "\x1b", "the echoed name must be sanitized")
	for _, v := range ReviewSummaryFields {
		assert.Contains(t, err.Error(), v)
	}

	// A summary name is not a findings field.
	_, err = ParseFields("dir", FindingsFields)
	require.ErrorAs(t, err, &uf)
}

// TestAXIFields_MalformedLists covers the input forms the plan refinement
// names: an empty entry, a duplicate, an empty list, all mixed with names.
func TestAXIFields_MalformedLists(t *testing.T) {
	for _, spec := range []string{"id,,problem", "id,id", " id , id", "", " ", ",", "all,id", "id,all"} {
		_, err := ParseFields(spec, FindingsFields)
		require.Errorf(t, err, "spec %q", spec)
		var uf *UnknownFieldError
		assert.Falsef(t, errors.As(err, &uf), "spec %q is malformed, not unknown", spec)
	}
}

// TestAXIFields_RendererRejectsForeignSelection pins the renderer's own guard:
// a selection parsed for the summary cannot silently render as findings.
func TestAXIFields_RendererRejectsForeignSelection(t *testing.T) {
	sel := mustParse(t, "dir", ReviewSummaryFields)
	var b bytes.Buffer
	err := RenderAXIPaginated(&b, sample(), AXIMaxLinesDefault, sel)
	var uf *UnknownFieldError
	require.ErrorAs(t, err, &uf)
	assert.Empty(t, b.String(), "nothing is written on a selection error")
}

// TestAXIFields_JSONUnchanged pins that nothing is removed from JSON: the
// --format json bytes are the full findings marshal whatever the AXI defaults.
func TestAXIFields_JSONUnchanged(t *testing.T) {
	f := withFindingIDs(sample())
	var b bytes.Buffer
	require.NoError(t, Render(&b, f, FormatJSON))
	want, err := json.MarshalIndent(f, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(want)+"\n", b.String())
	assert.True(t, strings.Contains(b.String(), `"fix"`) && strings.Contains(b.String(), `"reviewers"`))
}

// mustDoc unwraps a doc builder's result for table-driven tests.
func mustDoc[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// TestAXIFields_ScopeSplitsRowKinds pins the per-row-kind split a payload with
// two row kinds uses (epic 165.1.1 T2): a key.<name> entry selects that row
// kind, an unprefixed entry the primary rows, and a row kind the selection does
// not name keeps its default.
func TestAXIFields_ScopeSplitsRowKinds(t *testing.T) {
	valid := []string{"id", "problem", "by_severity.severity", "by_severity.open"}
	f, err := ParseFields("by_severity.open,problem,id", valid)
	require.NoError(t, err)

	rows, err := f.Unscoped("by_severity").Select([]string{"id"}, []string{"id", "problem"}, []string{"id", "problem"})
	require.NoError(t, err)
	assert.Equal(t, []string{"problem", "id"}, rows, "caller order, prefixed names excluded")
	sev, err := f.Scope("by_severity").Select([]string{"severity"}, []string{"severity", "open"}, []string{"severity", "open"})
	require.NoError(t, err)
	assert.Equal(t, []string{"open"}, sev, "the prefix is removed")

	only, err := ParseFields("problem", valid)
	require.NoError(t, err)
	sev, err = only.Scope("by_severity").Select([]string{"severity"}, []string{"severity", "open"}, []string{"severity", "open"})
	require.NoError(t, err)
	assert.Equal(t, []string{"severity"}, sev, "an unnamed row kind keeps its default")

	sev, err = AllFields.Scope("by_severity").Select([]string{"severity"}, []string{"severity", "open"}, []string{"severity", "open"})
	require.NoError(t, err)
	assert.Equal(t, []string{"severity", "open"}, sev, "all restores every row kind")
	rows, err = AllFields.Unscoped("by_severity").Select([]string{"id"}, []string{"id", "problem"}, []string{"id", "problem"})
	require.NoError(t, err)
	assert.Equal(t, []string{"id", "problem"}, rows)

	rows, err = Fields{}.Select([]string{"id"}, []string{"id", "problem"}, []string{"id", "problem"})
	require.NoError(t, err)
	assert.Equal(t, []string{"id"}, rows, "the zero value is the default")
}

// TestAXIFields_SelectRejectsForeignNames pins that Select refuses a name
// outside the row kind's valid list rather than emitting an empty cell.
func TestAXIFields_SelectRejectsForeignNames(t *testing.T) {
	f, err := ParseFields("theme", []string{"theme"})
	require.NoError(t, err)
	_, err = f.Select([]string{"id"}, []string{"id"}, []string{"id"})
	var ue *UnknownFieldError
	require.True(t, errors.As(err, &ue), "got %v", err)
	assert.Equal(t, "theme", ue.Field)
}

// TestAXIFields_ProjectOrdersCells pins Project: the named cells in the given
// order.
func TestAXIFields_ProjectOrdersCells(t *testing.T) {
	row := []toon.Field{{Key: "a", Value: 1}, {Key: "b", Value: "x"}, {Key: "c", Value: true}}
	got := Project(row, []string{"c", "a"})
	assert.Equal(t, toon.NewObject(toon.Field{Key: "c", Value: true}, toon.Field{Key: "a", Value: 1}), got)
}
