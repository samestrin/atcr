package cli

import (
	"bytes"
	"crypto/sha256"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/atomicfs"
	commpersonas "github.com/samestrin/atcr/internal/personas"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/personas"
)

var personaNames = []string{"bruce", "greta", "kai", "mira", "dax", "sasha", "penny", "ingrid", "otto"}

// initDir runs a fresh init into dir, failing the test on error.
func initDir(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, runInit(dir, false, &bytes.Buffer{}, &bytes.Buffer{}))
}

func TestInit_FreshDirectory(t *testing.T) {
	dir := t.TempDir()
	out := &bytes.Buffer{}
	require.NoError(t, runInit(dir, false, out, &bytes.Buffer{}))

	// Config exists, parses strictly, and carries the documented defaults.
	cfg, err := registry.LoadProjectConfig(filepath.Join(dir, ".atcr", "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, personaNames, cfg.Agents, "default roster lists all nine personas")
	assert.Equal(t, "blocks", cfg.PayloadMode)
	require.NotNil(t, cfg.TimeoutSecs)
	assert.Equal(t, 600, *cfg.TimeoutSecs)
	assert.Equal(t, "HIGH", cfg.FailOn)
	require.NotNil(t, cfg.MaxParallel, "template must carry max_parallel so the knob is visible")
	assert.Equal(t, registry.DefaultMaxParallel, *cfg.MaxParallel)

	// Nine persona files plus the base template.
	for _, name := range append([]string{"_base"}, personaNames...) {
		path := filepath.Join(dir, ".atcr", "personas", name+".md")
		assert.FileExists(t, path)
	}

	// Success message lists created files.
	for _, want := range []string{"config.yaml", "bruce.md", "_base.md"} {
		assert.Contains(t, out.String(), want)
	}
}

// TestInit_WritesGitignore: `atcr init` drops a .atcr/.gitignore so the runtime
// outputs atcr writes under .atcr/ (the diff cache, up to cache_max_bytes,
// reviewer outputs, and the finding-history ledger) are ignored by git out of the
// box — even for end users who never manually ignore .atcr/. The editable
// config.yaml and personas/ alongside it stay tracked.
//
// history/ matters beyond tidiness: internal/history.Append creates its shards
// 0600/0700 on the stated premise that the ledger is local, uncommitted state. A
// committed ledger defeats that — a fresh clone recreates the shards at 0644/0755
// because git carries no mode beyond +x — so the ignore is what makes the
// permission tightening hold for a real user.
func TestInit_WritesGitignore(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)

	data, err := os.ReadFile(filepath.Join(dir, ".atcr", ".gitignore"))
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, "cache/", "the diff cache dir must be ignored")
	assert.Contains(t, content, "reviews/", "the reviews dir must be ignored")
	assert.Contains(t, content, "history/", "the trend ledger must be ignored — Append's 0600/0700 modes assume it is never committed")
	assert.Contains(t, strings.Split(content, "\n"), "latest", "the .atcr/latest pointer is a runtime output too")
}

func TestInit_FilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := t.TempDir()
	initDir(t, dir)

	dirInfo, err := os.Stat(filepath.Join(dir, ".atcr", "personas"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), dirInfo.Mode().Perm(), "directories use 0755")

	fileInfo, err := os.Stat(filepath.Join(dir, ".atcr", "config.yaml"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fileInfo.Mode().Perm(), "files use 0644")
}

func TestInit_PersonaContent(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)

	for _, name := range append([]string{"_base"}, personaNames...) {
		data, err := os.ReadFile(filepath.Join(dir, ".atcr", "personas", name+".md"))
		require.NoError(t, err)
		content := string(data)
		for _, header := range []string{"## Role", "## Focus", "## Severity Rubric", "## Output Format"} {
			assert.Contains(t, content, header, "%s.md must contain %s", name, header)
		}
		assert.Contains(t, content, "{{.Payload}}", "%s.md must reference the payload placeholder", name)
		assert.Contains(t, content, "{{.AgentName}}", "%s.md must reference the agent-name placeholder", name)
	}
}

func TestInit_AlreadyExists(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)

	// Tamper with a persona so we can prove nothing is modified.
	brucePath := filepath.Join(dir, ".atcr", "personas", "bruce.md")
	require.NoError(t, os.WriteFile(brucePath, []byte("EDITED"), 0o644))

	err := runInit(dir, false, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "existing files would be overwritten: .atcr/config.yaml")
	assert.Contains(t, err.Error(), "--force")

	data, err := os.ReadFile(brucePath)
	require.NoError(t, err)
	assert.Equal(t, "EDITED", string(data), "existing files must not be modified without --force")
}

func TestInit_GuardCoversPersonasWithoutConfig(t *testing.T) {
	// Customized personas must survive even when config.yaml is missing
	// (e.g. deleted, or a previous init failed midway).
	dir := t.TempDir()
	initDir(t, dir)
	require.NoError(t, os.Remove(filepath.Join(dir, ".atcr", "config.yaml")))

	brucePath := filepath.Join(dir, ".atcr", "personas", "bruce.md")
	require.NoError(t, os.WriteFile(brucePath, []byte("CUSTOMIZED"), 0o644))

	err := runInit(dir, false, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err, "existing persona files must trigger the overwrite guard")
	assert.Contains(t, err.Error(), "bruce.md", "error should name the actual existing file")
	assert.NotContains(t, err.Error(), "config already exists at .atcr/config.yaml", "error must not falsely claim config.yaml exists")

	data, err := os.ReadFile(brucePath)
	require.NoError(t, err)
	assert.Equal(t, "CUSTOMIZED", string(data))
}

// TestInit_Force_PreservesEditedPersonas covers AC 01-05 Scenario 1 (LOCKED via
// Phase 3 Clarification Q1): `atcr init --force` regenerates config.yaml but must
// NEVER overwrite an existing persona file. --force only bypasses the top-level
// "config already exists" gate.
func TestInit_Force_PreservesEditedPersonas(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)

	brucePath := filepath.Join(dir, ".atcr", "personas", "bruce.md")
	require.NoError(t, os.WriteFile(brucePath, []byte("EDITED"), 0o644))

	require.NoError(t, runInit(dir, true, &bytes.Buffer{}, &bytes.Buffer{}))

	data, err := os.ReadFile(brucePath)
	require.NoError(t, err)
	assert.Equal(t, "EDITED", string(data), "--force must NOT overwrite an existing persona file")
	// Non-persona targets are still regenerated under --force.
	assert.FileExists(t, filepath.Join(dir, ".atcr", "config.yaml"))
}

// TestInit_ForcePreservesExistingSymlinkPersona: an existing persona that is a
// symlink is preserved (skipped) under --force — never written through — so an
// external target is untouched (the security invariant) and the user's file
// stays as-is (the preservation invariant).
func TestInit_ForcePreservesExistingSymlinkPersona(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	dir := t.TempDir()
	initDir(t, dir)

	// Replace a persona with a symlink to an external file.
	external := filepath.Join(t.TempDir(), "external.md")
	require.NoError(t, os.WriteFile(external, []byte("EXTERNAL"), 0o644))
	brucePath := filepath.Join(dir, ".atcr", "personas", "bruce.md")
	require.NoError(t, os.Remove(brucePath))
	require.NoError(t, os.Symlink(external, brucePath))

	require.NoError(t, runInit(dir, true, &bytes.Buffer{}, &bytes.Buffer{}))

	data, err := os.ReadFile(external)
	require.NoError(t, err)
	assert.Equal(t, "EXTERNAL", string(data), "symlink target must never be written through")

	info, err := os.Lstat(brucePath)
	require.NoError(t, err)
	assert.NotZero(t, info.Mode()&os.ModeSymlink, "existing persona (a symlink) is preserved, not overwritten")
}

// TestInit_WritesPersonaStamp: a fresh init leaves .atcr/personas/.stamp.json
// with one entry per persona file it wrote (_base.md included), each the sha256
// of the content on disk (Epic 35.16.16 T2).
func TestInit_WritesPersonaStamp(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)

	pdir := filepath.Join(dir, ".atcr", "personas")
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok, "fresh init must leave a readable stamp")

	want := map[string]string{}
	for _, name := range append([]string{"_base"}, personas.Names()...) {
		data, err := os.ReadFile(filepath.Join(pdir, name+".md"))
		require.NoError(t, err)
		want[name+".md"] = registry.HashPersonaContent(data)
	}
	assert.Equal(t, want, stamp.Files, "stamp must hold exactly the files written, hashed by their content")

	info, err := os.Stat(registry.PersonaStampPath(pdir))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
}

// TestInit_ForceKeepsStampEntriesOfPreservedFiles: a --force re-run keeps the
// earlier entry of every persona file it preserved (even one edited since) and
// records only the file it actually wrote.
func TestInit_ForceKeepsStampEntriesOfPreservedFiles(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")

	earlier, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	// Earlier entries the re-run must not touch: a sentinel hash for bruce.md,
	// whose file is then hand-edited, and an entry for a file init never writes.
	earlier.Files["bruce.md"] = "earlier-bruce"
	earlier.Files["legacy.md"] = "earlier-legacy"
	// A deleted persona file is written again, so its entry is re-recorded.
	earlier.Files["greta.md"] = "earlier-greta"
	require.NoError(t, registry.WritePersonaStamp(pdir, earlier))
	require.NoError(t, os.WriteFile(filepath.Join(pdir, "bruce.md"), []byte("EDITED"), 0o644))
	require.NoError(t, os.Remove(filepath.Join(pdir, "greta.md")))

	require.NoError(t, runInit(dir, true, &bytes.Buffer{}, &bytes.Buffer{}))

	after, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	greta, err := personas.Get("greta")
	require.NoError(t, err)
	want := map[string]string{}
	for k, v := range earlier.Files {
		want[k] = v
	}
	want["greta.md"] = registry.HashPersonaContent([]byte(greta))
	assert.Equal(t, want, after.Files, "only the rewritten greta.md entry may change")
}

