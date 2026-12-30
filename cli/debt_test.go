package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/reconcile"
)

// debtSampleRecords is a small, deterministic corpus spanning severities,
// statuses, components, and two dates so the filter/sort/aggregate tests share
// one fixture. It is the localdebt.Record retyping of the corpus the deleted
// internal/debt package's tests used, so the ported assertions stay comparable
// case-for-case.
//
// Open records carry the empty Status the reconcile hook writes — the canonical
// on-disk spelling of "open" — rather than a literal "open", so the filter's
// empty-is-open rule is exercised by the shared corpus rather than by a
// bespoke one.
func debtSampleRecords() []localdebt.Record {
	recs := []localdebt.Record{
		{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-run", Timestamp: "2026-06-13T09:00:00Z",
			Severity: "HIGH", File: "internal/autofix/apply.go", Line: 108,
			Problem: "clobber on create", Fix: "stat first", Category: "correctness", EstMinutes: 60,
		},
		{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-run", Timestamp: "2026-06-13T09:00:00Z",
			Severity: "LOW", File: "internal/autofix/revert.go", Line: 41,
			Problem: "perm loss", Fix: "assert mode", Category: "correctness", EstMinutes: 30,
			Status: "resolved",
		},
		{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-run", Timestamp: "2026-06-26T09:00:00Z",
			Severity: "CRITICAL", File: "cmd/atcr/autofix.go", Line: 248,
			Problem: "remote leftover", Fix: "message op", Category: "docs", EstMinutes: 15,
		},
		{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-run", Timestamp: "2026-06-26T09:00:00Z",
			Severity: "MEDIUM", File: "cmd/atcr/review.go",
			Problem: "exit gate surprise", Fix: "document it", Category: "docs",
			Status: "deferred",
		},
	}
	for i := range recs {
		recs[i].StampID()
	}
	return recs
}

// writeLocalDebt appends the shared corpus into an isolated .atcr/debt store and
// returns its directory, the --dir value every debt subcommand takes.
func writeLocalDebt(t *testing.T, recs ...localdebt.Record) string {
	t.Helper()
	if len(recs) == 0 {
		recs = debtSampleRecords()
	}
	dir := filepath.Join(t.TempDir(), ".atcr", "debt")
	for _, r := range recs {
		require.NoError(t, localdebt.Append(dir, r))
	}
	return dir
}

func runDebt(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newDebtCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	// Default to a non-TTY stdin so add's interactive path is not triggered by a
	// real terminal under the test runner; tests exercising the wizard set their
	// own reader and force debtStdinIsTTY.
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestDebt_CommandWiring(t *testing.T) {
	cmd := newDebtCmd()
	assert.Equal(t, "debt", cmd.Name())

	var hasList bool
	for _, c := range cmd.Commands() {
		if c.Name() == "list" {
			hasList = true
		}
	}
	assert.True(t, hasList, "debt has a list subcommand")

	root := NewRootCmd()
	var registered bool
	for _, c := range root.Commands() {
		if c.Name() == "debt" {
			registered = true
		}
	}
	assert.True(t, registered, "debt is registered on the root command")
}

// AC1: every subcommand resolves its store through --dir, defaulting to the same
// localdebt.DefaultDir(".") that resolve and compact already use. A default that
// diverges between subcommands is exactly the two-store split this plan removes.
// The displayed default (DefValue) is empty on all of them — the relative path is
// never the resolved store, so --help must not advertise it; the actual default
// VALUE still carries the shared store.
func TestDebt_AllSubcommandsShareTheSameStoreDefault(t *testing.T) {
	cmd := newDebtCmd()
	for _, name := range []string{"list", "add", "dashboard", "resolve", "compact", "sync-outcomes"} {
		sub := debtSubcommand(t, cmd, name)
		f := sub.Flags().Lookup("dir")
		require.NotNil(t, f, "%s registers --dir", name)
		assert.Equal(t, defaultDebtResolveDir, f.Value.String(),
			"%s --dir defaults to the shared .atcr/debt store", name)
		assert.Equal(t, "", f.DefValue,
			"%s --dir hides the relative default from --help", name)
	}
}

// TD: every store-reading command registers --dir through addDebtStoreFlag — the
// five debt subcommands AND quality-report — so the Usage text can never drift
// between hand-mirrored literals. The DISPLAYED default is cleared (DefValue "")
// so --help does not advertise a relative "(default .atcr/debt)" no command ever
// uses: an unset --dir resolves to <repo root>/.atcr/debt at RUN time via
// debtStoreDir. The flag's actual default value is untouched — debtStoreDir's
// Changed("dir") logic relies on it.
func TestDebtStoreFlag_SharedRegistrationAcrossStoreReaders(t *testing.T) {
	debt := newDebtCmd()
	readers := map[string]*cobra.Command{"quality-report": newQualityReportCmd()}
	for _, name := range []string{"list", "add", "dashboard", "resolve", "compact", "sync-outcomes"} {
		readers["debt "+name] = debtSubcommand(t, debt, name)
	}

	ref := readers["debt list"].Flags().Lookup("dir")
	require.NotNil(t, ref, "debt list registers --dir")
	for label, c := range readers {
		f := c.Flags().Lookup("dir")
		require.NotNil(t, f, "%s registers --dir", label)
		assert.Equal(t, "", f.DefValue,
			"%s --dir must not display a relative default in --help", label)
		assert.Equal(t, ref.Usage, f.Usage,
			"%s --dir usage text must match the shared helper's", label)
		assert.Equal(t, defaultDebtResolveDir, f.Value.String(),
			"%s --dir keeps the shared store as its actual default", label)
	}
}

// TD: an explicitly-set-but-empty --dir (the shape an unset shell variable
// produces, `--dir "$UNSET"`) is an invocation mistake, not a request to read a
// store: the shared registration point rejects it as a usage error (exit 2) on
// every consumer, so a mistyped invocation can no longer masquerade as an empty
// backlog or fail with a low-level mkdir error. The check lives in
// addDebtStoreFlag's chained PreRunE, so all six store readers share it with no
// per-command wiring and no change to debtStoreDir's signature.
func TestDebtStoreFlag_EmptyDirIsUsageError(t *testing.T) {
	for _, name := range []string{"list", "add", "dashboard", "resolve", "compact", "sync-outcomes"} {
		t.Run("debt "+name, func(t *testing.T) {
			_, err := runDebt(t, name, "--dir", "")
			require.Error(t, err, "debt %s --dir \"\" must be rejected", name)
			assert.Equal(t, exitUsage, exitCode(err),
				"debt %s: an empty --dir is a usage error (exit 2)", name)
			assert.Contains(t, err.Error(), "--dir")
		})
	}
	t.Run("debt list whitespace-only", func(t *testing.T) {
		_, err := runDebt(t, "list", "--dir", "   ")
		require.Error(t, err, "a whitespace-only --dir is still empty")
		assert.Equal(t, exitUsage, exitCode(err))
	})
	t.Run("quality-report", func(t *testing.T) {
		cmd := newQualityReportCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"--dir", ""})
		err := cmd.Execute()
		require.Error(t, err, "quality-report --dir \"\" must be rejected")
		assert.Equal(t, exitUsage, exitCode(err))
		assert.Contains(t, err.Error(), "--dir")
	})
}

// TD: --dir is a model- and script-supplied path that every debt subcommand
// hands to localdebt (which MkdirAlls it), so it gets the same validation the
// sibling --output on this command family already has. A system directory is
// rejected as a usage error (exit 2) at the shared registration point, before
// any store directory is created, however the path is spelled.
//
// Row e4df8eca24b13ec2 (epic 138, decided "abs"): only the ABSOLUTE form is
// validated, so a raw `..` segment alone no longer refuses the flag (see
// TestDebtStoreFlag_AcceptsAParentRelativeDir). The traversal cases therefore
// climb to a system directory: a `..` path that lands in /etc must still be
// refused.
func TestDebtStoreFlag_RejectsTraversalAndSystemDirs(t *testing.T) {
	climb := strings.Repeat("../", 64)
	cases := map[string]string{
		"traversal":        climb + "etc/atcr/debt",
		"home traversal":   "~/" + climb + "etc/atcr/debt",
		"embedded parent":  "store/" + climb + "etc/atcr/debt",
		"system directory": "/etc/atcr/debt",
	}
	for label, dir := range cases {
		for _, name := range []string{"list", "add", "dashboard", "resolve", "compact", "sync-outcomes"} {
			t.Run(label+"/debt "+name, func(t *testing.T) {
				_, err := runDebt(t, name, "--dir", dir)
				require.Error(t, err, "debt %s --dir %q must be rejected", name, dir)
				assert.Equal(t, exitUsage, exitCode(err),
					"debt %s: an unsafe --dir is a usage error (exit 2)", name)
				assert.Contains(t, err.Error(), "--dir")
			})
		}
	}
	t.Run("quality-report", func(t *testing.T) {
		cmd := newQualityReportCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"--dir", climb + "etc/atcr/debt"})
		err := cmd.Execute()
		require.Error(t, err, "quality-report rejects an unsafe --dir too")
		assert.Equal(t, exitUsage, exitCode(err))
		assert.Contains(t, err.Error(), "--dir")
	})
}

