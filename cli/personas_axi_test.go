package cli

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/personas"
	"github.com/samestrin/atcr/internal/scorecard"
)

// Epic 165.2.1 T1: the personas commands print TOON on the agent path. Each
// subcommand is tested populated, empty (where a list shape exists), error and
// --human unchanged; list keeps --scores/--pairs/--detail and an explicit
// --json as they were; install and submit never read stdin.

// The drift guard (TestSuggestions_RegistryMatchesCommandTree) reads
// suggestionSources; this group adds its keys from its own file's init, as the
// 165.2 groups do.
func init() {
	suggestionSources[suggestPersonasList] = []string{"personas", "list"}
	suggestionSources[suggestPersonasSearch] = []string{"personas", "search"}
	suggestionSources[suggestPersonasInstall] = []string{"personas", "install"}
	suggestionSources[suggestPersonasRemove] = []string{"personas", "remove"}
	suggestionSources[suggestPersonasTest] = []string{"personas", "test"}
	suggestionSources[suggestPersonasSubmit] = []string{"personas", "submit"}
	suggestionSources[suggestPersonasUpgrade] = []string{"personas", "upgrade"}
}

// installOwasp writes security/owasp v1.0.0 into dir, as a prior install would.
func installOwasp(t *testing.T, dir string) {
	t.Helper()
	p := filepath.Join(dir, "security", "owasp.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(cmdValidPersonaYAML), 0o644))
}

// --- list ---

func TestPersonasAXI_ListPopulated(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	srv := personasTestServer(t, map[string]string{})
	installOwasp(t, withPersonasEnv(t, srv))

	code, stdout, stderr := mainPiped(t, "personas", "list")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["installed"], "one community persona installed")
	rows := axiItems(t, m)
	assert.EqualValues(t, len(rows), m["count"])
	// The minimal default fields: name, role, version, source — no language.
	assert.Equal(t, []string{"name", "role", "source", "version"}, rowKeys(rows[0]))
	bySource := map[string]map[string]any{}
	for _, r := range rows {
		bySource[r["name"].(string)] = r
	}
	require.Contains(t, bySource, "bruce")
	assert.Equal(t, "built-in", bySource["bruce"]["source"])
	require.Contains(t, bySource, "security/owasp")
	assert.Equal(t, "community", bySource["security/owasp"]["source"])
	assert.Equal(t, "1.0.0", bySource["security/owasp"]["version"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr personas search <keyword>")
	assert.Contains(t, help, "atcr personas test <name>")
}

// No community persona installed is the definitive installed: 0, and help[]
// leads with how to find one. A project copy (what `atcr init` writes under
// .atcr/personas) is listed but is not an install.
func TestPersonasAXI_ListNoneInstalled(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	require.NoError(t, os.MkdirAll(filepath.Join(".atcr", "personas"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "personas", "bruce.md"), []byte("# Bruce\n"), 0o644))

	code, stdout, stderr := mainPiped(t, "personas", "list")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 0, m["installed"])
	rows := axiItems(t, m)
	assert.Greater(t, len(rows), 0, "the built-ins are still listed")
	var sawProject bool
	for _, r := range rows {
		if r["name"] == "bruce" {
			sawProject = r["source"] == "project"
		}
	}
	assert.True(t, sawProject, "the project copy is listed with its source")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr personas search <keyword>", help[0])
}

// An empty roster (no tier yields a row) is count: 0 with a line on how to get
// personas, never a bare empty document.
func TestPersonasAXI_ListEmptyRoster(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	orig := personasListTiers
	personasListTiers = func(string, string) ([]personas.PersonaMeta, error) { return nil, nil }
	t.Cleanup(func() { personasListTiers = orig })

	code, stdout, stderr := mainPiped(t, "personas", "list")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr init", help[0])
}

// A tier walk error stays a stderr warning; stdout is still one document.
func TestPersonasAXI_ListWalkWarningOnStderr(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	orig := personasListTiers
	personasListTiers = func(string, string) ([]personas.PersonaMeta, error) {
		return []personas.PersonaMeta{{Name: "bruce", Source: "built-in"}}, errors.New("walk boom")
	}
	t.Cleanup(func() { personasListTiers = orig })

	code, stdout, stderr := mainPiped(t, "personas", "list")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stderr, "warning: walk boom")
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 1, m["count"])
}

