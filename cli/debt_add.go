package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/registry"
	reclib "github.com/samestrin/atcr/reconcile"
)

// debtStdinIsTTY reports whether stdin is an interactive terminal. It is a
// package var so tests can force the interactive path without a real TTY.
var debtStdinIsTTY = func(in io.Reader) bool {
	f, ok := in.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}

// debtAddStatuses is the accepted --status enum, matching the three values the
// deleted .planning/-scoped store accepted. It is validated here because
// localdebt.Append performs no schema validation: that store enforced the enum
// inside tdmigrate.Item.Validate on the way in, and dropping the check during the
// port would let `debt add --status typo` write an unfilterable record.
//
// `wontfix` is deliberately NOT admitted, even though the store carries it.
// Dismissing a false positive is `atcr debt resolve --status wontfix --reason
// <why>`, which requires a justification precisely because wontfix is the one
// permanently-suppressing status: it silences every future re-detection of the
// same file/line/problem. Admitting it here would allow a permanent suppression
// with no recorded rationale, and — since resolve then treats the id as settled —
// no way to attach one afterwards. Filing a finding and dismissing it are also
// not the same act.
//
// `unreproducible` and `attempts-exhausted` are excluded for the same reason,
// and the reason is stronger for them than it is for wontfix. `debt resolve`
// makes `--reason` MANDATORY for both (wontfix's can be satisfied by an already
// stored rationale), because for these two the text IS the payload: an
// unreproducible finding's value as a ground-truth signal is entirely in what
// was tried and what happened, and this command collects no `--reason` at all.
// Admitting them here would let an operator file a closed, evidence-free outcome
// straight into the store and quietly poison the signal the status exists to
// produce. `add` files findings; `resolve` closes them.
//
// The narrowing is deliberate, so it is pinned: cli/debt_exhaustive_test.go
// requires every localdebt.Status* constant to be accepted here or named in a
// documented-exclusion list, which is what turns this comment into a guard
// rather than a note.
//
// `open` is the one key here that is NOT a localdebt.Status* constant, because it
// is not a status a record carries: an open record carries the EMPTY status, and
// statusOpen (cli/debt.go) is the CLI's word for it. Spelling it through that
// constant rather than as a bare literal is what keeps this map out of the
// worst-of-both-styles state — every key is now a named value, and the two that
// come from localdebt are visibly the two the store actually stores.
var debtAddStatuses = map[string]bool{
	statusOpen:               true,
	localdebt.StatusDeferred: true,
	localdebt.StatusResolved: true,
}

// debtAddConfidences is the accepted --confidence enum, in tier order. It is the
// canonical confidence vocabulary the reconcile module defines and the store
// already carries: PersistForReconcile copies JSONFinding.Confidence verbatim,
// so a reviewed row holds one of these four values. The constants are referenced
// rather than retyped so the CLI's enum cannot drift from the module's.
//
// VERIFIED is admitted because a skeptic-confirmed finding carries it, and
// refusing it here would leave `debt add` unable to re-file such a finding with
// its confidence intact — exactly the loss of review facts these flags exist to
// prevent. (`debt filter --confidence` still selects only low|medium|high, which
// is a pre-existing gap for every VERIFIED row reconcile writes, not one this
// enum introduces.)
//
// Like the status enum, it is validated here because localdebt.Append performs
// no schema validation and `debt filter` selects on this field: an off-enum
// confidence would be filed and then match no selection.
var debtAddConfidences = []string{reclib.ConfLow, reclib.ConfMedium, reclib.ConfHigh, reclib.ConfidenceVerified}

// wizardDefaults seeds the interactive prompts with values already supplied as
// flags, so partial flag input carries into the wizard instead of being
// discarded.
type wizardDefaults struct {
	Severity, File, Problem, Fix, Category, Status string
	Est                                            int
}

func newDebtAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add",
		Short: "Add a technical-debt item (flag-driven; interactive when run on a TTY)",
		Long: "atcr debt add files a new item into the local technical-debt store\n" +
			"(.atcr/debt/), the same store list, dashboard, resolve, and compact read,\n" +
			"so the item is immediately listable and closeable. The appended item's id\n" +
			"is echoed on success for `atcr debt resolve <id>`.\n\n" +
			"Provide all required fields as flags for a non-interactive, scriptable add:\n" +
			"  --severity --file --problem --fix --category\n" +
			"  (optional: --status --est --reported-by --reviewers --confidence --evidence).\n" +
			"Omit them on an interactive terminal to be walked through a prompt instead.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runDebtAdd,
	}
	addDebtStoreFlag(cmd)
	// No backticks in this usage string: cobra's UnquoteUsage reads the first
	// backtick-quoted span as the flag's VALUE PLACEHOLDER, so `debt resolve
	// --status wontfix --reason` rendered in --help as if --status took four
	// arguments.
	cmd.Flags().String("status", statusOpen, "status: open|deferred|resolved (dismiss a false positive with 'debt resolve --status wontfix --reason')")
	cmd.Flags().String("severity", "", "severity: CRITICAL|HIGH|MEDIUM|LOW (required in flag mode)")
	cmd.Flags().String("file", "", "file:line location (required in flag mode)")
	cmd.Flags().String("problem", "", "problem description (required in flag mode)")
	cmd.Flags().String("fix", "", "recommended fix (required in flag mode)")
	cmd.Flags().String("category", "", "category label (required in flag mode)")
	cmd.Flags().Int("est", 0, "estimated minutes")
	cmd.Flags().String("reported-by", "", "who filed the item, e.g. a reviewer seat (shown in the report's Source column)")
	cmd.Flags().String("reviewers", "", "comma list of personas that raised the finding (stored as reviewers)")
	cmd.Flags().String("confidence", "", "reviewer-panel confidence: LOW|MEDIUM|HIGH|VERIFIED (stored as confidence)")
	cmd.Flags().String("evidence", "", "supporting excerpt or rationale (stored as evidence)")
	return markAXIDefault(cmd)
}

func normalizeSeverity(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }
func normalizeStatus(s string) string   { return strings.ToLower(strings.TrimSpace(s)) }

// parseDebtFileLine splits a "path:line" location into the structured File and
// Line that localdebt.Record carries. Only a purely-numeric trailing segment is
// treated as a line number — the same trailing-digits rule the deleted store
// used to strip a line suffix — so a free-text value ("see docs: the thing"), a
// line RANGE ("a.go:1-9", which is not a single line), or a bare path is kept
// verbatim in File with Line 0.
//
// A numeric tail of 0 ("a.go:0", "a.go:00") is rejected: line numbers are
// 1-based, and Line 0 is the sentinel localdebt.Record carries for "no line
// recorded". Accepting it would make "a.go:0" indistinguishable from "a.go" —
// StampID hashes file+line+problem, so the two spellings would collide onto one
// id and a second `debt add` with the other spelling would silently reuse an
// existing record's id.
//
// The split never yields an EMPTY File. ":42" is not a location, and a record
// with no File is unreachable through `atcr debt resolve`, which skips records
// it cannot act on (selectOpenDebt) — the item would list but never close. Such
// a value is kept verbatim so the required-field check in finalizeDebtRecord
// sees it and rejects the add outright.
func parseDebtFileLine(v string) (string, int, error) {
	// Trim first: surrounding whitespace on a flag value would otherwise make the
	// numeric tail test fail ("a.go:1 " is not all digits), silently downgrading a
	// real location to Line 0.
	v = strings.TrimSpace(v)
	i := strings.LastIndex(v, ":")
	if i <= 0 || i == len(v)-1 {
		return v, 0, nil
	}
	tail := v[i+1:]
	if len(tail) > 1 && tail[0] == '-' && strings.Trim(tail[1:], "0123456789") == "" {
		return "", 0, fmt.Errorf("invalid location %q: line numbers are 1-based, not negative", v)
	}
	for _, r := range tail {
		if r < '0' || r > '9' {
			return v, 0, nil // not a line suffix; keep verbatim
		}
	}
	n, err := strconv.Atoi(tail)
	if err != nil {
		return v, 0, nil // a digit run that overflows an int is not a usable line number
	}
	if n == 0 {
		return "", 0, fmt.Errorf("invalid location %q: line numbers are 1-based (a :0 suffix records no line)", v)
	}
	return v[:i], n, nil
}

