package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// legacyPipeSeenBy runs `atcr <path...> <args...>` through the real root with
// the target command's RunE swapped for a probe, and returns the legacy-pipe
// choice the root's PersistentPreRunE put on the context. withFlag registers a
// --legacy-pipe flag on the target first, so the flag branch can be exercised on
// a command that does not ship one.
func legacyPipeSeenBy(t *testing.T, path []string, withFlag bool, args ...string) bool {
	t.Helper()
	root := NewRootCmd()
	target, _, err := root.Find(path)
	require.NoError(t, err)
	require.Equal(t, path[len(path)-1], target.Name())
	require.Nil(t, target.Flags().Lookup("axi"), "the pin is for a command whose AXI mode comes from the annotation alone")
	require.True(t, hasAXIMode(target), "%v must have an AXI mode through axiDefaultAnnotation", path)
	if withFlag {
		target.Flags().Bool("legacy-pipe", false, "test-only")
	}
	var seen, ran bool
	target.RunE = func(cmd *cobra.Command, _ []string) error {
		ran = true
		seen = legacyPipeFromContext(cmd.Context())
		return nil
	}
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	root.SetArgs(append(append([]string{}, path...), args...))
	require.NoError(t, root.ExecuteContext(context.Background()), buf.String())
	require.True(t, ran, "the probe RunE must run")
	return seen
}

// TestLegacyPipeResolvedThroughAXIDefaultAnnotation pins that `atcr report` and
// `atcr debt report` get the legacy-pipe choice resolved by the root through
// hasAXIMode's axiDefaultAnnotation, with no name-based special case: the
// ATCR_LEGACY_PIPE switch and a --legacy-pipe flag both reach the context.
func TestLegacyPipeResolvedThroughAXIDefaultAnnotation(t *testing.T) {
	for _, path := range [][]string{{"report"}, {"debt", "report"}} {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			isolate(t)
			for _, k := range agentEnvMarkers {
				t.Setenv(k, "")
			}
			t.Setenv("ATCR_FORMAT", "")

			t.Setenv("ATCR_LEGACY_PIPE", "")
			assert.False(t, legacyPipeSeenBy(t, path, false), "default is standard TOON")

			t.Setenv("ATCR_LEGACY_PIPE", "1")
			assert.True(t, legacyPipeSeenBy(t, path, false), "ATCR_LEGACY_PIPE=1 reaches the context")

			// The flag branch: --legacy-pipe requires AXI output, which
			// ATCR_FORMAT=axi selects for a command with no --axi flag.
			t.Setenv("ATCR_LEGACY_PIPE", "")
			t.Setenv("ATCR_FORMAT", "axi")
			assert.True(t, legacyPipeSeenBy(t, path, true, "--legacy-pipe"), "--legacy-pipe reaches the context")
			assert.False(t, legacyPipeSeenBy(t, path, true), "an unset --legacy-pipe stays off")
		})
	}
}