func TestPersonasAXI_ListErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "list", "--detail", "bruce")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "--detail requires --scores")
}

func TestPersonasAXI_ListHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	installOwasp(t, withPersonasEnv(t, personasTestServer(t, map[string]string{})))

	want, err := execute(t, "personas", "list")
	require.NoError(t, err)
	code, stdout, stderr := mainPiped(t, "personas", "list", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, stdout, "--human is today's table byte for byte")
	assert.True(t, strings.HasPrefix(stdout, "NAME"))

	t.Setenv("ATCR_FORMAT", "text")
	code, textOut, stderr := mainPiped(t, "personas", "list")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, textOut)
}

func TestPersonasAXI_ListExplicitJSONWins(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	installOwasp(t, withPersonasEnv(t, personasTestServer(t, map[string]string{})))
	code, stdout, stderr := mainPiped(t, "personas", "list", "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var rows []personaJSON
	require.NoError(t, json.Unmarshal([]byte(stdout), &rows), "today's JSON array: %s", stdout)
	assert.NotEmpty(t, rows)
}

// --scores, --pairs and --detail keep their text form on the agent path.
func TestPersonasAXI_ListScoreModesKeepText(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	withPersonasScores(t, personasScoreData{rates: map[string]float64{}, path: "/x"}, nil, nil)
	origPairs := personasPairs
	personasPairs = func() (personasPairData, error) { return personasPairData{path: "/x"}, nil }
	t.Cleanup(func() { personasPairs = origPairs })
	origCases := personasExcludedCases
	personasExcludedCases = func() (map[string][]scorecard.ExcludedCase, error) { return nil, nil }
	t.Cleanup(func() { personasExcludedCases = origCases })

	for _, args := range [][]string{{"--scores"}, {"--pairs"}, {"--scores", "--detail", "bruce"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			human, err := execute(t, append([]string{"personas", "list"}, args...)...)
			require.NoError(t, err)
			code, stdout, stderr := mainPiped(t, append([]string{"personas", "list"}, args...)...)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assert.Equal(t, human, stdout, "the text form, unchanged on a pipe")
			assert.NotContains(t, stdout, "ok: true")
		})
	}
}

// --- search ---

func TestPersonasAXI_SearchPopulated(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{"/index.json": cmdStructuredIndexJSON}))

	code, stdout, stderr := mainPiped(t, "personas", "search", "--model", "deepseek")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "deepseek", m["model"], "the filter that ran is named")
	assert.NotContains(t, m, "keyword", "an unset filter is omitted")
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	assert.Equal(t, []string{"description", "model", "name", "provider", "version"}, rowKeys(rows[0]))
	assert.Equal(t, "amara", rows[0]["name"])
	assert.Equal(t, "openrouter", rows[0]["provider"])
	assert.Contains(t, helpLines(t, m), "atcr personas install <namespace/name>")
}

func TestPersonasAXI_SearchNoHits(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{"/index.json": cmdIndexJSON}))

	code, stdout, stderr := mainPiped(t, "personas", "search", "quantum")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "quantum", m["keyword"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr personas search --model <model>", help[0])
}

func TestPersonasAXI_SearchErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{"/index.json": cmdIndexJSON}))
	code, stdout, stderr := mainPiped(t, "personas", "search")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], searchGuardMsg)

	// A failed index fetch is a failure document too.
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, _ = mainPiped(t, "personas", "search", "security")
	assert.Equal(t, 1, code)
	errorDoc(t, stdout, 1)
}

func TestPersonasAXI_SearchHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{"/index.json": cmdIndexJSON}))
	for _, kw := range []string{"security", "quantum"} {
		want, err := execute(t, "personas", "search", kw)
		require.NoError(t, err)
		code, stdout, stderr := mainPiped(t, "personas", "search", kw, "--human")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Equal(t, want, stdout)
	}
}

// --- install ---

