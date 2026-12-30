package cli

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/log"
)

// This file is the aggregation and dashboard-rendering half of `atcr debt`,
// ported from the deleted internal/debt package onto localdebt.Record when
// .atcr/debt/ became the single system of record (Plan 35.13). It lives in
// package cli rather than a new internal package because it has exactly one
// consumer — the debt subcommands — and the cli package already hosts
// selectOpenDebt/severityRank/renderResolveList as directly unit-tested
// package-level functions.
//
// Two things changed in the retyping, both forced by the new record shape:
//
//   - Component bucketing no longer strips a ":line" suffix. localdebt.Record
//     carries Line as a separate int, so File never has one. The prose heuristic
//     (hasExtension/wordCount) is carried over verbatim: File is still a
//     free-text string on the wire, and a hand-edited or third-party record can
//     put prose there — the one-off-bucket explosion the sentinel prevents.
//   - Age comes from the record's RFC3339 Timestamp rather than a shard date.
//
// Three statuses were added over time that have no counterpart in the
// .planning/-scoped store this was ported from: wontfix (Epic 24.0), then
// unreproducible and attempts-exhausted (Story 36.0). Each is a first-class
// terminal status here, and folding any of them into Open or Resolved would
// misreport the backlog, so each gets its own counter and its own column.
//
// They do NOT all leave the live backlog. Liveness is decided by debtIsLiveStatus,
// which delegates to localdebt.IsSettledStatus — wontfix and unreproducible are
// settled and excluded; attempts-exhausted is unfinished work and stays. Never
// re-derive the live set as a sum of statuses believed to be live: that is
// precisely what drifted when attempts-exhausted arrived, printing "no
// unresolved items" on a page that listed the item elsewhere. Use summary.Live.

// debtLocation renders a record's position as the "file:line" a human reads and
// copies. Line 0 means "no line recorded" (a free-text or file-scoped finding),
// so the bare File is rendered rather than a misleading ":0".
func debtLocation(r localdebt.Record) string {
	if r.Line > 0 {
		return r.File + ":" + strconv.Itoa(r.Line)
	}
	return r.File
}

// debtRecordDate returns the record's YYYY-MM-DD date, taken from the RFC3339
// Timestamp prefix. An empty string means the timestamp was too short to carry
// one, which callers route to an "unknown" bucket rather than treating as epoch.
func debtRecordDate(r localdebt.Record) string {
	return debtTimestampDate(r.Timestamp)
}

// debtTimestampDate is debtRecordDate over a bare RFC3339 timestamp, so the
// summary path — which carries Timestamp but no full record — dates an item by
// the same rule.
func debtTimestampDate(ts string) string {
	if len(ts) < 10 {
		return ""
	}
	return ts[:10]
}

// debtComponent derives a stable, coarse component label from a record's File
// value: the first two path segments (path_depth=2, matching the TD grouping
// convention). A value with no path separator (free-text File) is bucketed under
// a single "(unscoped)" sentinel so aggregation never explodes into one-off
// buckets.
//
// The value is normalized (Clean + slash) before the separator test and split,
// because File is a free-text wire string: "./internal/foo.go" must land in the
// same bucket as "internal/foo.go", and redundant separators must collapse. An
// absolute path loses its leading separator so the two-segment rule applies to
// the real path ("/abs/x/y.go" buckets as "abs/x") rather than every absolute
// path collapsing under "/abs". The empty check runs first because
// filepath.Clean("") is ".", which would otherwise bucket as a bogus component.
func debtComponent(file string) string {
	p := strings.TrimSpace(file)
	if p == "" {
		return "(unscoped)"
	}
	p = filepath.ToSlash(filepath.Clean(p))
	p = strings.TrimPrefix(p, "/")
	if !strings.Contains(p, "/") {
		// A bare filename (e.g. main.go) is a legitimate one-segment component;
		// genuinely path-less prose is not. Distinguish the two by looking for a
		// file extension or a single free-form phrase.
		if strings.Contains(p, " ") && !hasExtension(p) && wordCount(p) > 1 {
			return "(unscoped)"
		}
		return p
	}
	segs := strings.SplitN(p, "/", 3)
	return segs[0] + "/" + segs[1]
}

