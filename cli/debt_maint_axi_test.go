package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
)

// Epic 165.2.1 T4: the debt maintenance commands on the agent path. import,
// sync-outcomes, compact, convert, backfill-justifications and recluster print
// their own result as one TOON document with help[]; debt report and debt
// dashboard keep their document byte-identical on stdout and print a TOON
// receipt only for --output (and --check). Each is tested for its result
// fields, its empty state and --human keeping today's output.

func init() {
	for key, path := range map[suggestionKey][]string{
		suggestDebtImport:             {"debt", "import"},
		suggestDebtImportDryRun:       {"debt", "import"},
		suggestDebtSyncOutcomes:       {"debt", "sync-outcomes"},
		suggestDebtSyncOutcomesReport: {"debt", "sync-outcomes"},
		suggestDebtCompact:            {"debt", "compact"},
		suggestDebtCompactDryRun:      {"debt", "compact"},
		suggestDebtConvert:            {"debt", "convert"},
		suggestDebtConvertDryRun:      {"debt", "convert"},
		suggestDebtBackfill:           {"debt", "backfill-justifications"},
		suggestDebtBackfillDryRun:     {"debt", "backfill-justifications"},
		suggestDebtRecluster:          {"debt", "recluster"},
		suggestDebtReport:             {"debt", "report"},
		suggestDebtReportCheck:        {"debt", "report"},
		suggestDebtDashboard:          {"debt", "dashboard"},
		suggestDebtDashboardCheck:     {"debt", "dashboard"},
	} {
		suggestionSources[key] = path
	}
}

// debtMaintAXI runs a debt maintenance command on a pipe (the agent path) and
// decodes stdout as the one TOON document it must be.
func debtMaintAXI(t *testing.T, args ...string) (doc map[string]any, stderr string) {
	t.Helper()
	code, stdout, stderr := mainPiped(t, append([]string{"debt"}, args...)...)
	require.Equal(t, 0, code, "stderr: %s\nstdout: %s", stderr, stdout)
	return decodeAXI(t, stdout), stderr
}

// debtMaintHuman runs the same command on a pipe with --human.
func debtMaintHuman(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := mainPiped(t, append(append([]string{"debt"}, args...), "--human")...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	return stdout
}

func TestDebtMaintAXI_ModeMatrix(t *testing.T) {
	for _, path := range []string{
		"debt import", "debt sync-outcomes", "debt compact", "debt convert",
		"debt backfill-justifications", "debt recluster", "debt report", "debt dashboard",
	} {
		t.Run(path, func(t *testing.T) {
			isolate(t)
			clearOutputModeEnv(t)
			got, code, stderr := probeAXI(t, path)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assert.True(t, got, "piped is AXI")
			got, code, _ = probeAXI(t, path, "--human")
			require.Equal(t, 0, code)
			assert.False(t, got, "--human is the human output")
		})
	}
}

// TestDebtMaintAXI_OffTheExceptions: debt report and debt dashboard left the
// written exceptions in T4.
func TestDebtMaintAXI_OffTheExceptions(t *testing.T) {
	assert.NotContains(t, axiExceptions, "atcr debt report")
	assert.NotContains(t, axiExceptions, "atcr debt dashboard")
}

// --- import ---

func TestDebtImportAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")

	m, _ := debtMaintAXI(t, "import", readme, "--store", dir)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 8, m["read"])
	assert.EqualValues(t, 5, m["imported"])
	assert.EqualValues(t, 1, m["merged"])
	assert.EqualValues(t, 2, m["rejected"])
	assert.EqualValues(t, 5, m["written"])
	assert.NotContains(t, m, "dry_run")
	// The rows the store did not take as written: one merged, two rejected.
	assert.EqualValues(t, 3, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 3)
	assert.Equal(t, []string{"detail", "line", "outcome"}, rowKeys(rows[0]))
	assert.Equal(t, "merged", rows[0]["outcome"])
	assert.Contains(t, rows[0]["detail"], "kept line")
	assert.Equal(t, "rejected", rows[1]["outcome"])
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))

	// A rerun writes nothing: the store already holds every record.
	m, _ = debtMaintAXI(t, "import", readme, "--store", dir)
	assert.EqualValues(t, 5, m["imported"])
	assert.EqualValues(t, 0, m["written"])
}

