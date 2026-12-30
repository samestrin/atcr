package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/gitexec"
	"github.com/samestrin/atcr/internal/localdebt"
)

// importREADME is a technical-debt table holding one row of each kind the import
// tells apart: the four markers, an Attempts count, a duplicate id, a malformed
// row, a row under an undated section and a cell carrying control characters.
const importREADME = "# Technical Debt\n\n" +
	"## Stats\n\n| Status | Count |\n|---|---|\n| [ ] | 4 |\n\n" +
	"### [2026-10-01] From: branch-a\n\n" +
	"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
	"|---|---|---|---|---|---|---|---|---|---|\n" +
	"| g | [ ] | HIGH | a.go:10 | open problem | fix a | bug | 15 | paperclip-builder | 0 |\n" +
	"| g | [/] | medium | b.go:20 | deferred problem | fix b | bug | 5 | paperclip-builder | 2 |\n" +
	"| g | [x] | LOW | c.go | resolved problem | fix c | style | 1 | paperclip-builder | 1 |\n" +
	"| g | [-] | LOW | d.go:4 | unreproducible \\| piped | fix d | bug | 1 | paperclip-builder | 0 |\n" +
	"| g | [ ] | LOW | e.go:1 | broken | row | with | an | extra | cell | here |\n" +
	"| g | [ ] | LOW | f.go:1 | bell\x07 and \x1b[31mred\x1b[0m\u202e | fix f | bug | 1 | paperclip-builder | 0 |\n\n" +
	"### [November 17, 2026] From Sprint: 35.16.10\n\n" +
	"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source |\n" +
	"|---|---|---|---|---|---|---|---|---|\n" +
	"| g | [x] | HIGH | a.go:10 | open problem | fix a later | bug | 15 | paperclip-reviewer |\n\n" +
	"### Undated notes\n\n" +
	"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source |\n" +
	"|---|---|---|---|---|---|---|---|---|\n" +
	"| g | [ ] | LOW | g.go:1 | undated | fix g | bug | 1 | paperclip-builder |\n"

func writeImportREADME(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "README.md")
	require.NoError(t, os.WriteFile(p, []byte(body), 0o644))
	return p
}

// storeSnapshot maps every file under dir to a hash of its bytes, so two
// snapshots differ exactly when a file was added, removed or changed.
func storeSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil || d.IsDir() {
			return err
		}
		if strings.Contains(p, ".lock") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(dir, p)
		snap[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	require.NoError(t, err)
	return snap
}

func importedByProblem(t *testing.T, dir string) map[string]localdebt.Record {
	t.Helper()
	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	got := map[string]localdebt.Record{}
	for _, r := range recs {
		got[r.Problem] = r
	}
	return got
}

func TestDebtImport_DryRunWritesNothingAndCountsEveryRow(t *testing.T) {
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir, "--dry-run")
	require.NoError(t, err, out)

	// 8 item rows (the Stats checkbox is not one): 5 imported, 1 merged, 2 rejected.
	assert.Contains(t, out, "8 item rows")
	assert.Contains(t, out, "5 imported")
	assert.Contains(t, out, "1 merged")
	assert.Contains(t, out, "2 rejected")
	assert.Contains(t, out, "would write 5")
	assert.Contains(t, out, "has 11 cells")
	assert.Contains(t, out, "no dated")

	_, statErr := os.Stat(dir)
	assert.True(t, os.IsNotExist(statErr), "a dry run must not create the store")
}

func TestDebtImport_WritesStatusAttemptsAndSectionTime(t *testing.T) {
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "wrote 5")

	got := importedByProblem(t, dir)
	require.Len(t, got, 5)

	// The duplicate a.go:10 row keeps the newest section's version.
	open := got["open problem"]
	assert.Equal(t, localdebt.StatusResolved, open.Status)
	assert.Equal(t, "fix a later", open.Fix)
	assert.Equal(t, "2026-11-17T00:00:00Z", open.Timestamp)
	assert.Equal(t, "2026-11-17T00:00:00Z-import", open.RunID)
	assert.Equal(t, "2026-11-17T00:00:00Z", open.ResolvedAt)

	def := got["deferred problem"]
	assert.Equal(t, localdebt.StatusDeferred, def.Status)
	assert.Equal(t, "MEDIUM", def.Severity)
	assert.Equal(t, 2, def.Attempts)
	assert.Equal(t, "2026-10-01T00:00:00Z", def.Timestamp)
	assert.Equal(t, "2026-10-01T00:00:00Z-import", def.RunID)
	assert.Equal(t, "b.go", def.File)
	assert.Equal(t, 20, def.Line)
	assert.Equal(t, localdebt.OriginManual, def.Origin)
	assert.Equal(t, localdebt.SchemaVersion, def.SchemaVersion)
	require.NotNil(t, def.SourceReport)
	assert.Equal(t, "### [2026-10-01] From: branch-a", def.SourceReport.Section)

	res := got["resolved problem"]
	assert.Equal(t, localdebt.StatusResolved, res.Status)
	assert.Equal(t, 0, res.Line)
	assert.Equal(t, 1, res.Attempts)

	assert.Equal(t, localdebt.StatusUnreproducible, got["unreproducible | piped"].Status)

	// Control characters are stripped before the record is written.
	clean, ok := got["bell and [31mred[0m"]
	require.True(t, ok, "stripped problem text; have %v", keys(got))
	assert.Equal(t, "", clean.Status)
	assert.Equal(t, clean.ID, func() string { r := clean; r.StampID(); return r.ID }())
}

func keys(m map[string]localdebt.Record) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