// TestInit_ForceNeverRetroStampsPreservedFiles: a workspace initialized before
// the stamp existed gets no stamp from a --force re-run that preserves every
// persona file, and only the rewritten file's entry when it writes one.
func TestInit_ForceNeverRetroStampsPreservedFiles(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	require.NoError(t, os.Remove(registry.PersonaStampPath(pdir)))

	require.NoError(t, runInit(dir, true, &bytes.Buffer{}, &bytes.Buffer{}))
	assert.NoFileExists(t, registry.PersonaStampPath(pdir), "preserved files must not be retro-stamped")

	require.NoError(t, os.Remove(filepath.Join(pdir, "kai.md")))
	require.NoError(t, runInit(dir, true, &bytes.Buffer{}, &bytes.Buffer{}))
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	kai, err := personas.Get("kai")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"kai.md": registry.HashPersonaContent([]byte(kai))}, stamp.Files)
}

func TestInit_ReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("requires POSIX permissions and non-root user")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	err := runInit(dir, false, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot create .atcr/")
}

func TestInit_CommandWiring(t *testing.T) {
	// `atcr init` must run against the working directory; the test only
	// verifies the flag plumbing by running in a temp cwd. The command also
	// fetch-and-pins community personas, so point it at a mock registry and a
	// throwaway pin dir to keep the test network-free.
	dir := t.TempDir()
	t.Chdir(dir)

	index := `[{"name":"bruce","version":"1.0.0","description":"d","path":"bruce.yaml"}]`
	srv := unitServer(t, index, map[string]string{"/bruce.yaml": communityUnitYAML})
	t.Setenv("ATCR_PERSONAS_URL", srv.URL)
	pinDir := t.TempDir()
	oldDir := personasDir
	personasDir = func() (string, error) { return pinDir, nil }
	t.Cleanup(func() { personasDir = oldDir })

	_, err := execute(t, "init")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, ".atcr", "config.yaml"))

	_, err = execute(t, "init")
	require.Error(t, err, "second init without --force must fail")

	_, err = execute(t, "init", "--force")
	require.NoError(t, err)
}

// --- AC 01-03: --offline flag fallback --------------------------------------

// failingHTTPClient fails the test if any HTTP request is attempted. It proves a
// code path (the --offline fallback) makes zero network calls.
type failingHTTPClient struct{ t *testing.T }

func (c failingHTTPClient) Do(*http.Request) (*http.Response, error) {
	c.t.Helper()
	c.t.Fatal("unexpected network call: the offline path must make zero network calls")
	return nil, nil
}

// TestInit_OfflineFlag_Registered: `atcr init` exposes an --offline flag.
func TestInit_OfflineFlag_Registered(t *testing.T) {
	require.NotNil(t, newInitCmd().Flags().Lookup("offline"), "--offline registered on init")
}

// TestInit_Offline_ZeroNetworkFallsBackToBuiltins covers AC 01-03: `atcr init
// --offline` skips the community fetch entirely (zero network) and still writes
// the embedded built-in scaffold.
func TestInit_Offline_ZeroNetworkFallsBackToBuiltins(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	oldClient := personasClient
	personasClient = failingHTTPClient{t}
	t.Cleanup(func() { personasClient = oldClient })

	_, err := execute(t, "init", "--offline")
	require.NoError(t, err)
	assert.FileExists(t, filepath.Join(dir, ".atcr", "config.yaml"))
	assert.FileExists(t, filepath.Join(dir, ".atcr", "personas", "bruce.md"),
		"embedded built-in personas still scaffolded offline")
}

// TestInit_PrintsRegistryNextStep: plain `atcr init` writes only .atcr/, so it
// points the user at the registry it did not write.
func TestInit_PrintsRegistryNextStep(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	oldClient := personasClient
	personasClient = failingHTTPClient{t}
	t.Cleanup(func() { personasClient = oldClient })

	out, err := execute(t, "init", "--offline")
	require.NoError(t, err)
	assert.Contains(t, out, "Next: define providers and agents in ~/.config/atcr/registry.yaml")
}

// --- AC 01-02: init/quickstart fetch-and-pin --------------------------------