// A relative store path with no `..` segment stays legal: it is what the flag's
// own default (.atcr/debt) is, and rejecting it would break every caller that
// passes a repo-relative store.
func TestDebtStoreFlag_AcceptsAPlainRelativeDir(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	t.Chdir(root)

	_, err := runDebt(t, "list", "--dir", ".atcr/debt")
	require.NoError(t, err, "a plain relative --dir is accepted")
}

// Row e4df8eca24b13ec2 (epic 138, decided "abs"): `--store ../x` names an
// ordinary directory beside the working directory, so it is accepted; only the
// absolute form is validated, which still refuses a system directory.
func TestDebtStoreFlag_AcceptsAParentRelativeDir(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "work")
	require.NoError(t, os.MkdirAll(filepath.Join(work, ".git"), 0o755))
	t.Chdir(work)
	store := writeLocalDebt(t)
	sibling := filepath.Join(base, "x")
	require.NoError(t, os.Rename(store, sibling))

	for _, flag := range []string{"--store", "--dir"} {
		t.Run(flag+" ../x accepted", func(t *testing.T) {
			out, err := runDebt(t, "list", flag, "../x", "--json")
			require.NoError(t, err, "%s ../x is accepted", flag)
			var listed []localdebt.Record
			require.NoError(t, json.Unmarshal([]byte(out), &listed))
			assert.Len(t, listed, len(debtSampleRecords()), "and reads the store at ../x")
		})
		t.Run(flag+" /etc/x refused", func(t *testing.T) {
			_, err := runDebt(t, "list", flag, "/etc/x")
			require.Error(t, err, "%s /etc/x is still refused", flag)
			assert.Equal(t, exitUsage, exitCode(err))
			assert.Contains(t, err.Error(), "system directories")
		})
	}
}

// Row c27181552b65975d: a multi-level climb to an ordinary directory remains
// legal too; only the resolved absolute path's system-directory guard applies.
func TestDebtStoreFlag_AcceptsAMultiLevelParentRelativeDir(t *testing.T) {
	base := t.TempDir()
	work := filepath.Join(base, "one", "two", "work")
	require.NoError(t, os.MkdirAll(filepath.Join(work, ".git"), 0o755))
	t.Chdir(work)
	store := writeLocalDebt(t)
	target := filepath.Join(base, "x")
	require.NoError(t, os.Rename(store, target))

	for _, flag := range []string{"--store", "--dir"} {
		t.Run(flag, func(t *testing.T) {
			out, err := runDebt(t, "list", flag, "../../../x", "--json")
			require.NoError(t, err, "%s ../../../x is accepted", flag)
			var listed []localdebt.Record
			require.NoError(t, json.Unmarshal([]byte(out), &listed))
			assert.Len(t, listed, len(debtSampleRecords()), "and reads the store at ../../../x")
		})
	}
}

// TD: store content is model-generated by the reconcile fan-out, so a finding's
// free text can carry terminal control sequences. cell collapsed only CR, LF and
// TAB, letting ESC/C0/C1 bytes through verbatim into `debt list` and
// `debt resolve`, where they can erase or overwrite the row above. Every
// cell in both renderers is stripped of control characters, the same way
// sanitizeCell already protects the scorecard table.
func TestDebtRenderers_StripTerminalControlSequences(t *testing.T) {
	hostile := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "r", Timestamp: "2026-08-05T09:00:00Z",
		Severity: "HIGH", File: "internal/a\x1b[2Kb.go", Line: 7,
		Problem:  "erase\x1b[1Athis row\x9bK",
		Category: "correctness\x7f", EstMinutes: 15,
	}
	hostile.StampID()

	for label, render := range map[string]func(w *bytes.Buffer) error{
		"debt list":    func(w *bytes.Buffer) error { return renderDebtTable(w, []localdebt.Record{hostile}) },
		"resolve list": func(w *bytes.Buffer) error { return renderResolveList(w, "store", []localdebt.Record{hostile}) },
	} {
		t.Run(label, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, render(&out))
			got := out.String()
			for name, bad := range map[string]string{
				"ESC":                "\x1b",
				"DEL":                "\x7f",
				"C1 CSI":             "\u009b",
				"line separator":     " ",
				"paragraph sep":      " ",
				"raw carriage retn.": "\r",
			} {
				assert.NotContains(t, got, bad, "%s renders no %s byte", label, name)
			}
			assert.Contains(t, got, "erase", "the surrounding text still renders")
		})
	}
}

// TD-011 (breaking): a typo'd `debt list --severity BOGUS` matched nothing and
// exited 0, indistinguishable from a genuinely empty backlog, while
// `debt resolve --severity BOGUS` rejected the same value as a usage error. List
// now runs the same enum checks resolve and add already run.
func TestDebtList_UnrecognizedFilterValuesAreUsageErrors(t *testing.T) {
	dir := writeLocalDebt(t)
	for _, tc := range []struct{ flag, value string }{
		{"severity", "BOGUS"},
		{"severity", "hgih"},
		{"status", "opne"},
		{"status", "closed"},
		{"origin", "bogus"},
		{"origin", "mnual"},
	} {
		t.Run(tc.flag+"="+tc.value, func(t *testing.T) {
			_, err := runDebt(t, "list", "--dir", dir, "--"+tc.flag, tc.value)
			require.Error(t, err, "an unrecognized --%s must not read as an empty backlog", tc.flag)
			assert.Equal(t, exitUsage, exitCode(err))
			assert.Contains(t, err.Error(), "--"+tc.flag)
		})
	}
}

// The recognized values keep working, case-insensitively, and an unset filter
// stays a pass-through. `wontfix` is listable even though `debt add` refuses to
// FILE it — dismissing is resolve's job, but a dismissed item is still viewable.
func TestDebtList_RecognizedFilterValuesStillPass(t *testing.T) {
	dir := writeLocalDebt(t)
	for _, tc := range []struct{ flag, value string }{
		{"severity", "critical"},
		{"severity", "LOW"},
		{"status", "open"},
		{"status", "deferred"},
		{"status", "resolved"},
		{"status", "wontfix"},
		{"origin", "review"},
		{"origin", "MANUAL"},
	} {
		t.Run(tc.flag+"="+tc.value, func(t *testing.T) {
			_, err := runDebt(t, "list", "--dir", dir, "--"+tc.flag, tc.value)
			require.NoError(t, err)
		})
	}
	_, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err, "an unset filter matches everything")
}

// TD: `debt list` selects on SUMMARIES and hydrates only the survivors, the way
// `debt resolve` does — the filter runs before materialization, not after
// it. The observable contract is that the summary-stage filter/sort and the
// record-stage one agree exactly: they share debtView, so a record selected in
// pass 1 renders in pass 2, in pass 1's order.
func TestDebtList_SummarySelectionMatchesRecordSelection(t *testing.T) {
	recs := debtSampleRecords()
	recs[0].Attempts = 2
	one, zero := 1, 0
	dir := writeLocalDebt(t, recs...)

	for _, tc := range []struct {
		name   string
		filter debtFilter
		sort   string
	}{
		{"unfiltered by severity", debtFilter{}, sortKeySeverity},
		{"by severity value", debtFilter{Severity: "CRITICAL"}, sortKeySeverity},
		{"by status", debtFilter{Status: "deferred"}, sortKeyAge},
		{"by category", debtFilter{Category: "docs"}, sortKeyEst},
		{"by component", debtFilter{Component: "internal/autofix"}, sortKeyFile},
		{"by origin", debtFilter{Origin: "manual"}, sortKeySeverity},
		{"by effective origin", debtFilter{Origin: "review"}, sortKeyAge},
		{"by min attempts", debtFilter{MinAttempts: &one}, sortKeySeverity},
		{"by max attempts", debtFilter{MaxAttempts: &zero}, sortKeySeverity},
		{"sorted by est", debtFilter{}, sortKeyEst},
		{"sorted by file", debtFilter{}, sortKeyFile},
		{"sorted by age", debtFilter{}, sortKeyAge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The record-stage answer: the pre-two-pass implementation, computed here
			// over the same corpus.
			want := applyDebtFilter(localdebt.FoldRecords(readDebtStore(t, dir)), tc.filter)
			require.NoError(t, sortDebt(want, tc.sort))

			cmd := newDebtListCmd()
			require.NoError(t, cmd.Flags().Parse([]string{"--dir", dir}))
			got, err := selectDebtForList(cmd, tc.filter, tc.sort, 0)
			require.NoError(t, err)

			require.Len(t, got, len(want), "the two stages select the same rows")
			for i := range want {
				assert.Equal(t, want[i].ID, got[i].ID, "row %d matches, in the same order", i)
			}
		})
	}
}

// A bad --sort value must still be a usage error once the sort moved to the
// summary stage, not a silent unsorted table.
func TestDebtList_UnknownSortKeyIsStillAUsageError(t *testing.T) {
	dir := writeLocalDebt(t)

	_, err := runDebt(t, "list", "--dir", dir, "--sort", "bogus")

	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
}

