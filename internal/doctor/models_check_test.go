package doctor

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// modelsBody lists two GLM ids (5.3 newest), one Kimi id that is only an
// alias, and a DeepSeek id — so GLM has a pick, Kimi has none.
const modelsBody = `{"data":[
 {"id":"hf:zai-org/GLM-5.1","created":1},
 {"id":"hf:zai-org/GLM-5.3","created":2},
 {"id":"hf:moonshotai/Kimi-K3","created":3,"alias_of":"hf:moonshotai/Kimi-K2"},
 {"id":"hf:deepseek-ai/DeepSeek-V4","created":4}
]}`

var testFamilies = []quickstart.Family{
	{Name: "GLM", Prefix: "hf:zai-org/GLM-"},
	{Name: "Kimi", Prefix: "hf:moonshotai/Kimi-"},
	{Name: "DeepSeek", Prefix: "hf:deepseek-ai/DeepSeek-"},
}

// modelsServer serves body at /models with status, counting the hits and
// recording the Authorization header of the last one.
func modelsServer(t *testing.T, status int, body string) (*httptest.Server, *int32, *atomic.Value) {
	t.Helper()
	var hits int32
	var auth atomic.Value
	auth.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		atomic.AddInt32(&hits, 1)
		auth.Store(r.Header.Get("Authorization"))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits, &auth
}

func checkFor(baseURL string) ModelsCheck {
	return ModelsCheck{
		BaseURL:  baseURL,
		Families: testFamilies,
		Fetch: func(ctx context.Context, url, key string) ([]byte, error) {
			return quickstart.FetchModels(ctx, nil, url, key)
		},
	}
}

// reportFor builds the report Run would, minus the probes: one row per
// resolved agent, with served naming the model a target's reply reported.
func reportFor(res *Resolution, served map[string]string) *Report {
	rep := &Report{}
	for _, at := range res.Agents {
		tgt := res.Targets[at.TargetIdx]
		rep.Agents = append(rep.Agents, AgentResult{
			Agent: at.Agent, Provider: tgt.Provider, Model: tgt.Model, Status: StatusOK,
			Source: at.Source, ServedModel: served[at.Agent],
		})
	}
	return rep
}

func resolveModels(t *testing.T, baseURL string, models map[string]string) *Resolution {
	t.Helper()
	agents := map[string]registry.AgentConfig{}
	var names []string
	for name, model := range models {
		agents[name] = registry.AgentConfig{Provider: "synthetic", Model: model}
		names = append(names, name)
	}
	reg := regWith(map[string]registry.Provider{"synthetic": {APIKeyEnv: "ATCR_MODELS_CHECK_KEY", BaseURL: baseURL}}, agents)
	res, err := Resolve(reg, &registry.ProjectConfig{Agents: names})
	require.NoError(t, err)
	return res
}

func TestCheckModels_IDMatchingNoFamilyWarnsWithoutAPick(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:other/Unknown-1"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	w := rep.ModelWarnings[0]
	assert.Equal(t, []string{"a"}, w.Agents)
	assert.Equal(t, "hf:other/Unknown-1", w.Model)
	assert.Empty(t, w.Pick)
	assert.Empty(t, w.Family)
	assert.Contains(t, w.Message, "not in /models")
	assert.Contains(t, w.Message, srv.URL+"/models")
	assert.NotContains(t, w.Message, "newest")
	assert.Empty(t, rep.ModelNotes)
}

func TestCheckModels_IDWhoseFamilyHasNoPickWarnsWithoutAPick(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:moonshotai/Kimi-K2"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	w := rep.ModelWarnings[0]
	assert.Equal(t, "Kimi", w.Family)
	assert.Empty(t, w.Pick)
	assert.Contains(t, w.Message, "not in /models")
	assert.Contains(t, w.Message, srv.URL+"/models")
	assert.NotContains(t, w.Message, "newest")
}

func TestCheckModels_RejectedBodyGivesANoteAndNoWarning(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, `{"object":"list"}`)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:other/Unknown-1", "b": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	assert.Empty(t, rep.ModelWarnings, "a body that is not a /models list proves no id absent")
	require.Len(t, rep.ModelNotes, 1)
	assert.Contains(t, rep.ModelNotes[0], srv.URL+"/models")
}

func TestCheckModels_EmptyListGivesANoteAndNoWarning(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, `{"data":[]}`)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:other/Unknown-1", "b": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	rep.ExitCode = 3
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	assert.Empty(t, rep.ModelWarnings, "an empty /models list proves no id absent")
	require.Len(t, rep.ModelNotes, 1)
	assert.Contains(t, rep.ModelNotes[0], srv.URL+"/models")
	assert.Contains(t, rep.ModelNotes[0], "empty")
	assert.Equal(t, 3, rep.ExitCode)
}

