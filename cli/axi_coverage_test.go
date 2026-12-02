package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
)

// Epic 165.2 T1: AXI principle 1 is TOON on stdout. This is the registry-walking
// guard for it, in the style of cli/json_convention_test.go: every visible
// runnable command must have an AXI mode (hasAXIMode: an --axi flag or the
// markAXIDefault annotation) or be a written exception below. There is no gap
// list: epic 165.2.1 T5 retired it once every command had a TOON mode or an
// exception. A new command in neither fails the walk, so it cannot ship printing
// text to an agent without someone deciding.

// axiExceptions are the written exceptions (epic 165.2, "Written exceptions"):
// commands that stay text or a non-TOON protocol, each with its reason. It is
// the final list (epic 165.2.1 T5): the TOON coverage exceptions table in
// docs/axi-audit.md names the same commands (TestAXICoverage_AuditTableMatchesExceptions).
// The catalog entry's exception text is epic 165.1.1 T6's.
var axiExceptions = map[string]string{
	"atcr serve":   "1: MCP JSON-RPC over stdio; the protocol is the output",
	"atcr webhook": "2: a long-running daemon; its stdout is log lines, not a result",
	// 3 (completion) and help are cobra's own and never reach the walk.
	"atcr benchmark": "4: a group that prints cobra help",
	"atcr config":    "4: a group that prints cobra help",
	"atcr debt":      "4: a group that prints cobra help",
	"atcr personas":  "4: a group that prints cobra help",
	// 5 (the interactive quickstart and debt add wizards) is a path, not a
	// command: both commands have an AXI mode, and neither prompts off a TTY.
	// debt report and debt dashboard left this list in epic 165.2.1 T4: their
	// document stays byte-identical on stdout and --output prints a receipt.
	"atcr dedupe":  "its {merged, summary} JSON is the protocol (--json defaults to true); no TOON mode (epic 165.2.1 T3)",
	"atcr range":   "7: always prints the resolution JSON the skill pre-flight reads",
	"atcr version": "prints the version after the words `atcr version`, the same in both modes; the version flags print the bare version (epic 165 T3)",
}

// axiCoverageViolations returns one message per command in root's tree that
// breaks the guard, sorted for stable output.
func axiCoverageViolations(root *cobra.Command) []string {
	var out []string
	for path, c := range visibleRunnableCommands(root) {
		_, exception := axiExceptions[path]
		switch {
		case hasAXIMode(c) && exception:
			out = append(out, path+": has an AXI mode; delete it from axiExceptions")
		case hasAXIMode(c), exception:
		default:
			out = append(out, path+": no AXI mode; give it one (markAXIDefault and writeAXIResult), or list it in axiExceptions (cli/axi_coverage_test.go) with its reason")
		}
	}
	sort.Strings(out)
	return out
}

func TestAXICoverage_EveryCommandHasAModeOrIsListed(t *testing.T) {
	assert.Empty(t, axiCoverageViolations(NewRootCmd()))
}

// TestAXICoverage_ListsNameRealCommands keeps the list from rotting: a renamed
// or removed command must leave it.
func TestAXICoverage_ListsNameRealCommands(t *testing.T) {
	cmds := visibleRunnableCommands(NewRootCmd())
	for p := range axiExceptions {
		assert.Contains(t, cmds, p, "listed command %q is not a visible runnable command", p)
	}
}

// TestAXICoverage_StubCommand is the done-when: a stub grafted onto the real
// tree fails the walk while it is not a written exception, and passes once it
// is one or has an AXI mode.
func TestAXICoverage_StubCommand(t *testing.T) {
	const path = "atcr fresh-stub"
	withStub := func(mark bool) *cobra.Command {
		root := NewRootCmd()
		stub := &cobra.Command{Use: "fresh-stub", RunE: func(*cobra.Command, []string) error { return nil }}
		if mark {
			markAXIDefault(stub)
		}
		root.AddCommand(stub)
		return root
	}

	assert.Equal(t, []string{
		path + ": no AXI mode; give it one (markAXIDefault and writeAXIResult), or list it in axiExceptions (cli/axi_coverage_test.go) with its reason",
	}, axiCoverageViolations(withStub(false)))

	t.Run("exception", func(t *testing.T) {
		axiExceptions[path] = "a test stub"
		t.Cleanup(func() { delete(axiExceptions, path) })
		assert.Empty(t, axiCoverageViolations(withStub(false)))
	})
	t.Run("AXI mode", func(t *testing.T) {
		assert.Empty(t, axiCoverageViolations(withStub(true)))
	})
}

// TestAXICoverage_CoveredCommandLeavesItsList pins the drop-off rule: once an
// excepted command gains an AXI mode, the walk names it until its entry is
// deleted.
func TestAXICoverage_CoveredCommandLeavesItsList(t *testing.T) {
	root := NewRootCmd()
	// range is a written exception.
	for _, c := range root.Commands() {
		if c.Name() == "range" {
			markAXIDefault(c)
		}
	}
	assert.Equal(t, []string{
		"atcr range: has an AXI mode; delete it from axiExceptions",
	}, axiCoverageViolations(root))
}