// hasExtension reports whether s ends with a dot-prefixed extension made of
// letters or digits. It is a coarse signal for "this looks like a filename".
func hasExtension(s string) bool {
	i := strings.LastIndex(s, ".")
	if i <= 0 || i == len(s)-1 {
		return false
	}
	for _, r := range s[i+1:] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// wordCount returns the number of whitespace-delimited words in s.
func wordCount(s string) int {
	return len(strings.Fields(s))
}

// debtSeverityCount is the status breakdown for one severity.
type debtSeverityCount struct {
	Severity                          string
	Open, Deferred, Resolved, Wontfix int
	// Unreproducible and AttemptsExhausted complete the six presentation
	// buckets. Total must stay an exact sum across every counter here.
	Unreproducible, AttemptsExhausted int
	Total                             int
	// ReconcilerCorrections counts this severity's findings carrying a
	// reconciler-feedback annotation. It is NOT a status bucket: an annotated
	// finding is also counted in its status counter, so it stays out of Total.
	ReconcilerCorrections int
}

// debtComponentCount is the live item count for one component — live meaning
// exactly what debtIsLiveStatus admits, never a re-derived sum of statuses believed to
// be live. Settled items are excluded: By Component is the dashboard's
// prioritization rollup, so it shares the live-backlog scope of By Age and Top
// Priority.
type debtComponentCount struct {
	Component string
	Total     int
}

// debtMatrixOther is the matrix's last column. Themes are lower-cased, so no
// theme can carry the same name.
const debtMatrixOther = "Other"

// debtSeverityMatrix is the open items by severity and group. Its scope is the
// Open status counter, not the live backlog, so every row sums to that
// severity's Open count and the whole matrix to the header's. The zero value
// means nothing is open.
type debtSeverityMatrix struct {
	// Groups names the columns: the path themes large enough to have one, largest
	// first, then debtMatrixOther, which is present even when it is empty.
	Groups []string
	// Rows has one row per debtSummary.BySeverity row, in that order.
	Rows []debtMatrixRow
	// Totals is each column's sum.
	Totals []int
}

// debtMatrixRow is one severity's open items: Open per column, and their sum.
type debtMatrixRow struct {
	Severity string
	Open     []int
	Total    int
}

// debtAgeBucket is the live-backlog item count for one age band.
type debtAgeBucket struct {
	Label string
	Count int
}

// debtSummary is the aggregated view a dashboard renders: totals, per-severity
// and per-component breakdowns, a live-backlog age profile, and the
// top-priority live items.
//
// It is aggregated from localdebt.Summary values, never full records: every
// rollup needs only the projected fields, so the dashboard holds the store's
// summaries rather than its records (epic 35.21). The one record-shaped need —
// the Top Priority row's Problem text — is why Top carries ids, which the
// renderer hydrates for at most topN items.
type debtSummary struct {
	Total                             int
	Open, Deferred, Resolved, Wontfix int
	// This counter list repeats debtSeverityCount's verbatim. Both must grow
	// together: a fix pass that stops at the first match leaves the other
	// under-counting, with Total silently failing to equal its parts.
	Unreproducible, AttemptsExhausted int
	// Live is the count of items debtIsLiveStatus admits — i.e. still work to do.
	// It is counted through that one predicate rather than re-derived as a sum
	// of the statuses believed to be live, because a re-derived sum drifts the
	// moment a status is added: `attempts-exhausted` is unsettled and therefore
	// live, and an `Open+Deferred` sum silently omitted it.
	//
	// It is NOT len(Top): Top is capped at topN and is empty when topN is 0,
	// which is "suppressed", not "nothing to show".
	Live int
	// ReconcilerCorrections is the count of findings whose effective record
	// carries a reconciler-feedback annotation (Epic 36.1) — a developer's verdict
	// that reconcile merged, split or categorized the finding wrongly. Like Live it
	// cuts across the status counters rather than joining them: the annotation
	// never changes a status, so the finding is still counted in its own bucket
	// (a wrong-merge on an open finding is Open, not Wontfix) and Total is still
	// their exact sum. debtSeverityCount repeats it per severity.
	ReconcilerCorrections int
	BySeverity            []debtSeverityCount
	Matrix                debtSeverityMatrix
	ByComponent           []debtComponentCount
	ByAge                 []debtAgeBucket
	// Top is the ids of the top-priority live items, in display order.
	Top []string
}

// debtSeverityOrder is the canonical most-severe-first ordering for presentation.
var debtSeverityOrder = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW"}

// unknownSeverityLabel names the catch-all severity row. It is parenthesized so
// it cannot collide with a real severity value read out of the store, and it
// sorts last by construction (it is appended, not sorted into place).
const unknownSeverityLabel = "(unknown)"

// debtAgeBands defines the live-backlog age profile, evaluated in order; the
// first band whose max (inclusive, in days) is >= the item's age wins. The final
// catch-all band uses a max of -1 to mean "no upper bound".
//
// Not currently rendered. debtSummary.ByAge has no production consumer: the only
// caller of summarizeDebt is renderDebtDashboard, which passes a zero `now` and
// renders the time-invariant debtMonthHistogram instead, because a
// clock-dependent age band would make `dashboard --check` fail on the passage of
// time rather than on content drift. This was equally true of the code it was
// ported from, and is retained (with its ported tests) so a caller that supplies
// a real `now` — an `--as-of` flag, or a report that is not drift-checked — gets
// the bands rather than having to re-derive them.
//
// Retained, but no longer computed for nobody: summarizeDebt skips the banding
// entirely when `now` is zero, so the dashboard's per-record date parse is gone
// and a future caller cannot read a profile that was never measured against a
// real clock.
var debtAgeBands = []struct {
	label string
	max   int
}{
	{"0-7d", 7},
	{"8-30d", 30},
	{"31-90d", 90},
	{">90d", -1},
}

// debtStatusBucket classifies a record into one of the six presentation
// buckets. The store's canonical open record carries an empty status, so an
// unrecognized or absent status is open — the same "treat anything else as open"
// rule the ported code used, extended to cover the empty spelling.
//
// Every KNOWN terminal status must have its own arm. The `default` is for
// genuine garbage (a hand-edited record, a schema skew), not for a status the
// enum declares: a closed item rendering as live backlog corrupts the dashboard
// and the filter in the same silent way, and nothing on screen says so.
func debtStatusBucket(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case localdebt.StatusResolved:
		return localdebt.StatusResolved
	case localdebt.StatusDeferred:
		return localdebt.StatusDeferred
	case localdebt.StatusWontfix:
		return localdebt.StatusWontfix
	case localdebt.StatusUnreproducible:
		return localdebt.StatusUnreproducible
	case localdebt.StatusAttemptsExhausted:
		return localdebt.StatusAttemptsExhausted
	default:
		return statusOpen
	}
}

