package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.1 T2: `atcr setup` for Codex merges a SessionStart hook into
// .codex/hooks.json and [features] hooks = true into .codex/config.toml, and
// --uninstall takes back out only what setup wrote. Every test runs in a temp
// HOME (isolate).

var codexOnly = []string{"codex"}

// codexFeaturesHooks decodes config.toml and returns features.hooks (nil
// when it is not set).
func codexFeaturesHooks(t *testing.T, path string) any {
	t.Helper()
	var cfg map[string]any
	_, err := toml.DecodeFile(path, &cfg)
	require.NoError(t, err)
	fm, _ := cfg["features"].(map[string]any)
	return fm["hooks"]
}

func writeCodexFile(t *testing.T, home, rel, content string) string {
	t.Helper()
	p := filepath.Join(home, ".codex", rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(b)
}

func TestSetupCodex_Installs(t *testing.T) {
	home := setupHome(t)
	rep := runSetupT(t, setupOptions{targets: codexOnly})

	assert.Equal(t, []string{"codex"}, rep.targets)
	assert.True(t, rep.changed)
	hooks := filepath.Join(home, ".codex", "hooks.json")
	config := filepath.Join(home, ".codex", "config.toml")
	assert.Equal(t, []string{"atcr --axi"}, sessionStartCommands(t, hooks))
	assert.Equal(t, true, codexFeaturesHooks(t, config))
	assert.Equal(t, "[features] "+codexFlagMarker+"\n"+codexFlagLine+"\n", readFileT(t, config))
	assert.FileExists(t, filepath.Join(home, ".codex", "skills", "atcr", "SKILL.md"))
	for _, rel := range []string{".codex/hooks.json", ".codex/config.toml", ".codex/skills/atcr/SKILL.md", ".codex/" + setupManifestName} {
		assert.Equal(t, "created", actionFor(t, rep, rel), rel)
	}
	assert.NoDirExists(t, filepath.Join(home, ".claude"), "--target codex touches no other agent dir")
}

func TestSetupCodex_DryRunWritesNothing(t *testing.T) {
	home := setupHome(t)
	writeCodexFile(t, home, "config.toml", "model = \"o3\"\n")
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{targets: codexOnly, dryRun: true})

	assert.Equal(t, before, snapshotTree(t, home), "dry run must write nothing")
	assert.Equal(t, "would-create", actionFor(t, rep, ".codex/hooks.json"))
	assert.Equal(t, "would-update", actionFor(t, rep, ".codex/config.toml"))
	real := runSetupT(t, setupOptions{targets: codexOnly})
	assert.Len(t, rep.files, len(real.files), "dry run lists the same files as the real run")
}

func TestSetupCodex_SecondRunChangesNothing(t *testing.T) {
	home := setupHome(t)
	writeCodexFile(t, home, "config.toml", "# mine\n[features]\nweb_search = true\n")
	runSetupT(t, setupOptions{targets: codexOnly})
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{targets: codexOnly})

	assert.False(t, rep.changed)
	assert.Equal(t, before, snapshotTree(t, home), "a second run rewrites nothing")
	for _, f := range rep.files {
		assert.Equal(t, "unchanged", f.action, f.path)
	}
}

