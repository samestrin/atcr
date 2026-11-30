package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
	goaxi "github.com/samestrin/go-axi"
)

// Epic 165.2 T5: debt capture and locks print TOON on the agent path. Each
// command is tested populated, empty (where a list shape exists), error,
// --human unchanged, and an explicit --json still winning (debt list, debt
// resolve, debt locks). debt add piped without flags is a structured usage
// error, never a prompt — even with a terminal on stdin.

// The drift guard (TestSuggestions_RegistryMatchesCommandTree) reads
// suggestionSources, one map literal in cli/suggestions_test.go. This group
// adds its keys from its own file's init — the same own-file pattern
// registerSuggestions gives the registry — so parallel 165.2 tasks never edit
// one shared map. Package-level vars initialize before any init runs.
func init() {
	suggestionSources[suggestDebtList] = []string{"debt", "list"}
	suggestionSources[suggestDebtAdd] = []string{"debt", "add"}
	suggestionSources[suggestDebtResolve] = []string{"debt", "resolve"}
	suggestionSources[suggestDebtResolveList] = []string{"debt", "resolve"}
	suggestionSources[suggestDebtLock] = []string{"debt", "lock"}
	suggestionSources[suggestDebtUnlock] = []string{"debt", "unlock"}
	suggestionSources[suggestDebtLocks] = []string{"debt", "locks"}
	suggestionSources[suggestIgnore] = []string{"ignore"}
}

// forceDebtStdinTTY pins debt add's stdin-terminal seam for one test, so the
// wizard path can be exercised (or refused) without a real TTY.
func forceDebtStdinTTY(t *testing.T, is bool) {
	t.Helper()
	orig := debtStdinIsTTY
	debtStdinIsTTY = func(io.Reader) bool { return is }
	t.Cleanup(func() { debtStdinIsTTY = orig })
}

// execPipedWithStdin is execPiped with a stdin the command reads from, for the
// wizard path under --human on a pipe.
func execPipedWithStdin(t *testing.T, in io.Reader, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	var errBuf bytes.Buffer
	root := NewRootCmd()
	root.SetArgs(args)
	root.SetIn(in)
	root.SetOut(w)
	root.SetErr(&errBuf)
	execErr := root.ExecuteContext(context.Background())
	require.NoError(t, w.Close())
	out := <-done
	require.NoError(t, r.Close())
	return exitCode(execErr), string(out), errBuf.String()
}

// axiItems decodes the items[] rows of a list result.
func axiItems(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	raw, ok := m["items"].([]any)
	require.True(t, ok, "items[] present: %v", m)
	rows := make([]map[string]any, len(raw))
	for i, r := range raw {
		row, ok := r.(map[string]any)
		require.True(t, ok, "row %d decodes to an object: %v", i, r)
		rows[i] = row
	}
	return rows
}

// rowKeys returns a row's keys sorted, so a test can pin the minimal default
// field set exactly.
func rowKeys(row map[string]any) []string {
	out := make([]string, 0, len(row))
	for k := range row {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestDebtAXI_ListPopulated(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 4, m["count"])
	assert.Equal(t, dir, m["store"], "the store read is named, as the human empty message names it")
	rows := axiItems(t, m)
	require.Len(t, rows, 4)
	// The minimal default fields: id, severity, file, status — nothing else.
	assert.Equal(t, []string{"file", "id", "severity", "status"}, rowKeys(rows[0]))
	// Severity sort carries over: CRITICAL first.
	assert.Equal(t, "CRITICAL", rows[0]["severity"])
	assert.Equal(t, "cmd/atcr/autofix.go", rows[0]["file"])
	assert.Equal(t, "open", rows[0]["status"])
	assert.Equal(t, debtSampleRecords()[2].ID, rows[0]["id"])
	assert.Equal(t, "resolved", rows[3]["status"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr debt resolve")
	assert.Contains(t, help, "atcr debt resolve <id>")
}

func TestDebtAXI_ListEmptySaysSo(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := filepath.Join(t.TempDir(), "no-store")
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	assert.Equal(t, dir, m["store"])
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr review", help[0], "the empty state says how to get data")
}

// A store whose committed conversion cannot be finished keeps the note on
// stderr, as the --json branch does: stdout stays one TOON document, and the
// "some items may be counted twice" warning is not lost on the agent path
// (review of PR #1027: deleting the stderr branch left the suite green).
func TestDebtAXI_ListUnfinishedConversionNoteOnStderr(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := unfinishableConversion(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 4, m["count"], "the store is read as it stands")
	assert.Contains(t, stderr, "could not be finished, so some items may be counted twice")
	assert.Contains(t, stderr, "atcr debt convert")
	assert.NotContains(t, stdout, "could not be finished", "stdout stays one TOON document")
}

func TestDebtAXI_ListErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir, "--severity", "BOGUS")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "invalid --severity")
}

