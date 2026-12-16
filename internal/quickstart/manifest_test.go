package quickstart

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/registry"
)

func TestLoadManifest_Embedded(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	require.NotNil(t, m)
	assert.Equal(t, "synthetic", m.Provider.Name)
	assert.Equal(t, "LLM_SYNTHETIC_API_KEY", m.Provider.APIKeyEnv)
	assert.True(t, strings.HasPrefix(m.Provider.BaseURL, "https://"), "base_url is https")
	require.NotEmpty(t, m.Models, "manifest ships at least one model")
}

// Synthetic rejects a bare model name with HTTP 400 ("Your model name should
// start with an hf: prefix"), so a quickstart registry built from bare names
// fails every doctor probe and every review agent. Pin the prefix on both the
// bundled manifest and the registry.yaml quickstart writes from it.
func TestLoadManifest_EmbeddedModelsUseHFPrefix(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	for _, model := range m.Models {
		assert.True(t, strings.HasPrefix(model, "hf:"), "synthetic model id %q must start with hf:", model)
	}

	out := RegistryYAML(m, []string{"alice", "bob", "carol"})
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "model: "); ok {
			assert.True(t, strings.HasPrefix(v, "hf:"), "generated registry model %q must start with hf:", v)
		}
	}
	assert.Contains(t, out, "model: hf:", "generated registry binds agents to hf: models")
}

func TestSignupLink(t *testing.T) {
	// No referral → the bare signup URL.
	m := &Manifest{SignupURL: "https://synthetic.new/", Referral: ""}
	assert.Equal(t, "https://synthetic.new/", m.SignupLink())

	// Referral set → appended as a query param.
	m.Referral = "ABC123"
	assert.Equal(t, "https://synthetic.new/?referral=ABC123", m.SignupLink())
}

func TestRegistryYAML_DefinesProviderAndAgents(t *testing.T) {
	m := &Manifest{
		Provider: Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Models:   []string{"m0", "m1"},
	}
	out := RegistryYAML(m, []string{"bruce", "greta", "kai"})

	assert.Contains(t, out, "base_url: https://api.synthetic.new/openai/v1")
	assert.Contains(t, out, "api_key_env: LLM_SYNTHETIC_API_KEY")
	// Round-robin binding across the two models.
	assert.Contains(t, out, "model: m0")
	assert.Contains(t, out, "model: m1")
	for _, agent := range []string{"bruce", "greta", "kai"} {
		assert.Contains(t, out, agent+":")
		assert.Contains(t, out, "persona: "+agent)
	}
}

func TestRegistryYAML_EmptyModelsDoesNotPanic(t *testing.T) {
	m := &Manifest{
		Provider: Provider{Name: "synthetic", BaseURL: "https://x/y", APIKeyEnv: "K"},
		Models:   nil,
	}
	// Must not panic on the round-robin modulo; emits the provider block only.
	out := RegistryYAML(m, []string{"bruce"})
	assert.Contains(t, out, "synthetic:")
	assert.NotContains(t, out, "model:")
}

// The generated registry.yaml must strict-parse and validate through the real
// registry loader, and the generated roster must resolve against it — otherwise
// quickstart would produce a config that fails at first `atcr review`.
func TestRegistryYAML_LoadsAndRosterResolves(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	roster := []string{"bruce", "greta", "kai"}

	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(RegistryYAML(m, roster)), 0o644))

	reg, err := registry.LoadRegistry(regPath)
	require.NoError(t, err, "generated registry.yaml must load and validate")
	_, ok := reg.Providers["synthetic"]
	assert.True(t, ok, "synthetic provider defined")
	for _, agent := range roster {
		_, ok := reg.Agents[agent]
		assert.True(t, ok, "agent %q defined in registry", agent)
	}

	// A project roster listing those agents must resolve cleanly.
	cfg := &registry.ProjectConfig{Agents: roster}
	assert.NoError(t, cfg.ValidateAgainst(reg))
}

func TestValidate_RequiresValidSignupURL(t *testing.T) {
	m := &Manifest{
		SignupURL: "",
		Provider:  Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Families:  []Family{{Name: "M", Prefix: "m"}},
		Models:    []string{"m0"},
	}
	err := m.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signup_url")

	m.SignupURL = "://not-a-url"
	err = m.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signup_url")
}

