package cli

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// commandsMissingHelpExamples walks root's tree and returns the path of every
// visible command whose --help carries fewer than two or more than three usage
// examples (AXI principle 10; docs/axi-audit.md Exception 13). Hidden and
// deprecated commands are skipped; the root is always visible.
func commandsMissingHelpExamples(root *cobra.Command) []string {
	var bad []string
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c == root || c.IsAvailableCommand() {
			if n := len(exampleLines(c.Example)); n < 2 || n > 3 {
				bad = append(bad, c.CommandPath())
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
	return bad
}

// exampleLines returns the invocation lines of a cobra Example block: the
// non-blank lines, less the `#` note lines formatHelpExamples puts under a long
// invocation.
func exampleLines(example string) []string {
	var lines []string
	for _, l := range strings.Split(example, "\n") {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
			lines = append(lines, l)
		}
	}
	return lines
}

// TestHelpExamples_EveryVisibleCommand is the walk test: every visible command
// in the built tree has two or three usage examples in its --help.
func TestHelpExamples_EveryVisibleCommand(t *testing.T) {
	assert.Empty(t, commandsMissingHelpExamples(NewRootCmd()),
		"every visible command needs two or three examples in cli/help_examples.go")
}

// TestHelpExamples_WalkFailsOnStubCommand proves the walk catches a visible
// command with no examples (and one with too many), and skips a hidden one.
func TestHelpExamples_WalkFailsOnStubCommand(t *testing.T) {
	root := &cobra.Command{Use: "atcr", Run: func(*cobra.Command, []string) {}, Example: "  atcr\n  atcr stub"}
	root.AddCommand(
		&cobra.Command{Use: "stub", Run: func(*cobra.Command, []string) {}},
		&cobra.Command{Use: "chatty", Run: func(*cobra.Command, []string) {}, Example: "  a\n  b\n  c\n  d"},
		&cobra.Command{Use: "fine", Run: func(*cobra.Command, []string) {}, Example: "  a\n  b"},
		&cobra.Command{Use: "secret", Hidden: true, Run: func(*cobra.Command, []string) {}},
		&cobra.Command{Use: "old", Deprecated: "gone", Run: func(*cobra.Command, []string) {}},
	)
	got := commandsMissingHelpExamples(root)
	sort.Strings(got)
	assert.Equal(t, []string{"atcr chatty", "atcr stub"}, got)
}

// TestHelpExamples_StatusHelp is the required case: `atcr status --help`
// prints an Examples section with at least two `atcr status` invocations.
func TestHelpExamples_StatusHelp(t *testing.T) {
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"status", "--help"})
	require.NoError(t, root.Execute())

	help := out.String()
	_, examples, found := strings.Cut(help, "Examples:\n")
	require.True(t, found, "status --help has no Examples section:\n%s", help)
	examples, _, _ = strings.Cut(examples, "\n\n")
	n := 0
	for _, l := range exampleLines(examples) {
		if strings.HasPrefix(strings.TrimSpace(l), "atcr status") {
			n++
		}
	}
	assert.GreaterOrEqual(t, n, 2, "status --help examples:\n%s", examples)
}

// TestHelpExamples_TableKeysAreVisibleCommands keeps the table honest: every
// key names a visible command in the built tree, so a renamed or removed
// command cannot leave a dead entry behind.
func TestHelpExamples_TableKeysAreVisibleCommands(t *testing.T) {
	visible := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if !c.HasParent() || c.IsAvailableCommand() {
			visible[c.CommandPath()] = true
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd())
	for path := range helpExamples {
		assert.True(t, visible[path], "helpExamples has %q, which is not a visible command", path)
	}
}

// TestHelpExamples_Parse parses every example against a fresh tree, the way
// cobra would run it: it must resolve to the command it documents (or one of
// its subcommands), and its flags, required flags, flag groups and positional
// arguments must all be accepted. An example naming a flag that does not exist
// fails here, not in a user's terminal.
func TestHelpExamples_Parse(t *testing.T) {
	for path, examples := range helpExamples {
		for _, e := range examples {
			t.Run(e.cmd, func(t *testing.T) {
				assert.NotEmpty(t, e.note, "every example carries a short note")
				args := splitExampleArgs(t, e.cmd)
				require.Equal(t, "atcr", args[0], "an example starts with atcr")

				root := NewRootCmd()
				target, rest, err := root.Find(args[1:])
				require.NoError(t, err)
				require.True(t, target.CommandPath() == path || strings.HasPrefix(target.CommandPath(), path+" "),
					"example under %q runs %q", path, target.CommandPath())
				require.NoError(t, target.ParseFlags(rest))
				require.NoError(t, target.ValidateRequiredFlags())
				require.NoError(t, target.ValidateFlagGroups())
				require.NoError(t, target.ValidateArgs(target.Flags().Args()))
			})
		}
	}
}

