package cli

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Epic 165.1 T1: `atcr setup` installs the atcr skill and a session-start hook
// for every registered target, user level by default and in the repository
// with --project. Every test runs in a temp HOME (isolate).

// treeEntry is one path of a snapshotted directory tree.
type treeEntry struct {
	mode    fs.FileMode
	content string
	modTime time.Time
}

// snapshotTree records every path under root: its type, its content (a
// symlink's target) and its modification time, so a comparison catches a
// rewrite with identical bytes as well as a changed file.
func snapshotTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	out := map[string]treeEntry{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		e := treeEntry{mode: info.Mode(), modTime: info.ModTime()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			e.content = target
		case info.Mode().IsRegular():
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			e.content = string(b)
		}
		out[filepath.ToSlash(rel)] = e
		return nil
	})
	require.NoError(t, err)
	return out
}

func setupHome(t *testing.T) string {
	t.Helper()
	isolate(t)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	return home
}

func runSetupT(t *testing.T, opts setupOptions) setupReport {
	t.Helper()
	rep, err := runSetup(opts)
	require.NoError(t, err)
	return rep
}

func actionFor(t *testing.T, rep setupReport, rel string) string {
	t.Helper()
	return rowFor(t, rep.files, rel).action
}

// sessionStartCommands lists every SessionStart hook command in a Claude Code
// settings file, in order.
func sessionStartCommands(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var s struct {
		Hooks struct {
			SessionStart []struct {
				Hooks []struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"SessionStart"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(raw, &s), "settings:\n%s", raw)
	var cmds []string
	for _, g := range s.Hooks.SessionStart {
		for _, h := range g.Hooks {
			cmds = append(cmds, h.Command)
		}
	}
	return cmds
}

func TestSetup_InstallsClaudeHookAndSkillAtUserLevel(t *testing.T) {
	home := setupHome(t)
	rep := runSetupT(t, setupOptions{})

	assert.Equal(t, "user", rep.scope)
	assert.True(t, rep.changed)
	settings := filepath.Join(home, ".claude", "settings.json")
	assert.Equal(t, []string{"atcr --axi"}, sessionStartCommands(t, settings))
	assert.Equal(t, "created", actionFor(t, rep, ".claude/settings.json"))

	skill, err := os.ReadFile(filepath.Join(home, ".claude", "skills", "atcr", "SKILL.md"))
	require.NoError(t, err)
	assert.Contains(t, string(skill), "name: atcr")
	assert.Equal(t, "created", actionFor(t, rep, ".claude/skills/atcr/SKILL.md"))
}

func TestSetup_DryRunWritesNothing(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{dryRun: true})

	assert.Equal(t, before, snapshotTree(t, home), "dry run must write nothing")
	// Every file a real run would write is listed.
	assert.Equal(t, "would-create", actionFor(t, rep, ".claude/settings.json"))
	assert.Equal(t, "would-create", actionFor(t, rep, ".claude/skills/atcr/SKILL.md"))
	assert.Equal(t, "would-create", actionFor(t, rep, ".claude/"+setupManifestName))
	real := runSetupT(t, setupOptions{})
	assert.Len(t, rep.files, len(real.files), "dry run lists the same files as the real run")
}

func TestSetup_SecondRunChangesNothing(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{})
	before := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{})

	assert.False(t, rep.changed)
	assert.Equal(t, before, snapshotTree(t, home), "a second run rewrites nothing")
	for _, f := range rep.files {
		assert.Equal(t, "unchanged", f.action, f.path)
	}
}

func TestSetup_RefusesHomeAsCwd(t *testing.T) {
	for _, project := range []bool{false, true} {
		home := setupHome(t)
		t.Chdir(home)
		before := snapshotTree(t, home)

		_, err := runSetup(setupOptions{project: project})
		require.Error(t, err, "project=%v", project)
		assert.Contains(t, err.Error(), "home directory")
		assert.Equal(t, before, snapshotTree(t, home))
	}
}