func TestValidate_RejectsControlCharInProviderFields(t *testing.T) {
	base := Manifest{
		SignupURL: "https://synthetic.new/",
		Provider:  Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Families:  []Family{{Name: "M", Prefix: "m"}},
		Models:    []string{"m0"},
	}

	// A newline in provider.name is emitted verbatim into registry.yaml and would
	// forge entirely new YAML keys/agents — reject it at the load boundary, the
	// same defense already applied to model ids.
	require.NoError(t, base.validate())
	m := base
	m.Provider.Name = "synthetic\nagents:\n  evil: {}"
	err := m.validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "provider.name")

	// The other emitted provider fields get the same scan.
	m = base
	m.Provider.APIKeyEnv = "KEY\nINJECT"
	assert.Error(t, m.validate())

	m = base
	m.Provider.BaseURL = "https://x/y\r\nevil: true"
	assert.Error(t, m.validate())
}

func TestValidate_RejectsUnsafeYAMLScalars(t *testing.T) {
	base := Manifest{
		SignupURL: "https://synthetic.new/",
		Provider:  Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Families:  []Family{{Name: "M", Prefix: "m"}},
		Models:    []string{"m0"},
	}

	// A model id emitted as a bare `model: <id>` scalar can break YAML (`: `),
	// silently truncate (` #`), or change type (`[a,b]` becomes a list). Reject
	// them at the load boundary rather than shipping a broken registry.yaml.
	require.NoError(t, base.validate())
	for _, bad := range []string{"gpt: evil", "gpt # x", "[a,b]", "*alias", "&anchor", "a:"} {
		m := base
		m.Models = []string{bad}
		err := m.validate()
		require.Errorf(t, err, "unsafe model id %q must be rejected", bad)
		assert.Contains(t, err.Error(), "not a safe plain YAML scalar", bad)
	}

	// The same guard applies to the provider fields, which are also emitted bare.
	m := base
	m.Provider.Name = "synthetic: injected"
	assert.Error(t, m.validate(), "unsafe provider.name must be rejected")

	// A colon NOT followed by a space is a valid plain scalar — real provider ids
	// use them (hf:org/model), and base_url has one (https://…). Do not over-reject.
	m = base
	m.Families = []Family{{Name: "Llama", Prefix: "hf:meta-llama/"}}
	m.Models = []string{"hf:meta-llama/Llama-3.3-70B"}
	assert.NoError(t, m.validate(), "colon-without-space id must be accepted")
}

func TestSignupLink_HandlesFragment(t *testing.T) {
	m := &Manifest{SignupURL: "https://example.com/#section", Referral: "abc"}
	assert.Equal(t, "https://example.com/?referral=abc#section", m.SignupLink())
}

func TestRegistryYAML_SkipsAgentsHeaderWhenRosterEmpty(t *testing.T) {
	m := &Manifest{
		Provider: Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Models:   []string{"m0"},
	}
	out := RegistryYAML(m, nil)
	assert.NotContains(t, out, "agents:")
}

// GLM-5.3 answers on the reasoning channel only and has no thinking-off on
// Synthetic, so in the EST-10375 acceptance run mira (bound to it) truncated at
// 8192 and 16384 and contributed nothing (issue 10463). Quickstart moves mira
// to the next model and keeps GLM's other agents, so the default panel still
// runs GLM, Kimi and DeepSeek (owner promo, 2026-12-03).
func TestRegistryYAML_MovesMiraOffGLMAndKeepsAllThreeFamilies(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	require.Equal(t, []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, m.Models)
	roster := []string{"bruce", "greta", "kai", "mira", "dax", "sasha", "penny", "ingrid", "otto"}
	out := RegistryYAML(m, roster)
	agent := func(name, model string) string {
		return "  " + name + ":\n    persona: " + name + "\n    provider: synthetic\n    model: " + model + "\n"
	}
	assert.Contains(t, out, agent("mira", "hf:moonshotai/Kimi-K3.1-Pro"))
	assert.Contains(t, out, agent("bruce", "hf:zai-org/GLM-5.3"))
	assert.Contains(t, out, agent("penny", "hf:zai-org/GLM-5.3"))
	// Roster agents: GLM 2, Kimi 4, DeepSeek 3. The two GLM backups add two Kimi
	// lines; they serve a slot only when GLM fails and are not in the roster.
	assert.Equal(t, 2, strings.Count(out, "model: hf:zai-org/GLM-5.3"))
	assert.Equal(t, 4+2, strings.Count(out, "model: hf:moonshotai/Kimi-K3.1-Pro"))
	assert.Equal(t, 3, strings.Count(out, "model: hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"))
	assert.Equal(t, len(roster)+2, strings.Count(out, "    model: "), "every agent gets a model")
}

