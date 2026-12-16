package quickstart

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func baseManifest() *Manifest {
	return &Manifest{
		SignupURL: "https://synthetic.new/",
		Referral:  "CODE",
		Provider:  Provider{Name: "synthetic", BaseURL: "https://api.synthetic.new/openai/v1", APIKeyEnv: "LLM_SYNTHETIC_API_KEY"},
		Families:  []Family{{Name: "Model", Prefix: "model-"}},
		Models:    []string{"model-old"},
	}
}

func TestBuildManifestFromModels_KeepsOneIdPerFamilyPreservesBase(t *testing.T) {
	resp := []byte(`{"data":[{"id":"model-a","created":2},{"id":"model-b","created":1}]}`)
	out, err := BuildManifestFromModels(resp, baseManifest())
	require.NoError(t, err)

	var m Manifest
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, []string{"model-a"}, m.Models, "the family's newest id, not every listed id")
	// Fields not present in /models are preserved from the base.
	assert.Equal(t, "https://synthetic.new/", m.SignupURL)
	assert.Equal(t, "CODE", m.Referral)
	assert.Equal(t, "LLM_SYNTHETIC_API_KEY", m.Provider.APIKeyEnv)
	assert.Equal(t, baseManifest().Families, m.Families)
	// Output ends with a trailing newline for a clean file diff.
	assert.True(t, strings.HasSuffix(string(out), "\n"))
}

// The 2026-12-03 /models list yields one id for each of the three families,
// and every field that does not come from /models is copied from the base.
func TestBuildManifestFromModels_Fixture20261203(t *testing.T) {
	base, err := LoadManifest()
	require.NoError(t, err)
	out, err := BuildManifestFromModels(readModelsFixture(t, "models-2026-12-03.json"), base)
	require.NoError(t, err)

	var m Manifest
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1017"}, m.Models)
	want := *base
	want.Models = m.Models
	assert.Equal(t, want, m, "only models changes")
}

func TestBuildManifestFromModels_MissingFamilyRefused(t *testing.T) {
	base, err := LoadManifest()
	require.NoError(t, err)
	_, err = BuildManifestFromModels(readModelsFixture(t, "models-missing-family.json"), base)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"Kimi"`)
}

// Re-running the job on the same /models list over the manifest it wrote
// writes the same bytes, so the workflow sees no diff and opens no PR.
func TestBuildManifestFromModels_RerunIsByteIdentical(t *testing.T) {
	base, err := LoadManifest()
	require.NoError(t, err)
	resp := readModelsFixture(t, "models-2026-12-03.json")
	first, err := BuildManifestFromModels(resp, base)
	require.NoError(t, err)

	var written Manifest
	require.NoError(t, json.Unmarshal(first, &written))
	second, err := BuildManifestFromModels(resp, &written)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))
}

func TestBuildManifestFromModels_EmptyDataRefused(t *testing.T) {
	// An empty model list must NOT overwrite the manifest — that would ship a
	// zero-model quickstart. Refuse instead.
	_, err := BuildManifestFromModels([]byte(`{"data":[]}`), baseManifest())
	assert.Error(t, err)
}

func TestBuildManifestFromModels_InvalidJSON(t *testing.T) {
	_, err := BuildManifestFromModels([]byte(`not json`), baseManifest())
	assert.Error(t, err)
}

func TestBuildManifestFromModels_RegeneratedManifestLoads(t *testing.T) {
	// The regenerated manifest must satisfy the same validation LoadManifest
	// applies, so a refresh can never ship a manifest the wizard rejects.
	resp := []byte(`{"data":[{"id":"model-1"},{"id":"model-2"}]}`)
	out, err := BuildManifestFromModels(resp, baseManifest())
	require.NoError(t, err)
	var m Manifest
	require.NoError(t, json.Unmarshal(out, &m))
	assert.NoError(t, m.validate())
}

func TestBuildManifestFromModels_RejectsControlCharInId(t *testing.T) {
	// A newline in a model id would forge YAML lines in the generated
	// registry.yaml — a hostile /models response must be refused. The hostile
	// id is the newest, so it is the family's pick.
	resp := []byte(`{"data":[{"id":"model-ok","created":1},{"id":"model-evil\n    injected: true","created":2}]}`)
	_, err := BuildManifestFromModels(resp, baseManifest())
	assert.Error(t, err)
}

func TestBuildManifestFromModels_RejectsUnsafeYAMLScalarId(t *testing.T) {
	// A `: ` in a model id makes `model: <id>` invalid YAML — every generated
	// registry.yaml would fail to parse (a DoS). A hostile /models response must
	// be refused at build time, not surface later at quickstart.
	resp := []byte(`{"data":[{"id":"model-ok","created":1},{"id":"model-gpt: evil","created":2}]}`)
	_, err := BuildManifestFromModels(resp, baseManifest())
	assert.Error(t, err)
}

func TestRunRefresh_Success(t *testing.T) {
	in := bytes.NewReader(readModelsFixture(t, "models-2026-12-16.json"))
	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	code := RunRefresh(nil, in, out, errOut)
	assert.Equal(t, 0, code, "exit 0 on success")

	var m Manifest
	require.NoError(t, json.Unmarshal(out.Bytes(), &m))
	assert.Equal(t, []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, m.Models)
	// Provider is preserved from the embedded base.
	assert.Equal(t, "synthetic", m.Provider.Name)
}

func TestRunRefresh_BadInput(t *testing.T) {
	code := RunRefresh(nil, strings.NewReader("garbage"), &bytes.Buffer{}, &bytes.Buffer{})
	assert.NotEqual(t, 0, code, "non-zero exit on bad input")
}

// A family with no eligible id exits 1 and names the family, and writes
// nothing, so the workflow fails before it can open a PR.
func TestRunRefresh_MissingFamilyExits1(t *testing.T) {
	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	code := RunRefresh(nil, bytes.NewReader(readModelsFixture(t, "models-missing-family.json")), out, errOut)
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut.String(), `"Kimi"`)
	assert.Empty(t, out.String())
}

// Two runs on the same input write the same bytes.
func TestRunRefresh_SameInputSameBytes(t *testing.T) {
	resp := readModelsFixture(t, "models-2026-12-16.json")
	var first, second bytes.Buffer
	require.Equal(t, 0, RunRefresh(nil, bytes.NewReader(resp), &first, &bytes.Buffer{}))
	require.Equal(t, 0, RunRefresh(nil, bytes.NewReader(resp), &second, &bytes.Buffer{}))
	assert.Equal(t, first.String(), second.String())
}

// An id outside every family is never picked, so it cannot ship a reviewer on
// an unvetted model.
func TestBuildManifestFromModels_IgnoresIdInNoFamily(t *testing.T) {
	out, err := BuildManifestFromModels([]byte(`{"data":[{"id":"model-a"},{"id":"other","created":9}]}`), baseManifest())
	require.NoError(t, err)
	var m Manifest
	require.NoError(t, json.Unmarshal(out, &m))
	assert.Equal(t, []string{"model-a"}, m.Models)
}
