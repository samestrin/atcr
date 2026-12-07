package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/skills"
)

// Epic 176 T1: setup owns a skill file by the sha256 it recorded in the
// manifest when it wrote the file. It rewrites or removes the file only while
// the content still has that hash; a file the user edited, before or after
// install, is left with a "kept" row. Uninstall keeps the manifest while
// anything it names is left behind, so a later uninstall can finish the job.

const claudeSkillRel = ".claude/skills/atcr/SKILL.md"

func embeddedSkillMD(t *testing.T) []byte {
	t.Helper()
	b, err := fs.ReadFile(skills.Tree, skills.SkillDir+"/SKILL.md")
	require.NoError(t, err)
	return b
}

func readManifest(t *testing.T, path string) setupManifest {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var m setupManifest
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func skillSHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Install records a sha256 for every skill file it writes, and only for those.
func TestSetupOwnership_ManifestRecordsSkillFileHashes(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{targets: []string{"claude"}})

	m := readManifest(t, filepath.Join(home, ".claude", setupManifestName))
	var want []string
	require.NoError(t, fs.WalkDir(skills.Tree, skills.SkillDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want = append(want, "skills/"+p)
		data, err := fs.ReadFile(skills.Tree, p)
		require.NoError(t, err)
		assert.Equal(t, skillSHA(data), m.Hashes["skills/"+p], p)
		return nil
	}))
	assert.Len(t, m.Hashes, len(want), "only skill files carry a hash")
	assert.NotContains(t, m.Hashes, "settings.json")
}

// A SKILL.md the user wrote before setup ran is not setup's: install leaves
// it with a "kept" row and records no hash, and uninstall leaves it too.
func TestSetupOwnership_SkillEditedBeforeInstallSurvives(t *testing.T) {
	home := setupHome(t)
	skill := filepath.Join(home, filepath.FromSlash(claudeSkillRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(skill), 0o755))
	require.NoError(t, os.WriteFile(skill, []byte("my own skill\n"), 0o644))

	dry := runSetupT(t, setupOptions{dryRun: true})
	assert.Equal(t, "kept", actionFor(t, dry, claudeSkillRel))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "kept", actionFor(t, rep, claudeSkillRel))
	assertFileContent(t, skill, "my own skill\n")
	m := readManifest(t, filepath.Join(home, ".claude", setupManifestName))
	assert.NotContains(t, m.Hashes, "skills/atcr/SKILL.md")
	assert.False(t, m.hasFile("skills/atcr/SKILL.md"))

	again := runSetupT(t, setupOptions{})
	assert.False(t, again.changed, "a kept file is not a change")
	assertFileContent(t, skill, "my own skill\n")

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "kept", actionFor(t, un, claudeSkillRel))
	assertFileContent(t, skill, "my own skill\n")
}

// A SKILL.md the user edits after setup wrote it no longer has the recorded
// hash: install and uninstall both leave it, uninstall keeps the manifest
// that still names it, and once the user deletes it a second uninstall
// removes everything setup created.
func TestSetupOwnership_SkillEditedAfterInstallSurvives(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{})
	skill := filepath.Join(home, filepath.FromSlash(claudeSkillRel))
	require.NoError(t, os.WriteFile(skill, append(embeddedSkillMD(t), "\nmy note\n"...), 0o644))
	edited, err := os.ReadFile(skill)
	require.NoError(t, err)

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "kept", actionFor(t, rep, claudeSkillRel))
	assert.False(t, rep.changed)
	assertFileContent(t, skill, string(edited))

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "kept", actionFor(t, un, claudeSkillRel))
	assertFileContent(t, skill, string(edited))
	manifest := filepath.Join(home, ".claude", setupManifestName)
	require.FileExists(t, manifest, "the manifest stays while a file it names remains")
	m := readManifest(t, manifest)
	assert.Equal(t, []string{"skills/atcr/SKILL.md"}, m.Files)
	assert.Contains(t, m.Hashes, "skills/atcr/SKILL.md")
	assert.Contains(t, m.Dirs, ".")
	assert.NoFileExists(t, filepath.Join(home, ".claude", "settings.json"))

	require.NoError(t, os.Remove(skill))
	runSetupT(t, setupOptions{uninstall: true})
	assertSamePaths(t, before, snapshotTree(t, home), "the second uninstall prunes what the first left")
}

