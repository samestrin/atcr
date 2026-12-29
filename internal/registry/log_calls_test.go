package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadProjectConfig_LogCalls(t *testing.T) {
	// Unset stays empty: the default belongs to the call log, not the loader.
	cfg, err := LoadProjectConfig(writeProject(t, "agents: [bruce]\n"))
	require.NoError(t, err)
	assert.Empty(t, cfg.LogCalls)

	// Unquoted off is a boolean to some YAML readers; here it must stay "off".
	for _, v := range []string{"off", "meta", "full"} {
		cfg, err := LoadProjectConfig(writeProject(t, "agents: [bruce]\nlog_calls: "+v+"\n"))
		require.NoError(t, err, v)
		assert.Equal(t, v, cfg.LogCalls)
	}
}

func TestLoadProjectConfig_LogCalls_Invalid(t *testing.T) {
	for _, v := range []string{"verbose", "FULL", "false", `" "`, `" off"`} {
		_, err := LoadProjectConfig(writeProject(t, "agents: [bruce]\nlog_calls: "+v+"\n"))
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "invalid log_calls", v)
		assert.Contains(t, err.Error(), "off, meta, full", v)
	}
}

// The key is project-only, so an overlay that sets it is told where it belongs.
func TestLoadProjectRegistry_LogCallsKeyHint(t *testing.T) {
	root := t.TempDir()
	writeProjectRegistry(t, root, "providers: {}\nagents: {}\nlog_calls: off\n")
	_, err := LoadProjectRegistry(DefaultProjectRegistryPath(root))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "'log_calls' is a shared setting")
}