// debtSubcommand looks up a named `atcr debt` subcommand, failing the test when
// it is absent.
func debtSubcommand(t *testing.T, cmd *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, c := range cmd.Commands() {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("debt has no %q subcommand", name)
	return nil
}

// AC11: the retired .planning/-scoped flags are gone from list. A script passing
// one now fails with cobra's unknown-flag error, which is the correct outcome —
// they pointed at a store the command no longer reads.
func TestDebtList_RetiredFlagsAreGone(t *testing.T) {
	sub := debtSubcommand(t, newDebtCmd(), "list")
	for _, name := range []string{"items", "readme", "sync", "group"} {
		assert.Nil(t, sub.Flags().Lookup(name), "--%s is retired", name)
	}
}

func TestDebtList_RendersTable(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)

	assert.Contains(t, out, "SEVERITY")
	assert.Contains(t, out, "CRITICAL")
	assert.Contains(t, out, "HIGH")
	assert.Contains(t, out, "cmd/atcr/autofix.go:248")
	// Default sort is severity: CRITICAL row appears before HIGH row.
	assert.Less(t, strings.Index(out, "CRITICAL"), strings.Index(out, "HIGH"))
}

// Cobra's UnquoteUsage treats the first backtick-quoted span in a usage string
// as the flag's VALUE PLACEHOLDER, so a backticked example command renders in
// --help as if the flag took that many arguments.
func TestDebt_FlagUsageStringsCarryNoBackticks(t *testing.T) {
	cmd := newDebtCmd()
	for _, name := range []string{"list", "add", "dashboard", "resolve", "compact", "sync-outcomes"} {
		sub := debtSubcommand(t, cmd, name)
		sub.Flags().VisitAll(func(f *pflag.Flag) {
			assert.NotContains(t, f.Usage, "`",
				"debt %s --%s: a backtick makes cobra render the span as the value placeholder", name, f.Name)
		})
	}
}

// AC1/AC9 overlap: the id is the leading column so a listed item is directly
// copy-pasteable into `atcr debt resolve <id>`. The GROUP column it replaces was
// cadence workflow vocabulary and does not survive the seam.
func TestDebtList_RendersIDColumnAndNoGroup(t *testing.T) {
	recs := debtSampleRecords()
	dir := writeLocalDebt(t, recs...)
	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.NotEmpty(t, lines)
	assert.True(t, strings.HasPrefix(lines[0], "ID"), "ID is the leading column; got header %q", lines[0])
	assert.NotContains(t, lines[0], "GROUP", "GROUP is retired with the cadence workflow fields")
	for _, r := range recs {
		assert.Contains(t, out, r.ID, "every rendered row carries its full, untruncated id")
	}
}

// The store's canonical open record carries an empty Status; the table must not
// render a blank cell for it.
func TestDebtList_EmptyStatusRendersAsOpen(t *testing.T) {
	dir := writeLocalDebt(t, debtSampleRecords()[0])
	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, out, "open")
}

func TestDebtList_SeverityFilter(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir, "--severity", "high")
	require.NoError(t, err)
	assert.Contains(t, out, "HIGH")
	assert.NotContains(t, out, "CRITICAL")
}

func TestDebtList_ComponentFilter(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir, "--component", "cmd/atcr")
	require.NoError(t, err)
	assert.Contains(t, out, "cmd/atcr")
	assert.NotContains(t, out, "internal/autofix")
}

func TestDebtList_EmptyResultMessage(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir, "--category", "no-such-category")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(out), "no matching")
}

// An absent store is the "no backlog yet" state, not an error (localdebt.ReadAll
// returns nil,nil for a missing directory).
func TestDebtList_AbsentStoreIsNotAnError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".atcr", "debt")
	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(out), "no matching")
}

// An empty result names the store it read: `debt add` already prints its
// resolved dir ("Added ... to <dir>."), and an empty line with no store hint is
// indistinguishable from reading the WRONG store — the silent failure
// debtStoreDir's doc block calls out. The --json branch is exempt by contract
// (a consumer must get [] with no human-readable line).
func TestDebtList_EmptyResultMessageNamesTheStore(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir, "--category", "no-such-category")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(out), "no matching")
	assert.Contains(t, out, dir, "the empty-result line names the store it read")
}

func TestDebtList_UnknownSortIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)
	_, err := runDebt(t, "list", "--dir", dir, "--sort", "bogus")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
}

// list renders the FOLDED effective record per id — the same precedence rule
// selectOpenDebt, Compact, and AggregateQualitySignal share — so a re-raised
// finding is one row, not one row per append.
func TestDebtList_FoldsToTheEffectiveRecordPerID(t *testing.T) {
	base := debtSampleRecords()[0]
	later := base
	later.Timestamp = "2026-07-01T09:00:00Z"
	later.Status = "resolved"
	later.ResolvedAt = later.Timestamp
	dir := writeLocalDebt(t, base, later)

	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 2, "one header + one folded row; got:\n%s", out)
	assert.Contains(t, lines[1], "resolved")
}

// Status visibility (decisive): list has no default open-only filter, so a
// resolved item still renders with STATUS = resolved. --status open is the
// filter that hides it, and it must also match the empty-status open records.
func TestDebtList_StatusFilterOpenMatchesEmptyStatus(t *testing.T) {
	dir := writeLocalDebt(t)

	all, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, all, "resolved", "a bare list shows terminal items with their status")

	open, err := runDebt(t, "list", "--dir", dir, "--status", "open")
	require.NoError(t, err)
	assert.NotContains(t, open, "resolved")
	assert.NotContains(t, open, "deferred")
	assert.Contains(t, open, "internal/autofix/apply.go:108", "empty-status records match --status open")
}

func TestDebtList_SanitizesCellWhitespace(t *testing.T) {
	rec := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-07-run", Timestamp: "2026-07-01T09:00:00Z",
		Severity: "HIGH", File: "pkg/x.go\npkg/y.go", Line: 1,
		Problem: "boom\tkaboom", Fix: "fix", Category: "cor\trectness", EstMinutes: 15,
	}
	rec.StampID()
	dir := writeLocalDebt(t, rec)

	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)

	// Header plus exactly one data row: a literal newline or tab in any cell
	// must not tear the row into extra lines or split its columns.
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.Len(t, lines, 2, "each record must render as a single table row; got:\n%s", out)
	assert.Contains(t, lines[1], "HIGH")
	assert.Contains(t, lines[1], "pkg/x.go pkg/y.go:1")
	assert.Contains(t, lines[1], "cor rectness")
	assert.Contains(t, lines[1], "boom kaboom")
}

// ---------------------------------------------------------------------------
// Filter / sort — ported case-for-case from the deleted internal/debt package's
// debt_test.go. The Group cases do not survive: group is cadence workflow
// vocabulary excluded from the schema by the atcr<->cadence seam (AC2).
// ---------------------------------------------------------------------------

func TestDebtFilter_Match(t *testing.T) {
	recs := debtSampleRecords()

	cases := []struct {
		name string
		f    debtFilter
		want int
	}{
		{"zero filter passes all", debtFilter{}, 4},
		{"severity case-insensitive", debtFilter{Severity: "high"}, 1},
		{"status open matches empty status", debtFilter{Status: "open"}, 2},
		{"status resolved", debtFilter{Status: "resolved"}, 1},
		{"status deferred", debtFilter{Status: "deferred"}, 1},
		{"category substring", debtFilter{Category: "doc"}, 2},
		{"component prefix", debtFilter{Component: "internal/autofix"}, 2},
		{"component prefix cmd", debtFilter{Component: "cmd/atcr"}, 2},
		{"combined severity+component", debtFilter{Severity: "CRITICAL", Component: "cmd/atcr"}, 1},
		{"no match", debtFilter{Severity: "HIGH", Component: "cmd/atcr"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := applyDebtFilter(recs, tc.f)
			assert.Len(t, got, tc.want)
		})
	}
}

