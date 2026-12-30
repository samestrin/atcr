package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.2 T3: the setup commands (init, quickstart, skill, skill export)
// print one TOON receipt on the agent path — the files written or skipped
// (path, action), the next command in help[], and already_initialized as a
// definitive state — while --human / ATCR_FORMAT=text keep today's text.

// decodeSetupRows decodes a receipt's items into (path, action) pairs.
func decodeSetupRows(t *testing.T, m map[string]any) []setupFile {
	t.Helper()
	raw, ok := m["items"].([]any)
	require.True(t, ok, "receipt has items: %v", m)
	var out []setupFile
	for _, r := range raw {
		row, ok := r.(map[string]any)
		require.True(t, ok, "item decodes to an object: %v", r)
		path, _ := row["path"].(string)
		action, _ := row["action"].(string)
		require.NotEmpty(t, path, "row has a path: %v", row)
		require.NotEmpty(t, action, "row has an action: %v", row)
		out = append(out, setupFile{path: path, action: action})
	}
	return out
}

// rowFor returns the row whose path ends with rel (receipt paths may be
// absolute), failing when none does.
func rowFor(t *testing.T, rows []setupFile, rel string) setupFile {
	t.Helper()
	for _, r := range rows {
		if strings.HasSuffix(filepath.ToSlash(r.path), rel) {
			return r
		}
	}
	t.Fatalf("no receipt row for %s in %v", rel, rows)
	return setupFile{}
}

func TestSetupAXI_InitPipedReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := execPiped(t, "init", "--offline")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, false, m["already_initialized"], "a fresh workspace is definitively not initialized")
	rows := decodeSetupRows(t, m)
	assert.EqualValues(t, len(rows), m["count"])
	assert.Equal(t, "created", rowFor(t, rows, ".atcr/config.yaml").action)
	assert.Equal(t, "created", rowFor(t, rows, ".atcr/.gitignore").action)
	assert.Equal(t, "created", rowFor(t, rows, ".atcr/personas/_base.md").action)
	assert.FileExists(t, filepath.Join(".atcr", "config.yaml"))

	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr quickstart", "the next command is in help[]")
	assert.NotContains(t, stdout, "Initialized atcr workspace:", "no human report on the agent path")
	assert.NotContains(t, stdout, "Next:", "no human Next: line on the agent path")
}

func TestSetupAXI_InitHumanUnchanged(t *testing.T) {
	t.Run("--human", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		code, stdout, stderr := execPiped(t, "init", "--offline", "--human")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Contains(t, stdout, "Initialized atcr workspace:")
		assert.Contains(t, stdout, "Next: define providers and agents")
		assert.NotContains(t, stdout, "ok: true")
	})
	t.Run("ATCR_FORMAT=text", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		t.Setenv("ATCR_FORMAT", "text")
		code, stdout, stderr := execPiped(t, "init", "--offline")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Contains(t, stdout, "Initialized atcr workspace:")
		assert.NotContains(t, stdout, "ok: true")
	})
}

func TestSetupAXI_InitForceSkipsEditedPersona(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	require.NoError(t, runInit(".", false, &bytes.Buffer{}, &bytes.Buffer{}))
	persona := filepath.Join(".atcr", "personas", "bruce.md")
	require.NoError(t, os.WriteFile(persona, []byte("EDITED BY USER"), 0o644))

	code, stdout, stderr := execPiped(t, "init", "--offline", "--force")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["already_initialized"])
	rows := decodeSetupRows(t, m)
	assert.Equal(t, "overwritten", rowFor(t, rows, ".atcr/config.yaml").action)
	assert.Equal(t, "skipped", rowFor(t, rows, "bruce.md").action, "a preserved persona is reported as skipped")

	data, err := os.ReadFile(persona)
	require.NoError(t, err)
	assert.Equal(t, "EDITED BY USER", string(data), "the hand edit survives")
}