func TestSetup_RefusesSymlinkedAgentDirs(t *testing.T) {
	cases := map[string]func(t *testing.T, home, elsewhere string){
		"agent dir": func(t *testing.T, home, elsewhere string) {
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".claude")))
		},
		"skills dir": func(t *testing.T, home, elsewhere string) {
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude"), 0o755))
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".claude", "skills")))
		},
		"skill dir": func(t *testing.T, home, elsewhere string) {
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude", "skills"), 0o755))
			require.NoError(t, os.Symlink(elsewhere, filepath.Join(home, ".claude", "skills", "atcr")))
		},
		"settings file": func(t *testing.T, home, elsewhere string) {
			target := filepath.Join(elsewhere, "settings.json")
			require.NoError(t, os.WriteFile(target, []byte("{}\n"), 0o644))
			require.NoError(t, os.MkdirAll(filepath.Join(home, ".claude"), 0o755))
			require.NoError(t, os.Symlink(target, filepath.Join(home, ".claude", "settings.json")))
		},
	}
	for name, arrange := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			elsewhere := t.TempDir()
			arrange(t, home, elsewhere)
			beforeHome, beforeElsewhere := snapshotTree(t, home), snapshotTree(t, elsewhere)

			for _, opts := range []setupOptions{{}, {dryRun: true}, {uninstall: true}} {
				_, err := runSetup(opts)
				require.Error(t, err, "%+v", opts)
				assert.Contains(t, err.Error(), "symlink", "%+v", opts)
			}
			assert.Equal(t, beforeHome, snapshotTree(t, home))
			assert.Equal(t, beforeElsewhere, snapshotTree(t, elsewhere), "nothing is written through the link")
		})
	}
}

