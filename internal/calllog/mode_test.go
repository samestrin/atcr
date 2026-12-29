package calllog

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWithMode: a run's mode beats the writer's own, both to turn the log on or
// up and to turn it off.
func TestWithMode(t *testing.T) {
	for name, tc := range map[string]struct {
		writer Mode
		run    Mode
		want   Mode
	}{
		"off over meta":     {ModeMeta, ModeOff, ModeOff},
		"off over full":     {ModeFull, ModeOff, ModeOff},
		"full over meta":    {ModeMeta, ModeFull, ModeFull},
		"meta over full":    {ModeFull, ModeMeta, ModeMeta},
		"meta over off":     {ModeOff, ModeMeta, ModeMeta},
		"unknown over full": {ModeFull, Mode("verbose"), ModeOff},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			ctx := WithMode(context.Background(), tc.run)
			New(tc.writer, io.Discard).OnModelInvocation(ctx, planted(dir))

			if tc.want == ModeOff {
				assert.NoFileExists(t, dir+"/"+FileName)
				return
			}
			recs := readRecords(t, dir)
			require.Len(t, recs, 1)
			assert.Equal(t, tc.want == ModeFull, recs[0].Prompt != "")
		})
	}
}

// TestWithMode_InnermostWins: a later mode replaces an earlier one, and one
// run's mode does not reach another run that shares the writer.
func TestWithMode_InnermostWins(t *testing.T) {
	w := New(ModeMeta, io.Discard)
	base := context.Background()
	off := WithMode(base, ModeOff)

	silent, logged, sibling := t.TempDir(), t.TempDir(), t.TempDir()
	w.OnModelInvocation(off, planted(silent))
	w.OnModelInvocation(WithMode(off, ModeFull), planted(logged))
	w.OnModelInvocation(base, planted(sibling))

	assert.NoFileExists(t, silent+"/"+FileName)
	assert.NotEmpty(t, readRecords(t, logged)[0].Prompt)
	assert.Empty(t, readRecords(t, sibling)[0].Prompt)
}