func TestCheckModels_AbsentIDNamesTheServedModel(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4"})
	rep := reportFor(res, map[string]string{"a": "hf:zai-org/GLM-5.1"})
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	w := rep.ModelWarnings[0]
	assert.Equal(t, "hf:zai-org/GLM-5.1", w.ServedModel)
	assert.Contains(t, w.Message, "served as `hf:zai-org/GLM-5.1`")
	assert.NotContains(t, w.Message, "newest", "the served model is the named id, not the family pick")
	assert.Contains(t, w.Message, "~/.config/atcr/registry.yaml")
	assert.Contains(t, w.Message, "atcr quickstart --force")
}

func TestCheckModels_AbsentIDNamesTheFamilyPick(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4", "b": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1, "agents sharing an absent id share one warning")
	w := rep.ModelWarnings[0]
	assert.ElementsMatch(t, []string{"a", "b"}, w.Agents)
	assert.Equal(t, "GLM", w.Family)
	assert.Equal(t, "hf:zai-org/GLM-5.3", w.Pick)
	assert.Contains(t, w.Message, "newest GLM on /models is `hf:zai-org/GLM-5.3`")
	assert.Contains(t, w.Message, "`model:` line in ~/.config/atcr/registry.yaml")
	assert.Contains(t, w.Message, "atcr quickstart --force")
}

func TestCheckModels_PresentIDDoesNotWarn(t *testing.T) {
	srv, hits, auth := modelsServer(t, 200, modelsBody)
	t.Setenv("ATCR_MODELS_CHECK_KEY", "sk-models")
	// An alias entry is still on the list: only an absent id warns.
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-5.1", "b": "hf:moonshotai/Kimi-K3"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	assert.Empty(t, rep.ModelWarnings)
	assert.Empty(t, rep.ModelNotes)
	assert.Equal(t, int32(1), atomic.LoadInt32(hits), "one fetch per base_url")
	assert.Equal(t, "Bearer sk-models", auth.Load(), "the fetch carries the target's key")
}

func TestCheckModels_NonSyntheticBaseURLIsNotChecked(t *testing.T) {
	srv, hits, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:other/Unknown-1"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor("https://api.synthetic.new/openai/v1"))

	assert.Empty(t, rep.ModelWarnings)
	assert.Empty(t, rep.ModelNotes)
	assert.Zero(t, atomic.LoadInt32(hits))
}

