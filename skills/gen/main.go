// Command gen generates skills/atcr/SKILL.md from its one source: the
// hand-written prose in SKILL.md.tmpl plus the parts the binary already owns,
// taken from the same root command the no-argument home view renders — the
// home view's description (the root command's Short), the home row's TOON
// header (rendered by the home view's own renderer), and the routing table and
// subcommand-owner list (the root's visible commands and their Shorts). This
// is axi.md principle 7's single-source rule (docs/axi-audit.md Exception 9):
// the skill can no longer drift from the command surface it routes.
//
// Run from anywhere inside the module:
//
//	go run ./skills/gen          # rewrite skills/atcr/SKILL.md
//	go run ./skills/gen --check  # exit 1 if the committed file has drifted
//
// The drift check also runs as a test (TestCheck_CommittedSkillMatchesSource),
// so CI fails on a hand edit to SKILL.md or a command change that was not
// regenerated. Edit SKILL.md.tmpl, or routeNotes below, never SKILL.md itself.
//
// This package lives under skills/ but is not a skill: it is a Go tool, so
// //go:embed atcr in skills.go never ships it.
package main

import (
	"bytes"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	"github.com/samestrin/atcr/cli"
	"github.com/samestrin/atcr/internal/report"
	"github.com/spf13/cobra"
)

// skillTemplate is the hand-written source of SKILL.md.
//
//go:embed SKILL.md.tmpl
var skillTemplate string

// skillPath is the generated file, relative to the module root.
const skillPath = "skills/atcr/SKILL.md"

// routeNotes is the agent-facing guidance a routing row carries after the
// command's own Short: what the help text does not say but an agent routing
// the command needs. Keyed by top-level command name; a key naming no
// routed command is an error, so a renamed command cannot drop its note
// silently. Write notes raw: the renderer escapes pipes for the table.
var routeNotes = map[string]string{
	"dedupe":         "pass `--streams a,b`; every cluster of 2+ is `needs_review` with its members",
	"diff-smell":     "deterministic and model-free",
	"quickstart":     "an agent uses `--preset local-32gb` (asks nothing) or runs `atcr quickstart </dev/null`, which skips the API-key prompt and prints the `export` line to set",
	"webhook":        "loopback-only; it fires when the Slack app is mentioned with `review <pr-url>`, or when a configured Linear issue moves to a trigger status (see docs/webhook.md)",
	"report":         "the `pipe` view is deprecated",
	"quality-report": "it ranks persona+model reviewer prompts by dismissal rate from the content-free local quality signal",
	"status":         "on the agent path it prints TOON; `--human` prints the JSON document",
	"leaderboard":    "`--json` prints the table's rows, and `atcr leaderboard export [--output <file>]` prints the anonymized public submission document",
	"debt":           "`atcr debt resolve` lists and marks-resolved the public `.atcr/`-scoped local store, and autonomously fixes its items through the RED→GREEN→ADVERSARIAL→REFACTOR cycle — load the sibling `debt-resolve.md` on demand for that route",
	"ignore":         "`atcr ignore <finding-id> --reason <why>` appends the rule",
	"skill":          "`atcr skill export [--harness <name>] [--user] [--dest <path>] [--force]` writes the skill directory to your harness's skills location. If the destination exists and is not empty, the command exits 2 — surface its message and ask the user before re-running with `--force`, and report any stale-file warning it prints on stderr",
	"setup":          "the hook runs `atcr --axi` at session start: `atcr setup [--project] [--dry-run] [--uninstall]`. It writes into the user's agent settings, so run `--dry-run` first and show the user the file list before applying",
	"config":         "`atcr config set <telemetry|quality_signal> <true|false>` toggles the anonymous usage-ping opt-out or the community quality-signal opt-in",
}

// route is one generated routing-table row.
type route struct {
	Name string
	Row  string
}

// skillData is what the template sees.
type skillData struct {
	// Description is the home view's description cell: the root's Short.
	Description string
	// HomeHeaderPattern is the home row's TOON header as a basic-regex grep
	// pattern anchored at line start.
	HomeHeaderPattern string
	// Commands is one routing row per routed top-level command, by name.
	Commands []route
	// SubcommandOwners lists, backticked, the routed commands that own at
	// least one visible subcommand.
	SubcommandOwners string
}

// routed reports whether c is a user-routed top-level command: not hidden,
// and not cobra's own help or completion.
func routed(c *cobra.Command) bool {
	return !c.Hidden && c.Name() != "help" && c.Name() != "completion"
}

