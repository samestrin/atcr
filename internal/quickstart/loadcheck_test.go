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
	// The shipped manifest binds no agent to GLM, so load both it and a GLM-only
	// list (whose agents carry the thinking declaration).
	glmOnly := *m
	glmOnly.Models = []string{"hf:zai-org/GLM-5.3"}
	for _, mf := range []*quickstart.Manifest{m, &glmOnly} {
		p := filepath.Join(t.TempDir(), "registry.yaml")
		require.NoError(t, os.WriteFile(p, []byte(quickstart.RegistryYAML(mf, []string{"bruce", "mira", "kai"})), 0o644))
		_, err = registry.LoadRegistry(p)
		require.NoError(t, err)
	}
}
