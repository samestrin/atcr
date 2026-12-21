package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Epic 181 T3: the Action's job log is read by people, so the review and
// reconcile steps print the human summary (ATCR_FORMAT: text, read by
// resolveAXIModeFlags in axi.go), while the github step keeps its TOON
// receipt. CI never executes action.yml, so this test pins the env entries.
func TestActionYMLLogFormat(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "action.yml"))
	require.NoError(t, err)

	var action struct {
		Runs struct {
			Steps []struct {
				Name string            `yaml:"name"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &action))

	steps := map[string]map[string]string{}
	for _, s := range action.Runs.Steps {
		steps[s.Name] = s.Env
	}

	for _, name := range []string{"atcr review", "atcr reconcile"} {
		env, ok := steps[name]
		require.True(t, ok, "action.yml has no %q step", name)
		assert.Equal(t, "text", env["ATCR_FORMAT"], "%q step must set ATCR_FORMAT: text", name)
	}

	env, ok := steps["atcr github"]
	require.True(t, ok, "action.yml has no %q step", "atcr github")
	_, set := env["ATCR_FORMAT"]
	assert.False(t, set, "atcr github step must keep its TOON receipt (no ATCR_FORMAT)")
}