func TestDebtImport_RerunChangesNothing(t *testing.T) {
	for _, layout := range []string{"shards", "events"} {
		t.Run(layout, func(t *testing.T) {
			readme := writeImportREADME(t, importREADME)
			dir := filepath.Join(t.TempDir(), "debt")
			if layout == "events" {
				require.NoError(t, localdebt.EnableEventLayout(dir))
			}

			_, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err)
			before := storeSnapshot(t, dir)
			require.NotEmpty(t, before)

			out, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0")
			assert.Contains(t, out, "5 already in the store")
			assert.Equal(t, before, storeSnapshot(t, dir), "a second import must write no new or changed files")
		})
	}
}

func TestDebtImport_EventLayoutWritesEventFiles(t *testing.T) {
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")
	require.NoError(t, localdebt.EnableEventLayout(dir))

	_, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err)
	recs, err := localdebt.ReadEventRecords(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	assert.Len(t, recs, 5)
}

func TestDebtImport_RejectsUnusableRows(t *testing.T) {
	body := "### [2026-10-01] From: x\n\n" +
		"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
		"|---|---|---|---|---|---|---|---|---|---|\n" +
		"| g | [?] | LOW | a.go:1 | odd marker | f | c | 1 | s | 0 |\n" +
		"| g | [ ] | URGENT | a.go:2 | bad severity | f | c | 1 | s | 0 |\n" +
		"| g | [ ] | LOW |  | no file | f | c | 1 | s | 0 |\n" +
		"| g | [ ] | LOW | a.go:3 |  | f | c | 1 | s | 0 |\n" +
		"| g | [ ] | LOW | a.go:4 | huge est | f | c | 999999 | s | 0 |\n" +
		"| g | [ ] | LOW | a.go:5 | bad attempts | f | c | 1 | s | many |\n" +
		"| g | [ ] | LOW | a.go:6 | fine | f | c | 1 | s | 0 |\n"
	readme := writeImportREADME(t, body)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "7 item rows")
	assert.Contains(t, out, "1 imported")
	assert.Contains(t, out, "6 rejected")
	for _, why := range []string{"marker", "severity", "File", "Problem", "Est Minutes", "Attempts"} {
		assert.Contains(t, out, why)
	}
	assert.Len(t, importedByProblem(t, dir), 1)
}

func TestDebtImport_Args(t *testing.T) {
	_, err := runDebt(t, "import")
	require.Error(t, err)
	_, err = runDebt(t, "import", filepath.Join(t.TempDir(), "missing.md"), "--store", t.TempDir())
	require.Error(t, err)
}