func TestDebtImportAXI_DryRun(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")

	m, _ := debtMaintAXI(t, "import", readme, "--store", dir, "--dry-run")
	assert.Equal(t, true, m["dry_run"])
	assert.EqualValues(t, 5, m["would_write"])
	assert.NotContains(t, m, "written", "a dry run writes nothing, so it reports what it would write")
	assert.Equal(t, []string{"atcr debt import <README>"}, helpLines(t, m))
	_, err := os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "a dry run must not create the store")
}

func TestDebtImportAXI_EmptyTable(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	readme := writeImportREADME(t, "# Technical Debt\n\nNothing here yet.\n")
	dir := filepath.Join(t.TempDir(), "debt")

	m, _ := debtMaintAXI(t, "import", readme, "--store", dir)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["read"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))
}

func TestDebtImportAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	readme := writeImportREADME(t, importREADME)
	dir := filepath.Join(t.TempDir(), "debt")
	want, err := runDebt(t, "import", readme, "--store", dir, "--dry-run")
	require.NoError(t, err)
	assert.Equal(t, want, debtMaintHuman(t, "import", readme, "--store", dir, "--dry-run"))
}

func TestDebtImportAXI_ErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, _ := mainPiped(t, "debt", "import", filepath.Join(t.TempDir(), "absent.md"))
	doc := errorDoc(t, stdout, 1)
	assert.Contains(t, doc["message"], "atcr debt import")
	assert.Equal(t, 1, code)
}

// --- sync-outcomes ---

func TestDebtSyncOutcomesAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fixed := openRec("2026-10-01T00:00:00Z", "LOW", "a.go", 1, "fixed one")
	done := openRec("2026-10-01T00:00:00Z", "LOW", "a.go", 2, "done before")
	dir := writeDebtStore(t, fixed, done)
	_, err := runDebt(t, "resolve", "--dir", dir, done.ID)
	require.NoError(t, err)
	td := writeTD(t, tdTable(
		[2]string{"[x]", "fixed it debt:" + fixed.ID},
		[2]string{"[x]", "already debt:" + done.ID},
		[2]string{"[x]", "closed with no token"},
		[2]string{"[x]", "unknown debt:ffffffffffffffff"},
	))

	m, _ := debtMaintAXI(t, "sync-outcomes", "--store", dir, "--td", td)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["appended"])
	assert.EqualValues(t, 1, m["already"])
	assert.EqualValues(t, 2, m["skipped"], "the unknown id and the untokened row")
	assert.EqualValues(t, 3, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 3)
	assert.Equal(t, []string{"detail", "result"}, rowKeys(rows[0]))
	assert.Equal(t, "recorded", rows[0]["result"])
	assert.Equal(t, "debt:"+fixed.ID+" resolved (line 13)", rows[0]["detail"])
	assert.Equal(t, "skipped", rows[1]["result"])
	assert.Contains(t, rows[1]["detail"], "is not in the store")
	assert.Equal(t, "1 row(s) carry no debt:<id> token", rows[2]["detail"])
	assert.Equal(t, []string{"atcr debt sync-outcomes --report"}, helpLines(t, m))
}

// TestDebtSyncOutcomesAXI_DetailIndependentOfHumanPrefix: the AXI detail is
// formatted from the recorded row's data, so rewording the human line's prefix
// leaves it unchanged.
func TestDebtSyncOutcomesAXI_DetailIndependentOfHumanPrefix(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	prev := syncRecordedHumanPrefix
	t.Cleanup(func() { syncRecordedHumanPrefix = prev })
	syncRecordedHumanPrefix = "  wrote "

	rec := openRec("2026-10-01T00:00:00Z", "LOW", "a.go", 1, "fixed one")
	td := writeTD(t, tdTable([2]string{"[x]", "fixed it debt:" + rec.ID}))
	human, err := runDebt(t, "sync-outcomes", "--store", writeDebtStore(t, rec), "--td", td)
	require.NoError(t, err)
	assert.Contains(t, human, "\n  wrote debt:"+rec.ID+" resolved (line 13)\n")

	m, _ := debtMaintAXI(t, "sync-outcomes", "--store", writeDebtStore(t, rec), "--td", td)
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "recorded", rows[0]["result"])
	assert.Equal(t, "debt:"+rec.ID+" resolved (line 13)", rows[0]["detail"])
}

