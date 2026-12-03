package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.1.1 AC5 (audit Exception 15): the session hooks setup writes run
// the bare `atcr --axi`, so setup checks that the atcr PATH resolves is the
// executable that ran setup, and reports a mismatch or an absent atcr in its
// receipt rather than only on stderr.

// fakeAtcrOnPath puts an executable named atcr in a fresh directory, makes
// that directory the whole PATH, and returns the binary's path.
func fakeAtcrOnPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "atcr")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", dir)
	return bin
}

// setupRunsAs makes setup see path as its own executable.
func setupRunsAs(t *testing.T, path string) {
	t.Helper()
	prev := setupExecutable
	setupExecutable = func() (string, error) { return path, nil }
	t.Cleanup(func() { setupExecutable = prev })
}

func TestSetupHookBinary_PathAtcrIsSetupItself(t *testing.T) {
	setupHome(t)
	bin := fakeAtcrOnPath(t)
	// The running executable reached through a symlink is still the same file.
	link := filepath.Join(t.TempDir(), "atcr")
	require.NoError(t, os.Symlink(bin, link))
	setupRunsAs(t, link)

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "ok", rep.hookCheck())
	m := decodeAXI(t, renderSetupAXI(t, rep))
	assert.Equal(t, "ok", m["hook_check"])
	assert.Equal(t, mustEvalSymlinks(t, bin), m["hook_atcr"])

	var out, errOut strings.Builder
	require.NoError(t, writeSetupText(&out, &errOut, rep))
	assert.Empty(t, errOut.String())
}

func TestSetupHookBinary_PathAtcrIsAnotherBinaryIsReported(t *testing.T) {
	setupHome(t)
	bin := fakeAtcrOnPath(t)
	self := filepath.Join(t.TempDir(), "atcr")
	require.NoError(t, os.WriteFile(self, []byte("#!/bin/sh\n"), 0o755))
	setupRunsAs(t, self)

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "mismatch", rep.hookCheck())
	m := decodeAXI(t, renderSetupAXI(t, rep))
	assert.Equal(t, "mismatch", m["hook_check"])
	assert.Equal(t, mustEvalSymlinks(t, bin), m["hook_atcr"])
	assert.Equal(t, mustEvalSymlinks(t, self), m["setup_exec"])
	help := setupHelp(rep)
	require.NotEmpty(t, help)
	assert.Equal(t, `export PATH="`+filepath.Dir(mustEvalSymlinks(t, self))+`:$PATH"`, help[0],
		"the first next step puts the atcr that ran setup first on PATH")

	var out, errOut strings.Builder
	require.NoError(t, writeSetupText(&out, &errOut, rep))
	assert.Contains(t, errOut.String(), "warning:")
	assert.Contains(t, errOut.String(), mustEvalSymlinks(t, bin))
	assert.Contains(t, errOut.String(), mustEvalSymlinks(t, self))

	// The piped command carries the same structured fields.
	code, stdout, stderr := execPiped(t, "setup", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	m = decodeAXI(t, stdout)
	assert.Equal(t, "mismatch", m["hook_check"])
}

func TestSetupHookBinary_NoAtcrOnPathIsReported(t *testing.T) {
	setupHome(t)
	t.Setenv("PATH", t.TempDir())
	setupRunsAs(t, filepath.Join(t.TempDir(), "atcr"))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "missing", rep.hookCheck())
	m := decodeAXI(t, renderSetupAXI(t, rep))
	assert.Equal(t, "missing", m["hook_check"])
	assert.Equal(t, "none", m["hook_atcr"])
	assert.Equal(t, "go install github.com/samestrin/atcr/cmd/atcr@latest", setupHelp(rep)[0])

	var out, errOut strings.Builder
	require.NoError(t, writeSetupText(&out, &errOut, rep))
	assert.Contains(t, errOut.String(), "not on PATH")
}

func TestSetupHookBinary_UninstallCarriesNoCheck(t *testing.T) {
	setupHome(t)
	t.Setenv("PATH", t.TempDir())
	rep := runSetupT(t, setupOptions{uninstall: true})
	m := decodeAXI(t, renderSetupAXI(t, rep))
	assert.NotContains(t, m, "hook_check")
	assert.NotContains(t, m, "hook_atcr")
}

func renderSetupAXI(t *testing.T, rep setupReport) string {
	t.Helper()
	var b strings.Builder
	require.NoError(t, writeAXIResult(&b, setupAXIResult(rep)))
	return b.String()
}

func mustEvalSymlinks(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	require.NoError(t, err)
	return r
}

// When setup cannot resolve its own executable it has compared nothing, so the
// receipt says unknown rather than ok, and the human output warns.
func TestSetupHookBinary_UnresolvableSelfIsUnknown(t *testing.T) {
	cases := map[string]func() (string, error){
		"os.Executable fails": func() (string, error) { return "", errors.New("no /proc") },
		// os.Executable succeeds but the path is gone (the binary's
		// directory was removed while it ran), so EvalSymlinks fails.
		"EvalSymlinks fails": func() (string, error) { return filepath.Join(t.TempDir(), "gone", "atcr"), nil },
	}
	for name, exe := range cases {
		t.Run(name, func(t *testing.T) {
			setupHome(t)
			bin := fakeAtcrOnPath(t)
			prev := setupExecutable
			setupExecutable = exe
			t.Cleanup(func() { setupExecutable = prev })

			rep := runSetupT(t, setupOptions{})
			assert.Equal(t, "unknown", rep.hookCheck())
			m := decodeAXI(t, renderSetupAXI(t, rep))
			assert.Equal(t, "unknown", m["hook_check"])
			assert.Equal(t, mustEvalSymlinks(t, bin), m["hook_atcr"])
			assert.NotContains(t, m, "setup_exec")
			for _, h := range setupHelp(rep) {
				assert.NotContains(t, h, "export PATH", "no directory to put first")
			}

			var out, errOut strings.Builder
			require.NoError(t, writeSetupText(&out, &errOut, rep))
			assert.Contains(t, errOut.String(), "warning:")
			assert.Contains(t, errOut.String(), "could not resolve")
		})
	}
}