// An unedited tree installs, updates to a new embedded version, and
// uninstalls with nothing left behind.
func TestSetupOwnership_UneditedTreeUpdatesAndUninstalls(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{})

	// Pretend an older atcr wrote an older SKILL.md and recorded its hash.
	skill := filepath.Join(home, filepath.FromSlash(claudeSkillRel))
	old := []byte("an older atcr's skill\n")
	require.NoError(t, os.WriteFile(skill, old, 0o644))
	manifest := filepath.Join(home, ".claude", setupManifestName)
	m := readManifest(t, manifest)
	m.Hashes["skills/atcr/SKILL.md"] = skillSHA(old)
	require.NoError(t, os.WriteFile(manifest, m.encode(), 0o644))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "updated", actionFor(t, rep, claudeSkillRel))
	assertFileContent(t, skill, string(embeddedSkillMD(t)))
	assert.Equal(t, skillSHA(embeddedSkillMD(t)), readManifest(t, manifest).Hashes["skills/atcr/SKILL.md"])

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "removed", actionFor(t, un, claudeSkillRel))
	assertSamePaths(t, before, snapshotTree(t, home), "nothing setup wrote is left")
}

// A manifest written before hashes were recorded owns no skill file: its
// files are left on uninstall, and a differing one on install.
func TestSetupOwnership_ManifestWithoutHashesOwnsNothing(t *testing.T) {
	home := setupHome(t)
	runSetupT(t, setupOptions{})
	manifest := filepath.Join(home, ".claude", setupManifestName)
	m := readManifest(t, manifest)
	m.Hashes = nil
	require.NoError(t, os.WriteFile(manifest, m.encode(), 0o644))
	skill := filepath.Join(home, filepath.FromSlash(claudeSkillRel))

	require.NoError(t, os.WriteFile(skill, []byte("older\n"), 0o644))
	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "kept", actionFor(t, rep, claudeSkillRel))
	assertFileContent(t, skill, "older\n")

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "kept", actionFor(t, un, claudeSkillRel))
	assertFileContent(t, skill, "older\n")
	assert.FileExists(t, manifest)
	assert.NotContains(t, readManifest(t, manifest).Hashes, "skills/atcr/SKILL.md", "an edited file is not stamped")
}

// Epic 176 fix F1: a manifest from before hashes lists the skill files setup
// created. While one still matches the embedded tree, install stamps its
// hash, so a later atcr with different content updates it and uninstall
// removes it, instead of keeping it forever.
func TestSetupOwnership_LegacyManifestStampsUneditedFiles(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{})
	manifest := filepath.Join(home, ".claude", setupManifestName)
	m := readManifest(t, manifest)
	want := m.Hashes
	require.NotEmpty(t, want)
	m.Hashes = nil
	require.NoError(t, os.WriteFile(manifest, m.encode(), 0o644))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "unchanged", actionFor(t, rep, claudeSkillRel))
	assert.Equal(t, want, readManifest(t, manifest).Hashes, "every unedited file setup created is stamped")

	// A later atcr ships a different SKILL.md: setup now owns the file, so it
	// updates it.
	env := &setupEnv{scope: setupScope{root: home}, rel: ".claude", dir: filepath.Join(home, ".claude"), manifest: readManifest(t, manifest)}
	newer := setupChange{rel: filepath.FromSlash("skills/atcr/SKILL.md"), content: []byte("a newer atcr's skill\n"), owned: true}
	plan, err := planSetupInstall(env, []byte("{}"), []setupChange{newer})
	require.NoError(t, err)
	require.Len(t, plan, 2)
	assert.Equal(t, "updated", plan[1].action)

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "removed", actionFor(t, un, claudeSkillRel))
	assertSamePaths(t, before, snapshotTree(t, home), "nothing setup wrote is left")
}

