package registry

import "fmt"

// Endpoint is the resolved invocation target of one agent: the provider it
// names, the model it asks for, and that provider's base_url and api_key_env.
type Endpoint struct {
	Provider  string
	Model     string
	BaseURL   string
	APIKeyEnv string
}

// Endpoint resolves ac's endpoint against r's providers (a project overlay
// provider has already replaced or joined the user ones at load). It is the one
// resolution `atcr review` (primary and fallback agents) and `atcr doctor`
// share, so the two cannot disagree about where an agent's calls go. An
// unknown provider is an error that reads "references unknown provider %q";
// each caller prefixes the agent it was resolving. A nil *Registry behaves
// like one with no providers: every provider is unknown, not a panic.
func (r *Registry) Endpoint(ac AgentConfig) (Endpoint, error) {
	if r == nil {
		return Endpoint{}, fmt.Errorf("references unknown provider %q", ac.Provider)
	}
	prov, ok := r.Providers[ac.Provider]
	if !ok {
		return Endpoint{}, fmt.Errorf("references unknown provider %q", ac.Provider)
	}
	return Endpoint{
		Provider:  ac.Provider,
		Model:     ac.Model,
		BaseURL:   prov.BaseURL,
		APIKeyEnv: prov.APIKeyEnv,
	}, nil
}