// A record and a summary carry the same attempts bounds: nil is no bound, and a
// bound of 0 is one.
func TestDebtFilter_MatchAttempts(t *testing.T) {
	recs := debtSampleRecords()[:3]
	for i, n := range []int{0, 2, 5} {
		recs[i].Attempts = n
	}
	zero, two := 0, 2
	for _, tc := range []struct {
		name string
		f    debtFilter
		want []int
	}{
		{"no bound", debtFilter{}, []int{0, 2, 5}},
		{"max 0", debtFilter{MaxAttempts: &zero}, []int{0}},
		{"max 2", debtFilter{MaxAttempts: &two}, []int{0, 2}},
		{"min 2", debtFilter{MinAttempts: &two}, []int{2, 5}},
		{"both", debtFilter{MinAttempts: &two, MaxAttempts: &two}, []int{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := []int{}
			for _, r := range applyDebtFilter(recs, tc.f) {
				got = append(got, r.Attempts)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDebtFilter_ComponentBoundary(t *testing.T) {
	recs := []localdebt.Record{
		{Severity: "HIGH", File: "cmd/atcr/review.go", Line: 1, Problem: "p"},
		{Severity: "HIGH", File: "cmder/other.go", Line: 1, Problem: "p"},
	}
	// A bare "cmd" component must not also match the unrelated "cmder" prefix.
	got := applyDebtFilter(recs, debtFilter{Component: "cmd"})
	require.Len(t, got, 1)
	assert.Equal(t, "cmd/atcr/review.go", got[0].File)
}

// The component match is normalized on BOTH sides: a trailing slash (the shape
// shell tab-completion produces) or a leading ./ must match the plain spelling,
// and a record file carrying a leading ./ must match a plain filter. Without
// normalization "internal/" matches nothing with exit code 0 — indistinguishable
// from an empty backlog. The boundary semantics are preserved: normalization
// must not turn "cmd" into a match for "cmder/...".
func TestDebtFilter_ComponentNormalized(t *testing.T) {
	recs := []localdebt.Record{
		{Severity: "HIGH", File: "internal/foo.go", Line: 1, Problem: "p"},
		{Severity: "HIGH", File: "./internal/dot.go", Line: 2, Problem: "p"},
		{Severity: "HIGH", File: "cmder/other.go", Line: 3, Problem: "p"},
	}
	for _, tc := range []struct {
		name      string
		component string
		wantFiles []string
	}{
		{"plain", "internal", []string{"internal/foo.go", "./internal/dot.go"}},
		{"trailing slash from tab-completion", "internal/", []string{"internal/foo.go", "./internal/dot.go"}},
		{"leading dot slash", "./internal", []string{"internal/foo.go", "./internal/dot.go"}},
		{"boundary preserved", "cmd", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := applyDebtFilter(recs, debtFilter{Component: tc.component})
			var files []string
			for _, r := range got {
				files = append(files, r.File)
			}
			assert.Equal(t, tc.wantFiles, files)
		})
	}
}

// End-to-end: `debt list --component "internal/"` (the tab-completion shape)
// returns the internal/... rows rather than an empty table with exit code 0.
func TestDebtList_ComponentFilterNormalizesTrailingSlash(t *testing.T) {
	dir := writeLocalDebt(t)
	out, err := runDebt(t, "list", "--dir", dir, "--component", "internal/")
	require.NoError(t, err)
	assert.Contains(t, out, "internal/autofix/apply.go:108")
	assert.NotContains(t, out, "cmd/atcr")
}

func TestApplyDebtFilter_ReturnsNonNilEmpty(t *testing.T) {
	got := applyDebtFilter(nil, debtFilter{Severity: "HIGH"})
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestSortDebt_Severity(t *testing.T) {
	recs := debtSampleRecords()
	require.NoError(t, sortDebt(recs, sortKeySeverity))
	got := []string{recs[0].Severity, recs[1].Severity, recs[2].Severity, recs[3].Severity}
	assert.Equal(t, []string{"CRITICAL", "HIGH", "MEDIUM", "LOW"}, got)
}

func TestSortDebt_Age_OldestFirst(t *testing.T) {
	recs := debtSampleRecords()
	require.NoError(t, sortDebt(recs, sortKeyAge))
	assert.Equal(t, "2026-06-13", debtRecordDate(recs[0]))
	assert.Equal(t, "2026-06-26", debtRecordDate(recs[3]))
}

func TestSortDebt_Est_LargestFirst(t *testing.T) {
	recs := debtSampleRecords()
	require.NoError(t, sortDebt(recs, sortKeyEst))
	assert.Equal(t, 60, recs[0].EstMinutes)
	assert.Equal(t, 0, recs[3].EstMinutes)
}

func TestSortDebt_File_LexicographicWithLineTiebreak(t *testing.T) {
	recs := []localdebt.Record{
		{File: "b.go", Line: 1, Timestamp: "2026-06-01T00:00:00Z"},
		{File: "a.go", Line: 9, Timestamp: "2026-06-01T00:00:00Z"},
		{File: "a.go", Line: 2, Timestamp: "2026-06-01T00:00:00Z"},
	}
	require.NoError(t, sortDebt(recs, sortKeyFile))
	assert.Equal(t, []string{"a.go", "a.go", "b.go"}, []string{recs[0].File, recs[1].File, recs[2].File})
	assert.Equal(t, 2, recs[0].Line, "equal files break the tie on line, keeping the order total")
}

func TestSortDebt_UnknownKeyIsError(t *testing.T) {
	err := sortDebt(debtSampleRecords(), "bogus")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown sort key")
}

func TestTruncate_GuardNonPositiveN(t *testing.T) {
	assert.Equal(t, "", truncate("abc", 0), "n==0 must not panic")
	assert.Equal(t, "", truncate("abc", -1), "negative n must not panic")
}

// --- Plan 35.13 T7: --json, the id column, and the reader root --------------

// AC9 (json): list --json emits the record array a downstream consumer joins on,
// never the human-readable empty message.
func TestDebtList_JSONEmitsRecordArray(t *testing.T) {
	recs := debtSampleRecords()
	dir := writeLocalDebt(t, recs...)

	out, err := runDebt(t, "list", "--dir", dir, "--json")
	require.NoError(t, err)

	var got []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &got), "output is a JSON array: %s", out)
	require.Len(t, got, len(recs))
	for _, r := range got {
		assert.NotEmpty(t, r.ID, "every emitted record carries its join key")
	}
}

// An empty result is [] — not null, and not "No matching technical-debt items."
// A consumer parsing the stream must never have to special-case the empty store.
func TestDebtList_JSONEmptyStoreEmitsEmptyArray(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".atcr", "debt")

	out, err := runDebt(t, "list", "--dir", dir, "--json")
	require.NoError(t, err)
	assert.Equal(t, "[]", strings.TrimSpace(out))
	assert.NotContains(t, out, "No matching")
}

// --json honors the same filters and ordering the table renders, so a consumer
// diffing successive runs sees content changes rather than order churn.
func TestDebtList_JSONRespectsFiltersAndOrder(t *testing.T) {
	dir := writeLocalDebt(t)

	out, err := runDebt(t, "list", "--dir", dir, "--component", "cmd/atcr", "--json")
	require.NoError(t, err)

	var got []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got, 2)
	assert.Equal(t, "CRITICAL", got[0].Severity, "default severity sort survives the JSON path")
	assert.Equal(t, "MEDIUM", got[1].Severity)
}

// AC9 (json): one renderer, two callers. A second encoder is exactly how the
// list and resolve shapes would drift apart on indent or field ordering.
func TestRenderDebtJSON_NilAndEmptyEncodeAsArray(t *testing.T) {
	for _, tc := range []struct {
		name string
		recs []localdebt.Record
	}{{"nil", nil}, {"empty", []localdebt.Record{}}} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			require.NoError(t, renderDebtJSON(&b, tc.recs))
			assert.Equal(t, "[]", strings.TrimSpace(b.String()))
		})
	}
}

// The two-space indent is a wire-format detail a downstream parser may already
// depend on; pin it rather than letting an encoder tweak change it silently.
func TestRenderDebtJSON_TwoSpaceIndent(t *testing.T) {
	var b bytes.Buffer
	require.NoError(t, renderDebtJSON(&b, debtSampleRecords()[:1]))
	// Array elements indent by one level, their fields by two.
	assert.Contains(t, b.String(), "[\n  {\n    \"schema_version\":")
}

// list --json and resolve --json go through renderDebtJSON, so the same record
// serializes identically on both surfaces.
func TestDebtJSON_ListAndResolveShareOneShape(t *testing.T) {
	rec := debtSampleRecords()[0]
	dir := writeLocalDebt(t, rec)

	listOut, err := runDebt(t, "list", "--dir", dir, "--json")
	require.NoError(t, err)
	resolveOut, err := runDebt(t, "resolve", "--dir", dir, "--json")
	require.NoError(t, err)
	assert.Equal(t, listOut, resolveOut)
}

// AC9 (list): the id is fixed-width and load-bearing, so truncate never touches
// it even when the row's problem text is cut.
func TestRenderDebtTable_IDIsNeverTruncated(t *testing.T) {
	rec := debtSampleRecords()[0]
	rec.Problem = strings.Repeat("a very long problem statement ", 8)
	rec.StampID()

	var b bytes.Buffer
	require.NoError(t, renderDebtTable(&b, []localdebt.Record{rec}))
	assert.Contains(t, b.String(), rec.ID, "the id survives whole")
	assert.Contains(t, b.String(), "…", "the problem text is still truncated")
}

// A hand-edited store is the only way an empty id reaches a renderer. Render a
// literal "-" rather than a blank cell, and never a computed fallback id:
// markDebtResolved matches on the stored ID, so a synthesized display id would
// print a value `resolve` cannot match — a copy-pasteable lie.
func TestRenderDebtTable_EmptyIDRendersDash(t *testing.T) {
	rec := debtSampleRecords()[0]
	rec.ID = ""

	var b bytes.Buffer
	require.NoError(t, renderDebtTable(&b, []localdebt.Record{rec}))
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	assert.True(t, strings.HasPrefix(lines[1], "-"), "an empty id renders as -, got %q", lines[1])
}

