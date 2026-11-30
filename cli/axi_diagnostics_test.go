package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.2 T2: the diagnostics commands render one TOON result document on the
// agent path (a pipe), keep today's human output under --human / a terminal / a
// buffer, and an explicit --json still wins where the command has the flag. Exit
// codes are unchanged. Each test clears the output-mode environment first so the
// agent markers the suite may run under cannot flip the mode it asserts.

// axiItems pulls the items[] rows out of a decoded result as maps.
func axiItems(t *testing.T, m map[string]any) []map[string]any {
	t.Helper()
	raw, ok := m["items"].([]any)
	require.True(t, ok, "result has an items[] block: %#v", m)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		row, ok := r.(map[string]any)
		require.True(t, ok, "item row is an object: %#v", r)
		out = append(out, row)
	}
	return out
}

// --- config set -------------------------------------------------------------

func TestAXIConfigSet_Piped(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")

	code, stdout, stderr := execPiped(t, "config", "set", "telemetry", "false")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "telemetry", m["key"])
	assert.Equal(t, false, m["value"], "the value is the parsed boolean, not the raw spelling")
	assert.NotEmpty(t, m["help"], "a result carries help[] next steps")
	assert.NotContains(t, stdout, "in .atcr/config.yaml", "the human prose line is not printed in AXI mode")
}

func TestAXIConfigSet_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")

	// A buffer resolves to human output.
	out, code, _ := execConfig(t, "config", "set", "telemetry", "false")
	require.Equal(t, 0, code)
	assert.Equal(t, "set telemetry = false in .atcr/config.yaml\n", out)

	// --human on a pipe gives the same line.
	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")
	code, stdout, _ := execPiped(t, "config", "set", "telemetry", "false", "--human")
	require.Equal(t, 0, code)
	assert.Equal(t, "set telemetry = false in .atcr/config.yaml\n", stdout)
}

func TestAXIConfigSet_ExitCodeParity(t *testing.T) {
	// An unknown key is a usage error (exit 2) in both modes; under a pipe it is
	// the structured AXI error document, not the human prose.
	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")
	code, stdout, _ := mainPiped(t, "config", "set", "nope", "true")
	assert.Equal(t, 2, code)
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "unsupported config key")

	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")
	_, code, _ = execConfig(t, "config", "set", "nope", "true")
	assert.Equal(t, 2, code)
}

// --- config reset-install-id ------------------------------------------------

func TestAXIConfigResetInstallID_Piped(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "config", "reset-install-id")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.NotEmpty(t, m["help"])
	assert.NotContains(t, stdout, "install ID reset;", "the human prose line is not printed in AXI mode")
}

func TestAXIConfigResetInstallID_HumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	out, code, _ := execConfig(t, "config", "reset-install-id")
	require.Equal(t, 0, code)
	assert.Contains(t, out, "install ID reset;")

	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, _ := execPiped(t, "config", "reset-install-id", "--human")
	require.Equal(t, 0, code)
	assert.Contains(t, stdout, "install ID reset;")
}

// --- doctor -----------------------------------------------------------------

func TestAXIDoctor_PipedHealthy(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")

	code, stdout, stderr := execPiped(t, "doctor")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "bruce", rows[0]["name"])
	assert.Equal(t, "ok", rows[0]["status"])
	assert.Contains(t, rows[0], "latency_ms")
	// Minimal default fields only: the extra columns stay behind --json.
	assert.NotContains(t, rows[0], "provider")
	assert.NotContains(t, rows[0], "model")
	assert.NotContains(t, rows[0], "hint")
	assert.NotEmpty(t, m["help"])
	assert.NotContains(t, stdout, "AGENT", "the human table header is not printed in AXI mode")
}

func TestAXIDoctor_PipedFailingEndpoint(t *testing.T) {
	srv := echoProvider(t, http.StatusUnauthorized)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-bad")

	code, stdout, stderr := execPiped(t, "doctor")
	require.Equal(t, 1, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"], "a failing endpoint renders ok: false")
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "auth_failed", rows[0]["status"])
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr doctor --human", "a failing endpoint points at the human view for the fix")
}