// A config.toml with other tables and comments keeps every one of them byte
// for byte: setup adds lines and replaces at most the hooks key itself.
func TestSetupCodex_ConfigKeepsOtherTablesAndComments(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"no features table": {
			in:   "# top comment\nmodel = \"o3\"  # trailing\n\n[mcp_servers.docs]\ncommand = \"docs\"\nargs = [\n  \"[not a table]\",\n]\n",
			want: "# top comment\nmodel = \"o3\"  # trailing\n\n[mcp_servers.docs]\ncommand = \"docs\"\nargs = [\n  \"[not a table]\",\n]\n\n[features] " + codexFlagMarker + "\n" + codexFlagLine + "\n",
		},
		"no trailing newline": {
			in:   "model = \"o3\"",
			want: "model = \"o3\"\n\n[features] " + codexFlagMarker + "\n" + codexFlagLine + "\n",
		},
		"features table without hooks": {
			in:   "[features]  # flags\nweb_search = true # on\n\n[profiles.fast]\nmodel = \"mini\"\n",
			want: "[features]  # flags\n" + codexFlagLine + "\nweb_search = true # on\n\n[profiles.fast]\nmodel = \"mini\"\n",
		},
		"hooks = false": {
			in:   "[features]\n  hooks = false\nweb_search = true\n[tui]\nx = 1\n",
			want: "[features]\n  " + codexFlagLine + "\nweb_search = true\n[tui]\nx = 1\n",
		},
		"crlf": {
			in:   "[features]\r\nweb_search = true\r\n",
			want: "[features]\r\n" + codexFlagLine + "\r\nweb_search = true\r\n",
		},
		"hooks key inside a multi-line string is not the key": {
			in:   "[features]\nnote = \"\"\"\nhooks = false\n[x]\n\"\"\"\n",
			want: "[features]\n" + codexFlagLine + "\nnote = \"\"\"\nhooks = false\n[x]\n\"\"\"\n",
		},
		"four-quote closer then a bracket": {
			in:   "[features]\nnote = \"\"\"a\"\"\"\" # [\nnote2 = '''b'''' # [\n\n[other]\nk = 1\n",
			want: "[features]\n" + codexFlagLine + "\nnote = \"\"\"a\"\"\"\" # [\nnote2 = '''b'''' # [\n\n[other]\nk = 1\n",
		},
		"features header at EOF without a newline": {
			in:   "model = \"o3\"\n[features]",
			want: "model = \"o3\"\n[features]\n" + codexFlagLine + "\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			config := writeCodexFile(t, home, "config.toml", tc.in)

			rep := runSetupT(t, setupOptions{targets: codexOnly})

			assert.Equal(t, "updated", actionFor(t, rep, ".codex/config.toml"))
			assert.Equal(t, tc.want, readFileT(t, config))
			assert.Equal(t, true, codexFeaturesHooks(t, config))

			// Uninstall gives back the file the user had, byte for byte
			// (the one newline a file without one gained excepted).
			runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})
			want := tc.in
			if !strings.HasSuffix(want, "\n") {
				want += "\n"
			}
			if name == "hooks = false" {
				// The replaced key goes; an absent hooks is Codex's false.
				want = "[features]\nweb_search = true\n[tui]\nx = 1\n"
			}
			assert.Equal(t, want, readFileT(t, config))
		})
	}
}

func TestSetupCodex_UserHooksFlagIsLeftAlone(t *testing.T) {
	home := setupHome(t)
	const in = "[features]\nhooks = true # mine\n"
	config := writeCodexFile(t, home, "config.toml", in)

	rep := runSetupT(t, setupOptions{targets: codexOnly})
	assert.Equal(t, "unchanged", actionFor(t, rep, ".codex/config.toml"))
	runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})

	assert.Equal(t, in, readFileT(t, config), "a flag the user set is theirs")
}

func TestSetupCodex_UninstallRemovesOnlySetupEntries(t *testing.T) {
	home := setupHome(t)
	const hooksIn = `{"model": "x", "hooks": {"SessionStart": [{"hooks": [{"type": "command", "command": "mine"}]}], "Stop": []}}` + "\n"
	const configIn = "# keep me\n[features]\nweb_search = true\n\n[tui]\nnotifications = true\n"
	hooks := writeCodexFile(t, home, "hooks.json", hooksIn)
	config := writeCodexFile(t, home, "config.toml", configIn)
	before := snapshotTree(t, home)

	runSetupT(t, setupOptions{targets: codexOnly})
	assert.Equal(t, []string{"mine", "atcr --axi"}, sessionStartCommands(t, hooks))

	rep := runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})
	assert.True(t, rep.changed)
	assert.Equal(t, []string{"mine"}, sessionStartCommands(t, hooks))
	assert.Equal(t, configIn, readFileT(t, config))
	assert.NoFileExists(t, filepath.Join(home, ".codex", "skills", "atcr", "SKILL.md"))
	assert.NoFileExists(t, filepath.Join(home, ".codex", setupManifestName))
	// Exactly the paths the user had are left.
	after := snapshotTree(t, home)
	assert.Len(t, after, len(before))
	for k := range before {
		assert.Contains(t, after, k)
	}
}

