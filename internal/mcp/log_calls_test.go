package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// logCallsKey has no recognizable key shape, so only a scrub by value hides it.
const logCallsKey = "plain-provider-key-value"

// logCallsSession connects a client to a server that logs its model calls the
// way `atcr serve` does: the process's one Writer, at its default mode, is on
// the context the server runs under. The provider echoes the key it was sent.
func logCallsSession(t *testing.T, root, projectConfig string) *mcpsdk.ClientSession {
	t.Helper()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"echo `+logCallsKey+` end"}}]}`)
	}))
	t.Cleanup(provider.Close)
	t.Setenv("ATCR_TEST_KEY", logCallsKey)
	isolateUserConfig(t)
	registry := "providers:\n  p:\n    api_key_env: ATCR_TEST_KEY\n    base_url: " + provider.URL + "\nagents:\n" +
		"  greta:\n    provider: p\n    model: m-greta\n" +
		"  sam:\n    provider: p\n    model: m-sam\n    role: skeptic\n" +
		"  judy:\n    provider: p\n    model: m-judy\n    role: judge\n"
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	// The second copy is the one a call names with registryPath.
	for _, path := range []string{filepath.Join(home, ".config", "atcr", "registry.yaml"), filepath.Join(root, "alt", "registry.yaml")} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(registry), 0o644))
	}
	if projectConfig != "" {
		require.NoError(t, os.MkdirAll(filepath.Join(root, ".atcr"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, ".atcr", "config.yaml"), []byte(projectConfig), 0o644))
	}

	ctx := hookobs.NewContext(context.Background(), calllog.New(calllog.ModeMeta, io.Discard), io.Discard)
	srv, eng, err := buildServer(root, hookobs.Wrap(ctx, llmclient.New()), nil)
	require.NoError(t, err)
	t.Cleanup(func() { eng.drain(10 * time.Second) })
	clientT, serverT := mcpsdk.NewInMemoryTransports()
	_, err = srv.Connect(ctx, serverT, nil)
	require.NoError(t, err)
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test-client", Version: "test"}, nil).
		Connect(context.Background(), clientT, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// logCallsReview writes a review with one finding that both verify and debate
// take up, and returns its id and folder.
func logCallsReview(t *testing.T, root, base, head string) (id, dir string) {
	t.Helper()
	id = verifyReviewFixture(t, root, []reconcile.JSONFinding{{
		Severity: "HIGH", File: "auth.go", Line: 3, Problem: "x", Confidence: "HIGH",
		Reviewers: []string{"greta"}, Disagreement: "MEDIUM vs HIGH",
	}})
	dir = filepath.Join(root, ".atcr", "reviews", id)
	// Both tools read the code at the manifest's head, which has to be a SHA.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"),
		[]byte(`{"base":"`+base+`","head":"`+head+`","roster":["greta"],"partial":false,"stages":["review"]}`), 0o644))
	return id, dir
}

// readCalls returns the records of the call log in dir.
func readCalls(t *testing.T, dir string) []calllog.Record {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, calllog.FileName))
	require.NoError(t, err)
	var recs []calllog.Record
	lines := bufio.NewScanner(bytes.NewReader(raw))
	lines.Buffer(nil, 2<<20)
	for lines.Scan() {
		var rec calllog.Record
		require.NoError(t, json.Unmarshal(lines.Bytes(), &rec))
		recs = append(recs, rec)
	}
	require.NoError(t, lines.Err())
	return recs
}

// logCallsTools are the tools that call a model in a review folder. Each run
// returns that folder once the tool's calls are done.
var logCallsTools = map[string]struct {
	registryPath bool // the tool takes registryPath
	run          func(t *testing.T, cs *mcpsdk.ClientSession, root, base, head string, args map[string]any) string
}{
	"review": {run: func(t *testing.T, cs *mcpsdk.ClientSession, _, base, head string, _ map[string]any) string {
		out := callOK[ReviewResult](t, cs, ToolReview, map[string]any{"base": base, "head": head})
		pollStatus(t, cs, out.ReviewID)
		return out.ReviewPath
	}},
	"verify": {registryPath: true, run: func(t *testing.T, cs *mcpsdk.ClientSession, root, base, head string, args map[string]any) string {
		id, dir := logCallsReview(t, root, base, head)
		args["id_or_path"] = id
		callOK[VerifyResult](t, cs, ToolVerify, args)
		return dir
	}},
	"debate": {registryPath: true, run: func(t *testing.T, cs *mcpsdk.ClientSession, root, base, head string, args map[string]any) string {
		id, dir := logCallsReview(t, root, base, head)
		args["id_or_path"] = id
		callOK[DebateResult](t, cs, ToolDebate, args)
		return dir
	}},
}

// TestServe_LogCalls: every tool that calls a model follows the project's
// log_calls, also when registryPath names another registry. A full log holds the
// response, so the provider's key must not be in it.
func TestServe_LogCalls(t *testing.T) {
	for name, tool := range logCallsTools {
		for _, registryPath := range []bool{false, true} {
			if registryPath && !tool.registryPath {
				continue
			}
			for _, tc := range []struct {
				line string
				want calllog.Mode
			}{
				{line: "", want: calllog.ModeMeta},
				{line: "log_calls: off\n", want: calllog.ModeOff},
				{line: "log_calls: full\n", want: calllog.ModeFull},
				{line: "log_calls: \" Full \"\n", want: calllog.ModeFull},
			} {
				sub := name + "/" + strings.TrimSpace(tc.line)
				args := map[string]any{}
				if registryPath {
					sub = name + " with registryPath/" + strings.TrimSpace(tc.line)
					args["registryPath"] = "alt/registry.yaml"
				}
				t.Run(sub, func(t *testing.T) {
					root, base, head := gitRepo(t)
					cs := logCallsSession(t, root, "agents: [greta]\npayload_mode: diff\n"+tc.line)
					dir := tool.run(t, cs, root, base, head, args)

					if tc.want == calllog.ModeOff {
						require.NoFileExists(t, filepath.Join(dir, calllog.FileName))
						return
					}
					recs := readCalls(t, dir)
					require.NotEmpty(t, recs)
					for _, rec := range recs {
						assert.Equal(t, name, rec.Stage)
						assert.Equal(t, tc.want == calllog.ModeFull, rec.Prompt != "" || len(rec.Messages) > 0)
						assert.Equal(t, tc.want == calllog.ModeFull, strings.Contains(rec.Response, "echo "), rec.Response)
						assert.NotContains(t, rec.Response, logCallsKey)
					}
				})
			}
		}
	}
}

// TestServe_LogCalls_NoProjectConfig: registryPath works without a project
// config, and the log is then at its default.
func TestServe_LogCalls_NoProjectConfig(t *testing.T) {
	root, base, head := gitRepo(t)
	cs := logCallsSession(t, root, "")
	dir := logCallsTools["verify"].run(t, cs, root, base, head, map[string]any{"registryPath": "alt/registry.yaml"})
	recs := readCalls(t, dir)
	require.NotEmpty(t, recs)
	for _, rec := range recs {
		assert.Empty(t, rec.Messages)
		assert.Empty(t, rec.Response)
	}
}

// TestServe_LogCalls_Invalid: a bad value is an error that names the field, and
// nothing is sent: guessing a mode could store what the project meant to turn off.
func TestServe_LogCalls_Invalid(t *testing.T) {
	root, base, head := gitRepo(t)
	cs := logCallsSession(t, root, "agents: [greta]\nlog_calls: loud\n")
	id, dir := logCallsReview(t, root, base, head)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{ToolReview, map[string]any{"base": base, "head": head}},
		{ToolVerify, map[string]any{"id_or_path": id}},
		{ToolVerify, map[string]any{"id_or_path": id, "registryPath": "alt/registry.yaml"}},
		{ToolDebate, map[string]any{"id_or_path": id}},
		{ToolDebate, map[string]any{"id_or_path": id, "registryPath": "alt/registry.yaml"}},
	} {
		assert.Contains(t, callErr(t, cs, tc.tool, tc.args), "invalid log_calls 'loud'", "%s %v", tc.tool, tc.args)
	}
	assert.NoFileExists(t, filepath.Join(dir, calllog.FileName))
}