func TestAXIDoctor_EmptyRosterIsDefinitive(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	// An empty roster: LoadProjectConfig refuses it (exit 2) before any probe.
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "config.yaml"), []byte("agents: []\n"), 0o644))

	code, stdout, _ := mainPiped(t, "doctor")
	require.Equal(t, 2, code, "an empty roster is a usage/config error, unchanged")
	doc := errorDoc(t, stdout, 2)
	assert.Contains(t, doc["message"], "no agents selected", "the empty state names the cause definitively")
}

func TestAXIDoctor_JSONUnchanged(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")

	// An explicit --json wins over the pipe default: the same JSON document.
	code, stdout, stderr := execPiped(t, "doctor", "--json")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(stdout), "{"), "doctor --json stays JSON: %q", stdout)
	assert.Contains(t, stdout, `"agent"`)
	assert.NotContains(t, stdout, "help[", "no TOON help block in --json mode")
}

func TestAXIDoctor_HumanUnchanged(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")

	out, err := execute(t, "doctor")
	require.NoError(t, err)
	assert.Contains(t, out, "AGENT", "the human table is unchanged")
	assert.Contains(t, out, "1 ok / 0 failed", "the stderr summary is unchanged")
}

// --- models check -----------------------------------------------------------

func TestAXIModelsCheck_DriftPiped(t *testing.T) {
	installDriftFixture(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models", "check")
	require.Equal(t, 1, code, "drift found is exit 1, unchanged; stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, false, m["ok"])
	assert.EqualValues(t, 3, m["checked"])
	assert.EqualValues(t, 3, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 3)
	byPersona := map[string]map[string]any{}
	for _, r := range rows {
		byPersona[r["persona"].(string)] = r
	}
	assert.Equal(t, "newer-member", byPersona["anthony"]["condition"])
	assert.Equal(t, "anthropic/claude-opus-4.8", byPersona["anthony"]["current_slug"])
	assert.Equal(t, "anthropic/claude-opus-5.0", byPersona["anthony"]["suggested_slug"])
	assert.Equal(t, "deprecation", byPersona["gene"]["condition"])
	assert.Equal(t, "missing", byPersona["milo"]["condition"])
	assert.NotEmpty(t, m["help"])
}

func TestAXIModelsCheck_CleanPiped(t *testing.T) {
	dir := withEmptyPersonasDir(t)
	withCatalogSnapshot(t, driftFixtureCatalog)
	// Lock anthony to the NEWEST member so there is no drift.
	writeCommunityPersona(t, dir, "anthony", "anthropic/claude-opus-5.0", "")
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models", "check")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["checked"])
	assert.EqualValues(t, 0, m["count"], "a clean check is the definitive no-drift empty state")
	assert.NotContains(t, m, "items")
	assert.NotEmpty(t, m["help"], "the empty state carries a help[] line")
}

func TestAXIModelsCheck_NoPersonasPiped(t *testing.T) {
	withEmptyPersonasDir(t)
	withCatalogSnapshot(t, driftFixtureCatalog)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models", "check")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["checked"])
	assert.EqualValues(t, 0, m["count"])
	help, _ := m["help"].([]any)
	assert.NotEmpty(t, help, "nothing-to-check names how to get data")
}

func TestAXIModelsCheck_JSONUnchanged(t *testing.T) {
	installDriftFixture(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models", "check", "--json")
	require.Equal(t, 1, code, "stderr: %s", stderr)
	assert.True(t, strings.HasPrefix(strings.TrimSpace(stdout), "["), "models check --json stays a JSON array: %q", stdout)
	assert.Contains(t, stdout, `"persona"`)
	assert.NotContains(t, stdout, "help[")
}

func TestAXIModelsCheck_HumanUnchanged(t *testing.T) {
	installDriftFixture(t)
	clearOutputModeEnv(t)
	out, err := execute(t, "models", "check")
	require.Error(t, err)
	assert.Equal(t, 1, exitCode(err))
	assert.Contains(t, out, "newer member", "the human drift line is unchanged")
}

// --- models refresh ---------------------------------------------------------

func TestAXIModelsRefresh_Piped(t *testing.T) {
	fakeCatalogServer(t, http.StatusOK, refreshCatalogBody)
	clearOutputModeEnv(t)
	out := filepath.Join(t.TempDir(), "catalog_snapshot.json")

	code, stdout, stderr := execPiped(t, "models", "refresh", "--output", out)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 3, m["wrote"])
	assert.Equal(t, out, m["output"])
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr models check")
	assert.NotContains(t, stdout, "Wrote ", "the human prose line is not printed in AXI mode")
}

func TestAXIModelsRefresh_HumanUnchanged(t *testing.T) {
	fakeCatalogServer(t, http.StatusOK, refreshCatalogBody)
	clearOutputModeEnv(t)
	out := filepath.Join(t.TempDir(), "catalog_snapshot.json")
	stdout, err := execute(t, "models", "refresh", "--output", out)
	require.NoError(t, err)
	assert.Contains(t, stdout, "Wrote 3 models to ")
	assert.Contains(t, stdout, out)
}

// --- models (bare listing) --------------------------------------------------

func TestAXIModelsBare_Piped(t *testing.T) {
	installDriftFixture(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 3, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 3)
	byName := map[string]map[string]any{}
	for _, r := range rows {
		byName[r["name"].(string)] = r
	}
	assert.Equal(t, "anthropic/claude-opus-4.8", byName["anthony"]["model"])
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr models check")
}

func TestAXIModelsBare_EmptyPiped(t *testing.T) {
	withEmptyPersonasDir(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	assert.NotEmpty(t, m["help"], "the empty listing names how to get data")
}

func TestAXIModelsBare_HumanStillHelp(t *testing.T) {
	withEmptyPersonasDir(t)
	clearOutputModeEnv(t)
	// A buffer resolves to human output: bare models still prints cobra help.
	out, err := execute(t, "models")
	require.NoError(t, err)
	assert.Contains(t, out, "check", "bare models human output is still help")
	assert.Contains(t, out, "refresh")
}

// --- trust ------------------------------------------------------------------

func TestAXITrust_ListPiped(t *testing.T) {
	setupTrustEnv(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "trust")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 1, m["count"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "team-llm", rows[0]["name"])
	assert.Equal(t, "untrusted", rows[0]["status"])
	assert.NotEmpty(t, m["help"])
	// No credential-bearing base_url or key value in the AXI rows.
	assert.NotContains(t, stdout, "https://llm.team.example/v1")
}

func TestAXITrust_AuthorizePiped(t *testing.T) {
	storePath := setupTrustEnv(t)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "trust", "team-llm")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "team-llm", rows[0]["name"])
	assert.Equal(t, "trusted", rows[0]["action"])
	assert.NotEmpty(t, m["help"])
	_, statErr := os.Stat(storePath)
	require.NoError(t, statErr, "the trust store is still written")
}

func TestAXITrust_EmptyPiped(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(t.TempDir()) // no .atcr/registry.yaml
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "trust")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["count"])
	assert.NotContains(t, m, "items")
	assert.NotEmpty(t, m["help"], "the empty state names how to get data")
}

