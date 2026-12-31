package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/validation"
)

func newDebtDashboardCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Generate an aggregated technical-debt dashboard (Markdown)",
		Long: "atcr debt dashboard renders an aggregated rollup (totals, by severity,\n" +
			"open items by severity and group, by component, by age, and a top-priority\n" +
			"list) as Markdown. It writes to stdout by default; pass --output <file> to\n" +
			"write a file instead, mirroring atcr report. Secret-shaped tokens in finding\n" +
			"text are scrubbed. Use --check with --output in CI or a pre-commit hook to\n" +
			"fail when the committed dashboard is out of date; the render is deterministic\n" +
			"so --check flags real content drift, not clock movement. Pass --json for the\n" +
			"same sections as one JSON document on stdout (not combinable with --output or\n" +
			"--check).",
		Args: usageArgs(cobra.NoArgs),
		RunE: runDebtDashboard,
	}
	addDebtStoreFlag(cmd)
	// An empty default means stdout. The previous default wrote a file into the
	// .planning/-scoped tree, which no longer exists as far as atcr is concerned.
	cmd.Flags().String("output", "", "write to a file instead of stdout")
	cmd.Flags().Int("top", 10, "ranked-display cutoff: how many top-priority items the dashboard's list section shows (0 suppresses the list; every other section still aggregates ALL items). Distinct from debt resolve --max, which caps how many items are selected to act on — and where 0 means no cap, not suppression")
	cmd.Flags().Bool("check", false, "assert the file at --output matches freshly generated output, exiting non-zero on drift (an assertion against drift, not a --dry-run-style preview)")
	addJSONFlag(cmd)
	// AXI-capable (epic 165.2.1 T4): the Markdown (or --json's JSON) stays
	// byte-identical on stdout in every mode; only --output (and --check) print
	// a TOON receipt.
	return markAXIDefault(cmd)
}

// dashboardHydrateFn is the dashboard's pass-2 read. It is a variable only so a
// test can count what the production command materializes (epic 35.21 AC2);
// nothing reassigns it outside tests.
var dashboardHydrateFn = hydrateDebtIDs

func runDebtDashboard(cmd *cobra.Command, _ []string) error {
	out := mustFlag(cmd, "output")
	check, _ := cmd.Flags().GetBool("check")
	jsonOut := boolFlag(cmd, "json")
	// --output and --check are about the committed Markdown file — its
	// authorship marker and its drift — so neither means anything for JSON.
	// Refusing beats letting one flag silently win.
	if jsonOut && (out != "" || check) {
		return usageError(errors.New("--json cannot be combined with --output or --check: --json prints the dashboard to stdout; redirect it to save a file"))
	}
	// --check compares against a file, so it has nothing to compare when the
	// dashboard is going to stdout. Rejecting it is clearer than silently
	// checking a file the user never named.
	if check && out == "" {
		return usageError(errors.New("--check requires --output <file>"))
	}

	// Validate --output before any rendering or I/O, the same way runReport does:
	// resolve it to an absolute, symlink-resolved path so a target under a system
	// directory — or a symlink pointing into one — is rejected at the input layer
	// (exit 2). The resolved path is also the path written below, so the value
	// validated is the value used and no link-follow can slip in between.
	outputPath := out
	if out != "" {
		var err error
		if outputPath, err = resolveDashboardOutput(out); err != nil {
			return usageError(err)
		}
		if err := validation.FilePath(outputPath); err != nil {
			return usageError(err)
		}
	}

	// Validate --top before touching the store. Note the deliberate divergence
	// from `debt resolve --max` (where 0 = no cap): here 0 suppresses the top
	// list, and a negative value is rejected rather than silently meaning
	// "unbounded but suppressed".
	top, _ := cmd.Flags().GetInt("top")
	if top < 0 {
		return usageError(fmt.Errorf("invalid --top %d: expected a non-negative number", top))
	}

	// Select, then hydrate — the two-pass read `debt list` and `debt resolve`
	// already use. Every rollup is aggregated from folded SUMMARIES, and full
	// records are read back only for the at-most --top ids the Top Priority list
	// renders, so the dashboard no longer materializes the whole store to print a
	// fixed number of rows. Unlike `debt list`, there is no unfiltered shortcut to
	// a direct record read: the dashboard never renders every record, so the
	// selection always narrows.
	//
	// The hydrate re-asserts liveness through debtIsLive, the record wrapper over
	// the same debtIsLiveStatus core the summaries were ranked with: a concurrent
	// `debt resolve <id>` landing between the passes drops the row rather than
	// listing settled work as top priority (hydrateDebtIDs notes the shortfall).
	//
	// Both passes warn through the same writer, so a malformed line in a shard
	// pass 2 re-reads would print twice; the dedup writer drops the repeat while
	// letting every distinct line through, the shortfall note included.
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	diag := newLineDedupWriter(cmd.ErrOrStderr())
	defer diag.Flush()
	opts := localdebt.ReadOpts{Writer: diag}
	// Only pass 1 reports the read result, as in readDebtForList; an unfinished
	// conversion is told on stderr so stdout stays the dashboard.
	var res localdebt.ReadResult
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{Writer: diag, Result: &res})
	if err != nil {
		return fmt.Errorf("read local debt store: %w", err)
	}
	if res.ConversionUnfinished {
		noteConversionUnfinished(diag)
	}
	render := renderDebtDashboard
	if jsonOut {
		render = renderDebtDashboardJSON
	}
	content, err := render(localdebt.FoldSummaries(sums), top, func(ids []string) ([]localdebt.Record, error) {
		return dashboardHydrateFn(dir, ids, opts, debtIsLive)
	})
	if err != nil {
		return fmt.Errorf("read local debt store: %w", err)
	}

	// Human-facing text uses `out` — what the user typed — while `outputPath` is
	// for I/O only. Printing the resolved path leaked a username-bearing absolute
	// path into CI logs and handed the reader back a command that was not the one
	// they ran (the sprint's own SECURITY item addresses this class via basePathErr).
	switch {
	case check:
		return checkDashboard(cmd, outputPath, out, content)
	case out == "":
		_, err := fmt.Fprint(cmd.OutOrStdout(), content)
		return err
	default:
		// The one deliberate divergence from `atcr report`'s --output contract:
		// the dashboard is a generated artifact routinely pointed at a path in a
		// not-yet-created directory (docs/, .github/), so it creates the parent
		// rather than failing. This is intentional, not an oversight.
		if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
			return usageError(fmt.Errorf("failed to create the directory for %q: %w", out, localdebt.RedactPathErr(err)))
		}
		// A local I/O failure is an infrastructure/usage error (exit 2), matching
		// report.go's classification of its own disk writes. The write inspects and
		// truncates through one O_NOFOLLOW handle — see writeDashboardFile for the
		// two guards that requires. The wrapped *os.PathError carries the absolute
		// path a second time, so it goes through the same redaction hydrateOpenDebt
		// applies sixty lines away.
		if err := writeDashboardFile(outputPath, content); err != nil {
			return usageError(fmt.Errorf("failed to write dashboard to %q: %w", out, localdebt.RedactPathErr(err)))
		}
		// Nothing on stdout for a human: report writes no "wrote it" line either,
		// and a status line is noise to a caller that redirected the payload to a
		// file. The agent path gets the TOON receipt instead of an empty stdout.
		return writeDebtFileReceipt(cmd, suggestDebtDashboard, out, content)
	}
}