func missingRequiredFlags(sev, file, problem, fix, category string) []string {
	var missing []string
	if sev == "" {
		missing = append(missing, "--severity")
	}
	if file == "" {
		missing = append(missing, "--file")
	}
	if problem == "" {
		missing = append(missing, "--problem")
	}
	if fix == "" {
		missing = append(missing, "--fix")
	}
	if category == "" {
		missing = append(missing, "--category")
	}
	return missing
}

func runDebtAdd(cmd *cobra.Command, _ []string) error {
	est, _ := cmd.Flags().GetInt("est")
	sev := mustFlag(cmd, "severity")
	file := mustFlag(cmd, "file")
	problem := mustFlag(cmd, "problem")
	fix := mustFlag(cmd, "fix")
	category := mustFlag(cmd, "category")
	def := wizardDefaults{
		Severity: sev, File: file, Problem: problem, Fix: fix, Category: category,
		Status: mustFlag(cmd, "status"), Est: est,
	}

	var rec localdebt.Record
	switch {
	case sev != "" && file != "" && problem != "" && fix != "" && category != "":
		// Flag mode — the scriptable, primary contract.
		rec = localdebt.Record{
			Severity: sev, Problem: problem, Fix: fix, Category: category,
			EstMinutes: est, Status: def.Status,
		}
		f, line, err := parseDebtFileLine(file)
		if err != nil {
			return usageError(err)
		}
		rec.File, rec.Line = f, line
	case debtStdinIsTTY(cmd.InOrStdin()) && !axiFromContext(cmd.Context()):
		// Interactive wizard — only when we can actually prompt a human, and never
		// on the AXI surface (docs/axi-audit.md Exception 14: the AXI surfaces do
		// not prompt, even with a terminal on stdin). Any
		// required flags already supplied were seeded into def above, so partial
		// flag input carries into the prompts instead of being discarded.
		//
		// Confidence is flag-only: the wizard has no prompt for it, so there is
		// nothing to re-ask. A value the finalizer would reject is refused HERE,
		// before the first prompt, rather than after all seven answers — the
		// discarded-answers failure validDebtEst exists to prevent for a typed est.
		if _, err := normalizeDebtConfidence(mustFlag(cmd, "confidence")); err != nil {
			return err
		}
		var err error
		rec, err = promptEntry(cmd.InOrStdin(), cmd.OutOrStdout(), def)
		if err != nil {
			return err
		}
	case sev != "" || file != "" || problem != "" || fix != "" || category != "":
		// Some but not all required flags were provided and there is no TTY to
		// finish the rest; name the missing ones.
		missing := missingRequiredFlags(sev, file, problem, fix, category)
		return usageError(fmt.Errorf("missing required flags (%s)", strings.Join(missing, ", ")))
	default:
		missing := missingRequiredFlags(sev, file, problem, fix, category)
		hint := "provide them or run on an interactive terminal"
		if axiFromContext(cmd.Context()) {
			// The wizard is off on the AXI path even with a terminal on stdin, so
			// pointing at "an interactive terminal" would name a route that does
			// not exist for this invocation.
			hint = "provide them; the agent output mode never prompts (--human restores the wizard on a terminal)"
		}
		return usageError(fmt.Errorf("missing required flags (%s); %s", strings.Join(missing, ", "), hint))
	}

	rec.ReportedBy = mustFlag(cmd, "reported-by")
	// The three review facts a merged reviewer stream carries. They are applied
	// here, after the switch, so the wizard path keeps them exactly as it keeps
	// --reported-by. The comma list is split raw: finalizeDebtRecord is the one
	// place both paths normalize and validate, so the wizard is not a bypass.
	rec.Reviewers = strings.Split(mustFlag(cmd, "reviewers"), ",")
	rec.Confidence = mustFlag(cmd, "confidence")
	rec.Evidence = mustFlag(cmd, "evidence")
	if err := finalizeDebtRecord(&rec); err != nil {
		return err
	}
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	if err := localdebt.Append(dir, rec); err != nil {
		return fmt.Errorf("atcr debt add: failed to file the item: %w", err)
	}
	if axiFromContext(cmd.Context()) {
		// The agent-path receipt (epic 165.2 T5): the new item id, so the next
		// `atcr debt resolve <id>` needs no scraping of a prose line. The
		// superseded check runs first so a stdout-only reader learns the fold
		// kept a terminal record — the stderr warning alone would be a silent
		// no-op wearing a success message for an agent reading one stream.
		superseded := warnDebtAddSuperseded(cmd, dir, rec)
		summary := []toon.Field{
			{Key: "id", Value: rec.ID},
			{Key: "severity", Value: rec.Severity},
			{Key: "store", Value: dir},
		}
		if superseded != "" {
			summary = append(summary, toon.Field{Key: "superseded", Value: superseded})
		}
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			Summary: summary,
			Help:    renderSuggestions(suggestDebtAdd, debtAXIInvocation(cmd)),
		})
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Added %s item %s to %s.\n", rec.Severity, rec.ID, dir)
	warnDebtAddSuperseded(cmd, dir, rec)
	return nil
}