func TestAXITrust_HumanUnchanged(t *testing.T) {
	setupTrustEnv(t)
	clearOutputModeEnv(t)
	out, err := execute(t, "trust")
	require.NoError(t, err)
	assert.Contains(t, out, "team-llm")
	assert.Contains(t, out, "UNTRUSTED", "the human table is unchanged")
	assert.Contains(t, out, "https://llm.team.example/v1", "the human table still shows the base_url")
}

// TestAXIDiagnostics_ExitCodesUnchanged is the cross-command parity guard: the
// pipe (AXI) path and the human path resolve the same exit code for the same
// scenario. It reuses the fixtures above for the failure/usage cases.
func TestAXIDiagnostics_ExitCodesUnchanged(t *testing.T) {
	// models check: drift is exit 1 in both modes.
	installDriftFixture(t)
	clearOutputModeEnv(t)
	code, _, _ := execPiped(t, "models", "check")
	assert.Equal(t, 1, code)
	_, err := execute(t, "models", "check")
	assert.Equal(t, 1, exitCode(err))

	// models check --json: still exit 1.
	code, _, _ = execPiped(t, "models", "check", "--json")
	assert.Equal(t, 1, code)

	// trust unknown provider: exit 2 in both modes.
	setupTrustEnv(t)
	clearOutputModeEnv(t)
	code, _, _ = execPiped(t, "trust", "no-such")
	assert.Equal(t, 2, code)
	_, err = execute(t, "trust", "no-such")
	assert.Equal(t, 2, exitCode(err))
}

