package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/doctor"
	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// syntheticDoctorServer echoes the doctor marker on chat calls and answers
// GET /v1/models with modelsStatus and modelsBody, standing in for Synthetic.
func syntheticDoctorServer(t *testing.T, modelsStatus int, modelsBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(modelsStatus)
			_, _ = io.WriteString(w, modelsBody)
			return
		}
		body, _ := io.ReadAll(r.Body)
		content := ""
		if i := strings.Index(string(body), "ATCR-OK-"); i >= 0 {
			content = string(body)[i : i+len("ATCR-OK-")+16]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": content}}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// pointModelsCheckAt makes srv's /v1 the Synthetic base_url doctor checks,
// with one GLM family, so the doctor env's "test-model" is absent from it.
func pointModelsCheckAt(t *testing.T, srv *httptest.Server) {
	t.Helper()
	prev := doctorModelsCheck
	t.Cleanup(func() { doctorModelsCheck = prev })
	doctorModelsCheck = func() (doctor.ModelsCheck, error) {
		return doctor.ModelsCheck{
			BaseURL:  srv.URL + "/v1",
			Families: []quickstart.Family{{Name: "GLM", Prefix: "hf:zai-org/GLM-"}},
			Fetch: func(ctx context.Context, baseURL, apiKey string) ([]byte, error) {
				return quickstart.FetchModels(ctx, nil, baseURL, apiKey)
			},
		}, nil
	}
}

const cliModelsBody = `{"data":[{"id":"hf:zai-org/GLM-5.3","created":2}]}`

func TestDoctor_ModelWarningOnStderrAndInJSON(t *testing.T) {
	srv := syntheticDoctorServer(t, http.StatusOK, cliModelsBody)
	setupDoctorEnv(t, srv.URL)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
	pointModelsCheckAt(t, srv)

	stdout, stderr, err := executeSplit(t, "doctor", "--human")
	require.NoError(t, err, "a model warning never fails the run")
	assert.Contains(t, stderr, "doctor: WARNING — model not in /models: bruce: model `test-model` is not in /models")
	assert.Contains(t, stderr, "edit the `model:` line in ~/.config/atcr/registry.yaml")
	assert.NotContains(t, stdout, "doctor: WARNING — model not in /models")

	jsonOut, _, err := executeSplit(t, "doctor", "--json")
	require.NoError(t, err)
	var doc struct {
		ModelWarnings []doctor.ModelWarning `json:"model_warnings"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &doc))
	require.Len(t, doc.ModelWarnings, 1)
	assert.Equal(t, []string{"bruce"}, doc.ModelWarnings[0].Agents)
	assert.Equal(t, "test-model", doc.ModelWarnings[0].Model)
}

func TestDoctor_FailedModelsFetchIsANoteAndKeepsExitZero(t *testing.T) {
	srv := syntheticDoctorServer(t, http.StatusInternalServerError, `oops`)
	setupDoctorEnv(t, srv.URL)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
	pointModelsCheckAt(t, srv)

	_, stderr, err := executeSplit(t, "doctor", "--human")
	require.NoError(t, err, "a failed /models fetch never fails the run")
	assert.Contains(t, stderr, "doctor: note — could not fetch "+srv.URL+"/v1/models (HTTP 500)")
	assert.NotContains(t, stderr, "WARNING — model not in /models")
}

func TestDoctor_ModelsCheckSetupErrorIsANote(t *testing.T) {
	srv := syntheticDoctorServer(t, http.StatusOK, cliModelsBody)
	setupDoctorEnv(t, srv.URL)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
	prev := doctorModelsCheck
	t.Cleanup(func() { doctorModelsCheck = prev })
	doctorModelsCheck = func() (doctor.ModelsCheck, error) {
		return doctor.ModelsCheck{}, errors.New("manifest unreadable")
	}

	_, stderr, err := executeSplit(t, "doctor", "--human")
	require.NoError(t, err, "a skipped model check never fails the run")
	assert.Contains(t, stderr, "doctor: note — the model check was skipped: manifest unreadable")

	jsonOut, _, err := executeSplit(t, "doctor", "--json")
	require.NoError(t, err)
	var doc struct {
		ModelNotes []string `json:"model_notes"`
	}
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &doc))
	assert.Equal(t, []string{"the model check was skipped: manifest unreadable"}, doc.ModelNotes)
}