func TestPersonasAXI_InstallReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": cmdValidPersonaYAML}))

	code, stdout, stderr := mainPiped(t, "personas", "install", "security/owasp")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "security/owasp", m["name"])
	assert.Equal(t, "installed", m["status"])
	help := helpLines(t, m)
	assert.Contains(t, help, "atcr personas list")
	assert.Contains(t, help, "atcr personas test <name>")
	assert.FileExists(t, filepath.Join(dir, "security", "owasp.yaml"))
}

func TestPersonasAXI_InstallBundleRows(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := withPersonasEnv(t, personasTestServer(t, bundleDjangoRoutes()))
	installOwasp(t, dir)

	code, stdout, stderr := mainPiped(t, "personas", "install", "bundle/django")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "django", m["bundle"])
	assert.EqualValues(t, 4, m["count"])
	rows := axiItems(t, m)
	assert.Equal(t, []string{"name", "status"}, rowKeys(rows[0]))
	got := map[string]string{}
	for _, r := range rows {
		got[r["name"].(string)] = r["status"].(string)
	}
	assert.Equal(t, "already_present", got["security/owasp"])
	assert.Equal(t, "installed", got["security/secrets"])
}

// A member that fails to install is a failed row and ok: false; the per-member
// diagnostic and the summary error stay on stderr, and the exit code is 1.
func TestPersonasAXI_InstallBundleMemberFailure(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	routes := bundleDjangoRoutes()
	delete(routes, "/security/owasp.yaml")
	withPersonasEnv(t, personasTestServer(t, routes))

	code, stdout, stderr := mainPiped(t, "personas", "install", "bundle/django")
	assert.Equal(t, 1, code)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	got := map[string]string{}
	for _, r := range axiItems(t, m) {
		got[r["name"].(string)] = r["status"].(string)
	}
	assert.Equal(t, "failed", got["security/owasp"])
	assert.Contains(t, stderr, "failed to install security/owasp")
	assert.Contains(t, stderr, "1 of 4 bundle personas failed to install")
}

func TestPersonasAXI_InstallErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "install", "security/owasp")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	errorDoc(t, stdout, 1)

	code, stdout, _ = mainPiped(t, "personas", "install", "bundle/")
	assert.Equal(t, 2, code)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "bundle name is required")
}

func TestPersonasAXI_InstallHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": cmdValidPersonaYAML}))
	code, stdout, stderr := mainPiped(t, "personas", "install", "security/owasp", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "Installed persona \"security/owasp\"\n", stdout)
}

// --- remove ---

func TestPersonasAXI_RemoveReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	installOwasp(t, dir)

	code, stdout, stderr := mainPiped(t, "personas", "remove", "security/owasp")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "security/owasp", m["name"])
	assert.Equal(t, "removed", m["status"])
	assert.Contains(t, helpLines(t, m), "atcr personas list")
	assert.NoFileExists(t, filepath.Join(dir, "security", "owasp.yaml"))
}

func TestPersonasAXI_RemoveErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "remove", "bruce")
	assert.NotEqual(t, 0, code)
	assert.Empty(t, stderr)
	errorDoc(t, stdout, code)
}

func TestPersonasAXI_RemoveHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	installOwasp(t, withPersonasEnv(t, personasTestServer(t, map[string]string{})))
	code, stdout, stderr := mainPiped(t, "personas", "remove", "security/owasp", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "Removed persona \"security/owasp\"\n", stdout)
}

// --- test ---

func TestPersonasAXI_TestPass(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true, Passed: 3, Total: 3}})

	code, stdout, stderr := mainPiped(t, "personas", "test", "sasha")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "sasha", m["name"])
	assert.Equal(t, "pass", m["result"])
	assert.EqualValues(t, 3, m["passed"])
	assert.EqualValues(t, 3, m["total"])
	assert.Contains(t, helpLines(t, m), "atcr personas submit <name>")
}