// auditTableExceptionErrors checks the TOON coverage exceptions table of
// docs/axi-audit.md against exceptions (axiExceptions, or a test's own) both
// ways. Each row's first cell names one or more `atcr ...` invocations. One
// that resolves to a command with no AXI mode must be an exception, and every
// exception must be a row. One that resolves to a command with an AXI mode is
// accepted only as a qualified path (a flag after it, such as `--format md`, or
// a cell that says "interactive path"); bare, it would claim a TOON command
// stays text. cobra's own completion and help are not in the tree and are
// accepted as they are.
func auditTableExceptionErrors(audit string, exceptions map[string]string) []string {
	section, ok := markdownSection(audit, regexp.MustCompile(`^TOON coverage exceptions`))
	if !ok {
		return []string{"docs/axi-audit.md has no `## TOON coverage exceptions` section"}
	}
	root := NewRootCmd()
	cmds := canonicalCommands()
	listed := map[string]bool{}
	var errs []string
	rows := 0
	for _, ln := range strings.Split(section, "\n") {
		cells := strings.Split(ln, "|")
		if len(cells) < 3 || strings.HasPrefix(strings.TrimSpace(cells[1]), "---") || strings.TrimSpace(cells[1]) == "Command" {
			continue
		}
		rows++
		cell := cells[1]
		for _, tokens := range atcrInvocations(cell, cmds) {
			if tokens[0] == "completion" || tokens[0] == "help" {
				continue
			}
			cur, path, flagged := root, []string{"atcr"}, false
			for _, tok := range tokens {
				if strings.HasPrefix(tok, "-") {
					flagged = true
					break
				}
				next, _, err := cur.Find([]string{tok})
				if err != nil || next == cur {
					errs = append(errs, fmt.Sprintf("the audit table names `atcr %s` but %q is not a real command", strings.Join(tokens, " "), tok))
					break
				}
				cur, path = next, append(path, tok)
			}
			key := strings.Join(path, " ")
			switch {
			case key == "atcr":
			case !hasAXIMode(cur):
				listed[key] = true
			case !flagged && !strings.Contains(cell, "interactive path"):
				errs = append(errs, fmt.Sprintf("the audit table names `%s` as an exception, but it has an AXI mode; qualify the path or delete the row", key))
			}
		}
	}
	if rows == 0 {
		errs = append(errs, "the audit's TOON coverage exceptions table has no rows")
	}
	for p := range listed {
		if _, ok := exceptions[p]; !ok {
			errs = append(errs, fmt.Sprintf("the audit table names `%s`, which has no AXI mode and is not in axiExceptions", p))
		}
	}
	for p := range exceptions {
		if !listed[p] {
			errs = append(errs, fmt.Sprintf("axiExceptions lists `%s` but the audit table omits it", p))
		}
	}
	sort.Strings(errs)
	return errs
}

// TestAXICoverage_AuditTableMatchesExceptions is the done-when of epic 165.2.1
// T5: the audit's exceptions table lists the same commands as axiExceptions.
func TestAXICoverage_AuditTableMatchesExceptions(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRootDir(t), "docs", "axi-audit.md"))
	if err != nil {
		t.Fatalf("read docs/axi-audit.md: %v", err)
	}
	assert.Empty(t, auditTableExceptionErrors(string(b), axiExceptions))
}

// TestAXICoverage_AuditTableValidation is the both-ways test for the table
// guard: a table matching its exceptions passes; a missing row, an extra
// command with no AXI mode, a bare AXI command, an unknown command and an
// empty table each fail.
func TestAXICoverage_AuditTableValidation(t *testing.T) {
	const head = "## TOON coverage exceptions\n\n| Command | Reason |\n|---|---|\n"
	exc := map[string]string{"atcr serve": "protocol", "atcr range": "json"}
	good := head +
		"| `atcr completion` | cobra |\n" +
		"| `atcr serve` | protocol |\n" +
		"| `atcr range` | json |\n" +
		"| `atcr quickstart` interactive path | wizard |\n" +
		"| `atcr report --format md` | document |\n"
	assert.Empty(t, auditTableExceptionErrors(good, exc))

	for _, tc := range []struct {
		name, audit, want string
	}{
		{"missing row", strings.Replace(good, "| `atcr range` | json |\n", "", 1), "axiExceptions lists `atcr range` but the audit table omits it"},
		{"extra command", good + "| `atcr webhook` | daemon |\n", "`atcr webhook`, which has no AXI mode and is not in axiExceptions"},
		{"bare AXI command", good + "| `atcr doctor` | text |\n", "`atcr doctor` as an exception, but it has an AXI mode"},
		{"unknown command", good + "| `atcr frobnicate` | x |\n", "not a real command"},
		{"empty table", head, "has no rows"},
		{"no section", "# AXI audit\n", "no `## TOON coverage exceptions` section"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Contains(t, strings.Join(auditTableExceptionErrors(tc.audit, exc), "\n"), tc.want)
		})
	}
}
