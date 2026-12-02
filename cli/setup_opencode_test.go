package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.1 T3: `atcr setup` for OpenCode writes a plugin file under the
// plugins dir that setup owns whole. Every test runs in a temp HOME.

var openCodeOnly = []string{"opencode"}

func TestSetupOpenCode_InstallsPluginAndSkillAtUserLevel(t *testing.T) {
	home := setupHome(t)
	rep := runSetupT(t, setupOptions{targets: openCodeOnly})

	assert.Equal(t, []string{"opencode"}, rep.targets)
	assert.True(t, rep.changed)
	plugin := filepath.Join(home, ".config", "opencode", "plugins", "atcr.js")
	raw, err := os.ReadFile(plugin)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(raw), openCodePluginMarker), "the marker opens the file")
	assert.Contains(t, string(raw), `const command = "atcr";`)
	assert.Contains(t, string(raw), `const args = ["--axi"];`)
	assert.Equal(t, "created", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))

	assert.FileExists(t, filepath.Join(home, ".config", "opencode", "skills", "atcr", "SKILL.md"))
	assert.Equal(t, "created", actionFor(t, rep, ".config/opencode/skills/atcr/SKILL.md"))
	assert.NoDirExists(t, filepath.Join(home, ".claude"), "--target opencode writes only OpenCode's dir")
}

func TestSetupOpenCode_ProjectWritesUnderDotOpenCode(t *testing.T) {
	home := setupHome(t)
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	t.Chdir(repo)
	beforeHome := snapshotTree(t, home)

	runSetupT(t, setupOptions{project: true, targets: openCodeOnly})
	assert.Equal(t, beforeHome, snapshotTree(t, home), "--project never touches HOME")
	assert.FileExists(t, filepath.Join(repo, ".opencode", "plugins", "atcr.js"))
	assert.FileExists(t, filepath.Join(repo, ".opencode", "skills", "atcr", "SKILL.md"))

	runSetupT(t, setupOptions{project: true, targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(repo, ".opencode"), "uninstall removes the agent dir setup created")
}

func TestSetupOpenCode_DryRunWritesNothing(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{targets: openCodeOnly, dryRun: true})

	assert.Equal(t, before, snapshotTree(t, home), "dry run must write nothing")
	assert.Equal(t, "would-create", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
	assert.Equal(t, "would-create", actionFor(t, rep, ".config/opencode/"+setupManifestName))
	real := runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.Len(t, rep.files, len(real.files), "dry run lists the same files as the real run")
}

func TestSetupOpenCode_SecondRunChangesNothing(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})

	assert.False(t, rep.changed)
	assert.Equal(t, before, snapshotTree(t, home), "a second run rewrites nothing")
	assert.Equal(t, "unchanged", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
}

// setup owns a marked plugin whole: one whose bytes differ (an older
// template, a hand edit) is rewritten, keeping the file's mode.
func TestSetupOpenCode_RepairRewritesMarkedPlugin(t *testing.T) {
	home := setupHome(t)
	plugin := filepath.Join(home, ".config", "opencode", "plugins", "atcr.js")
	require.NoError(t, os.MkdirAll(filepath.Dir(plugin), 0o755))
	require.NoError(t, os.WriteFile(plugin, []byte(openCodePluginMarker+"; old\nexport default {};\n"), 0o600))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})
	assert.Equal(t, "updated", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
	raw, err := os.ReadFile(plugin)
	require.NoError(t, err)
	assert.Equal(t, openCodePlugin(), raw)
	info, err := os.Stat(plugin)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the file's mode is kept")
}

func TestSetupOpenCode_UninstallRemovesThePlugin(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{targets: openCodeOnly})

	dry := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true, dryRun: true})
	assert.Equal(t, "would-remove", actionFor(t, dry, ".config/opencode/plugins/atcr.js"))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.True(t, rep.changed)
	assert.Equal(t, "removed", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
	// Setup created ~/.config and ~/.config/opencode here, so nothing at all
	// is left: not even the parent of the agent dir.
	after := snapshotTree(t, home)
	for k := range after {
		_, ok := before[k]
		assert.True(t, ok, "uninstall left %s behind", k)
	}
	assert.Len(t, after, len(before))

	again := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.False(t, again.changed, "a second uninstall changes nothing")
}

// A ~/.config that was there before setup stays; only what setup created
// goes, and a plugin the user dropped next to setup's keeps its directory.
func TestSetupOpenCode_UninstallKeepsWhatSetupDidNotCreate(t *testing.T) {
	home := setupHome(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config"), 0o755))
	runSetupT(t, setupOptions{targets: openCodeOnly})
	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(home, ".config", "opencode"))
	assert.DirExists(t, filepath.Join(home, ".config"), "a pre-existing parent stays")

	runSetupT(t, setupOptions{targets: openCodeOnly})
	mine := filepath.Join(home, ".config", "opencode", "plugins", "mine.js")
	require.NoError(t, os.WriteFile(mine, []byte("export default {};\n"), 0o644))
	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoFileExists(t, filepath.Join(home, ".config", "opencode", "plugins", "atcr.js"))
	assert.FileExists(t, mine)
}

