package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/samestrin/atcr/cli"
	"github.com/samestrin/atcr/internal/report"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// repoRoot walks up from the test's working directory to the directory that
// holds go.mod, where skills/atcr/SKILL.md and cmd/atcr live.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := moduleRoot()
	require.NoError(t, err)
	return dir
}

// committedSkill reads the SKILL.md the binary embeds.
func committedSkill(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot(t), filepath.FromSlash(skillPath)))
	require.NoError(t, err)
	return b
}

// TestCheck_CommittedSkillMatchesSource is the drift check CI runs: the
// committed skills/atcr/SKILL.md must be byte-identical to what the generator
// renders from its template and the live command tree. A command added to
// NewRootCmd, a changed Short, or a hand edit to SKILL.md fails here until
// `go run ./skills/gen` is re-run.
func TestCheck_CommittedSkillMatchesSource(t *testing.T) {
	want, err := render(skillTemplate, cli.NewRootCmd())
	require.NoError(t, err)
	assert.NoError(t, check(committedSkill(t), want),
		"skills/atcr/SKILL.md drifted from its source; run `go run ./skills/gen` and commit the result")
}

// TestCheck_FailsOnHandEdit proves the drift check is not blind: the committed
// file with one hand-edited line, one appended line, or one removed routing
// row must each be reported, and the error names the line to look at.
func TestCheck_FailsOnHandEdit(t *testing.T) {
	want, err := render(skillTemplate, cli.NewRootCmd())
	require.NoError(t, err)
	got := committedSkill(t)

	edits := map[string][]byte{
		"reworded line": bytes.Replace(got, []byte("## Overview"), []byte("## Overview (edited)"), 1),
		"appended line": append(append([]byte(nil), got...), []byte("one more line\n")...),
		"removed row":   regexp.MustCompile("(?m)^\\| `atcr doctor` .*\\n").ReplaceAll(got, nil),
	}
	for name, edited := range edits {
		require.NotEqual(t, got, edited, "%s: the edit did not change the file", name)
		err := check(edited, want)
		if assert.Error(t, err, "%s: a hand edit must fail the drift check", name) {
			assert.Contains(t, err.Error(), "go run ./skills/gen", "%s: the error must say how to regenerate", name)
			assert.Regexp(t, `line \d+`, err.Error(), "%s: the error must name the first differing line", name)
		}
	}
}

// miniTree is a known-good command tree for the renderer tests: two routed
// commands (one owning a visible subcommand), a hidden command, and cobra's
// own help command, which is never routed.
func miniTree() *cobra.Command {
	root := &cobra.Command{Use: "atcr", Short: "Mini review panel"}
	debt := &cobra.Command{Use: "debt", Short: "Query debt"}
	debt.AddCommand(&cobra.Command{Use: "resolve", Short: "fix", Run: func(*cobra.Command, []string) {}})
	debt.AddCommand(&cobra.Command{Use: "old", Hidden: true, Run: func(*cobra.Command, []string) {}})
	root.AddCommand(
		&cobra.Command{Use: "review", Short: "Review a | change", Run: func(*cobra.Command, []string) {}},
		debt,
		&cobra.Command{Use: "secret", Short: "maintainer only", Hidden: true, Run: func(*cobra.Command, []string) {}},
	)
	root.InitDefaultHelpCmd()
	return root
}

// TestRender_RoutingTableComesFromCommandTree pins the generated parts to the
// command tree both ways: every routed command gets exactly one row carrying
// its Short (pipes escaped for the table), hidden commands and cobra's help
// never get one, and the subcommand-owner list holds only commands with a
// visible subcommand.
func TestRender_RoutingTableComesFromCommandTree(t *testing.T) {
	tmpl := "{{.Description}}\n{{range .Commands}}{{.Row}}\n{{end}}owners: {{.SubcommandOwners}}\n"
	out, err := renderWith(tmpl, miniTree(), map[string]string{"debt": "see `debt-resolve.md`"})
	require.NoError(t, err)
	assert.Equal(t, "Mini review panel\n"+
		"| `atcr debt` | Query debt; see `debt-resolve.md` |\n"+
		"| `atcr review` | Review a \\| change |\n"+
		"owners: `debt`\n", string(out))
}