// splitExampleArgs splits an example the way a shell would for the simple
// forms the table uses: whitespace-separated words and double-quoted strings.
func splitExampleArgs(t *testing.T, line string) []string {
	t.Helper()
	var args []string
	var cur strings.Builder
	inQuote, inWord := false, false
	for _, r := range line {
		switch {
		case r == '"':
			inQuote, inWord = !inQuote, true
		case r == ' ' && !inQuote:
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	require.False(t, inQuote, "unbalanced quote in %q", line)
	if inWord {
		args = append(args, cur.String())
	}
	return args
}

// TestHelpExamples_WalkCountsInvocationsNotNotes proves a wrapped block's note
// lines do not count as examples: two invocations with a note under each are two.
func TestHelpExamples_WalkCountsInvocationsNotNotes(t *testing.T) {
	assert.Len(t, exampleLines("  atcr a\n    # one\n  atcr b\n    # two"), 2)
}

func TestFormatHelpExamples_AlignsNotes(t *testing.T) {
	got := formatHelpExamples([]helpExample{
		{"atcr status", "latest"},
		{"atcr status --axi", "for an agent"},
	})
	assert.Equal(t, "  atcr status        # latest\n  atcr status --axi  # for an agent", got)
}

func TestFormatHelpExamples_WrapsOverSixty(t *testing.T) {
	long := "atcr " + strings.Repeat("x", 56) // 61 characters
	got := formatHelpExamples([]helpExample{
		{"atcr status", "latest"},
		{long, "for an agent"},
	})
	assert.Equal(t, "  atcr status\n    # latest\n  "+long+"\n    # for an agent", got)
}

func TestFormatHelpExamples_AlignsAtSixty(t *testing.T) {
	sixty := "atcr " + strings.Repeat("x", 55)
	got := formatHelpExamples([]helpExample{{sixty, "n"}, {"atcr", "m"}})
	assert.Equal(t, "  "+sixty+"  # n\n  atcr"+strings.Repeat(" ", 56)+"  # m", got)
}

// updateHelpExamplesGolden rewrites cli/testdata/help_examples/*.golden.txt
// from the current --help output.
var updateHelpExamplesGolden = flag.Bool("update-help-examples-golden", false, "rewrite cli/testdata/help_examples/*.golden.txt")

// helpExamplesBlock runs `<args> --help` against a fresh tree and returns its
// Examples block, without the heading.
func helpExamplesBlock(t *testing.T, args ...string) string {
	t.Helper()
	root := NewRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(append(args, "--help"))
	require.NoError(t, root.Execute())
	_, examples, found := strings.Cut(out.String(), "Examples:\n")
	require.True(t, found, "%v --help has no Examples section:\n%s", args, out.String())
	examples, _, _ = strings.Cut(examples, "\n\n")
	return examples
}

// TestHelpExamples_Golden pins the rendered Examples block of the six commands
// whose longest invocation is over 60 characters (each note on its own line)
// and of `leaderboard export`, whose longest is exactly 60 (aligned notes).
func TestHelpExamples_Golden(t *testing.T) {
	for _, args := range [][]string{
		{"benchmark", "run"},
		{"debt", "add"},
		{"debt", "recluster"},
		{"debt", "resolve"},
		{"dedupe"},
		{"ignore"},
		{"leaderboard", "export"},
	} {
		name := strings.Join(args, "_")
		t.Run(name, func(t *testing.T) {
			got := helpExamplesBlock(t, args...) + "\n"
			path := filepath.Join("testdata", "help_examples", name+".golden.txt")
			if *updateHelpExamplesGolden {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
			}
			want, err := os.ReadFile(path)
			require.NoError(t, err, "run with -update-help-examples-golden to create it")
			assert.Equal(t, string(want), got)
		})
	}
}

// TestHelpExamples_DebtAddFitsEighty is the required case: no line of the
// Examples block of `atcr debt add --help` is over 80 columns.
func TestHelpExamples_DebtAddFitsEighty(t *testing.T) {
	for _, l := range strings.Split(helpExamplesBlock(t, "debt", "add"), "\n") {
		assert.LessOrEqual(t, len(l), 80, "debt add --help example line over 80 columns: %q", l)
	}
}
