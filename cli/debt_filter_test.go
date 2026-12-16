package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
	reclib "github.com/samestrin/atcr/reconcile"
)

// debtFilterFixture is the store twin of testdata/debt_filter/fixture_README.md:
// the same eight rows, with the [x] row stored as resolved. The golden_*.json
// files were captured by running `llm-support td-filter` over that README, so
// these tests assert the selection and the counts without the original binary.
var debtFilterFixture = []struct {
	status, sev, file string
	line, est         int
	conf              string
}{
	{"", "HIGH", "a.go", 10, 10, "high"},
	{"", "LOW", "b.go", 20, 45, "low"},
	{localdebt.StatusResolved, "CRITICAL", "c.go", 5, 5, "high"},
	{"", "MEDIUM", "d.go", 7, 3000, "medium"},
	{"", "CRITICAL", "e.go", 1, 29, "high"},
	{"", "HIGH", "f.go", 2, 30, "medium"},
	{"", "LOW", "g.go", 3, 2879, "low"},
	{"", "MEDIUM", "h.go", 4, 2880, "high"},
}

func debtFilterStore(t *testing.T) string {
	t.Helper()
	var recs []localdebt.Record
	for _, f := range debtFilterFixture {
		r := localdebt.Record{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
			Status: f.status, Severity: f.sev, File: f.file, Line: f.line, EstMinutes: f.est,
			Confidence: f.conf, Problem: "p", Fix: "f", Category: "cat",
		}
		r.StampID()
		recs = append(recs, r)
	}
	return writeLocalDebt(t, recs...)
}

type debtFilterGolden struct {
	Files   []string          `json:"files"`
	Summary debtFilterSummary `json:"summary"`
}

func TestDebtFilter_GoldenMatchesTdFilter(t *testing.T) {
	dir := debtFilterStore(t)
	cases := map[string][]string{
		"quick":    {"--mode", "quick-wins", "--max", "100"},
		"backlog":  {"--mode", "backlog", "--max", "100"},
		"all":      {"--mode", "all", "--max", "100"},
		"sev":      {"--mode", "all", "--max", "100", "--severity", "high,critical"},
		"conf":     {"--mode", "all", "--max", "100", "--confidence", "high,medium"},
		"both":     {"--mode", "quick-wins", "--max", "100", "--severity", "high,critical,low", "--confidence", "high"},
		"combined": {"--mode", "all", "--max", "100", "--severity", "high,critical,low", "--confidence", "high"},
		"capped":   {"--mode", "all", "--max", "2"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "debt_filter", "golden_"+name+".json"))
			require.NoError(t, err)
			var want debtFilterGolden
			require.NoError(t, json.Unmarshal(raw, &want))

			out, err := runDebt(t, append([]string{"filter", "--dir", dir}, args...)...)
			require.NoError(t, err)
			var got debtFilterDoc
			require.NoError(t, json.Unmarshal([]byte(out), &got))

			assert.Equal(t, want.Summary, got.Summary)
			if name == "capped" {
				// Intended difference: the original keeps the first N in source
				// order, the store has no source order, so the cap keeps the N most
				// severe (a.go HIGH is the older of the two HIGHs, e.go CRITICAL first).
				assert.Equal(t, []string{"e.go", "a.go"}, filesOf(got.Items))
				return
			}
			var wantFiles []string
			for _, f := range want.Files {
				wantFiles = append(wantFiles, strings.Split(f, ":")[0])
			}
			gotFiles := filesOf(got.Items)
			sort.Strings(wantFiles)
			sort.Strings(gotFiles)
			assert.Equal(t, wantFiles, gotFiles)
		})
	}
}

func filesOf(recs []localdebt.Record) []string {
	out := []string{}
	for _, r := range recs {
		out = append(out, r.File)
	}
	return out
}

func TestDebtFilter_DefaultsAndStatus(t *testing.T) {
	dir := debtFilterStore(t)
	out, err := runDebt(t, "filter", "--dir", dir)
	require.NoError(t, err)
	var got debtFilterDoc
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, 10, got.Summary.Max)
	assert.Equal(t, "quick-wins", got.Summary.Mode)
	assert.Equal(t, []string{"e.go", "a.go"}, filesOf(got.Items), "default --status open, most severe first")

	out, err = runDebt(t, "filter", "--dir", dir, "--status", "resolved", "--mode", "all")
	require.NoError(t, err)
	got = debtFilterDoc{}
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, []string{"c.go"}, filesOf(got.Items))
	assert.Equal(t, 1, got.Summary.Total)
}

func TestDebtFilter_EmptyStoreEmitsEmptyItems(t *testing.T) {
	out, err := runDebt(t, "filter", "--dir", t.TempDir())
	require.NoError(t, err)
	assert.Contains(t, out, `"items": []`)
}

func TestDebtFilter_UsageErrors(t *testing.T) {
	dir := debtFilterStore(t)
	for _, args := range [][]string{
		{"--mode", "bogus"}, {"--severity", "nope"}, {"--confidence", "maybe"},
		{"--status", "nope"}, {"--max", "-1"},
	} {
		_, err := runDebt(t, append([]string{"filter", "--dir", dir}, args...)...)
		require.Error(t, err, strings.Join(args, " "))
		assert.Equal(t, exitUsage, exitCode(err), strings.Join(args, " "))
	}
}