// --- adversarial / error-path cases (self-review) ---------------------------

// TestAXIConfigSet_SecretShapedValueRedacted honors the refine advisory: a value
// that is not a boolean is a usage error whose message echoes the raw input, and
// that message must go through terminalErrorLine's redaction — no secret-shaped
// token reaches the AXI error document. (The success path echoes only the parsed
// boolean, so it can carry no secret at all.)
func TestAXIConfigSet_SecretShapedValueRedacted(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	writeAtcrConfig(t, "agents: [bruce]\n")
	code, stdout, _ := mainPiped(t, "config", "set", "telemetry", "sk-live-9f3a2b7c1d")
	require.Equal(t, 2, code)
	doc := errorDoc(t, stdout, 2)
	msg, _ := doc["message"].(string)
	assert.NotContains(t, msg, "sk-live-9f3a2b7c1d", "the raw secret-shaped value is redacted")
	assert.Contains(t, msg, "invalid value", "the diagnostic survives redaction")
}

// TestAXIDoctor_AgentsFilterSubset: the --agents filter narrows the AXI rows just
// as it narrows the human table; the rendering iterates the filtered report.
func TestAXIDoctor_AgentsFilterSubset(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
	home := os.Getenv("HOME")
	regYAML := "providers:\n  mock:\n    api_key_env: ATCR_DOCTOR_TEST_KEY\n    base_url: " + srv.URL + "/v1\n" +
		"agents:\n  bruce:\n    provider: mock\n    model: test-model\n  clara:\n    provider: mock\n    model: test-model\n"
	require.NoError(t, os.WriteFile(filepath.Join(home, ".config", "atcr", "registry.yaml"), []byte(regYAML), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(".atcr", "config.yaml"), []byte("agents:\n  - bruce\n  - clara\npayload_mode: blocks\n"), 0o644))

	code, stdout, stderr := execPiped(t, "doctor", "--agents", "bruce")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 1, m["count"], "the filter narrows the rows")
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "bruce", rows[0]["name"])
}

// TestAXIDoctor_UnknownAgentFilterIsUsageError: a bad --agents name is exit 2 in
// both modes; under a pipe it is the AXI error document.
func TestAXIDoctor_UnknownAgentFilterIsUsageError(t *testing.T) {
	srv := echoProvider(t, 0)
	setupDoctorEnv(t, srv.URL)
	clearOutputModeEnv(t)
	t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
	code, stdout, _ := mainPiped(t, "doctor", "--agents", "nosuch")
	require.Equal(t, 2, code)
	errorDoc(t, stdout, 2)
}

