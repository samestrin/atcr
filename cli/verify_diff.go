package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/samestrin/atcr/internal/gitexec"
	"github.com/samestrin/atcr/internal/verify"
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// newDiffSmellCmd builds `atcr diff-smell`: the top-level surface over the
// diff-smell analyzer. Epic 35.3 ported that analyzer into
// internal/verify/diffsmell.go but wired it ONLY into the in-process
// fix-selection gate, explicitly scoping out "any subprocess or CLI shell-out" —
// so the detection logic could not reach a consumer outside this binary, and a
// consumer's only alternatives were a second dependency or a third copy of the
// analyzer. This command adds no analysis: only input resolution, rendering, and
// an opt-in exit-code gate.
//
// The command was promoted from `atcr verify diff` (epic 35.10) to the top
// level because `verify` names three unrelated operations and is simultaneously
// a leaf and a group: `atcr verify diff` read as "verify the diff" when it
// means "scan the diff for over-simplification smells". `diff-smell` is the
// name the analyzer, the doc (docs/diff-smell.md), the upstream tool, and the
// command's own error text already used, so the promotion is a rename into
// existing vocabulary.
func newDiffSmellCmd() *cobra.Command {
	return newDiffSmellCmdNamed("diff-smell")
}

// newVerifyDiffCmd keeps `atcr verify diff` reachable as a hidden deprecated
// alias of `atcr diff-smell` for one minor version. Cobra's own Deprecated
// field is unusable here: it prints the warning with c.Printf — STDOUT — which
// would break the payload-only-stdout guarantee for `--json` consumers (the
// same reason flag aliases in this repo use MarkHidden, not MarkDeprecated).
// Hidden plus an explicit stderr note gives the same signal without the leak.
func newVerifyDiffCmd() *cobra.Command {
	cmd := newDiffSmellCmdNamed("diff")
	cmd.Hidden = true
	inner := cmd.RunE
	cmd.RunE = func(c *cobra.Command, args []string) error {
		_, _ = fmt.Fprintln(c.ErrOrStderr(),
			"note: 'atcr verify diff' is deprecated; use 'atcr diff-smell' instead (alias kept for one minor version)")
		return inner(c, args)
	}
	return cmd
}

func newDiffSmellCmdNamed(use string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: "Scan a unified diff for over-simplification (reward-hack) fingerprints",
		Long: "Scan a unified diff for the mechanical fingerprints of an over-simplified " +
			"(\"reward-hacked\") patch: a change that makes a test pass by deleting the test, " +
			"skipping it, renaming it out of the test namespace, or weakening its assertions, " +
			"or that resolves a lint by suppressing it.\n\n" +
			"Deterministic and model-free — no agent, no provider, no API key, no network.\n\n" +
			"Diff sources, one at a time: --diff <path> (or --diff - for stdin), --staged, " +
			"or --rev <rev> (the default, HEAD). Reports a verdict of clean, " +
			"soft_only, or hard, and exits 0 regardless of verdict unless --fail-on is set.\n\n" +
			"Note: a diff touching only test files raises the HARD test_only smell here. The " +
			"in-process fix gate suppresses that case for findings whose own file is a test, but " +
			"a standalone caller has no finding to key that exemption on.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runVerifyDiff,
	}
	cmd.Flags().String("diff", "", "scan a unified diff read from this file, or from stdin when set to \"-\"")
	cmd.Flags().Bool("staged", false, "scan the staged changes (git diff --cached) in --repo-root")
	cmd.Flags().String("rev", "HEAD", "scan a single commit in --repo-root (the default source)")
	cmd.Flags().String("repo-root", ".", "repo root for --staged / --rev (default: current directory)")
	cmd.Flags().String("repo", ".", "deprecated alias for --repo-root")
	_ = cmd.Flags().MarkDeprecated("repo", "use --repo-root instead")
	cmd.Flags().Bool("json", false, "emit the scan as JSON on stdout instead of the text summary")
	cmd.Flags().String("fail-on", "", "exit 1 when the verdict reaches this level: hard, soft, or none (default: never fail)")
	// AXI-capable (epic 165.2.1 T3), for the hidden verify diff alias too: the
	// agent path prints the verdict and smells as TOON. An explicit --json wins
	// (resolveAXIMode), so the documented `--json` agent form is unchanged.
	smellAXIColumns.addFlag(cmd)
	return markAXIDefault(cmd)
}