// unitServer serves a mock community registry: index.json plus the per-path
// bodies given (persona .yaml / .md). Anything else 404s.
func unitServer(t *testing.T, index string, files map[string]string) *httptest.Server {
	t.Helper()
	routes := map[string]string{"/index.json": index}
	for p, body := range files {
		routes[p] = body
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := routes[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const communityUnitYAML = `provider: anthropic
model: claude-sonnet-4-6
role: reviewer
language:
  - go
version: "1.2.0"
description: "OWASP Top-10 security reviewer"
`

const communityUnitMD = "# Security Reviewer\nReview the diff for OWASP Top-10 issues.\n"

// TestInstallCommunityPersonas_FetchAndPin covers AC 01-02 Scenario 1: a roster
// persona present in the community index installs as a co-located unit
// (<name>.yaml + <name>.md) into the community pin dir, pinned to the fetched
// YAML's version and labeled community by `personas list`.
func TestInstallCommunityPersonas_FetchAndPin(t *testing.T) {
	index := `[{"name":"owasp","version":"1.2.0","description":"sec","path":"owasp.yaml","provider":"anthropic","model":"claude-sonnet-4-6"}]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/owasp.md":   communityUnitMD,
	})
	dest := t.TempDir()
	out := &bytes.Buffer{}

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp"}, out, &bytes.Buffer{}))

	assert.FileExists(t, filepath.Join(dest, "owasp.yaml"))
	assert.FileExists(t, filepath.Join(dest, "owasp.md"))

	metas, err := commpersonas.List(dest)
	require.NoError(t, err)
	var found bool
	for _, m := range metas {
		if m.Name == "owasp" {
			found = true
			assert.Equal(t, "1.2.0", m.Version, "pin is the fetched YAML version")
			assert.Equal(t, "community", m.Source)
		}
	}
	assert.True(t, found, "owasp is listed as a community persona")
	assert.Contains(t, out.String(), "owasp", "install progress reported per persona")
}

// TestInstallCommunityPersonas_EmptyIndexErrors covers AC 01-02 Scenario 5: an
// empty index is a hard, non-silent error and nothing is written.
func TestInstallCommunityPersonas_EmptyIndexErrors(t *testing.T) {
	srv := unitServer(t, "[]", nil)
	dest := t.TempDir()

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)

	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "no persona files written when the index is empty")
}

// TestInstallCommunityPersonas_FetchErrorHintsForceOffline covers the recovery
// guidance after a failed community fetch: the hint must mention --force because
// the scaffold has already been persisted and a plain retry would trip the
// exists-gate.
func TestInstallCommunityPersonas_FetchErrorHintsForceOffline(t *testing.T) {
	dest := t.TempDir()

	err := installCommunityPersonas(http.DefaultClient, "http://localhost:1", dest, []string{"owasp"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--force --offline", "recovery hint must include --force since scaffold is already persisted")
}

// TestInstallCommunityPersonas_MissingRosterSkipsWithWarning covers AC 01-02
// Edge Case 1: a roster persona the index does not advertise is skipped with a
// warning; present ones still install and the call succeeds (exit 0).
func TestInstallCommunityPersonas_MissingRosterSkipsWithWarning(t *testing.T) {
	index := `[{"name":"owasp","version":"1.2.0","description":"sec","path":"owasp.yaml"}]`
	srv := unitServer(t, index, map[string]string{"/owasp.yaml": communityUnitYAML})
	dest := t.TempDir()
	errOut := &bytes.Buffer{}

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp", "penny"}, &bytes.Buffer{}, errOut)
	require.NoError(t, err, "a missing roster persona is skip-with-warning, not a hard failure")

	assert.FileExists(t, filepath.Join(dest, "owasp.yaml"))
	assert.NoFileExists(t, filepath.Join(dest, "penny.yaml"),
		"the genuinely-absent roster persona is not written to disk")
	assert.Contains(t, errOut.String(), "penny", "the skipped persona is named in the warning")
}

// TestInstallCommunityPersonas_SkipsExistingUnit covers AC 01-05: the
// fetch-and-pin path never overwrites an existing on-disk persona; a missing one
// still installs alongside it.
func TestInstallCommunityPersonas_SkipsExistingUnit(t *testing.T) {
	index := `[
	  {"name":"owasp","version":"1.2.0","description":"d","path":"owasp.yaml"},
	  {"name":"sans","version":"1.0.0","description":"d","path":"sans.yaml"}
	]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/sans.yaml":  communityUnitYAML,
	})
	dest := t.TempDir()
	// A hand-edited persona already on disk must survive untouched.
	require.NoError(t, os.WriteFile(filepath.Join(dest, "owasp.yaml"), []byte("HANDEDITED"), 0o644))

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp", "sans"}, &bytes.Buffer{}, &bytes.Buffer{}))

	got, err := os.ReadFile(filepath.Join(dest, "owasp.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "HANDEDITED", string(got), "existing persona not overwritten by fetch-and-pin")
	assert.FileExists(t, filepath.Join(dest, "sans.yaml"), "missing persona still installed alongside")
}

// TestInstallCommunityPersonas_SkipsLoneExistingMD: a hand-edited <name>.md with
// no sibling .yaml is still treated as "already installed" and left untouched —
// the fetch-and-pin path never clobbers user prompt content.
func TestInstallCommunityPersonas_SkipsLoneExistingMD(t *testing.T) {
	index := `[{"name":"owasp","version":"1.2.0","description":"d","path":"owasp.yaml"}]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/owasp.md":   communityUnitMD,
	})
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "owasp.md"), []byte("HANDEDITED PROMPT"), 0o644))

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp"}, &bytes.Buffer{}, &bytes.Buffer{}))

	got, err := os.ReadFile(filepath.Join(dest, "owasp.md"))
	require.NoError(t, err)
	assert.Equal(t, "HANDEDITED PROMPT", string(got), "lone hand-edited .md not overwritten")
	assert.NoFileExists(t, filepath.Join(dest, "owasp.yaml"), "install skipped entirely for an existing unit")
}

// --- AC 01-04: fetch-failure error handling ---------------------------------

// statusServer serves the given path→body map (HTTP 200), path→status overrides
// with the given status code and no body, and 404 for anything else.
func statusServer(t *testing.T, bodies map[string]string, statuses map[string]int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code, ok := statuses[r.URL.Path]; ok {
			w.WriteHeader(code)
			return
		}
		if body, ok := bodies[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestInstallCommunityPersonas_FetchFailure_SuggestsOffline covers AC 01-04
// Error Scenario 2: a non-2xx index fetch aborts with a descriptive error that
// names the failure and suggests --offline — never a silent fallback.
func TestInstallCommunityPersonas_FetchFailure_SuggestsOffline(t *testing.T) {
	srv := statusServer(t, nil, map[string]int{"/index.json": 500})
	dest := t.TempDir()

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"owasp"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--offline", "error guides the user to the offline fallback")

	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "no persona files written on fetch failure")
}

// TestInstallCommunityPersonas_MidRosterFailure_RollsBack covers AC 01-04 Edge
// Case 1: when a persona fails mid-roster, the whole roster install is rolled
// back — no partial persona files remain on disk.
func TestInstallCommunityPersonas_MidRosterFailure_RollsBack(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"b","version":"1.0.0","description":"d","path":"b.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	srv := statusServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/b.yaml":     communityUnitYAML,
		},
		map[string]int{"/c.yaml": 500},
	)
	dest := t.TempDir()

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"a", "b", "c"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "c", "the failing persona is named")

	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "personas installed before the failure are rolled back (all-or-nothing)")
}

// plantingServer serves bodies like statusServer and fails failPath with HTTP
// 500, but first runs plant from the server goroutine. That stands in for
// another process writing into the personas dir while the roster install is
// still in flight: after the guard check for the failing persona, before the
// rollback. plant runs off the test goroutine, so it must use assert, not
// require (t.FailNow is only valid on the test goroutine).
func plantingServer(t *testing.T, bodies map[string]string, failPath string, plant func()) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == failPath {
			plant()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if body, ok := bodies[r.URL.Path]; ok {
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestInstallCommunityPersonas_RollbackSparesFileAtFailingPersonaPath covers
// epic 47.0 T2 / AC2: a file another process creates at a later persona's path
// after its guard check and before the roster failure survives the rollback,
// while the files this run wrote for the earlier personas are removed.
func TestInstallCommunityPersonas_RollbackSparesFileAtFailingPersonaPath(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"b","version":"1.0.0","description":"d","path":"b.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	dest := t.TempDir()
	cYAML := filepath.Join(dest, "c.yaml")
	cMD := filepath.Join(dest, "c.md")
	srv := plantingServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/a.md":       communityUnitMD,
			"/b.yaml":     communityUnitYAML,
		},
		"/c.yaml",
		func() {
			assert.NoError(t, os.WriteFile(cYAML, []byte("FOREIGN YAML"), 0o644))
			assert.NoError(t, os.WriteFile(cMD, []byte("FOREIGN MD"), 0o644))
		},
	)

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"a", "b", "c"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to install community persona "c"`)

	for path, want := range map[string]string{cYAML: "FOREIGN YAML", cMD: "FOREIGN MD"} {
		got, rerr := os.ReadFile(path)
		require.NoError(t, rerr, "a file this run never wrote survives the rollback: %s", path)
		assert.Equal(t, want, string(got))
	}
	for _, name := range []string{"a.yaml", "a.md", "b.yaml"} {
		assert.NoFileExists(t, filepath.Join(dest, name), "a file this run wrote is rolled back")
	}
}

// TestInstallCommunityPersonas_RollbackSparesReplacedFiles covers the identity
// check on paths this run did write: a path whose file another process has since
// replaced (new inode) or rewritten in place (new mtime), or a path this run
// never wrote at all (b is binding-only, so b.md was never created), is not
// removed by the rollback. Only b.yaml, still the file this run wrote, goes.
func TestInstallCommunityPersonas_RollbackSparesReplacedFiles(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"b","version":"1.0.0","description":"d","path":"b.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	dest := t.TempDir()
	aYAML := filepath.Join(dest, "a.yaml")
	aMD := filepath.Join(dest, "a.md")
	bMD := filepath.Join(dest, "b.md")
	srv := plantingServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/a.md":       communityUnitMD,
			"/b.yaml":     communityUnitYAML,
		},
		"/c.yaml",
		func() {
			// Replace a.yaml with a new file (new inode).
			tmp := filepath.Join(dest, "a.yaml.foreign")
			assert.NoError(t, os.WriteFile(tmp, []byte("FOREIGN A YAML"), 0o644))
			assert.NoError(t, os.Rename(tmp, aYAML))
			// Rewrite a.md in place (same inode) with a different mtime.
			if f, err := os.OpenFile(aMD, os.O_WRONLY|os.O_TRUNC, 0); assert.NoError(t, err) {
				_, err = f.WriteString("FOREIGN A MD")
				assert.NoError(t, err)
				assert.NoError(t, f.Close())
			}
			old := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
			assert.NoError(t, os.Chtimes(aMD, old, old))
			// Create b.md, which this run never wrote.
			assert.NoError(t, os.WriteFile(bMD, []byte("FOREIGN B MD"), 0o644))
		},
	)

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"a", "b", "c"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)

	for path, want := range map[string]string{aYAML: "FOREIGN A YAML", aMD: "FOREIGN A MD", bMD: "FOREIGN B MD"} {
		got, rerr := os.ReadFile(path)
		require.NoError(t, rerr, "a file whose identity changed survives the rollback: %s", path)
		assert.Equal(t, want, string(got))
	}
	assert.NoFileExists(t, filepath.Join(dest, "b.yaml"), "the file this run wrote is rolled back")
}

// TestInstallCommunityPersonas_RollbackSparesInPlaceRewriteWithSameMtime covers
// row 446c452ee279f432: a file rewritten in place keeps its dev+inode, and with
// its mtime restored it matches the recorded identity exactly. Only the content
// hash recorded with the identity tells it apart, so it survives the rollback,
// while a.md, still the file this run wrote, is removed.
func TestInstallCommunityPersonas_RollbackSparesInPlaceRewriteWithSameMtime(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	dest := t.TempDir()
	aYAML := filepath.Join(dest, "a.yaml")
	aMD := filepath.Join(dest, "a.md")
	// Same length as what this run wrote, so only the bytes differ.
	foreign := strings.Repeat("F", len(communityUnitYAML))
	var rewrite sync.Once
	srv := plantingServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/a.md":       communityUnitMD,
		},
		"/c.yaml",
		func() {
			rewrite.Do(func() {
				orig, err := os.Lstat(aYAML)
				if !assert.NoError(t, err) {
					return
				}
				f, err := os.OpenFile(aYAML, os.O_WRONLY|os.O_TRUNC, 0)
				if !assert.NoError(t, err) {
					return
				}
				_, err = f.WriteString(foreign)
				assert.NoError(t, err)
				assert.NoError(t, f.Close())
				assert.NoError(t, os.Chtimes(aYAML, orig.ModTime(), orig.ModTime()))
				cur, err := os.Lstat(aYAML)
				if assert.NoError(t, err) {
					assert.True(t, os.SameFile(orig, cur), "rewritten in place: same dev+inode")
					assert.True(t, orig.ModTime().Equal(cur.ModTime()), "mtime restored")
				}
			})
		},
	)

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"a", "c"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)

	got, rerr := os.ReadFile(aYAML)
	require.NoError(t, rerr, "a file rewritten in place with the recorded mtime survives the rollback")
	assert.Equal(t, foreign, string(got))
	assert.NoFileExists(t, aMD, "the untouched file this run wrote is rolled back")
}