// A row whose cells fit the parser but whose record does not fit the store is
// rejected: every read path skips a line over MaxRecordBytes, so writing it
// would file a record nobody could see.
func TestDebtImport_RejectsOversizedRecord(t *testing.T) {
	// Each backslash encodes as two bytes, so ~600 KB of cell is a ~1.2 MB record.
	huge := strings.Repeat(`\`, localdebt.MaxRecordBytes*6/10)
	body := "### [2026-10-01] From: x\n\n" +
		"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
		"|---|---|---|---|---|---|---|---|---|---|\n" +
		"| g | [ ] | LOW | a.go:1 | too big | " + huge + " | c | 1 | s | 0 |\n"
	readme := writeImportREADME(t, body)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "0 imported")
	assert.Contains(t, out, "1 rejected")
	assert.Contains(t, out, fmt.Sprintf("over the store's %d", localdebt.MaxRecordBytes))
	_, statErr := os.Stat(dir)
	assert.True(t, os.IsNotExist(statErr), "a rejected row must write nothing")
}

// A section dated in a year the store cannot shard is rejected for that reason,
// not as undated, and does not fail the rest of the import.
func TestDebtImport_RejectsUnshardableSectionYear(t *testing.T) {
	body := "### [0000-01-01] From: x\n\n" +
		"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
		"|---|---|---|---|---|---|---|---|---|---|\n" +
		"| g | [ ] | LOW | a.go:1 | year zero | f | c | 1 | s | 0 |\n\n" +
		"### [2026-10-01] From: y\n\n" +
		"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
		"|---|---|---|---|---|---|---|---|---|---|\n" +
		"| g | [ ] | LOW | a.go:2 | fine | f | c | 1 | s | 0 |\n"
	readme := writeImportREADME(t, body)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "1 imported")
	assert.Contains(t, out, "1 rejected")
	assert.Contains(t, out, `section date "0000-01-01"`)
	assert.NotContains(t, out, "no dated")
	assert.Len(t, importedByProblem(t, dir), 1)
}

// TestDebtImport_CarriesTheSourceCellAsReportedBy: a row's Source cell (the seat
// that reported it) is kept on the record as ReportedBy, separate from an
// 11-column table's Reviewers cell, and a rerun still writes nothing.
func TestDebtImport_CarriesTheSourceCellAsReportedBy(t *testing.T) {
	body := importREADME + "\n### [2026-10-05] From: wide\n\n" +
		"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Reviewers | Confidence |\n" +
		"|---|---|---|---|---|---|---|---|---|---|---|\n" +
		"| g | [ ] | LOW | w.go:2 | wide row | fix w | bug | 1 | atcr\x07 | vera, kai | high |\n"
	readme := writeImportREADME(t, body)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	got := importedByProblem(t, dir)

	assert.Equal(t, "paperclip-builder", got["deferred problem"].ReportedBy)
	assert.Equal(t, "paperclip-reviewer", got["open problem"].ReportedBy, "a merged id keeps the newest row's Source")
	wide := got["wide row"]
	assert.Equal(t, "atcr", wide.ReportedBy, "the Source cell is stripped of control characters")
	assert.Equal(t, []string{"vera", "kai"}, wide.Reviewers, "Reviewers stays its own cell")

	before := storeSnapshot(t, dir)
	out, err = runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "wrote 0")
	assert.Equal(t, before, storeSnapshot(t, dir), "a second import must write no new or changed files")
}

// TestDebtImport_RestoresReportedByOnAnEventStore: a store imported before
// reported_by existed is restored by importing the same table again. Each row
// then has two records that tie on id, time and status, and an event store breaks
// that tie by the hash in the file name, so the fold must keep the reporter
// whichever of the two it picks.
func TestDebtImport_RestoresReportedByOnAnEventStore(t *testing.T) {
	var noSource []string
	for _, line := range strings.Split(importREADME, "\n") {
		noSource = append(noSource, strings.ReplaceAll(line, "| paperclip-builder |", "|  |"))
	}
	old := writeImportREADME(t, strings.ReplaceAll(strings.Join(noSource, "\n"), "| paperclip-reviewer |", "|  |"))
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")
	require.NoError(t, localdebt.EnableEventLayout(dir))

	out, err := runDebt(t, "import", old, "--store", dir)
	require.NoError(t, err, out)
	out, err = runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)
	assert.Contains(t, out, "wrote 5 records (0 already in the store)")

	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	folded := localdebt.FoldRecords(recs)
	require.Len(t, folded, 5)
	for _, r := range folded {
		want := "paperclip-builder"
		if r.Problem == "open problem" {
			want = "paperclip-reviewer"
		}
		assert.Equal(t, want, r.ReportedBy, "%s keeps its reporter", r.Problem)
	}
}

// rangeImportREADME holds two rows whose File cell names a line range, one
// single-line row and one row with no line.
const rangeImportREADME = "### [2026-10-01] From: ranges\n\n" +
	"| Group | | Severity | File | Problem | Fix | Category | Est Minutes | Source | Attempts |\n" +
	"|---|---|---|---|---|---|---|---|---|---|\n" +
	"| g | [ ] | HIGH | a.go:109-133 | range one | fix a | bug | 15 | paperclip-builder | 0 |\n" +
	"| g | [x] | LOW | b.go:20 | single line | fix b | bug | 5 | paperclip-builder | 2 |\n" +
	"| g | [/] | LOW | c.go:7-9 | range two | fix c | bug | 5 | paperclip-builder | 0 |\n" +
	"| g | [ ] | LOW | d.go | no line | fix d | bug | 5 | paperclip-builder | 0 |\n"

// preRangeRecords are the store lines the import wrote for rangeImportREADME
// before line_end existed, in row order.
var preRangeRecords = []string{
	`{"schema_version":4,"id":"e84132997c89ebf1","run_id":"2026-10-01T00:00:00Z-import","ts":"2026-10-01T00:00:00Z","severity":"HIGH","file":"a.go","line":109,"problem":"range one","fix":"fix a","category":"bug","est_minutes":15,"evidence":"","reviewers":null,"confidence":"","origin":"manual","reported_by":"paperclip-builder","source_report":{"path":"README.md","section":"### [2026-10-01] From: ranges"}}`,
	`{"schema_version":4,"id":"4aed3041e15803b9","run_id":"2026-10-01T00:00:00Z-import","ts":"2026-10-01T00:00:00Z","severity":"LOW","file":"b.go","line":20,"problem":"single line","fix":"fix b","category":"bug","est_minutes":5,"evidence":"","reviewers":null,"confidence":"","origin":"manual","attempts":2,"reported_by":"paperclip-builder","source_report":{"path":"README.md","section":"### [2026-10-01] From: ranges"},"status":"resolved","resolved_at":"2026-10-01T00:00:00Z"}`,
	`{"schema_version":4,"id":"d645d30126c555b5","run_id":"2026-10-01T00:00:00Z-import","ts":"2026-10-01T00:00:00Z","severity":"LOW","file":"c.go","line":7,"problem":"range two","fix":"fix c","category":"bug","est_minutes":5,"evidence":"","reviewers":null,"confidence":"","origin":"manual","reported_by":"paperclip-builder","source_report":{"path":"README.md","section":"### [2026-10-01] From: ranges"},"status":"deferred"}`,
	`{"schema_version":4,"id":"c591b6fc56f9eeeb","run_id":"2026-10-01T00:00:00Z-import","ts":"2026-10-01T00:00:00Z","severity":"LOW","file":"d.go","line":0,"problem":"no line","fix":"fix d","category":"bug","est_minutes":5,"evidence":"","reviewers":null,"confidence":"","origin":"manual","reported_by":"paperclip-builder","source_report":{"path":"README.md","section":"### [2026-10-01] From: ranges"}}`,
}

// preRangeStore is a store holding preRangeRecords, in the given layout.
func preRangeStore(t *testing.T, layout string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "debt")
	if layout == "events" {
		require.NoError(t, localdebt.EnableEventLayout(dir))
	}
	for _, line := range preRangeRecords {
		var rec localdebt.Record
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		require.NoError(t, localdebt.Append(dir, rec))
	}
	return dir
}

// TestDebtImport_KeepsALineRange: a File cell's `:N-M` suffix is stored as line
// and line_end under the id the row always had, and a row with no range writes
// the same bytes it wrote before line_end existed.
func TestDebtImport_KeepsALineRange(t *testing.T) {
	readme := writeImportREADME(t, rangeImportREADME)
	dir := filepath.Join(t.TempDir(), "debt")

	out, err := runDebt(t, "import", readme, "--store", dir)
	require.NoError(t, err, out)

	b, err := os.ReadFile(filepath.Join(dir, "2026-10.jsonl"))
	require.NoError(t, err)
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	require.Len(t, got, 4)
	assert.Equal(t, preRangeRecords[1], got[1], "a single-line row is byte-identical")
	assert.Equal(t, preRangeRecords[3], got[3], "a row with no line is byte-identical")

	recs := importedByProblem(t, dir)
	one := recs["range one"]
	assert.Equal(t, "a.go", one.File)
	assert.Equal(t, 109, one.Line)
	assert.Equal(t, 133, one.LineEnd)
	assert.Equal(t, "e84132997c89ebf1", one.ID, "the range end is not part of the id")
	assert.Contains(t, got[0], `"line_end":133`)
	assert.Equal(t, 7, recs["range two"].Line)
	assert.Equal(t, 9, recs["range two"].LineEnd)
}

// TestDebtImport_BackfillsLineEndOnce: importing a table again after line_end was
// added writes one record per range row and none for the others, every folded item
// then has its range, and the next import writes nothing, before and after a
// compaction.
func TestDebtImport_BackfillsLineEndOnce(t *testing.T) {
	for _, layout := range []string{"shards", "events"} {
		t.Run(layout, func(t *testing.T) {
			readme := writeImportREADME(t, rangeImportREADME)
			dir := preRangeStore(t, layout)

			out, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 2 records (2 already in the store)")

			assertRanges := func() {
				t.Helper()
				recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{})
				require.NoError(t, err)
				folded := localdebt.FoldRecords(recs)
				require.Len(t, folded, 4)
				want := map[string]int{"range one": 133, "range two": 9}
				for _, r := range folded {
					assert.Equal(t, want[r.Problem], r.LineEnd, r.Problem)
				}
			}
			assertRanges()

			before := storeSnapshot(t, dir)
			out, err = runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0 records (4 already in the store)")
			assert.Equal(t, before, storeSnapshot(t, dir), "the import after the backfill must change no file")

			_, err = localdebt.Compact(dir, localdebt.ReadOpts{})
			require.NoError(t, err)
			assertRanges()
			out, err = runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0 records (4 already in the store)")
		})
	}
}

// allRangeImportREADME is rangeImportREADME with only its two range rows, so no
// row of it matches a stored record written before line_end existed.
var allRangeImportREADME = func() string {
	var keep []string
	for _, line := range strings.Split(rangeImportREADME, "\n") {
		if !strings.Contains(line, "single line") && !strings.Contains(line, "no line") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}()

// TestDebtImport_BackfillKeepsOneSource: a table whose every row is due a
// backfill is still known by the records it wrote before, so a renamed copy of
// it is refused, or takes the stored source once the staged move it was read
// from is gone. It never leaves the store with two sources for one table.
func TestDebtImport_BackfillKeepsOneSource(t *testing.T) {
	olderForms := map[string]func(*localdebt.Record){
		"before line_end":                 func(r *localdebt.Record) { r.LineEnd = 0 },
		"before reported_by":              func(r *localdebt.Record) { r.ReportedBy = "" },
		"before line_end and reported_by": func(r *localdebt.Record) { r.LineEnd, r.ReportedBy = 0, "" },
	}
	for name, older := range olderForms {
		for _, layout := range []string{"shards", "events"} {
			t.Run(name+"/"+layout, func(t *testing.T) {
				// seed is a store holding the table's records in their older form.
				seed := func(t *testing.T, source localdebt.SourceReport) string {
					t.Helper()
					items, err := localdebt.ParseTDItems(strings.NewReader(allRangeImportREADME))
					require.NoError(t, err)
					plan, err := planDebtImport(items, source)
					require.NoError(t, err)
					require.Len(t, plan.Imported, 2)
					dir := filepath.Join(t.TempDir(), "debt")
					if layout == "events" {
						require.NoError(t, localdebt.EnableEventLayout(dir))
					}
					for _, row := range plan.Imported {
						rec := row.Record
						older(&rec)
						require.NoError(t, localdebt.Append(dir, rec))
					}
					return dir
				}
				readme := writeImportREADME(t, allRangeImportREADME)
				renamed := filepath.Join(t.TempDir(), "COPY.md")
				require.NoError(t, os.WriteFile(renamed, []byte(allRangeImportREADME), 0o644))

				given := localdebt.SourceReport{Path: "README.md"}
				dir := seed(t, given)
				before := storeSnapshot(t, dir)
				for _, args := range [][]string{{"--dry-run"}, nil} {
					out, err := runDebt(t, append([]string{"import", renamed, "--store", dir}, args...)...)
					require.ErrorContains(t, err, "refusing to mix sources", out)
					assert.ErrorContains(t, err, "the 2 records already in the store from this table name it as README.md with no commit")
				}
				assert.Equal(t, before, storeSnapshot(t, dir), "a refused import changes no file")

				out, err := runDebt(t, "import", readme, "--store", dir)
				require.NoError(t, err, out)
				assert.Contains(t, out, "wrote 2 records (0 already in the store)")
				assert.Equal(t, []localdebt.SourceReport{given, given, given, given}, pathsAndCommits(importedSources(t, dir)))
				out, err = runDebt(t, "import", renamed, "--store", dir)
				require.NoError(t, err, out)
				assert.Contains(t, out, "wrote 0 records (2 already in the store)", "with nothing left to restore a renamed copy is no conflict")

				moved := localdebt.SourceReport{Path: "docs/td/README.md", Commit: "abc"}
				dir = seed(t, moved)
				out, err = runDebt(t, "import", renamed, "--store", dir)
				require.NoError(t, err, out)
				assert.Contains(t, out, "wrote 2 records (0 already in the store)")
				assert.Equal(t, []localdebt.SourceReport{moved, moved, moved, moved}, pathsAndCommits(importedSources(t, dir)))
			})
		}
	}
}

// pathsAndCommits is srcs without their sections, as storedImportSources keeps
// them.
func pathsAndCommits(srcs []localdebt.SourceReport) []localdebt.SourceReport {
	out := make([]localdebt.SourceReport, len(srcs))
	for i, src := range srcs {
		out[i] = localdebt.SourceReport{Path: src.Path, Commit: src.Commit}
	}
	return out
}

// TestDebtImport_RerunAfterConvertChangesNothing: a store imported, then
// converted to the event layout, takes the same table again with no new file,
// whether it is read from the same path or from a renamed copy of it. The
// README's path names where a row came from, not which finding it is.
func TestDebtImport_RerunAfterConvertChangesNothing(t *testing.T) {
	for _, name := range []string{"README.md", "README.import-copy.md"} {
		t.Run(name, func(t *testing.T) {
			readme := writeImportREADME(t, importREADME)
			dir := filepath.Join(t.TempDir(), "debt")

			out, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			out, err = runDebt(t, "convert", "--store", dir)
			require.NoError(t, err, out)
			require.Contains(t, out, "Converted")
			before := storeSnapshot(t, dir)

			again := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(again, []byte(importREADME), 0o644))
			out, err = runDebt(t, "import", again, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0 records (5 already in the store)")
			assert.Equal(t, before, storeSnapshot(t, dir), "a second import must write no new or changed files")
		})
	}
}

// TestDebtImport_StoreWithAnAddedRecordReruns: the rerun check keys every
// record in the store, and a record `atcr debt add` or reconcile wrote carries
// no source_report. Such a record must not stop the import, and the imported
// rows beside it must still be found.
func TestDebtImport_StoreWithAnAddedRecordReruns(t *testing.T) {
	for _, layout := range []string{"shards", "events"} {
		t.Run(layout, func(t *testing.T) {
			readme := writeImportREADME(t, importREADME)
			dir := filepath.Join(t.TempDir(), "debt")
			if layout == "events" {
				require.NoError(t, localdebt.EnableEventLayout(dir))
			}
			out, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)

			ts := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
			runID, err := localdebt.ManualRunID(ts)
			require.NoError(t, err)
			added := localdebt.Record{
				SchemaVersion: localdebt.SchemaVersion,
				RunID:         runID,
				Timestamp:     ts.Format(time.RFC3339),
				Severity:      "LOW",
				File:          "added.go",
				Line:          3,
				Problem:       "added by hand",
				Origin:        localdebt.OriginManual,
			}
			added.StampID()
			require.NoError(t, localdebt.Append(dir, added))
			before := storeSnapshot(t, dir)

			out, err = runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0 records (5 already in the store)")
			assert.Equal(t, before, storeSnapshot(t, dir), "a second import must write no new or changed files")
		})
	}
}

// importRepo makes the working directory a git repository holding the import
// table at docs/td/README.md, committed, and returns the HEAD commit.
func importRepo(t *testing.T) string {
	t.Helper()
	isolate(t)
	wd := requireIsolatedWorkdir(t)
	runFixtureGit(t, wd, "init", "-q")
	require.NoError(t, os.MkdirAll(filepath.Join(wd, "docs", "td"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wd, "docs", "td", "README.md"), []byte(importREADME), 0o644))
	runFixtureGit(t, wd, "add", "docs/td/README.md")
	runFixtureGit(t, wd, "commit", "-q", "-m", "td list")
	return fixtureHead(t)
}

// fixtureHead is the HEAD commit of the repository in the working directory.
func fixtureHead(t *testing.T) string {
	t.Helper()
	head, err := fixtureGit(".", "rev-parse", "HEAD").Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(head))
}

// importedSources reads every record's source_report from the store, failing
// unless each record carries one.
func importedSources(t *testing.T, dir string) []localdebt.SourceReport {
	t.Helper()
	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	require.NotEmpty(t, recs)
	var srcs []localdebt.SourceReport
	for _, r := range recs {
		require.NotNil(t, r.SourceReport, "%s has no source_report", r.Problem)
		srcs = append(srcs, *r.SourceReport)
	}
	return srcs
}

// TestDebtImport_StagedRenameRecordsOriginalPathAndCommit is the migration
// recipe in docs/technical-debt.md: the README is `git mv`ed to README.import.md,
// imported, then deleted. Each record names the README's original path and the
// HEAD commit that holds it, so the list can still be found after the delete.
func TestDebtImport_StagedRenameRecordsOriginalPathAndCommit(t *testing.T) {
	// The destination's name plays no part: a move to a name with no ".import"
	// in it names the original path just the same.
	for _, dest := range []string{"README.import.md", "old-list.md"} {
		t.Run(dest, func(t *testing.T) {
			importRepo(t)
			// An unrelated staged rename and edit sit beside the README's, so the
			// README's is found among others.
			require.NoError(t, os.WriteFile("a.txt", []byte("a\n"), 0o644))
			runFixtureGit(t, ".", "add", "a.txt")
			runFixtureGit(t, ".", "commit", "-q", "-m", "a")
			head := fixtureHead(t)
			runFixtureGit(t, ".", "mv", "a.txt", "b.txt")
			require.NoError(t, os.WriteFile("c.txt", []byte("c\n"), 0o644))
			runFixtureGit(t, ".", "add", "c.txt")
			runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/"+dest)
			dir := filepath.Join(t.TempDir(), "debt")

			out, err := runDebt(t, "import", "docs/td/"+dest, "--store", dir)
			require.NoError(t, err, out)
			for _, src := range importedSources(t, dir) {
				assert.Equal(t, "docs/td/README.md", src.Path)
				assert.Equal(t, head, src.Commit)
			}
		})
	}
}

// TestDebtImport_CommitBetweenGitCallsKeepsOneHead: the staged move is
// committed between the index diff and the HEAD read. Both come from one read
// of HEAD, so the recorded commit still holds the original path (or, had the
// diff seen the committed state, no commit is recorded at all); the commit
// that moved the README away is never recorded.
func TestDebtImport_CommitBetweenGitCallsKeepsOneHead(t *testing.T) {
	importRepo(t)
	runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
	dir := filepath.Join(t.TempDir(), "debt")
	wd, err := os.Getwd()
	require.NoError(t, err)

	// The commit lands just before the second of the diff and the HEAD read,
	// whichever order stagedRenameSource runs them in.
	var seen int
	committed := false
	stub := gitexec.CommandContextFn
	gitexec.CommandContextFn = func(ctx context.Context, arg ...string) *exec.Cmd {
		if slices.Contains(arg, "HEAD^{commit}") || slices.Contains(arg, "--cached") {
			seen++
			if seen == 2 {
				runFixtureGit(t, ".", "commit", "-q", "-m", "move td list")
				committed = true
			}
		}
		// Real git, pinned to the fixture repository.
		return gitexec.FixtureCommandContext(ctx, wd, arg...)
	}
	defer func() { gitexec.CommandContextFn = stub }()

	out, err := runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
	require.NoError(t, err, out)
	require.True(t, committed, "the move was not committed between the git calls")
	for _, src := range importedSources(t, dir) {
		if src.Commit == "" {
			continue
		}
		assert.Equal(t, "docs/td/README.md", src.Path)
		out, err := fixtureGit(".", "cat-file", "-e", src.Commit+":docs/td/README.md").CombinedOutput()
		assert.NoError(t, err, "recorded commit %s does not hold docs/td/README.md: %s", src.Commit, out)
	}
}

// TestDebtImport_NoStagedRenameOmitsCommit: with no staged move the path stays
// the import argument and no commit is written, even for a file named
// README.import.md: the original name comes from git, never from the file name.
func TestDebtImport_NoStagedRenameOmitsCommit(t *testing.T) {
	cases := map[string]func(t *testing.T) string{
		"committed README": func(t *testing.T) string {
			importRepo(t)
			return "docs/td/README.md"
		},
		"added README.import.md": func(t *testing.T) string {
			importRepo(t)
			require.NoError(t, os.WriteFile("docs/td/README.import.md", []byte(importREADME), 0o644))
			runFixtureGit(t, ".", "add", "docs/td/README.import.md")
			return "docs/td/README.import.md"
		},
		"repository with no commit": func(t *testing.T) string {
			isolate(t)
			runFixtureGit(t, requireIsolatedWorkdir(t), "init", "-q")
			require.NoError(t, os.WriteFile("README.import.md", []byte(importREADME), 0o644))
			runFixtureGit(t, ".", "add", "README.import.md")
			return "README.import.md"
		},
		"untracked README in a repository": func(t *testing.T) string {
			importRepo(t)
			require.NoError(t, os.WriteFile("docs/td/README.import.md", []byte(importREADME), 0o644))
			return "docs/td/README.import.md"
		},
		"not a git repository": func(t *testing.T) string {
			isolate(t)
			require.NoError(t, os.WriteFile("README.import.md", []byte(importREADME), 0o644))
			return "README.import.md"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			readme := setup(t)
			dir := filepath.Join(t.TempDir(), "debt")

			out, err := runDebt(t, "import", readme, "--store", dir)
			require.NoError(t, err, out)
			// A documented fallback is silent: no warning reaches stderr.
			assert.NotContains(t, out, "warning")
			for _, src := range importedSources(t, dir) {
				assert.Equal(t, readme, src.Path)
				assert.Empty(t, src.Commit)
			}
			err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || strings.Contains(p, ".lock") {
					return err
				}
				b, err := os.ReadFile(p)
				require.NoError(t, err)
				assert.NotContains(t, string(b), `"commit"`, "an empty commit is omitted from %s", p)
				return nil
			})
			require.NoError(t, err)
		})
	}
}

// TestDebtImport_RerunAcrossTheRenameCommitChangesNothing: a table imported
// from a staged rename (path and commit recorded) and imported again once the
// move is committed (no commit recorded) is the same findings, so the second
// run writes nothing. The rerun check ignores the commit as it ignores the path.
func TestDebtImport_RerunAcrossTheRenameCommitChangesNothing(t *testing.T) {
	for _, layout := range []string{"shards", "events"} {
		t.Run(layout, func(t *testing.T) {
			importRepo(t)
			runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
			dir := filepath.Join(t.TempDir(), "debt")
			if layout == "events" {
				require.NoError(t, localdebt.EnableEventLayout(dir))
			}
			out, err := runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
			require.NoError(t, err, out)
			require.NotEmpty(t, importedSources(t, dir)[0].Commit)
			before := storeSnapshot(t, dir)

			runFixtureGit(t, ".", "commit", "-q", "-m", "move the list")
			out, err = runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 0 records (5 already in the store)")
			assert.Equal(t, before, storeSnapshot(t, dir), "a second import must write no new or changed files")
		})
	}
}

// failImportAppendAfter makes the import's appends fail once n records are
// written, as a run interrupted part way through leaves the store.
func failImportAppendAfter(t *testing.T, n int) {
	t.Helper()
	stub := importAppend
	written := 0
	importAppend = func(dir string, rec localdebt.Record) error {
		if written == n {
			return fmt.Errorf("disk full")
		}
		written++
		return localdebt.Append(dir, rec)
	}
	t.Cleanup(func() { importAppend = stub })
}

// sourceKey is the part of a source_report that names where a row was read
// from: its path and commit.
func sourceKey(src localdebt.SourceReport) string { return src.Path + "@" + src.Commit }

// TestDebtImport_RetryAfterTheMoveCommitReusesTheStoredSource: the first run
// imports from a staged move and stops part way; the move is committed; the
// retry finds no staged move, so it would name the README as given with no
// commit. It finishes the pending rows with the source the first run's records
// carry instead, so the import holds one source.
func TestDebtImport_RetryAfterTheMoveCommitReusesTheStoredSource(t *testing.T) {
	for _, layout := range []string{"shards", "events"} {
		t.Run(layout, func(t *testing.T) {
			importRepo(t)
			runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
			head := fixtureHead(t)
			dir := filepath.Join(t.TempDir(), "debt")
			if layout == "events" {
				require.NoError(t, localdebt.EnableEventLayout(dir))
			}
			restore := importAppend
			failImportAppendAfter(t, 2)
			out, err := runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
			require.ErrorContains(t, err, "wrote 2 of 5 records", out)
			require.Len(t, importedSources(t, dir), 2)
			importAppend = restore

			runFixtureGit(t, ".", "commit", "-q", "-m", "move the list")
			out, err = runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
			require.NoError(t, err, out)
			assert.Contains(t, out, "wrote 3 records (2 already in the store)")
			srcs := importedSources(t, dir)
			require.Len(t, srcs, 5)
			for _, src := range srcs {
				assert.Equal(t, "docs/td/README.md", src.Path)
				assert.Equal(t, head, src.Commit)
			}
		})
	}
}

// TestDebtImport_RetryRefusesToMixSources: when the records already in the
// store disagree with the source a retry would write, and that source cannot be
// taken from them, the retry refuses before its first append and names the
// cause. The store is unchanged.
func TestDebtImport_RetryRefusesToMixSources(t *testing.T) {
	cases := map[string]struct {
		// setup leaves a partial import in dir and returns the README to retry.
		setup func(t *testing.T, dir string) string
		want  string
	}{
		"stored records carry two sources": {
			setup: func(t *testing.T, dir string) string {
				importRepo(t)
				runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
				failImportAppendAfter(t, 2)
				_, err := runDebt(t, "import", "docs/td/README.import.md", "--store", dir)
				require.Error(t, err)
				// A third row written with another source, as a build from before
				// this check could leave it.
				runFixtureGit(t, ".", "commit", "-q", "-m", "move the list")
				items, err := localdebt.ParseTDItems(strings.NewReader(importREADME))
				require.NoError(t, err)
				plan, err := planDebtImport(items, localdebt.SourceReport{Path: "docs/td/README.import.md"})
				require.NoError(t, err)
				require.NoError(t, localdebt.Append(dir, plan.Imported[2].Record))
				return "docs/td/README.import.md"
			},
			want: "2 different sources",
		},
		"stored records carry no commit and this run reads a staged move": {
			setup: func(t *testing.T, dir string) string {
				importRepo(t)
				failImportAppendAfter(t, 2)
				_, err := runDebt(t, "import", "docs/td/README.md", "--store", dir)
				require.Error(t, err)
				runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
				return "docs/td/README.import.md"
			},
			want: "docs/td/README.md with no commit",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "debt")
			readme := tc.setup(t, dir)
			before := storeSnapshot(t, dir)
			beforeSrcs := map[string]bool{}
			for _, src := range importedSources(t, dir) {
				beforeSrcs[sourceKey(src)] = true
			}
			calls := 0
			stub := importAppend
			importAppend = func(dir string, rec localdebt.Record) error {
				calls++
				return localdebt.Append(dir, rec)
			}
			t.Cleanup(func() { importAppend = stub })

			for _, dry := range []bool{true, false} {
				args := []string{"import", readme, "--store", dir}
				if dry {
					args = append(args, "--dry-run")
				}
				out, err := runDebt(t, args...)
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to mix sources")
				assert.Contains(t, err.Error(), tc.want)
			}
			assert.Zero(t, calls, "a refused import appends nothing")
			assert.Equal(t, before, storeSnapshot(t, dir), "a refused import changes no file")
			for _, src := range importedSources(t, dir) {
				assert.True(t, beforeSrcs[sourceKey(src)], "no new source %s", sourceKey(src))
			}
		})
	}
}

// TestRetrySource covers each way the stored sources can meet this run's.
func TestRetrySource(t *testing.T) {
	moved := localdebt.SourceReport{Path: "docs/td/README.md", Commit: "abc"}
	given := localdebt.SourceReport{Path: "docs/td/README.import.md"}
	cases := map[string]struct {
		source  localdebt.SourceReport
		earlier []localdebt.SourceReport
		want    localdebt.SourceReport
		err     string
	}{
		"no earlier record":            {source: given, want: given},
		"earlier records agree":        {source: moved, earlier: []localdebt.SourceReport{moved, moved}, want: moved},
		"staged move gone, one stored": {source: given, earlier: []localdebt.SourceReport{moved, moved}, want: moved},
		"two stored sources": {source: given, earlier: []localdebt.SourceReport{moved, given},
			err: "the 2 records already in the store from this table carry 2 different sources (docs/td/README.import.md with no commit; docs/td/README.md at commit abc)"},
		"stored has no commit": {source: moved, earlier: []localdebt.SourceReport{given},
			err: "name it as docs/td/README.import.md with no commit, and this run reads it as docs/td/README.md at commit abc"},
		"stored and this run carry different commits": {source: moved, earlier: []localdebt.SourceReport{{Path: moved.Path, Commit: "def"}},
			err: "at commit def, and this run reads it as docs/td/README.md at commit abc"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := retrySource(tc.source, tc.earlier)
			if tc.err != "" {
				require.ErrorContains(t, err, "refusing to mix sources")
				assert.ErrorContains(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestDebtImport_ImportKeyIgnoresPathAndCommit pins importKey: the same record
// read from another path or commit is the same import.
func TestDebtImport_ImportKeyIgnoresPathAndCommit(t *testing.T) {
	items, err := localdebt.ParseTDItems(strings.NewReader(importREADME))
	require.NoError(t, err)
	a, err := planDebtImport(items, localdebt.SourceReport{Path: "docs/td/README.md", Commit: "abc"})
	require.NoError(t, err)
	b, err := planDebtImport(items, localdebt.SourceReport{Path: "README.import.md"})
	require.NoError(t, err)
	require.Len(t, b.Imported, len(a.Imported))
	for i := range a.Imported {
		assert.Equal(t, importKey(a.Imported[i].Record), importKey(b.Imported[i].Record))
	}
	other := a.Imported[0].Record
	other.Problem += " changed"
	assert.NotEqual(t, importKey(a.Imported[0].Record), importKey(other))
}

// runDebtImportCtx runs `atcr debt import` under ctx, returning stdout and
// stderr apart so a test can tell a warning from the report.
func runDebtImportCtx(t *testing.T, ctx context.Context, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newDebtCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs(append([]string{"import"}, args...))
	err = cmd.ExecuteContext(ctx)
	return out.String(), errOut.String(), err
}

// stubImportGit replaces the git runner for the rest of the test: a call whose
// arguments contain match runs replace, and every other call runs real git in
// the fixture repository.
func stubImportGit(t *testing.T, match string, replace func(ctx context.Context, arg []string) *exec.Cmd) {
	t.Helper()
	wd, err := os.Getwd()
	require.NoError(t, err)
	stub := gitexec.CommandContextFn
	gitexec.CommandContextFn = func(ctx context.Context, arg ...string) *exec.Cmd {
		if slices.Contains(arg, match) {
			return replace(ctx, arg)
		}
		return gitexec.FixtureCommandContext(ctx, wd, arg...)
	}
	t.Cleanup(func() { gitexec.CommandContextFn = stub })
}

// failingGit is a command that prints msg on stderr and exits with code.
func failingGit(ctx context.Context, msg string, code int) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", fmt.Sprintf(`printf '%%s\n' "$0" >&2; exit %d`, code), msg)
}

// TestDebtImport_UnexpectedGitErrorWarns: a git failure that is not one of the
// documented fallbacks (no repository, no commit yet, no staged move) is
// reported on stderr. The import still runs, naming the README as given with no
// commit, and the report on stdout is unchanged.
func TestDebtImport_UnexpectedGitErrorWarns(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T)
		want  string
	}{
		"safe-directory rejection": {
			setup: func(t *testing.T) {
				// git's own test switch makes the repository look owned by
				// someone else, as a checkout made by another user does.
				// A pinned GIT_DIR skips git's ownership check, so the fixture
				// command drops its pin and finds the repository from its working
				// directory; the fixture's GIT_CEILING_DIRECTORIES keeps that
				// search inside the fixture.
				wd, err := os.Getwd()
				require.NoError(t, err)
				stubImportGit(t, "--literal-pathspecs", func(ctx context.Context, arg []string) *exec.Cmd {
					cmd := gitexec.FixtureCommandContext(ctx, wd, arg...)
					cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool {
						return strings.HasPrefix(kv, "GIT_DIR=") || strings.HasPrefix(kv, "GIT_WORK_TREE=")
					})
					cmd.Env = append(cmd.Env, "GIT_TEST_ASSUME_DIFFERENT_OWNER=1")
					return cmd
				})
			},
			want: "dubious ownership",
		},
		"unreadable index": {
			setup: func(t *testing.T) {
				require.NoError(t, os.WriteFile(filepath.Join(".git", "index"), []byte("garbage"), 0o644))
			},
			want: "index file",
		},
		"HEAD unreadable": {
			setup: func(t *testing.T) {
				stubImportGit(t, "HEAD^{commit}", func(ctx context.Context, _ []string) *exec.Cmd {
					return failingGit(ctx, "fatal: bad object HEAD", 128)
				})
			},
			want: "bad object HEAD",
		},
		"HEAD commit missing": {
			// The ref still names a commit, but its object is gone. git's
			// quiet HEAD^{commit} read exits 1 with no message, as for a
			// repository with no commit yet; this one must still warn.
			setup: func(t *testing.T) {
				head := fixtureHead(t)
				require.NoError(t, os.Remove(filepath.Join(".git", "objects", head[:2], head[2:])))
			},
			want: "cannot be read",
		},
		"index diff fails": {
			setup: func(t *testing.T) {
				stubImportGit(t, "--cached", func(ctx context.Context, _ []string) *exec.Cmd {
					return failingGit(ctx, "fatal: unable to read tree", 128)
				})
			},
			want: "unable to read tree",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			importRepo(t)
			runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
			tc.setup(t)
			dir := filepath.Join(t.TempDir(), "debt")

			stdout, stderr, err := runDebtImportCtx(t, context.Background(), "docs/td/README.import.md", "--store", dir)
			require.NoError(t, err, stdout+stderr)
			assert.Contains(t, stderr, "warning")
			assert.Contains(t, stderr, tc.want)
			assert.Contains(t, stderr, "README.import.md")
			assert.NotContains(t, stdout, "warning")
			assert.Contains(t, stdout, "wrote 5")
			for _, src := range importedSources(t, dir) {
				assert.Equal(t, "docs/td/README.import.md", src.Path)
				assert.Empty(t, src.Commit)
			}
		})
	}
}

// TestDebtImport_ContextDoneStopsTheImport: a cancelled context, or one whose
// deadline passes while git runs, stops the import with the context's error
// and writes nothing, rather than importing without the original path.
func TestDebtImport_ContextDoneStopsTheImport(t *testing.T) {
	cases := map[string]struct {
		ctx  func(t *testing.T) context.Context
		want error
	}{
		"cancelled": {
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			want: context.Canceled,
		},
		"deadline": {
			ctx: func(t *testing.T) context.Context {
				// git hangs past the deadline, as on a stuck network mount.
				stubImportGit(t, "ls-files", func(ctx context.Context, _ []string) *exec.Cmd {
					return exec.CommandContext(ctx, "sleep", "30")
				})
				ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			want: context.DeadlineExceeded,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			importRepo(t)
			runFixtureGit(t, ".", "mv", "docs/td/README.md", "docs/td/README.import.md")
			dir := filepath.Join(t.TempDir(), "debt")

			stdout, stderr, err := runDebtImportCtx(t, tc.ctx(t), "docs/td/README.import.md", "--store", dir)
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want)
			assert.NotContains(t, stdout, "wrote")
			assert.NotContains(t, stderr, "warning")
			_, statErr := os.Stat(dir)
			assert.True(t, os.IsNotExist(statErr), "a stopped import must not create the store")
		})
	}
}