func TestSetupCodex_UninstallLeavesNothingSetupCreated(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: codexOnly})
	dry := runSetupT(t, setupOptions{targets: codexOnly, uninstall: true, dryRun: true})
	assert.Equal(t, "would-remove", actionFor(t, dry, ".codex/hooks.json"))
	assert.Equal(t, "would-remove", actionFor(t, dry, ".codex/config.toml"))

	runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})

	assert.NoDirExists(t, filepath.Join(home, ".codex"))
	again := runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})
	assert.False(t, again.changed)
}

// A config.toml setup created but the user has since added to stays, with
// only setup's lines gone.
func TestSetupCodex_UninstallKeepsUserAdditionsToCreatedConfig(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: codexOnly})
	config := filepath.Join(home, ".codex", "config.toml")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = f.WriteString("web_search = true\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	runSetupT(t, setupOptions{targets: codexOnly, uninstall: true})

	assert.Equal(t, "[features] "+codexFlagMarker+"\nweb_search = true\n", readFileT(t, config))
	assert.Nil(t, codexFeaturesHooks(t, config))
}

func TestSetupCodex_RepairRestoresRemovedEntries(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: codexOnly})
	hooks := filepath.Join(home, ".codex", "hooks.json")
	config := filepath.Join(home, ".codex", "config.toml")
	installedConfig := readFileT(t, config)
	require.NoError(t, os.WriteFile(hooks, []byte("{}\n"), 0o644))
	require.NoError(t, os.WriteFile(config, []byte("[features] "+codexFlagMarker+"\nhooks = false\n"), 0o644))

	rep := runSetupT(t, setupOptions{targets: codexOnly})

	assert.Equal(t, "updated", actionFor(t, rep, ".codex/hooks.json"))
	assert.Equal(t, "updated", actionFor(t, rep, ".codex/config.toml"))
	assert.Equal(t, []string{"atcr --axi"}, sessionStartCommands(t, hooks))
	assert.Equal(t, installedConfig, readFileT(t, config))
}

func TestSetupCodex_RefusesMalformedFilesUntouched(t *testing.T) {
	cases := map[string]struct{ rel, content, want string }{
		"invalid toml":                {"config.toml", "[features\nhooks = ", "not valid TOML"},
		"duplicate features table":    {"config.toml", "[features]\na = 1\n[features]\nb = 2\n", "not valid TOML"},
		"features as a dotted key":    {"config.toml", "features.web_search = true\n", "outside a [features] table"},
		"features as an inline table": {"config.toml", "features = { web_search = true }\n", "outside a [features] table"},
		"features subtable only":      {"config.toml", "[features.sub]\nk = 1\n", "outside a [features] table"},
		"hooks.json invalid JSON":     {"hooks.json", "{not json", "refusing to overwrite"},
		"hooks.json non-list":         {"hooks.json", `{"hooks": {"SessionStart": {}}}`, "not a list"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			writeCodexFile(t, home, tc.rel, tc.content)
			before := snapshotTree(t, home)

			for _, opts := range []setupOptions{{}, {dryRun: true}, {targets: codexOnly}} {
				_, err := runSetup(opts)
				require.Error(t, err, "%+v", opts)
				assert.Contains(t, err.Error(), tc.want)
				// Every target is planned before any file is written.
				assert.Equal(t, before, snapshotTree(t, home), "%+v", opts)
			}
			// Those are valid TOML with nothing of setup's: uninstall has
			// nothing to take out of them. The others it refuses too.
			if tc.want != "outside a [features] table" {
				_, err := runSetup(setupOptions{targets: codexOnly, uninstall: true})
				require.Error(t, err)
				assert.Equal(t, before, snapshotTree(t, home))
			}
		})
	}
}

func TestSetupCodex_RefusesSymlinkedCodexDir(t *testing.T) {
	home := setupHome(t)
	elsewhere := t.TempDir()
	require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".codex")))
	beforeElsewhere := snapshotTree(t, elsewhere)

	_, err := runSetup(setupOptions{targets: codexOnly})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")
	assert.Equal(t, beforeElsewhere, snapshotTree(t, elsewhere))
}

func TestSetupCodex_ProjectWritesInTheRepository(t *testing.T) {
	home := setupHome(t)
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	t.Chdir(repo)

	rep := runSetupT(t, setupOptions{targets: codexOnly, project: true})

	assert.Equal(t, "project", rep.scope)
	assert.Equal(t, []string{"atcr --axi"}, sessionStartCommands(t, filepath.Join(repo, ".codex", "hooks.json")))
	assert.Equal(t, true, codexFeaturesHooks(t, filepath.Join(repo, ".codex", "config.toml")))
	assert.FileExists(t, filepath.Join(repo, ".codex", "skills", "atcr", "SKILL.md"))
	assert.NoDirExists(t, filepath.Join(home, ".codex"))
}