// AC9 (round trip): the id a human reads out of the table is the id resolve
// matches. Parsing the RENDERED output rather than the record struct is the
// point — it is what proves the rendered id is the resolvable id.
func TestDebtList_RenderedIDClosesTheItem(t *testing.T) {
	dir := writeLocalDebt(t, debtSampleRecords()[0])

	listed, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	id := firstRenderedID(t, listed)

	_, err = runDebt(t, "resolve", "--dir", dir, id)
	require.NoError(t, err, "the id copied out of the table closes the item")

	open, err := runDebt(t, "list", "--dir", dir, "--status", "open")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(open), "no matching", "the item left the open backlog")

	all, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, all, id, "a bare list still shows the same id")
	assert.Contains(t, all, "resolved")
}

// AC9 (cross-view): list, dashboard, and --json show ONE id for one record.
// Three renderers that disagree would break the join contract the ownership
// model hands downstream.
func TestDebtViews_ShowTheSameIDForOneRecord(t *testing.T) {
	dir := writeLocalDebt(t, debtSampleRecords()[0])

	listed, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	id := firstRenderedID(t, listed)

	dash, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, dash, id, "the dashboard's Top Priority row carries the same id")

	jsonOut, err := runDebt(t, "list", "--dir", dir, "--json")
	require.NoError(t, err)
	var got []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &got))
	require.Len(t, got, 1)
	assert.Equal(t, id, got[0].ID)
}

// firstRenderedID copies the id out of the first data row of a rendered table,
// the way a human copies it off the terminal.
func firstRenderedID(t *testing.T, out string) string {
	t.Helper()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "expected a header and at least one row:\n%s", out)
	id := strings.Fields(lines[1])[0]
	require.NotEmpty(t, id)
	return id
}

// --- TD-020 (reader half): the store readers walk up to the repo root --------

// The writer moved to the manifest-recorded root in T6 while every reader stayed
// CWD-relative, so `atcr debt list` from a subdirectory silently read an empty
// store. The readers now share cli/root.go's existing .git/.atcr marker walk.
func TestDebtStoreDir_DefaultWalksUpToTheRepoRoot(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	sub := filepath.Join(root, "internal", "deep")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	t.Chdir(sub)

	cmd := newDebtListCmd()
	require.NoError(t, cmd.Flags().Parse(nil))
	got, err := debtStoreDir(cmd)
	require.NoError(t, err)
	assert.Equal(t, localdebt.DefaultDir(root), got,
		"an unset --dir resolves against the repo root, not the working directory")
}

// A linked worktree and a submodule record their root with a .git FILE, not a
// directory. The write side (localdebt.validateRepoRoot) accepts both; the reader
// must too, or the store split this fix closes survives in exactly the checkouts
// where a developer is most likely to be running from a non-root directory.
func TestDebtStoreDir_AcceptsAGitFileMarker(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: /elsewhere\n"), 0o644))
	sub := filepath.Join(root, "internal", "deep")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	t.Chdir(sub)

	cmd := newDebtListCmd()
	require.NoError(t, cmd.Flags().Parse(nil))
	got, err := debtStoreDir(cmd)
	require.NoError(t, err)
	assert.Equal(t, localdebt.DefaultDir(root), got)
}

// The broader marker rule is scoped to the debt readers on purpose: it must not
// leak into the shared repoRoot() that config, telemetry consent, history, and
// audit resolve their state through (see TestRepoRoot_GitFileIsNotAMarkerForTheSharedWalk).
// A .git SYMLINK is not a marker in either walk — a link to an arbitrary
// directory must not pass as a repository root.
func TestDebtRepoRoot_GitSymlinkIsNotAMarker(t *testing.T) {
	outer := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(outer, ".git"), 0o755))
	inner := filepath.Join(outer, "inner")
	require.NoError(t, os.MkdirAll(inner, 0o755))
	require.NoError(t, os.Symlink("..", filepath.Join(inner, ".git")))
	t.Chdir(inner)

	got, err := debtRepoRoot()
	require.NoError(t, err)
	// Compare symlink-resolved on both sides: t.TempDir and os.Getwd can disagree
	// on /var vs /private/var, which says nothing about which directory was picked.
	gotResolved, err := filepath.EvalSymlinks(got)
	require.NoError(t, err)
	expected, err := filepath.EvalSymlinks(outer)
	require.NoError(t, err)
	assert.Equal(t, expected, gotResolved, "the walk skips a .git symlink and continues up")
}

// An explicit --dir still wins: it is the escape hatch every test and script uses.
func TestDebtStoreDir_ExplicitFlagWins(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	t.Chdir(root)

	cmd := newDebtListCmd()
	require.NoError(t, cmd.Flags().Parse([]string{"--dir", "/tmp/elsewhere/debt"}))
	got, err := debtStoreDir(cmd)
	require.NoError(t, err)
	assert.Equal(t, "/tmp/elsewhere/debt", got)
}

// No marker anywhere up the tree is the pre-existing behavior repoRoot already
// defines: fall back to the working directory. That is what keeps the debt suite
// (which chdirs into a bare temp dir) reading the store it just wrote.
func TestDebtStoreDir_NoMarkerFallsBackToWorkingDir(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)

	cmd := newDebtListCmd()
	require.NoError(t, cmd.Flags().Parse(nil))
	got, err := debtStoreDir(cmd)
	require.NoError(t, err)
	// The fallback root is the working directory itself unless an ancestor of the
	// temp tree happens to carry a marker; either way the path must be absolute
	// and end at the store subdirectory, never a stale process-start directory.
	assert.True(t, filepath.IsAbs(got), "the resolved store path is absolute, got %q", got)
	assert.Equal(t, localdebt.DefaultDir(filepath.Dir(filepath.Dir(got))), got)
}

// When the working directory cannot be read, there is no root to walk from, so
// the store resolves against "." exactly as it did before the walk existed,
// rather than failing the command. The failure is injected: a removed cwd does
// not make os.Getwd fail on macOS, which answers from $PWD.
func TestDebtStoreDir_GetwdFailureFallsBackToRelativeDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	orig := debtGetwdFn
	debtGetwdFn = func() (string, error) { return "", errors.New("getwd: no such file or directory") }
	t.Cleanup(func() { debtGetwdFn = orig })
	_, err := debtRepoRoot()
	require.Error(t, err, "the precondition: Getwd fails")

	cmd := newDebtListCmd()
	require.NoError(t, cmd.Flags().Parse(nil))
	got, err := debtStoreDir(cmd)
	require.NoError(t, err)
	assert.Equal(t, localdebt.DefaultDir("."), got)
}

// An id filed by add from a SUBDIRECTORY is visible to list from that same
// subdirectory — AC1's headline claim, which was true only at the repo root
// before this fix.
func TestDebtAddThenList_FromASubdirectory(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git"), 0o755))
	sub := filepath.Join(root, "internal", "deep")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	t.Chdir(sub)

	_, err := runDebt(t, "add",
		"--severity", "HIGH", "--file", "internal/x/y.go:12",
		"--problem", "unbounded retry loop on 5xx", "--fix", "cap retries",
		"--category", "correctness", "--est", "30")
	require.NoError(t, err)

	out, err := runDebt(t, "list")
	require.NoError(t, err)
	assert.Contains(t, out, "unbounded retry loop on 5xx",
		"list reads the store add just wrote, from the same subdirectory")
}

// --- Plan 35.13 T3 ripple: list and dashboard share the fold ----------------

// list and dashboard are the third consumer of FoldRecords, so the resolution
// lifetimes reach them too: a regressed id renders as open, not resolved, and the
// dashboard counts it in the live backlog.
func TestDebtList_RegressedIDRendersAsOpenNotResolved(t *testing.T) {
	base := debtSampleRecords()[0]
	resolved := base
	resolved.Timestamp = "2026-07-02T09:00:00Z"
	resolved.Status = "resolved"
	resolved.ResolvedAt = resolved.Timestamp
	regressed := base
	regressed.Timestamp = "2026-07-03T09:00:00Z"
	dir := writeLocalDebt(t, base, resolved, regressed)

	open, err := runDebt(t, "list", "--dir", dir, "--status", "open")
	require.NoError(t, err)
	assert.Contains(t, open, base.ID, "the regressed id is open again")

	closed, err := runDebt(t, "list", "--dir", dir, "--status", "resolved")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(closed), "no matching",
		"the superseded resolution is no longer the effective record")

	dash, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, dash, "**Total:** 1")
	assert.Contains(t, dash, "**Open:** 1")
	assert.Contains(t, dash, "**Resolved:** 0")
}

// A wontfix id is the exception at every consumer: it stays dismissed in the
// table and in the dashboard's counts no matter how often it is re-detected.
func TestDebtList_WontfixIDStaysDismissedAfterRedetection(t *testing.T) {
	base := debtSampleRecords()[0]
	dismissed := base
	dismissed.Timestamp = "2026-07-02T09:00:00Z"
	dismissed.Status = "wontfix"
	dismissed.Justification = "accepted pattern"
	regressed := base
	regressed.Timestamp = "2026-07-03T09:00:00Z"
	dir := writeLocalDebt(t, base, dismissed, regressed)

	open, err := runDebt(t, "list", "--dir", dir, "--status", "open")
	require.NoError(t, err)
	assert.Contains(t, strings.ToLower(open), "no matching")

	dash, err := runDebt(t, "dashboard", "--dir", dir)
	require.NoError(t, err)
	assert.Contains(t, dash, "**Wontfix:** 1")
	assert.Contains(t, dash, "**Open:** 0")
}