func TestDebtAXI_ListHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "ID\t") || strings.HasPrefix(stdout, "ID "), "the human table: %q", stdout)
	assert.Contains(t, stdout, "SEVERITY")
	assert.NotContains(t, stdout, "ok: true")

	// ATCR_FORMAT=text restores the same text on a pipe.
	t.Setenv("ATCR_FORMAT", "text")
	code, textOut, stderr := mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, stdout, textOut)
}

func TestDebtAXI_ListExplicitJSONWins(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir, "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var recs []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(stdout), &recs), "stdout is today's JSON array: %s", stdout)
	assert.Len(t, recs, 4)
}

func TestDebtAXI_ListTerminalKeepsHuman(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	fakeTTY(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "SEVERITY")
	assert.NotContains(t, stdout, "ok: true")

	// ATCR_FORMAT=axi flips it even on a terminal.
	t.Setenv("ATCR_FORMAT", "axi")
	code, stdout, stderr = mainPiped(t, "debt", "list", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 4, m["count"])
}

func TestDebtAXI_AddFlagDriven(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "add", "--store", dir,
		"--severity", "high", "--file", "x.go:12", "--problem", "p", "--fix", "f", "--category", "c")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "HIGH", m["severity"])
	assert.Equal(t, dir, m["store"])
	id, _ := m["id"].(string)
	assert.Regexp(t, regexp.MustCompile(`^[0-9a-f]{16}$`), id, "the new item id is echoed")
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr debt list")
	assert.Contains(t, help, "atcr debt resolve <id>")

	// The filed item is listable under the same id.
	code, stdout, stderr = mainPiped(t, "debt", "list", "--store", dir, "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var recs []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(stdout), &recs))
	var found bool
	for _, r := range recs {
		if r.ID == id {
			found = true
		}
	}
	assert.True(t, found, "the added id %s is in the store", id)
}

func TestDebtAXI_AddPipedWithoutFlagsIsUsageErrorNeverPrompt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "add", "--store", dir)
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "missing required flags")
	// The AXI hint names the mode, not a route this invocation does not have.
	assert.Contains(t, doc["message"], "the agent output mode never prompts")
	assert.NotContains(t, doc["message"], "interactive terminal")
	assert.NotContains(t, stdout, "Severity (", "no prompt ever reaches stdout")

	// Even with a terminal on stdin, the AXI surface does not prompt.
	forceDebtStdinTTY(t, true)
	code, stdout, stderr = mainPiped(t, "debt", "add", "--store", dir)
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc = errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "missing required flags")
	assert.Contains(t, doc["message"], "the agent output mode never prompts")
	assert.NotContains(t, doc["message"], "interactive terminal")
	assert.NotContains(t, stdout, "Severity (")

	// Partial flags on the AXI path name the missing ones; no wizard either.
	code, stdout, _ = mainPiped(t, "debt", "add", "--store", dir, "--severity", "HIGH")
	assert.Equal(t, 2, code)
	doc = errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "--file")
	assert.NotContains(t, stdout, "Severity (")
}

func TestDebtAXI_AddHumanWizardStillPromptsOnTTY(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	forceDebtStdinTTY(t, true)
	answers := strings.NewReader("HIGH\nx.go:1\np\nf\nc\n5\n\n")
	code, stdout, stderr := execPipedWithStdin(t, answers, "debt", "add", "--store", dir, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Severity (CRITICAL|HIGH|MEDIUM|LOW)", "the written exception: the TTY wizard keeps its prompts")
	assert.Contains(t, stdout, "Added HIGH item ")
	assert.NotContains(t, stdout, "ok: true")
}

func TestDebtAXI_AddHumanFlagDrivenUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "add", "--store", dir, "--human",
		"--severity", "LOW", "--file", "y.go:3", "--problem", "p", "--fix", "f", "--category", "c")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "Added LOW item "), "today's line: %q", stdout)
	assert.Contains(t, stdout, " to "+dir+".")
}

// A re-filed finding whose id already carries a terminal status is superseded
// by the fold: the receipt must say so on stdout, not only in the stderr
// warning a stdout-only agent never reads (warnDebtAddSuperseded's rationale).
func TestDebtAXI_AddSupersededIsOnTheReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	args := []string{"debt", "add", "--store", dir, "--severity", "LOW", "--file", "z.go:9", "--problem", "pp", "--fix", "ff", "--category", "cc"}
	code, stdout, stderr := mainPiped(t, args...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	id, _ := m["id"].(string)
	require.NotEmpty(t, id)
	assert.NotContains(t, m, "superseded", "a fresh filing is not superseded")

	code, _, stderr = mainPiped(t, "debt", "resolve", id, "--store", dir, "--status", "wontfix", "--reason", "accepted pattern")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	code, stdout, stderr = mainPiped(t, args...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "wontfix", m["superseded"], "the fold keeps the terminal record; the receipt names it")
	assert.Contains(t, stderr, "warning:", "the existing stderr warning still fires")
}