// writeDashboardFile inspects and writes the --output target through ONE file
// handle, so the file that is checked is provably the file that is written.
//
// Two guards live here because both need that single handle:
//
//   - O_NOFOLLOW refuses a symlink AT the target. resolveDashboardOutput already
//     resolves links lexically, but that guarantee expires the moment it returns:
//     between the resolve/validate and this write the destination can be replaced,
//     and the MkdirAll widens the window precisely on the not-yet-created
//     components an attacker can win. Opening once with O_NOFOLLOW closes it —
//     the check and the write share an inode rather than a path.
//   - The authorship check refuses to truncate a file the dashboard did not
//     generate, identified by dashboardGeneratedMarker (every render stamps it in).
//     O_TRUNC is what made --output a file-destruction primitive on a surface
//     agents drive with model-supplied paths.
//
// Truncation therefore happens AFTER the marker is read, through the same
// descriptor, rather than as an open flag.
//
// Residual, and deliberately unclosed: a HARDLINK is a second name for one inode
// with nothing to resolve and nothing for O_NOFOLLOW to see, so writing through
// one reaches the shared inode — the same caveat cli/report.go documents for its
// own --output, and not an escalation (the write still needs the invoking user's
// permission on that inode). On Windows openNoFollow is 0, so only the marker
// check applies there.
func writeDashboardFile(path, content string) error {
	return writeGeneratedFile(path, content, dashboardGeneratedMarker, "atcr debt dashboard")
}

// writeGeneratedFile is writeDashboardFile for any generated Markdown file: it
// refuses to truncate a file whose head lacks marker, naming command as the
// only writer allowed to replace it. `atcr debt report` shares it.
func writeGeneratedFile(path, content, marker, command string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|openNoFollow, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	// Only the head is read — enough to see the marker, so pointing --output at a
	// huge file costs nothing.
	head := make([]byte, 4096)
	n, _ := f.Read(head)
	if n > 0 && !strings.Contains(string(head[:n]), marker) {
		return fmt.Errorf(
			"refusing to overwrite %q: it exists and was not generated by `%s`. Write to a different path, or delete that file first if you meant to replace it",
			filepath.Base(path), command)
	}

	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		return err
	}
	return f.Close()
}