func TestSetupAXI_InitExistingWithoutForceIsStructuredError(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	require.NoError(t, runInit(".", false, &bytes.Buffer{}, &bytes.Buffer{}))
	code, stdout, stderr := mainPiped(t, "init", "--offline")
	assert.Equal(t, exitUsage, code)
	assert.Empty(t, stderr, "the error document replaces the stderr line")
	doc := errorDoc(t, stdout, exitUsage)
	msg, _ := doc["message"].(string)
	assert.Contains(t, msg, "--force")
}

func TestSetupAXI_RefreshPiped(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	require.NoError(t, runInit(".", false, &bytes.Buffer{}, &bytes.Buffer{}))
	persona := filepath.Join(".atcr", "personas", "bruce.md")
	require.NoError(t, os.WriteFile(persona, []byte("EDITED BY USER"), 0o644))

	t.Run("dry-run", func(t *testing.T) {
		code, stdout, stderr := execPiped(t, "init", "--refresh-personas", "--dry-run")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		m := decodeAXI(t, stdout)
		assert.Equal(t, true, m["ok"])
		rows := decodeSetupRows(t, m)
		assert.Equal(t, "would-refresh", rowFor(t, rows, "bruce.md").action)
		data, err := os.ReadFile(persona)
		require.NoError(t, err)
		assert.Equal(t, "EDITED BY USER", string(data), "a dry run writes nothing")
	})

	t.Run("refresh", func(t *testing.T) {
		code, stdout, stderr := execPiped(t, "init", "--refresh-personas")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		m := decodeAXI(t, stdout)
		rows := decodeSetupRows(t, m)
		assert.Equal(t, "refreshed", rowFor(t, rows, "bruce.md").action)
		data, err := os.ReadFile(persona)
		require.NoError(t, err)
		assert.NotEqual(t, "EDITED BY USER", string(data))
	})

	t.Run("current is the definitive empty state", func(t *testing.T) {
		code, stdout, stderr := execPiped(t, "init", "--refresh-personas")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		m := decodeAXI(t, stdout)
		assert.EqualValues(t, 0, m["count"])
		assert.NotContains(t, m, "items")
		help, _ := m["help"].([]any)
		assert.NotEmpty(t, help, "the empty state says what to do")
	})
}

func TestSetupAXI_QuickstartPipedReceipt(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := execPiped(t, "quickstart", "--offline")
	require.Equal(t, 0, code, "stderr: %s", stderr)

	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, false, m["already_initialized"])
	rows := decodeSetupRows(t, m)
	assert.Equal(t, "created", rowFor(t, rows, ".atcr/config.yaml").action)
	assert.Equal(t, "created", rowFor(t, rows, ".config/atcr/registry.yaml").action)
	assert.Equal(t, "created", rowFor(t, rows, ".github/workflows/atcr.yml").action)

	help, _ := m["help"].([]any)
	assert.Contains(t, help, "export LLM_SYNTHETIC_API_KEY=<your-key>", "the export hint rides in help[]")
	assert.Contains(t, help, "atcr review")
	assert.NotContains(t, stdout, "Paste your API key", "no prompt on the agent path")
	assert.NotContains(t, stdout, "Sign up for a", "no human wizard prose on the agent path")
}

// An agent runs piped quickstart with stdin an open pipe it never writes to:
// the command must exit 0 with its receipt, never waiting on stdin.
func TestSetupAXI_QuickstartNeverWaitsOnStdin(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })

	type result struct {
		code           int
		stdout, stderr string
	}
	done := make(chan result, 1)
	go func() {
		code, stdout, stderr := execPipedIn(t, r, "quickstart", "--offline")
		done <- result{code, stdout, stderr}
	}()
	select {
	case got := <-done:
		require.Equal(t, 0, got.code, "stderr: %s", got.stderr)
		m := decodeAXI(t, got.stdout)
		assert.Equal(t, true, m["ok"])
	case <-time.After(10 * time.Second):
		_ = w.Close()
		<-done
		t.Fatal("piped quickstart blocked reading stdin")
	}
}