func TestDebtAXI_AddErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "add", "--store", dir,
		"--severity", "BOGUS", "--file", "x.go:1", "--problem", "p", "--fix", "f", "--category", "c")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "invalid severity")
}

func TestDebtAXI_ResolveListPopulated(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "resolve", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 2, m["count"], "only the open, located items are on the worklist")
	assert.Equal(t, dir, m["store"])
	rows := axiItems(t, m)
	require.Len(t, rows, 2)
	assert.Equal(t, []string{"file", "id", "line", "severity"}, rowKeys(rows[0]))
	assert.Equal(t, "CRITICAL", rows[0]["severity"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr debt resolve <id>")
}

func TestDebtAXI_ResolveListEmptySaysSo(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := filepath.Join(t.TempDir(), "no-store")
	code, stdout, stderr := mainPiped(t, "debt", "resolve", "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr review", help[0])
}

func TestDebtAXI_ResolveMarkAndNoOp(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	id := debtSampleRecords()[0].ID
	code, stdout, stderr := mainPiped(t, "debt", "resolve", id, "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "resolved", m["status"])
	assert.Equal(t, true, m["changed"])
	assert.Contains(t, helpLines(t, m), "atcr debt list")

	// A second resolve is a reported no-op, not a second write.
	code, stdout, stderr = mainPiped(t, "debt", "resolve", id, "--store", dir)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "resolved", m["status"])
	assert.Equal(t, false, m["changed"])
}

func TestDebtAXI_ResolveErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "resolve", "no-such-id", "--store", dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 1)
	assert.Contains(t, doc["message"], "no open technical-debt item")
}

func TestDebtAXI_ResolveHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "resolve", "--store", dir, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "PROBLEM")
	assert.NotContains(t, stdout, "ok: true")

	id := debtSampleRecords()[0].ID
	code, stdout, stderr = mainPiped(t, "debt", "resolve", id, "--store", dir, "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "Marked "+id+" resolved.\n", stdout)
}

func TestDebtAXI_ResolveExplicitJSONWins(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := writeLocalDebt(t)
	code, stdout, stderr := mainPiped(t, "debt", "resolve", "--store", dir, "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var recs []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(stdout), &recs), "stdout is today's JSON array: %s", stdout)
	assert.Len(t, recs, 2)
}

func TestDebtAXI_LockAndUnlock(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID

	code, stdout, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["count"])
	assert.Equal(t, "origin", m["remote"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, []string{"holder", "id"}, rowKeys(rows[0]))
	assert.Equal(t, id, rows[0]["id"])
	assert.Equal(t, "alice", rows[0]["holder"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr debt locks")

	code, stdout, stderr = mainPiped(t, "debt", "unlock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["count"])
	assert.NotContains(t, m, "remote", "an unlock receipt names no remote")
	rows = axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, id, rows[0]["id"])
	assert.Equal(t, "alice", rows[0]["holder"])
	assert.Contains(t, helpLines(t, m), "atcr debt locks")
}

func TestDebtAXI_LockErrorsAreStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID

	// An unknown id is a usage error and locks nothing.
	code, stdout, stderr := mainPiped(t, "debt", "lock", "no-such-id", "--store", store, "--holder", "alice")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "no-such-id")

	// A second holder loses the mutex: exit 1, structured.
	code, _, _ = mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code)
	code, stdout, stderr = mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "bob")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	errorDoc(t, stdout, 1)

	// Unlocking an unlocked item is an error, structured.
	code, _, _ = mainPiped(t, "debt", "unlock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code)
	code, stdout, stderr = mainPiped(t, "debt", "unlock", id, "--store", store, "--holder", "alice")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	errorDoc(t, stdout, 1)
}

func TestDebtAXI_LockHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID
	code, stdout, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "Locked "+id+" (holder alice, "), "today's line: %q", stdout)
	code, stdout, stderr = mainPiped(t, "debt", "unlock", id, "--store", store, "--holder", "alice", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "Unlocked "+id+" (holder alice, "), "today's line: %q", stdout)
}

// A holder name carrying TOON punctuation stays one quoted cell value; it
// cannot forge a key, a row or a help line. (Control characters and escapes
// are refused upstream by validateItemLockInput — asserted below.)
func TestDebtAXI_LockHolderInjectionStaysOneValue(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID
	holder := `evil, x: y "q" ok: false help[1]: rm -rf /`
	code, stdout, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", holder)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	requireNoEscapeSequence(t, stdout, "debt lock payload")
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"], "the holder cannot forge ok")
	rows := axiItems(t, m)
	require.Len(t, rows, 1, "the holder cannot forge a row")
	assert.Equal(t, goaxi.SanitizeString(holder), rows[0]["holder"])

	// A control-character holder never reaches a payload: structured usage error.
	code, stdout, stderr = mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "evil\n\x1b[31m")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "holder")
}

