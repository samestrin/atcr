package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
)

func TestDebtDashboard_Wiring(t *testing.T) {
	cmd := newDebtCmd()
	var has bool
	for _, c := range cmd.Commands() {
		if c.Name() == "dashboard" {
			has = true
		}
	}
	assert.True(t, has, "debt has a dashboard subcommand")
}

// AC10 mechanism: --output defaults to empty (stdout), and the old private-tree
// DASHBOARD.md default is gone. --stdout is retired with it — stdout is no
// longer an opt-in mode, it is the default.
func TestDebtDashboard_OutputDefaultsToStdout(t *testing.T) {
	sub := debtSubcommand(t, newDebtCmd(), "dashboard")

	out := sub.Flags().Lookup("output")
	require.NotNil(t, out, "dashboard registers --output")
	assert.Equal(t, "", out.DefValue, "an empty --output means stdout")

	assert.Nil(t, sub.Flags().Lookup("out"), "--out is renamed to --output")
	assert.Nil(t, sub.Flags().Lookup("stdout"), "--stdout is retired; stdout is the default")
	assert.Nil(t, sub.Flags().Lookup("sync"), "--sync is retired with the README store")
	assert.Nil(t, sub.Flags().Lookup("readme"), "--readme is retired with the README store")
	assert.Nil(t, sub.Flags().Lookup("items"), "--items is retired with the shard store")
}

func TestDebtDashboard_StdoutIsTheDefault(t *testing.T) {
	dir := writeLocalDebt(t)
	unwritten := filepath.Join(t.TempDir(), "DASHBOARD.md")

	msg, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, msg, "# Technical Debt Dashboard")
	assert.Contains(t, msg, "cmd/atcr/autofix.go:248")
	assert.NoFileExists(t, unwritten, "the default path writes no file")
}

// AC10: the file path writes the file and says nothing on stdout — atcr report's
// contract, which has no "wrote it" line either. A status line on the write path
// is noise a redirecting caller never asked for.
func TestDebtDashboard_WritesFileAndIsSilentOnStdout(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	msg, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)
	assert.Empty(t, msg, "--output writes nothing to stdout")

	got, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(got), "# Technical Debt Dashboard")
	assert.Contains(t, string(got), "cmd/atcr/autofix.go:248")
}

// AC10: --output is validated the way atcr report validates it — resolved to an
// absolute, symlink-resolved path and rejected when it lands in a system
// directory, before anything is written.
func TestDebtDashboard_OutputUnderSystemDirIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", "/etc/atcr-dashboard.md")
	require.Error(t, err, "a system-directory target must be rejected")
	assert.Equal(t, exitUsage, exitCode(err))
}

// A symlinked PARENT pointing into a system directory must be caught too: the
// bypass resolveOutputPath exists to close is validating the link path while the
// write follows the link.
func TestDebtDashboard_OutputThroughSymlinkedParentIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink("/etc", link))

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", filepath.Join(link, "d.md"))
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
}

// The shortest form of the bypass: --output IS a symlink that already exists.
// A resolver that starts at the parent leaves the leaf unresolved, so validation
// sees the link path while the write follows it to its target.
// It must hold whether the link's target exists or not: a DANGLING link fails
// EvalSymlinks entirely, yet os.WriteFile still follows it and creates the
// target — the cheapest form of the escape to plant.
func TestDebtDashboard_OutputThroughLeafSymlinkIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	for _, tc := range []struct {
		name   string
		target string
	}{
		{"dangling target", "/etc/atcr-leak.md"},
		{"existing target", "/etc/hosts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(t.TempDir(), "dash.md")
			require.NoError(t, os.Symlink(tc.target, link))

			_, err := runDebt(t, "dashboard", "--dir", dir, "--output", link)
			require.Error(t, err, "a leaf symlink must be resolved before validation")
			assert.Equal(t, exitUsage, exitCode(err))
		})
	}
	assert.NoFileExists(t, "/etc/atcr-leak.md")
}

// A chain longer than the hop budget must fail closed rather than fall open to a
// still-dangling link the validator would then vet as safe.
func TestDebtDashboard_OverlongSymlinkChainIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	base := t.TempDir()
	last := "/etc/atcr-dash-chain.md"
	for i := 0; i <= maxOutputLinkHops; i++ {
		link := filepath.Join(base, "l"+strconv.Itoa(i))
		require.NoError(t, os.Symlink(last, link))
		last = link
	}

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", last)
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.NoFileExists(t, "/etc/atcr-dash-chain.md")
}