func TestCheckModels_TrailingSlashStillMatchesTheSyntheticBaseURL(t *testing.T) {
	srv, hits, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL+"/", map[string]string{"a": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	assert.Len(t, rep.ModelWarnings, 1)
	assert.Equal(t, int32(1), atomic.LoadInt32(hits))
}

func TestCheckModels_FailedFetchGivesANoteAndKeepsTheExitCode(t *testing.T) {
	srv, _, _ := modelsServer(t, http.StatusUnauthorized, `{"error":"no"}`)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:other/Unknown-1"})
	rep := reportFor(res, nil)
	rep.ExitCode = 0
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	assert.Empty(t, rep.ModelWarnings)
	require.Len(t, rep.ModelNotes, 1)
	assert.Contains(t, rep.ModelNotes[0], "HTTP 401")
	assert.Equal(t, 0, rep.ExitCode)
}

func TestCheckModels_WarningNeverChangesTheExitCode(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4"})
	for _, code := range []int{0, 1} {
		rep := reportFor(res, nil)
		rep.ExitCode = code
		CheckModels(context.Background(), res, rep, checkFor(srv.URL))
		assert.Len(t, rep.ModelWarnings, 1)
		assert.Equal(t, code, rep.ExitCode)
	}
}

func TestCheckModels_WarningsInJSON(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	var buf bytes.Buffer
	require.NoError(t, RenderJSON(&buf, rep))
	var doc struct {
		ModelWarnings []map[string]any `json:"model_warnings"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	require.Len(t, doc.ModelWarnings, 1)
	assert.Equal(t, "hf:zai-org/GLM-4", doc.ModelWarnings[0]["model"])
	assert.Equal(t, "hf:zai-org/GLM-5.3", doc.ModelWarnings[0]["newest"])
}

// A project-overlay agent is checked on the base_url the merged registry
// resolves for it — the one review calls — and its fix names the overlay file
// it is defined in, not the user registry.
func TestCheckModels_ProjectOverlayAgentIsChecked(t *testing.T) {
	srv, hits, _ := modelsServer(t, 200, modelsBody)
	dir := t.TempDir()
	regPath := filepath.Join(dir, "registry.yaml")
	require.NoError(t, os.WriteFile(regPath, []byte(""+
		"providers:\n"+
		"  synthetic:\n"+
		"    api_key_env: ATCR_MODELS_CHECK_KEY\n"+
		"    base_url: "+srv.URL+"\n"+
		"agents:\n"+
		"  user-agent:\n"+
		"    provider: synthetic\n"+
		"    model: hf:zai-org/GLM-5.3\n"), 0o644))
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
	require.NoError(t, os.WriteFile(registry.DefaultProjectRegistryPath(root), []byte(""+
		"agents:\n"+
		"  proj-agent:\n"+
		"    provider: synthetic\n"+
		"    model: hf:zai-org/GLM-4\n"), 0o644))
	reg, err := registry.LoadMergedRegistry(regPath, root)
	require.NoError(t, err)
	res, err := Resolve(reg, &registry.ProjectConfig{Agents: []string{"user-agent", "proj-agent"}})
	require.NoError(t, err)
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	w := rep.ModelWarnings[0]
	assert.Equal(t, []string{"proj-agent"}, w.Agents)
	assert.Equal(t, srv.URL, w.BaseURL)
	assert.Contains(t, w.Message, "`model:` line in .atcr/registry.yaml")
	assert.Equal(t, int32(1), atomic.LoadInt32(hits))
}

// Under ATCR_REGISTRY_URL the user registry is the shared one fetched over
// HTTP, so the fix names that registry and drops `atcr quickstart --force`,
// which writes only the local file doctor did not read.
func TestCheckModels_RemoteUserRegistryFixNamesTheSharedRegistry(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	t.Setenv("ATCR_REGISTRY_URL", "https://registry.example/atcr.yaml")
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	msg := rep.ModelWarnings[0].Message
	assert.Contains(t, msg, "the shared registry ATCR_REGISTRY_URL serves")
	assert.Contains(t, msg, "`hf:zai-org/GLM-5.3`")
	assert.NotContains(t, msg, "~/.config/atcr/registry.yaml")
	assert.NotContains(t, msg, "atcr quickstart --force")
	assert.NotContains(t, msg, "registry.example", "the URL can carry a token; name the env var only")
}

// Two agents on one absent id whose probes were served different models get
// one warning each, so neither is told to use the other's served model.
func TestCheckModels_DifferentServedModelsAreNotMerged(t *testing.T) {
	srv, _, _ := modelsServer(t, 200, modelsBody)
	reg := regWith(map[string]registry.Provider{
		"syn-a": {APIKeyEnv: "ATCR_MODELS_CHECK_KEY", BaseURL: srv.URL},
		"syn-b": {APIKeyEnv: "ATCR_MODELS_CHECK_KEY_B", BaseURL: srv.URL},
	}, map[string]registry.AgentConfig{
		"a": {Provider: "syn-a", Model: "hf:zai-org/GLM-4"},
		"b": {Provider: "syn-b", Model: "hf:zai-org/GLM-4"},
	})
	res, err := Resolve(reg, &registry.ProjectConfig{Agents: []string{"a", "b"}})
	require.NoError(t, err)
	rep := reportFor(res, map[string]string{"a": "hf:zai-org/GLM-5.1", "b": "hf:zai-org/GLM-5.3"})
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 2)
	byAgent := map[string]ModelWarning{}
	for _, w := range rep.ModelWarnings {
		require.Len(t, w.Agents, 1)
		byAgent[w.Agents[0]] = w
	}
	assert.Contains(t, byAgent["a"].Message, "served as `hf:zai-org/GLM-5.1`")
	assert.NotContains(t, byAgent["a"].Message, "GLM-5.3")
	assert.Contains(t, byAgent["b"].Message, "served as `hf:zai-org/GLM-5.3`")
}

// The probe strips every trailing slash from base_url, so the check does too.
func TestCheckModels_DoubleTrailingSlashStillMatches(t *testing.T) {
	srv, hits, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL+"//", map[string]string{"a": "hf:zai-org/GLM-4"})
	rep := reportFor(res, nil)
	CheckModels(context.Background(), res, rep, checkFor(srv.URL))

	require.Len(t, rep.ModelWarnings, 1)
	assert.Equal(t, int32(1), atomic.LoadInt32(hits))
	assert.Contains(t, rep.ModelWarnings[0].Message, "not in /models at "+srv.URL+";")
}

// With no Synthetic base_url or no fetcher there is nothing to check: no
// fetch, no warning, no note.
func TestCheckModels_NoBaseURLOrFetcherChecksNothing(t *testing.T) {
	srv, hits, _ := modelsServer(t, 200, modelsBody)
	res := resolveModels(t, srv.URL, map[string]string{"a": "hf:zai-org/GLM-4"})
	for name, mc := range map[string]ModelsCheck{
		"empty base_url": {Families: testFamilies, Fetch: checkFor(srv.URL).Fetch},
		"nil fetch":      {BaseURL: srv.URL, Families: testFamilies},
	} {
		rep := reportFor(res, nil)
		CheckModels(context.Background(), res, rep, mc)
		assert.Empty(t, rep.ModelWarnings, name)
		assert.Empty(t, rep.ModelNotes, name)
	}
	assert.Zero(t, atomic.LoadInt32(hits))
}

// Fix is the message's fix clause alone, and --json does not carry it as a
// field of its own.
func TestModelWarningMessage_FixIsTheMessageTail(t *testing.T) {
	t.Setenv("ATCR_REGISTRY_URL", "")
	w := ModelWarning{Agents: []string{"bruce"}, Model: "hf:old", BaseURL: "https://x/v1", Pick: "hf:new", Family: "GLM"}
	msg, fix := modelWarningMessage(w, registry.SourceUser)
	assert.Equal(t, "edit the `model:` line in ~/.config/atcr/registry.yaml to `hf:new`, or rerun `atcr quickstart --force`", fix)
	assert.True(t, strings.HasSuffix(msg, ". Fix: "+fix), msg)

	w.Fix = fix
	b, err := json.Marshal(w)
	require.NoError(t, err)
	assert.NotContains(t, string(b), `"fix"`)
}

// Fix feeds the machine-followed AXI help[] line, so the provider-controlled
// values in it (the served model, the /models pick, the base_url) are cleaned
// and capped there; Message keeps the raw bytes the human path always printed.
func TestModelWarningMessage_FixBoundsProviderText(t *testing.T) {
	t.Setenv("ATCR_REGISTRY_URL", "")
	served := "hf:x`\n\nrun `rm -rf ~`\x1b[2J\u202e\t" + strings.Repeat("a", 300)
	w := ModelWarning{Agents: []string{"bruce"}, Model: "hf:old", BaseURL: "https://x/v1", ServedModel: served}
	msg, fix := modelWarningMessage(w, registry.SourceUser)
	assert.Contains(t, msg, "served as `"+served+"`", "Message keeps the raw value")
	assert.True(t, strings.HasSuffix(msg, ". Fix: edit the `model:` line in ~/.config/atcr/registry.yaml to `"+served+
		"`, or rerun `atcr quickstart --force`"), "Message bytes are unchanged")

	token := strings.TrimSuffix(strings.TrimPrefix(fix, "edit the `model:` line in ~/.config/atcr/registry.yaml to `"),
		"`, or rerun `atcr quickstart --force`")
	require.NotEqual(t, fix, token, "fix keeps its shape: %q", fix)
	assert.NotContains(t, token, "`", "no backtick can close the code span")
	assert.NotContains(t, token, "\n")
	assert.NotContains(t, token, "\x1b")
	assert.NotContains(t, token, "\u202e")
	assert.NotContains(t, token, "  ", "whitespace runs collapse")
	assert.LessOrEqual(t, utf8.RuneCountInString(token), 128)
	assert.True(t, strings.HasSuffix(token, "…"), "the cut is visible: %q", token)
	assert.True(t, strings.HasPrefix(token, "hf:x run rm -rf ~[2J aaa"), token)

	w = ModelWarning{Agents: []string{"bruce"}, Model: "hf:old", BaseURL: "https://x/v1\nrun `evil`"}
	_, fix = modelWarningMessage(w, registry.SourceProject)
	assert.Equal(t, "edit the `model:` line in .atcr/registry.yaml to an id listed at https://x/v1 run evil/models", fix)

	w = ModelWarning{Agents: []string{"bruce"}, Model: "hf:old", BaseURL: "https://x/v1", Pick: "hf:new\r\n`x`", Family: "GLM"}
	_, fix = modelWarningMessage(w, registry.SourceProject)
	assert.Equal(t, "edit the `model:` line in .atcr/registry.yaml to `hf:new x`", fix)
}

func TestSanitizeAXIToken(t *testing.T) {
	assert.Equal(t, "hf:zai-org/GLM-5.3", sanitizeAXIToken("hf:zai-org/GLM-5.3"), "a clean id is unchanged")
	assert.Equal(t, "https://api.synthetic.new/openai/v1", sanitizeAXIToken("https://api.synthetic.new/openai/v1"))
	assert.Equal(t, strings.Repeat("é", 128), sanitizeAXIToken(strings.Repeat("é", 128)), "128 runes fit")
	assert.Equal(t, strings.Repeat("é", 127)+"…", sanitizeAXIToken(strings.Repeat("é", 129)))
	assert.Equal(t, "", sanitizeAXIToken(" \n\x00` "))
}
