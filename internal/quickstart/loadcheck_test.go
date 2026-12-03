package quickstart_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/stretchr/testify/require"
)

func TestRegistryYAML_GLMThinkingLoadsInRegistry(t *testing.T) {
	m, err := quickstart.LoadManifest()
	require.NoError(t, err)
	// Load both the shipped manifest and a GLM-only list, where mira stays on GLM.
	glmOnly := *m
	glmOnly.Models = []string{"hf:zai-org/GLM-5.3"}
	for _, mf := range []*quickstart.Manifest{m, &glmOnly} {
		p := filepath.Join(t.TempDir(), "registry.yaml")
		require.NoError(t, os.WriteFile(p, []byte(quickstart.RegistryYAML(mf, []string{"bruce", "mira", "kai"})), 0o644))
		_, err = registry.LoadRegistry(p)
		require.NoError(t, err)
	}
}

// The GLM fallback chain passes the registry's dangling-ref and cycle checks,
// and the backup reviews with the same persona on a non-GLM model (issue 10463).
func TestRegistryYAML_GLMFallbackLoadsInRegistry(t *testing.T) {
	m, err := quickstart.LoadManifest()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "registry.yaml")
	require.NoError(t, os.WriteFile(p, []byte(quickstart.RegistryYAML(m, []string{"bruce", "greta", "kai"})), 0o644))
	reg, err := registry.LoadRegistry(p)
	require.NoError(t, err)

	bruce := reg.Agents["bruce"]
	require.Equal(t, "hf:zai-org/GLM-5.3", bruce.Model)
	require.Equal(t, "bruce-fallback", bruce.Fallback)
	require.NotNil(t, bruce.TimeoutSecs)
	backup, ok := reg.Agents["bruce-fallback"]
	require.True(t, ok)
	require.Equal(t, "bruce", backup.Persona)
	require.Equal(t, "hf:moonshotai/Kimi-K3", backup.Model)
	require.Empty(t, backup.Fallback)
	require.Empty(t, reg.Agents["greta"].Fallback, "non-GLM agents need no backup")
}