// A relative link target resolves against the LINK's directory, not the process
// working directory — getting that wrong would validate a path nothing writes to.
func TestDebtDashboard_OutputThroughRelativeLeafSymlinkIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	base := t.TempDir()
	// Enough hops to clamp at the filesystem root from any temp-dir depth.
	require.NoError(t, os.Symlink(strings.Repeat("../", 24)+"etc/atcr-rel.md", filepath.Join(base, "dash.md")))

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", filepath.Join(base, "dash.md"))
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
}

// The create-the-parent divergence must not become a hole in the symlink guard:
// a target BELOW a not-yet-created directory hides its symlinked ancestor from a
// resolver that only resolves existing components, and MkdirAll would then follow
// the link. The deeper path must be rejected exactly like the shallow one, and
// nothing may be created under the link's target.
func TestDebtDashboard_OutputUnderUncreatedDirBelowSymlinkIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink("/etc", link))
	target := filepath.Join(link, "atcr-created", "d.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", target)
	require.Error(t, err, "a symlinked ANCESTOR must be caught, not just a symlinked parent")
	assert.Equal(t, exitUsage, exitCode(err))
	assert.NoDirExists(t, filepath.Join(link, "atcr-created"), "nothing is created before validation")
}

// AC10: a write failure is a usage/infrastructure error (exit 2), the same
// classification cli/report.go applies to its own disk writes.
func TestDebtDashboard_WriteFailureIsExitTwo(t *testing.T) {
	dir := writeLocalDebt(t)
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o644))

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", filepath.Join(blocker, "d.md"))
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
}

// The dashboard is a generated artifact routinely written into a directory that
// does not exist yet, which is the one deliberate divergence from report's
// contract. Keep it pinned so a later "parity" cleanup does not remove it.
func TestDebtDashboard_CreatesMissingParentDirectory(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "new", "nested", "DASHBOARD.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)
	assert.FileExists(t, out)
}

// TD: os.WriteFile is O_TRUNC, so --output was an arbitrary-file-TRUNCATION
// primitive on a surface that agents and skills drive with model-supplied
// arguments: `--output ~/.ssh/id_rsa` destroyed the key and reported nothing. The
// dashboard now refuses to overwrite a file it did not generate — the marker it
// stamps into every render is the proof of authorship — so the only files it can
// destroy are its own.
func TestDebtDashboard_RefusesToOverwriteAFileItDidNotGenerate(t *testing.T) {
	dir := writeLocalDebt(t)
	victim := filepath.Join(t.TempDir(), "id_rsa")
	const secret = "-----BEGIN OPENSSH PRIVATE KEY-----\n"
	require.NoError(t, os.WriteFile(victim, []byte(secret), 0o600))

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", victim)

	require.Error(t, err, "a file the dashboard did not write must not be truncated")
	assert.Equal(t, exitUsage, exitCode(err))
	raw, readErr := os.ReadFile(victim)
	require.NoError(t, readErr)
	assert.Equal(t, secret, string(raw), "the target is left byte-identical")
}

// TD: resolveDashboardOutput's comment claimed "the check and the write agree on
// where the file lands", but the guarantee was only lexical — between the
// resolve/validate and the MkdirAll/WriteFile the destination could be replaced
// by a symlink, and neither call used O_NOFOLLOW. The write now goes through ONE
// handle opened with O_NOFOLLOW, so the file that is inspected is the file that
// is written and a link swapped in at the last moment is refused rather than
// followed.
func TestWriteDashboardFile_RefusesToFollowASymlinkAtTheTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW is a POSIX open flag; the guard degrades to the marker check on Windows")
	}
	base := t.TempDir()
	victim := filepath.Join(base, "victim")
	const secret = "do not truncate me\n"
	require.NoError(t, os.WriteFile(victim, []byte(secret), 0o600))
	link := filepath.Join(base, "swapped-in")
	require.NoError(t, os.Symlink(victim, link))

	err := writeDashboardFile(link, "# Technical Debt Dashboard\n")

	require.Error(t, err, "a symlink at the write target is not followed")
	raw, readErr := os.ReadFile(victim)
	require.NoError(t, readErr)
	assert.Equal(t, secret, string(raw), "the link's target is untouched")
}

// Regenerating over a previous dashboard is the normal path and stays silent —
// the guard must not make the command single-use.
func TestDebtDashboard_OverwritesItsOwnPreviousOutput(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")
	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)

	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out)

	require.NoError(t, err, "a dashboard regenerates over itself")
	raw, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "Technical Debt Dashboard")
}

