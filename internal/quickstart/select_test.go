package quickstart

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The fixtures under testdata/ are Synthetic /models bodies.
// models-2026-12-16.json is the live response of that day, unedited.
// models-2026-12-03.json is the same response without the two entries Synthetic
// added after 2026-12-03 (hf:Amazon-FMR/Ergo and DeepSeek-V4.1-Flash-1214),
// which leaves the 13 entries the epic 175 plan lists for that day. The others
// are cut down from the 2026-12-16 response, each to show one rule.
func readModelsFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

func syntheticFamilies(t *testing.T) []Family {
	t.Helper()
	m, err := LoadManifest()
	require.NoError(t, err)
	return m.Families
}

func TestSelectFamilies_Fixtures(t *testing.T) {
	families := syntheticFamilies(t)
	cases := []struct {
		fixture string
		ids     []string
		missing []string
	}{
		{"models-2026-12-03.json", []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1017"}, nil},
		{"models-2026-12-16.json", []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, nil},
		// A newer GLM by created wins over GLM-5.3.
		{"models-newer-member.json", []string{"hf:zai-org/GLM-5.4", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, nil},
		// The newest GLM says "(Beta)" in its display_name, so GLM-5.3 stays.
		{"models-beta-newest.json", []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Pro", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, nil},
		// Kimi-K3.1-Pro and -Ultra share created; the lexically greatest id wins.
		{"models-created-tie.json", []string{"hf:zai-org/GLM-5.3", "hf:moonshotai/Kimi-K3.1-Ultra", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, nil},
		{"models-missing-family.json", []string{"hf:zai-org/GLM-5.3", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, []string{"Kimi"}},
		// The only Kimi entry is an alias, which is never picked.
		{"models-alias-only.json", []string{"hf:zai-org/GLM-5.3", "hf:deepseek-ai/DeepSeek-V4.1-Flash-1214"}, []string{"Kimi"}},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			ids, missing, err := SelectFamilies(readModelsFixture(t, tc.fixture), families)
			require.NoError(t, err)
			assert.Equal(t, tc.ids, ids)
			assert.Equal(t, tc.missing, missing)
		})
	}
}

func TestSelectFamilies_MalformedBodyIsAnError(t *testing.T) {
	families := syntheticFamilies(t)
	for name, body := range map[string][]byte{
		"truncated fixture": readModelsFixture(t, "models-malformed.json"),
		"not json":          []byte("<html>502 Bad Gateway</html>"),
		"empty":             nil,
		"null":              []byte("null"),
		"no data":           []byte(`{"object":"list"}`),
		"data not a list":   []byte(`{"data":{"id":"hf:zai-org/GLM-5.3"}}`),
		"created a string":  []byte(`{"data":[{"id":"hf:zai-org/GLM-5.3","created":"soon"}]}`),
	} {
		t.Run(name, func(t *testing.T) {
			ids, missing, err := SelectFamilies(body, families)
			require.Error(t, err)
			assert.Nil(t, ids)
			assert.Nil(t, missing)
		})
	}
}

// An empty list is a well-formed answer: every family is missing.
func TestSelectFamilies_EmptyListMissesEveryFamily(t *testing.T) {
	ids, missing, err := SelectFamilies([]byte(`{"data":[]}`), syntheticFamilies(t))
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Equal(t, []string{"GLM", "Kimi", "DeepSeek"}, missing)
}

// The tie break does not depend on the order of the list.
func TestSelectFamilies_TieBreakIgnoresListOrder(t *testing.T) {
	fam := []Family{{Name: "K", Prefix: "hf:k/"}}
	for _, body := range []string{
		`{"data":[{"id":"hf:k/a","created":5},{"id":"hf:k/b","created":5}]}`,
		`{"data":[{"id":"hf:k/b","created":5},{"id":"hf:k/a","created":5}]}`,
	} {
		ids, _, err := SelectFamilies([]byte(body), fam)
		require.NoError(t, err)
		assert.Equal(t, []string{"hf:k/b"}, ids)
	}
}

func TestSelectFamilies_PreReleaseMarkings(t *testing.T) {
	fam := []Family{{Name: "K", Prefix: "hf:k/"}}
	older := `{"id":"hf:k/m-1","created":1}`
	cases := map[string]struct {
		newest   string
		excluded bool
	}{
		"beta segment in id":          {`{"id":"hf:k/m-2-beta","created":2}`, true},
		"preview word in display":     {`{"id":"hf:k/m-2","created":2,"display_name":"M 2 Preview"}`, true},
		"alpha word in description":   {`{"id":"hf:k/m-2","created":2,"description":"An alpha build. Expect changes."}`, true},
		"experimental in description": {`{"id":"hf:k/m-2","created":2,"description":"Experimental: may change."}`, true},
		"beta category":               {`{"id":"hf:k/m-2","created":2,"categories":["recommended","Beta"]}`, true},
		"token inside a longer word":  {`{"id":"hf:k/m-2","created":2,"display_name":"Alphabet","description":"betamax previewer"}`, false},
		"other category":              {`{"id":"hf:k/m-2","created":2,"categories":["recommended"]}`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ids, _, err := SelectFamilies([]byte(`{"data":[`+older+`,`+tc.newest+`]}`), fam)
			require.NoError(t, err)
			want := "hf:k/m-2"
			if tc.excluded {
				want = "hf:k/m-1"
			}
			assert.Equal(t, []string{want}, ids)
		})
	}
}

func TestSelectFamilies_ExcludeAndAliasRules(t *testing.T) {
	fam := []Family{{Name: "GLM", Prefix: "hf:z/GLM-", Exclude: []string{"-Flash"}}}
	body := `{"data":[
		{"id":"hf:z/GLM-5","created":1},
		{"id":"hf:z/GLM-6-Flash","created":3},
		{"id":"hf:z/GLM-7","created":4,"alias_of":"GLM 5"},
		{"id":"hf:z/GLM-6","created":2,"alias_of":null},
		{"id":"hf:z/GLM-8","created":5,"alias_of":""},
		{"id":"syn:z/GLM-9","created":9}
	]}`
	ids, missing, err := SelectFamilies([]byte(body), fam)
	require.NoError(t, err)
	assert.Equal(t, []string{"hf:z/GLM-8"}, ids, "an empty alias_of is no alias; a set one is")
	assert.Empty(t, missing)

	body = `{"data":[{"id":"hf:z/GLM-6-Flash","created":3},{"id":"hf:z/GLM-7","created":4,"alias_of":"GLM 5"}]}`
	ids, missing, err = SelectFamilies([]byte(body), fam)
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Equal(t, []string{"GLM"}, missing)
}

// A pick is written verbatim into registry.yaml, so an unsafe one is refused
// rather than passed on or quietly swapped for an older entry.
func TestSelectFamilies_UnsafePickIsAnError(t *testing.T) {
	fam := []Family{{Name: "K", Prefix: "hf:k/"}}
	for _, id := range []string{`hf:k/m\n    injected: true`, `hf:k/m: evil`, `hf:k/m #x`, `hf:k/m\u0000`} {
		body := `{"data":[{"id":"hf:k/old","created":1},{"id":"` + id + `","created":2}]}`
		ids, missing, err := SelectFamilies([]byte(body), fam)
		require.Error(t, err, id)
		assert.Contains(t, err.Error(), `"K"`)
		assert.Nil(t, ids)
		assert.Nil(t, missing)
	}
}

func TestSelectFamilies_NoFamilies(t *testing.T) {
	ids, missing, err := SelectFamilies(readModelsFixture(t, "models-2026-12-16.json"), nil)
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Empty(t, missing)
}