func TestTOMLBracketDepth_FourQuoteCloser(t *testing.T) {
	cases := []struct {
		line, open string
		depth      int
		after      string
	}{
		// The extra quotes are content: the bracket after them counts, where
		// reading the fourth quote as opening a string would hide it.
		{`a"""", [`, `"""`, 1, ""},
		{`a'''', [`, `'''`, 1, ""},
		{`a""""", [`, `"""`, 1, ""},
		{`a"""" # [`, `"""`, 0, ""},
		{`x = """a""" [`, "", 1, ""},
		{`x = """`, "", 0, `"""`},
		{`x = "[" # [`, "", 0, ""},
	}
	for _, tc := range cases {
		depth, after := tomlBracketDepth(tc.line, 0, tc.open)
		assert.Equal(t, tc.depth, depth, tc.line)
		assert.Equal(t, tc.after, after, tc.line)
	}
}

// A [features]-looking line inside a multi-line array closes what it opens,
// and an escaped quote does not close the string it is in.
func TestTOMLBracketDepth_ArraysAndEscapes(t *testing.T) {
	cases := []struct {
		line          string
		depth         int
		open          string
		wantDepth     int
		wantMultiline string
	}{
		{`args = [`, 0, "", 1, ""},
		{`  ["features"],`, 1, "", 1, ""},
		{`  [features] ]`, 1, "", 0, ""},
		{`]`, 1, "", 0, ""},
		{`a \""" [`, 0, `"""`, 0, `"""`},
		{`a \\""" [`, 0, `"""`, 1, ""},
		{`x = "a\"" [`, 0, "", 1, ""},
	}
	for _, tc := range cases {
		depth, multiline := tomlBracketDepth(tc.line, tc.depth, tc.open)
		assert.Equal(t, tc.wantDepth, depth, tc.line)
		assert.Equal(t, tc.wantMultiline, multiline, tc.line)
	}
}

// A hooks key that opens a multi-line array cannot be replaced by its line
// alone: the rest of the array is left dangling, the edit no longer decodes,
// and the file is refused untouched.
func TestSetupCodex_RefusesAnEditThatNoLongerDecodes(t *testing.T) {
	home := setupHome(t)
	config := writeCodexFile(t, home, "config.toml", "[features]\nhooks = [\n  1,\n]\n")
	before := snapshotTree(t, home)

	for _, opts := range []setupOptions{{targets: codexOnly}, {targets: codexOnly, dryRun: true}} {
		_, err := runSetup(opts)
		require.Error(t, err, "%+v", opts)
		assert.Contains(t, err.Error(), config+": cannot add [features] hooks = true by line edit (")
		assert.Equal(t, before, snapshotTree(t, home), "%+v", opts)
	}
	rep, err := runSetup(setupOptions{targets: codexOnly, uninstall: true})
	require.NoError(t, err, "no marked key: nothing of setup's to remove")
	assert.False(t, rep.changed)
	assert.Equal(t, before, snapshotTree(t, home))
}

// The line scanner finds a "[features]" header with a plain match, so one
// inside another table's multi-line string is misread. The decode-and-compare
// check after each edit is what refuses it; these configs reach that check
// and nothing else, so deleting either refusal turns this test red.
func TestSetupCodex_RefusesAnEditThatChangesOtherKeys(t *testing.T) {
	cases := map[string]struct {
		content      string
		installErr   string
		uninstallErr string // "" when uninstall finds nothing of setup's
	}{
		"features header inside a string": {
			content:    "[tui]\nnote = \"\"\"\n[features]\n\"\"\"\n",
			installErr: "cannot add [features] hooks = true without changing other keys",
		},
		"setup's lines inside a string": {
			content:      "[tui]\nnote = \"\"\"\n[features] " + codexFlagMarker + "\n" + codexFlagLine + "\n\"\"\"\n",
			installErr:   "cannot add [features] hooks = true without changing other keys",
			uninstallErr: "cannot remove setup's [features] hooks = true without changing other keys",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			writeCodexFile(t, home, "config.toml", tc.content)
			before := snapshotTree(t, home)

			for _, opts := range []setupOptions{{targets: codexOnly}, {targets: codexOnly, dryRun: true}} {
				_, err := runSetup(opts)
				require.Error(t, err, "%+v", opts)
				assert.Contains(t, err.Error(), tc.installErr)
				assert.Equal(t, before, snapshotTree(t, home), "%+v", opts)
			}
			for _, opts := range []setupOptions{{targets: codexOnly, uninstall: true}, {targets: codexOnly, uninstall: true, dryRun: true}} {
				rep, err := runSetup(opts)
				if tc.uninstallErr == "" {
					require.NoError(t, err)
					assert.False(t, rep.changed)
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.uninstallErr)
				}
				assert.Equal(t, before, snapshotTree(t, home), "%+v", opts)
			}
		})
	}
}

