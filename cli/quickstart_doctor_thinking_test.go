package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	builtins "github.com/samestrin/atcr/personas"

	"github.com/samestrin/atcr/internal/quickstart"
)

// glmReasoningProvider fakes Synthetic's GLM-5.3: every reply echoes the doctor
// marker on the content channel AND carries reasoning content beside it, the
// shape the operator saw on a fresh v1.4.2 quickstart (reasoning content, 407
// bytes, while `thinking: "off"` was declared). A thinking declaration the
// endpoint honors as "reasoning always on" must read as honored, not warned on.
func glmReasoningProvider(t *testing.T, reasoningBytes int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &req)
		content := "ok"
		if len(req.Messages) > 0 {
			if i := strings.Index(req.Messages[0].Content, "ATCR-OK-"); i >= 0 {
				content = req.Messages[0].Content[i:]
			}
		}
		reasoning := strings.Repeat("r", reasoningBytes)
		resp := map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"role":              "assistant",
					"content":           content,
					"reasoning_content": reasoning,
				},
			}},
			"usage": map[string]any{
				"completion_tokens":         200,
				"completion_tokens_details": map[string]int{"reasoning_tokens": 100},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// setupQuickstartDoctorEnv writes the registry `atcr quickstart` would write —
// the real generator over the real embedded manifest, with only base_url pointed
// at the fake provider so the run stays off the network — plus the .atcr/
// project config listing the roster, and the synthetic key in the environment.
func setupQuickstartDoctorEnv(t *testing.T, baseURL string) {
	t.Helper()
	m, err := quickstart.LoadManifest()
	require.NoError(t, err)
	m.Provider.BaseURL = baseURL

	home := t.TempDir()
	t.Setenv("HOME", home)
	regDir := filepath.Join(home, ".config", "atcr")
	require.NoError(t, os.MkdirAll(regDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(regDir, "registry.yaml"),
		[]byte(quickstart.RegistryYAML(m, builtins.Names())), 0o644))

	work := t.TempDir()
	t.Chdir(work)
	atcrDir := filepath.Join(work, ".atcr")
	require.NoError(t, os.MkdirAll(atcrDir, 0o755))
	projYAML := "agents:\n" +
		"  - " + strings.Join(builtins.Names(), "\n  - ") + "\n" +
		"payload_mode: blocks\n" +
		"timeout_secs: 600\n" +
		"fail_on: HIGH\n"
	require.NoError(t, os.WriteFile(filepath.Join(atcrDir, "config.yaml"), []byte(projYAML), 0o644))
	t.Setenv(m.Provider.APIKeyEnv, "sk-test")
}

// The issue's acceptance test: a fresh quickstart config, probed by doctor
// against a fake provider whose every reply carries reasoning content (the
// operator's exact symptom), prints no thinking warning — the GLM agents'
// `thinking: "on"` declaration matches the endpoint's always-on reasoning, so
// the verdict is honored — and the doctor exits clean.
func TestDoctor_QuickstartGLMReasoningReply_NoThinkingWarning(t *testing.T) {
	setupQuickstartDoctorEnv(t, glmReasoningProvider(t, 407).URL)

	stdout, stderr, err := executeSplit(t, "doctor")
	require.NoError(t, err, "all agents healthy → exit 0")
	assert.NotContains(t, stderr, "thinking not honored", "a fresh quickstart config must not warn that thinking is not honored")
	assert.NotContains(t, stderr, "thinking unverified")
	assert.NotContains(t, stdout, "thinking not honored: ")
	assert.Contains(t, stderr, " 0 failed")

	// The GLM-bound roster agents are the two that declare thinking; their
	// verdict is honored, and nobody else got one.
	out, err := execute(t, "doctor", "--json")
	require.NoError(t, err)
	var parsed struct {
		Agents []struct {
			Agent          string `json:"agent"`
			Model          string `json:"model"`
			ThinkingStatus string `json:"thinking_status"`
		} `json:"agents"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &parsed))
	verdicts := map[string]string{}
	for _, a := range parsed.Agents {
		if a.ThinkingStatus != "" {
			verdicts[a.Agent] = a.ThinkingStatus
		}
	}
	assert.Equal(t, map[string]string{"bruce": "honored", "penny": "honored"}, verdicts,
		"the quickstart GLM agents declare thinking: on and the reply reasons, so both are honored")
}