// smellAXIColumns are the AXI smell row columns (epic 165.1.1 fix AC5-E2): the
// default joins file and line into file:line, as the findings and debt rows
// do; all restores them as two columns.
var smellAXIColumns = axiListColumns{
	all:      []string{"severity", "type", "file", "line", "evidence"},
	defaults: []string{"severity", "type", "file:line", "evidence"},
	extra:    []string{"file:line"},
}

func runVerifyDiff(cmd *cobra.Command, _ []string) error {
	// Validate the gate BEFORE any I/O so a bad value fails fast as a usage error
	// rather than after a git subprocess (AC3), mirroring runVerify's
	// --min-severity ordering.
	gate, err := smellGate(cmd)
	if err != nil {
		return err
	}
	cols, err := smellAXIColumns.names(cmd, axiFromContext(cmd.Context()))
	if err != nil {
		return err
	}

	diff, source, err := readDiffInput(cmd)
	if err != nil {
		return err
	}

	// Evidence strings are built from raw diff bytes, and encoding/json
	// silently substitutes U+FFFD for every invalid byte — a consumer keying on
	// the evidence would not find the line in a latin-1 source file. Warn
	// instead of corrupting silently (diagnostics stay on stderr, per the
	// payload-only stdout guarantee).
	if !utf8.ValidString(diff) {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"note: %s contains invalid UTF-8; invalid bytes are replaced in the reported evidence\n", source)
	}

	// Two shapes are reported CLEAN rather than refused, both with a note on
	// stderr so the pass is visible instead of silent:
	//
	//   - Empty input. An empty staged set is a normal git state in a pre-commit
	//     hook, unlike an empty range for `atcr review` (docs/ci-integration.md),
	//     where it means misconfiguration.
	//   - Content that is not a unified diff. This preserves drop-in parity with
	//     upstream `llm-support diff-smell`, which never exits nonzero on content,
	//     and mirrors the in-process gate's treatment of an unparseable fix.
	//
	// stdout stays payload-only either way, per the AXI guarantee
	// (docs/agentic-consumption.md).
	note := ""
	switch {
	case strings.TrimSpace(diff) == "":
		note = fmt.Sprintf("note: %s produced an empty diff; nothing to scan", source)
	case !verify.LooksLikeUnifiedDiff(diff):
		note = fmt.Sprintf("note: %s is not a unified diff; reported clean without scanning", source)
		diff = ""
	}
	if note != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
	}

	res := verify.AnalyzeDiff(diff)

	// Render BEFORE the gate so a tripped gate still tells the caller WHY in the
	// same invocation, instead of forcing a second ungated run.
	gateErr := smellGateError(res, gate)
	switch asJSON, _ := cmd.Flags().GetBool("json"); {
	case asJSON:
		if err := renderSmellJSON(cmd.OutOrStdout(), res); err != nil {
			return err
		}
	case axiFromContext(cmd.Context()):
		if err := renderSmellAXI(cmd, res, gateErr != nil, cols); err != nil {
			return err
		}
	default:
		renderSmellText(cmd.OutOrStdout(), res)
	}

	return gateErr
}