// Exception 14: the AXI surfaces do not prompt. Even with a terminal on
// stdin, an AXI quickstart collects its receipt and never reads stdin; the
// human path with the same terminal stdin still prompts. It calls runQuickstart
// so the pipe can stand in for a terminal through quickstartOpts.
func TestSetupAXI_QuickstartTerminalStdinStillNoPrompt(t *testing.T) {
	isolate(t)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	terminal := func(*os.File) bool { return true }

	var rep quickstartReport
	out := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- runQuickstart(quickstartOpts{
			dir: ".", in: r, isTerminal: terminal, out: out, errOut: &bytes.Buffer{}, axi: true, report: &rep,
		})
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
		assert.NotContains(t, out.String(), "Paste your API key", "AXI never prompts, even with a terminal on stdin")
		assert.NotContains(t, out.String(), "stdin is not a terminal", "the AXI guard skips the prompt, not the terminal check")
		assert.Equal(t, "LLM_SYNTHETIC_API_KEY", rep.keyEnv, "the receipt still gets its export hint")
	case <-time.After(10 * time.Second):
		_ = w.Close()
		<-done
		t.Fatal("AXI quickstart blocked reading a terminal stdin")
	}

	t.Run("human path still prompts", func(t *testing.T) {
		isolate(t)
		// Answer the key prompt and skip the profile prompt, so the human wizard
		// proves the terminal path still reads.
		_, err := w.Write([]byte("MYSECRETKEY\n\n"))
		require.NoError(t, err)
		out := &bytes.Buffer{}
		require.NoError(t, runQuickstart(quickstartOpts{
			dir: ".", in: r, isTerminal: terminal, out: out, errOut: &bytes.Buffer{},
		}))
		assert.Contains(t, out.String(), "Paste your API key", "the human wizard keeps its prompt")
		assert.Contains(t, out.String(), "export LLM_SYNTHETIC_API_KEY=******", "the answer was read")
		assert.NotContains(t, out.String(), "MYSECRETKEY", "the key stays masked off a terminal stdout")
	})
}

// The command itself must supply the real terminal check: with a terminal on
// stdin, `atcr quickstart --human` prompts. The master side of a Linux pty is a
// terminal, and what is written to it echoes back as the answer to the prompt.
func TestSetupAXI_QuickstartHumanPromptsOnRealTerminal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a Linux pty")
	}
	isolate(t)
	clearOutputModeEnv(t)
	tty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("no pty here: %v", err)
	}
	t.Cleanup(func() { _ = tty.Close() })
	_, err = tty.Write([]byte("\n"))
	require.NoError(t, err)

	code, stdout, stderr := execPipedIn(t, tty, "quickstart", "--offline", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Paste your API key")
	assert.Contains(t, stdout, "No problem. When you have a key")
}

func TestSetupAXI_QuickstartHumanUnchanged(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := execPiped(t, "quickstart", "--offline", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "Initialized atcr workspace:")
	assert.Contains(t, stdout, "Sign up for a")
	assert.Contains(t, stdout, "export LLM_SYNTHETIC_API_KEY=<your-key>")
	assert.NotContains(t, stdout, "ok: true")
}

func TestSetupAXI_QuickstartLayersAlreadyInitialized(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	require.NoError(t, runInit(".", false, &bytes.Buffer{}, &bytes.Buffer{}))
	code, stdout, stderr := execPiped(t, "quickstart", "--offline")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["already_initialized"], "layering onto an existing workspace is a definitive state")
	rows := decodeSetupRows(t, m)
	for _, r := range rows {
		assert.NotEqual(t, ".atcr/config.yaml", filepath.ToSlash(r.path), "the init step is skipped, not re-reported")
	}
	assert.Equal(t, "created", rowFor(t, rows, ".github/workflows/atcr.yml").action)
}

func TestSetupAXI_QuickstartLocalPreset(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := execPiped(t, "quickstart", "--offline", "--preset", "local")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "local-32gb", m["preset"], "the resolved preset is named")
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "export OLLAMA_API_KEY=local-no-key-needed")
	assert.NotContains(t, stdout, "Paste your API key")
}

