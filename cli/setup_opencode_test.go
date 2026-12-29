package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// Setting XDG_CONFIG_HOME moves OpenCode's user dir, so an uninstall also looks
// in ~/.config/opencode, where a setup run before that installed.
func TestSetupOpenCode_UninstallFindsDefaultDirInstallAfterXDGIsSet(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	installed := snapshotTree(t, home)

	dry := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true, dryRun: true})
	assert.Equal(t, "would-remove", actionFor(t, dry, ".config/opencode/plugins/atcr.js"))
	assert.Equal(t, installed, snapshotTree(t, home), "dry run must remove nothing")

	rep := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.True(t, rep.changed)
	assert.Equal(t, []string{"opencode"}, rep.targets)
	assert.Equal(t, "removed", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
	assert.Equal(t, "removed", actionFor(t, rep, ".config/opencode/skills/atcr/SKILL.md"))
	assert.Equal(t, before, snapshotTree(t, home), "nothing setup wrote is left")
}

func TestSetupOpenCode_UninstallRemovesBothInstalls(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	runSetupT(t, setupOptions{targets: openCodeOnly})

	code, stdout, stderr := execPiped(t, "setup", "--uninstall", "--target", "opencode", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	for _, dir := range []string{"xdg", ".config"} {
		assert.Contains(t, stdout, filepath.Join(home, dir, "opencode", "plugins", "atcr.js"))
		assert.Contains(t, stdout, filepath.Join(home, dir, "opencode", "skills", "atcr", "SKILL.md"))
	}
	assert.Equal(t, before, snapshotTree(t, home), "nothing setup wrote is left")
}

// Each dir is planned under its own manifest: an edited skill file and a
// plugin without the marker stay and are listed as kept, whichever dir they
// are in, while the other install goes.
func TestSetupOpenCode_UninstallKeepsUserFilesInBothDirs(t *testing.T) {
	for _, edited := range []string{".config", "xdg"} {
		t.Run(edited, func(t *testing.T) {
			home := setupHome(t)
			runSetupT(t, setupOptions{targets: openCodeOnly})
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
			runSetupT(t, setupOptions{targets: openCodeOnly})
			plugin := filepath.Join(home, edited, "opencode", "plugins", "atcr.js")
			skill := filepath.Join(home, edited, "opencode", "skills", "atcr", "SKILL.md")
			for _, p := range []string{plugin, skill} {
				require.NoError(t, os.WriteFile(p, []byte("mine\n"), 0o644))
			}

			rep := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
			assert.Equal(t, "kept", actionFor(t, rep, edited+"/opencode/plugins/atcr.js"))
			assert.Equal(t, "kept", actionFor(t, rep, edited+"/opencode/skills/atcr/SKILL.md"))
			for _, p := range []string{plugin, skill} {
				raw, err := os.ReadFile(p)
				require.NoError(t, err)
				assert.Equal(t, "mine\n", string(raw))
			}
			other := map[string]string{".config": "xdg", "xdg": ".config"}[edited]
			assert.NoDirExists(t, filepath.Join(home, other, "opencode"))
		})
	}
}

// One dir under two spellings is planned once: XDG_CONFIG_HOME set to
// ~/.config, or to the real dir a ~/.config link leads to.
func TestSetupOpenCode_UninstallPlansOneDirOnce(t *testing.T) {
	once := func(t *testing.T, rep setupReport) {
		t.Helper()
		n := 0
		for _, f := range rep.files {
			if filepath.Base(f.path) == "atcr.js" {
				assert.Equal(t, "removed", f.action)
				n++
			}
		}
		assert.Equal(t, 1, n)
	}
	t.Run("same path", func(t *testing.T) {
		home := setupHome(t)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
		runSetupT(t, setupOptions{targets: openCodeOnly})
		once(t, runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true}))
	})
	t.Run("linked default", func(t *testing.T) {
		home := setupHome(t)
		real := filepath.Join(home, "dotfiles")
		require.NoError(t, os.Mkdir(real, 0o755))
		require.NoError(t, os.Symlink(real, filepath.Join(home, ".config")))
		t.Setenv("XDG_CONFIG_HOME", real)
		runSetupT(t, setupOptions{targets: openCodeOnly})
		once(t, runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true}))
	})
}

// A linked ~/.config with nothing of atcr's behind it does not stop the
// uninstall of the XDG dir; one that leads to an atcr install is refused by the
// symlink guard, and nothing is changed at either path.
func TestSetupOpenCode_UninstallWithLinkedDefaultConfig(t *testing.T) {
	home := setupHome(t)
	elsewhere := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(elsewhere, "opencode"), 0o755))
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".config")))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	runSetupT(t, setupOptions{targets: openCodeOnly})
	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(home, "xdg"))

	runSetupT(t, setupOptions{targets: openCodeOnly})
	plugin := filepath.Join(elsewhere, "opencode", "plugins", "atcr.js")
	require.NoError(t, os.Mkdir(filepath.Dir(plugin), 0o755))
	require.NoError(t, os.WriteFile(plugin, openCodePlugin(), 0o644))
	before := snapshotTree(t, home)
	_, err := runSetup(setupOptions{targets: openCodeOnly, uninstall: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), filepath.Join(home, ".config")+" is a symlink")
	assert.Equal(t, before, snapshotTree(t, home))
	assert.FileExists(t, plugin)
}