// TestRender_StaleNoteIsAnError — a routing note for a command the tree no
// longer has would otherwise vanish silently from the generated table; the
// generator refuses it instead, naming the command.
func TestRender_StaleNoteIsAnError(t *testing.T) {
	_, err := renderWith("{{range .Commands}}{{.Row}}{{end}}", miniTree(), map[string]string{"gone": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"gone"`)
}

// TestRender_EveryRouteNoteNamesARealCommand runs the same stale-note guard
// against the real notes and the real tree, so a renamed command fails here
// with a clear message rather than only in the drift check.
func TestRender_EveryRouteNoteNamesARealCommand(t *testing.T) {
	_, err := renderWith("", cli.NewRootCmd(), routeNotes)
	assert.NoError(t, err)
}

// TestRender_HomeHeaderComesFromHomeView — the skill's bare-call example greps
// for the home row's TOON header. The generator takes that header from the
// home view's own renderer, so a field added to the home row (as telemetry
// was in epic 165 T4) moves the skill with it.
func TestRender_HomeHeaderComesFromHomeView(t *testing.T) {
	header, err := homeHeader("Mini review panel")
	require.NoError(t, err)
	assert.Regexp(t, `^home\[1\]\{exec_path,description,review_id,review_status,telemetry\}:$`, header)

	out, err := renderWith("{{.HomeHeaderPattern}}", miniTree(), nil)
	require.NoError(t, err)
	assert.Equal(t, `^home\[1\]{exec_path,description,review_id,review_status,telemetry}:`, string(out),
		"the grep pattern must escape the brackets a basic regular expression would read as a class")
}

// TestHomeHeader_RefusesAnUnmatchableHeader — the skill's bare-call example
// greps for `^home\[1\]{…}`. If the home renderer stops emitting a one-row
// home table, or fails, the generator must stop rather than write a pattern
// that can never match.
func TestHomeHeader_RefusesAnUnmatchableHeader(t *testing.T) {
	for name, header := range map[string]string{
		"two rows":    "home[2]{exec_path,description}:",
		"other table": "status[1]{review_id}:",
	} {
		_, err := homeHeaderFrom(func(w io.Writer, _ report.HomeViewAXI) error {
			_, err := io.WriteString(w, header+"\n  row\n")
			return err
		}, "Mini review panel")
		if assert.Error(t, err, "%s: an unmatchable header must be refused", name) {
			assert.Contains(t, err.Error(), "is not a one-row home table", name)
			assert.Contains(t, err.Error(), header, "%s: the error must name the header", name)
		}
	}

	_, err := homeHeaderFrom(func(io.Writer, report.HomeViewAXI) error {
		return errors.New("boom")
	}, "Mini review panel")
	require.Error(t, err)
	assert.Equal(t, "render home view: boom", err.Error())
}

// frontmatterDescription returns the description: value of a SKILL.md.
func frontmatterDescription(t *testing.T, md []byte) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^description: (.*)$`).FindSubmatch(md)
	require.NotNil(t, m, "SKILL.md has no description: line")
	return string(m[1])
}

// TestSkill_DescriptionIsATerseTrigger (audit Exception 9) — the trigger
// description is what a harness reads to decide whether to load the skill. It
// once ran 645 characters listing all 29 routed commands; it must stay under
// 200 characters, say what the agent gets, and not enumerate the command list
// the routing table already carries.
func TestSkill_DescriptionIsATerseTrigger(t *testing.T) {
	desc := frontmatterDescription(t, committedSkill(t))
	assert.Less(t, utf8.RuneCountInString(desc), 200, "description must be under 200 characters, got %d: %q",
		utf8.RuneCountInString(desc), desc)
	assert.Contains(t, desc, "report", "the description must name the outcome: one review report")

	listed := 0
	for _, c := range cli.NewRootCmd().Commands() {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(c.Name()) + `\b`).MatchString(desc) {
			listed++
		}
	}
	assert.LessOrEqual(t, listed, 3, "the description must not enumerate routed commands (it names %d)", listed)
}