// TD: every dashboard message interpolated the RESOLVED absolute path rather
// than what the user typed, so a `--output docs/debt.md` drift failure in CI
// printed `run atcr debt dashboard --output /Users/<username>/.../docs/debt.md` —
// leaking a username-bearing path into CI logs and handing back a command that is
// not the one that ran. Human-facing text uses the user's value; the resolved
// path is for I/O only.
func TestDebtDashboard_MessagesUseTheUserSuppliedPath(t *testing.T) {
	dir := writeLocalDebt(t)
	work := t.TempDir()
	t.Chdir(work)

	t.Run("check on a missing file", func(t *testing.T) {
		_, err := runDebt(t, "dashboard", "--dir", dir, "--output", "docs/debt.md", "--check")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "docs/debt.md", "the message echoes what the user typed")
		assert.NotContains(t, err.Error(), work, "and never the resolved absolute path")
	})

	t.Run("write failure", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(work, "blocker"), []byte("x"), 0o644))

		_, err := runDebt(t, "dashboard", "--dir", dir, "--output", "blocker/d.md")

		require.Error(t, err)
		assert.NotContains(t, err.Error(), work,
			"the wrapped *os.PathError is reduced to its base name, like localdebt's own writes")
	})
}

// TD item G: a negative --top used to slip past the topN >= 0 guard and mean a
// third, undocumented thing ("build the unbounded list, then suppress it").
// It is a usage error, phrased like debt add's invalid --est.
func TestDebtDashboard_NegativeTopIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	_, err := runDebt(t, "dashboard", "--dir", dir, "--top", "-1")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err), "a negative --top is a usage error, not a silent unbounded list")
	assert.Contains(t, err.Error(), "invalid --top -1")
}

// The zero semantics stay as shipped and are documented in the flag help:
// dashboard --top 0 suppresses the list (unlike resolve --max 0 = no cap).
func TestDebtDashboard_TopHelpDocumentsZeroSemantics(t *testing.T) {
	sub := debtSubcommand(t, newDebtCmd(), "dashboard")
	f := sub.Flags().Lookup("top")
	require.NotNil(t, f)
	assert.Contains(t, f.Usage, "0 suppresses the list")
}

// TD item H: --check is a CI gate, so its failure modes need distinct exit
// codes. Drift and a missing file are both "regenerate fixes it" → exitDrift
// (4); an unreadable target regeneration cannot fix stays a plain failure (1).
func TestDebtDashboard_CheckDriftExitsWithDriftCode(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, []byte("stale content\n"), 0o644))

	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.Error(t, err)
	assert.Equal(t, exitDrift, exitCode(err), "content drift gets its own exit code so a hook can regenerate")
	assert.Contains(t, err.Error(), "regenerate")
}

func TestDebtDashboard_CheckMissingFileExitsWithDriftCode(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.Error(t, err)
	assert.Equal(t, exitDrift, exitCode(err), "a missing dashboard is fixed by regenerating, like drift")
	assert.Contains(t, err.Error(), "does not exist")
}

// A directory at the --output path makes os.ReadFile fail with EISDIR: not
// drift, and regeneration will not fix it — a plain failure (exit 1), and the
// message must not prescribe regenerating.
func TestDebtDashboard_CheckUnreadableTargetIsExitOne(t *testing.T) {
	dir := writeLocalDebt(t)

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", t.TempDir(), "--check")
	require.Error(t, err)
	assert.Equal(t, exitFailure, exitCode(err))
	assert.NotContains(t, err.Error(), "regenerate")
}

func TestDebtDashboard_CheckMissingFileIsError(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.Error(t, err, "--check on a missing dashboard must fail")
}

func TestDebtDashboard_CheckWithoutOutputIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	_, err := runDebt(t, "dashboard", "--dir", dir, "--check")
	require.Error(t, err, "--check has no file to compare against without --output")
	assert.Equal(t, exitUsage, exitCode(err))
}

func TestDebtDashboard_CheckDetectsDriftThenClean(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	// Generate, then --check should pass (up to date).
	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)
	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.NoError(t, err, "freshly generated dashboard is up to date")

	// Mutate the on-disk file; --check should now detect drift.
	require.NoError(t, os.WriteFile(out, []byte("stale content\n"), 0o644))
	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.Error(t, err, "a stale dashboard must fail --check")
}

// --check is deterministic against store content, not the clock: mutating the
// store is what makes a previously-clean check fail.
func TestDebtDashboard_CheckFailsAfterStoreMutation(t *testing.T) {
	recs := debtSampleRecords()
	dir := writeLocalDebt(t, recs...)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")

	_, err := runDebt(t, "dashboard", "--dir", dir, "--output", out)
	require.NoError(t, err)
	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.NoError(t, err)

	_, err = runDebt(t, "add", "--dir", dir,
		"--severity", "CRITICAL", "--file", "new.go:1", "--problem", "fresh", "--fix", "f", "--category", "c")
	require.NoError(t, err)

	_, err = runDebt(t, "dashboard", "--dir", dir, "--output", out, "--check")
	require.Error(t, err, "a store mutation must be detected as drift")
}

