package llmclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// servedModelEndpoint answers every call with content "ok" and, when served is
// non-empty, a top-level "model" naming the model the endpoint says it ran.
func servedModelEndpoint(t *testing.T, served string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
		}
		if served != "" {
			resp["model"] = served
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCompleteWithMeta_ReportsTheServedModel(t *testing.T) {
	for _, tc := range []struct{ name, served, want string }{
		{"a different model", "hf:vendor/m1-2025", "hf:vendor/m1-2025"},
		{"the requested model", "m1", "m1"},
		{"no model field", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := servedModelEndpoint(t, tc.served)
			t.Setenv("TEST_KEY", testKey)
			comp, err := fastRetry(srv.Client()).CompleteWithMeta(context.Background(), Invocation{
				BaseURL: srv.URL + "/v1", APIKeyEnv: "TEST_KEY", Model: "m1", Prompt: "p",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, comp.ServedModel)
		})
	}
}