func TestDebtAXI_LocksPopulated(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID
	code, _, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", store)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["count"])
	assert.Equal(t, "12h0m0s", m["older_than"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, []string{"flags", "holder", "id", "locked_at", "status"}, rowKeys(rows[0]))
	assert.Equal(t, id, rows[0]["id"])
	assert.Equal(t, "alice", rows[0]["holder"])
	assert.Equal(t, "", rows[0]["flags"], "a fresh lock on an open item is not flagged")
	assert.Contains(t, helpLines(t, m), "atcr debt unlock --holder <holder> <id>")

	// A tiny --older-than flags the lock, in the flags cell.
	code, stdout, stderr = mainPiped(t, "debt", "locks", "--store", store, "--older-than", "1ns")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	rows = axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "older-than", rows[0]["flags"])
}

func TestDebtAXI_LocksEmptySaysSo(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", stores[0])
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr debt lock <id>", help[0])
}

func TestDebtAXI_LocksErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", stores[0], "--older-than", "0")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "--older-than must be positive")
}

func TestDebtAXI_LocksHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", stores[0], "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "No item locks.\n", stdout)
}

func TestDebtAXI_LocksExplicitJSONWins(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	_, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID
	code, _, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", store, "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var rep debtLocksReport
	require.NoError(t, json.Unmarshal([]byte(stdout), &rep), "stdout is today's JSON report: %s", stdout)
	require.Len(t, rep.Locks, 1)
	assert.Equal(t, id, rep.Locks[0].ID)
}

// A ref under the lock namespace that cannot be read as a lock is shown, never
// hidden, in the TOON document too.
func TestDebtAXI_LocksBadRefIsWarning(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	remote, stores := itemLockClones(t, 1)
	store := stores[0]
	id := debtSampleRecords()[0].ID
	code, _, stderr := mainPiped(t, "debt", "lock", id, "--store", store, "--holder", "alice")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	runFixtureGit(t, remote, "commit", "-q", "--allow-empty", "-m", "x")
	badRef := localdebt.ItemLockRefPrefix + "not-hex"
	runFixtureGit(t, remote, "update-ref", badRef, "HEAD")

	code, stdout, stderr := mainPiped(t, "debt", "locks", "--store", store)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 1, m["count"], "the valid lock is still listed")
	raw, ok := m["warnings"].([]any)
	require.True(t, ok, "warnings present: %v", m)
	require.Len(t, raw, 1)
	w := raw[0].(map[string]any)
	assert.Equal(t, badRef, w["ref"])
	assert.Equal(t, "origin", w["remote"])
	assert.Contains(t, w["reason"], "not an item lock ref")
}

func TestDebtAXI_IgnoreAddedAndAlreadyIgnored(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	root, err := os.Getwd()
	require.NoError(t, err)
	writeIgnoreFixtureReview(t, root, "r1", ignoreFixtureFinding())
	id := ignoreFixtureFinding().ID

	code, stdout, stderr := mainPiped(t, "ignore", id, "--reason", "false positive")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "added", m["action"])
	assert.Equal(t, filepath.Join(".atcr", "ignore.yaml"), m["rule_file"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr reconcile <id>")

	code, stdout, stderr = mainPiped(t, "ignore", id, "--reason", "false positive")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, id, m["id"])
	assert.Equal(t, "already-ignored", m["action"])
}

func TestDebtAXI_IgnoreErrorsAreStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	root, err := os.Getwd()
	require.NoError(t, err)
	writeIgnoreFixtureReview(t, root, "r1", ignoreFixtureFinding())
	id := ignoreFixtureFinding().ID

	code, stdout, stderr := mainPiped(t, "ignore", id)
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "--reason is required")

	code, stdout, stderr = mainPiped(t, "ignore", "no-such-id", "--reason", "why")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	doc = errorDoc(t, stdout, 1)
	assert.Contains(t, doc["message"], "no finding with id")
}

func TestDebtAXI_IgnoreHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	root, err := os.Getwd()
	require.NoError(t, err)
	writeIgnoreFixtureReview(t, root, "r1", ignoreFixtureFinding())
	id := ignoreFixtureFinding().ID
	code, stdout, stderr := mainPiped(t, "ignore", id, "--reason", "false positive", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(stdout, "ignored finding "+id+": added a rule for "), "today's line: %q", stdout)
	assert.NotContains(t, stdout, "ok: true")
}
