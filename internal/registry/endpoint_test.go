package registry

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpoint_KnownProvider(t *testing.T) {
	reg := &Registry{
		Providers: map[string]Provider{"openai": {APIKeyEnv: "OPENAI_API_KEY", BaseURL: "https://api.openai.com/v1"}},
	}
	got, err := reg.Endpoint(AgentConfig{Provider: "openai", Model: "gpt-4o"})
	require.NoError(t, err)
	assert.Equal(t, Endpoint{
		Provider:  "openai",
		Model:     "gpt-4o",
		BaseURL:   "https://api.openai.com/v1",
		APIKeyEnv: "OPENAI_API_KEY",
	}, got)
}

func TestEndpoint_UnknownProvider(t *testing.T) {
	reg := &Registry{
		Providers: map[string]Provider{"openai": {APIKeyEnv: "OPENAI_API_KEY"}},
	}
	got, err := reg.Endpoint(AgentConfig{Provider: "ghost", Model: "m"})
	require.Error(t, err)
	// review and doctor prefix their own subject onto this text, so it must stay
	// exactly what their inline lookups said before the extraction.
	assert.Equal(t, `references unknown provider "ghost"`, err.Error())
	assert.Equal(t, Endpoint{}, got)
}

func TestEndpoint_NilProvidersIsUnknown(t *testing.T) {
	_, err := (&Registry{}).Endpoint(AgentConfig{Provider: "openai"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown provider "openai"`)
}

// A project overlay provider replaces the user's whole entry, so the endpoint
// comes from the project's base_url and api_key_env; a provider the overlay
// only adds resolves the same way.
func TestEndpoint_ProjectOverlayProvider(t *testing.T) {
	reg := &Registry{
		Providers: map[string]Provider{"p": {APIKeyEnv: "USER_KEY", BaseURL: "https://user.example/v1"}},
		Agents:    map[string]AgentConfig{},
	}
	reg.stampSource(SourceUser)
	reg.mergeProject(&ProjectRegistry{
		Providers: map[string]Provider{
			"p":   {APIKeyEnv: "PROJ_KEY", BaseURL: "https://proj.example/v1"},
			"new": {APIKeyEnv: "NEW_KEY", BaseURL: "https://new.example/v1"},
		},
	})

	got, err := reg.Endpoint(AgentConfig{Provider: "p", Model: "m1"})
	require.NoError(t, err)
	assert.Equal(t, Endpoint{Provider: "p", Model: "m1", BaseURL: "https://proj.example/v1", APIKeyEnv: "PROJ_KEY"}, got)

	got, err = reg.Endpoint(AgentConfig{Provider: "new", Model: "m2"})
	require.NoError(t, err)
	assert.Equal(t, Endpoint{Provider: "new", Model: "m2", BaseURL: "https://new.example/v1", APIKeyEnv: "NEW_KEY"}, got)
}

// A nil *Registry behaves like a registry with no providers: the caller gets
// the same unknown-provider error, not a nil-pointer panic.
func TestEndpoint_NilRegistryIsUnknown(t *testing.T) {
	var reg *Registry
	got, err := reg.Endpoint(AgentConfig{Provider: "openai", Model: "m"})
	require.Error(t, err)
	assert.Equal(t, `references unknown provider "openai"`, err.Error())
	assert.Equal(t, Endpoint{}, got)
}