// manualSampleRecord is a distinct hand-filed item (OriginManual), so origin
// tests don't collide on an id with the review-sourced samples.
func manualSampleRecord() localdebt.Record {
	r := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-14T10:00:00Z-manual",
		Timestamp: "2026-06-14T10:00:00Z",
		Severity:  "MEDIUM", File: "cmd/atcr/manual.go", Line: 7,
		Problem: "hand-filed item", Fix: "n/a", Category: "hygiene",
		Origin: localdebt.OriginManual,
	}
	r.StampID()
	return r
}

// TestDebtList_OriginFilter pins the --origin filter (TD internal/localdebt/
// record.go:194): a hand-filed item is distinguishable from review findings on
// the EFFECTIVE origin — an origin-less (v1/v2) record matches --origin review.
func TestDebtList_OriginFilter(t *testing.T) {
	manual := manualSampleRecord()
	dir := writeLocalDebt(t, append(debtSampleRecords(), manual)...)

	out, err := runDebt(t, "list", "--dir", dir, "--origin", "manual")
	require.NoError(t, err)
	assert.Contains(t, out, manual.ID, "the manual record matches --origin manual")
	assert.NotContains(t, out, "cmd/atcr/autofix.go:248", "review findings are excluded from --origin manual")

	out, err = runDebt(t, "list", "--dir", dir, "--origin", "review")
	require.NoError(t, err)
	assert.NotContains(t, out, manual.ID, "the manual record is excluded from --origin review")
	assert.Contains(t, out, "cmd/atcr/autofix.go:248", "origin-less records match --origin review via the effective default")
}

// TestDebtList_RendersOriginColumn exposes provenance in the table (TD
// internal/localdebt/record.go:194): until now Origin was write-only — a user
// could not tell a hand-filed item from a review finding.
func TestDebtList_RendersOriginColumn(t *testing.T) {
	manual := manualSampleRecord()
	dir := writeLocalDebt(t, append(debtSampleRecords(), manual)...)
	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)

	header, _, _ := strings.Cut(out, "\n")
	assert.Contains(t, header, "ORIGIN", "the header carries an ORIGIN column")
	assert.Contains(t, out, "manual", "a hand-filed item renders its manual origin")
	assert.Contains(t, out, "review", "origin-less records render their effective review origin")
}

// --- Epic 35.21 T3: debt list --max (AC9, AC10) ------------------------------

// debtListGolden is `atcr debt list` over debtSampleRecords, captured on main
// before --max existed. An unflagged list must keep rendering exactly this: a
// default cap would silently truncate every scripted call.
const debtListGolden = "" +
	"ID                SEVERITY  STATUS    ORIGIN  EST  FILE                           CATEGORY     PROBLEM\n" +
	"2d4f569f7330b0c4  CRITICAL  open      review  15   cmd/atcr/autofix.go:248        docs         remote leftover\n" +
	"717007b4c94d8aae  HIGH      open      review  60   internal/autofix/apply.go:108  correctness  clobber on create\n" +
	"af0a76e18d72409d  MEDIUM    deferred  review  0    cmd/atcr/review.go             docs         exit gate surprise\n" +
	"d4a3549fc2abbb6b  LOW       resolved  review  30   internal/autofix/revert.go:41  correctness  perm loss\n"

// AC9: the default is 0 (no cap), so an unflagged list and an explicit
// --max 0 are both byte-identical to the pre-flag output.
func TestDebtList_UnflaggedOutputIsByteIdentical(t *testing.T) {
	dir := writeLocalDebt(t)

	sub := debtSubcommand(t, newDebtCmd(), "list")
	require.NotNil(t, sub.Flags().Lookup("max"), "--max is registered")
	assert.Equal(t, "0", sub.Flags().Lookup("max").DefValue, "--max defaults to 0, not resolve's 10")

	out, err := runDebt(t, "list", "--dir", dir)
	require.NoError(t, err)
	assert.Equal(t, debtListGolden, out)

	out, err = runDebt(t, "list", "--dir", dir, "--max", "0")
	require.NoError(t, err)
	assert.Equal(t, debtListGolden, out, "--max 0 is no cap")
}

// AC9: a negative --max is a usage error (exit 2), the way resolve --max and
// dashboard --top reject one, rather than falling through as a silent no-cap.
func TestDebtList_NegativeMaxIsUsageError(t *testing.T) {
	dir := writeLocalDebt(t)

	_, err := runDebt(t, "list", "--dir", dir, "--max", "-1")

	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "--max")
}

// AC9: --max N caps the rendered rows to the first N of the sorted selection,
// in the table and in --json alike.
func TestDebtList_MaxCapsRenderedRows(t *testing.T) {
	dir := writeLocalDebt(t)

	// Column widths are computed over the rendered block, so compare row ids
	// rather than bytes: a capped table is narrower than the full one.
	out, err := runDebt(t, "list", "--dir", dir, "--max", "2")
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	require.Len(t, lines, 3, "header plus two rows")
	assert.True(t, strings.HasPrefix(lines[1], "2d4f569f7330b0c4  CRITICAL"), lines[1])
	assert.True(t, strings.HasPrefix(lines[2], "717007b4c94d8aae  HIGH"), lines[2])

	out, err = runDebt(t, "list", "--dir", dir, "--max", "1", "--severity", "LOW", "--json")
	require.NoError(t, err)
	var items []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &items))
	require.Len(t, items, 1)
	assert.Equal(t, "LOW", items[0]["severity"])

	out, err = runDebt(t, "list", "--dir", dir, "--max", "99")
	require.NoError(t, err)
	assert.Equal(t, debtListGolden, out, "a cap above the selection size truncates nothing")
}

// AC10: the cap is applied at the SUMMARY stage, so at most N records are
// hydrated — counted at the hydration seam, not inferred from rendered rows.
// An unfiltered list with a cap must take the two-pass path too: the direct
// read would materialize the whole store to render N rows.
func TestDebtList_MaxCapsHydrationAtSummaryStage(t *testing.T) {
	sev := []string{"CRITICAL", "HIGH", "MEDIUM", "LOW"}
	var recs []localdebt.Record
	for i := 0; i < 60; i++ {
		r := localdebt.Record{
			SchemaVersion: localdebt.SchemaVersion, RunID: "2026-06-run", Timestamp: "2026-06-13T09:00:00Z",
			Severity: sev[i%len(sev)], File: "internal/pkg/f.go", Line: i + 1,
			Problem: "p", Fix: "f", Category: "correctness", EstMinutes: i,
		}
		r.StampID()
		recs = append(recs, r)
	}
	dir := writeLocalDebt(t, recs...)

	var calls, requested, hydrated int
	orig := hydrateDebtListIDs
	t.Cleanup(func() { hydrateDebtListIDs = orig })
	hydrateDebtListIDs = func(d string, ids []string, opts localdebt.ReadOpts, keep func(localdebt.Record) bool) ([]localdebt.Record, error) {
		calls++
		requested += len(ids)
		got, err := orig(d, ids, opts, keep)
		hydrated += len(got)
		return got, err
	}

	for _, tc := range []struct {
		name string
		args []string
		max  int
	}{
		{"unfiltered", nil, 5},
		{"filtered", []string{"--severity", "HIGH"}, 3},
		{"sorted by est", []string{"--sort", "est"}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, requested, hydrated = 0, 0, 0
			args := append([]string{"list", "--dir", dir, "--json", "--max", strconv.Itoa(tc.max)}, tc.args...)
			out, err := runDebt(t, args...)
			require.NoError(t, err)

			assert.Equal(t, 1, calls, "a capped list takes the two-pass path")
			assert.Equal(t, tc.max, requested, "only the capped ids are sent to hydration")
			assert.Equal(t, tc.max, hydrated, "at most N records are hydrated")

			var items []localdebt.Record
			require.NoError(t, json.Unmarshal([]byte(out), &items))
			require.Len(t, items, tc.max)

			// The capped rows are the head of the uncapped selection, in order.
			full, err := runDebt(t, append([]string{"list", "--dir", dir, "--json"}, tc.args...)...)
			require.NoError(t, err)
			var all []localdebt.Record
			require.NoError(t, json.Unmarshal([]byte(full), &all))
			require.Greater(t, len(all), tc.max)
			for i := range items {
				assert.Equal(t, all[i].ID, items[i].ID, "row %d", i)
			}
		})
	}
}

// Epic 76 (debt.go:685): the listing cuts Problem to 60 runes, so a discount
// reason appended after Problem would be the tail truncation drops. A discounted
// record with a long Problem must still say so in its listed cell.
func TestRenderDebtTable_TruncatedProblemKeepsDiscountMarker(t *testing.T) {
	rec := debtSampleRecords()[0]
	rec.Problem = strings.Repeat("a very long problem statement ", 8)
	rec.ConfidenceDiscount = reconcile.PanelWideReason
	rec.StampID()

	var b bytes.Buffer
	require.NoError(t, renderDebtTable(&b, []localdebt.Record{rec}))
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	require.Len(t, lines, 2)
	// The exact cell: Problem cut to 60 runes, then the whole marker with the
	// 76-rune PanelWideReason uncut. The two leading spaces are the tabwriter
	// padding, so the suffix pins the cell boundary too.
	want := truncate(rec.Problem, 60) + localdebt.DiscountMarker(reconcile.PanelWideReason)
	assert.True(t, strings.HasSuffix(lines[1], "  "+want),
		"the discount marker survives Problem truncation, got %q", lines[1])
}