// debtIsLiveStatus reports whether an item carrying status is still work to do.
// It is the one liveness predicate: it delegates to localdebt.IsSettledStatus so
// the aggregation, the rendered views, and markDebtResolved's closability guard
// all answer this question the same way — a disagreement here is what would let
// the dashboard rank an item as top-priority work that `debt resolve` refuses to
// touch. It takes the bare status so a localdebt.Summary, which carries Status
// but no full record, is judged by the same test; every wrapper calls this
// rather than re-testing the status inline.
func debtIsLiveStatus(status string) bool {
	return !localdebt.IsSettledStatus(status)
}

// debtIsLive is the record-path wrapper over debtIsLiveStatus.
func debtIsLive(r localdebt.Record) bool {
	return debtIsLiveStatus(r.Status)
}

// debtAgeDays returns the age, in whole days relative to now, of an item carrying
// timestamp ts, and whether its date parsed. An unparseable timestamp yields
// ok=false so callers can route it to an "unknown" bucket instead of silently
// treating it as age 0.
func debtAgeDays(ts string, now time.Time) (int, bool) {
	d, err := time.Parse("2006-01-02", debtTimestampDate(ts))
	if err != nil {
		return 0, false
	}
	days := int(now.Sub(d).Hours() / 24)
	if days < 0 {
		days = 0 // a future-dated record is "new", not negative age
	}
	return days, true
}

func debtBandLabel(days int) string {
	for _, b := range debtAgeBands {
		if b.max < 0 || days <= b.max {
			return b.label
		}
	}
	return debtAgeBands[len(debtAgeBands)-1].label
}

