package cli

import (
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