// The manifest's parent dirs must be parents of the agent dir: a manifest
// naming any other dir is refused rather than pruned.
func TestSetupOpenCode_RefusesManifestParentOutsideAgentPath(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	require.NoError(t, os.Mkdir(filepath.Join(home, "other"), 0o755))
	manifest := filepath.Join(home, ".config", "opencode", setupManifestName)
	for _, parent := range []string{"other", ".config/opencode", "..", ".conf"} {
		require.NoError(t, os.WriteFile(manifest, []byte(`{"created_files":[],"created_dirs":[],"created_parent_dirs":["`+parent+`"]}`), 0o644))
		before := snapshotTree(t, home)
		_, err := runSetup(setupOptions{targets: openCodeOnly, uninstall: true})
		require.Error(t, err, parent)
		assert.Contains(t, err.Error(), "not a parent of the agent dir", parent)
		assert.Equal(t, before, snapshotTree(t, home))
	}
}

// A manifest written before parents were recorded has no
// created_parent_dirs key, and setup does not add one where there are none.
func TestSetup_ManifestWithoutParentsEncodesAsBefore(t *testing.T) {
	m := setupManifest{}.merge([]string{"a"}, []string{"."}, nil)
	assert.Equal(t, "{\n  \"created_files\": [\n    \"a\"\n  ],\n  \"created_dirs\": [\n    \".\"\n  ]\n}\n", string(m.encode()))
	m = m.merge(nil, nil, []string{".config"})
	assert.Equal(t, []string{".config"}, m.Parents)
}

// A file at the plugin's path without the marker is the user's own: install
// refuses it and writes nothing at all, uninstall leaves it alone.
func TestSetupOpenCode_RefusesUnmarkedPluginFile(t *testing.T) {
	for _, body := range []string{"export default {};\n", "", "// my plugin\n" + openCodePluginMarker + "\n"} {
		home := setupHome(t)
		plugin := filepath.Join(home, ".config", "opencode", "plugins", "atcr.js")
		require.NoError(t, os.MkdirAll(filepath.Dir(plugin), 0o755))
		require.NoError(t, os.WriteFile(plugin, []byte(body), 0o644))
		before := snapshotTree(t, home)

		for _, opts := range []setupOptions{{}, {targets: openCodeOnly}, {targets: openCodeOnly, dryRun: true}} {
			_, err := runSetup(opts)
			require.Error(t, err, "%q %+v", body, opts)
			assert.Contains(t, err.Error(), plugin)
			assert.Contains(t, err.Error(), "refusing to overwrite it")
		}
		assert.Equal(t, before, snapshotTree(t, home), "nothing is written, the user's file least of all")

		rep := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
		assert.False(t, rep.changed)
		assert.Equal(t, before, snapshotTree(t, home), "uninstall leaves the user's file alone")
	}
}

func TestSetupOpenCode_RefusesSymlinkedPluginsDir(t *testing.T) {
	home := setupHome(t)
	elsewhere := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".config", "opencode"), 0o755))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".config", "opencode", "plugins")))
	beforeHome, beforeElsewhere := snapshotTree(t, home), snapshotTree(t, elsewhere)

	for _, opts := range []setupOptions{{targets: openCodeOnly}, {targets: openCodeOnly, uninstall: true}} {
		_, err := runSetup(opts)
		require.Error(t, err, "%+v", opts)
		assert.Contains(t, err.Error(), "symlink")
	}
	assert.Equal(t, beforeHome, snapshotTree(t, home))
	assert.Equal(t, beforeElsewhere, snapshotTree(t, elsewhere))
}

func TestSetupOpenCode_SkillPathFollowsSkillHarnesses(t *testing.T) {
	tgt := openCodeSetupTarget{}
	s := setupScope{root: "/r"}
	assert.Equal(t, filepath.FromSlash(".config/opencode"), tgt.agentDir(s))
	assert.Equal(t, filepath.FromSlash("skills/atcr"), setupSkillRel("opencode", tgt.agentDir(s), s))
	s.project = true
	assert.Equal(t, ".opencode", tgt.agentDir(s))
	assert.Equal(t, filepath.FromSlash("skills/atcr"), setupSkillRel("opencode", tgt.agentDir(s), s))
}

func TestSetupOpenCode_PluginRunsTheHomeView(t *testing.T) {
	p := string(openCodePlugin())
	assert.True(t, strings.HasPrefix(p, openCodePluginMarker+";"))
	assert.Equal(t, "atcr --axi", setupHookCommand, "the plugin's command and args split this")
	assert.Contains(t, p, `execFile(command, args,`)
	assert.Contains(t, p, `id: "atcr"`)
	assert.NotContains(t, p, "%!", "every template verb is filled")
}

func TestSetupOpenCode_DefaultRunSetsUpEveryTarget(t *testing.T) {
	home := setupHome(t)
	rep := runSetupT(t, setupOptions{})
	assert.Contains(t, rep.targets, "opencode")
	assert.Contains(t, rep.targets, "claude")
	assert.FileExists(t, filepath.Join(home, ".config", "opencode", "plugins", "atcr.js"))
	assert.FileExists(t, filepath.Join(home, ".claude", "settings.json"))
}