// summarizeDebt aggregates sums — the store's FOLDED summaries, one per id — into
// a debtSummary. ByComponent, age buckets, and Top cover only items
// debtIsLiveStatus admits — settled debt is not part of the
// backlog. That set is open, deferred and attempts-exhausted today; do not
// re-derive it as a status sum here or at any consumer, which is the drift the
// Live counter exists to end. Top is ordered most-severe first, then oldest
// first, capped at topN, and holds ids: sortDebtSummaries orders summaries with
// the same comparator and stable sort sortDebt applies to records, over the same
// fold order, so the ids come out in exactly the order the records would.
//
// A ZERO `now` means "no clock supplied" and yields a nil ByAge rather than a
// profile measured against year zero. Every other field is clock-independent, so
// the dashboard — which passes a zero time deliberately, to keep `--check` from
// failing on the passage of time — is unaffected.
func summarizeDebt(sums []localdebt.Summary, now time.Time, topN int) debtSummary {
	var s debtSummary
	s.Total = len(sums)

	sevIdx := map[string]*debtSeverityCount{}
	sevCounts := make([]debtSeverityCount, len(debtSeverityOrder), len(debtSeverityOrder)+1)
	for i, name := range debtSeverityOrder {
		sevCounts[i] = debtSeverityCount{Severity: name}
		sevIdx[name] = &sevCounts[i]
	}
	// Appended last, and only if something off-enum actually shows up.
	var unknownSev *debtSeverityCount

	// Open items per path theme, then per severity label; "" is no theme.
	themeCount := map[string]map[string]int{}
	red := log.NewRedactor("") // empty root: token scrub only, no path relativization

	compCount := map[string]int{}
	ageCount := map[string]int{}
	var top []localdebt.Summary

	for _, r := range sums {
		bucket := debtStatusBucket(r.Status)
		switch bucket {
		case localdebt.StatusResolved:
			s.Resolved++
		case localdebt.StatusDeferred:
			s.Deferred++
		case localdebt.StatusWontfix:
			s.Wontfix++
		case localdebt.StatusUnreproducible:
			s.Unreproducible++
		case localdebt.StatusAttemptsExhausted:
			s.AttemptsExhausted++
		default:
			s.Open++
		}

		// An off-enum severity (a hand-edited record, a schema skew, anything that
		// writes to the store without `debt add`'s validation) must not fall out of
		// the breakdown while still counting in Total: that printed a By Severity
		// table that did not sum to the header, with nothing on screen to explain
		// the gap. It lands in the (unknown) row instead, which is created lazily so
		// a clean store never grows an empty one.
		sc, ok := sevIdx[strings.ToUpper(strings.TrimSpace(r.Severity))]
		if !ok {
			if unknownSev == nil {
				sevCounts = append(sevCounts, debtSeverityCount{Severity: unknownSeverityLabel})
				// sevCounts may have reallocated; re-point every index at the
				// current backing array before taking another pointer into it.
				for i := range sevCounts {
					sevIdx[sevCounts[i].Severity] = &sevCounts[i]
				}
				unknownSev = sevIdx[unknownSeverityLabel]
			}
			sc = unknownSev
		}
		sc.Total++
		if r.ReconcilerFeedbackKind != "" {
			s.ReconcilerCorrections++
			sc.ReconcilerCorrections++
		}
		switch bucket {
		case localdebt.StatusResolved:
			sc.Resolved++
		case localdebt.StatusDeferred:
			sc.Deferred++
		case localdebt.StatusWontfix:
			sc.Wontfix++
		case localdebt.StatusUnreproducible:
			sc.Unreproducible++
		case localdebt.StatusAttemptsExhausted:
			sc.AttemptsExhausted++
		default:
			sc.Open++
			theme := debtMatrixTheme(r.File, red)
			if themeCount[theme] == nil {
				themeCount[theme] = map[string]int{}
			}
			themeCount[theme][sc.Severity]++
		}

		if debtIsLiveStatus(r.Status) {
			s.Live++
			compCount[debtComponent(r.File)]++
			// No clock, no age profile. The only production caller passes a zero
			// `now`, against which every age is negative and clamps to 0, so the
			// bands were computed for nobody and would have handed a future caller
			// a profile claiming the whole backlog is 0-7 days old.
			if !now.IsZero() {
				if days, ok := debtAgeDays(r.Timestamp, now); ok {
					ageCount[debtBandLabel(days)]++
				} else {
					ageCount["unknown"]++
				}
			}
			top = append(top, r)
		}
	}

	s.BySeverity = sevCounts
	s.Matrix = buildDebtMatrix(themeCount, sevCounts)

	// Components: Total desc, then name asc for a stable presentation.
	for name, n := range compCount {
		s.ByComponent = append(s.ByComponent, debtComponentCount{Component: name, Total: n})
	}
	sort.Slice(s.ByComponent, func(i, j int) bool {
		if s.ByComponent[i].Total != s.ByComponent[j].Total {
			return s.ByComponent[i].Total > s.ByComponent[j].Total
		}
		return s.ByComponent[i].Component < s.ByComponent[j].Component
	})

	// Age: emit the fixed bands in order (only those with a count), then unknown.
	for _, b := range debtAgeBands {
		if n := ageCount[b.label]; n > 0 {
			s.ByAge = append(s.ByAge, debtAgeBucket{Label: b.label, Count: n})
		}
	}
	if n := ageCount["unknown"]; n > 0 {
		s.ByAge = append(s.ByAge, debtAgeBucket{Label: "unknown", Count: n})
	}

	// Top priority: severity then age (oldest first), deterministic on ties. The
	// cap is unconditional: the CLI rejects a negative topN as a usage error
	// before renderDebtDashboard — the only caller — can pass one here.
	_ = sortDebtSummaries(top, sortKeySeverity) // severity rank, then date asc, then file
	if len(top) > topN {
		top = top[:topN]
	}
	s.Top = make([]string, 0, len(top))
	for _, r := range top {
		s.Top = append(s.Top, r.ID)
	}

	return s
}

// debtMatrixTheme is the path theme `debt group` gives file by default, or ""
// for an item with no file: `debt group` falls back to its category, which is not
// a path theme.
//
// The path is redacted here, before the theme joins its directories with "-",
// rather than at render time like the other cells: the join turns disk/cache into
// the secret shape "sk-cache", and drops the "//" that marks a URL's credentials.
func debtMatrixTheme(file string, red *log.Redactor) string {
	if file == "" {
		return ""
	}
	return debtGroupPathTheme(red.Redact(file), debtGroupDefaultPathDepth)
}