// runDebtSplit runs `atcr debt <args>` with stdout and stderr kept apart: the
// --json contract is that stdout alone parses, so a test must not read the
// hydrate shortfall notes and warnings that go to stderr as part of it.
func runDebtSplit(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newDebtCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs(args)
	err = cmd.Execute()
	return out.String(), errBuf.String(), err
}

// markdownSectionRows counts the data rows of the table under a dashboard
// heading: every "| " line in the section minus the header (the separator row
// starts "|-", so it is never counted). A
// section with no table ("_No items._", the suppressed top list) counts 0.
func markdownSectionRows(t *testing.T, md, heading string) int {
	t.Helper()
	start := strings.Index(md, heading)
	require.GreaterOrEqual(t, start, 0, "the dashboard has a %q section", heading)
	section := md[start+len(heading):]
	if next := strings.Index(section, "\n## "); next >= 0 {
		section = section[:next]
	}
	rows := 0
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "| ") {
			rows++
		}
	}
	if rows == 0 {
		return 0
	}
	return rows - 1
}

// Epic 35.22 T3: `debt dashboard --json` is built from the same data as the
// Markdown render, so every table carries the same rows in both, at every --top
// shape: suppressed, shorter than the backlog, and longer than it.
func TestDebtDashboardJSON_GoldenParsesAndMatchesTheTableRowCounts(t *testing.T) {
	dir := writeLocalDebt(t, debtDashboardGoldenCorpus()...)
	for _, top := range []int{0, 3, 50} {
		t.Run(fmt.Sprintf("top=%d", top), func(t *testing.T) {
			got, _, err := runDebtSplit(t, "dashboard", "--dir", dir, "--top", fmt.Sprint(top), "--json")
			require.NoError(t, err)
			assertJSONGolden(t, fmt.Sprintf("debt_dashboard_top%d.golden.json", top), got)

			var doc struct {
				Totals struct {
					Total                 int `json:"total"`
					Open                  int `json:"open"`
					ReconcilerCorrections int `json:"reconciler_corrections"`
				} `json:"totals"`
				BySeverity []map[string]any `json:"by_severity"`
				Matrix     struct {
					Rows []map[string]any `json:"rows"`
				} `json:"open_by_severity_and_group"`
				ByComponent []map[string]any `json:"by_component"`
				ByMonth     []map[string]any `json:"by_month"`
				TopPriority []map[string]any `json:"top_priority"`
			}
			require.NoError(t, json.Unmarshal([]byte(got), &doc), "stdout is one JSON document")

			md, _, err := runDebtSplit(t, "dashboard", "--dir", dir, "--top", fmt.Sprint(top))
			require.NoError(t, err)
			assert.Equal(t, markdownSectionRows(t, md, "## By Severity"), len(doc.BySeverity), "by_severity rows")
			// The Markdown matrix ends with a Total row, which is totals in the JSON.
			assert.Equal(t, markdownSectionRows(t, md, "## Open Items by Severity and Group"), len(doc.Matrix.Rows)+1, "matrix rows")
			assert.Equal(t, markdownSectionRows(t, md, "## By Component"), len(doc.ByComponent), "by_component rows")
			assert.Equal(t, markdownSectionRows(t, md, "## By Age (unresolved, by month)"), len(doc.ByMonth), "by_month rows")
			assert.Equal(t, markdownSectionRows(t, md, "## Top Priority"), len(doc.TopPriority), "top_priority rows")
			assert.Equal(t, 17, doc.Totals.Total)
			assert.Equal(t, 10, doc.Totals.Open)
			assert.Equal(t, 1, doc.Totals.ReconcilerCorrections)

			// The help promise ("secret-shaped tokens in finding text are
			// scrubbed") holds on the JSON path too.
			assert.NotContains(t, got, "sk-live0000SECRET")
		})
	}
}

// An empty store yields empty arrays, never null: a consumer can range over
// every section without a nil check.
func TestDebtDashboardJSON_EmptyStoreHasEmptyArrays(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".atcr", "debt")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	got, _, err := runDebtSplit(t, "dashboard", "--dir", dir, "--json")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(got), &doc))
	for _, key := range []string{"by_component", "by_month", "top_priority"} {
		assert.Equal(t, []any{}, doc[key], "%s is [] on an empty store", key)
	}
}

