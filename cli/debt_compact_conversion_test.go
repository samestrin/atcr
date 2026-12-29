package cli

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/localdebt"
)

// storeBytes maps every file under dir to its bytes, so a test can assert a run
// left the store byte-identical.
func storeBytes(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	}))
	return out
}

// EST-13224 (owner decision 2026-12-24, EST-13141 card): on a store whose
// committed conversion cannot be finished, `debt compact` exits with the
// conversion-finish error and rewrites nothing, dry run or not, and its help
// says so.
func TestDebtCompact_UnfinishableConversionErrorsAndRewritesNothing(t *testing.T) {
	for _, tc := range []struct {
		args          []string
		conversionErr string
	}{
		{[]string{"compact"}, "finishing an interrupted localdebt conversion"},
		{[]string{"compact", "--dry-run"}, "an interrupted conversion is pending"},
	} {
		args, conversionErr := tc.args, tc.conversionErr
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			dir := unfinishableConversion(t)
			// A superseded record, so a compaction would have something to drop.
			resolved := debtSampleRecords()[0]
			resolved.Status = localdebt.StatusResolved
			resolved.Timestamp = "2026-12-01T00:00:00Z"
			resolved.ResolvedAt = resolved.Timestamp
			require.NoError(t, localdebt.Append(dir, resolved))
			// Stale temp debris a real Compact sweeps: a run that fails on the
			// conversion must not sweep it either.
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".2026-12.jsonl.tmp-123"), []byte("debris"), 0o600))
			before := storeBytes(t, dir)

			_, _, err := runDebtSplit(t, append(args, "--store", dir)...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "compact: ")
			assert.Contains(t, err.Error(), conversionErr)
			assert.Equal(t, before, storeBytes(t, dir), "the store is byte-identical")
		})
	}

	t.Run("help", func(t *testing.T) {
		long := newDebtCompactCmd().Long
		assert.Contains(t, long, "if that\nconversion cannot be finished, compact exits with its error and\nrewrites nothing")
	})
}

// EST-13224: `debt recluster` reads through collectDebtIDRecords, which now
// finishes a pending conversion first and, when it stays unfinished, prints the
// note the read views print, once, on stderr.
func TestDebtRecluster_SaysOnStderrWhenAConversionIsUnfinished(t *testing.T) {
	dir := unfinishableConversion(t)
	id := debtSampleRecords()[0].ID
	out, errOut, err := runDebtSplit(t, "recluster", "--store", dir, id, "--kind", "wrong-category", "--reason", "r")
	require.NoError(t, err, errOut)
	assert.NotContains(t, out, unfinishedConversionNote, "stdout carries no diagnostic")
	assert.Equal(t, 1, strings.Count(errOut, unfinishedConversionNote), "the note is on stderr once:\n%s", errOut)
	assert.Contains(t, errOut, "atcr debt convert")
}

// Row ae16dee8: the other commands sharing collectDebtIDRecords print the note
// once, on stderr, for a conversion that stays unfinished, and still do their work.
func TestCollectDebtIDRecords_CommandsSayOnStderrWhenAConversionIsUnfinished(t *testing.T) {
	id := debtSampleRecords()[0].ID
	requireNoteOnce := func(t *testing.T, out, errOut string) {
		t.Helper()
		assert.NotContains(t, out, unfinishedConversionNote, "stdout carries no diagnostic")
		assert.Equal(t, 1, strings.Count(errOut, unfinishedConversionNote), "the note is on stderr once:\n%s", errOut)
		assert.Contains(t, errOut, "atcr debt convert")
	}

	t.Run("resolve", func(t *testing.T) {
		dir := unfinishableConversion(t)
		out, errOut, err := runDebtSplit(t, "resolve", "--store", dir, id, "--status", "resolved")
		require.NoError(t, err, errOut)
		requireNoteOnce(t, out, errOut)
		assert.Equal(t, localdebt.StatusResolved, foldedByID(t, dir, id).Status)
	})
	t.Run("sync-outcomes", func(t *testing.T) {
		dir := unfinishableConversion(t)
		td := writeTD(t, tdTable([2]string{"[x]", "fixed debt:" + id}))
		out, errOut, err := runDebtSplit(t, "sync-outcomes", "--store", dir, "--td", td)
		require.NoError(t, err, errOut)
		requireNoteOnce(t, out, errOut)
		assert.Contains(t, out, "appended 1")
	})
	t.Run("lock", func(t *testing.T) {
		isolate(t)
		_, stores := itemLockClones(t, 1)
		staging := filepath.Join(stores[0], ".convert")
		require.NoError(t, os.MkdirAll(staging, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(staging, "COMMIT"), []byte("{not json"), 0o600))
		out, errOut, err := runDebtSplit(t, "lock", id, "--store", stores[0], "--holder", "alice")
		require.NoError(t, err, errOut)
		requireNoteOnce(t, out, errOut)
		assert.Contains(t, out, "Locked "+id)
	})
}