// buildDebtMatrix turns the open items per theme and severity into the matrix,
// with a row per entry of sevs. A theme gets a column when it holds at least
// debtGroupDefaultMinSize open items; every other item is counted in
// debtMatrixOther. CRITICAL items count toward their path theme, where `debt
// group` puts them in a group of their own: here severity is already the row.
func buildDebtMatrix(themeCount map[string]map[string]int, sevs []debtSeverityCount) debtSeverityMatrix {
	if len(themeCount) == 0 {
		return debtSeverityMatrix{}
	}
	sizes := map[string]int{}
	var groups []string
	for theme, bySev := range themeCount {
		for _, n := range bySev {
			sizes[theme] += n
		}
		if theme != "" && sizes[theme] >= debtGroupDefaultMinSize {
			groups = append(groups, theme)
		}
	}
	// Size desc, then name asc: By Component's order.
	sort.Slice(groups, func(i, j int) bool {
		if sizes[groups[i]] != sizes[groups[j]] {
			return sizes[groups[i]] > sizes[groups[j]]
		}
		return groups[i] < groups[j]
	})
	other := len(groups)
	column := make(map[string]int, other)
	for i, theme := range groups {
		column[theme] = i
	}

	m := debtSeverityMatrix{Groups: append(groups, debtMatrixOther), Totals: make([]int, other+1)}
	for _, sev := range sevs {
		row := debtMatrixRow{Severity: sev.Severity, Open: make([]int, other+1)}
		for theme, bySev := range themeCount {
			c, ok := column[theme]
			if !ok {
				c = other
			}
			n := bySev[sev.Severity]
			row.Open[c] += n
			row.Total += n
			m.Totals[c] += n
		}
		m.Rows = append(m.Rows, row)
	}
	return m
}

// dashboardGeneratedMarker is stamped into every render under the title, after a
// blank line (unlike the report's, it is not on line 2: no reader looks for it
// there, and moving it would make every committed dashboard drift under --check
// and rewrite the pre-35.21 synthetic golden). It
// tells a human not to hand-edit the file, and it is also the dashboard's proof
// of AUTHORSHIP: --output refuses to truncate an existing file that does not
// carry it (runDebtDashboard), so a mistyped or model-supplied path cannot
// destroy a file the dashboard never wrote.
const dashboardGeneratedMarker = "_Generated by `atcr debt dashboard` — do not edit by hand; regenerate to update._"