// An undiscounted row renders exactly as before the marker existed: Problem
// truncated to 60 runes and nothing appended.
func TestRenderDebtTable_UndiscountedProblemUnchanged(t *testing.T) {
	short := debtSampleRecords()[0]
	short.Problem = "short problem"
	long := debtSampleRecords()[0]
	long.Problem = strings.Repeat("a very long problem statement ", 8)

	for _, rec := range []localdebt.Record{short, long} {
		var b bytes.Buffer
		require.NoError(t, renderDebtTable(&b, []localdebt.Record{rec}))
		lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
		require.Len(t, lines, 2)
		assert.True(t, strings.HasSuffix(lines[1], truncate(rec.Problem, 60)),
			"the row ends with the truncated Problem alone, got %q", lines[1])
		assert.NotContains(t, lines[1], "confidence discounted")
	}
}

// ---------------------------------------------------------------------------
// Epic 131 T1: `atcr debt` help text and the list/filter severity boundary.
// ---------------------------------------------------------------------------

// debtHelpMissingSubcommands reports the registered subcommands the Long help
// never names, matched on word boundaries so "lock" is not satisfied by
// "unlock" or "locks". Derived from cmd.Commands(), so a subcommand added
// without a help mention is caught here rather than by a reader of --help.
func debtHelpMissingSubcommands(cmd *cobra.Command) []string {
	var missing []string
	for _, sub := range cmd.Commands() {
		name := regexp.MustCompile(`\b` + regexp.QuoteMeta(sub.Name()) + `\b`)
		if !name.MatchString(cmd.Long) {
			missing = append(missing, sub.Name())
		}
	}
	return missing
}

// Row e3f1824380968609: the Long text once named only the original
// subcommands and went stale as filter, clean, group and sync-outcomes
// arrived. On current main every subcommand is named; this pins that, and the
// second half proves the check catches the historical bad output.
func TestDebt_HelpNamesEverySubcommand(t *testing.T) {
	cmd := newDebtCmd()
	assert.Empty(t, debtHelpMissingSubcommands(cmd),
		"every registered debt subcommand must be named in the Long help")

	stale := newDebtCmd()
	stale.Long = strings.Replace(stale.Long, "filter, ", "", 1)
	assert.Equal(t, []string{"filter"}, debtHelpMissingSubcommands(stale),
		"the check must catch a Long text that drops a subcommand")
}

// Row 717b75e48ff0e897: the canonical store selector is --store; --dir is a
// hidden deprecated alias, so the Long help must not advertise it.
func TestDebt_HelpPointsAtTheCanonicalStoreFlag(t *testing.T) {
	cmd := newDebtCmd()
	assert.Contains(t, cmd.Long, "Use --store",
		"the Long help must name the canonical store flag")
	assert.NotContains(t, cmd.Long, "--dir",
		"--dir is a hidden deprecated alias; the help must not point at it")
}

// Row e9996081c3584b5e (board answer filter-only, EST-8439): `debt list`'s
// severity is ONE exact, case-insensitive value. The comma-list form belongs
// to `debt filter` alone, so the shared matcher must not read a list-shaped
// Severity as a list.
func TestDebtList_SeverityMatchesExactlyNotAsCommaList(t *testing.T) {
	recs := debtSampleRecords()

	assert.Empty(t, applyDebtFilter(recs, debtFilter{Severity: "HIGH,LOW"}),
		"a comma list is not a severity value; list's exact match must reject it")

	// Known-good single values keep matching, case-insensitively and trimmed.
	assert.Len(t, applyDebtFilter(recs, debtFilter{Severity: "high"}), 1)
	assert.Len(t, applyDebtFilter(recs, debtFilter{Severity: " LOW "}), 1)
}

// The filter-only comma-list form keeps its list semantics: case-insensitive,
// element-trimmed, and a single-element list is just the one severity.
func TestDebtFilter_SeverityListMatchesCommaForm(t *testing.T) {
	recs := debtSampleRecords()

	for _, tc := range []struct {
		name string
		f    debtFilter
		want int
	}{
		{"comma list keeps both", debtFilter{SeverityList: "HIGH,LOW"}, 2},
		{"case-insensitive and trimmed", debtFilter{SeverityList: "high , low"}, 2},
		{"single element", debtFilter{SeverityList: "LOW"}, 1},
		{"combined with component", debtFilter{SeverityList: "MEDIUM,LOW", Component: "internal/autofix"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Len(t, applyDebtFilter(recs, tc.f), tc.want)
		})
	}
}

// The CLI boundary the board answer pins: `debt list --severity HIGH,LOW`
// matches nothing (validateDebtListFilters rejects the unrecognized value as a
// usage error, the TD-011 behavior — no rows either way), while
// `debt filter --severity HIGH,LOW` keeps both severities.
func TestDebtSeverity_ListAndFilterBoundary(t *testing.T) {
	high := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-11-sev", Timestamp: "2026-11-01T09:00:00Z",
		Severity: "HIGH", File: "pkg/a.go", Line: 1,
		Problem: "p", Fix: "f", Category: "correctness", EstMinutes: 10,
	}
	low := high
	low.Severity, low.File, low.EstMinutes = "LOW", "pkg/b.go", 20
	high.StampID()
	low.StampID()
	dir := writeLocalDebt(t, high, low)

	out, err := runDebt(t, "list", "--dir", dir, "--severity", "HIGH,LOW", "--json")
	require.Error(t, err, "list must not accept a comma list as a severity")
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "--severity")
	assert.NotContains(t, out, high.ID, "no row may match")
	assert.NotContains(t, out, low.ID, "no row may match")

	out, err = runDebt(t, "list", "--dir", dir, "--severity", "high", "--json")
	require.NoError(t, err)
	var listed []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed, 1, "exact, case-insensitive: only the HIGH item")
	assert.Equal(t, high.ID, listed[0].ID)

	out, err = runDebt(t, "filter", "--dir", dir, "--severity", "HIGH,LOW", "--mode", "all", "--max", "0", "--json")
	require.NoError(t, err)
	var doc debtFilterDoc
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.Equal(t, 2, doc.Summary.Matched)
	require.Len(t, doc.Items, 2, "filter keeps the comma-list form")
	assert.ElementsMatch(t, []string{doc.Items[0].ID, doc.Items[1].ID}, []string{high.ID, low.ID})
}

// Row f97107c387a0d9b5 (epic 138): a stored record's severity with surrounding
// space (a hand-edited or foreign-written store; localdebt.Append stores it
// verbatim) is trimmed before it is matched, so `debt list --severity HIGH`
// finds it on both the summary and the record stage, and it sorts as HIGH.
func TestDebtList_StoredSeverityIsTrimmedBeforeMatching(t *testing.T) {
	padded := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-11-sev", Timestamp: "2026-11-01T09:00:00Z",
		Severity: " HIGH ", File: "pkg/a.go", Line: 1,
		Problem: "p", Fix: "f", Category: "correctness", EstMinutes: 10,
	}
	low := padded
	low.Severity, low.File = "LOW", "pkg/b.go"
	padded.StampID()
	low.StampID()

	assert.Len(t, applyDebtFilter([]localdebt.Record{padded, low}, debtFilter{Severity: "HIGH"}), 1,
		"the record stage matches the trimmed severity")
	assert.Len(t, applyDebtFilter([]localdebt.Record{padded, low}, debtFilter{SeverityList: "HIGH,CRITICAL"}), 1,
		"and so does debt filter's comma-list form")

	dir := writeLocalDebt(t, low, padded)
	out, err := runDebt(t, "list", "--store", dir, "--severity", "HIGH", "--json")
	require.NoError(t, err)
	var listed []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed, 1, "the summary stage matches the trimmed severity")
	assert.Equal(t, padded.ID, listed[0].ID)

	out, err = runDebt(t, "list", "--store", dir, "--json")
	require.NoError(t, err)
	listed = nil
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed, 2)
	assert.Equal(t, padded.ID, listed[0].ID, "the padded HIGH sorts above LOW")
}

