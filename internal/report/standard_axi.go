package report

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	goaxi "github.com/samestrin/go-axi"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/reconcile"
)

// axiFindingsPayload is the unpaginated --axi findings document: a single
// standard TOON tabular array, findings[N]{...}:.
type axiFindingsPayload struct {
	Findings []toon.Object `toon:"findings"`
}

// axiPaginatedPayload is the paginated --axi findings document. Rows are capped
// BEFORE encoding, so the header N always equals the rows emitted and the
// payload stays decodable by a stock TOON reader; the true pre-truncation count
// rides the sibling `total` key beside `truncated` (AC8). Both keys appear in
// every payload, cut or uncut, so the shape never depends on the cap.
type axiPaginatedPayload struct {
	Findings  []toon.Object `toon:"findings"`
	Total     int           `toon:"total"`
	Truncated bool          `toon:"truncated"`
}

// encodeAXI writes v as standard TOON through go-axi, which sanitizes every
// string before encoding, one rune at a time: it strips raw ESC/C1 control
// runes, U+2028/U+2029, Unicode Cf format characters (U+202E bidi overrides,
// U+200B zero-width space) and invalid UTF-8, but a stripped escape leaves its
// CSI parameter text ("[31m") as residue, since sequences are not consumed as
// units. That exact scope is pinned by TestRenderAXI_SanitizationScope.
// go-axi writes nothing on failure — verified against v0.4.0 (EncodeChecked:
// Sanitize → full Marshal → one writeLine, so a marshal fault precedes any
// byte) and pinned by TestEncodeAXI_WritesNothingOnFailure;
// its typed failures (*KeyCollisionError, *CycleError) are wrapped with %w so
// callers can still reach them via errors.As.
//
// The encode is goaxi.EncodeChecked, not bare Encode: a value whose encoding
// silently loses data (a TextMarshaler field toon-go drops, e.g.) fails loudly
// here at runtime instead of emitting a lossy payload that still parses.
// EncodeChecked writes nothing unless the verdict is OK, so the all-or-nothing
// guarantee above holds on the guard path too (pinned by
// TestEncodeAXI_FailsLoudlyOnLossyValue). The ~14% encode cost is a ratified
// tradeoff (2026-09-24): this is a cold admin-output path, and the test-only
// Check guard (axi_verdict_test.go) cannot see a payload shape added after it
// was written.
func encodeAXI(w io.Writer, v any) error {
	if _, err := goaxi.EncodeChecked(w, v); err != nil {
		return fmt.Errorf("axi encoder: %w", err)
	}
	return nil
}

// renderAXI re-encodes findings as a standard TOON (Token-Optimized Object
// Notation) tabular array — the token-dense machine payload for the
// agent-experience (--axi) mode. The base columns mirror the atcr-findings/v1
// reconciled 9-column contract field-for-field, then add the finding's id, so the
// payload is a re-encoding of the same machine contract a --format json consumer
// sees, not a new schema.
//
// The optional per-finding signals (disagreement, verification.*,
// evidence_exec.*, fix_warning, fix_review) are additive columns declared only
// when some finding carries them (axiColumnsFor). Rows are ordered toon.Objects
// so the dynamic column set keeps its fixed order under goaxi.Encode. Zero
// findings encode as the TOON empty-array form findings[0]: (AC 01-01 Edge
// Case 1), never a human "No findings." sentence.
//
// axi.md design-tension resolutions (AC 01-02 Scenario 3):
//   - Principle 2 ("3–4 default fields") is applied (owner decision 2026-11-27,
//     EST-9320 Q3): fields selects the columns, and its zero value is the
//     four-field default FindingsFieldsDefault. AllFields restores every column
//     above, so axi stays a faithful re-encoding on request; the JSON contract
//     itself is never projected.
//   - Principle 4 ("pre-computed aggregates") is honored via the array header's
//     count, the paginated payload's `total` key, and the run metadata carried on
//     the review path (AC 01-03) — not a separate aggregation pass here.
func renderAXI(w io.Writer, findings []reconcile.JSONFinding, fields Fields) error {
	doc, err := axiFindingsDoc(findings, fields)
	if err != nil {
		return err
	}
	return encodeAXI(w, doc)
}