// A failing fixture keeps its result document (ok: false, result: fail) and
// exits 1 with the error on stderr, not a second document.
func TestPersonasAXI_TestFail(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true, Passed: 2, Total: 3}})

	code, stdout, stderr := mainPiped(t, "personas", "test", "sasha")
	assert.Equal(t, 1, code)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	assert.Equal(t, "fail", m["result"])
	assert.EqualValues(t, 2, m["passed"])
	assert.EqualValues(t, 3, m["total"])
	assert.Contains(t, stderr, "fixture failed: 2/3 cases passed")
}

// No fixture and no cases are definitive states, not empty output.
func TestPersonasAXI_TestNoFixtureAndNoCases(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))

	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: false}})
	code, stdout, stderr := mainPiped(t, "personas", "test", "bruce")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "no_fixture", m["result"])
	assert.EqualValues(t, 0, m["total"])

	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true}})
	code, stdout, stderr = mainPiped(t, "personas", "test", "bruce")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, "no_cases", m["result"])
	assert.Contains(t, stderr, "WARN: no test cases defined")
}

func TestPersonasAXI_TestErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	withFixtureRunner(t, errSubmitFixtureRunner{err: errors.New("broken unit")})
	code, stdout, stderr := mainPiped(t, "personas", "test", "sasha")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 1)
	assert.Contains(t, doc["message"], "broken unit")
}

func TestPersonasAXI_TestHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true, Passed: 3, Total: 3}})
	code, stdout, stderr := mainPiped(t, "personas", "test", "sasha", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "PASS: sasha (3/3 cases)\n", stdout)
}

// --- submit ---

func withSubmitHappyPath(t *testing.T) {
	t.Helper()
	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true, Passed: 1, Total: 1}})
	withPersonasGitHub(t, stubGitHub{url: "https://github.com/samestrin/atcr/pull/42"})
	withPersonasDir(t, "sasha", "provider: anthropic\nmodel: claude-sonnet-4-6\nrole: reviewer\nversion: 1.0.0\n")
	withPersonasSubmissionsDir(t)
}

func TestPersonasAXI_SubmitReportsPRURL(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withSubmitHappyPath(t)

	code, stdout, stderr := mainPiped(t, "personas", "submit", "sasha")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "sasha", m["name"])
	assert.Equal(t, "https://github.com/samestrin/atcr/pull/42", m["pr_url"])
	assert.Contains(t, helpLines(t, m), "atcr personas list")
}

func TestPersonasAXI_SubmitErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withFixtureRunner(t, stubFixtureRunner{personas.FixtureOutcome{HasFixture: true, Passed: 1, Total: 1}})
	withPersonasGitHub(t, stubGitHub{err: errors.New("gh auth check failed: not logged in")})
	code, stdout, stderr := mainPiped(t, "personas", "submit", "sasha")
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 1)
	assert.Contains(t, doc["message"], "gh auth check failed")
	assert.NotContains(t, stdout, "pr_url")
}

func TestPersonasAXI_SubmitHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withSubmitHappyPath(t)
	code, stdout, stderr := mainPiped(t, "personas", "submit", "sasha", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "https://github.com/samestrin/atcr/pull/42\n", stdout)
}

// --- install and submit never read stdin ---

// failingReader fails the test on any read: the command must not consume stdin.
type failingReader struct{ t *testing.T }

func (r failingReader) Read([]byte) (int, error) {
	r.t.Errorf("the command read stdin")
	return 0, io.EOF
}

// withOSStdinSentinel replaces os.Stdin with a pipe holding a sentinel and
// returns a check that the sentinel is still unread, so a read through
// os.Stdin (not only cmd.InOrStdin) is caught too.
func withOSStdinSentinel(t *testing.T) func() {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.Write([]byte("sentinel"))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	orig := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = orig; _ = r.Close() })
	return func() {
		b, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "sentinel", string(b), "stdin was read")
	}
}