func TestDebtSyncOutcomesAXI_EmptyTable(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeDebtStore(t, openRec("2026-10-01T00:00:00Z", "LOW", "a.go", 1, "x"))
	td := writeTD(t, tdTable())

	m, _ := debtMaintAXI(t, "sync-outcomes", "--store", dir, "--td", td)
	assert.EqualValues(t, 0, m["appended"])
	assert.EqualValues(t, 0, m["already"])
	assert.EqualValues(t, 0, m["skipped"])
	assert.EqualValues(t, 0, m["count"])
	assert.Equal(t, []string{"atcr debt sync-outcomes --report"}, helpLines(t, m))
}

func TestDebtSyncOutcomesAXI_Report(t *testing.T) {
	t.Run("gate met", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		dir := gateStore(t, 10, 20)
		m, _ := debtMaintAXI(t, "sync-outcomes", "--store", dir, "--report", "--fields", "all")
		assert.Equal(t, true, m["ok"])
		assert.Equal(t, true, m["gate_met"])
		assert.EqualValues(t, 10, m["personas_at_floor"])
		assert.EqualValues(t, 10, m["personas_needed"])
		assert.EqualValues(t, 20, m["min_outcomes"])
		assert.EqualValues(t, 11, m["count"], "ten personas at the floor and lowcount")
		rows := axiItems(t, m)
		assert.Equal(t, []string{"attempts_exhausted", "outcomes", "persona", "resolved", "unreproducible", "wontfix"}, rowKeys(rows[0]))
		assert.Equal(t, "p0", rows[0]["persona"], "p0's two models fold into one row")
		assert.EqualValues(t, 20, rows[0]["outcomes"])
		assert.Equal(t, "lowcount", rows[10]["persona"])
		assert.Equal(t, []string{"atcr debt sync-outcomes --td <README>"}, helpLines(t, m))
	})
	t.Run("gate not met is still ok", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		m, _ := debtMaintAXI(t, "sync-outcomes", "--store", gateStore(t, 9, 20), "--report")
		assert.Equal(t, true, m["ok"], "--report exits 0 either way")
		assert.Equal(t, false, m["gate_met"])
		assert.EqualValues(t, 9, m["personas_at_floor"])
	})
	t.Run("empty store", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		m, _ := debtMaintAXI(t, "sync-outcomes", "--store", t.TempDir(), "--report")
		assert.Equal(t, false, m["gate_met"])
		assert.EqualValues(t, 0, m["count"])
		assert.NotContains(t, m, "items")
		assert.Equal(t, []string{"atcr debt sync-outcomes --td <README>"}, helpLines(t, m))
	})
}

func TestDebtSyncOutcomesAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := gateStore(t, 10, 20)
	want, err := runDebt(t, "sync-outcomes", "--store", dir, "--report")
	require.NoError(t, err)
	assert.Equal(t, want, debtMaintHuman(t, "sync-outcomes", "--store", dir, "--report"))
}

// --- compact ---

// supersededStore holds one finding opened and then resolved: compaction drops
// the open record.
func supersededStore(t *testing.T) string {
	t.Helper()
	open := openRec("2026-06-01T00:00:00Z", "HIGH", "a.go", 1, "boom")
	closed := open
	closed.RunID, closed.Timestamp, closed.Status = "2026-06-02T00:00:00Z", "2026-06-02T00:00:00Z", localdebt.StatusResolved
	return writeDebtStore(t, open, closed)
}

func TestDebtCompactAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := supersededStore(t)

	m, _ := debtMaintAXI(t, "compact", "--store", dir, "--dry-run")
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, true, m["store_found"])
	assert.EqualValues(t, 2, m["records_before"])
	assert.EqualValues(t, 1, m["records_after"])
	assert.EqualValues(t, 1, m["dropped"])
	assert.EqualValues(t, 0, m["preserved"])
	assert.EqualValues(t, 0, m["event_records"])
	assert.EqualValues(t, 0, m["malformed"])
	assert.Equal(t, true, m["dry_run"])
	assert.Equal(t, []string{"atcr debt compact"}, helpLines(t, m))

	m, _ = debtMaintAXI(t, "compact", "--store", dir)
	assert.EqualValues(t, 1, m["dropped"])
	assert.NotContains(t, m, "dry_run")
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))
	assert.Len(t, readStoreRecords(t, dir), 1, "the real run dropped the superseded record")
}

func TestDebtCompactAXI_EmptyStore(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	m, _ := debtMaintAXI(t, "compact", "--store", filepath.Join(t.TempDir(), "absent"))
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, false, m["store_found"], "no store is store_found: false, not an error")
	assert.EqualValues(t, 0, m["records_before"])
	assert.EqualValues(t, 0, m["records_after"])
}

// The malformed-line warnings stay on stderr: stdout is one TOON document.
func TestDebtCompactAXI_MalformedWarningsOnStderr(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := supersededStore(t)
	shards, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	require.NotEmpty(t, shards)
	f, err := os.OpenFile(shards[0], os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString("{not json\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	m, stderr := debtMaintAXI(t, "compact", "--store", dir, "--dry-run")
	assert.EqualValues(t, 1, m["malformed"])
	assert.NotEmpty(t, stderr, "the unreadable line is warned about on stderr")
}

func TestDebtCompactAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := supersededStore(t)
	want, err := runDebt(t, "compact", "--store", dir, "--dry-run")
	require.NoError(t, err)
	got := debtMaintHuman(t, "compact", "--store", dir, "--dry-run")
	assert.Equal(t, want, got)
	assert.Contains(t, got, "Would compact 2 records into 1 (1 superseded dropped).")
}

// --- convert ---

func TestDebtConvertAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := convertFixture(t)

	m, _ := debtMaintAXI(t, "convert", "--store", dir, "--dry-run")
	assert.Equal(t, true, m["dry_run"])
	assert.Equal(t, []string{"atcr debt convert"}, helpLines(t, m))
	assert.False(t, localdebt.UsesEventLayout(dir))

	m, _ = debtMaintAXI(t, "convert", "--store", dir)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, true, m["store_found"])
	assert.EqualValues(t, 2, m["records"])
	assert.EqualValues(t, 2, m["shards"])
	assert.EqualValues(t, 0, m["kept"])
	assert.EqualValues(t, 2, m["folded_items"])
	assert.Equal(t, false, m["resumed"])
	assert.Equal(t, true, m["opted_in"])
	assert.EqualValues(t, 0, m["count"], "no file left in place")
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))
	assert.True(t, localdebt.UsesEventLayout(dir))
}

func TestDebtConvertAXI_KeptFiles(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := convertFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.jsonl"), []byte("{not json\n"), 0o600))

	m, _ := debtMaintAXI(t, "convert", "--store", dir)
	assert.EqualValues(t, 1, m["kept"])
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	assert.Equal(t, []string{"file", "reason"}, rowKeys(rows[0]))
	assert.Equal(t, "notes.jsonl", rows[0]["file"])
	assert.Contains(t, rows[0]["reason"], "not a month shard")
}

func TestDebtConvertAXI_EmptyStore(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	m, _ := debtMaintAXI(t, "convert", "--store", filepath.Join(t.TempDir(), "absent"))
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, false, m["store_found"])
	assert.EqualValues(t, 0, m["records"])
	assert.EqualValues(t, 0, m["count"])
}

func TestDebtConvertAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := convertFixture(t)
	want, err := runDebt(t, "convert", "--store", dir, "--dry-run")
	require.NoError(t, err)
	assert.Equal(t, want, debtMaintHuman(t, "convert", "--store", dir, "--dry-run"))
}

// --- backfill-justifications ---

func TestDebtBackfillAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	store, reviewRoot := backfillFixture(t)

	m, _ := debtMaintAXI(t, "backfill-justifications", "--store", store, "--review-root", reviewRoot, "--dry-run")
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, true, m["dry_run"])
	for _, k := range []string{
		"scanned", "rewritten", "rewritten_lines", "unchanged", "unresolved", "unresolved_pruned",
		"policy_unrepairable", "policy_unattributed", "ambiguous", "skipped_rationale",
		"skipped_event_files", "oversized_summaries",
	} {
		assert.Contains(t, m, k, "every counter is printed, zeros included")
	}
	assert.EqualValues(t, 1, m["scanned"])
	assert.EqualValues(t, 1, m["rewritten"])
	assert.EqualValues(t, 1, m["rewritten_lines"])
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	assert.Equal(t, []string{"after", "before", "id", "locator"}, rowKeys(rows[0]))
	assert.Equal(t, "2026-08.jsonl:1", rows[0]["locator"])
	assert.Equal(t, "aaaa1111", rows[0]["id"])
	assert.Contains(t, rows[0]["after"], "```", "the dry run shows the replayed excerpt")
	assert.Equal(t, []string{"atcr debt backfill-justifications"}, helpLines(t, m))

	// The real run names the lines it wrote, without the text.
	m, _ = debtMaintAXI(t, "backfill-justifications", "--store", store, "--review-root", reviewRoot)
	assert.NotContains(t, m, "dry_run")
	assert.EqualValues(t, 1, m["rewritten"])
	rows = axiItems(t, m)
	assert.Equal(t, []string{"id", "locator"}, rowKeys(rows[0]))
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))
}

func TestDebtBackfillAXI_EmptyStore(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	m, _ := debtMaintAXI(t, "backfill-justifications", "--store", t.TempDir(), "--review-root", t.TempDir())
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["scanned"])
	assert.EqualValues(t, 0, m["count"])
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))
}

func TestDebtBackfillAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	store, reviewRoot := backfillFixture(t)
	want, err := runDebt(t, "backfill-justifications", "--store", store, "--review-root", reviewRoot, "--dry-run")
	require.NoError(t, err)
	got := debtMaintHuman(t, "backfill-justifications", "--store", store, "--review-root", reviewRoot, "--dry-run")
	assert.Equal(t, want, got)
	assert.Contains(t, got, "dry run: 1 scanned, 1 rewritten")
}

// --- recluster ---

func TestDebtReclusterAXI_ResultFields(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	a := openRec("2026-07-01T10:00:00Z-a", "HIGH", "internal/x/a.go", 12, "two races")
	b := openRec("2026-07-01T10:00:00Z-b", "LOW", "internal/x/b.go", 3, "the same race")
	dir := writeDebtStore(t, a, b)

	m, _ := debtMaintAXI(t, "recluster", a.ID, "--store", dir, "--kind", "wrong-merge", "--reason", "two distinct races")
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "wrong-merge", m["kind"])
	assert.Equal(t, a.ID, m["id"])
	assert.NotContains(t, m, "with", "with appears only when supplied")
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))

	m, _ = debtMaintAXI(t, "recluster", a.ID, "--store", dir, "--kind", "wrong-split", "--with", b.ID, "--reason", "one race")
	assert.Equal(t, "wrong-split", m["kind"])
	assert.Equal(t, b.ID, m["with"])
}

// An empty store holds no finding to annotate: a structured usage error, not
// an empty result.
func TestDebtReclusterAXI_EmptyStoreIsStructuredError(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := mainPiped(t, "debt", "recluster", "aaaaaaaaaaaaaaaa",
		"--store", filepath.Join(t.TempDir(), "absent"), "--kind", "wrong-merge", "--reason", "x")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "no technical-debt item")
}

func TestDebtReclusterAXI_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	a := openRec("2026-07-01T10:00:00Z-a", "HIGH", "internal/x/a.go", 12, "two races")
	dir := writeDebtStore(t, a)
	got := debtMaintHuman(t, "recluster", a.ID, "--store", dir, "--kind", "wrong-category", "--reason", "misfiled")
	assert.Equal(t, "Recorded wrong-category feedback on "+a.ID+".\n", got)
}

