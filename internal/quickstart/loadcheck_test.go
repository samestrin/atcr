package quickstart_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/personas"
	"github.com/stretchr/testify/assert"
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
	require.Equal(t, "hf:moonshotai/Kimi-K3.1-Pro", backup.Model)
	require.Empty(t, backup.Fallback)
	require.Empty(t, reg.Agents["greta"].Fallback, "non-GLM agents need no backup")
}

// Every agent a fresh quickstart writes, backups included, declares its own
// output budget, and the GLM agents also declare their thinking mode (EST-12214).
// In the v1.4.4 fresh-install review otto on DeepSeek-V4.1-Flash and bruce and
// penny on GLM-5.3 spent the undeclared 8192-token default on reasoning and
// truncated with zero findings. Each declared cap is above that default, and the
// declared window funds it, so the input budget is the one the undeclared
// default gave: a larger cap never shrinks how much of the diff an agent sees.
func TestRegistryYAML_EveryDefaultAgentDeclaresAnOutputBudget(t *testing.T) {
	m, err := quickstart.LoadManifest()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "registry.yaml")
	require.NoError(t, os.WriteFile(p, []byte(quickstart.RegistryYAML(m, personas.Names())), 0o644))
	reg, err := registry.LoadRegistry(p)
	require.NoError(t, err)

	require.Len(t, reg.Agents, len(personas.Names())+2, "the roster plus the two GLM backups")
	undeclared := payload.EffectiveByteBudget("", nil, payload.DefaultOutputTokens)
	for name, a := range reg.Agents {
		require.NotNil(t, a.MaxTokens, "%s declares max_tokens", name)
		assert.Greater(t, *a.MaxTokens, payload.DefaultOutputTokens, "%s: a thinking model needs more than the default cap", name)
		require.NotNil(t, a.ContextWindowTokens, "%s declares the window that funds its cap", name)
		assert.Equal(t, undeclared, payload.EffectiveByteBudget(a.Model, a.ContextWindowTokens, *a.MaxTokens),
			"%s: the input budget is unchanged from the undeclared default", name)
		if strings.HasPrefix(strings.ToLower(a.Model), "hf:zai-org/glm") {
			assert.Equal(t, registry.ThinkingOn, a.Thinking, "%s: GLM declares its always-on thinking", name)
			assert.Equal(t, registry.ThinkingStyleGLM, a.ThinkingStyle, name)
		}
	}
}