func TestPersonasAXI_InstallAndSubmitNeverReadStdin(t *testing.T) {
	for _, human := range []bool{false, true} {
		name := "axi"
		if human {
			name = "human"
		}
		t.Run("install/"+name, func(t *testing.T) {
			isolate(t)
			clearOutputModeEnv(t)
			withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": cmdValidPersonaYAML}))
			check := withOSStdinSentinel(t)
			args := []string{"personas", "install", "security/owasp"}
			if human {
				args = append(args, "--human")
			}
			code, _, stderr := execPipedWithStdin(t, failingReader{t}, args...)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			check()
		})
		t.Run("submit/"+name, func(t *testing.T) {
			isolate(t)
			clearOutputModeEnv(t)
			withSubmitHappyPath(t)
			check := withOSStdinSentinel(t)
			args := []string{"personas", "submit", "sasha"}
			if human {
				args = append(args, "--human")
			}
			code, _, stderr := execPipedWithStdin(t, failingReader{t}, args...)
			require.Equal(t, 0, code, "stderr: %s", stderr)
			check()
		})
	}
}

// --- upgrade ---

const owaspV110 = "provider: anthropic\nmodel: claude-sonnet-4-6\nrole: reviewer\nversion: \"1.1.0\"\n"

func TestPersonasAXI_UpgradeRows(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": owaspV110}))
	installOwasp(t, dir)

	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "security/owasp")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, false, m["dry_run"])
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	assert.Equal(t, []string{"from", "major_jump", "name", "status", "to"}, rowKeys(rows[0]))
	assert.Equal(t, "security/owasp", rows[0]["name"])
	assert.Equal(t, "upgraded", rows[0]["status"])
	assert.Equal(t, "1.0.0", rows[0]["from"])
	assert.Equal(t, "1.1.0", rows[0]["to"])
	assert.Equal(t, false, rows[0]["major_jump"])
	assert.Contains(t, helpLines(t, m), "atcr personas list")
	got, _ := os.ReadFile(filepath.Join(dir, "security", "owasp.yaml"))
	assert.Equal(t, owaspV110, string(got))

	// Re-running is a reported no-op.
	code, stdout, stderr = mainPiped(t, "personas", "upgrade", "security/owasp", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, true, m["dry_run"])
	assert.Equal(t, "up_to_date", axiItems(t, m)[0]["status"])
}

func TestPersonasAXI_UpgradeAllNoneInstalled(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "--all")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	help := helpLines(t, m)
	require.NotEmpty(t, help)
	assert.Equal(t, "atcr personas search <keyword>", help[0])
}

// A persona that fails to upgrade is a failed row and ok: false; the per-persona
// diagnostic stays on stderr and the exit code is unchanged.
func TestPersonasAXI_UpgradeFailureRow(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "security/owasp")
	assert.NotEqual(t, 0, code)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "failed", rows[0]["status"])
	assert.Contains(t, stderr, "failed to upgrade security/owasp")
}

func TestPersonasAXI_UpgradeErrorIsStructured(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	withPersonasEnv(t, personasTestServer(t, map[string]string{}))
	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "--all", "security/owasp")
	assert.Equal(t, 2, code)
	assert.Empty(t, stderr)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "cannot specify both")
}

func TestPersonasAXI_UpgradeHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	srv := personasTestServer(t, map[string]string{"/security/owasp.yaml": owaspV110})
	installOwasp(t, withPersonasEnv(t, srv))
	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "security/owasp", "--dry-run", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, "Would upgrade security/owasp: 1.0.0 → 1.1.0\n", stdout)

	code, stdout, stderr = mainPiped(t, "personas", "upgrade", "--all", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "security/owasp")
}

// TestPersonasAXI_OffTheGapList: T1 deletes its own axiPending entry.
func TestPersonasAXI_OffTheGapList(t *testing.T) {
	assert.NotContains(t, axiPending, "personas")
}