// --- report and dashboard ---

func TestDebtReportAXI_DocumentByteIdenticalOnStdout(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeReportStore(t)
	want, err := runDebt(t, "report", "--store", dir)
	require.NoError(t, err)

	code, stdout, stderr := mainPiped(t, "debt", "report", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, stdout, "the agent path prints the same Markdown, byte for byte")
	assert.Equal(t, want, debtMaintHuman(t, "report", "--store", dir))
}

func TestDebtReportAXI_OutputPrintsAReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeReportStore(t)
	want, err := runDebt(t, "report", "--store", dir)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "docs", "README.md")

	m, _ := debtMaintAXI(t, "report", "--store", dir, "--output", out)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, out, m["output"])
	assert.EqualValues(t, len(want), m["bytes"])
	assert.EqualValues(t, len(foldOf(t, dir)), m["records"])
	assert.Equal(t, []string{"atcr debt report --check --output <file>"}, helpLines(t, m))
	b, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Equal(t, want, string(b), "the file holds the document the stdout run prints")

	m, _ = debtMaintAXI(t, "report", "--store", dir, "--output", out, "--check")
	assert.Equal(t, true, m["up_to_date"])
	assert.Equal(t, []string{"atcr debt list"}, helpLines(t, m))

	// Human --output keeps writing nothing on stdout.
	assert.Empty(t, debtMaintHuman(t, "report", "--store", dir, "--output", out))
}

func TestDebtReportAXI_CheckDriftIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeReportStore(t)
	out := filepath.Join(t.TempDir(), "README.md")
	code, stdout, _ := mainPiped(t, "debt", "report", "--store", dir, "--output", out, "--check")
	assert.Equal(t, 4, code)
	doc := errorDoc(t, stdout, 4)
	assert.Contains(t, doc["message"], "does not exist")
}

func TestDebtReportAXI_EmptyStore(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := filepath.Join(t.TempDir(), "absent")
	out := filepath.Join(t.TempDir(), "README.md")
	m, _ := debtMaintAXI(t, "report", "--store", dir, "--output", out)
	assert.EqualValues(t, 0, m["records"])
}

func TestDebtDashboardAXI_DocumentByteIdenticalOnStdout(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	for _, extra := range [][]string{nil, {"--json"}} {
		args := append([]string{"dashboard", "--store", dir}, extra...)
		want, err := runDebt(t, args...)
		require.NoError(t, err)
		code, stdout, stderr := mainPiped(t, append([]string{"debt"}, args...)...)
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Equal(t, want, stdout, "%v: the agent path prints the same document", extra)
	}
}

func TestDebtDashboardAXI_OutputPrintsAReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	want, err := runDebt(t, "dashboard", "--store", dir)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "docs", "debt.md")

	m, _ := debtMaintAXI(t, "dashboard", "--store", dir, "--output", out)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, out, m["output"])
	assert.EqualValues(t, len(want), m["bytes"])
	assert.NotContains(t, m, "up_to_date")
	assert.Equal(t, []string{"atcr debt dashboard --check --output <file>"}, helpLines(t, m))

	m, _ = debtMaintAXI(t, "dashboard", "--store", dir, "--output", out, "--check")
	assert.Equal(t, true, m["up_to_date"])

	assert.Empty(t, debtMaintHuman(t, "dashboard", "--store", dir, "--output", out))
	human := debtMaintHuman(t, "dashboard", "--store", dir, "--output", out, "--check")
	assert.True(t, strings.HasPrefix(human, "Dashboard "), "human --check keeps its line: %q", human)
}

func TestDebtDashboardAXI_EmptyStore(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := filepath.Join(t.TempDir(), "absent")
	want, err := runDebt(t, "dashboard", "--store", dir)
	require.NoError(t, err)
	code, stdout, _ := mainPiped(t, "debt", "dashboard", "--store", dir)
	require.Equal(t, 0, code)
	assert.Equal(t, want, stdout)
}
