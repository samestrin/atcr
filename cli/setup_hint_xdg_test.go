package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 176 T2: setup's refusal hint words its advice by mode and names the
// target to skip, and the user-level OpenCode dir follows XDG_CONFIG_HOME
// when it lies inside HOME, for `atcr setup` and `atcr skill export` alike.

func TestSetupTargetHint_WordsAdviceByMode(t *testing.T) {
	base := errors.New("boom")
	cases := []struct {
		name string
		opts setupOptions
		want string
	}{
		{"install", setupOptions{},
			"boom; nothing was written; to skip opencode and set up only the other harnesses, run atcr setup --target claude,codex"},
		{"dry run", setupOptions{dryRun: true},
			"boom; nothing was written; to skip opencode and set up only the other harnesses, run atcr setup --dry-run --target claude,codex"},
		{"uninstall", setupOptions{uninstall: true},
			"boom; nothing was changed; to skip opencode and change only the other harnesses, run atcr setup --uninstall --target claude,codex"},
		{"project uninstall", setupOptions{project: true, uninstall: true},
			"boom; nothing was changed; to skip opencode and change only the other harnesses, run atcr setup --project --uninstall --target claude,codex"},
		{"named targets", setupOptions{targets: []string{"opencode", "claude"}},
			"boom; nothing was written; to skip opencode and set up only the other harnesses, run atcr setup --target claude"},
		{"only the failed target named", setupOptions{targets: []string{"opencode"}},
			"boom; nothing was written (target opencode)"},
		{"only the failed target named, uninstall", setupOptions{targets: []string{"opencode"}, uninstall: true},
			"boom; nothing was changed (target opencode)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := setupTargetHint(base, "opencode", c.opts)
			assert.Equal(t, c.want, err.Error())
			assert.ErrorIs(t, err, base)
		})
	}
}

// With one registered target there is no other harness to suggest.
func TestSetupTargetHint_SoleRegisteredTarget(t *testing.T) {
	saved := setupTargets
	t.Cleanup(func() { setupTargets = saved })
	setupTargets = map[string]setupTarget{"claude": saved["claude"]}

	err := setupTargetHint(errors.New("boom"), "claude", setupOptions{})
	assert.Equal(t, "boom; nothing was written (target claude)", err.Error())
}

// A symlinked ~/.config (a dotfiles checkout) refuses the OpenCode target, and
// the refusal names the --target that skips it, in both modes.
func TestSetupOpenCode_SymlinkedConfigNamesTargetToSkip(t *testing.T) {
	home := setupHome(t)
	elsewhere := t.TempDir()
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".config")))
	before, beforeElsewhere := snapshotTree(t, home), snapshotTree(t, elsewhere)
	link := filepath.Join(home, ".config")
	refusal := link + " is a symlink; refusing to write through it (setup writes only inside real agent dirs); replace the link with a directory"

	_, err := runSetup(setupOptions{})
	require.Error(t, err)
	assert.Equal(t, refusal+"; nothing was written; to skip opencode and set up only the other harnesses, run atcr setup --target claude,codex", err.Error())

	_, err = runSetup(setupOptions{uninstall: true})
	require.Error(t, err)
	assert.Equal(t, refusal+"; nothing was changed; to skip opencode and change only the other harnesses, run atcr setup --uninstall --target claude,codex", err.Error())

	assert.Equal(t, before, snapshotTree(t, home))
	assert.Equal(t, beforeElsewhere, snapshotTree(t, elsewhere))

	runSetupT(t, setupOptions{targets: []string{"claude", "codex"}})
	assert.FileExists(t, filepath.Join(home, ".claude", "settings.json"), "the suggested command runs")
}

func TestSetupOpenCode_XDGConfigHomeInsideHome(t *testing.T) {
	home := setupHome(t)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.Empty(t, rep.warnings)
	dir := filepath.Join(home, "xdg", "opencode")
	assert.FileExists(t, filepath.Join(dir, "plugins", "atcr.js"))
	assert.FileExists(t, filepath.Join(dir, "skills", "atcr", "SKILL.md"))
	assert.NoDirExists(t, filepath.Join(home, ".config", "opencode"))

	dest, warning, err := resolveSkillDest("opencode", true, "")
	require.NoError(t, err)
	assert.Empty(t, warning)
	assert.Equal(t, filepath.Join(dir, "skills", "atcr"), dest, "setup and skill export install in one place")

	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(home, "xdg"), "uninstall removes the dirs setup created")
}

// XDG_CONFIG_HOME set to HOME itself puts the dir at ~/opencode.
func TestSetupOpenCode_XDGConfigHomeIsHome(t *testing.T) {
	home := setupHome(t)
	t.Setenv("XDG_CONFIG_HOME", home)

	runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.FileExists(t, filepath.Join(home, "opencode", "plugins", "atcr.js"))
	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(home, "opencode"))
	assert.DirExists(t, home)
}

// An unset or relative XDG_CONFIG_HOME (the XDG spec ignores a relative one)
// keeps the default ~/.config/opencode, without a warning.
func TestSetupOpenCode_XDGConfigHomeUnsetOrRelative(t *testing.T) {
	for _, v := range []string{"", "rel/config"} {
		home := setupHome(t)
		t.Setenv("XDG_CONFIG_HOME", v)
		rep := runSetupT(t, setupOptions{targets: openCodeOnly})
		assert.Empty(t, rep.warnings, "%q", v)
		assert.FileExists(t, filepath.Join(home, ".config", "opencode", "plugins", "atcr.js"), "%q", v)
	}
}

func TestSetupOpenCode_XDGConfigHomeOutsideHomeWarns(t *testing.T) {
	home := setupHome(t)
	clearOutputModeEnv(t)
	outside := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", outside)
	want := "XDG_CONFIG_HOME is " + outside + ", outside the home directory " + home +
		"; using " + filepath.Join(home, ".config", "opencode") +
		" instead, which opencode does not read while XDG_CONFIG_HOME is set; set XDG_CONFIG_HOME to a directory inside " + home + " or unset it"

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.Equal(t, []string{want}, rep.warnings)
	assert.FileExists(t, filepath.Join(home, ".config", "opencode", "plugins", "atcr.js"))
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing is written outside HOME")

	code, _, stderr := execPiped(t, "setup", "--human", "--target", "opencode", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stderr, "warning: "+want+"\n")

	code, stdout, stderr := execPiped(t, "setup", "--target", "opencode", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, want, decodeAXI(t, stdout)["warning"])

	// Claude alone never reads XDG_CONFIG_HOME, so it carries no warning.
	rep = runSetupT(t, setupOptions{targets: []string{"claude"}})
	assert.Empty(t, rep.warnings)

	dest, warning, err := resolveSkillDest("opencode", true, "")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".config", "opencode", "skills", "atcr"), dest)
	assert.Equal(t, want, warning)

	_, errOut, err := execSkillExport(t, "--harness", "opencode", "--user", "--force")
	require.NoError(t, err)
	assert.Contains(t, errOut, "warning: "+want+"\n")
}

// HOME reached through a link, with XDG_CONFIG_HOME spelled through the real
// path, is still inside HOME.
func TestSetupOpenCode_XDGConfigHomeInsideSymlinkedHome(t *testing.T) {
	isolate(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Symlink(real, link))
	t.Setenv("HOME", link)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(real, "xdg"))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.Empty(t, rep.warnings)
	assert.FileExists(t, filepath.Join(real, "xdg", "opencode", "plugins", "atcr.js"))
}