// renderDebtDashboard renders a deterministic Markdown dashboard from sums, the
// store's folded summaries: totals, a per-severity breakdown, a matrix of the
// open items by severity and group, a per-component rollup, an age profile
// grouped by calendar month (so the render never drifts merely because time
// passed), and a top-priority list of the topN highest live items.
//
// Every section but the top list is aggregated from the summaries alone. The top
// list needs each row's Problem text, which the summary projection deliberately
// does not carry (it is the record's bulk), so hydrate is called ONCE with the
// selected ids — at most topN of them, and not at all when the list is suppressed
// or the backlog is empty — and its records render the rows. runDebtDashboard
// passes the store's pass-2 read (hydrateDebtIDs); an error from it is returned
// unrendered.
//
// The output contains NO generation timestamp: a stable render is what lets
// `atcr debt dashboard --check` detect real content drift rather than clock
// movement. Free-text problem statements in the top list are passed through the
// secret-token redactor so a key accidentally pasted into a finding never lands
// in a published dashboard.
func renderDebtDashboard(sums []localdebt.Summary, topN int, hydrate func(ids []string) ([]localdebt.Record, error)) (string, error) {
	view, err := buildDebtDashboard(sums, topN, hydrate)
	if err != nil {
		return "", err
	}
	sum, months, top := view.sum, view.months, view.top
	red := log.NewRedactor("") // empty root: token scrub only, no path relativization

	var b strings.Builder
	b.WriteString("# Technical Debt Dashboard\n\n")
	b.WriteString(dashboardGeneratedMarker + "\n\n")

	// Reconciler corrections come last, after every status counter, because they
	// are not one of the summands of Total: an annotated finding is also counted
	// under its status.
	fmt.Fprintf(&b, "**Total:** %d  |  **Open:** %d  |  **Deferred:** %d  |  **Resolved:** %d  |  **Wontfix:** %d  |  **Unreproducible:** %d  |  **Attempts-exhausted:** %d  |  **Reconciler corrections:** %d\n\n",
		sum.Total, sum.Open, sum.Deferred, sum.Resolved, sum.Wontfix, sum.Unreproducible, sum.AttemptsExhausted, sum.ReconcilerCorrections)

	// By severity. Every counter on debtSeverityCount gets a column: the header
	// above is a sum over the same set, so a status counted in the struct but
	// missing from this table prints a By Severity table that does not add up to
	// the header — with nothing on screen to explain the gap. That is the same
	// defect the (unknown) severity row exists to prevent, arriving by status
	// rather than by severity. The reconciler-correction column sits after Total
	// for the same reason it ends the header: it is not one of Total's summands.
	b.WriteString("## By Severity\n\n")
	b.WriteString("| Severity | Open | Deferred | Resolved | Wontfix | Unreproducible | Attempts-exhausted | Total | Reconciler corrections |\n")
	b.WriteString("|----------|------|----------|----------|---------|----------------|--------------------|-------|------------------------|\n")
	for _, c := range sum.BySeverity {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %d | %d | %d | %d | %d |\n",
			c.Severity, c.Open, c.Deferred, c.Resolved, c.Wontfix, c.Unreproducible, c.AttemptsExhausted, c.Total, c.ReconcilerCorrections)
	}
	b.WriteString("\n")

	// Open items by severity and group — the Open column above, split by path
	// theme; the Total column repeats it. The theme names were redacted when they
	// were built (debtMatrixTheme).
	b.WriteString("## Open Items by Severity and Group\n\n")
	if len(sum.Matrix.Groups) == 0 {
		b.WriteString("_No open items._\n\n")
	} else {
		b.WriteString("| Severity |")
		for _, g := range sum.Matrix.Groups {
			b.WriteString(" " + debtMarkdownCell(g) + " |")
		}
		b.WriteString(" Total |\n|----------|" + strings.Repeat("------|", len(sum.Matrix.Groups)) + "-------|\n")
		for _, r := range sum.Matrix.Rows {
			writeDebtMatrixRow(&b, r.Severity, r.Open, r.Total)
		}
		writeDebtMatrixRow(&b, "Total", sum.Matrix.Totals, sum.Open)
		b.WriteString("\n")
	}

	// By component — live items only; the header names the scope so the count
	// cannot be misread as all-statuses.
	b.WriteString("## By Component\n\n")
	if len(sum.ByComponent) == 0 {
		b.WriteString("_No items._\n\n")
	} else {
		b.WriteString("| Component | Unresolved |\n|-----------|------------|\n")
		for _, c := range sum.ByComponent {
			fmt.Fprintf(&b, "| %s | %d |\n", debtMarkdownCell(red.Redact(c.Component)), c.Total)
		}
		b.WriteString("\n")
	}

	// By age — live items grouped by month (YYYY-MM), oldest first.
	b.WriteString("## By Age (unresolved, by month)\n\n")
	if len(months) == 0 {
		b.WriteString("_No unresolved items._\n\n")
	} else {
		b.WriteString("| Month | Unresolved |\n|-------|------------|\n")
		for _, m := range months {
			fmt.Fprintf(&b, "| %s | %d |\n", m.month, m.count)
		}
		b.WriteString("\n")
	}

	// Top priority — most-severe, then oldest, live items.
	b.WriteString("## Top Priority\n\n")
	if sum.Live == 0 {
		b.WriteString("_No unresolved items._\n")
	} else if topN <= 0 {
		b.WriteString("_(top list suppressed)_\n")
	} else {
		// The id leads the row for the same reason it leads `debt list`: this is
		// the view a human scans for what to fix next, so it is also the view they
		// copy the `atcr debt resolve <id>` argument out of. It is NOT
		// passed through the redactor — an id is a content hash, and scrubbing it
		// would break the join contract this table exists to serve.
		//
		// EVERY other free-text cell is redacted. The location is store content
		// too: `debt add --file` takes whatever the caller types, and this file is
		// routinely written to a published docs path, so scrubbing only Problem
		// left the --help promise ("secret-shaped tokens in finding text are
		// scrubbed") true of one column out of three.
		//
		// The Problem cell is RowProblem, so a finding whose confidence reconcile
		// discounted says so and why (Epic 35.16.17); an undiscounted row is
		// unchanged.
		b.WriteString("| ID | Severity | File | Est | Problem |\n|----|----------|------|-----|---------|\n")
		for _, r := range top {
			fmt.Fprintf(&b, "| %s | %s | %s | %d | %s |\n",
				debtMarkdownCell(debtIDCell(r.ID)), r.Severity, debtMarkdownCell(red.Redact(debtLocation(r))),
				r.EstMinutes, debtMarkdownCell(red.Redact(r.RowProblem())))
		}
	}

	return b.String(), nil
}

// writeDebtMatrixRow writes one matrix table row: a label, a count per column and
// their total.
func writeDebtMatrixRow(b *strings.Builder, label string, open []int, total int) {
	fmt.Fprintf(b, "| %s |", label)
	for _, n := range open {
		fmt.Fprintf(b, " %d |", n)
	}
	fmt.Fprintf(b, " %d |\n", total)
}

// debtDashboardView is the data both dashboard renders print: the Markdown in
// renderDebtDashboard and the --json document in renderDebtDashboardJSON. One
// builder behind both is what keeps their rows the same.
type debtDashboardView struct {
	sum    debtSummary
	months []debtMonthCount
	// top is the hydrated Top Priority rows, in display order. It is nil when
	// the backlog is empty or topN suppresses the list; hydrate is not called
	// in either case.
	top []localdebt.Record
}