// --project never looks in the user's dirs, and an install writes only the
// dir OpenCode reads.
func TestSetupOpenCode_OnlyUserUninstallLooksInTheDefaultDir(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	before := snapshotTree(t, filepath.Join(home, ".config"))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly})
	for _, f := range rep.files {
		assert.True(t, strings.HasPrefix(f.path, filepath.Join(home, "xdg")), f.path)
	}
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	t.Chdir(repo)
	runSetupT(t, setupOptions{project: true, targets: openCodeOnly})
	runSetupT(t, setupOptions{project: true, targets: openCodeOnly, uninstall: true})
	assert.Equal(t, before, snapshotTree(t, filepath.Join(home, ".config")))
}

// A parent setup created (~/.config) that has since gained another tool's
// files is kept on uninstall: only the agent dir inside it goes.
func TestSetupOpenCode_UninstallKeepsCreatedParentHoldingOtherFiles(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	other := filepath.Join(home, ".config", "other", "config")
	require.NoError(t, os.MkdirAll(filepath.Dir(other), 0o755))
	require.NoError(t, os.WriteFile(other, []byte("mine"), 0o644))

	rep := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.NoDirExists(t, filepath.Join(home, ".config", "opencode"))
	assert.DirExists(t, filepath.Join(home, ".config"))
	assert.FileExists(t, other)
	for _, f := range rep.files {
		assert.NotEqual(t, filepath.Join(home, ".config"), f.path, "~/.config is not listed as removed")
	}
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
		assert.Equal(t, "kept", actionFor(t, rep, ".config/opencode/plugins/atcr.js"))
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

// openCodePluginDriver loads the plugin the way both OpenCode versions do and
// prints, as JSON, its id and what each hook pushed into the system context.
const openCodePluginDriver = `
const plugin = (await import(process.argv[1])).default;
const out = { id: plugin.id, setup: typeof plugin.setup, server: typeof plugin.server };
const hooks = await plugin.server({ directory: process.argv[2] });
const oc1 = { system: [] };
await hooks["experimental.chat.system.transform"]({ sessionID: "s1" }, oc1);
out.oc1 = oc1.system;
let hook;
await plugin.setup({
  location: { directory: process.argv[2] },
  session: { hook: async (name, fn) => { out.hookName = name; hook = fn; } },
});
const oc2 = { sessionID: "s2", system: [] };
await hook(oc2);
out.oc2 = oc2.system;
console.log(JSON.stringify(out));
`

// runOpenCodePlugin writes the plugin and a stub atcr (the script body), puts
// the stub first on PATH, and runs the plugin under node.
func runOpenCodePlugin(t *testing.T, stub string) map[string]any {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stub atcr is a shell script")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	dir := t.TempDir()
	plugin := filepath.Join(dir, "atcr.mjs")
	require.NoError(t, os.WriteFile(plugin, openCodePlugin(), 0o644))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "atcr"), []byte("#!/bin/sh\n"+stub), 0o755))
	work := filepath.Join(dir, "work")
	require.NoError(t, os.Mkdir(work, 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	cmd := exec.Command(node, "--input-type=module", "-e", openCodePluginDriver, plugin, work)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	raw, err := cmd.Output()
	require.NoError(t, err, "node: %s%s", raw, stderr.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out), "%s", raw)
	return out
}

// The plugin is executed, not grepped: under node, with a stub atcr, both the
// OpenCode 1 transform and the OpenCode 2 context hook push the stub's stdout
// for `atcr --axi`, run in the session's directory.
func TestSetupOpenCode_PluginRunsTheHomeView(t *testing.T) {
	assert.True(t, strings.HasPrefix(string(openCodePlugin()), openCodePluginMarker+";"))
	out := runOpenCodePlugin(t, `printf 'home view %s in %s\n' "$*" "$(basename "$PWD")"`+"\n")
	assert.Equal(t, "atcr", out["id"])
	assert.Equal(t, "function", out["setup"])
	assert.Equal(t, "function", out["server"])
	assert.Equal(t, "context", out["hookName"])
	assert.Equal(t, []any{"home view --axi in work"}, out["oc1"])
	assert.Equal(t, []any{map[string]any{"type": "text", "text": "home view --axi in work"}}, out["oc2"])
}

// A failing atcr yields an error line naming the failure, never an empty
// context that would read as a home view with nothing in it.
func TestSetupOpenCode_PluginReportsAFailedHomeView(t *testing.T) {
	out := runOpenCodePlugin(t, "echo 'not a repository' >&2\nexit 3\n")
	want := "error: atcr home view failed: not a repository"
	assert.Equal(t, []any{want}, out["oc1"])
	assert.Equal(t, []any{map[string]any{"type": "text", "text": want}}, out["oc2"])
}

func TestSetupOpenCode_DefaultRunSetsUpEveryTarget(t *testing.T) {
	home := setupHome(t)
	rep := runSetupT(t, setupOptions{})
	assert.Contains(t, rep.targets, "opencode")
	assert.Contains(t, rep.targets, "claude")
	assert.FileExists(t, filepath.Join(home, ".config", "opencode", "plugins", "atcr.js"))
	assert.FileExists(t, filepath.Join(home, ".claude", "settings.json"))
}