// renderSmellAXI is the agent-path result: the verdict and its hard/soft
// counts, then one row per smell projected onto cols. Without --fail-on the scan is advisory, so a
// hard verdict is still ok: true (exit 0); a tripped gate is ok: false, and its
// reason reaches stderr as the error line. A clean scan is the definitive empty
// state.
func renderSmellAXI(cmd *cobra.Command, res *verify.SmellResult, tripped bool, cols []string) error {
	s := res.Summary
	summary := []toon.Field{
		{Key: "verdict", Value: s.Verdict},
		{Key: "hard", Value: s.Hard},
		{Key: "soft", Value: s.Soft},
	}
	if s.Dropped > 0 {
		// The rows were capped; the counts above were not.
		summary = append(summary, toon.Field{Key: "dropped", Value: s.Dropped})
	}
	items := make([]toon.Object, 0, len(res.Smells))
	for _, sm := range res.Smells {
		items = append(items, toon.NewObject(
			toon.Field{Key: "severity", Value: sm.Severity},
			toon.Field{Key: "type", Value: sm.Type},
			toon.Field{Key: "file", Value: sm.File},
			toon.Field{Key: "line", Value: sm.Line},
			toon.Field{Key: "file:line", Value: fmt.Sprintf("%s:%d", sm.File, sm.Line)},
			toon.Field{Key: "evidence", Value: sm.Evidence},
		))
	}
	items = projectAXIItems(items, cols)
	inv := invocation{Flags: invocationFlags(cmd)}
	r := axiResult{Failed: tripped, Summary: summary, List: true, Items: items}
	if len(items) == 0 {
		// The clean scan's next step is the empty-state line.
		clean := renderSuggestions(suggestDiffSmell, inv)
		r.EmptyHelp, r.Help = clean[0], clean[1:]
	} else {
		r.Help = renderSuggestions(suggestDiffSmellFound, inv)
	}
	return writeAXIResult(cmd.OutOrStdout(), r)
}

// smellGate reads and validates --fail-on, returning the canonical level or ""
// when gating is off. Three spellings mean unset: an ABSENT flag (opt-in no-op,
// matching `atcr review --fail-on` and upstream's always-zero exit), an explicit
// "none", and an explicitly EMPTY or whitespace-only value — so a scripted
// consumer can always pass the flag and vary only its value. Any other value is
// a usage error (exit 2).
//
// The empty case matters because it is the shape the "none" affordance was added
// for: `atcr diff-smell --fail-on "$LEVEL"` with LEVEL unset. It is also the
// convention the two sibling threshold readers already share — verifyMinSeverity
// (cli/verify.go) and gateFlagValue (cli/reconcile.go) both trim and treat
// whitespace-only as unset. Refusing it here made one command hard-fail CI where
// the others silently no-op.
//
// The values are verdicts (hard/soft), not the severities `atcr review` and
// `atcr reconcile` take (CRITICAL/HIGH/MEDIUM/LOW). Same concept, disjoint value
// sets, so a severity passed here is a usage error rather than a silent misread.
func smellGate(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("fail-on") {
		return "", nil
	}
	raw, _ := cmd.Flags().GetString("fail-on")
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "", "none":
		return "", nil
	case "hard", "soft":
		return v, nil
	default:
		return "", usageError(fmt.Errorf("invalid --fail-on %q: must be one of hard, soft, none "+
			"(this command gates on diff-smell verdicts, not on finding severities)", raw))
	}
}

// smellGateError returns a plain error (exit 1) when the verdict reaches the
// gate level, else nil. Mirrors gateFindings' contract: "" is a no-op, and the
// message names both the counts and the level so CI logs are self-explaining.
func smellGateError(res *verify.SmellResult, gate string) error {
	trip := false
	switch gate {
	case "hard":
		trip = res.Summary.Verdict == verify.VerdictHard
	case "soft":
		trip = res.Summary.Verdict != verify.VerdictClean
	}
	if !trip {
		return nil
	}
	return fmt.Errorf("diff-smell verdict %s: %d hard, %d soft smell(s) at or above --fail-on=%s",
		res.Summary.Verdict, res.Summary.Hard, res.Summary.Soft, gate)
}