func TestSetupAXI_SkillExportPiped(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	// A destination with a space and TOON punctuation: each path stays one value.
	dest := filepath.Join(t.TempDir(), "my skills, v2")
	code, stdout, stderr := execPiped(t, "skill", "export", "--dest", dest)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, dest, m["dest"])
	rows := decodeSetupRows(t, m)
	assert.EqualValues(t, len(rows), m["count"])
	assert.Equal(t, "written", rowFor(t, rows, "SKILL.md").action)
	assert.FileExists(t, filepath.Join(dest, "SKILL.md"))
	help, _ := m["help"].([]any)
	assert.NotEmpty(t, help)
	assert.NotContains(t, stdout, "Point your agent at", "no human prose on the agent path")

	t.Run("--human", func(t *testing.T) {
		code, stdout, stderr := execPiped(t, "skill", "export", "--dest", dest, "--force", "--human")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Contains(t, stdout, "Exported")
		assert.Contains(t, stdout, "Point your agent at")
		assert.NotContains(t, stdout, "ok: true")
	})
}

func TestSetupAXI_SkillBarePiped(t *testing.T) {
	isolate(t)
	clearOutputModeEnv(t)
	code, stdout, stderr := execPiped(t, "skill")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	help, _ := m["help"].([]any)
	assert.Contains(t, help, "atcr skill export", "the bare group points at the export")

	t.Run("--human", func(t *testing.T) {
		code, stdout, stderr := execPiped(t, "skill", "--human")
		require.Equal(t, 0, code, "stderr: %s", stderr)
		assert.Contains(t, stdout, "Usage:")
		assert.NotContains(t, stdout, "ok: true")
	})
}

// A lone hand-edited <name>.md (no sibling .yaml) trips the never-overwrite
// guard: the receipt's skipped row must name the file that exists, not the
// absent .yaml.
func TestSetupAXI_CommunitySkipRowNamesTheExistingFile(t *testing.T) {
	isolate(t)
	index := `[{"name":"owasp","version":"1.2.0","description":"sec","path":"owasp.yaml","provider":"anthropic","model":"claude-sonnet-4-6"}]`
	srv := unitServer(t, index, map[string]string{
		"/owasp.yaml": communityUnitYAML,
		"/owasp.md":   communityUnitMD,
	})
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "owasp.md"), []byte("EDITED"), 0o644))
	files, err := installCommunityPersonasReport(srv.Client(), srv.URL, dest, []string{"owasp"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, filepath.Join(dest, "owasp.md"), files[0].path)
	assert.Equal(t, "skipped", files[0].action)
}

// The error paths on the agent path are the structured error document, not a
// receipt and not a stderr line.
func TestSetupAXI_ErrorPathsAreStructured(t *testing.T) {
	t.Run("skill export refuses a non-empty destination", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		dest := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dest, "keep.md"), []byte("x"), 0o644))
		code, stdout, stderr := mainPiped(t, "skill", "export", "--dest", dest)
		assert.Equal(t, exitUsage, code)
		assert.Empty(t, stderr)
		doc := errorDoc(t, stdout, exitUsage)
		msg, _ := doc["message"].(string)
		assert.Contains(t, msg, "--force")
	})
	t.Run("refresh without a workspace names init", func(t *testing.T) {
		isolate(t)
		clearOutputModeEnv(t)
		code, stdout, stderr := mainPiped(t, "init", "--refresh-personas")
		assert.Equal(t, 1, code)
		assert.Empty(t, stderr)
		doc := errorDoc(t, stdout, 1)
		msg, _ := doc["message"].(string)
		assert.Contains(t, msg, "atcr init")
	})
}

// execPipedIn is execPiped with a chosen stdin, for the never-waits and
// real-terminal cases.
func execPipedIn(t *testing.T, in io.Reader, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	var errBuf bytes.Buffer
	root := NewRootCmd()
	root.SetArgs(args)
	root.SetOut(w)
	root.SetErr(&errBuf)
	root.SetIn(in)
	execErr := root.ExecuteContext(context.Background())
	require.NoError(t, w.Close())
	out := <-done
	require.NoError(t, r.Close())
	return exitCode(execErr), string(out), errBuf.String()
}