// --output and --check are about the committed Markdown file (its authorship
// marker and its drift), so neither has a meaning for JSON on stdout. Refused
// as a usage error rather than one flag silently winning.
func TestDebtDashboardJSON_RefusesOutputAndCheck(t *testing.T) {
	dir := writeLocalDebt(t)
	out := filepath.Join(t.TempDir(), "DASHBOARD.md")
	for _, args := range [][]string{
		{"--output", out},
		{"--output", out, "--check"},
		{"--check"},
	} {
		_, _, err := runDebtSplit(t, append([]string{"dashboard", "--dir", dir, "--json"}, args...)...)
		require.Error(t, err, "%v", args)
		assert.Equal(t, exitUsage, exitCode(err), "%v", args)
		assert.ErrorContains(t, err, "--json")
		assert.NoFileExists(t, out)
	}
}

// Epic 79 T3: with --top > 0 the dashboard reads the store twice — summaries for
// every rollup, then full records for the Top Priority ids — and both passes
// warn about the same malformed line through the one ReadOpts.Writer. The user
// must see that warning once, while the pass-2 shortfall note (a different line)
// still reaches stderr.
func TestDebtDashboard_MalformedLineWarnsOnceAndShortfallNoteStillPrints(t *testing.T) {
	dir := writeLocalDebt(t)
	shards, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	require.NotEmpty(t, shards, "the sample store has a month shard")
	for _, s := range shards {
		f, err := os.OpenFile(s, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = f.WriteString("{not json\n")
		require.NoError(t, err)
		require.NoError(t, f.Close())
	}

	// Ask pass 2 for one id the store does not hold, so hydrateDebtIDs has a
	// shortfall to report through the same writer.
	orig := dashboardHydrateFn
	t.Cleanup(func() { dashboardHydrateFn = orig })
	dashboardHydrateFn = func(dir string, ids []string, opts localdebt.ReadOpts, keep func(localdebt.Record) bool) ([]localdebt.Record, error) {
		return orig(dir, append(ids, "ghost-id"), opts, keep)
	}

	stdout, stderr, err := runDebtSplit(t, "dashboard", "--dir", dir, "--top", "5")
	require.NoError(t, err)
	assert.Contains(t, stdout, "## Top Priority")
	assert.Equal(t, len(shards), strings.Count(stderr, localdebt.MsgMalformedSkip),
		"each malformed line warns once, not once per pass:\n%s", stderr)
	assert.Contains(t, stderr, "note: 1 selected item(s) were not found when re-reading the store",
		"the hydrate shortfall note still prints")
}

// The dedup writer judges whole lines, so a line split across two writes is
// still recognized as a repeat, and a fragment that never ends is not lost.
func TestLineDedupWriter_SplitWritesAndFlush(t *testing.T) {
	var buf bytes.Buffer
	d := newLineDedupWriter(&buf)
	for _, chunk := range []string{"warn: a\n", "warn:", " a\nwarn: b\n", "tail"} {
		n, err := d.Write([]byte(chunk))
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
	}
	assert.Equal(t, "warn: a\nwarn: b\n", buf.String(), "the split repeat is dropped; the fragment is held")
	d.Flush()
	assert.Equal(t, "warn: a\nwarn: b\ntail", buf.String(), "Flush writes the held fragment")
}

// flakyWriter fails its first Write and records every later one, so a test can
// see both the error and whatever the caller wrote after it.
type flakyWriter struct {
	failed bool
	buf    bytes.Buffer
}

func (f *flakyWriter) Write(p []byte) (int, error) {
	if !f.failed {
		f.failed = true
		return 0, errors.New("stderr broken")
	}
	return f.buf.Write(p)
}

// A failed write to the underlying sink is returned to the caller, and the
// dedup writer stops there rather than pushing the rest of the chunk after it.
func TestLineDedupWriter_WriteErrorIsReturned(t *testing.T) {
	fw := &flakyWriter{}
	d := newLineDedupWriter(fw)
	_, err := d.Write([]byte("warn: a\nwarn: b\n"))
	require.ErrorContains(t, err, "stderr broken")
	assert.Empty(t, fw.buf.String(), "no later line is written after the failed one")
}

// Row 6909a6086a58ff6d: `debt dashboard` says on stderr when its read could not
// finish a conversion, once even though it reads the store twice, and its
// Markdown or JSON on stdout is unchanged.
func TestDebtDashboard_SaysOnStderrWhenAConversionIsUnfinished(t *testing.T) {
	t.Run("markdown", func(t *testing.T) { assertConversionNoteOnStderrOnly(t, "dashboard") })
	t.Run("json", func(t *testing.T) { assertConversionNoteOnStderrOnly(t, "dashboard", "--json") })
}