// diffSource names the three mutually exclusive sources, in flag-name form so
// a conflict message can name both offenders (AC4).
var diffSourceFlags = []string{"diff", "staged", "rev"}

// maxDiffBytes caps every diff source. Two reasons, and the second is the one
// that bites:
//
//   - Memory. The in-process caller of the same analyzer refuses input over
//     maxFixBytes = 256 KiB (internal/verify/fixreview.go); leaving this surface
//     unbounded reinstated exactly the exposure that cap exists to prevent.
//   - CPU. smellRelocated compares every added line against every removed line in
//     the same file, so scan cost is O(added × removed). Measured: 0.72 MB → 0.55 s,
//     1.46 MB → 1.82 s — clean quadratic. Unbounded input therefore buys minutes
//     of CPU, not just a large allocation.
//
// The cap is 8× the in-process one because the inputs differ in kind: that one
// bounds a MODEL-authored fix for a single finding, while this command scans
// human-authored commits, where a large refactor is legitimate. 2 MiB clears any
// realistic commit diff and bounds the worst-case scan to a few seconds.
const maxDiffBytes = 2 << 20

// readCapped reads at most maxDiffBytes from r, returning a usage error naming
// source when the input is larger. It reads one byte past the cap rather than
// stat-ing, so a stream (stdin, a pipe, a growing file) is bounded by the same
// rule as a regular file and no size is trusted before the read.
func readCapped(r io.Reader, source string) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxDiffBytes+1))
	if err != nil {
		return "", usageError(fmt.Errorf("read diff from %s: %w", source, err))
	}
	if len(b) > maxDiffBytes {
		return "", usageError(fmt.Errorf("%s is too large to scan: over the %d-byte cap", source, maxDiffBytes))
	}
	return string(b), nil
}

// readDiffInput resolves the single diff source and returns its text plus a
// human label for the stderr notes. At most one source may be NAMED; naming none
// falls through to --rev's HEAD default, so a bare `atcr diff-smell` scans the
// last commit (upstream `diff-smell`'s own default shape).
func readDiffInput(cmd *cobra.Command) (text, source string, err error) {
	// --staged is a bool: cobra marks it Changed on ANY assignment, so
	// `--staged=false` (a scripted `--staged=$FLAG` with FLAG off) would read as
	// naming the source. The parsed value, not Changed, decides both the
	// mutual-exclusion roll call and the source switch below.
	staged, _ := cmd.Flags().GetBool("staged")
	var named []string
	for _, f := range diffSourceFlags {
		if !cmd.Flags().Changed(f) {
			continue
		}
		if f == "staged" && !staged {
			continue
		}
		named = append(named, "--"+f)
	}
	if len(named) > 1 {
		return "", "", usageError(fmt.Errorf("%s and %s are mutually exclusive: name exactly one diff source",
			named[0], named[1]))
	}

	switch {
	case cmd.Flags().Changed("diff"):
		path, _ := cmd.Flags().GetString("diff")
		if path == "-" {
			text, rerr := readCapped(cmd.InOrStdin(), "stdin")
			return text, "stdin", rerr
		}
		if strings.TrimSpace(path) == "" {
			return "", "", usageError(errors.New("--diff must name a file, or \"-\" for stdin"))
		}
		f, rerr := os.Open(path)
		if rerr != nil {
			return "", "", usageError(fmt.Errorf("read diff file: %w", rerr))
		}
		defer func() { _ = f.Close() }()
		// Opened and read through the same capped reader as stdin rather than
		// stat-ed: a size read before the read is both racy and wrong for anything
		// that is not a regular file (a fifo or /dev/zero stats as 0 bytes and
		// would then read forever).
		text, rerr := readCapped(f, path)
		return text, path, rerr

	case staged:
		out, gerr := gitText(cmd, "diff", "--cached")
		return out, "the staged changes", gerr

	default:
		spec, rerr := revArg(cmd, "rev")
		if rerr != nil {
			return "", "", rerr
		}
		// --format= suppresses the commit header so only the diff body reaches the
		// parser; without it the subject and author lines would be scanned as
		// content.
		//
		// --first-parent -m is what makes a MERGE commit scannable. Plain
		// `git show <merge>` prints no diff at all, so the empty-input branch above
		// reported `verdict: clean`, exit 0 — and since --rev defaults to HEAD and
		// CI checkouts (refs/pull/N/merge) and post-merge branches routinely have a
		// merge at HEAD, the gate was a silent no-op exactly where it is meant to
		// run. --cc is not the answer: it shows only what differs from ALL parents,
		// which for an ordinary merge is empty, so the hack carried in from the
		// feature side stays invisible.
		//
		// First-parent is also the right QUESTION for a gate: "what is this merge
		// introducing to the branch it lands on?" For a single-parent commit the
		// flags are a no-op, so the ordinary case is unchanged.
		// --end-of-options and the trailing `--` are git's own framing, and they
		// close two DIFFERENT holes:
		//
		//   - --end-of-options stops option parsing, so a value beginning with '-'
		//     cannot become a flag. This is the repo's standard (see
		//     internal/gitrange/resolver.go and internal/fanout/review.go);
		//     revArg's leading-dash check stays as defense in depth.
		//   - `--` separates revisions from paths, which the dash check cannot do.
		//     Without it `--rev foo.go` was accepted and run as
		//     `git show HEAD -- foo.go`: git silently reinterpreted the value as a
		//     PATHSPEC, scanning one file and exiting 0. A typo'd or stale rev in a
		//     CI gate then narrows coverage instead of failing. With `--`, git
		//     refuses it as a bad revision (exit 2).
		out, gerr := gitText(cmd, "show", "--format=", "--first-parent", "-m", "--end-of-options", spec, "--")
		return out, spec, gerr
	}
}