// warnDebtAddSuperseded reports, on stderr, that the record just appended is NOT
// the effective one for its id, and returns the terminal status that wins the
// fold ("" when the append is the effective record), so the AXI receipt can
// carry the same fact on stdout.
//
// StampID hashes file+line+problem, so re-filing an identical finding reuses the
// id of an existing record. When that id already carries a terminal status the
// fold can keep the OLD record — always for `wontfix`, which survives
// re-detection by design, and on a same-second timestamp tie where
// the fold's foldPrecedence lets the terminal record win. Both cases printed
// "Added <id>" and exited 0 while every reader still showed the terminal status:
// a silent no-op wearing a success message.
//
// It is a warning, not an error, and the exit code is unchanged: the append
// really did happen (the store is append-only) and a script that files findings
// in bulk must not start failing. It reads SUMMARIES rather than full records —
// the id and status are all it needs — so the check costs one streaming pass and
// no record materialization. Any read failure is silently ignored: this is
// advisory output on an already-successful write.
func warnDebtAddSuperseded(cmd *cobra.Command, dir string, rec localdebt.Record) string {
	sums, err := localdebt.ReadSummaries(dir, localdebt.ReadOpts{})
	if err != nil {
		return ""
	}
	for _, s := range localdebt.FoldSummaries(sums) {
		if s.ID != rec.ID {
			continue
		}
		// Only a DIFFERENT effective status means the add was superseded. Filing
		// `--status resolved` onto an already-resolved id changes nothing a reader
		// can see, so there is nothing to warn about.
		if !localdebt.IsClosedStatus(s.Status) || strings.EqualFold(s.Status, rec.Status) {
			return ""
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"warning: %s already carries status %q, which wins the fold — the item stays %s in `atcr debt list` and is not on the `atcr debt resolve` worklist\n",
			rec.ID, s.Status, s.Status)
		return s.Status
	}
	return ""
}