// homeHeader renders a home view through the home view's own AXI renderer and
// returns its first line, the home row's TOON header. Only the header is
// static; the row's cells are live state and stay out of the skill.
func homeHeader(description string) (string, error) {
	return homeHeaderFrom(report.RenderHomeViewAXI, description)
}

// homeHeaderFrom is homeHeader with the renderer passed in, so tests can
// prove a renderer that stops emitting a one-row home table is refused.
func homeHeaderFrom(renderHome func(io.Writer, report.HomeViewAXI) error, description string) (string, error) {
	var buf bytes.Buffer
	if err := renderHome(&buf, report.HomeViewAXI{
		ExecPath: "~/bin/atcr", Description: description, ReviewStatus: "none", Telemetry: "off",
	}); err != nil {
		return "", fmt.Errorf("render home view: %w", err)
	}
	header, _, _ := strings.Cut(buf.String(), "\n")
	if !strings.HasPrefix(header, "home[1]{") {
		return "", fmt.Errorf("home view header %q is not a one-row home table", header)
	}
	return header, nil
}

// render builds SKILL.md from tmpl and the command tree under root.
func render(tmpl string, root *cobra.Command) ([]byte, error) {
	return renderWith(tmpl, root, routeNotes)
}

// renderWith is render with the routing notes passed in, so tests can drive it
// with a miniature tree and notes of their own.
func renderWith(tmpl string, root *cobra.Command, notes map[string]string) ([]byte, error) {
	header, err := homeHeader(root.Short)
	if err != nil {
		return nil, err
	}
	data := skillData{
		Description:       root.Short,
		HomeHeaderPattern: "^" + strings.NewReplacer("[", `\[`, "]", `\]`).Replace(header),
	}
	escape := strings.NewReplacer("|", `\|`).Replace
	seen := map[string]bool{}
	var owners []string
	for _, c := range root.Commands() {
		if !routed(c) {
			continue
		}
		seen[c.Name()] = true
		row := escape(c.Short)
		if note, ok := notes[c.Name()]; ok {
			row += "; " + escape(note)
		}
		data.Commands = append(data.Commands, route{Name: c.Name(), Row: "| `atcr " + c.Name() + "` | " + row + " |"})
		for _, sub := range c.Commands() {
			if !sub.Hidden {
				owners = append(owners, "`"+c.Name()+"`")
				break
			}
		}
	}
	var stale []string
	for name := range notes {
		if !seen[name] {
			stale = append(stale, fmt.Sprintf("%q", name))
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		return nil, fmt.Errorf("routeNotes names %s, which is not a routed command; rename or delete the note", strings.Join(stale, ", "))
	}
	data.SubcommandOwners = strings.Join(owners, ", ")

	t, err := template.New("SKILL.md").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return nil, fmt.Errorf("parse template: %w", err)
	}
	var out bytes.Buffer
	if err := t.Execute(&out, data); err != nil {
		return nil, fmt.Errorf("execute template: %w", err)
	}
	return out.Bytes(), nil
}

// check compares the committed SKILL.md with the freshly rendered one and
// names the first line that differs.
func check(got, want []byte) error {
	if bytes.Equal(got, want) {
		return nil
	}
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	line := 0
	for line < len(g) && line < len(w) && g[line] == w[line] {
		line++
	}
	gl, wl := "<end of file>", "<end of file>"
	if line < len(g) {
		gl = g[line]
	}
	if line < len(w) {
		wl = w[line]
	}
	return fmt.Errorf("%s drifted from its source at line %d:\n  committed: %.120s\n  generated: %.120s\nedit skills/gen/SKILL.md.tmpl (not SKILL.md), then run `go run ./skills/gen`",
		skillPath, line+1, gl, wl)
}

// moduleRoot walks up from the working directory to the directory holding
// go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("go.mod not found above the working directory; run inside the atcr module")
		}
		dir = parent
	}
}

func run(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("gen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	checkOnly := fs.Bool("check", false, "fail if "+skillPath+" differs from what would be generated; write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := moduleRoot()
	if err != nil {
		return err
	}
	want, err := render(skillTemplate, cli.NewRootCmd())
	if err != nil {
		return err
	}
	path := filepath.Join(root, filepath.FromSlash(skillPath))
	if *checkOnly {
		got, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return check(got, want)
	}
	return os.WriteFile(path, want, 0o644)
}

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}