// Row d5409f6b8460cad2 (epic 178): a stored severity with surrounding space is
// trimmed once, where localdebt decodes a record or a summary, so every reader
// sees HIGH: ReadAll and ReadSummaries return it, and debt list (table and
// --json), report, dashboard and resolve print it.
func TestDebtReaders_StoredSeverityIsTrimmedAtDecode(t *testing.T) {
	padded := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-11-sev", Timestamp: "2026-11-01T09:00:00Z",
		Severity: " HIGH ", File: "pkg/a.go", Line: 1,
		Problem: "p", Fix: "f", Category: "correctness", EstMinutes: 10,
	}
	padded.StampID()
	dir := writeLocalDebt(t, padded)

	recs, err := localdebt.ReadAll(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, "HIGH", recs[0].Severity, "ReadAll")
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{})
	require.NoError(t, err)
	require.Len(t, sums, 1)
	assert.Equal(t, "HIGH", sums[0].Severity, "ReadSummaries")

	// columnAt returns the text of out's first data row from the header
	// column's start, so a padded value shows as leading space.
	columnAt := func(out, header string) string {
		lines := strings.Split(out, "\n")
		require.GreaterOrEqual(t, len(lines), 2, out)
		col := strings.Index(lines[0], header)
		require.GreaterOrEqual(t, col, 0, out)
		require.Greater(t, len(lines[1]), col, out)
		return lines[1][col:]
	}

	out, err := runDebt(t, "list", "--store", dir)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(columnAt(out, "SEVERITY"), "HIGH "), "debt list table:\n%s", out)

	out, err = runDebt(t, "list", "--store", dir, "--json")
	require.NoError(t, err)
	var listed []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed, 1)
	assert.Equal(t, "HIGH", listed[0].Severity, "debt list --json")

	row := "| " + padded.ID + " | open | HIGH |"
	out, err = runDebt(t, "report", "--store", dir)
	require.NoError(t, err)
	assert.Contains(t, out, row, "debt report")

	out, err = runDebt(t, "dashboard", "--store", dir)
	require.NoError(t, err)
	assert.Contains(t, out, "| "+padded.ID+" | HIGH |", "debt dashboard top priority")
	assert.Contains(t, out, "| HIGH | 1 |", "debt dashboard by severity")

	out, err = runDebt(t, "resolve", "--dir", dir)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(columnAt(out, "SEVERITY"), "HIGH "), "debt resolve:\n%s", out)
}

// Row 71e0faea (epic 184): a stored Confidence or Category with surrounding
// space is trimmed at decode, beside Severity, so `debt filter --confidence
// verified` selects a " VERIFIED " record and list and filter print the
// category trimmed.
func TestDebtReaders_StoredConfidenceAndCategoryAreTrimmedAtDecode(t *testing.T) {
	padded := localdebt.Record{
		SchemaVersion: localdebt.SchemaVersion, RunID: "2026-11-conf", Timestamp: "2026-11-01T09:00:00Z",
		Severity: "HIGH", Confidence: " VERIFIED ", File: "pkg/a.go", Line: 1,
		Problem: "p", Fix: "f", Category: " correctness ", EstMinutes: 10,
	}
	other := padded
	other.Confidence, other.Category, other.File = "LOW", "style", "pkg/b.go"
	padded.StampID()
	other.StampID()
	dir := writeLocalDebt(t, other, padded)

	out, err := runDebt(t, "filter", "--store", dir, "--confidence", "verified", "--mode", "all", "--json")
	require.NoError(t, err)
	var doc debtFilterDoc
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	require.Len(t, doc.Items, 1, "--confidence verified selects the padded VERIFIED record:\n%s", out)
	assert.Equal(t, padded.ID, doc.Items[0].ID)
	assert.Equal(t, "VERIFIED", doc.Items[0].Confidence, "debt filter --json confidence")
	assert.Equal(t, "correctness", doc.Items[0].Category, "debt filter --json category")

	out, err = runDebt(t, "filter", "--store", dir, "--confidence", "verified", "--mode", "all")
	require.NoError(t, err)
	assert.NotContains(t, out, " correctness ", "debt filter output:\n%s", out)

	out, err = runDebt(t, "list", "--store", dir, "--category", "correctness", "--json")
	require.NoError(t, err)
	var listed []localdebt.Record
	require.NoError(t, json.Unmarshal([]byte(out), &listed))
	require.Len(t, listed, 1)
	assert.Equal(t, "correctness", listed[0].Category, "debt list --json")

	out, err = runDebt(t, "list", "--store", dir, "--category", "correctness")
	require.NoError(t, err)
	lines := strings.Split(out, "\n")
	require.GreaterOrEqual(t, len(lines), 2, out)
	col := strings.Index(lines[0], "CATEGORY")
	require.GreaterOrEqual(t, col, 0, out)
	require.Greater(t, len(lines[1]), col, out)
	assert.True(t, strings.HasPrefix(lines[1][col:], "correctness "), "debt list table:\n%s", out)
}

// unfinishableConversion writes a store holding a committed conversion whose
// journal cannot be parsed, so a read cannot finish it and reads the store as it
// stands (localdebt.ReadResult.ConversionUnfinished).
func unfinishableConversion(t *testing.T) string {
	t.Helper()
	dir := writeLocalDebt(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".convert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".convert", "COMMIT"), []byte("{not json"), 0o600))
	return dir
}

// unfinishedConversionNote is the part of noteConversionUnfinished's line the
// tests look for.
const unfinishedConversionNote = "could not be finished, so some items may be counted twice"

// assertConversionNoteOnStderrOnly runs `atcr debt <args> --store <store>` on a
// store, then again after making its conversion unfinishable, and asserts the
// second run prints the unfinished-conversion note exactly once on stderr and
// writes the same stdout as the first (row 6909a6086a58ff6d).
func assertConversionNoteOnStderrOnly(t *testing.T, args ...string) {
	t.Helper()
	dir := writeLocalDebt(t)
	run := func() (string, string) {
		out, errOut, err := runDebtSplit(t, append(args, "--store", dir)...)
		require.NoError(t, err)
		return out, errOut
	}
	cleanOut, cleanErr := run()
	require.NotContains(t, cleanErr, unfinishedConversionNote, "a store with no conversion has no note")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".convert"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".convert", "COMMIT"), []byte("{not json"), 0o600))
	out, errOut := run()
	assert.Equal(t, cleanOut, out, "the note does not change the stdout payload")
	assert.Equal(t, 1, strings.Count(errOut, unfinishedConversionNote), "the note is on stderr exactly once:\n%s", errOut)
	assert.Contains(t, errOut, "atcr debt convert")
}

// Row dec3579b5ad9cce8 (epic 138): a debt read that cannot finish a conversion
// says so in the command's own output, not only in localdebt's one diagnostic
// line. Row fbfd7372b8af644b: the note is a diagnostic, so it goes to stderr
// exactly once in every mode (table, --json, AXI) and stdout carries only the
// listing.
func TestDebtList_SaysWhenAConversionIsUnfinished(t *testing.T) {
	const note = "could not be finished, so some items may be counted twice"

	for _, args := range [][]string{{"list"}, {"list", "--severity", "HIGH"}} {
		t.Run(strings.Join(args, " ")+" table", func(t *testing.T) {
			dir := unfinishableConversion(t)
			cmd := newDebtCmd()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetIn(&bytes.Buffer{})
			cmd.SetArgs(append(args, "--store", dir))
			require.NoError(t, cmd.Execute())
			assert.Contains(t, out.String(), "SEVERITY", "the table still renders")
			assert.NotContains(t, out.String(), note, "the table's stdout carries no diagnostic")
			assert.Equal(t, 1, strings.Count(errOut.String(), note), "stderr carries the note once")
			assert.Contains(t, errOut.String(), "atcr debt convert")
		})
	}

	t.Run("list in AXI mode", func(t *testing.T) {
		dir := unfinishableConversion(t)
		cmd := newDebtCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"list", "--store", dir})
		require.NoError(t, cmd.ExecuteContext(newAXIContext(context.Background(), true)))
		assert.NotContains(t, out.String(), note, "the AXI stdout carries no diagnostic")
		assert.Equal(t, 1, strings.Count(errOut.String(), note), "stderr carries the note once")
	})

	t.Run("list --json", func(t *testing.T) {
		dir := unfinishableConversion(t)
		cmd := newDebtCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"list", "--store", dir, "--json"})
		require.NoError(t, cmd.Execute())
		var listed []localdebt.Record
		require.NoError(t, json.Unmarshal(out.Bytes(), &listed), "stdout stays one JSON document")
		assert.Equal(t, 1, strings.Count(errOut.String(), note), "stderr carries the note once")
	})

	t.Run("group (a selectDebtForList reader)", func(t *testing.T) {
		dir := unfinishableConversion(t)
		cmd := newDebtCmd()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetIn(&bytes.Buffer{})
		cmd.SetArgs([]string{"group", "--store", dir})
		require.NoError(t, cmd.Execute())
		assert.NotContains(t, out.String(), note, "a JSON stdout carries no note")
		assert.Contains(t, errOut.String(), note)
	})

	// Row d3571b531ada3206: the note is a statement about the ITEMS in the
	// listing, so an empty listing must not carry one — "No matching
	// technical-debt items in <dir>." followed by the note contradicts the line
	// above it and reads like a bug.
	t.Run("an empty result gets no note", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), ".atcr", "debt")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".convert"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".convert", "COMMIT"), []byte("{not json"), 0o600))

		out, err := runDebt(t, "list", "--store", dir)
		require.NoError(t, err)
		assert.Contains(t, out, "No matching technical-debt items", "the empty-result message still renders")
		assert.NotContains(t, out, note, "an empty listing carries no unfinished-conversion note")
	})

	t.Run("a store with no conversion has no note", func(t *testing.T) {
		out, err := runDebt(t, "list", "--store", writeLocalDebt(t))
		require.NoError(t, err)
		assert.NotContains(t, out, note)
	})
}