// buildDebtDashboard aggregates sums into the dashboard's sections and hydrates
// the Top Priority rows (see renderDebtDashboard for the two-pass read).
func buildDebtDashboard(sums []localdebt.Summary, topN int, hydrate func(ids []string) ([]localdebt.Record, error)) (debtDashboardView, error) {
	// Severity/component/top are all independent of the wall clock. summarizeDebt
	// needs a `now` only for its relative-age buckets, which the dashboard does
	// not use (it renders a time-invariant by-month view), so a zero time is
	// passed — which summarizeDebt reads as "no clock" and leaves ByAge nil
	// instead of bucketing every record against year zero.
	view := debtDashboardView{
		sum:    summarizeDebt(sums, time.Time{}, topN),
		months: debtMonthHistogram(sums),
	}
	// Ask the one predicate, not a hand-maintained sum of the statuses believed
	// to be live. summarizeDebt counts Live through debtIsLiveStatus, which delegates
	// to localdebt.IsSettledStatus — the same gate that built ByComponent, the
	// month histogram and Top — so the four can never disagree, and a seventh
	// live status is included the moment the predicate says so.
	//
	// The re-derived `Open+Deferred` sum this replaces drifted the moment
	// `attempts-exhausted` arrived: it is unsettled and therefore live, so it
	// reached the other three views while the top list still printed "no
	// unresolved items" — omitting real backlog from the one list an operator
	// actually works from, on a page that simultaneously showed it elsewhere.
	if view.sum.Live > 0 && topN > 0 {
		top, err := hydrate(view.sum.Top)
		if err != nil {
			return debtDashboardView{}, err
		}
		view.top = top
	}
	return view, nil
}

// debtDashboardJSON is `debt dashboard --json`: one field per dashboard section,
// one array element per table row, in the same order. The matrix is an object:
// its columns vary, so groups names them and each open array has one count per
// name. Free text (group, component, file, problem) goes through the same secret-token redactor as the Markdown;
// the Markdown-only escaping (pipes, angle brackets, control bytes) is not
// applied, because the JSON encoder escapes what JSON needs.
type debtDashboardJSON struct {
	Totals      debtTotalsJSON       `json:"totals"`
	BySeverity  []debtSeverityJSON   `json:"by_severity"`
	Matrix      debtMatrixJSON       `json:"open_by_severity_and_group"`
	ByComponent []debtComponentJSON  `json:"by_component"`
	ByMonth     []debtMonthJSON      `json:"by_month"`
	TopPriority []debtTopPriorityRow `json:"top_priority"`
}

type debtTotalsJSON struct {
	Total                 int `json:"total"`
	Open                  int `json:"open"`
	Deferred              int `json:"deferred"`
	Resolved              int `json:"resolved"`
	Wontfix               int `json:"wontfix"`
	Unreproducible        int `json:"unreproducible"`
	AttemptsExhausted     int `json:"attempts_exhausted"`
	ReconcilerCorrections int `json:"reconciler_corrections"`
}

type debtSeverityJSON struct {
	Severity string `json:"severity"`
	debtTotalsJSON
}

type debtMatrixJSON struct {
	Groups []string             `json:"groups"`
	Rows   []debtMatrixRowJSON  `json:"rows"`
	Totals debtMatrixTotalsJSON `json:"totals"`
}

type debtMatrixRowJSON struct {
	Severity string `json:"severity"`
	debtMatrixTotalsJSON
}

type debtMatrixTotalsJSON struct {
	Open  []int `json:"open"`
	Total int   `json:"total"`
}

type debtComponentJSON struct {
	Component  string `json:"component"`
	Unresolved int    `json:"unresolved"`
}

type debtMonthJSON struct {
	Month      string `json:"month"`
	Unresolved int    `json:"unresolved"`
}

type debtTopPriorityRow struct {
	ID         string `json:"id"`
	Severity   string `json:"severity"`
	File       string `json:"file"`
	Line       int    `json:"line"`
	EstMinutes int    `json:"est_minutes"`
	Problem    string `json:"problem"`
}