// GLM-5.3 can still truncate twice on a GLM agent other than mira: in the
// EST-10463 acceptance rerun bruce did, and the panel had 8 of 9. Every GLM
// agent keeps GLM as primary, falls back to the same persona on the next
// non-GLM model, and bounds each GLM call so the backup still has time in the
// slot's 600 s deadline (the doubled-cap retry is a second call).
func TestRegistryYAML_GLMAgentsFallBackToANonGLMModel(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	out := RegistryYAML(m, []string{"bruce", "greta", "kai", "mira", "dax", "sasha", "penny", "ingrid", "otto"})
	for _, p := range []string{"bruce", "penny"} {
		assert.Contains(t, out, "  "+p+":\n    persona: "+p+"\n    provider: synthetic\n    model: hf:zai-org/GLM-5.3\n"+
			"    max_tokens: 16384\n    context_window_tokens: 40960\n"+
			"    thinking: \"on\"\n    thinking_style: glm\n"+
			"    timeout_secs: 200\n    fallback: "+p+"-fallback\n")
		assert.Contains(t, out, "  "+p+"-fallback:\n    persona: "+p+"\n    provider: synthetic\n    model: hf:moonshotai/Kimi-K3.1-Pro\n"+
			"    max_tokens: 32768\n    context_window_tokens: 57344\n")
	}
	assert.Equal(t, 2, strings.Count(out, "fallback: "), "only the GLM agents carry a fallback")
	assert.Equal(t, 2, strings.Count(out, "timeout_secs: "), "only the GLM agents bound their calls")
	assert.LessOrEqual(t, 2*glmTimeoutSecs, 600-200, "two bounded GLM calls leave the backup 200 s of the default slot deadline")
}

// Synthetic's GLM-5.3 has no thinking-off: its template ignores the glm-style
// thinking object, so reasoning is always on. Quickstart therefore declares the
// real behavior — thinking: "on" — never "off" (a declaration the endpoint
// provably ignores, which `atcr doctor` reports as not_honored on a fresh
// install) and never a thinking_level (glm has no level, and level low loops on
// Synthetic's GLM-5.3).
func TestRegistryYAML_GLMThinkingDeclaresTheRealAlwaysOnBehavior(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	out := RegistryYAML(m, []string{"bruce", "greta", "kai", "mira", "dax", "sasha", "penny", "ingrid", "otto"})
	assert.Equal(t, 2, strings.Count(out, "thinking: \"on\""), "each GLM agent declares thinking on")
	assert.Equal(t, 2, strings.Count(out, "thinking_style: glm"), "each GLM agent declares the glm style")
	assert.NotContains(t, out, "thinking: \"off\"", "GLM-5.3 on Synthetic has no honored off, so off is never declared")
	assert.NotContains(t, out, "thinking_level", "never a level: glm has none, and low loops on Synthetic's GLM-5.3")
}

// A manifest that lists only GLM models still binds every agent, mira
// included, with thinking declared on (the refresh job could ship such a list).
func TestRegistryYAML_GLMOnlyManifestKeepsMiraWithThinkingOn(t *testing.T) {
	m := &Manifest{
		Provider: Provider{Name: "synthetic", BaseURL: "https://x/y", APIKeyEnv: "K"},
		Models:   []string{"hf:zai-org/GLM-5.3"},
	}
	out := RegistryYAML(m, []string{"bruce", "mira"})
	assert.Equal(t, 2, strings.Count(out, "model: hf:zai-org/GLM-5.3"))
	assert.Equal(t, 2, strings.Count(out, "thinking: \"on\""))
	assert.Equal(t, 2, strings.Count(out, "thinking_style: glm"))
	assert.Less(t, strings.Index(out, "model: hf:zai-org/GLM-5.3"), strings.Index(out, "thinking: \"on\""))
	assert.NotContains(t, out, "fallback:", "no non-GLM model to fall back to")
	assert.NotContains(t, out, "timeout_secs:", "without a backup the GLM call keeps the whole slot deadline")
}