// finalizeDebtRecord validates the user-supplied fields and stamps the
// store-owned ones (schema version, synthetic run id, timestamp, origin, id).
// It is shared by the flag and wizard paths so the wizard is never a validation
// bypass, and it runs BEFORE the append so a rejected item writes nothing.
func finalizeDebtRecord(rec *localdebt.Record) error {
	rec.Severity = normalizeSeverity(rec.Severity)
	if !resolveSeverities[rec.Severity] {
		return usageError(fmt.Errorf("invalid severity %q: expected CRITICAL|HIGH|MEDIUM|LOW", rec.Severity))
	}
	// The required-field presence check the deleted tdmigrate.Item.Validate
	// enforced on the way into the old store. The command's own gate is a bare
	// != "" on the flag values, so a whitespace-only answer passes it; without
	// this, `--file "   "` files an item that debt resolve can never act on.
	// Trimming BEFORE StampID also keeps the content-hash id from being computed
	// over incidental padding, so the same finding hashes the same either way.
	rec.File = strings.TrimSpace(rec.File)
	rec.Problem = strings.TrimSpace(rec.Problem)
	rec.Fix = strings.TrimSpace(rec.Fix)
	rec.Category = strings.TrimSpace(rec.Category)
	rec.ReportedBy = strings.TrimSpace(rec.ReportedBy)
	rec.Evidence = strings.TrimSpace(rec.Evidence)
	rec.Reviewers = normalizeDebtReviewers(rec.Reviewers)
	for _, req := range []struct{ flag, val string }{
		{"--file", rec.File}, {"--problem", rec.Problem}, {"--fix", rec.Fix}, {"--category", rec.Category},
	} {
		if req.val == "" {
			return usageError(fmt.Errorf("%s is required and cannot be blank", req.flag))
		}
	}
	// The same lexical rule `debt validate` applies: a location is repo-relative,
	// so an absolute path or one that climbs out with ".." names no file here.
	if loc := filepath.FromSlash(rec.File); filepath.IsAbs(loc) || !filepath.IsLocal(loc) {
		return usageError(fmt.Errorf("invalid --file %q: path is outside the repository; use a path relative to the repository root", rec.File))
	}
	status := normalizeStatus(rec.Status)
	if status == "" {
		status = statusOpen
	}
	if !debtAddStatuses[status] {
		return usageError(fmt.Errorf("invalid status %q: expected open|deferred|resolved (use `debt resolve --status wontfix --reason <why>` to dismiss a finding)", rec.Status))
	}
	// "open" is spelled as the EMPTY status on disk — the same value the
	// reconcile hook writes — so one finding never folds against two spellings of
	// the same state.
	if status == statusOpen {
		status = ""
	}
	rec.Status = status
	// Confidence is stored in the canonical upper-case tier spelling reconcile
	// writes, so a hand-filed row and a reviewed one are one value to every
	// reader. Empty stays empty: the field is optional, and a record that names
	// no confidence must keep the wire shape it has today.
	confidence, err := normalizeDebtConfidence(rec.Confidence)
	if err != nil {
		return err
	}
	rec.Confidence = confidence
	// The upper bound is the same typo-guard as the decode-side clamp
	// (stream.maxModelEstMinutes == registry.MaxExecutorEstimatedMinutes): a
	// larger --est would be clamped back to exactly the bound on read, making
	// the typo indistinguishable from a genuine week-long estimate — and with a
	// max_estimated_minutes ceiling AT the bound, a finding that should never be
	// autofix-eligible becomes eligible (TD internal/verify/severity.go:40).
	if rec.EstMinutes < 0 || rec.EstMinutes > registry.MaxExecutorEstimatedMinutes {
		return usageError(fmt.Errorf("invalid --est %d: expected a number of minutes within 0..%d", rec.EstMinutes, registry.MaxExecutorEstimatedMinutes))
	}

	// A manual add has no reconcile run behind it, so it carries the synthetic
	// run id whose YYYY-MM prefix resolves the month shard (localdebt.ManualRunID),
	// mirroring the resolution path's construction. time.Now() can never trip
	// ManualRunID's year validation; the error check keeps the validated
	// (string, error) contract honest rather than discarding it.
	ts := time.Now().UTC()
	rec.SchemaVersion = localdebt.SchemaVersion
	runID, err := localdebt.ManualRunID(ts)
	if err != nil {
		return fmt.Errorf("stamping the item's run id: %w", err)
	}
	rec.RunID = runID
	rec.Timestamp = ts.Format(time.RFC3339)
	rec.Origin = localdebt.OriginManual
	// Occurrences/FirstSeen are deliberately left ZERO. A filed item IS its own
	// first sighting, but stamping it as a counting carrier here would make it the
	// boundary for every earlier detection of the same id and silently DECREASE the
	// count when a user files something that hashes to an id the store already
	// holds. localdebt.aggregateCounters instead recognises a manual filing as a
	// sighting from Origin + an empty ResolvedAt, which needs no stamp and cannot
	// erase history.
	rec.StampID()

	// Bound the ENCODED record, not the individual fields. Every read path skips a
	// JSONL line longer than localdebt.MaxRecordBytes, so a record over that cap is
	// written, echoed as "Added <id>", and then invisible to every reader forever —
	// while permanently protecting its shard from compaction. `debt resolve
	// --reason` bounds its justification for exactly this reason; the add path
	// bounded nothing, and the wizard's scanner accepts 1 MiB per answer, so two
	// pasted fields reach the cap. Checking the marshaled form (plus the newline
	// Append adds) is what makes the bound exact rather than a per-field guess.
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encoding the item: %w", err)
	}
	if len(line)+1 > localdebt.MaxRecordBytes {
		return usageError(fmt.Errorf(
			"item is too large to store: %d bytes encoded, cap is %d — shorten --problem/--fix/--evidence (the store skips longer lines on read, so it would be filed and never seen)",
			len(line)+1, localdebt.MaxRecordBytes))
	}
	return nil
}

