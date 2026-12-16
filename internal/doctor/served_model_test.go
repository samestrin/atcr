package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runServedModel probes one agent requesting model "m1" against a fake endpoint
// that echoes the marker and names served as the model it ran ("" omits the
// field), then renders the --json report.
func runServedModel(t *testing.T, served string) (AgentResult, map[string]any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": Marker(testNonce)}, "finish_reason": "stop"}},
		}
		if served != "" {
			resp["model"] = served
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	t.Setenv(rfDoctorEnvK, rfDoctorKey)
	reg := regWith(
		map[string]registry.Provider{"local": {APIKeyEnv: rfDoctorEnvK, BaseURL: srv.URL}},
		map[string]registry.AgentConfig{"a": {Provider: "local", Model: "m1"}},
	)
	res, err := Resolve(reg, &registry.ProjectConfig{Agents: []string{"a"}})
	require.NoError(t, err)
	rep := Run(context.Background(), llmclient.New(), res, Options{Nonce: testNonce, MaxTokens: 2048})
	require.Len(t, rep.Agents, 1)

	var buf bytes.Buffer
	require.NoError(t, RenderJSON(&buf, rep))
	var doc struct {
		Agents []map[string]any `json:"agents"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	require.Len(t, doc.Agents, 1)
	return rep.Agents[0], doc.Agents[0]
}

func TestServedModel_ReportedWhenTheEndpointNamesADifferentModel(t *testing.T) {
	a, row := runServedModel(t, "hf:vendor/m1-2025")
	assert.Equal(t, StatusOK, a.Status)
	assert.Equal(t, "hf:vendor/m1-2025", a.ServedModel)
	assert.Equal(t, "hf:vendor/m1-2025", row["served_model"])
	assert.Equal(t, "m1", row["model"], "the requested model stays in model")
}

func TestServedModel_EmptyWhenTheEndpointNamesTheRequestedModelOrNone(t *testing.T) {
	for name, served := range map[string]string{"same model": "m1", "no model field": ""} {
		t.Run(name, func(t *testing.T) {
			a, row := runServedModel(t, served)
			assert.Equal(t, StatusOK, a.Status)
			assert.Empty(t, a.ServedModel)
			assert.NotContains(t, row, "served_model")
		})
	}
}