// A file identical to atcr's that the manifest does not list was the user's
// before setup ran: install does not stamp it, and uninstall leaves it.
func TestSetupOwnership_UnlistedIdenticalFileNotStamped(t *testing.T) {
	home := setupHome(t)
	skill := filepath.Join(home, filepath.FromSlash(claudeSkillRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(skill), 0o755))
	require.NoError(t, os.WriteFile(skill, embeddedSkillMD(t), 0o644))

	rep := runSetupT(t, setupOptions{})
	assert.Equal(t, "unchanged", actionFor(t, rep, claudeSkillRel))
	m := readManifest(t, filepath.Join(home, ".claude", setupManifestName))
	assert.False(t, m.hasFile("skills/atcr/SKILL.md"))
	assert.NotContains(t, m.Hashes, "skills/atcr/SKILL.md")

	again := runSetupT(t, setupOptions{})
	assert.False(t, again.changed)
	assert.NotContains(t, readManifest(t, filepath.Join(home, ".claude", setupManifestName)).Hashes, "skills/atcr/SKILL.md")

	un := runSetupT(t, setupOptions{uninstall: true})
	assert.Equal(t, "kept", actionFor(t, un, claudeSkillRel))
	assertFileContent(t, skill, string(embeddedSkillMD(t)))
}

// Row 84107c6109119199: a user file in a dir setup created keeps the dir,
// and the manifest with it, so a second uninstall prunes the dir once the
// user's file is gone.
func TestSetupOwnership_UserPluginKeepsManifestUntilItIsGone(t *testing.T) {
	home := setupHome(t)
	before := snapshotTree(t, home)
	runSetupT(t, setupOptions{targets: openCodeOnly})
	mine := filepath.Join(home, ".config", "opencode", "plugins", "mine.js")
	require.NoError(t, os.WriteFile(mine, []byte("export default {};\n"), 0o644))

	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.FileExists(t, mine)
	manifest := filepath.Join(home, ".config", "opencode", setupManifestName)
	require.FileExists(t, manifest, "the manifest stays while plugins/ does")
	m := readManifest(t, manifest)
	assert.Contains(t, m.Dirs, "plugins")
	assert.Empty(t, m.Files)
	assert.Equal(t, []string{".config"}, m.Parents)

	again := runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assert.False(t, again.changed, "nothing more to remove while the user's file stays")

	require.NoError(t, os.Remove(mine))
	runSetupT(t, setupOptions{targets: openCodeOnly, uninstall: true})
	assertSamePaths(t, before, snapshotTree(t, home), "the second uninstall prunes plugins/ and the rest")
}

// The human receipt says why a file was kept and how to get atcr's copy.
func TestSetupOwnership_TextReceiptNotesKeptFiles(t *testing.T) {
	var out, errOut bytes.Buffer
	rep := setupReport{scope: "user", root: "/h", hookOnPath: true, files: []setupFile{{path: "/h/.claude/skills/atcr/SKILL.md", action: "kept"}}}
	require.NoError(t, writeSetupText(&out, &errOut, rep))
	assert.Contains(t, out.String(), "kept")
	assert.Contains(t, errOut.String(), "/h/.claude/skills/atcr/SKILL.md")
	assert.Contains(t, errOut.String(), "not the copy atcr setup wrote")
}

// assertSamePaths checks after holds exactly before's paths (HOME's own
// mtime moves when setup creates and removes a dir in it).
// The AXI receipt's help[] says the same, on a dry run too.
func TestSetupOwnership_AXIHelpNotesKeptFiles(t *testing.T) {
	kept := []setupFile{{path: "/h/.claude/skills/atcr/SKILL.md", action: "kept"}}
	for _, rep := range []setupReport{
		{scope: "user", hookOnPath: true, files: kept},
		{scope: "user", hookOnPath: true, files: kept, dryRun: true, changed: true},
		{scope: "user", uninstall: true, files: kept},
	} {
		assert.Contains(t, strings.Join(setupHelp(rep), "\n"), "a kept file is not the copy atcr setup wrote", "%+v", rep)
	}
	assert.NotContains(t, strings.Join(setupHelp(setupReport{scope: "user", hookOnPath: true}), "\n"), "kept")
}

func assertSamePaths(t *testing.T, before, after map[string]treeEntry, msg string) {
	t.Helper()
	keys := func(m map[string]treeEntry) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	assert.Equal(t, keys(before), keys(after), msg)
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(got))
}