// TestInstallCommunityPersonas_WarnsWhenIdentityUnavailable covers row
// 9530cd0b80802757: a written file whose identity cannot be loaded cannot be
// rolled back, so the install says so on errOut, naming the path. A
// binding-only persona has no .md at all, which is not a failure and is not
// warned about.
func TestInstallCommunityPersonas_WarnsWhenIdentityUnavailable(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"b","version":"1.0.0","description":"d","path":"b.yaml"}
	]`
	dest := t.TempDir()
	aYAML := filepath.Join(dest, "a.yaml")
	srv := plantingServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/a.md":       communityUnitMD,
			"/b.yaml":     communityUnitYAML,
		},
		"", func() {},
	)
	orig := sameFile
	t.Cleanup(func() { sameFile = orig })
	sameFile = func(a, b fs.FileInfo) bool {
		if a.Name() == "a.yaml" {
			return false
		}
		return orig(a, b)
	}

	var errOut bytes.Buffer
	_, err := installCommunityPersonasReport(srv.Client(), srv.URL, dest, []string{"a", "b"}, &bytes.Buffer{}, &errOut)
	require.NoError(t, err)

	assert.Contains(t, errOut.String(), "warning: ")
	assert.Contains(t, errOut.String(), aYAML, "the warning names the path it cannot roll back")
	assert.Contains(t, errOut.String(), errIdentityUnavailable.Error())
	assert.NotContains(t, errOut.String(), filepath.Join(dest, "a.md"), "a.md's identity loaded")
	assert.NotContains(t, errOut.String(), filepath.Join(dest, "b.md"), "a binding-only persona's missing .md is not a warning")
	assert.Equal(t, 1, strings.Count(errOut.String(), "warning: "), errOut.String())
}

// --- AC 07-01: index-derived community roster (TD-011) ----------------------

// communityPinNames returns the sorted <name>s of the <name>.yaml units installed
// under dir — the personas actually pinned by a community install.
func communityPinNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") {
			names = append(names, strings.TrimSuffix(e.Name(), ".yaml"))
		}
	}
	sort.Strings(names)
	return names
}

// TestInstallCommunityPersonas_NilRosterDerivesFromIndex covers AC 07-01
// Scenario 1 + the LOCKED Option B reconciliation: with a nil roster,
// installCommunityPersonas derives the install set from the fetched index's own
// entries — not builtins.Names(). The index publishes names DISJOINT from the
// built-ins (anthony/sonny), so a non-empty install proves the roster came from
// the index, not the hardcoded built-in list.
func TestInstallCommunityPersonas_NilRosterDerivesFromIndex(t *testing.T) {
	index := `[
	  {"name":"anthony","version":"1.2.0","description":"d","path":"anthony.yaml"},
	  {"name":"sonny","version":"1.2.0","description":"d","path":"sonny.yaml"}
	]`
	srv := unitServer(t, index, map[string]string{
		"/anthony.yaml": communityUnitYAML,
		"/sonny.yaml":   communityUnitYAML,
	})
	dest := t.TempDir()

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, &bytes.Buffer{}))

	assert.Equal(t, []string{"anthony", "sonny"}, communityPinNames(t, dest),
		"nil roster installs exactly the fetched index's entries")
	// A built-in name absent from the index is never conjured into the install set.
	assert.NoFileExists(t, filepath.Join(dest, "bruce.yaml"),
		"roster is the index, not builtins.Names()")
}

// TestInstallCommunityPersonas_RosterTracksIndexContents covers AC 07-01 Edge
// Case 2: the derived roster reflects the index at fetch time, so adding or
// removing an index entry changes the next run's installed set with NO code
// change (self-healing) — the antithesis of a hardcoded builtins.Names() list.
func TestInstallCommunityPersonas_RosterTracksIndexContents(t *testing.T) {
	run := func(index string, files map[string]string) []string {
		srv := unitServer(t, index, files)
		dest := t.TempDir()
		require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, &bytes.Buffer{}))
		return communityPinNames(t, dest)
	}

	one := run(
		`[{"name":"anthony","version":"1.2.0","description":"d","path":"anthony.yaml"}]`,
		map[string]string{"/anthony.yaml": communityUnitYAML},
	)
	assert.Equal(t, []string{"anthony"}, one, "single-entry index installs exactly that entry")

	two := run(
		`[
		  {"name":"anthony","version":"1.2.0","description":"d","path":"anthony.yaml"},
		  {"name":"glenna","version":"1.2.0","description":"d","path":"glenna.yaml"}
		]`,
		map[string]string{"/anthony.yaml": communityUnitYAML, "/glenna.yaml": communityUnitYAML},
	)
	assert.Equal(t, []string{"anthony", "glenna"}, two,
		"a grown index installs the added entry without a code change")
}

// TestInit_Online_InstallsNonEmptyCommunityRoster covers AC 07-01 Scenario 1
// end-to-end through `atcr init`: against an index whose entries are disjoint
// from builtins.Names(), the online init pins a NON-EMPTY community roster (the
// TD-011 regression: today it pins zero and only warns).
func TestInit_Online_InstallsNonEmptyCommunityRoster(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	index := `[
	  {"name":"anthony","version":"1.2.0","description":"d","path":"anthony.yaml"},
	  {"name":"sonny","version":"1.2.0","description":"d","path":"sonny.yaml"}
	]`
	srv := unitServer(t, index, map[string]string{
		"/anthony.yaml": communityUnitYAML,
		"/sonny.yaml":   communityUnitYAML,
	})
	t.Setenv("ATCR_PERSONAS_URL", srv.URL)

	pinDir := t.TempDir()
	oldDir := personasDir
	personasDir = func() (string, error) { return pinDir, nil }
	t.Cleanup(func() { personasDir = oldDir })

	_, err := execute(t, "init")
	require.NoError(t, err)

	assert.Equal(t, []string{"anthony", "sonny"}, communityPinNames(t, pinDir),
		"online init installs the index-derived community roster")
}

// --- AC 07-02: no misleading "not found in community index" warnings --------

// realCommunityServer serves the repo's ACTUAL personas/community/index.json and
// every co-located unit file, so AC 07-02's negative assertion ("zero skip
// warnings") is proven against production data rather than a synthetic stand-in.
// The community dir is anchored to this test file's own location via
// runtime.Caller so the helper is robust to a test that t.Chdir()s first.
//
// Assumes normal `go test` (the project's CI + hooks run `go test -race ./...`,
// no -trimpath), where runtime.Caller yields the absolute source path. Under a
// hypothetical -trimpath test build the recorded path would be package-relative
// and the ReadFile below fails LOUD via require.NoError (never a false green).
func realCommunityServer(t *testing.T) *httptest.Server {
	t.Helper()
	_, thisFile, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller must resolve the test file path")
	dir := filepath.Join(filepath.Dir(thisFile), "..", "personas", "community")

	index, err := os.ReadFile(filepath.Join(dir, "index.json"))
	require.NoError(t, err, "the real community index must be readable")
	routes := map[string][]byte{"/index.json": index}
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		body, rerr := os.ReadFile(filepath.Join(dir, f.Name()))
		require.NoError(t, rerr)
		routes["/"+f.Name()] = body
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := routes[r.URL.Path]; ok {
			_, _ = w.Write(body)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestInstallCommunityPersonas_NilRoster_NoSkipWarnings_RealIndex covers AC 07-02
// Scenario 1 against the REAL index: the index-derived (nil) roster emits zero
// "not found in community index — skipping" warnings, because every derived name
// is present in the index by construction.
//
// Transparent vacuous-RED (mirrors this sprint's 2.4/2.7 notes): Element 1's
// GREEN (7.2 — derive the roster from the fetched index) is the SAME line of code
// that removes the misleading warning, so AC 07-02 is already satisfied and this
// test passes on first run. Its value is the permanent regression guard: it fails
// if the roster is ever reverted to a hardcoded list disjoint from the index (the
// skip warnings would return). The discriminating counterpart —
// TestInstallCommunityPersonas_MissingRosterSkipsWithWarning — proves the warning
// path still fires for a genuinely-absent name, so this is not an always-green
// tautology.
func TestInstallCommunityPersonas_NilRoster_NoSkipWarnings_RealIndex(t *testing.T) {
	srv := realCommunityServer(t)
	dest := t.TempDir()
	errOut := &bytes.Buffer{}

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, errOut))

	assert.NotContains(t, errOut.String(), "not found in community index",
		"the index-derived roster produces zero misleading skip warnings")
	assert.NotEmpty(t, communityPinNames(t, dest), "a non-empty set installs from the real index")
}

// TestInit_Online_NoSkipWarnings covers AC 07-02 Scenario 1 end-to-end through
// `atcr init`: stderr contains zero skip warnings against the real index.
func TestInit_Online_NoSkipWarnings(t *testing.T) {
	srv := realCommunityServer(t) // resolve the real community dir BEFORE t.Chdir
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("ATCR_PERSONAS_URL", srv.URL)

	pinDir := t.TempDir()
	oldDir := personasDir
	personasDir = func() (string, error) { return pinDir, nil }
	t.Cleanup(func() { personasDir = oldDir })

	_, stderr, err := executeSplit(t, "init")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "not found in community index",
		"online init emits no misleading skip warnings against the real index")
	// Positive guard: a silent regression that derives an empty roster would also
	// emit zero warnings — assert a non-empty install so this is not passed by
	// installing nothing.
	assert.NotEmpty(t, communityPinNames(t, pinDir),
		"online init installs a non-empty community roster (not a silent zero-install)")
}

// TestInstallCommunityPersonas_NeverOverwriteWarningDistinct covers AC 07-02 Edge
// Case 2 + DoD bullet 3: the pre-existing "already installed — leaving it
// untouched" notice still prints for an on-disk unit and is NOT conflated with the
// "not found in community index" skip-warning this AC targets.
func TestInstallCommunityPersonas_NeverOverwriteWarningDistinct(t *testing.T) {
	srv := realCommunityServer(t)
	dest := t.TempDir()
	// Pre-seed one real-index persona so the never-overwrite path fires for it.
	require.NoError(t, os.WriteFile(filepath.Join(dest, "anthony.yaml"), []byte("HANDEDITED"), 0o644))
	errOut := &bytes.Buffer{}

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, errOut))

	s := errOut.String()
	assert.Contains(t, s, "already installed — leaving it untouched",
		"the never-overwrite notice still prints for a pre-existing unit")
	assert.NotContains(t, s, "not found in community index",
		"the never-overwrite notice is not conflated with the skip-warning")
	got, err := os.ReadFile(filepath.Join(dest, "anthony.yaml"))
	require.NoError(t, err)
	assert.Equal(t, "HANDEDITED", string(got), "the pre-existing hand-edited unit is untouched")
}

// --- AC 07-03: single shared reconciliation point + backward compat ---------

// TestRosterReconciliation_InitQuickstartParity covers AC 07-03 Scenario 1: the
// `init` and `quickstart` call paths resolve to the IDENTICAL index-derived
// roster because both consume the same shared reconciliation point
// (installCommunityPersonas, nil roster) — the TD-006/TD-007 two-call-site drift
// guard. Both paths run against the same real index and must install the same set.
//
// Transparent vacuous-RED: 7.2's nil-roster derivation already made both call
// sites share one source, so this passes on first run. It is the drift guard —
// it fails if either call site is ever changed to pass a different roster.
func TestRosterReconciliation_InitQuickstartParity(t *testing.T) {
	srv := realCommunityServer(t) // resolve real dir before any t.Chdir
	t.Setenv("ATCR_PERSONAS_URL", srv.URL)

	oldDir := personasDir
	t.Cleanup(func() { personasDir = oldDir })

	// init call path: writes .atcr into cwd, community units into its pin dir.
	initProj := t.TempDir()
	initPin := t.TempDir()
	t.Chdir(initProj)
	personasDir = func() (string, error) { return initPin, nil }
	_, _, err := executeSplit(t, "init")
	require.NoError(t, err)

	// quickstart call path: explicit dir arg (cwd-independent), its own pin dir.
	qsProj := t.TempDir()
	qsPin := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	personasDir = func() (string, error) { return qsPin, nil }
	require.NoError(t, runQuickstart(quickstartOpts{
		dir:            qsProj,
		fetchCommunity: true,
		in:             strings.NewReader(quickstartInput),
		out:            &bytes.Buffer{},
		errOut:         &bytes.Buffer{},
	}))

	// Expected set = the fetched index's own entry names (sorted). Comparing
	// against this — not merely init==quickstart — proves the install is
	// INDEX-DERIVED, closing the hole where both sites could share one hardcoded
	// non-nil roster yet still "agree."
	entries, err := commpersonas.FetchIndex(srv.Client(), srv.URL)
	require.NoError(t, err)
	want := make([]string, 0, len(entries))
	for _, e := range entries {
		want = append(want, e.Name)
	}
	sort.Strings(want)

	initSet := communityPinNames(t, initPin)
	assert.Equal(t, want, initSet, "init installs exactly the fetched index's roster (index-derived)")
	assert.Equal(t, initSet, communityPinNames(t, qsPin),
		"init and quickstart install the identical index-derived roster (one shared reconciliation point)")
}

// TestInstallCommunityPersonas_NilRoster_MidRosterFailure_RollsBack covers AC
// 07-03 Edge Case 1: the all-or-nothing rollback is preserved under the reconciled
// (nil) roster — a mid-roster install failure removes every file this run created.
func TestInstallCommunityPersonas_NilRoster_MidRosterFailure_RollsBack(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"b","version":"1.0.0","description":"d","path":"b.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	srv := statusServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/b.yaml":     communityUnitYAML,
		},
		map[string]int{"/c.yaml": 500},
	)
	dest := t.TempDir()

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err, "a mid-roster unit failure must error (not a silent no-op)")
	// Assert the specific install-failure wrapping — this proves the nil roster
	// DERIVED to include c and failed installing it, isolating "rollback works"
	// from a reverted-Option-B empty roster that would install nothing and also
	// leave dest empty (a false pass on the emptiness check alone).
	assert.Contains(t, err.Error(), `failed to install community persona "c"`,
		"the derived roster reached c and the rollback fired on its failure")

	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nil-roster install is all-or-nothing: earlier installs are rolled back")
}

// TestInit_BuiltinScaffoldUntouchedByCommunityInstall covers AC 07-03 Edge Case 2:
// the embedded built-in .md scaffolds `atcr init` writes under .atcr/personas are
// not modified, renamed, or removed by the community-install step (Option B never
// touches the built-in scaffold or builtins.Names() — the two are decoupled). In
// production the community pin dir (~/.config/atcr/personas) is a DIFFERENT dir
// from the project .atcr/personas scaffold dir; the test mirrors that separation.
func TestInit_BuiltinScaffoldUntouchedByCommunityInstall(t *testing.T) {
	srv := realCommunityServer(t)
	home := t.TempDir()
	t.Setenv("HOME", home) // community pin dir resolves under here (production routing)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("ATCR_PERSONAS_URL", srv.URL)

	// No personasDir override: the community pin dir is production-resolved
	// (~/.config/atcr/personas), a different tree from the project's
	// .atcr/personas scaffold dir — so the decoupling assertion below genuinely
	// exercises the routing rather than a test-imposed dir split.
	_, _, err := executeSplit(t, "init")
	require.NoError(t, err)

	// Every built-in .md scaffold is present and intact after the community install.
	for _, name := range personaNames {
		data, rerr := os.ReadFile(filepath.Join(dir, ".atcr", "personas", name+".md"))
		require.NoError(t, rerr, "built-in scaffold %s.md present after community install", name)
		assert.Contains(t, string(data), "## Role", "%s.md scaffold content intact", name)
	}
	// Community units route to the resolved pin dir, never into the scaffold dir.
	pinDir := filepath.Join(home, ".config", "atcr", "personas")
	assert.NotEmpty(t, communityPinNames(t, pinDir), "community roster installed to the resolved pin dir")
	assert.NoFileExists(t, filepath.Join(dir, ".atcr", "personas", "anthony.yaml"),
		"community units never leak into the built-in scaffold dir (decoupled)")
}

func TestPersonas_EmbeddedSetComplete(t *testing.T) {
	assert.ElementsMatch(t, personaNames, personas.Names())
	for _, name := range personaNames {
		content, err := personas.Get(name)
		require.NoError(t, err)
		assert.NotEmpty(t, content)
	}
	base, err := personas.Base()
	require.NoError(t, err)
	assert.NotEmpty(t, base)
}

func TestPersonas_UnknownName(t *testing.T) {
	_, err := personas.Get("nonexistent")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonexistent")
}

// TestInstallCommunityPersonas_SkipsInvalidIndexNames: a community index entry whose
// name fails persona-name validation (empty/invalid) is skipped with a warning
// BEFORE the install loop, so one malformed index entry does not reach
// InstallUnit->validatePersonaName and trip the all-or-nothing rollback that would
// abort init/quickstart for every user. Valid entries still install; the call
// succeeds (exit 0). Distinct from the AC-07-03 rollback on genuine install failures.
func TestInstallCommunityPersonas_SkipsInvalidIndexNames(t *testing.T) {
	index := `[{"name":"bad name!","version":"1.0.0","description":"d","path":"bad.yaml"},{"name":"owasp","version":"1.2.0","description":"sec","path":"owasp.yaml"}]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/owasp.md":   communityUnitMD,
	})
	dest := t.TempDir()
	errOut := &bytes.Buffer{}

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, errOut),
		"one invalid index name must not fail the whole install")
	assert.FileExists(t, filepath.Join(dest, "owasp.yaml"), "the valid persona still installs")
	assert.Contains(t, errOut.String(), "invalid name", "the invalid entry is skipped with a warning")
}