func TestSetup_RefusesUnmergeableSettings(t *testing.T) {
	cases := map[string]string{
		"invalid JSON":             `{"hooks": {`,
		"not an object":            `[1, 2]`,
		"hooks not an object":      `{"hooks": []}`,
		"SessionStart not a list":  `{"hooks": {"SessionStart": {"hooks": []}}}`,
		"SessionStart null":        `{"hooks": {"SessionStart": null}}`,
		"trailing data":            `{} {}`,
		"SessionStart is a string": `{"hooks": {"SessionStart": "atcr --axi"}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			settings := filepath.Join(home, ".claude", "settings.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
			require.NoError(t, os.WriteFile(settings, []byte(body), 0o600))
			before := snapshotTree(t, home)

			for _, opts := range []setupOptions{{}, {uninstall: true}} {
				_, err := runSetup(opts)
				require.Error(t, err, "%+v", opts)
				assert.Contains(t, err.Error(), "refusing", "%+v", opts)
				assert.Contains(t, err.Error(), settings, "%+v", opts)
			}
			// Left byte-identical, and nothing else (the skill) was written:
			// every target is planned before any file is.
			assert.Equal(t, before, snapshotTree(t, home))
		})
	}
}

func TestSetup_MergesIntoExistingSettings(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
	orig := `{
  "model": "opus",
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {
            "type": "command",
            "command": "echo hi"
          }
        ]
      }
    ],
    "Stop": []
  },
  "env": {
    "A": "<b>"
  }
}
`
	require.NoError(t, os.WriteFile(settings, []byte(orig), 0o600))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "updated", actionFor(t, rep, ".claude/settings.json"))
	assert.Equal(t, []string{"echo hi", "atcr --axi"}, sessionStartCommands(t, settings))

	raw, err := os.ReadFile(settings)
	require.NoError(t, err)
	got := string(raw)
	// Key order and the user's values survive; HTML-ish strings are not escaped.
	assert.Less(t, strings.Index(got, `"model"`), strings.Index(got, `"hooks"`))
	assert.Less(t, strings.Index(got, `"hooks"`), strings.Index(got, `"env"`))
	assert.Contains(t, got, `"A": "<b>"`)
	assert.Contains(t, got, `"Stop": []`)
	info, err := os.Stat(settings)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm(), "the file's mode is kept")
}

// A user-formatted settings file that already holds the hook is left
// byte-for-byte alone; re-indenting setup's own output would hide this.
func TestSetup_LeavesHandFormattedSettingsWithHookAlone(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
	orig := "{\n\t\"hooks\": {\"SessionStart\": [\n\t\t{\"hooks\": [{\"type\":\"command\",\"command\":\"atcr --axi\"}]}\n\t]}\n}\n"
	require.NoError(t, os.WriteFile(settings, []byte(orig), 0o644))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "unchanged", actionFor(t, rep, ".claude/settings.json"))
	raw, err := os.ReadFile(settings)
	require.NoError(t, err)
	assert.Equal(t, orig, string(raw))
}

func TestSetup_RefusesNonDirectoryAndNonFileInTheWay(t *testing.T) {
	cases := map[string]struct {
		arrange func(t *testing.T, claude string)
		want    string
	}{
		"file where a dir goes": {
			arrange: func(t *testing.T, claude string) {
				require.NoError(t, os.WriteFile(filepath.Join(claude, "skills"), []byte("x"), 0o644))
			},
			want: "skills is not a directory; refusing to write beneath it",
		},
		"dir where a file goes": {
			arrange: func(t *testing.T, claude string) {
				require.NoError(t, os.MkdirAll(filepath.Join(claude, "skills", "atcr", "SKILL.md"), 0o755))
			},
			want: "SKILL.md exists and is not a regular file; refusing to replace it",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := setupHome(t)
			claude := filepath.Join(home, ".claude")
			require.NoError(t, os.MkdirAll(claude, 0o755))
			tc.arrange(t, claude)
			before := snapshotTree(t, home)

			_, err := runSetup(setupOptions{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, before, snapshotTree(t, home))
		})
	}
}

// settings.json is read before it is planned, so a directory there is refused
// by the read, naming the path, before planSetupWrite's regular-file check.
func TestSetup_RefusesDirectoryAtSettingsJSON(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(settings, 0o755))
	before := snapshotTree(t, home)

	for _, opts := range []setupOptions{{}, {dryRun: true}, {uninstall: true}} {
		_, err := runSetup(opts)
		require.Error(t, err, "%+v", opts)
		assert.Contains(t, err.Error(), "reading "+settings+":", "%+v", opts)
		assert.Equal(t, before, snapshotTree(t, home), "%+v", opts)
	}
}

func TestSetup_RepairsDuplicateHookEntries(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
	require.NoError(t, os.WriteFile(settings, []byte(`{"hooks":{"SessionStart":[
		{"hooks":[{"type":"command","command":"atcr --axi"},{"type":"command","command":"echo keep"}]},
		{"hooks":[{"type":"command","command":"atcr --axi"}]}
	]}}`), 0o644))

	runSetupT(t, setupOptions{})
	assert.Equal(t, []string{"atcr --axi", "echo keep"}, sessionStartCommands(t, settings))
}

func TestSetup_UninstallLeavesNothingSetupWrote(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{})

	dry := runSetupT(t, setupOptions{uninstall: true, dryRun: true})
	assert.Equal(t, "would-remove", actionFor(t, dry, ".claude/settings.json"))
	assert.Equal(t, "would-remove", actionFor(t, dry, ".claude/skills/atcr/SKILL.md"))
	installed := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{uninstall: true})
	assert.True(t, rep.changed)
	assert.Equal(t, "removed", actionFor(t, rep, ".claude/settings.json"))
	assert.NotEqual(t, installed, snapshotTree(t, home))
	// Setup created ~/.claude itself here, so nothing at all is left.
	after := snapshotTree(t, home)
	for k := range after {
		_, ok := before[k]
		assert.True(t, ok, "uninstall left %s behind", k)
	}
	assert.Len(t, after, len(before))

	again := runSetupT(t, setupOptions{uninstall: true})
	assert.False(t, again.changed, "a second uninstall changes nothing")
}

func TestSetup_UninstallKeepsPreexistingSettings(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
	// A pre-existing file holding only an empty object: uninstall must still
	// keep it, since setup did not create it.
	for _, orig := range []string{"{}\n", "{\n  \"model\": \"opus\"\n}\n"} {
		require.NoError(t, os.WriteFile(settings, []byte(orig), 0o644))

		runSetupT(t, setupOptions{})
		assert.Equal(t, []string{"atcr --axi"}, sessionStartCommands(t, settings))
		rep := runSetupT(t, setupOptions{uninstall: true})
		assert.Equal(t, "updated", actionFor(t, rep, ".claude/settings.json"))

		raw, err := os.ReadFile(settings)
		require.NoError(t, err)
		assert.Equal(t, orig, string(raw), "a settings file setup did not create stays, without setup's entry")
		_, err = os.Stat(filepath.Join(home, ".claude", "skills", "atcr"))
		assert.True(t, os.IsNotExist(err), "the skill is removed")
		_, err = os.Stat(filepath.Join(home, ".claude", setupManifestName))
		assert.True(t, os.IsNotExist(err), "the manifest is removed")
		_, err = os.Stat(filepath.Join(home, ".claude"))
		assert.NoError(t, err, "a pre-existing agent dir stays")
	}
}

func TestSetup_UninstallKeepsUserAdditionsToCreatedSettings(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{})
	settings := filepath.Join(home, ".claude", "settings.json")
	// The user adds their own key and hook to the file setup created.
	require.NoError(t, os.WriteFile(settings, []byte(`{"model":"opus","hooks":{"SessionStart":[
		{"hooks":[{"type":"command","command":"atcr --axi"}]},
		{"hooks":[{"type":"command","command":"echo mine"}]}]}}`), 0o644))
	userFile := filepath.Join(home, ".claude", "skills", "atcr", "NOTES.md")
	require.NoError(t, os.WriteFile(userFile, []byte("mine"), 0o644))

	runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, []string{"echo mine"}, sessionStartCommands(t, settings))
	raw, err := os.ReadFile(settings)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"model": "opus"`)
	assert.FileExists(t, userFile, "a file setup did not write stays, and so does its directory")
	assert.NoFileExists(t, filepath.Join(home, ".claude", "skills", "atcr", "SKILL.md"))
}