// noInstallExample matches the skill's no-install command form in a fenced
// example line: the go run module path, its version, and the atcr arguments.
var noInstallExample = regexp.MustCompile(`(?m)^go run (github\.com/samestrin/atcr/cmd/atcr)@(\S+) (.+)$`)

// TestSkill_NoInstallExampleRuns (audit Exception 9) — the skill must show a
// form that runs without a global install beside the installed one, and that
// form must actually run. The example's module path must be this module's
// cmd/atcr, its version `latest` or a release tag, and its command shape —
// `go run <cmd/atcr> <args>` — is executed here against this checkout's
// cmd/atcr (the published @version is not fetched in a test), so an example
// naming a missing package, a non-main package, or a command the binary
// rejects fails.
func TestSkill_NoInstallExampleRuns(t *testing.T) {
	root := repoRoot(t)
	skill := committedSkill(t)
	examples := noInstallExample.FindAllSubmatch(skill, -1)
	require.NotEmpty(t, examples, "SKILL.md must show a `go run github.com/samestrin/atcr/cmd/atcr@<version> <command>` example")

	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	module := regexp.MustCompile(`(?m)^module (\S+)$`).FindSubmatch(gomod)
	require.NotNil(t, module)

	for _, ex := range examples {
		pkg, version, args := string(ex[1]), string(ex[2]), strings.Fields(string(ex[3]))
		assert.Equal(t, string(module[1])+"/cmd/atcr", pkg, "the example must run this module's cmd/atcr")
		assert.Regexp(t, `^(latest|v\d+\.\d+\.\d+)$`, version, "the example's version must be latest or a release tag")

		installed := "atcr " + strings.Join(args, " ")
		assert.Contains(t, string(skill), installed,
			"the no-install example must sit beside its installed form %q", installed)

		cmd := exec.Command("go", append([]string{"run", "./cmd/atcr"}, args...)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "ATCR_TELEMETRY=0")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "go run ./cmd/atcr %s failed:\n%s", strings.Join(args, " "), out)
		assert.NotEmpty(t, strings.TrimSpace(string(out)), "the example printed nothing")
	}
}

// TestRun_CheckFlag drives the command the way CI and a maintainer do: `gen
// --check` on the committed tree succeeds and writes nothing, and an unknown
// flag is refused rather than silently regenerating the file.
func TestRun_CheckFlag(t *testing.T) {
	before := committedSkill(t)
	var stderr bytes.Buffer
	require.NoError(t, run([]string{"--check"}, &stderr))
	assert.Equal(t, before, committedSkill(t), "--check must not write the file")
	assert.Error(t, run([]string{"--bogus"}, &stderr))
}

// TestRun_WritesTheGeneratedSkill drives the command's main path, the write:
// from a subdirectory of a scratch module whose SKILL.md is stale, `gen`
// finds the module root, writes skills/atcr/SKILL.md there and nowhere else,
// and a following `gen --check` passes on what it wrote.
func TestRun_WritesTheGeneratedSkill(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/scratch\n"), 0o644))
	skillDir := filepath.Join(root, "skills", "atcr")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	path := filepath.Join(skillDir, "SKILL.md")
	require.NoError(t, os.WriteFile(path, []byte("stale\n"), 0o644))
	t.Chdir(skillDir)

	var stderr bytes.Buffer
	require.Error(t, run([]string{"--check"}, &stderr), "the stale file must fail --check before the write")
	require.NoError(t, run(nil, &stderr))

	want, err := render(skillTemplate, cli.NewRootCmd())
	require.NoError(t, err)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got), "gen must write the rendered skill to skills/atcr/SKILL.md")
	assert.NoError(t, run([]string{"--check"}, &stderr), "--check must pass on what gen wrote")

	entries, err := os.ReadDir(skillDir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "gen must write only SKILL.md")
}

// TestRun_OutsideAModuleIsAnError — with no go.mod above the working
// directory there is no SKILL.md to write, and gen says where to run it.
func TestRun_OutsideAModuleIsAnError(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := os.Stat("/go.mod"); err == nil {
		t.Skip("a go.mod at / puts every directory inside a module")
	}
	err := run(nil, &bytes.Buffer{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "go.mod not found")
}