// axiFindingsDoc builds the unpaginated findings document renderAXI encodes.
// Split out so tests can run goaxi.Check over the exact value that is emitted.
func axiFindingsDoc(findings []reconcile.JSONFinding, fields Fields) (axiFindingsPayload, error) {
	rows, err := axiRows(findings, findings, fields, false)
	if err != nil {
		return axiFindingsPayload{}, err
	}
	return axiFindingsPayload{Findings: rows}, nil
}

// axiRows builds one ordered TOON row per finding in emitted, projected onto
// fields. The optional columns AllFields declares come from all, the full
// findings list, so the schema never depends on a row cap. A named selection
// declares exactly the columns it names, carried or not. The slice is never
// nil, so an empty list encodes as findings[0]: rather than a null value. full
// prints every free-text cell whole (--full) instead of cutting it (AXICell).
func axiRows(all, emitted []reconcile.JSONFinding, fields Fields, full bool) ([]toon.Object, error) {
	names, err := fields.resolve(FindingsFieldsDefault, FindingsFields)
	if err != nil {
		return nil, err
	}
	cols := axiColumnsFor(all)
	if names != nil {
		// Every optional block is built so any named column has a cell; the
		// projection drops the rest.
		cols = axiColumns{disagreement: true, verification: true, evidence: true, fixWarning: true, fixReview: true}
	}
	rows := make([]toon.Object, 0, len(emitted))
	for _, f := range emitted {
		row := axiRow(f, cols, full)
		if names != nil {
			row = project(row, names)
		}
		rows = append(rows, toon.NewObject(row...))
	}
	return rows, nil
}

// axiRow encodes one finding. The id column (JSONFinding.ID, Epic 35.16.11.3)
// follows the nine base columns and precedes the additive ones; it is always
// declared, and a finding with no ID (a findings.json written before the field
// existed) encodes it as "". The legacy pipe encoder's header() deliberately
// omits it, since those bytes are frozen. est_minutes, exit_code and challenge_survived are
// typed numbers/booleans; every free-text field goes through AXICell. In a mixed
// payload (only some findings carry a declared block) an absent block encodes
// as null — TOON's absence form — so a stock typed decoder with pointer fields
// accepts the whole document; "" in a typed column would make toon.Unmarshal
// reject the payload ("cannot assign string to int"). The legacy pipe path
// keeps its quoted empty-string cells, which are frozen bytes.
func axiRow(f reconcile.JSONFinding, cols axiColumns, full bool) []toon.Field {
	cell := func(s string) string { return AXICell(s, full) }
	fields := []toon.Field{
		{Key: "severity", Value: cell(f.Severity)},
		{Key: "file:line", Value: cell(fmt.Sprintf("%s:%d", f.File, f.Line))},
		{Key: "problem", Value: cell(f.Problem)},
		{Key: "fix", Value: cell(f.Fix)},
		{Key: "category", Value: cell(f.Category)},
		{Key: "est_minutes", Value: f.EstMinutes},
		{Key: "evidence", Value: cell(f.Evidence)},
		{Key: "reviewers", Value: cell(strings.Join(f.Reviewers, ","))},
		{Key: "confidence", Value: cell(f.Confidence)},
		{Key: "id", Value: cell(f.ID)},
	}
	if cols.disagreement {
		fields = append(fields, toon.Field{Key: "disagreement", Value: cell(f.Disagreement)})
	}
	if cols.verification {
		var verdict, skeptic, notes string
		var survived any = nil
		if v := f.Verification; v != nil {
			verdict, skeptic, notes, survived = v.Verdict, v.Skeptic, v.Notes, v.ChallengeSurvived
		}
		fields = append(fields,
			toon.Field{Key: "verification.verdict", Value: cell(verdict)},
			toon.Field{Key: "verification.skeptic", Value: cell(skeptic)},
			toon.Field{Key: "verification.notes", Value: cell(notes)},
			toon.Field{Key: "verification.challenge_survived", Value: survived})
	}
	if cols.evidence {
		var command, excerpt string
		var exitCode any = nil
		if e := f.EvidenceExec; e != nil {
			command, excerpt, exitCode = e.Command, e.OutputExcerpt, e.ExitCode
		}
		fields = append(fields,
			toon.Field{Key: "evidence_exec.command", Value: cell(command)},
			toon.Field{Key: "evidence_exec.exit_code", Value: exitCode},
			toon.Field{Key: "evidence_exec.output_excerpt", Value: cell(excerpt)})
	}
	if cols.fixWarning {
		fields = append(fields, toon.Field{Key: "fix_warning", Value: cell(f.FixWarning)})
	}
	if cols.fixReview {
		fields = append(fields, toon.Field{Key: "fix_review", Value: cell(f.FixReview)})
	}
	return fields
}