func TestSetup_ProjectWritesInTheRepositoryOnly(t *testing.T) {
	home := setupHome(t)
	repo := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(repo, ".git"), 0o755))
	sub := filepath.Join(repo, "pkg")
	require.NoError(t, os.Mkdir(sub, 0o755))
	t.Chdir(sub)
	beforeHome := snapshotTree(t, home)

	rep := runSetupT(t, setupOptions{project: true})
	assert.Equal(t, "project", rep.scope)
	assert.Equal(t, beforeHome, snapshotTree(t, home), "--project never touches HOME")
	assert.Equal(t, []string{"atcr --axi"},
		sessionStartCommands(t, filepath.Join(repo, ".claude", "settings.json")))
	assert.FileExists(t, filepath.Join(repo, ".claude", "skills", "atcr", "SKILL.md"))

	runSetupT(t, setupOptions{project: true, uninstall: true})
	_, err := os.Stat(filepath.Join(repo, ".claude"))
	assert.True(t, os.IsNotExist(err), "uninstall removes the agent dir setup created")
}

func TestSetup_UnknownTargetIsUsageError(t *testing.T) {
	setupHome(t)
	_, err := runSetup(setupOptions{targets: []string{"nope"}})
	require.Error(t, err)
	assert.Equal(t, exitUsage, exitCode(err))
	assert.Contains(t, err.Error(), "claude")
}

func TestSetup_ClaudeSkillPathFollowsSkillHarnesses(t *testing.T) {
	s := setupScope{root: "/r"}
	assert.Equal(t, filepath.FromSlash("skills/atcr"), setupSkillRel("claude", ".claude", s))
	s.project = true
	assert.Equal(t, filepath.FromSlash("skills/atcr"), setupSkillRel("claude", ".claude", s))
}