// EST-13224: the commands sharing collectDebtIDRecords read a store with no
// pending conversion as before: no note, and the read finds the item.
func TestCollectDebtIDRecords_FinishedStoreReadsUnchanged(t *testing.T) {
	id := debtSampleRecords()[0].ID

	t.Run("recluster", func(t *testing.T) {
		dir := writeLocalDebt(t)
		_, errOut, err := runDebtSplit(t, "recluster", "--store", dir, id, "--kind", "wrong-category", "--reason", "r")
		require.NoError(t, err, errOut)
		assert.NotContains(t, errOut, unfinishedConversionNote)
		require.NotNil(t, foldedByID(t, dir, id).ReconcilerFeedback)
	})
	t.Run("resolve", func(t *testing.T) {
		dir := writeLocalDebt(t)
		_, errOut, err := runDebtSplit(t, "resolve", "--store", dir, id, "--status", "resolved")
		require.NoError(t, err, errOut)
		assert.NotContains(t, errOut, unfinishedConversionNote)
		assert.Equal(t, localdebt.StatusResolved, foldedByID(t, dir, id).Status)
	})
	t.Run("sync-outcomes", func(t *testing.T) {
		dir := writeLocalDebt(t)
		td := writeTD(t, tdTable([2]string{"[x]", "fixed debt:" + id}))
		out, errOut, err := runDebtSplit(t, "sync-outcomes", "--store", dir, "--td", td)
		require.NoError(t, err, errOut)
		assert.NotContains(t, errOut, unfinishedConversionNote)
		assert.Contains(t, out, "appended 1")
	})
	t.Run("lock", func(t *testing.T) {
		isolate(t)
		_, stores := itemLockClones(t, 1)
		out, errOut, err := runDebtSplit(t, "lock", id, "--store", stores[0], "--holder", "alice")
		require.NoError(t, err, errOut)
		assert.NotContains(t, errOut, unfinishedConversionNote)
		assert.Contains(t, out, "Locked "+id)
	})
}

// committedConversion returns a store whose conversion committed and then died: the
// month shards are in place, and .convert holds their staged events and the journal
// naming the shards. Any read can finish it.
func committedConversion(t *testing.T) string {
	t.Helper()
	dir := writeLocalDebt(t)
	shards := storeBytes(t, dir)
	_, err := localdebt.Convert(dir, localdebt.ReadOpts{Writer: io.Discard})
	require.NoError(t, err)
	staging := filepath.Join(dir, ".convert")
	require.NoError(t, os.Rename(localdebt.ItemsDir(dir), staging))
	var names []string
	for name, body := range shards {
		if filepath.Ext(name) != ".jsonl" {
			continue
		}
		names = append(names, name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	require.NotEmpty(t, names, "fixture: the shards are still in place")
	journal, err := json.Marshal(names)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(staging, "COMMIT"), journal, 0o600))
	return dir
}

// Row 85980e8c41df3e1b: a README with no terminal marker selects no id, and
// `debt sync-outcomes` still finishes a pending conversion, as any read does.
func TestDebtSyncOutcomes_NoTerminalMarkersFinishesAConversion(t *testing.T) {
	dir := committedConversion(t)
	id := debtSampleRecords()[0].ID
	td := writeTD(t, tdTable([2]string{"[ ]", "still open debt:" + id}))

	out, errOut, err := runDebtSplit(t, "sync-outcomes", "--store", dir, "--td", td)
	require.NoError(t, err, errOut)
	assert.Contains(t, out, "appended 0")
	assert.Empty(t, errOut, "a conversion that finishes needs no diagnostic")

	assert.NoDirExists(t, filepath.Join(dir, ".convert"), "the pending conversion is finished")
	shards, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	assert.Empty(t, shards, "the shards its journal names are gone")
	assert.Equal(t, foldedStatus(t, writeLocalDebt(t)), foldedStatus(t, dir), "no item is lost or changed")
}

// Row 2476f30492226663: an EACCES from the conversion finish reaches the user with
// no absolute path. localdebt already reduces the one it returns today, so the raw
// error of the same check is put through redactFinishErr as well: that is what the
// caller would hold if localdebt stopped.
func TestCollectDebtIDRecords_UnreadableConversionErrorHasNoAbsolutePath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a permission-denied Lstat cannot be provoked as root")
	}
	dir := writeLocalDebt(t)
	staging := filepath.Join(dir, ".convert")
	require.NoError(t, os.MkdirAll(staging, 0o700))
	require.NoError(t, os.Chmod(staging, 0o000))
	t.Cleanup(func() { _ = os.Chmod(staging, 0o700) })
	_, raw := os.Lstat(filepath.Join(staging, "COMMIT"))
	require.ErrorIs(t, raw, os.ErrPermission, "fixture: the journal check fails with EACCES")
	require.Contains(t, raw.Error(), dir, "fixture: the raw error carries the absolute path")

	for name, ids := range map[string][]string{"no ids": nil, "one id": {debtSampleRecords()[0].ID}} {
		t.Run(name, func(t *testing.T) {
			_, err := collectDebtIDRecords(dir, ids, localdebt.ReadOpts{Writer: io.Discard})
			require.ErrorIs(t, err, os.ErrPermission)
			assert.NotContains(t, err.Error(), dir)
			assert.Contains(t, err.Error(), "abandons the interrupted conversion", "the advice survives the redaction")
		})
	}
	t.Run("raw error", func(t *testing.T) {
		err := redactFinishErr(raw)
		require.ErrorIs(t, err, os.ErrPermission)
		assert.NotContains(t, err.Error(), dir)
	})
}