// renderDebtDashboardJSON renders the same view renderDebtDashboard prints as
// one indented JSON document. Every array is non-nil, so an empty store yields
// [] rather than null.
func renderDebtDashboardJSON(sums []localdebt.Summary, topN int, hydrate func(ids []string) ([]localdebt.Record, error)) (string, error) {
	view, err := buildDebtDashboard(sums, topN, hydrate)
	if err != nil {
		return "", err
	}
	red := log.NewRedactor("")
	s := view.sum
	doc := debtDashboardJSON{
		Totals: debtTotalsJSON{
			Total: s.Total, Open: s.Open, Deferred: s.Deferred, Resolved: s.Resolved, Wontfix: s.Wontfix,
			Unreproducible: s.Unreproducible, AttemptsExhausted: s.AttemptsExhausted, ReconcilerCorrections: s.ReconcilerCorrections,
		},
		BySeverity: make([]debtSeverityJSON, 0, len(s.BySeverity)),
		Matrix: debtMatrixJSON{
			Groups: append([]string{}, s.Matrix.Groups...),
			Rows:   make([]debtMatrixRowJSON, 0, len(s.Matrix.Rows)),
			Totals: debtMatrixTotalsJSON{Open: append([]int{}, s.Matrix.Totals...), Total: s.Open},
		},
		ByComponent: make([]debtComponentJSON, 0, len(s.ByComponent)),
		ByMonth:     make([]debtMonthJSON, 0, len(view.months)),
		TopPriority: make([]debtTopPriorityRow, 0, len(view.top)),
	}
	for _, c := range s.BySeverity {
		doc.BySeverity = append(doc.BySeverity, debtSeverityJSON{Severity: c.Severity, debtTotalsJSON: debtTotalsJSON{
			Total: c.Total, Open: c.Open, Deferred: c.Deferred, Resolved: c.Resolved, Wontfix: c.Wontfix,
			Unreproducible: c.Unreproducible, AttemptsExhausted: c.AttemptsExhausted, ReconcilerCorrections: c.ReconcilerCorrections,
		}})
	}
	for _, r := range s.Matrix.Rows {
		doc.Matrix.Rows = append(doc.Matrix.Rows, debtMatrixRowJSON{Severity: r.Severity, debtMatrixTotalsJSON: debtMatrixTotalsJSON{Open: r.Open, Total: r.Total}})
	}
	for _, c := range s.ByComponent {
		doc.ByComponent = append(doc.ByComponent, debtComponentJSON{Component: red.Redact(c.Component), Unresolved: c.Total})
	}
	for _, m := range view.months {
		doc.ByMonth = append(doc.ByMonth, debtMonthJSON{Month: m.month, Unresolved: m.count})
	}
	for _, r := range view.top {
		doc.TopPriority = append(doc.TopPriority, debtTopPriorityRow{
			ID: r.ID, Severity: r.Severity, File: red.Redact(r.File), Line: r.Line,
			EstMinutes: r.EstMinutes, Problem: red.Redact(r.RowProblem()),
		})
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

type debtMonthCount struct {
	month string
	count int
}

// debtMonthHistogram counts live items per calendar month (the YYYY-MM prefix of
// the summary's timestamp), sorted oldest month first. A timestamp too short or
// malformed to carry a valid month prefix is bucketed under "unknown", sorted
// last.
func debtMonthHistogram(sums []localdebt.Summary) []debtMonthCount {
	counts := map[string]int{}
	for _, r := range sums {
		if !debtIsLiveStatus(r.Status) {
			continue
		}
		m := "unknown"
		if len(r.Timestamp) >= 7 {
			if _, err := time.Parse("2006-01", r.Timestamp[:7]); err == nil {
				m = r.Timestamp[:7]
			}
		}
		counts[m]++
	}
	out := make([]debtMonthCount, 0, len(counts))
	for m, n := range counts {
		out = append(out, debtMonthCount{month: m, count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		// "unknown" sorts last; otherwise oldest month first.
		if (out[i].month == "unknown") != (out[j].month == "unknown") {
			return out[j].month == "unknown"
		}
		return out[i].month < out[j].month
	})
	return out
}

// debtMarkdownCell makes a value safe to embed in a Markdown table cell: a
// crafted or hand-edited field cannot break the table's column count, yet the
// cell still renders a pipe and `debt import` reads it back as one.
func debtMarkdownCell(s string) string {
	return debtMarkdownSafe(s, false)
}

// debtMarkdownSafe is the one cell-safety pass shared by the table cells
// (debtMarkdownCell) and the report headings (debtReportHeading): newlines
// collapse to spaces, and with keepPipe=false literal pipes are escaped as `\|`
// so a field cannot break a table's column count; a heading keeps the pipe,
// which cannot break it. It is distinct from this package's sanitizeCell
// (which strips terminal control sequences for the scorecard's plain-text
// tables) because the hazard is different: here it is Markdown structure, not
// ANSI injection.
func debtMarkdownSafe(s string, keepPipe bool) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if !keepPipe {
		s = strings.ReplaceAll(s, "|", `\|`)
	}
	// The two hazards compose rather than compete. sanitizeCell strips ESC/C0/C1,
	// DEL and U+2028/U+2029: the dashboard writes to the TERMINAL by default, so a
	// finding carrying an ANSI sequence would erase or overwrite the rows above it
	// exactly as in `debt list`. `<` and `>` are then escaped for the OTHER sink —
	// the --output file, which is Markdown and renders embedded HTML verbatim, so
	// a model-authored `<img src=x onerror=...>` in a finding would become live
	// markup in whatever renders the published page. Store content is generated by
	// the reconcile fan-out, not hand-curated, so neither sink can trust the text.
	s = sanitizeCell(s)
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return strings.TrimSpace(s)
}