// TestAXIModelsBare_PerPersonaReadFailureExcluded: a corrupt lock is surfaced on
// stderr and excluded from the listing, never aborting it (mirrors models check).
func TestAXIModelsBare_PerPersonaReadFailureExcluded(t *testing.T) {
	dir := installDriftFixture(t)
	clearOutputModeEnv(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gene.yaml"), []byte("::: not yaml :::\n"), 0o644))

	code, stdout, stderr := execPiped(t, "models")
	require.Equal(t, 0, code, "a per-persona read failure does not abort the listing")
	m := decodeAXI(t, stdout)
	assert.EqualValues(t, 2, m["count"], "the corrupt lock is excluded, the rest listed")
	assert.Contains(t, stderr, "gene", "the read failure is surfaced on stderr")
}

// TestAXITrust_AuthorizeSaveFailureNoPartialPayload: when the trust store cannot
// be written, the AXI path returns the error before emitting any result, so the
// agent gets the structured error document — never a receipt claiming a write
// that was rolled back.
func TestAXITrust_AuthorizeSaveFailureNoPartialPayload(t *testing.T) {
	storePath := setupTrustEnv(t)
	clearOutputModeEnv(t)
	// A directory at the store path makes Save's rename fail.
	require.NoError(t, os.MkdirAll(storePath, 0o755))

	code, stdout, _ := mainPiped(t, "trust", "team-llm")
	require.Equal(t, 2, code)
	doc := errorDoc(t, stdout, 2)
	assert.NotContains(t, stdout, "ok: true", "no success receipt precedes the error")
	assert.NotContains(t, doc, "items", "no partial result payload")
}

// TestAXIDiagnostics_HumanFlagOnPipe: an explicit --human on a pipe restores
// today's human output for every diagnostics command (AC2).
func TestAXIDiagnostics_HumanFlagOnPipe(t *testing.T) {
	t.Run("doctor", func(t *testing.T) {
		srv := echoProvider(t, 0)
		setupDoctorEnv(t, srv.URL)
		clearOutputModeEnv(t)
		t.Setenv("ATCR_DOCTOR_TEST_KEY", "sk-test")
		code, stdout, _ := execPiped(t, "doctor", "--human")
		require.Equal(t, 0, code)
		assert.Contains(t, stdout, "AGENT", "the human table")
		assert.NotContains(t, stdout, "ok: true")
	})
	t.Run("models check", func(t *testing.T) {
		installDriftFixture(t)
		clearOutputModeEnv(t)
		code, stdout, _ := execPiped(t, "models", "check", "--human")
		require.Equal(t, 1, code)
		assert.Contains(t, stdout, "newer member", "the human drift line")
	})
	t.Run("models bare", func(t *testing.T) {
		withEmptyPersonasDir(t)
		clearOutputModeEnv(t)
		code, stdout, _ := execPiped(t, "models", "--human")
		require.Equal(t, 0, code)
		assert.Contains(t, stdout, "Available Commands", "bare models --human is still cobra help")
	})
	t.Run("trust", func(t *testing.T) {
		setupTrustEnv(t)
		clearOutputModeEnv(t)
		code, stdout, _ := execPiped(t, "trust", "--human")
		require.Equal(t, 0, code)
		assert.Contains(t, stdout, "UNTRUSTED", "the human table")
	})
	t.Run("models refresh", func(t *testing.T) {
		fakeCatalogServer(t, http.StatusOK, refreshCatalogBody)
		clearOutputModeEnv(t)
		out := filepath.Join(t.TempDir(), "catalog_snapshot.json")
		code, stdout, _ := execPiped(t, "models", "refresh", "--output", out, "--human")
		require.Equal(t, 0, code)
		assert.Contains(t, stdout, "Wrote 3 models to ")
	})
}

// TestAXITrust_AlreadyTrusted: re-authorizing a trusted provider reports the
// already_trusted action, not a second write (the other side of the authorize
// branch).
func TestAXITrust_AlreadyTrusted(t *testing.T) {
	setupTrustEnv(t)
	clearOutputModeEnv(t)
	code, _, stderr := execPiped(t, "trust", "team-llm")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	code, stdout, stderr := execPiped(t, "trust", "team-llm")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "already_trusted", rows[0]["action"])
}

// TestAXITrust_ListTrustedAfterAuthorize: the listing reflects a provider that
// has been trusted (the other side of the list status branch).
func TestAXITrust_ListTrustedAfterAuthorize(t *testing.T) {
	setupTrustEnv(t)
	clearOutputModeEnv(t)
	code, _, stderr := execPiped(t, "trust", "team-llm")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	code, stdout, stderr := execPiped(t, "trust")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	rows := axiItems(t, m)
	require.Len(t, rows, 1)
	assert.Equal(t, "trusted", rows[0]["status"])
}

// TestAXIModelsCheck_FilterNoMatchPiped: a name filter matching no community
// persona is the distinct empty state (checked 0), with its own help[] line.
func TestAXIModelsCheck_FilterNoMatchPiped(t *testing.T) {
	withEmptyPersonasDir(t)
	withCatalogSnapshot(t, driftFixtureCatalog)
	clearOutputModeEnv(t)

	code, stdout, stderr := execPiped(t, "models", "check", "nonexistent")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.EqualValues(t, 0, m["checked"])
	assert.EqualValues(t, 0, m["count"])
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr personas list", "a no-match filter points at the listing")
}