func TestDebtFilter_AXI(t *testing.T) {
	dir := debtFilterStore(t)
	// Through the real root, so the test proves a user can select the flag.
	code, stdout, _ := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--mode", "all", "--max", "3")
	require.Equal(t, 0, code)
	assert.Contains(t, stdout, `items[3]{id,severity,"file:line",problem}:`)
	assert.Contains(t, stdout, "matched: 7")
}

func TestDebtFilter_LegacyPipeRejected(t *testing.T) {
	dir := debtFilterStore(t)
	code, _, _ := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi", "--legacy-pipe")
	assert.Equal(t, 2, code)

	t.Setenv("ATCR_LEGACY_PIPE", "1")
	code, stdout, stderr := execCmdSplit(t, "debt", "filter", "--dir", dir, "--axi")
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "items[")
	assert.NotContains(t, stderr, "deprecated", "no deprecation notice for an encoder this command lacks")
}

// writeOnceAppender is a stderr sink that appends rec to the store on its first
// write. The store's read path warns on a malformed line, so the first read of a
// store carrying one triggers it: a writer landing mid-command, deterministically.
type writeOnceAppender struct {
	t    *testing.T
	dir  string
	rec  localdebt.Record
	done bool
}

func (w *writeOnceAppender) Write(p []byte) (int, error) {
	if !w.done {
		w.done = true
		require.NoError(w.t, localdebt.Append(w.dir, w.rec))
	}
	return len(p), nil
}

// TestDebtFilter_OneReadSummaryMatchesItems pins that summary and items come from
// one read of the store: a record appended after the first read must not reach
// items without reaching summary.matched (or the reverse).
func TestDebtFilter_OneReadSummaryMatchesItems(t *testing.T) {
	dir := debtFilterStore(t)
	files, err := localdebt.RecordFiles(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	f, err := os.OpenFile(files[0], os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("not json\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	// An earlier month, so it lands in a new shard the in-flight read never lists.
	late := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-09-01T10:00:00Z-x", Timestamp: "2026-09-01T10:00:00Z",
		Severity: "CRITICAL", File: "late.go", Line: 1, EstMinutes: 1,
		Confidence: "high", Problem: "p", Fix: "f", Category: "cat",
	}
	late.StampID()

	cmd := newDebtCmd()
	var out bytes.Buffer
	sink := &writeOnceAppender{t: t, dir: dir, rec: late}
	cmd.SetOut(&out)
	cmd.SetErr(sink)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs([]string{"filter", "--dir", dir, "--max", "100"})
	require.NoError(t, cmd.Execute())
	require.True(t, sink.done, "the malformed line must trigger the mid-command write")

	var got debtFilterDoc
	require.NoError(t, json.Unmarshal(out.Bytes(), &got))
	assert.Equal(t, got.Summary.Matched, len(got.Items), "summary.matched and items come from one read")
	assert.Equal(t, []string{"e.go", "a.go"}, filesOf(got.Items), "the record written after the read is in neither")
}

// Row cd0713ba94d7d49b (epic 178): --confidence admits verified, the top tier
// reconcile writes for a skeptic-confirmed finding and `debt add` accepts, so a
// VERIFIED row can be selected. Any other word is still a usage error.
func TestDebtFilter_ConfidenceVerified(t *testing.T) {
	r := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
		Severity: "HIGH", File: "v.go", Line: 1, EstMinutes: 5,
		Confidence: reclib.ConfidenceVerified, Problem: "p", Fix: "f", Category: "cat",
	}
	r.StampID()
	h := r
	h.File, h.Confidence = "h.go", "high"
	h.StampID()
	dir := writeLocalDebt(t, r, h)

	for _, conf := range []string{"verified", "VERIFIED"} {
		out, err := runDebt(t, "filter", "--dir", dir, "--confidence", conf)
		require.NoError(t, err, conf)
		var got debtFilterDoc
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, []string{"v.go"}, filesOf(got.Items), conf)
		assert.Equal(t, 1, got.Summary.ExcludedByConfidence, conf)
	}

	_, err := runDebt(t, "filter", "--dir", dir, "--confidence", "bogus")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "low|medium|high|verified")
}

// Row 6909a6086a58ff6d (epic 178, the filter part): filter reads the store as
// debt list does, so a read that cannot finish a conversion says so once on
// stderr, and stdout is the same document the store gives without it.
func TestDebtFilter_SaysWhenAConversionIsUnfinished(t *testing.T) {
	const note = "could not be finished, so some items may be counted twice"
	unfinished := func(t *testing.T) string {
		dir := debtFilterStore(t)
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".convert"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".convert", "COMMIT"), []byte("{not json"), 0o600))
		return dir
	}

	for _, extra := range [][]string{nil, {"--axi"}} {
		t.Run("filter "+strings.Join(extra, " "), func(t *testing.T) {
			clean := append([]string{"debt", "filter", "--mode", "all", "--dir", debtFilterStore(t)}, extra...)
			code, want, wantErr := execCmdSplit(t, clean...)
			require.Equal(t, 0, code)
			require.NotContains(t, wantErr, note, "a store with no conversion has no note")

			broken := append([]string{"debt", "filter", "--mode", "all", "--dir", unfinished(t)}, extra...)
			code, stdout, stderr := execCmdSplit(t, broken...)
			require.Equal(t, 0, code)
			assert.Equal(t, want, stdout, "stdout is unchanged")
			assert.Equal(t, 1, strings.Count(stderr, note), "the note is printed once: %s", stderr)
			assert.Contains(t, stderr, "atcr debt convert")
		})
	}
}