func TestModelFor_MiraSkipsGLMToTheNextNonGLMModel(t *testing.T) {
	models := []string{"hf:moonshotai/Kimi-K3", "hf:zai-org/GLM-5.3", "hf:zai-org/GLM-5.2", "hf:deepseek-ai/DeepSeek-V4.1-Flash"}
	assert.Equal(t, "hf:deepseek-ai/DeepSeek-V4.1-Flash", modelFor(models, 1, "mira"), "skips both GLM entries")
	assert.Equal(t, "hf:zai-org/GLM-5.3", modelFor(models, 1, "bruce"), "other personas keep the rotation")
	assert.Equal(t, "hf:moonshotai/Kimi-K3", modelFor(models, 0, "mira"), "a non-GLM slot is unchanged")
}

func familiesManifest() Manifest {
	return Manifest{
		SignupURL: "https://synthetic.new/",
		Provider:  Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Families: []Family{
			{Name: "GLM", Prefix: "hf:zai-org/GLM-", Exclude: []string{"-Flash"}},
			{Name: "Kimi", Prefix: "hf:moonshotai/Kimi-"},
		},
		Models: []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro"},
	}
}

func TestValidate_Families(t *testing.T) {
	base := familiesManifest()
	require.NoError(t, base.validate())

	cases := map[string]struct {
		edit func(m *Manifest)
		want string
	}{
		"no families":        {func(m *Manifest) { m.Families = nil }, `models[0] "hf:zai-org/GLM-5.3" matches no family`},
		"empty name":         {func(m *Manifest) { m.Families[1].Name = " " }, "families[1]: name is required"},
		"empty prefix":       {func(m *Manifest) { m.Families[0].Prefix = "" }, "families[0]: prefix is required"},
		"empty exclude":      {func(m *Manifest) { m.Families[0].Exclude = []string{"-Flash", ""} }, "families[0]: exclude[1] is empty"},
		"duplicate name":     {func(m *Manifest) { m.Families[1].Name = "GLM" }, `families[1]: name "GLM" is used twice`},
		"id in no family":    {func(m *Manifest) { m.Models = append(m.Models, "hf:openai/gpt-oss-120b") }, `models[2] "hf:openai/gpt-oss-120b" matches no family`},
		"excluded id":        {func(m *Manifest) { m.Models[0] = "hf:zai-org/GLM-5.3-Flash" }, `models[0] "hf:zai-org/GLM-5.3-Flash" matches no family`},
		"id in two families": {func(m *Manifest) { m.Families[1].Prefix = "hf:" }, `models[0] "hf:zai-org/GLM-5.3" matches more than one family (GLM, Kimi)`},
		"control char name":  {func(m *Manifest) { m.Families[0].Name = "GLM\nx" }, "families[0]: name contains a control character"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			m := familiesManifest()
			tc.edit(&m)
			err := m.validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// LoadManifest itself refuses an embedded manifest whose models id is in no
// family, so a bad refresh can never reach quickstart.
func TestLoadManifest_RejectsIdInNoFamily(t *testing.T) {
	saved := syntheticManifest
	t.Cleanup(func() { syntheticManifest = saved })

	var m Manifest
	require.NoError(t, json.Unmarshal(saved, &m))
	m.Models = append(m.Models, "hf:openai/gpt-oss-120b")
	b, err := json.Marshal(m)
	require.NoError(t, err)
	syntheticManifest = b

	_, err = LoadManifest()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"hf:openai/gpt-oss-120b" matches no family`)
}

// The embedded fallback is the live pick of 2026-12-16, so an offline
// quickstart and an online one write the same models.
func TestLoadManifest_EmbeddedModelsAreTheLivePicks(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	require.Len(t, m.Families, 3)
	assert.Equal(t, []string{"GLM", "Kimi", "DeepSeek"}, []string{m.Families[0].Name, m.Families[1].Name, m.Families[2].Name})
	ids, missing, err := SelectFamilies(readModelsFixture(t, "models-2026-12-16.json"), m.Families)
	require.NoError(t, err)
	assert.Empty(t, missing)
	assert.Equal(t, ids, m.Models)
}

// The refresh job writes synthetic.json with json.MarshalIndent, so the
// committed file must already be in that form: a refresh with no change in
// the picks is then byte-identical and opens no PR.
func TestSyntheticJSON_IsInRefreshOutputForm(t *testing.T) {
	m, err := LoadManifest()
	require.NoError(t, err)
	out, err := json.MarshalIndent(m, "", "  ")
	require.NoError(t, err)
	assert.Equal(t, string(syntheticManifest), string(out)+"\n")
}