// AXICell prepares one free-text AXI cell. It caps the cell at maxTextLen runes
// (the same bound the md/checklist views apply). A findings row is one physical
// line, so without a per-cell cap one reviewer-controlled field could render as a
// multi-megabyte line and blow an agent consumer's context budget. Fields of at
// most maxTextLen runes pass through verbatim (AC2). The go-axi sanitizer runs
// BEFORE the cap so the bound applies to the emitted text: invalid UTF-8 is
// stripped (never turned into U+FFFD by the []rune conversion an over-cap field
// would hit) and control bytes do not eat the cap (a field whose sanitized text
// fits is not cut).
//
// A cut cell says so in place (Exception 3, axi.md principle 3): after the
// ellipsis comes "(truncated: true, full size: N chars; --full prints it
// whole)", N counting the runes of the sanitized text, so an agent knows how
// much it did not see and how to get it. full is that route: the cell is
// sanitized but never cut. The debt renderers share this helper so every AXI
// cell is cut, and restored, the same way.
func AXICell(s string, full bool) string {
	s = goaxi.SanitizeString(s)
	n := utf8.RuneCountInString(s)
	if full || n <= maxTextLen {
		return s
	}
	return truncate(s, maxTextLen) + fmt.Sprintf(" (truncated: true, full size: %d chars; --full prints it whole)", n)
}

// singleRowAXI builds a one-row standard TOON array named name. header is the
// single source of the column order, so a header/value width mismatch is an
// internal bug reported as an error rather than a misaligned payload.
func singleRowAXI(name string, header []string, values []any) (toon.Object, error) {
	if len(values) != len(header) {
		return toon.Object{}, fmt.Errorf("axi encoder: %s row has %d columns, header declares %d", name, len(values), len(header))
	}
	fields := make([]toon.Field, len(header))
	for i, h := range header {
		fields[i] = toon.Field{Key: h, Value: values[i]}
	}
	return toon.NewObject(toon.Field{Key: name, Value: []toon.Object{toon.NewObject(fields...)}}), nil
}

// reviewSummaryAXIDoc builds the one-row review_summary document, projected
// onto fields. Identity fields are strings; counts are bare TOON integers. A
// coverage column named for a run that measured none is null, not a 0 that
// would read as "nothing covered".
func reviewSummaryAXIDoc(s ReviewSummaryAXI, fields Fields) (toon.Object, error) {
	names, err := fields.resolve(ReviewSummaryFieldsDefault, ReviewSummaryFields)
	if err != nil {
		return toon.Object{}, err
	}
	values := []any{
		s.ID, s.Dir, s.AgentsSucceeded, s.AgentsTotal, s.AgentsFailed, s.AgentsTimedOut,
		s.APICalls, s.FindingsTotal, s.FindingsCritical, s.FindingsHigh, s.FindingsMedium, s.FindingsLow,
	}
	for _, v := range s.coverageValues() {
		values = append(values, v)
	}
	if names == nil {
		return singleRowAXI("review_summary", s.header(), values)
	}
	full := make([]toon.Field, len(ReviewSummaryFields))
	for i, h := range ReviewSummaryFields {
		var v any // null when the coverage columns were not measured
		if i < len(values) {
			v = values[i]
		}
		full[i] = toon.Field{Key: h, Value: v}
	}
	row := project(full, names)
	return toon.NewObject(toon.Field{Key: "review_summary", Value: []toon.Object{toon.NewObject(row...)}}), nil
}

// homeViewAXIDoc builds the one-row home document. All five fields are strings;
// telemetry (epic 165 T4) is the caller-resolved usage-ping state, "on" or "off".
func homeViewAXIDoc(s HomeViewAXI) (toon.Object, error) {
	return singleRowAXI("home", homeViewAXIStandardHeader, []any{s.ExecPath, s.Description, s.ReviewID, s.ReviewStatus, s.Telemetry})
}