// resolveDashboardOutput resolves --output for the dashboard's create-the-parent
// contract, which report's --output does not have.
//
// resolveOutputPath (report.go) resolves symlinks only in components that
// already exist and falls open to the plain absolute path otherwise. That is
// safe for report, which never creates a directory: an unresolvable path simply
// fails to open. It is NOT safe here, because os.MkdirAll below WILL follow a
// symlinked ancestor — so a target two levels below a link (`link/newdir/d.md`)
// would pass validation as its literal path and then be written inside the
// link's target, bypassing the guard that rejects `link/d.md`.
//
// Resolving the deepest EXISTING ancestor and rejoining the not-yet-created
// components puts the real destination in front of validation before anything is
// created, so the check and the write agree on where the file lands.
func resolveDashboardOutput(output string) (string, error) {
	abs, err := absFn(output)
	if err != nil {
		return "", fmt.Errorf("resolving --output: %w", err)
	}
	// Resolve the WHOLE path first, exactly as resolveOutputPath does, after
	// following a dangling leaf link the same way it does. Starting at the parent
	// would leave a LEAF symlink unresolved — validation would see the link path
	// while os.WriteFile follows it to its target, which is the same bypass in its
	// shortest form.
	abs, err = followDanglingLinkLeaf(abs)
	if err != nil {
		return "", err
	}
	if resolved, err := evalSymlinksFn(abs); err == nil {
		return resolved, nil
	}
	missing := []string{filepath.Base(abs)}
	for dir := filepath.Dir(abs); ; {
		if resolved, err := evalSymlinksFn(dir); err == nil {
			return filepath.Join(append([]string{resolved}, missing...)...), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			// Nothing on the path exists (an unrooted or vanished tree): fall open
			// to the absolute path, which is what MkdirAll will create verbatim.
			return abs, nil
		}
		missing = append([]string{filepath.Base(dir)}, missing...)
		dir = parent
	}
}

// exitDrift is the dedicated exit code for `dashboard --check` failures that
// regenerating the dashboard fixes: content drift and a missing target file.
// It lives here rather than in main.go's const block because it classifies
// exactly one command's contract — a CI job or pre-commit hook can tell
// "regenerate and stage it" (4) apart from a real failure (1) and a usage
// error (2). An UNREADABLE target (permissions, a directory at the path) stays
// exitFailure: regeneration will not fix it, so it must not share drift's code.
const exitDrift = 4

// checkDashboard compares the on-disk dashboard against freshly generated
// content so a CI job or pre-commit hook fails on drift. The failure
// classification is the contract a hook scripts against:
//
//   - drift or a missing file → exitDrift (4): regenerate and re-stage.
//   - an unreadable target    → exitFailure (1): fix the read error;
//     regenerating will not help, and the message does not suggest it.
//
// The path is read as `resolved` and REPORTED as `display` — the value the user
// passed to --output. The two differ on every relative invocation, and it is the
// reported one that lands in a CI log and in the copy-pasteable regenerate
// command, so it must be the one the user can retype.
func checkDashboard(cmd *cobra.Command, resolved, display, content string) error {
	return checkGeneratedFile(cmd, resolved, display, content, "dashboard")
}

// checkGeneratedFile is checkDashboard for any `atcr debt <noun>` that writes a
// generated file: the same classification, with noun naming the file in every
// message and the subcommand in the regenerate command.
func checkGeneratedFile(cmd *cobra.Command, resolved, display, content, noun string) error {
	existing, err := os.ReadFile(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &codedError{code: exitDrift, err: fmt.Errorf("%s %s does not exist; run `atcr debt %s --output %s` to generate it", noun, display, noun, display)}
		}
		return fmt.Errorf("read %s %s: %w", noun, display, localdebt.RedactPathErr(err))
	}
	if string(existing) != content {
		return &codedError{code: exitDrift, err: fmt.Errorf("%s %s is out of date; regenerate with `atcr debt %s --output %s`", noun, display, noun, display)}
	}
	if axiFromContext(cmd.Context()) {
		key := suggestDebtDashboardCheck
		if noun == "report" {
			key = suggestDebtReportCheck
		}
		return writeDebtFileReceipt(cmd, key, display, content, toon.Field{Key: "up_to_date", Value: true})
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s%s %s is up to date.\n", strings.ToUpper(noun[:1]), noun[1:], display)
	return err
}

// lineDedupWriter passes each complete line through to w the first time it is
// written and drops every later copy of it. A trailing fragment without a newline
// is held until the line completes, or until Flush writes it out as is.
type lineDedupWriter struct {
	w       io.Writer
	seen    map[string]bool
	pending []byte
}

func newLineDedupWriter(w io.Writer) *lineDedupWriter {
	return &lineDedupWriter{w: w, seen: make(map[string]bool)}
}

func (d *lineDedupWriter) Write(p []byte) (int, error) {
	d.pending = append(d.pending, p...)
	for {
		i := bytes.IndexByte(d.pending, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := string(d.pending[:i+1])
		d.pending = d.pending[i+1:]
		if d.seen[line] {
			continue
		}
		d.seen[line] = true
		if _, err := io.WriteString(d.w, line); err != nil {
			return len(p), err
		}
	}
}

// Flush writes any held fragment that never got its newline.
func (d *lineDedupWriter) Flush() {
	if len(d.pending) > 0 {
		_, _ = d.w.Write(d.pending)
		d.pending = nil
	}
}