// normalizeDebtReviewers trims each entry of the comma list, drops the blanks and
// keeps the caller's order — the same reading `debt filter` gives its comma lists.
//
// It returns NIL for an empty list, never an empty slice, and that is load-bearing:
// Record.Reviewers carries no omitempty, so nil marshals as null (the value every
// record written before these flags existed holds) while []string{} would marshal
// as [] and change the stored bytes of every add that names no reviewer.
func normalizeDebtReviewers(in []string) []string {
	var out []string
	for _, r := range in {
		if r = strings.TrimSpace(r); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// normalizeDebtConfidence canonicalizes a confidence to the store's upper-case
// tier spelling and rejects an off-enum value as a usage error. Empty stays
// empty: no confidence recorded is a legal record, and the one every add without
// the flag writes. It is called both by finalizeDebtRecord and, for the wizard
// path, before the first prompt, so the two cannot disagree.
func normalizeDebtConfidence(v string) (string, error) {
	c := strings.ToUpper(strings.TrimSpace(v))
	if c != "" && !slices.Contains(debtAddConfidences, c) {
		return "", usageError(fmt.Errorf("invalid --confidence %q: expected %s", v, strings.Join(debtAddConfidences, "|")))
	}
	return c, nil
}

// validDebtSeverity, validDebtStatus and validDebtEst are the wizard's prompt-time
// validators. They check exactly what finalizeDebtRecord checks — the same
// package-level enum maps, the same non-negative est — so the wizard cannot admit
// a value the finalizer would then reject, and the error names the accepted set
// so the re-prompt tells the user what to type.
func validDebtSeverity(v string) error {
	if !resolveSeverities[normalizeSeverity(v)] {
		return fmt.Errorf("invalid severity %q: expected CRITICAL|HIGH|MEDIUM|LOW", v)
	}
	return nil
}

func validDebtStatus(v string) error {
	if !debtAddStatuses[normalizeStatus(v)] {
		return fmt.Errorf("invalid status %q: expected open|deferred|resolved (dismiss a finding with `debt resolve --status wontfix --reason <why>`)", v)
	}
	return nil
}

// validDebtEst checks exactly what finalizeDebtRecord checks: the same negative
// rejection plus the same upper bound, so an over-bound answer is re-prompted at
// the prompt instead of failing the finalizer after all seven answers (TD
// cli/debt_add.go:389). A non-numeric answer is deliberately left to the
// caller's existing fall-back-to-the-default warning: est is optional, and that
// behavior is the documented one.
func validDebtEst(v string) error {
	if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		if n < 0 {
			return fmt.Errorf("invalid est %d: expected a non-negative number of minutes", n)
		}
		if n > registry.MaxExecutorEstimatedMinutes {
			return fmt.Errorf("invalid est %d: expected a number of minutes within 0..%d", n, registry.MaxExecutorEstimatedMinutes)
		}
	}
	return nil
}

// promptEntry runs the interactive wizard against in/out, returning the record
// to file. An empty answer takes the seeded default; required fields (severity,
// file, problem, fix, category) are re-prompted when left blank and error if the
// input stream ends first. A mid-stream read failure is NOT end-of-input: it
// aborts the wizard with the underlying cause ("input read error: ...") rather
// than letting later prompts silently accept seeded defaults off a dead scanner.
// The returned record carries only the user-supplied fields — finalizeDebtRecord
// validates and stamps the rest.
func promptEntry(in io.Reader, out io.Writer, def wizardDefaults) (localdebt.Record, error) {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var perr error
	// ask takes an optional validator so a bad VALUE is caught at the prompt, where
	// the user can retype it, instead of by finalizeDebtRecord after all seven
	// prompts — which failed the command and discarded every answer already typed.
	// A nil validator accepts anything, which is the free-text fields' behavior.
	ask := func(label, dflt string, required bool, valid func(string) error) string {
		if perr != nil {
			return ""
		}
		// The last value this prompt rejected, if any. When the stream ends while a
		// field has only ever been given invalid values, the failure is the VALUE,
		// not the missing input: it stays a usage error (exit 2), the same class
		// finalizeDebtRecord returned before the check moved to prompt time.
		var lastInvalid error
		for {
			if dflt != "" {
				_, _ = fmt.Fprintf(out, "%s [%s]: ", label, dflt)
			} else {
				_, _ = fmt.Fprintf(out, "%s: ", label)
			}
			if !sc.Scan() {
				// A false Scan is not always EOF: a scanner failure
				// (bufio.ErrTooLong, an I/O error) must surface its real cause
				// rather than masquerade as end-of-input. Latching it into perr
				// also stops every later ask from silently accepting a seeded
				// default off a dead scanner.
				if err := sc.Err(); err != nil {
					perr = fmt.Errorf("input read error: %w", err)
					return ""
				}
				if dflt != "" {
					// A seeded default the validator rejects must not be accepted
					// silently at end-of-input: it would file exactly the invalid
					// value the prompt was re-asking for.
					if valid != nil {
						if err := valid(dflt); err != nil {
							perr = usageError(err)
							return ""
						}
					}
					return dflt
				}
				if lastInvalid != nil {
					perr = usageError(lastInvalid)
					return ""
				}
				if !required {
					return ""
				}
				perr = fmt.Errorf("input ended before required field %q was provided", label)
				return ""
			}
			v := strings.TrimSpace(sc.Text())
			if v == "" {
				v = dflt
			}
			if v == "" && required {
				_, _ = fmt.Fprintf(out, "  %s is required; please enter a value.\n", label)
				continue
			}
			if v != "" && valid != nil {
				if err := valid(v); err != nil {
					lastInvalid = err
					_, _ = fmt.Fprintf(out, "  %v\n", err)
					continue
				}
			}
			return v
		}
	}

	sev := ask("Severity (CRITICAL|HIGH|MEDIUM|LOW)", def.Severity, true, validDebtSeverity)
	file := ask("File (file:line)", def.File, true, nil)
	problem := ask("Problem", def.Problem, true, nil)
	fix := ask("Fix", def.Fix, true, nil)
	category := ask("Category", def.Category, true, nil)
	estStr := ask("Est minutes", strconv.Itoa(def.Est), false, validDebtEst)
	status := ask("Status (open|deferred|resolved)", def.Status, false, validDebtStatus)

	if perr != nil {
		return localdebt.Record{}, perr
	}
	// Redundant for the ask path — a scanner failure already latched into perr —
	// but kept as a guard in case the prompt flow ever changes.
	if err := sc.Err(); err != nil {
		return localdebt.Record{}, fmt.Errorf("input read error: %w", err)
	}

	est := def.Est
	if n, err := strconv.Atoi(strings.TrimSpace(estStr)); err == nil {
		est = n
	} else if strings.TrimSpace(estStr) != "" {
		_, _ = fmt.Fprintf(out, "  est %q is not an integer; using %d\n", estStr, def.Est)
	}

	rec := localdebt.Record{
		Severity: sev, Problem: problem, Fix: fix, Category: category,
		EstMinutes: est, Status: status,
	}
	f, line, err := parseDebtFileLine(file)
	if err != nil {
		// A rejected location is user-input validation, classified like every
		// other wizard answer validation (finalizeDebtRecord's usageError) and
		// like the flag path above — NOT like the wizard's exit-1 stream
		// failures ("input ended" / "input read error"), which are I/O.
		return localdebt.Record{}, usageError(err)
	}
	rec.File, rec.Line = f, line
	return rec, nil
}