// revArg reads a revision-shaped flag and refuses a value git would read as an
// OPTION. Argv-only exec means no shell injection, but a leading "-" is still
// live: `--rev --output=<path>` alone is enough to make the scan write a file
// of the caller's choosing.
func revArg(cmd *cobra.Command, name string) (string, error) {
	raw, _ := cmd.Flags().GetString(name)
	spec := strings.TrimSpace(raw)
	if spec == "" {
		return "", usageError(fmt.Errorf("--%s must not be empty", name))
	}
	if strings.HasPrefix(spec, "-") {
		return "", usageError(fmt.Errorf("invalid --%s %q: a revision must not start with '-'", name, raw))
	}
	return spec, nil
}

// gitText runs a hardened `git -C <repo> <sub> --no-ext-diff --no-color
// --no-textconv ...` and returns stdout. All three are passed at the call site
// rather than by gitexec because they are diff-command-specific, and each closes
// a different hole in a repo whose local config the operator does not control —
// which `--repo-root <path>` explicitly invites (internal/gitexec's package doc names
// repo-local config as the surface it does NOT close):
//
//   - --no-ext-diff neutralizes a poisoned repo-local `diff.external`.
//   - --no-textconv neutralizes a repo-local `[diff "x"] textconv = <program>`
//     paired with a worktree .gitattributes mapping a path to that driver. This
//     is a SEPARATE execution vector that --no-ext-diff does not touch: verified
//     by construction, with only --no-ext-diff --no-color the driver runs and
//     executes an arbitrary program with the caller's privileges.
//   - --no-color defeats a `color.ui = always` config that would otherwise feed
//     ANSI escapes to a parser expecting a plain unified diff.
//
// Any git failure is a usage error
// (exit 2), so exit 1 keeps meaning "the gate tripped" and nothing else — with
// one exception: a cancelled context propagates as a plain error, because an
// interrupt is not a bad invocation.
func gitText(cmd *cobra.Command, sub string, extra ...string) (string, error) {
	// Shared with `atcr verify` and `atcr reconcile` so the three commands
	// normalize --repo-root identically — including the existence check, which turns
	// a nonexistent root into the shared usage-error wording instead of a raw
	// git message.
	repo, err := normalizeRepoFlag(cmd)
	if err != nil {
		return "", err
	}
	argv := append([]string{"-C", repo, sub, "--no-ext-diff", "--no-color", "--no-textconv"}, extra...)

	var stdout cappedBuffer
	var stderr bytes.Buffer
	gc := gitexec.CommandContextFn(cmd.Context(), argv...)
	gc.Stdout = &stdout
	gc.Stderr = &stderr
	if err := gc.Run(); err != nil {
		// A cancelled context (SIGINT/SIGTERM via runMain's handler) killed the
		// git child: propagate the interruption as a plain error, never a usage
		// error — exit 2 must keep meaning "bad invocation", and a CI wrapper
		// keying on it must not report a cancelled job as one.
		if ctxErr := cmd.Context().Err(); ctxErr != nil {
			return "", ctxErr
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", usageError(fmt.Errorf("git %s in %s: %s", sub, repo, msg))
		}
		return "", usageError(fmt.Errorf("git %s in %s: %w", sub, repo, err))
	}
	if stdout.overflowed {
		return "", usageError(fmt.Errorf("git %s in %s produced a diff too large to scan: over the %d-byte cap",
			sub, repo, maxDiffBytes))
	}
	return stdout.String(), nil
}

