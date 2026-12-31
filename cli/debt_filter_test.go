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

// debtAttemptsStore holds four open items at attempts 0, 2, 5 and 0 (z.go, LOW),
// plus one whose newest line is the status event `debt resolve` appends: it was
// filed open at 5 attempts and is attempts-exhausted now. The last item's older
// line says 1 and its newest 2, so only the effective record's count is right.
func debtAttemptsStore(t *testing.T) string {
	t.Helper()
	rec := func(file, sev, conf string, attempts int) localdebt.Record {
		r := localdebt.Record{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
			Severity: sev, File: file, Line: 1, EstMinutes: 5,
			Confidence: conf, Problem: "p", Fix: "f", Category: "cat", Attempts: attempts,
		}
		r.StampID()
		return r
	}
	exhausted := rec("x.go", "HIGH", "high", 5)
	older := rec("m.go", "MEDIUM", "high", 1)
	newer := older
	newer.RunID, newer.Timestamp, newer.Attempts = "2026-10-02T10:00:00Z-x", "2026-10-02T10:00:00Z", 2
	dir := writeLocalDebt(t, rec("a.go", "CRITICAL", "high", 0), older, newer,
		rec("c.go", "HIGH", "low", 5), rec("z.go", "LOW", "high", 0), exhausted)
	_, err := runDebt(t, "resolve", exhausted.ID, "--dir", dir, "--status", localdebt.StatusAttemptsExhausted, "--reason", "tried")
	require.NoError(t, err)
	return dir
}

// Epic 190 T1: --min-attempts and --max-attempts are inclusive, and 0 is a bound.
func TestDebtFilter_AttemptsBounds(t *testing.T) {
	dir := debtAttemptsStore(t)
	cases := []struct {
		name     string
		args     []string
		files    []string
		excluded int
	}{
		{"omitted", nil, []string{"a.go", "c.go", "m.go", "z.go"}, 0},
		{"max 0 is a bound", []string{"--max-attempts=0"}, []string{"a.go", "z.go"}, 2},
		{"max is inclusive", []string{"--max-attempts", "2"}, []string{"a.go", "m.go", "z.go"}, 1},
		{"min 0 keeps all", []string{"--min-attempts", "0"}, []string{"a.go", "c.go", "m.go", "z.go"}, 0},
		{"min is inclusive", []string{"--min-attempts", "2"}, []string{"c.go", "m.go"}, 2},
		{"min above 2", []string{"--min-attempts", "3"}, []string{"c.go"}, 3},
		{"both", []string{"--min-attempts", "1", "--max-attempts", "4"}, []string{"m.go"}, 3},
		{"both on one value", []string{"--min-attempts", "5", "--max-attempts", "5"}, []string{"c.go"}, 3},
		{"status event, min", []string{"--status", "attempts-exhausted", "--min-attempts", "5"}, []string{"x.go"}, 0},
		{"status event, max", []string{"--status", "attempts-exhausted", "--max-attempts", "4"}, []string{}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := runDebt(t, append([]string{"filter", "--dir", dir}, tc.args...)...)
			require.NoError(t, err)
			var got debtFilterDoc
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.Equal(t, tc.files, filesOf(got.Items))
			assert.Equal(t, len(tc.files), got.Summary.Matched)
			assert.Equal(t, tc.excluded, got.Summary.ExcludedByAttempts)
			assert.Zero(t, got.Summary.ExcludedBySeverity)
			assert.Zero(t, got.Summary.ExcludedByConfidence)
			assert.Equal(t, got.Summary.Total, got.Summary.Matched+got.Summary.ExcludedByAttempts)
		})
	}
}

// Epic 190 F1: a reconcile re-detection carries no attempts, so the item it wins
// the fold for still counts, and is still listed, as tried.
func TestDebtFilter_AttemptsSurviveARedetection(t *testing.T) {
	tried := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-10-01T10:00:00Z-x", Timestamp: "2026-10-01T10:00:00Z",
		Severity: "HIGH", File: "a.go", Line: 1, EstMinutes: 5, Problem: "p", Fix: "f", Category: "cat", Attempts: 5,
	}
	tried.StampID()
	again := tried
	again.RunID, again.Timestamp, again.Attempts = "2026-10-02T10:00:00Z-x", "2026-10-02T10:00:00Z", 0
	dir := writeLocalDebt(t, tried, again)

	for _, tc := range []struct {
		args  []string
		files []string
	}{
		{[]string{"--min-attempts", "3"}, []string{"a.go"}},
		{[]string{"--max-attempts", "0"}, []string{}},
	} {
		out, err := runDebt(t, append([]string{"filter", "--dir", dir}, tc.args...)...)
		require.NoError(t, err)
		var got debtFilterDoc
		require.NoError(t, json.Unmarshal([]byte(out), &got))
		assert.Equal(t, tc.files, filesOf(got.Items), "%v", tc.args)
		for _, it := range got.Items {
			assert.Equal(t, 5, it.Attempts, "the listed record shows the count it was selected by")
		}
	}
}

// A row is counted once, under the first filter that drops it: severity, then
// confidence, then attempts, the order td-filter counts in.
func TestDebtFilter_AttemptsCountedApart(t *testing.T) {
	dir := debtAttemptsStore(t)
	args := []string{"debt", "filter", "--dir", dir, "--severity", "critical,high,medium", "--confidence", "high", "--min-attempts", "2"}
	code, stdout, stderr := execCmdSplit(t, append(args, "--json")...)
	require.Equal(t, 0, code, stderr)
	var got debtFilterDoc
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	assert.Equal(t, []string{"m.go"}, filesOf(got.Items))
	assert.Equal(t, debtFilterSummary{
		Total: 4, Matched: 1, Max: 10, Mode: "quick-wins",
		ExcludedBySeverity: 1, ExcludedByConfidence: 1, ExcludedByAttempts: 1,
	}, got.Summary)

	code, stdout, stderr = execCmdSplit(t, append(args, "--axi")...)
	require.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, "excluded_by_confidence: 1\n")
	assert.Contains(t, stdout, "excluded_by_attempts: 1\n")
}

func TestDebtFilter_AttemptsUsageErrors(t *testing.T) {
	dir := debtAttemptsStore(t)
	for _, name := range []string{"--min-attempts", "--max-attempts"} {
		for _, v := range []string{"-1", "2.5", "abc", ""} {
			// Through the real root, whose flag-error hook makes a parse error exit 2.
			code, stdout, stderr := execCmdSplit(t, "debt", "filter", "--json", "--dir", dir, name+"="+v)
			assert.Equal(t, exitUsage, code, "%s=%q: %s", name, v, stderr)
			assert.Empty(t, stdout, "%s=%q", name, v)
		}
	}
	_, err := runDebt(t, "filter", "--dir", dir, "--min-attempts", "5", "--max-attempts", "2")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "--min-attempts 5 is greater than --max-attempts 2")
}
