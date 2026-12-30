package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// helpExample is one usage line shown under a command's `--help` Examples
// heading: the invocation and a short note on what it does.
type helpExample struct {
	cmd  string
	note string
}

// helpExamples holds the usage examples for every visible command, keyed by
// command path (AXI principle 10: every --help carries two or three concise
// examples; docs/axi-audit.md Exception 13). It is the one place examples live:
// applyHelpExamples sets each command's Example from it after the tree is built.
// TestHelpExamples_EveryVisibleCommand fails for a visible command with none,
// and TestHelpExamples_Parse parses each line against the real tree, so an
// example naming a flag or subcommand that does not exist fails too.
var helpExamples = map[string][]helpExample{
	"atcr": {
		{"atcr", "the home view: the latest review and the next steps"},
		{"atcr review --base origin/main", "review this branch against main"},
		{"atcr status --axi", "the latest review's progress, for an agent"},
	},
	"atcr audit-report": {
		{"atcr audit-report", "the compliance report for the latest review"},
		{"atcr audit-report --pr 42", "every review run of pull request 42"},
	},
	"atcr benchmark": {
		{"atcr benchmark verify --suite-path ./my-suite", "check a suite and print its hash"},
		{"atcr benchmark run --suite-path ./my-suite --output run.json", "run it"},
		{"atcr benchmark export --in run.json", "turn the run into a submission"},
	},
	"atcr benchmark export": {
		{"atcr benchmark export --in run.json", "the submission record to stdout"},
		{"atcr benchmark export --in run.json --output submission.json", "write it to a file"},
	},
	"atcr benchmark fit": {
		{"atcr benchmark fit --in run.json", "judge each persona + model pair"},
		{"atcr benchmark fit --in run.json --log-format json", "with JSON logs"},
	},
	"atcr benchmark run": {
		{"atcr benchmark run --suite-path ./my-suite --output run.json", "run the suite"},
		{"atcr benchmark run --suite-path ./my-suite --checkpoint run.ckpt.json", "resumable"},
		{"atcr benchmark run --suite-path ./my-suite --replicates 3", "three runs per case"},
	},
	"atcr benchmark verify": {
		{"atcr benchmark verify --suite-path benchmarks/standard-v1", "the standard suite, in an atcr checkout"},
		{"atcr benchmark verify --suite-path ./my-suite", "a suite of your own"},
	},
	"atcr config": {
		{"atcr config set telemetry false", "turn the usage ping off"},
		{"atcr config set quality_signal true", "share the quality signal"},
		{"atcr config reset-install-id", "start a new anonymous install ID"},
	},
	"atcr config reset-install-id": {
		{"atcr config reset-install-id", "replace the install ID"},
		{"atcr config reset-install-id --log-format json", "with JSON logs"},
	},
	"atcr config set": {
		{"atcr config set telemetry false", "turn the usage ping off"},
		{"atcr config set quality_signal true", "share the quality signal"},
	},
	"atcr debate": {
		{"atcr debate", "debate the latest review's disputed findings"},
		{"atcr debate <id> --single-model", "one model plays every role"},
		{"atcr debate --axi", "the verdicts, for an agent"},
	},
	"atcr debt": {
		{"atcr debt list --severity HIGH", "open HIGH items"},
		{"atcr debt filter --mode quick-wins --axi", "small items to fix next"},
		{"atcr debt resolve <id>", "mark an item resolved"},
	},
	"atcr debt add": {
		{"atcr debt add", "prompt for each field (on a terminal)"},
		{`atcr debt add --severity HIGH --file x.go:12 --problem "nil map" --fix init`, "the prompts prefill these flags (on a terminal)"},
	},
	"atcr debt backfill-justifications": {
		{"atcr debt backfill-justifications --dry-run", "what would change; writes nothing"},
		{"atcr debt backfill-justifications", "replay the justifications"},
	},
	"atcr debt clean": {
		{"atcr debt clean", "open, deferred, unreproducible and attempts-exhausted items with counts"},
		{"atcr debt clean --axi", "the same, for an agent"},
		{"atcr debt clean --json", "the same, as JSON"},
	},
	"atcr debt compact": {
		{"atcr debt compact --dry-run", "what would be dropped; writes nothing"},
		{"atcr debt compact", "drop superseded records"},
	},
	"atcr debt convert": {
		{"atcr debt convert --dry-run", "what would be written; writes nothing"},
		{"atcr debt convert", "convert the month shards to the event layout"},
	},
	"atcr debt dashboard": {
		{"atcr debt dashboard", "the dashboard to stdout"},
		{"atcr debt dashboard --output dashboard.md", "write it to a file"},
		{"atcr debt dashboard --output dashboard.md --check", "fail if the file is stale"},
	},
	"atcr debt filter": {
		{"atcr debt filter", "open quick wins"},
		{"atcr debt filter --severity CRITICAL,HIGH --mode all", "every open CRITICAL and HIGH item"},
		{"atcr debt filter --max 0 --axi", "every match, uncapped, for an agent"},
	},
	"atcr debt group": {
		{"atcr debt group", "open items grouped by directory"},
		{"atcr debt group --group-by category", "grouped by category"},
		{"atcr debt group --axi", "the groups, for an agent"},
	},
	"atcr debt import": {
		{"atcr debt import docs/technical-debt/README.md --dry-run", "what would be written"},
		{"atcr debt import docs/technical-debt/README.md", "import the table"},
	},
	"atcr debt list": {
		{"atcr debt list", "every item, most severe first"},
		{"atcr debt list --status open --severity HIGH", "open HIGH items"},
		{"atcr debt list --sort age --json", "oldest first, as JSON"},
	},
	"atcr debt lock": {
		{"atcr debt lock <id>", "lock one item"},
		{"atcr debt lock <id> <id2> --holder alice", "lock two, recording a holder"},
	},
	"atcr debt locks": {
		{"atcr debt locks", "every lock, flagging old and resolved ones"},
		{"atcr debt locks --older-than 2h --json", "a two-hour cutoff, as JSON"},
	},
	"atcr debt recluster": {
		{`atcr debt recluster <id> --kind wrong-merge --reason "unrelated races"`, "should not be merged"},
		{`atcr debt recluster <id> --kind wrong-split --with <id2> --reason "one issue"`, "should be one finding"},
	},
	"atcr debt report": {
		{"atcr debt report", "the report to stdout"},
		{"atcr debt report --output debt.md", "write it to a file"},
		{"atcr debt report --output debt.md --check", "fail if the file is stale"},
	},
	"atcr debt resolve": {
		{"atcr debt resolve --severity HIGH", "list open HIGH items"},
		{"atcr debt resolve <id>", "mark one resolved"},
		{`atcr debt resolve <id> --status wontfix --reason "false positive"`, "dismiss one"},
	},
	"atcr debt sync-outcomes": {
		{"atcr debt sync-outcomes --report", "read-only report of what would sync"},
		{"atcr debt sync-outcomes --td docs/technical-debt/README.md", "record the outcomes"},
	},
	"atcr debt unlock": {
		{"atcr debt unlock <id>", "release one lock"},
		{"atcr debt unlock <id> <id2> --holder alice", "release two held by alice"},
	},
	"atcr debt validate": {
		{"atcr debt validate", "check each open row's file, line and symbol"},
		{"atcr debt validate --coherence", "also score how well each row hangs together"},
		{"atcr debt validate --axi", "the results, for an agent"},
	},
	"atcr dedupe": {
		{"atcr dedupe --streams a/td-stream.txt,b/td-stream.txt", "merge two reviewer streams"},
		{"atcr dedupe --streams a/td-stream.txt,b/td-stream.txt --tolerance 5", "a wider line window"},
	},
	"atcr diff-smell": {
		{"atcr diff-smell", "scan HEAD's diff"},
		{"atcr diff-smell --staged --json", "scan the staged diff, as JSON"},
		{"atcr diff-smell --diff patch.diff --fail-on hard", "exit 1 on a hard verdict"},
	},
	"atcr doctor": {
		{"atcr doctor", "probe every configured model endpoint"},
		{"atcr doctor --agents <agent>,<agent2> --json", "two agents, as JSON"},
	},
	"atcr github": {
		{"atcr github --pr 42", "post the latest review to pull request 42"},
		{"atcr github <id> --pr 42 --inline-comments", "with inline comments"},
		{"atcr github --pr 42 --fail-on HIGH", "fail the check at HIGH or above"},
	},
	"atcr history": {
		{"atcr history", "the last 90 days of findings"},
		{"atcr history --since 12w --package internal/report", "one package over 12 weeks"},
		{"atcr history --since all --json", "everything, as JSON"},
	},
	"atcr ignore": {
		{`atcr ignore <finding-id> --reason "intended behaviour"`, "suppress a finding"},
		{`atcr ignore <finding-id> --review <id> --reason "test fixture"`, "from a given review"},
	},
	"atcr init": {
		{"atcr init", "write .atcr/config.yaml and the persona files"},
		{"atcr init --dry-run", "what would be written"},
		{"atcr init --refresh-personas", "rewrite the persona files"},
	},
	"atcr leaderboard": {
		{"atcr leaderboard", "every reviewer + model pair, last 30 days"},
		{"atcr leaderboard --persona security --since all", "one persona, all time"},
		{"atcr leaderboard export", "the anonymized public submission"},
	},
	"atcr leaderboard export": {
		{"atcr leaderboard export", "the submission JSON to stdout"},
		{"atcr leaderboard export --since 12w --output submission.json", "12 weeks, to a file"},
	},
	"atcr models": {
		{"atcr models check", "drift and deprecation for installed personas"},
		{"atcr models check --json", "the same, as JSON"},
	},
	"atcr models check": {
		{"atcr models check", "every installed persona"},
		{"atcr models check security --json", "one persona, as JSON"},
	},
	"atcr models refresh": {
		{"atcr models refresh", "regenerate the catalog snapshot"},
		{"atcr models refresh --output catalog.json", "write it elsewhere"},
	},
	"atcr personas": {
		{"atcr personas list", "installed personas"},
		{"atcr personas search security", "search the community library"},
		{"atcr personas install <namespace/name>", "install one"},
	},
	"atcr personas install": {
		{"atcr personas install <namespace/name>", "install a community persona"},
		{"atcr personas install acme/go-security", "for example"},
	},
	"atcr personas list": {
		{"atcr personas list", "built-in and community personas"},
		{"atcr personas list --scores", "with their benchmark scores"},
		{"atcr personas list --pairs --json", "persona + model pairs, as JSON"},
	},
	"atcr personas remove": {
		{"atcr personas remove <namespace/name>", "remove a community persona"},
		{"atcr personas remove acme/go-security", "for example"},
	},
	"atcr personas search": {
		{"atcr personas search security", "by keyword"},
		{"atcr personas search --provider anthropic", "by provider"},
	},
	"atcr personas submit": {
		{"atcr personas submit <name>", "open a fork + PR for a tuned persona"},
		{"atcr personas submit go-security", "for example"},
	},
	"atcr personas test": {
		{"atcr personas test <name>", "run a persona against its fixture"},
		{"atcr personas test security", "for example"},
	},
	"atcr personas upgrade": {
		{"atcr personas upgrade <namespace/name>", "upgrade one community persona"},
		{"atcr personas upgrade --all --dry-run", "what --all would change"},
		{"atcr personas upgrade --all", "upgrade every one"},
	},
	"atcr quality-report": {
		{"atcr quality-report", "the dismissed/confirmed signal, as Markdown"},
		{"atcr quality-report --json", "the same, as JSON"},
	},
	"atcr quickstart": {
		{"atcr quickstart", "interactive onboarding"},
		{"atcr quickstart --preset local-32gb", "local models, no API key"},
		{"atcr quickstart --offline --force", "no network; overwrite existing files"},
	},
	"atcr range": {
		{"atcr range", "the default review range, as JSON"},
		{"atcr range --base origin/main --head HEAD", "an explicit range"},
		{"atcr range --merge-commit <sha>", "the range a merge commit brought in"},
	},
	"atcr reconcile": {
		{"atcr reconcile", "merge the latest review's findings"},
		{"atcr reconcile <id> --fail-on HIGH", "exit 1 if a HIGH or worse survives"},
		{"atcr reconcile --axi", "the result, for an agent"},
	},
	"atcr report": {
		{"atcr report", "the latest review"},
		{"atcr report <id> --format sarif --output findings.sarif", "SARIF, to a file"},
		{"atcr report --disagreements", "where the reviewers disagreed"},
	},
	"atcr review": {
		{"atcr review --base origin/main", "review this branch against main"},
		{"atcr review --all --dry-run", "what a whole-repo review would send"},
		{"atcr review --resume <id> --axi", "resume a review, for an agent"},
	},
	"atcr scorecard": {
		{"atcr scorecard", "the latest review's per-reviewer scorecard"},
		{"atcr scorecard <id> --json", "one review, as JSON"},
	},
	"atcr serve": {
		{"atcr serve", "the MCP server on stdin/stdout"},
		{"atcr serve --log-format json", "with JSON logs on stderr"},
	},
	"atcr setup": {
		{"atcr setup", "every harness, in the user-level agent dirs"},
		{"atcr setup --project --dry-run", "what a repository install would write"},
		{"atcr setup --uninstall", "remove what setup wrote"},
	},
	"atcr skill": {
		{"atcr skill export", "into .claude/skills/atcr"},
		{"atcr skill export --harness agents --user", "into ~/.agents/skills/atcr"},
	},
	"atcr skill export": {
		{"atcr skill export", "into .claude/skills/atcr"},
		{"atcr skill export --harness codex --user", "the user-level Codex skills dir"},
		{"atcr skill export --dest ./vendor/atcr --force", "a directory of your own"},
	},
	"atcr status": {
		{"atcr status", "the latest review's progress, as JSON"},
		{"atcr status <id>", "one review by id"},
		{"atcr status --axi", "the same fields and next steps, for an agent"},
	},
	"atcr trace": {
		{"atcr trace", "the latest review's calls, per agent and stage"},
		{"atcr trace <id> --json", "one review, every column, as JSON"},
		{"atcr trace --axi --fields agent,cost_usd,checks.type,checks.error", "chosen columns, for an agent"},
	},
	"atcr trust": {
		{"atcr trust <provider>", "trust one project-defined provider"},
		{"atcr trust --all", "trust every provider in .atcr/registry.yaml"},
	},
	"atcr verify": {
		{"atcr verify", "run the skeptics over the latest review"},
		{"atcr verify <id> --min-severity HIGH", "only HIGH or worse"},
		{"atcr verify --exec --axi", "reproduce findings in a sandbox; for an agent"},
	},
	"atcr version": {
		{"atcr version", "print the version"},
		{"atcr version --log-format json", "with JSON logs"},
	},
	"atcr webhook": {
		{"atcr webhook", "start the daemon from .atcr/config.yaml"},
		{"atcr webhook --log-format json", "with JSON logs"},
	},
}

// applyHelpExamples sets Example on each command in root's tree that has an
// entry in helpExamples. It runs once, after every command is registered.
func applyHelpExamples(root *cobra.Command) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if examples, ok := helpExamples[c.CommandPath()]; ok {
			c.Example = formatHelpExamples(examples)
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
}

// helpExampleAlignWidth is the longest invocation whose notes still align as a
// `#` comment after it; past it the aligned notes run over 80 columns, so each
// note goes on its own line instead.
const helpExampleAlignWidth = 60

// formatHelpExamples renders the examples as cobra expects them: indented two
// spaces, each note aligned as a `#` comment after the longest invocation, or,
// when that invocation is over helpExampleAlignWidth, on its own line indented
// under its invocation.
func formatHelpExamples(examples []helpExample) string {
	width := 0
	for _, e := range examples {
		width = max(width, len(e.cmd))
	}
	lines := make([]string, len(examples))
	for i, e := range examples {
		if width > helpExampleAlignWidth {
			lines[i] = "  " + e.cmd + "\n    # " + e.note
			continue
		}
		lines[i] = "  " + e.cmd + strings.Repeat(" ", width-len(e.cmd)) + "  # " + e.note
	}
	return strings.Join(lines, "\n")
}