// cappedBuffer is a bytes.Buffer that stops accumulating past maxDiffBytes and
// records that it did. git's stdout is bounded as it ARRIVES rather than checked
// afterwards, so an enormous diff never has to fit in memory first — the same
// rule the file and stdin readers apply, enforced at the same point.
//
// Writes past the cap are discarded rather than erroring, so git is allowed to
// finish and exit cleanly; reporting a truncated scan would be worse than
// refusing, so the caller turns overflowed into a usage error.
type cappedBuffer struct {
	buf        bytes.Buffer
	overflowed bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := maxDiffBytes - c.buf.Len(); room > 0 {
		if len(p) <= room {
			return c.buf.Write(p)
		}
		if _, err := c.buf.Write(p[:room]); err != nil {
			return 0, err
		}
	}
	c.overflowed = true
	return len(p), nil // report a full write so git is not killed by EPIPE
}

func (c *cappedBuffer) String() string { return c.buf.String() }

// renderSmellJSON writes the scan as the sole content of stdout, so a consumer
// can pipe the stream straight into a parser. Diagnostics and the clean-input
// notes stay on stderr, per atcr's payload-only stdout guarantee.
func renderSmellJSON(w io.Writer, res *verify.SmellResult) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return fmt.Errorf("encode diff-smell result: %w", err)
	}
	return nil
}

// renderSmellText writes the human summary: a verdict line every caller can
// grep, then one line per smell, citing file:line where the smell has one.
func renderSmellText(w io.Writer, res *verify.SmellResult) {
	s := res.Summary
	if len(res.Smells) == 0 {
		_, _ = fmt.Fprintf(w, "verdict: %s — no over-simplification smells; %d test file(s), %d impl file(s)\n",
			s.Verdict, s.TestFiles, s.ImplFiles)
		return
	}
	_, _ = fmt.Fprintf(w, "verdict: %s — %d hard, %d soft smell(s); %d test file(s), %d impl file(s)\n",
		s.Verdict, s.Hard, s.Soft, s.TestFiles, s.ImplFiles)
	for _, sm := range res.Smells {
		loc := sm.File
		if sm.Line > 0 {
			loc = fmt.Sprintf("%s:%d", sm.File, sm.Line)
		}
		_, _ = fmt.Fprintf(w, "  %-4s %-18s %s: %s\n",
			strings.ToUpper(sm.Severity), sm.Type, loc, sm.Evidence)
	}
}