// Both line edits are decoded again before they are kept. Removal deletes
// only whole lines, which no input found leaves undecodable, so its refusal
// is tested here, on the step both edits share.
func TestDecodeCodexLineEdit(t *testing.T) {
	cases := []struct{ what, fix, want string }{
		{codexAddWhat, "add it by hand", "/home/u/.codex/config.toml: cannot add [features] hooks = true by line edit ("},
		{codexRemoveWhat, "remove it by hand", "/home/u/.codex/config.toml: cannot remove setup's [features] hooks = true by line edit ("},
	}
	for _, tc := range cases {
		_, err := decodeCodexLineEdit("/home/u/.codex/config.toml", []byte("[features]hooks = true\n"), tc.what, tc.fix)
		require.Error(t, err, tc.what)
		assert.True(t, strings.HasPrefix(err.Error(), tc.want), err.Error())
		assert.True(t, strings.HasSuffix(err.Error(), "); refusing to overwrite it; "+tc.fix), err.Error())

		after, err := decodeCodexLineEdit("/home/u/.codex/config.toml", []byte("[features]\nhooks = true\n"), tc.what, tc.fix)
		require.NoError(t, err, tc.what)
		assert.Equal(t, map[string]any{"features": map[string]any{"hooks": true}}, after)
	}
}

func TestCodexOnlyHooksDiffers(t *testing.T) {
	m := func(kv ...any) map[string]any {
		out := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i].(string)] = kv[i+1]
		}
		return out
	}
	cases := []struct {
		name          string
		without, with map[string]any
		wantTrue      bool
		want          bool
	}{
		{"table added", m("a", int64(1)), m("a", int64(1), "features", m("hooks", true)), true, true},
		{"key added to table", m("features", m("x", true)), m("features", m("x", true, "hooks", true)), true, true},
		{"removal, any value", m("features", m("x", true)), m("features", m("x", true, "hooks", false)), false, true},
		{"no features in with", m("a", int64(1)), m("a", int64(1)), true, false},
		{"hooks not true", m(), m("features", m("hooks", false)), true, false},
		{"hooks missing", m(), m("features", m("x", true)), true, false},
		{"other key differs", m("a", int64(1)), m("a", int64(2), "features", m("hooks", true)), true, false},
		{"other feature differs", m("features", m("x", true)), m("features", m("x", false, "hooks", true)), true, false},
		{"other keys in a new table", m(), m("features", m("x", true, "hooks", true)), true, false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, codexOnlyHooksDiffers(tc.without, tc.with, tc.wantTrue), tc.name)
	}
}

// A plain run plans every harness first, so an unmergeable Codex config stops
// the Claude Code setup too; the error says how to set up the others alone.
func TestSetupCodex_RefusalNamesTargetWorkaround(t *testing.T) {
	home := setupHome(t)
	writeCodexFile(t, home, "config.toml", "features = { web_search = true }\n")

	for _, opts := range []setupOptions{{}, {uninstall: true}} {
		_, err := runSetup(opts)
		if opts.uninstall {
			require.NoError(t, err, "nothing of setup's to remove there")
			continue
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--target claude")
		assert.NoDirExists(t, filepath.Join(home, ".claude"), "nothing was written")
	}

	_, err := runSetup(setupOptions{targets: codexOnly})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "--target", "a run that named its targets gets no hint")

	runSetupT(t, setupOptions{targets: []string{"claude"}})
	assert.FileExists(t, filepath.Join(home, ".claude", "settings.json"))
}