// futureRoleUnitYAML is a community persona this binary cannot validate: its role
// is one a newer atcr added. The catalog is served from main, so an older binary
// meets personas like this (epic 84.0 AC3: v0.4.0 failed quickstart on `nadia`,
// role `redteam`).
const futureRoleUnitYAML = `provider: anthropic
model: claude-sonnet-4-6
role: future-role
version: "1.0.0"
description: "a persona from a newer atcr"
`

// TestInstallCommunityPersonas_SkipsPersonaThisBinaryCannotValidate: a catalog
// persona that fails this binary's validation is skipped with a warning naming
// it, nothing is written for it, and the rest of the catalog still installs. A
// newer catalog must not stop an older binary's init/quickstart.
func TestInstallCommunityPersonas_SkipsPersonaThisBinaryCannotValidate(t *testing.T) {
	index := `[
	  {"name":"owasp","version":"1.2.0","description":"sec","path":"owasp.yaml"},
	  {"name":"nadia","version":"1.0.0","description":"d","path":"nadia.yaml"},
	  {"name":"sonny","version":"1.2.0","description":"d","path":"sonny.yaml"}
	]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/owasp.md":   communityUnitMD,
		"/nadia.yaml": futureRoleUnitYAML,
		"/nadia.md":   communityUnitMD,
		"/sonny.yaml": communityUnitYAML,
	})
	dest := t.TempDir()
	errOut := &bytes.Buffer{}

	require.NoError(t, installCommunityPersonas(srv.Client(), srv.URL, dest, nil, &bytes.Buffer{}, errOut),
		"a persona this binary cannot validate must not fail the whole install")
	assert.Equal(t, []string{"owasp", "sonny"}, communityPinNames(t, dest), "the valid personas on both sides of it still install")
	assert.NoFileExists(t, filepath.Join(dest, "nadia.yaml"))
	assert.NoFileExists(t, filepath.Join(dest, "nadia.md"))
	assert.Contains(t, errOut.String(), `persona "nadia"`, "the warning names the skipped persona")
	assert.Contains(t, errOut.String(), "role must be one of", "the warning carries the validation error")
	assert.Contains(t, errOut.String(), "skipping")
}

// --- Epic 35.16.16 T5: atcr init --refresh-personas --------------------------

// refreshFixture inits a workspace, then makes bruce.md stale (stamped with old
// content, file unchanged since) and greta.md stale and hand-edited.
func refreshFixture(t *testing.T) (dir, pdir string) {
	t.Helper()
	dir = t.TempDir()
	initDir(t, dir)
	pdir = filepath.Join(dir, ".atcr", "personas")
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	require.NoError(t, os.WriteFile(filepath.Join(pdir, "bruce.md"), []byte("OLD BRUCE"), 0o644))
	stamp.Record("bruce.md", []byte("OLD BRUCE"))
	require.NoError(t, os.WriteFile(filepath.Join(pdir, "greta.md"), []byte("EDITED GRETA"), 0o644))
	stamp.Record("greta.md", []byte("OLD GRETA"))
	require.NoError(t, registry.WritePersonaStamp(pdir, stamp))
	return dir, pdir
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func embeddedPersona(t *testing.T, name string) string {
	t.Helper()
	content, err := personas.Get(name)
	require.NoError(t, err)
	return content
}

// TestRefreshPersonas_BringsStaleAndEditedCopiesCurrent: stale and edited copies
// take the embedded content, the list names both and marks the edited one, and
// the stamp records the embedded hashes.
func TestRefreshPersonas_BringsStaleAndEditedCopiesCurrent(t *testing.T) {
	dir, pdir := refreshFixture(t)
	configBefore := readFile(t, filepath.Join(dir, ".atcr", "config.yaml"))
	roster := map[string]string{"bruce": "bruce", "greta": "greta", "kai": "kai"}
	dirs := registry.PersonaDirs{Project: pdir}
	require.Len(t, registry.StalePersonas(roster, dirs), 2, "fixture must start with two stale copies")

	var out bytes.Buffer
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))

	assert.Contains(t, out.String(), "Refreshing 2 persona file(s)")
	assert.Contains(t, out.String(), "  bruce.md\n")
	assert.Contains(t, out.String(), "  greta.md (edited by hand")
	assert.NotContains(t, out.String(), "kai.md")

	for _, name := range []string{"bruce", "greta"} {
		assert.Equal(t, embeddedPersona(t, name), readFile(t, filepath.Join(pdir, name+".md")))
	}
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	for _, name := range []string{"bruce", "greta"} {
		assert.Equal(t, registry.HashPersonaContent([]byte(embeddedPersona(t, name))), stamp.Files[name+".md"])
	}
	assert.Equal(t, configBefore, readFile(t, filepath.Join(dir, ".atcr", "config.yaml")))
	assert.Empty(t, registry.StalePersonas(roster, dirs), "doctor's staleness check must report clean after a refresh")

	// A second run has nothing to do.
	out.Reset()
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "nothing to refresh")
}

// TestRefreshPersonas_RefreshesBaseAndUnstampedCopies: _base.md is refreshed too,
// and a copy with no stamp entry is marked as such.
func TestRefreshPersonas_RefreshesBaseAndUnstampedCopies(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	require.NoError(t, os.Remove(registry.PersonaStampPath(pdir)))
	require.NoError(t, os.WriteFile(filepath.Join(pdir, "_base.md"), []byte("OLD BASE"), 0o644))

	var out bytes.Buffer
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "  _base.md (no stamp, edits unknown)")

	base, err := personas.Base()
	require.NoError(t, err)
	assert.Equal(t, base, readFile(t, filepath.Join(pdir, "_base.md")))
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	assert.Equal(t, registry.HashPersonaContent([]byte(base)), stamp.Files["_base.md"])
}

// TestRefreshPersonas_DryRunWritesNothing: --dry-run prints the list and leaves
// every file and the stamp byte-for-byte unchanged.
func TestRefreshPersonas_DryRunWritesNothing(t *testing.T) {
	dir, pdir := refreshFixture(t)
	snapshot := func() map[string]string {
		entries, err := os.ReadDir(pdir)
		require.NoError(t, err)
		m := map[string]string{}
		for _, e := range entries {
			m[e.Name()] = readFile(t, filepath.Join(pdir, e.Name()))
		}
		return m
	}
	before := snapshot()

	var out bytes.Buffer
	require.NoError(t, runRefreshPersonas(dir, true, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "Would refresh 2 persona file(s)")
	assert.Contains(t, out.String(), "greta.md (edited by hand")
	assert.Equal(t, before, snapshot())
}

// TestRefreshPersonas_ReplacesSymlinkLeavesTarget: a symlinked copy becomes a
// regular file with the embedded content; its target is not written through.
func TestRefreshPersonas_ReplacesSymlinkLeavesTarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	external := filepath.Join(t.TempDir(), "external.md")
	require.NoError(t, os.WriteFile(external, []byte("EXTERNAL"), 0o644))
	brucePath := filepath.Join(pdir, "bruce.md")
	require.NoError(t, os.Remove(brucePath))
	require.NoError(t, os.Symlink(external, brucePath))

	require.NoError(t, runRefreshPersonas(dir, false, &bytes.Buffer{}, atomicfs.WriteFileAtomic))

	assert.Equal(t, "EXTERNAL", readFile(t, external), "symlink target must be untouched")
	info, err := os.Lstat(brucePath)
	require.NoError(t, err)
	assert.True(t, info.Mode().IsRegular(), "the symlink must be replaced by a regular file")
	assert.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	assert.Equal(t, embeddedPersona(t, "bruce"), readFile(t, brucePath))
}

// TestRefreshPersonas_SymlinkIsNotReadThrough: a symlinked copy is queued for
// replacement without reading its target, so a link to a directory (unreadable)
// or to /dev/zero (endless) neither fails nor hangs the refresh. A stamped link
// is marked as not a regular file, not as edited by hand: its content is unread.
func TestRefreshPersonas_SymlinkIsNotReadThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks")
	}
	for _, target := range []string{t.TempDir(), "/dev/zero"} {
		t.Run(filepath.Base(target), func(t *testing.T) {
			if _, err := os.Stat(target); err != nil {
				t.Skipf("%s: %v", target, err)
			}
			dir := t.TempDir()
			initDir(t, dir)
			pdir := filepath.Join(dir, ".atcr", "personas")
			brucePath := filepath.Join(pdir, "bruce.md")
			require.NoError(t, os.Remove(brucePath))
			require.NoError(t, os.Symlink(target, brucePath))

			done := make(chan error, 1)
			var out bytes.Buffer
			go func() { done <- runRefreshPersonas(dir, true, &out, atomicfs.WriteFileAtomic) }()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(10 * time.Second):
				t.Fatal("refresh hung reading through the symlink")
			}
			assert.Contains(t, out.String(), "Would refresh 1 persona file(s)")
			assert.Contains(t, out.String(), "  bruce.md (not a regular file")
			assert.NotContains(t, out.String(), "edited by hand", "an unread copy cannot be known to be hand-edited")
		})
	}
}

// TestRefreshPersonas_FIFOCopyIsNotReadAndHasItsOwnNote: a FIFO copy is queued
// for replacement without being opened for a blocking read, is marked as not a
// regular file rather than edited by hand, and is replaced by the embedded file.
func TestRefreshPersonas_FIFOCopyIsNotReadAndHasItsOwnNote(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	brucePath := filepath.Join(pdir, "bruce.md")
	require.NoError(t, os.Remove(brucePath))
	mkfifo(t, brucePath)

	done := make(chan error, 1)
	var out bytes.Buffer
	go func() { done <- runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("refresh hung on the FIFO copy")
	}
	assert.Contains(t, out.String(), "  bruce.md (not a regular file")
	assert.NotContains(t, out.String(), "edited by hand")
	assert.True(t, lstat(t, brucePath).Mode().IsRegular())
	assert.Equal(t, embeddedPersona(t, "bruce"), readFile(t, brucePath))
}

// TestRefreshPersonas_StampOnlyRefreshSaysSo: when every copy is current but a
// stamp entry is not, the refresh rewrites the stamp and says it did, rather
// than reporting nothing to refresh; a dry run says it would and writes nothing.
func TestRefreshPersonas_StampOnlyRefreshSaysSo(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	stamp.Record("bruce.md", []byte("OLD BRUCE"))
	stamp.Record("greta.md", []byte("OLD GRETA"))
	require.NoError(t, registry.WritePersonaStamp(pdir, stamp))
	stampBefore := readFile(t, registry.PersonaStampPath(pdir))

	var out bytes.Buffer
	require.NoError(t, runRefreshPersonas(dir, true, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "would refresh the stamp for 2 file(s)")
	assert.NotContains(t, out.String(), "nothing to refresh")
	assert.Equal(t, stampBefore, readFile(t, registry.PersonaStampPath(pdir)), "a dry run writes nothing")

	out.Reset()
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "refreshed the stamp for 2 file(s)")
	assert.NotContains(t, out.String(), "nothing to refresh")
	stamp, ok = registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	for _, name := range []string{"bruce", "greta"} {
		assert.Equal(t, registry.HashPersonaContent([]byte(embeddedPersona(t, name))), stamp.Files[name+".md"])
	}

	// With the stamp now current, a re-run has nothing to do.
	out.Reset()
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "nothing to refresh")
	assert.NotContains(t, out.String(), "refreshed the stamp")
}

// TestHashPersonaCopy_CapsTheRead: a copy over maxPersonaCopyBytes is not read
// whole and hashes to "" (differs from any embedded content); one at the cap
// hashes normally.
func TestHashPersonaCopy_CapsTheRead(t *testing.T) {
	pdir := t.TempDir()
	atCap := filepath.Join(pdir, "at.md")
	require.NoError(t, os.WriteFile(atCap, bytes.Repeat([]byte("a"), maxPersonaCopyBytes), 0o644))
	over := filepath.Join(pdir, "over.md")
	require.NoError(t, os.WriteFile(over, bytes.Repeat([]byte("a"), maxPersonaCopyBytes+1), 0o644))

	hash, state, err := hashPersonaCopy(atCap, lstat(t, atCap))
	require.NoError(t, err)
	assert.Equal(t, copyRegular, state)
	assert.Equal(t, registry.HashPersonaContent(bytes.Repeat([]byte("a"), maxPersonaCopyBytes)), hash)

	hash, state, err = hashPersonaCopy(over, lstat(t, over))
	require.NoError(t, err)
	assert.Equal(t, copyOversized, state)
	assert.Empty(t, hash)
}

func lstat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	return info
}

// mkfifo makes a named pipe at path, skipping the test where none can be made.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("named pipes")
	}
	if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
		t.Skipf("mkfifo: %v: %s", err, out)
	}
}

// TestHashPersonaCopy_SwappedCopyIsNotReadThrough: a copy checked as a regular
// file and then swapped for a symlink (to /dev/zero or to another regular file)
// or a FIFO before the read is not read: the held handle is stat'd and found not
// to be the file that was checked. Neither case hangs.
func TestHashPersonaCopy_SwappedCopyIsNotReadThrough(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and named pipes")
	}
	external := filepath.Join(t.TempDir(), "external.md")
	require.NoError(t, os.WriteFile(external, []byte("EXTERNAL"), 0o644))
	swaps := map[string]func(t *testing.T, path string){
		"symlink to /dev/zero": func(t *testing.T, path string) {
			if _, err := os.Stat("/dev/zero"); err != nil {
				t.Skipf("/dev/zero: %v", err)
			}
			require.NoError(t, os.Symlink("/dev/zero", path))
		},
		"symlink to a regular file": func(t *testing.T, path string) {
			require.NoError(t, os.Symlink(external, path))
		},
		"fifo": func(t *testing.T, path string) { mkfifo(t, path) },
	}
	for name, swap := range swaps {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bruce.md")
			require.NoError(t, os.WriteFile(path, []byte("BRUCE"), 0o644))
			checked := lstat(t, path)
			require.NoError(t, os.Remove(path))
			swap(t, path)

			type result struct {
				hash  string
				state copyState
				err   error
			}
			done := make(chan result, 1)
			go func() {
				hash, state, err := hashPersonaCopy(path, checked)
				done <- result{hash, state, err}
			}()
			select {
			case r := <-done:
				require.NoError(t, r.err)
				assert.Equal(t, copyNonRegular, r.state)
				assert.Empty(t, r.hash, "the swapped-in file must not be read")
			case <-time.After(10 * time.Second):
				t.Fatal("hashPersonaCopy hung reading the swapped-in file")
			}
		})
	}
}

// TestRefreshPersonas_OversizedCopyIsRefreshed: a regular copy over the cap is
// treated as differing from the embedded content and replaced.
func TestRefreshPersonas_OversizedCopyIsRefreshed(t *testing.T) {
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	brucePath := filepath.Join(pdir, "bruce.md")
	require.NoError(t, os.WriteFile(brucePath, bytes.Repeat([]byte("a"), maxPersonaCopyBytes+1), 0o644))

	var out bytes.Buffer
	require.NoError(t, runRefreshPersonas(dir, false, &out, atomicfs.WriteFileAtomic))
	assert.Contains(t, out.String(), "  bruce.md (over 1 MiB, not read")
	assert.NotContains(t, out.String(), "edited by hand", "an unread copy cannot be known to be hand-edited")
	assert.Equal(t, embeddedPersona(t, "bruce"), readFile(t, brucePath))
}

// TestRefreshPersonas_FailurePartwayKeepsStampAndRerunCompletes: a write that
// fails after an earlier file was refreshed leaves the stamp unchanged; a re-run
// finishes the refresh and records both files.
func TestRefreshPersonas_FailurePartwayKeepsStampAndRerunCompletes(t *testing.T) {
	dir, pdir := refreshFixture(t)
	stampBefore := readFile(t, registry.PersonaStampPath(pdir))

	failGreta := func(path string, data []byte) error {
		if filepath.Base(path) == "greta.md" {
			return os.ErrPermission
		}
		return atomicfs.WriteFileAtomic(path, data)
	}

	err := runRefreshPersonas(dir, false, &bytes.Buffer{}, failGreta)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "greta.md")
	assert.Equal(t, embeddedPersona(t, "bruce"), readFile(t, filepath.Join(pdir, "bruce.md")), "bruce.md was written before the failure")
	assert.Equal(t, "EDITED GRETA", readFile(t, filepath.Join(pdir, "greta.md")))
	assert.Equal(t, stampBefore, readFile(t, registry.PersonaStampPath(pdir)), "stamp must be unchanged after a partial refresh")

	require.NoError(t, runRefreshPersonas(dir, false, &bytes.Buffer{}, atomicfs.WriteFileAtomic))
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	for _, name := range []string{"bruce", "greta"} {
		assert.Equal(t, embeddedPersona(t, name), readFile(t, filepath.Join(pdir, name+".md")))
		assert.Equal(t, registry.HashPersonaContent([]byte(embeddedPersona(t, name))), stamp.Files[name+".md"])
	}
}

// TestRefreshPersonas_MissingDirIsNamedError: no .atcr/personas is a named error
// and creates nothing.
func TestRefreshPersonas_MissingDirIsNamedError(t *testing.T) {
	dir := t.TempDir()
	err := runRefreshPersonas(dir, false, &bytes.Buffer{}, atomicfs.WriteFileAtomic)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not exist — run atcr init first")
	assert.NoDirExists(t, filepath.Join(dir, ".atcr"))
}

// TestRefreshPersonas_ReadOnlyDirIsNamedErrorChangesNothing: a read-only
// .atcr/personas fails before any file or the stamp changes.
func TestRefreshPersonas_ReadOnlyDirIsNamedErrorChangesNothing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("requires POSIX permissions and non-root user")
	}
	dir, pdir := refreshFixture(t)
	stampBefore := readFile(t, registry.PersonaStampPath(pdir))
	require.NoError(t, os.Chmod(pdir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(pdir, 0o755) })

	err := runRefreshPersonas(dir, false, &bytes.Buffer{}, atomicfs.WriteFileAtomic)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not writable")
	assert.Equal(t, "OLD BRUCE", readFile(t, filepath.Join(pdir, "bruce.md")))
	assert.Equal(t, "EDITED GRETA", readFile(t, filepath.Join(pdir, "greta.md")))
	assert.Equal(t, stampBefore, readFile(t, registry.PersonaStampPath(pdir)))
	entries, err := os.ReadDir(pdir)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), ".refresh-probe-") || strings.Contains(e.Name(), ".tmp-"), "no temp file left: %s", e.Name())
	}
}

// TestInit_RefreshPersonasCommandWiring: the flag runs the refresh with no
// community fetch and leaves config.yaml and .gitignore alone; --force with it,
// and --dry-run without it, are usage errors (exit 2); plain --force still
// preserves hand edits.
func TestInit_RefreshPersonasCommandWiring(t *testing.T) {
	dir, pdir := refreshFixture(t)
	t.Chdir(dir)
	oldClient := personasClient
	personasClient = failingHTTPClient{t: t}
	t.Cleanup(func() { personasClient = oldClient })

	configPath := filepath.Join(dir, ".atcr", "config.yaml")
	gitignorePath := filepath.Join(dir, ".atcr", ".gitignore")
	require.NoError(t, os.WriteFile(configPath, []byte("# custom\n"), 0o644))
	require.NoError(t, os.WriteFile(gitignorePath, []byte("custom/\n"), 0o644))

	_, err := execute(t, "init", "--refresh-personas", "--force")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))

	_, err = execute(t, "init", "--dry-run")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))

	// --offline means nothing to a refresh (it never fetches), so it is
	// rejected rather than silently ignored.
	_, err = execute(t, "init", "--refresh-personas", "--offline")
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "--offline")
	assert.Equal(t, "EDITED GRETA", readFile(t, filepath.Join(pdir, "greta.md")), "a rejected refresh writes nothing")

	// Plain --force preserves the hand edit.
	_, err = execute(t, "init", "--force", "--offline")
	require.NoError(t, err)
	assert.Equal(t, "EDITED GRETA", readFile(t, filepath.Join(pdir, "greta.md")))
	require.NoError(t, os.WriteFile(configPath, []byte("# custom\n"), 0o644))
	require.NoError(t, os.WriteFile(gitignorePath, []byte("custom/\n"), 0o644))

	_, err = execute(t, "init", "--refresh-personas", "--dry-run")
	require.NoError(t, err)
	assert.Equal(t, "EDITED GRETA", readFile(t, filepath.Join(pdir, "greta.md")))

	_, err = execute(t, "init", "--refresh-personas")
	require.NoError(t, err)
	assert.Equal(t, embeddedPersona(t, "greta"), readFile(t, filepath.Join(pdir, "greta.md")))
	assert.Equal(t, "# custom\n", readFile(t, configPath))
	assert.Equal(t, "custom/\n", readFile(t, gitignorePath))
}

// TestRefreshPersonas_OverlappingStampWriterKeepsItsEntries: another run that
// writes the stamp while a refresh is mid-write (here, between the refresh's
// first read of the stamp and its stamp write) does not lose its entries. The
// refresh re-reads the stamp just before writing it and changes only the
// entries for files it wrote.
func TestRefreshPersonas_OverlappingStampWriterKeepsItsEntries(t *testing.T) {
	dir, pdir := refreshFixture(t)
	overlapped := false
	otherWriter := func(path string, data []byte) error {
		if !overlapped {
			overlapped = true
			stamp, ok := registry.ReadPersonaStamp(pdir)
			require.True(t, ok)
			stamp.Record("kai.md", []byte("KAI FROM THE OTHER RUN"))
			stamp.Record("other.md", []byte("OTHER"))
			require.NoError(t, registry.WritePersonaStamp(pdir, stamp))
		}
		return atomicfs.WriteFileAtomic(path, data)
	}

	require.NoError(t, runRefreshPersonas(dir, false, &bytes.Buffer{}, otherWriter))
	require.True(t, overlapped, "the overlapping writer must have run")

	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	assert.Equal(t, registry.HashPersonaContent([]byte("OTHER")), stamp.Files["other.md"], "an entry the other run added must survive")
	assert.Equal(t, registry.HashPersonaContent([]byte("KAI FROM THE OTHER RUN")), stamp.Files["kai.md"], "an entry the other run changed, for a file this run did not write, must survive")
	for _, name := range []string{"bruce", "greta"} {
		assert.Equal(t, registry.HashPersonaContent([]byte(embeddedPersona(t, name))), stamp.Files[name+".md"], "the files this run wrote take its entries")
	}
}

// TestWritePersonaStampMerged: the merge keeps every entry already on disk,
// sets the given ones, and with no readable stamp writes just the given ones.
func TestWritePersonaStampMerged(t *testing.T) {
	pdir := t.TempDir()
	onDisk := registry.NewPersonaStamp()
	onDisk.Record("a.md", []byte("A"))
	onDisk.Record("b.md", []byte("OLD B"))
	require.NoError(t, registry.WritePersonaStamp(pdir, onDisk))

	newB := registry.HashPersonaContent([]byte("NEW B"))
	c := registry.HashPersonaContent([]byte("C"))
	require.NoError(t, writePersonaStampMerged(pdir, map[string]string{"b.md": newB, "c.md": c}))
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	assert.Equal(t, map[string]string{"a.md": registry.HashPersonaContent([]byte("A")), "b.md": newB, "c.md": c}, stamp.Files)

	require.NoError(t, os.WriteFile(registry.PersonaStampPath(pdir), []byte("not json"), 0o644))
	require.NoError(t, writePersonaStampMerged(pdir, map[string]string{"c.md": c}))
	stamp, ok = registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	assert.Equal(t, map[string]string{"c.md": c}, stamp.Files)
}

// probeFiles lists the .refresh-probe-* files in pdir.
func probeFiles(t *testing.T, pdir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(pdir, ".refresh-probe-*"))
	require.NoError(t, err)
	return matches
}

// TestRefreshPersonas_NoProbeFileLeftBehind: a refresh that writes leaves no
// .refresh-probe-* file, whether it succeeds or fails partway, and removes one
// a crashed earlier run left in the tracked directory. A dry run writes
// nothing, so it leaves a leftover probe where it is.
func TestRefreshPersonas_NoProbeFileLeftBehind(t *testing.T) {
	t.Run("leftover from a crashed run is removed", func(t *testing.T) {
		dir, pdir := refreshFixture(t)
		leftover := filepath.Join(pdir, ".refresh-probe-123456")
		require.NoError(t, os.WriteFile(leftover, nil, 0o600))

		require.NoError(t, runRefreshPersonas(dir, true, &bytes.Buffer{}, atomicfs.WriteFileAtomic))
		assert.FileExists(t, leftover, "a dry run writes nothing")

		notOurs := filepath.Join(pdir, ".refresh-probe-notes")
		require.NoError(t, os.WriteFile(notOurs, []byte("mine"), 0o644))

		require.NoError(t, runRefreshPersonas(dir, false, &bytes.Buffer{}, atomicfs.WriteFileAtomic))
		assert.Equal(t, []string{notOurs}, probeFiles(t, pdir), "only a name os.CreateTemp could have made is removed")
	})
	t.Run("failed write", func(t *testing.T) {
		dir, pdir := refreshFixture(t)
		failing := func(path string, data []byte) error { return os.ErrPermission }
		require.Error(t, runRefreshPersonas(dir, false, &bytes.Buffer{}, failing))
		assert.Empty(t, probeFiles(t, pdir))
	})
}

// TestRefreshPersonas_StampOnlyRefreshSkipsProbe: when no persona file needs
// writing, the only write is the atomic stamp write, so the writability probe
// is skipped: a read-only directory fails on the stamp itself, not on a probe.
func TestRefreshPersonas_StampOnlyRefreshSkipsProbe(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("requires POSIX permissions and non-root user")
	}
	dir := t.TempDir()
	initDir(t, dir)
	pdir := filepath.Join(dir, ".atcr", "personas")
	stamp, ok := registry.ReadPersonaStamp(pdir)
	require.True(t, ok)
	stamp.Record("bruce.md", []byte("OLD BRUCE"))
	require.NoError(t, registry.WritePersonaStamp(pdir, stamp))
	require.NoError(t, os.Chmod(pdir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(pdir, 0o755) })

	err := runRefreshPersonas(dir, false, &bytes.Buffer{}, func(string, []byte) error {
		t.Fatal("no persona file needs writing")
		return nil
	})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "is not writable", "the probe must not run when no persona file needs writing")
	assert.Contains(t, err.Error(), ".stamp.json")
}

// TestInstallCommunityPersonas_RollbackSparesSwappedFileWithSameMtime covers
// row 32b1b5571bee8c3e: the rollback's identity check must compare the file this
// run wrote, captured when it was recorded, with the file at the path now. A file
// swapped in under the same path and given the recorded mtime differs only in
// identity, so it survives only if that identity was captured at record time. On
// Windows os.Lstat leaves the file ID unloaded and os.SameFile loads it from the
// path on first use; captured lazily, both sides would be read from the swapped
// file and match.
func TestInstallCommunityPersonas_RollbackSparesSwappedFileWithSameMtime(t *testing.T) {
	index := `[
	  {"name":"a","version":"1.0.0","description":"d","path":"a.yaml"},
	  {"name":"c","version":"1.0.0","description":"d","path":"c.yaml"}
	]`
	dest := t.TempDir()
	aYAML := filepath.Join(dest, "a.yaml")
	var swap sync.Once
	srv := plantingServer(t,
		map[string]string{
			"/index.json": index,
			"/a.yaml":     communityUnitYAML,
			"/a.md":       communityUnitMD,
		},
		"/c.yaml",
		// The failing fetch may be retried; swap once, so a later swap cannot
		// reuse the freed inode of the file this run wrote.
		func() {
			swap.Do(func() {
				orig, err := os.Lstat(aYAML)
				if !assert.NoError(t, err) {
					return
				}
				tmp := filepath.Join(dest, "a.yaml.foreign")
				assert.NoError(t, os.WriteFile(tmp, []byte("FOREIGN A YAML"), 0o644))
				assert.NoError(t, os.Chtimes(tmp, orig.ModTime(), orig.ModTime()))
				assert.NoError(t, os.Rename(tmp, aYAML))
			})
		},
	)

	err := installCommunityPersonas(srv.Client(), srv.URL, dest, []string{"a", "c"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.Error(t, err)

	got, rerr := os.ReadFile(aYAML)
	require.NoError(t, rerr, "a swapped-in file with the recorded mtime survives the rollback")
	assert.Equal(t, "FOREIGN A YAML", string(got))
}

// TestLstatIdentity_CapturesIdentityAtCallTime pins the helper the rollback
// records with: the info it returns still names the file it was taken from after
// another file replaces that path, on every platform (on Windows only because
// the identity is loaded before the helper returns).
func TestLstatIdentity_CapturesIdentityAtCallTime(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.yaml")
	require.NoError(t, os.WriteFile(path, []byte("ours"), 0o644))

	id, err := lstatIdentity(path)
	require.NoError(t, err)

	tmp := filepath.Join(dir, "p.yaml.foreign")
	require.NoError(t, os.WriteFile(tmp, []byte("theirs"), 0o644))
	require.NoError(t, os.Rename(tmp, path))

	cur, err := os.Lstat(path)
	require.NoError(t, err)
	assert.False(t, os.SameFile(cur, id.info), "the swapped-in file is not the recorded one")
	assert.Equal(t, sha256.Sum256([]byte("ours")), id.sum, "the hash is of the recorded file's content")

	_, err = lstatIdentity(filepath.Join(dir, "missing.yaml"))
	assert.ErrorIs(t, err, fs.ErrNotExist)
	assert.NotErrorIs(t, err, errIdentityUnavailable, "a missing file is a plain not-exist")
}

// TestLstatIdentity_LoadsIdentityBeforeReturn covers row 5aec315905cd48c6: the
// self-comparison that forces Windows to load the file ID is a no-op elsewhere,
// so only the sameFile seam shows it runs on the info lstatIdentity returns,
// before it returns.
func TestLstatIdentity_LoadsIdentityBeforeReturn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.yaml")
	require.NoError(t, os.WriteFile(path, []byte("ours"), 0o644))

	orig := sameFile
	t.Cleanup(func() { sameFile = orig })
	type call struct{ a, b fs.FileInfo }
	var calls []call
	sameFile = func(a, b fs.FileInfo) bool {
		calls = append(calls, call{a, b})
		return orig(a, b)
	}

	id, err := lstatIdentity(path)
	require.NoError(t, err)
	sameFile = orig

	// Compare by identity, not deeply: the hash step's f.Stat info is deeply
	// equal to the Lstat info on Linux but is not the info returned.
	selfCompared := false
	for _, c := range calls {
		if c.a == id.info && c.b == id.info {
			selfCompared = true
		}
	}
	assert.True(t, selfCompared, "the returned info is compared with itself before lstatIdentity returns")

	// A failed load is an error, so the caller does not record the path.
	sameFile = func(a, b fs.FileInfo) bool { return false }
	_, err = lstatIdentity(path)
	assert.ErrorIs(t, err, errIdentityUnavailable)
}

// TestHashSameFile_RefusesAnotherFile pins that the hash describes only the
// file it was asked for: a path now holding a different file is refused rather
// than hashed.
func TestHashSameFile_RefusesAnotherFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "p.yaml")
	require.NoError(t, os.WriteFile(path, []byte("ours"), 0o644))
	other := filepath.Join(dir, "q.yaml")
	require.NoError(t, os.WriteFile(other, []byte("theirs"), 0o644))
	otherInfo, err := os.Lstat(other)
	require.NoError(t, err)

	_, err = hashSameFile(path, otherInfo)
	assert.ErrorContains(t, err, "file changed while hashing")

	_, err = hashSameFile(filepath.Join(dir, "missing.yaml"), otherInfo)
	assert.ErrorIs(t, err, fs.ErrNotExist)
}