// A bound persona's rows carry the resolved-lock slugs: a dry run reports
// would_upgrade for the one whose lock would advance and unchanged for the one
// already on the newest slug, and writes nothing.
func TestPersonasAXI_UpgradeBoundSlugRows(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	cat := `{"data":[` +
		`{"id":"deepseek/deepseek-v4.0","canonical_slug":"deepseek/deepseek-v4.0","created":1700000000,"expiration_date":null},` +
		`{"id":"deepseek/deepseek-v4.1","canonical_slug":"deepseek/deepseek-v4.1","created":1780000000,"expiration_date":null}]}`
	srv := personasTestServer(t, map[string]string{"/models": cat})
	dir := withPersonasEnv(t, srv)
	t.Setenv("ATCR_CATALOG_URL", srv.URL)
	bound := func(model string) string {
		return "provider: openrouter\nmodel: " + model + "\nrole: reviewer\nbinding: deepseek@stable\nversion: \"1.0.0\"\n"
	}
	pa := filepath.Join(dir, "vendor", "aa.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(pa), 0o755))
	require.NoError(t, os.WriteFile(pa, []byte(bound("deepseek/deepseek-v4.0")), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor", "bb.yaml"), []byte(bound("deepseek/deepseek-v4.1")), 0o644))

	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "--all", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["dry_run"])
	got := map[string]map[string]any{}
	for _, r := range axiItems(t, m) {
		got[r["name"].(string)] = r
	}
	require.Contains(t, got, "vendor/aa")
	assert.Equal(t, "would_upgrade", got["vendor/aa"]["status"])
	assert.Equal(t, "deepseek/deepseek-v4.0", got["vendor/aa"]["from"])
	assert.Equal(t, "deepseek/deepseek-v4.1", got["vendor/aa"]["to"])
	require.Contains(t, got, "vendor/bb")
	assert.Equal(t, "unchanged", got["vendor/bb"]["status"])
	b, _ := os.ReadFile(pa)
	assert.Equal(t, bound("deepseek/deepseek-v4.0"), string(b), "a dry run writes nothing")

	code, stdout, stderr = mainPiped(t, "personas", "upgrade", "vendor/aa")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	row := axiItems(t, decodeAXI(t, stdout))[0]
	assert.Equal(t, "upgraded", row["status"])
	assert.Equal(t, "deepseek/deepseek-v4.1", row["to"])
}

// An unbound persona with a newer version on a dry run is would_upgrade, and
// nothing is written.
func TestPersonasAXI_UpgradeDryRunWouldUpgrade(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	dir := withPersonasEnv(t, personasTestServer(t, map[string]string{"/security/owasp.yaml": owaspV110}))
	installOwasp(t, dir)
	path := filepath.Join(dir, "security", "owasp.yaml")
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "security/owasp", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, true, m["dry_run"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "would_upgrade", rows[0]["status"])
	assert.Equal(t, "1.0.0", rows[0]["from"])
	assert.Equal(t, "1.1.0", rows[0]["to"])
	after, _ := os.ReadFile(path)
	assert.Equal(t, string(before), string(after), "a dry run writes nothing")
}

// A bound persona whose major bump has no passing fixture is blocked: the row
// says so (not upgraded), the lock is unchanged and the reason is on stderr.
func TestPersonasAXI_UpgradeBlockedMajorJump(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	cat := `{"data":[` +
		`{"id":"deepseek/deepseek-v4.0","canonical_slug":"deepseek/deepseek-v4.0","created":1700000000,"expiration_date":null},` +
		`{"id":"deepseek/deepseek-v5.0","canonical_slug":"deepseek/deepseek-v5.0","created":1780000000,"expiration_date":null}]}`
	srv := personasTestServer(t, map[string]string{"/models": cat})
	dir := withPersonasEnv(t, srv)
	t.Setenv("ATCR_CATALOG_URL", srv.URL)
	yaml := "provider: openrouter\nmodel: deepseek/deepseek-v4.0\nrole: reviewer\nbinding: deepseek@stable\nversion: \"1.0.0\"\n"
	path := filepath.Join(dir, "vendor", "aa.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(yaml), 0o644))

	code, stdout, stderr := mainPiped(t, "personas", "upgrade", "vendor/aa")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "blocked", rows[0]["status"])
	assert.Equal(t, "deepseek/deepseek-v4.0", rows[0]["from"])
	assert.Equal(t, "deepseek/deepseek-v5.0", rows[0]["to"])
	assert.Equal(t, true, rows[0]["major_jump"])
	assert.Contains(t, stderr, "blocked vendor/aa: major version jump")
	assert.Contains(t, stderr, "(lock unchanged)")
	got, _ := os.ReadFile(path)
	assert.Equal(t, yaml, string(got), "a blocked major jump leaves the lock unchanged")
}