func TestSetup_HookTemplateRunsTheHomeView(t *testing.T) {
	var g struct {
		Hooks []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"hooks"`
	}
	require.NoError(t, json.Unmarshal(claudeHookTemplate, &g))
	require.Len(t, g.Hooks, 1)
	assert.Equal(t, "command", g.Hooks[0].Type)
	assert.Equal(t, setupHookCommand, g.Hooks[0].Command)
	assert.Equal(t, "atcr --axi", setupHookCommand)
}

func TestSetup_CommandPrintsReceipt(t *testing.T) {
	home := setupHome(t)
	clearOutputModeEnv(t)
	before := snapshotTree(t, home)

	code, stdout, stderr := execPiped(t, "setup", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, before, snapshotTree(t, home))
	m := decodeAXI(t, stdout)
	assert.Equal(t, true, m["ok"])
	assert.Equal(t, "user", m["scope"])
	assert.Equal(t, true, m["dry_run"])
	rows := decodeSetupRows(t, m)
	assert.Equal(t, "would-create", rowFor(t, rows, ".claude/settings.json").action)

	code, stdout, stderr = execPiped(t, "setup", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "created")
	assert.Contains(t, stdout, filepath.Join(home, ".claude", "settings.json"))

	code, _, stderr = execPiped(t, "setup", "--target", "bogus")
	assert.Equal(t, exitUsage, code, "stderr: %s", stderr)
}

// A HOME that is itself a symlink (macOS's /var -> /private/var temp dirs,
// a home on another volume) is not an agent dir: only the paths from the
// agent dir down are refused when linked.
func TestSetup_SymlinkedHomeIsNotRefused(t *testing.T) {
	isolate(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "home")
	require.NoError(t, os.Symlink(real, link))
	t.Setenv("HOME", link)

	runSetupT(t, setupOptions{})
	assert.FileExists(t, filepath.Join(real, ".claude", "settings.json"))
	runSetupT(t, setupOptions{uninstall: true})
	assert.NoDirExists(t, filepath.Join(real, ".claude"))
}

func TestSetup_KeepsOddlyShapedSessionStartGroups(t *testing.T) {
	home := setupHome(t)
	settings := filepath.Join(home, ".claude", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(settings), 0o755))
	// A group that is not an object, one whose hooks is not a list, and an
	// entry with no command are the user's: kept as read, never parsed away.
	require.NoError(t, os.WriteFile(settings, []byte(`{"hooks":{"SessionStart":[
		"odd", {"hooks": "nope"}, {"hooks": [{"type": "prompt"}, 7]}]}}`), 0o644))

	runSetupT(t, setupOptions{})
	runSetupT(t, setupOptions{uninstall: true})
	raw, err := os.ReadFile(settings)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(raw, &got))
	groups := got["hooks"].(map[string]any)["SessionStart"].([]any)
	assert.Equal(t, []any{"odd", map[string]any{"hooks": "nope"},
		map[string]any{"hooks": []any{map[string]any{"type": "prompt"}, float64(7)}}}, groups)
}

func TestSetup_RefusesCorruptManifest(t *testing.T) {
	home := setupHome(t)
	manifest := filepath.Join(home, ".claude", setupManifestName)
	require.NoError(t, os.MkdirAll(filepath.Dir(manifest), 0o755))
	require.NoError(t, os.WriteFile(manifest, []byte("{"), 0o644))
	_, err := runSetup(setupOptions{uninstall: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), manifest)

	// A manifest naming a directory outside the agent dir is refused too.
	require.NoError(t, os.WriteFile(manifest, []byte(`{"created_files":[],"created_dirs":["../x"]}`), 0o644))
	_, err = runSetup(setupOptions{uninstall: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "leaves the agent dir")
}

func TestSetup_HelpAndText(t *testing.T) {
	rep := setupReport{scope: "project", root: "/r", targets: setupTargetNames(), dryRun: true, uninstall: true, changed: true, hookOnPath: true, hookAtcr: "/bin/atcr", selfExec: "/bin/atcr"}
	assert.Equal(t, []string{"atcr setup --project --uninstall"}, setupHelp(rep))

	rep = setupReport{scope: "user", root: "/r", targets: setupTargetNames(), changed: true}
	help := setupHelp(rep)
	assert.Equal(t, "go install github.com/samestrin/atcr/cmd/atcr@latest", help[0], "atcr not on PATH: install it first")
	assert.Contains(t, help, "atcr doctor")

	cases := []struct {
		rep  setupReport
		want string
	}{
		{setupReport{scope: "user", root: "/r", uninstall: true}, "nothing to remove"},
		{setupReport{scope: "user", root: "/r", hookOnPath: true, hookAtcr: "/bin/atcr", selfExec: "/bin/atcr"}, "nothing to do"},
		{setupReport{scope: "user", root: "/r", dryRun: true, changed: true, hookOnPath: true, hookAtcr: "/bin/atcr", selfExec: "/bin/atcr"}, "dry run: nothing written"},
		{setupReport{scope: "user", root: "/r", uninstall: true, changed: true}, "removed atcr's setup"},
		{setupReport{scope: "user", root: "/r", changed: true, hookOnPath: true, hookAtcr: "/bin/atcr", selfExec: "/bin/atcr"}, "set up atcr"},
	}
	for _, c := range cases {
		var out, errOut strings.Builder
		require.NoError(t, writeSetupText(&out, &errOut, c.rep))
		assert.Contains(t, out.String(), c.want)
		assert.Empty(t, errOut.String())
	}
	var out, errOut strings.Builder
	require.NoError(t, writeSetupText(&out, &errOut, setupReport{scope: "user", root: "/r", changed: true}))
	assert.Contains(t, errOut.String(), "not on PATH")
}
