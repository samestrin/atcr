package reconcile

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/samestrin/atcr/internal/atomicfs"
	"github.com/samestrin/atcr/internal/history"
	"github.com/samestrin/atcr/internal/stream"
	reclib "github.com/samestrin/atcr/reconcile"
)

// Reconciled artifact filenames.
const (
	FindingsTxt   = "findings.txt"
	FindingsJSON  = "findings.json"
	ReportMD      = "report.md"
	SummaryJSON   = "summary.json"
	AmbiguousJSON = "ambiguous.json"
	// UnresolvedJSON is the Tier 4 content-resolution sidecar (Epic 35.16.6.5):
	// findings whose cited file does not exist and whose described constructs are
	// declared nowhere in the tracked tree. It is the preserve-never-delete half
	// of routing them out of the primary stream.
	UnresolvedJSON = "unresolved.json"
	// SuppressedJSON is the .atcr/ignore.yaml sidecar (Epic 40.0): the findings
	// an ignore rule dropped from the primary stream, each with the rule that
	// matched it. Written on every run, `[]` when nothing was suppressed.
	SuppressedJSON = "suppressed.json"
	// DisagreementsJSON is the disagreement-radar handoff artifact (Epic 3.2) —
	// the stable, versioned queue Epic 6.0 (Cross-Examination) consumes directly.
	DisagreementsJSON = "disagreements.json"
)

// Verification is ATCR's compatibility alias for the library Verification type.
// The canonical definition was extracted to github.com/samestrin/atcr/reconcile
// (Epic 8.0); this alias keeps internal/reconcile and every existing consumer
// compiling unchanged until they flip to the library import in Phase 3. Because
// it is a type alias, the type is identical — JSON serialization and the
// *Verification pointer carried on Merged are byte-for-byte unchanged.
//
// Epic 3.0 contract (unchanged): when populating this block, the writing stage
// MUST validate Verdict against the allowed enum values before persisting; an
// empty Verdict is a contract violation. Readers do not re-validate the enum.
type Verification = reclib.Verification

// Verdict enum values for Verification.Verdict (Epic 3.0), re-exported from the
// extracted library so internal lookups and external callers keep a stable
// symbol. The verify stage validates skeptic output against this set before
// persisting; the gate reads these to exclude refuted findings and, under
// requireVerified, to count only confirmed ones.
const (
	VerdictConfirmed    = reclib.VerdictConfirmed
	VerdictRefuted      = reclib.VerdictRefuted
	VerdictUnverifiable = reclib.VerdictUnverifiable
)

// JSONFinding is the findings.json record schema (AC 01-06). It is the stable,
// re-readable structured contract the report command renders views over.
// The schema is additively extended by later epics (path-validation 5.x,
// cross-examination 6.x); all such fields are omitempty for backward
// byte-compatibility with pre-extension findings.json.
//
// Verification carries the adversarial-verification block (Epic 3.0). It is
// populated by the verify stage and omitted from JSON output when nil
// (omitempty); reconcile-time producers leave it empty.
type JSONFinding struct {
	Severity     string        `json:"severity"`
	File         string        `json:"file"`
	Line         int           `json:"line"`
	Problem      string        `json:"problem"`
	Fix          string        `json:"fix"`
	Category     string        `json:"category"`
	EstMinutes   int           `json:"est_minutes"`
	Evidence     string        `json:"evidence"`
	Reviewers    []string      `json:"reviewers"`
	Confidence   string        `json:"confidence"`
	Disagreement string        `json:"disagreement,omitempty"`
	Verification *Verification `json:"verification,omitempty"` // populated by verify stage; omitted when nil
	// PathValid / PathWarning carry file-existence validation (Epic 5.0). Both
	// are omitempty so a finding that was never validated (or whose path exists)
	// serializes byte-identically to pre-5.0 findings.json — only a flagged
	// hallucinated path adds path_warning.
	//
	// CONTRACT: path_warning is the authoritative signal — a non-empty value
	// means the path did not resolve under the reviewed repo root — File's, or
	// (Epic 35.16.15 T4) the cleared sibling_location's, which the warning then
	// names; path_valid tracks File alone. path_valid is
	// auxiliary and MUST NOT be read in isolation: under omitempty, "validated
	// but missing" and "never validated" both serialize as an absent path_valid
	// (false), so the two states are indistinguishable from path_valid alone.
	// Consumers and the report layer key display off path_warning.
	PathValid   bool   `json:"path_valid,omitempty"`
	PathWarning string `json:"path_warning,omitempty"`
	// UnresolvedReason records WHY the Tier 4 content check routed this finding
	// to the sidecar, for the one consumer that cannot recover from a wrong
	// routing. It is set only on routed records and is omitempty, so a finding
	// that stayed in the primary stream — and every pre-35.16.6.8 findings.json —
	// serializes byte-identically.
	//
	// An empty value on a routed record means the ordinary no-match: the anchors
	// appear nowhere in the tracked tree. See reclib.UnresolvedReasonDocShield.
	UnresolvedReason string `json:"unresolved_reason,omitempty"`
	// SourceCategories carries reclib.Merged.SourceCategories — each source
	// finding's own category beside the cluster-modal Category — so a record
	// routed into Result.Unresolved keeps it for the scorecard bridge. It is
	// in-process only (json:"-"): findings.json and unresolved.json are
	// byte-identical, and a record read back from disk has none.
	SourceCategories []SourceCategory `json:"-"`
	// SuppressedBy is the .atcr/ignore.yaml rule that routed this finding into
	// Result.Suppressed (Epic 40.0). Set only on suppressed records, so
	// findings.json never carries it and serializes byte-identically.
	SuppressedBy *IgnoreRule `json:"suppressed_by,omitempty"`
	// PathSuggestion is the candidate-index correction for a hallucinated path
	// (Epic 5.4): the real tracked file the finding most likely meant. omitempty
	// keeps findings.json byte-identical to pre-5.4 output when no suggestion is
	// present. It is advisory only — File (the original cited path) is never
	// rewritten — and is set only alongside a non-empty path_warning.
	PathSuggestion string `json:"path_suggestion,omitempty"`
	// SiblingLocation is the cross-branch routing marker (Epic 35.16.15), a
	// file:line. ATCR-internal, copied from stream.Finding by ToJSONFinding;
	// omitempty keeps findings.json byte-identical when no marker is set.
	SiblingLocation string `json:"sibling_location,omitempty"`
	// FallbackReviewers maps a reviewer name to the net MODEL that served its slot
	// when that reviewer was served by a litellm fallback (Epic 19.10 F5) — the
	// served model, not the per-persona substituted-from name, so two personas on
	// one net model share a value and collapse. Like PathValid/PathWarning it is
	// ATCR-internal provenance — NOT a
	// field on the extracted library Merged — stamped post-merge on the
	// RunReconcile cached path (stampFallbackProvenance), and left empty on the
	// no-I/O derived path. omitempty keeps a run with no fallback substitution
	// byte-identical to pre-19.10 findings.json. Reconcile's distinct-reviewer
	// independence count (disagree.go) reads it to collapse reviewers sharing one
	// non-empty fallback target into a single voice, so a net model backing
	// multiple personas is not double-counted as distinct reviewers.
	FallbackReviewers map[string]string `json:"fallback_reviewers,omitempty"`
	// ClusterMerged marks the record that resulted from inline application of a
	// judge gray-zone "merge" ruling (Epic 6.1): the cross-examination stage
	// unioned a gray-zone cluster's members into this single finding. omitempty
	// keeps every non-merged findings.json record byte-identical. It is the
	// idempotency marker the debate radar filters on so a re-run never re-merges an
	// already-applied cluster (AC4); it is never set by any reconcile-time path.
	ClusterMerged bool `json:"cluster_merged,omitempty"`
	// ClusterID is the stable, content-addressed AmbiguousCluster.ID of the
	// gray-zone cluster that produced an inline-merged survivor (Epic 6.2). It is
	// stamped alongside ClusterMerged by the cross-examination apply path
	// (internal/debate/cluster.go applyOneClusterMerge) and read by the debate
	// radar (internal/debate/cluster.go filterMergedClusters), which keys merge
	// idempotency on cluster identity rather than File+Line alone — so a second
	// DISTINCT cluster co-located at the same canonical File+Line is no longer
	// over-suppressed once the first is merged. The cross-package symbols are
	// named (not line-numbered) so the reference survives line shifts; grep them
	// if either path moves. This field is intended ONLY for that debate inline-
	// merge stamping: reconcile-time producers MUST leave it empty, and omitempty
	// keeps every non-merged record byte-identical to pre-6.2 findings.json.
	ClusterID string `json:"cluster_id,omitempty"`
	// FixWarning records a non-fatal fix-generation warning (Epic 7.0): when the
	// executor errors or returns an empty completion for a finding it was eligible
	// to fix — or when the generated fix fails the local syntax guard (Epic 7.1),
	// stamped as "invalid_syntax: <parser error>" while the attempted fix stays in
	// Fix — the warning is stamped here instead of failing the run, so a downstream
	// consumer (the report, the Epic 7.3 PR action) can see the fix was attempted
	// and why it is absent or flagged. omitempty keeps every finding without a
	// fix-generation warning byte-identical to pre-7.0 findings.json; reconcile-time
	// producers MUST leave it empty (it is set only by the verify fix phase).
	FixWarning string `json:"fix_warning,omitempty"`
	// FixReview records a NEEDS_REVIEW annotation on a fix that was ACCEPTED but
	// carries a SOFT over-simplification smell — a lint/type suppression, an empty
	// catch, or a stub body — detected by the diff-smell gate before the fix was
	// written (Epic 35.3, internal/verify/diffsmell.go). It is deliberately NOT
	// FixWarning: a warning means the fix is absent or unusable, whereas a
	// FixReview finding carries a real, usable Fix that merely took a shortcut a
	// human should look at. The two are mutually exclusive in practice but the
	// invariant that matters is the FixWarning one — a good Fix never carries a
	// FixWarning. HARD smells (test_only, weakened_assertion) never reach this
	// field; they withhold the fix and stamp FixWarning instead.
	//
	// omitempty keeps every finding without a review annotation byte-identical to
	// pre-35.3 findings.json; like FixWarning it is ATCR-internal provenance (not a
	// field on the extracted library Finding) and reconcile-time producers MUST
	// leave it empty — it is set only by the verify fix phase.
	FixReview string `json:"fix_review,omitempty"`
	// EvidenceExec carries the execution-reproduction block (Epic 11.0): the
	// command a repro/skeptic agent ran in the sandbox, its exit code, and a
	// truncated output excerpt. It is set ONLY by the repro write-back (a
	// reproduced finding also gets Verification.Verdict=confirmed, skeptic="repro"),
	// never by any reconcile-time path. omitempty keeps every non-reproduced record
	// byte-identical to pre-11.0 findings.json.
	EvidenceExec *EvidenceExec `json:"evidence_exec,omitempty"`
	// Justification is the narrative context extracted at reconcile time from the
	// originating source's review.md (Epic 18.2): the human-readable explanation a
	// reviewer wrote alongside its terse findings.txt row, matched best-effort by
	// file:line and carried forward so a downstream TD-resolution consumer inherits
	// the reasoning instead of re-deriving it from raw review.md files. Set ONLY by
	// stampJustifications on the reconcile path; distinct from Verification.Notes
	// (skeptic/judge reasoning, a different concept). No match leaves it empty, and
	// omitempty keeps a finding with no matched narrative byte-identical to pre-18.2
	// findings.json. It lands ONLY here — never in the TD README table's Problem
	// cell, whose column structure Epic 18.1 freezes.
	Justification string `json:"justification,omitempty"`
	// SourceReport is the back-reference to the review.md section the Justification
	// was extracted from (Epic 18.2): path (review-dir-relative) plus the anchor
	// line and nearest heading, so a consumer can navigate to full detail without
	// re-deriving the mapping. Set alongside Justification by stampJustifications;
	// nil (omitempty) when no narrative matched, keeping output byte-identical.
	SourceReport *SourceReport `json:"source_report,omitempty"`
	// ID is the finding's stable address on the wire (Epic 35.16.11.3):
	// history.FindingID over the EMITTED File, Line and Problem — the same function
	// localdebt.Record.StampID uses, so a consumer can hand it to
	// `atcr debt resolve <id>`. It is opaque; consumers must not recompute it. On
	// the RunReconcile path it is stamped after stampSymbolAnchors, so the hashed
	// Problem is the "(symbol) "-anchored text. omitempty keeps a findings.json
	// written before this epic byte-identical when re-marshaled.
	ID string `json:"id,omitempty"`
	// ConfidenceDiscount is the reason reconcile lowered CONFIDENCE below what the
	// reviewer count alone earns (Epic 35.16.17): today only the panel-wide-
	// instruction reason (reclib.PanelWideReason), set when every reviewer filed one
	// invariant finding in one file with near-identical evidence, so their
	// agreement was the shared instruction speaking rather than independent
	// corroboration. It is copied from reclib.Merged.ConfidenceDiscount on the
	// derived path, recomputed by the cluster merge (MergeJSONFindings) and kept
	// consistent by the fallback recompute (recomputeFallbackConfidence). It records
	// the reconcile-time decision: a later verify verdict may restate CONFIDENCE
	// and leaves this as provenance. Like FixWarning it is ATCR-internal (not a
	// field on the extracted library Finding). omitempty keeps every undiscounted
	// finding byte-identical to pre-35.16.17 findings.json.
	ConfidenceDiscount string `json:"confidence_discount,omitempty"`
	// SourceQuotes is the independence provenance (Epic 99 T4): each source
	// finding's reviewer, file, category and evidence, copied from
	// reclib.Merged.SourceQuotes on the derived path and unioned by the cluster
	// merge (MergeJSONFindings). The panel-wide test (reclib.IsPanelWideQuotes)
	// reads these, in reclib.Merge, the cluster merge and the fallback recompute
	// alike, so none of them restates a reviewer's quote from the joined
	// EVIDENCE. It rides findings.json because the cluster merge reads its
	// members back from disk. It is set only on a record merged from two or more
	// source findings: a one-finding record's EVIDENCE is its only quote, so it
	// carries none and serializes byte-identically under omitempty (memberQuotes).
	SourceQuotes []reclib.SourceQuote `json:"source_quotes,omitempty"`
	// VisualEvidence carries what the browser saw for a finding raised from a
	// visual run (Epic 36.0.3): the screenshots and console log the run wrote
	// under the review's visual/ directory, which the finding's EVIDENCE cell
	// names by review-dir-relative path. Stamped by stampVisualEvidence on the
	// RunReconcile path only for references whose sidecar file exists, so a
	// review with no visual run (and every pre-36.0.3 findings.json) is
	// byte-identical under omitempty.
	VisualEvidence *VisualEvidence `json:"visual_evidence,omitempty"`
}

// VisualEvidence is the browser evidence attached to a finding (Epic 36.0.3).
// Every path is relative to the review directory (e.g. "visual/home.png"), so a
// consumer resolves it against the same directory that holds reconciled/.
type VisualEvidence struct {
	// Screenshots are the screenshot files the finding's EVIDENCE names.
	Screenshots []string `json:"screenshots,omitempty"`
	// ConsoleLog is the console log file the finding's EVIDENCE names.
	ConsoleLog string `json:"console_log,omitempty"`
	// ConsoleExcerpt is the head of ConsoleLog, bounded by visualExcerptMaxLines
	// and visualExcerptMaxBytes.
	ConsoleExcerpt string `json:"console_excerpt,omitempty"`
}

// stampFindingIDs sets each record's ID to history.FindingID of its current
// File, Line and Problem. It must run after the last stamp that rewrites any of
// those three fields (stampSymbolAnchors on the RunReconcile path), or the ID
// names a Problem that is never emitted and matches no stored debt row.
func stampFindingIDs(jf []JSONFinding) {
	for i := range jf {
		jf[i].ID = history.FindingID(jf[i].File, jf[i].Line, jf[i].Problem)
	}
}

// SourceReport is the back-reference (Epic 18.2) from a reconciled finding to the
// review.md narrative section its Justification was extracted from. Path is
// relative to the review directory (e.g. "sources/host/review.md") so a consumer
// can resolve it against the same review dir that holds reconciled/findings.json.
// Line is the 1-based line in that review.md where the file:line match anchored;
// Section is the nearest enclosing Markdown heading (both omitempty when absent).
type SourceReport struct {
	Path    string `json:"path"`
	Line    int    `json:"line,omitempty"`
	Section string `json:"section,omitempty"`
}

// EvidenceExec is the executable-evidence block attached to a finding that was
// reproduced by running code in the sandbox (Epic 11.0). It is the categorical
// upgrade from asserted to demonstrated: a finding carrying it cannot be a
// hallucination, and it hands the resolver a failing command to start from.
type EvidenceExec struct {
	// Command is the human-readable command that was executed.
	Command string `json:"command"`
	// ExitCode is the command's exit status (non-zero == reproduced failure).
	ExitCode int `json:"exit_code"`
	// OutputExcerpt is the captured combined output, truncated to a budget.
	OutputExcerpt string `json:"output_excerpt"`
	// BackendName names the sandbox backend that ran the command. It is set when
	// the result originated from an execution-gated tool so the evidence trail
	// can distinguish a docker-backed run from an os-level fallback run.
	BackendName string `json:"backend_name,omitempty"`
}

// recordQuotes is the JSONFinding.SourceQuotes value for a merged finding's
// quotes: nil for a one-finding record, whose EVIDENCE is its only quote
// (memberQuotes restates it exactly), so its findings.json is unchanged. Shared,
// not copied: nothing mutates the provenance after Merge.
func recordQuotes(quotes []reclib.SourceQuote) []reclib.SourceQuote {
	if len(quotes) < 2 {
		return nil
	}
	return quotes
}

// JSONFindings converts the merged findings to their JSON schema records.
//
// Path-validation fields (PathValid/PathWarning/PathSuggestion) are NOT carried
// here: the extracted library Merged no longer holds them (Epic 8.0 Phase 2
// Clarification Q1). When this Result was produced by RunReconcile, the
// path-stamped records were cached on it (after validateFindingPaths ran over the
// JSONFinding layer), so this returns those — every consumer sees identical,
// path-validated records. A Result built directly (no path validation) derives
// fresh path-less records from the merged findings.
func (r Result) JSONFindings() []JSONFinding {
	// Return cached path-stamped records when available; otherwise derive fresh
	// path-less records from the merged findings. The cache-vs-derivation split
	// is intentional: RunReconcile validates paths once and reuses the result.
	if r.jsonFindings != nil {
		return r.jsonFindings
	}
	out := make([]JSONFinding, 0, len(r.Findings))
	for _, m := range r.Findings {
		out = append(out, JSONFinding{
			Severity:     m.Severity,
			File:         m.File,
			Line:         m.Line,
			Problem:      m.Problem,
			Fix:          m.Fix,
			Category:     m.Category,
			EstMinutes:   m.EstMinutes,
			Evidence:     m.Evidence,
			Reviewers:    m.Reviewers,
			Confidence:   m.Confidence,
			Disagreement: m.Disagreement,
			// Verification pointer identity is intentionally preserved (not deep-copied)
			// because gate.go IsFailing and debate cross-examination mutate the same
			// block referenced by the merged finding.
			Verification: m.Verification,
			// Shared, not deep-copied: nothing mutates the provenance after Merge.
			SourceCategories: m.SourceCategories,
			// Merge is the only place that can decide the discount (it reads each
			// member's file and evidence), so the reason is carried, not recomputed.
			ConfidenceDiscount: m.ConfidenceDiscount,
			SourceQuotes:       recordQuotes(m.SourceQuotes),
			// FixWarning and FixReview intentionally not copied: both are set by the
			// verify fix phase (executor.go generateFixes) after reconcile, so the
			// reconcile path owns only the pre-fix merged state.
			// EvidenceExec intentionally not copied: the extracted library Finding does
			// not carry this Epic 11.0 field, and derivation-time producers never hold
			// it. It is preserved only on the cached path-stamped records produced by
			// RunReconcile (which already stamped it via repro write-back before caching).
			// If this derived path is ever used for a stamped finding, carry it here.
		})
	}
	// No symbol anchoring happens on this path, so the merged Problem is the
	// emitted one. RunReconcile re-stamps after anchoring before it caches.
	stampFindingIDs(out)
	return out
}

// ambiguousWire is the on-disk shape of an ambiguous.json cluster. Its Findings
// are ATCR stream.Finding values (no json tags → PascalCase keys, every field
// present including the zero-valued path-validation fields), reproducing the
// pre-extraction byte layout exactly. The extracted library AmbiguousCluster
// carries the stdlib-only reconcile.Finding (lowercase tags, omitempty, no path
// fields), which serializes differently; ATCR converts to this wire type so
// ambiguous.json stays byte-identical across the Epic 8.0 extraction (AC 01-05).
type ambiguousWire struct {
	ID         string           `json:"id"`
	File       string           `json:"file"`
	Line       int              `json:"line"`
	Similarity float64          `json:"similarity"`
	Findings   []stream.Finding `json:"findings"`
}

// toAmbiguousWire converts library AmbiguousClusters to the ATCR on-disk wire
// shape, mapping each library finding back to a stream.Finding (path fields zero,
// as they were at reconcile time — the ambiguous sidecar predates path validation).
func toAmbiguousWire(clusters []AmbiguousCluster) []ambiguousWire {
	out := make([]ambiguousWire, len(clusters))
	for i, c := range clusters {
		fs := make([]stream.Finding, len(c.Findings))
		for j, f := range c.Findings {
			// Inline the library Finding -> stream.Finding field map — permanently
			// inline per Epic 8.0 Clarification Q8 (2026-06-23): this is a distinct
			// direction/purpose from adapter.ToJSONFinding, not a pending collapse.
			// CanonicalCategory is intentionally left empty on findings rebuilt after
			// reconcile: it is populated only at the parse boundary and no non-test
			// consumer reads it yet, so it stays empty until one migrates.
			fs[j] = stream.Finding{
				Severity:   f.Severity,
				File:       f.File,
				Line:       f.Line,
				Problem:    f.Problem,
				Fix:        f.Fix,
				Category:   f.Category,
				EstMinutes: f.EstMinutes,
				Evidence:   f.Evidence,
				Reviewer:   f.Reviewer,
				Reviewers:  f.Reviewers,
				Confidence: f.Confidence,
			}
		}
		out[i] = ambiguousWire{ID: c.ID, File: c.File, Line: c.Line, Similarity: c.Similarity, Findings: fs}
	}
	return out
}

// ambiguousHash digests the exact bytes Emit writes for ambiguous.json (the wire
// shape), recorded in summary.json as ambiguous_hash so a host copies it verbatim
// into adjudication.json. It must hash the SAME bytes ambiguous.json carries, so
// it serializes the wire type — not the library AmbiguousCluster (whose stdlib-only
// serialization differs).
func ambiguousHash(r Result) string {
	if len(r.ambiguousBytes) > 0 {
		return HashBytes(r.ambiguousBytes)
	}
	var buf bytes.Buffer
	if err := renderIndentedJSON(&buf, toAmbiguousWire(r.Ambiguous)); err != nil {
		panic(fmt.Sprintf("atcr: ambiguousHash: unreachable JSON render error: %v", err))
	}
	return HashBytes(buf.Bytes())
}

// Emit writes the four reconciled artifacts plus the ambiguous.json,
// disagreements.json, unresolved.json and suppressed.json sidecars into
// reconciledDir (created if absent). Each file is written atomically.
func Emit(reconciledDir string, r Result) error {
	if err := os.MkdirAll(reconciledDir, 0o755); err != nil {
		return fmt.Errorf("creating reconciled dir: %w", err)
	}
	jf := r.JSONFindings()
	df := BuildDisagreements(jf, r.Ambiguous)
	writers := []struct {
		name   string
		render func(io.Writer) error
	}{
		{FindingsTxt, func(w io.Writer) error { return RenderText(w, r) }},
		{FindingsJSON, func(w io.Writer) error { return RenderJSON(w, r) }},
		{ReportMD, func(w io.Writer) error {
			if err := renderMarkdown(w, r.Summary, jf, df, countDocShielded(r.Unresolved), r.ReviewerRoles); err != nil {
				return err
			}
			return writeSuppressedFooter(w, r.Suppressed)
		}},
		{SummaryJSON, func(w io.Writer) error { return renderIndentedJSON(w, r.Summary) }},
		{AmbiguousJSON, func(w io.Writer) error {
			if len(r.ambiguousBytes) > 0 {
				_, err := w.Write(r.ambiguousBytes)
				return err
			}
			return renderIndentedJSON(w, toAmbiguousWire(r.Ambiguous))
		}},
		{DisagreementsJSON, func(w io.Writer) error { return renderIndentedJSON(w, df) }},
		// Written unconditionally, like ambiguous.json: a consumer can then treat
		// an absent file as "produced before this epic" rather than having to
		// distinguish that from "this run routed nothing".
		{UnresolvedJSON, func(w io.Writer) error { return renderIndentedJSON(w, emptyIfNil(r.Unresolved)) }},
		// Unconditional for the same reason, so an absent file means "produced
		// before Epic 40.0", never "no rule matched".
		{SuppressedJSON, func(w io.Writer) error { return renderIndentedJSON(w, emptyIfNil(r.Suppressed)) }},
	}
	// Render every artifact first so a render error aborts before any file is
	// published — the published set is then never partially from this run.
	rendered := make(map[string][]byte, len(writers))
	for _, x := range writers {
		var buf bytes.Buffer
		if err := x.render(&buf); err != nil {
			return fmt.Errorf("rendering %s: %w", x.name, err)
		}
		rendered[x.name] = bytes.Clone(buf.Bytes())
	}
	// findings.json is published last: fanout reads its presence as the
	// "reconciled" marker (status.go), so every sibling must already exist.
	for _, x := range writers {
		if x.name == FindingsJSON {
			continue
		}
		if err := atomicfs.WriteFileAtomic(filepath.Join(reconciledDir, x.name), rendered[x.name]); err != nil {
			return err
		}
	}
	return atomicfs.WriteFileAtomic(filepath.Join(reconciledDir, FindingsJSON), rendered[FindingsJSON])
}

// emptyIfNil normalizes a nil finding slice to an empty one so the sidecar
// renders as `[]`, never `null`. ambiguous.json already has this shape (its wire
// conversion always allocates), and a consumer should not have to handle two
// spellings of "this run routed nothing".
func emptyIfNil(f []JSONFinding) []JSONFinding {
	if f == nil {
		return []JSONFinding{}
	}
	return f
}

// RenderText writes the reconciled 9-column findings.txt. The disagreement
// annotation, which has no column of its own, is folded into EVIDENCE so the
// machine contract preserves it.
//
// PathValid/PathWarning (the Epic 5.0 hallucinated-path signal) are
// intentionally NOT carried here: findings.txt is a fixed 9-column schema with
// no field for them, and — unlike the disagreement annotation — they are not
// folded into EVIDENCE so the column contract stays byte-stable for existing
// parsers. A consumer that needs the path-validation warning must read
// findings.json (path_warning) or report.md (the rendered "File not found"
// line), which are the authoritative carriers.
func RenderText(w io.Writer, r Result) error {
	records := r.JSONFindings()
	findings := make([]stream.Finding, 0, len(records))
	for _, rec := range records {
		// CanonicalCategory is intentionally left empty on findings rebuilt after
		// reconcile: it is populated only at the parse boundary and no non-test
		// consumer reads it yet, so it stays empty until one migrates.
		f := stream.Finding{
			Severity:   rec.Severity,
			File:       rec.File,
			Line:       rec.Line,
			Problem:    rec.Problem,
			Fix:        rec.Fix,
			Category:   rec.Category,
			EstMinutes: rec.EstMinutes,
			Evidence:   rec.Evidence,
			Reviewers:  rec.Reviewers,
			Confidence: rec.Confidence,
		}
		if rec.Disagreement != "" {
			if f.Evidence != "" {
				f.Evidence += " "
			}
			f.Evidence += "(disagreement: " + rec.Disagreement + ")"
		}
		findings = append(findings, f)
	}
	return stream.WriteReconciled(w, findings)
}

// RenderJSON writes findings.json: the structured, re-readable record array.
func RenderJSON(w io.Writer, r Result) error {
	return renderIndentedJSON(w, r.JSONFindings())
}

// ReadReconciledFindings loads reviewDir/reconciled/findings.json — the reader
// counterpart to RenderJSON, shared by the CLI report command and the MCP
// report handler so the findings.json contract has one loader. A missing file
// is returned as the raw os.ErrNotExist sentinel so each caller phrases its own
// "run reconcile first" guidance; an empty or malformed file is a parse error.
func ReadReconciledFindings(reviewDir string) ([]JSONFinding, error) {
	path := filepath.Join(reviewDir, reconciledSubdir, FindingsJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err // includes os.ErrNotExist
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("reconciled findings.json is empty")
	}
	var findings []JSONFinding
	if err := json.Unmarshal(data, &findings); err != nil {
		return nil, fmt.Errorf("parsing reconciled findings: %w", err)
	}
	return findings, nil
}

// ReadSuppressedFindings loads reviewDir/reconciled/suppressed.json, the
// findings .atcr/ignore.yaml rules dropped (Epic 40.0). A missing file (a
// review reconciled before the sidecar existed) is (nil, nil); a present but
// unparseable one is an error, so a consumer never reports zero suppressed
// when it could not tell.
func ReadSuppressedFindings(reviewDir string) ([]JSONFinding, error) {
	path := filepath.Join(reviewDir, reconciledSubdir, SuppressedJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var findings []JSONFinding
	if err := json.Unmarshal(data, &findings); err != nil {
		return nil, fmt.Errorf("parsing reconciled %s: %w", SuppressedJSON, err)
	}
	return findings, nil
}

// ReadAmbiguousClusters loads reviewDir/reconciled/ambiguous.json — the gray-zone
// sidecar the disagreement radar reads. A missing or empty file returns
// (nil, nil): the radar degrades to a findings-only view rather than erroring,
// since ambiguous.json is absent whenever a review produced no gray-zone pairs.
// A present-but-unparseable file is an error.
func ReadAmbiguousClusters(reviewDir string) ([]AmbiguousCluster, error) {
	path := filepath.Join(reviewDir, reconciledSubdir, AmbiguousJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	var clusters []AmbiguousCluster
	if err := json.Unmarshal(data, &clusters); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", AmbiguousJSON, err)
	}
	return clusters, nil
}

// ReadDisagreements loads reviewDir/reconciled/disagreements.json — the Epic 6.0
// cross-exam handoff queue written by Emit. A missing or empty file returns a
// zero DisagreementsFile (no error): a review with no disagreements still has a
// valid, empty queue. A present-but-unparseable file is an error.
func ReadDisagreements(reviewDir string) (DisagreementsFile, error) {
	path := filepath.Join(reviewDir, reconciledSubdir, DisagreementsJSON)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return DisagreementsFile{}, nil
		}
		return DisagreementsFile{}, err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return DisagreementsFile{}, nil
	}
	var df DisagreementsFile
	if err := json.Unmarshal(data, &df); err != nil {
		return DisagreementsFile{}, fmt.Errorf("parsing %s: %w", DisagreementsJSON, err)
	}
	if df.SchemaVersion != "" {
		wantMajor := strings.SplitN(DisagreementsSchemaVersion, ".", 2)[0]
		gotMajor := strings.SplitN(df.SchemaVersion, ".", 2)[0]
		if gotMajor != wantMajor {
			return DisagreementsFile{}, fmt.Errorf("%s: schema version %q is incompatible with reader version %q", DisagreementsJSON, df.SchemaVersion, DisagreementsSchemaVersion)
		}
	}
	return df, nil
}

// RenderMarkdown writes the human report.md. It builds the disagreements radar
// and delegates to renderMarkdown; Emit passes a pre-built radar to avoid the
// redundant BuildDisagreements call on the reconcile path.
func RenderMarkdown(w io.Writer, r Result) error {
	jf := r.JSONFindings()
	if err := renderMarkdown(w, r.Summary, jf, BuildDisagreements(jf, r.Ambiguous), countDocShielded(r.Unresolved), r.ReviewerRoles); err != nil {
		return err
	}
	return writeSuppressedFooter(w, r.Suppressed)
}

// writeSuppressedFooter appends the Epic 40.0 suppression footer to report.md:
// the suppressed count and each distinct rule reason, in first-seen order,
// with how many findings it hid. The reasons come from .atcr/ignore.yaml in
// the reviewed checkout, so a pull request can write them; they are escaped
// like every other free-text field, and the count keeps a rule that hides a
// PR's own findings visible to the reader. Nothing is written when nothing
// was suppressed, so report.md is byte-identical on the common path.
func writeSuppressedFooter(w io.Writer, suppressed []JSONFinding) error {
	if len(suppressed) == 0 {
		return nil
	}
	var reasons []string
	counts := map[string]int{}
	for _, f := range suppressed {
		reason := "(no reason recorded)"
		if f.SuppressedBy != nil && strings.TrimSpace(f.SuppressedBy.Reason) != "" {
			reason = esc(strings.TrimSpace(f.SuppressedBy.Reason))
		}
		if counts[reason] == 0 {
			reasons = append(reasons, reason)
		}
		counts[reason]++
	}
	var b bytes.Buffer
	b.WriteString("\n## Suppressed Findings\n\n")
	fmt.Fprintf(&b, "- Suppressed: %d (matched .atcr/ignore.yaml rules; recorded in %s)\n", len(suppressed), SuppressedJSON)
	for _, reason := range reasons {
		fmt.Fprintf(&b, "- %s (%d)\n", reason, counts[reason])
	}
	_, err := w.Write(b.Bytes())
	return err
}

// renderMarkdown is the internal implementation. It renders from the path-stamped
// JSONFinding records (the library Merged no longer carries path-validation
// fields, Phase 2 Clarification Q1) and accepts a pre-built DisagreementsFile so
// Emit can build the radar once and share it between report.md and
// disagreements.json without a second O(n log n) sort pass. roles labels each
// reviewer on a findings line as name (role); nil leaves every name bare.
func renderMarkdown(w io.Writer, summary Summary, findings []JSONFinding, df DisagreementsFile, docShielded int, roles map[string]string) error {
	inScope := make([]JSONFinding, 0, len(findings))
	var outOfScope []JSONFinding
	for _, m := range findings {
		if m.Category == CategoryOutOfScope {
			outOfScope = append(outOfScope, m)
		} else {
			inScope = append(inScope, m)
		}
	}

	var b bytes.Buffer
	b.WriteString("# atcr Reconciled Review\n\n")

	b.WriteString("## Summary\n\n")
	fmt.Fprintf(&b, "- Total findings: %d\n", summary.TotalFindings)
	fmt.Fprintf(&b, "- Sources: %s\n", esc(joinOrNone(summary.SourcesScanned)))
	fmt.Fprintf(&b, "- Clusters collapsed: %d\n", summary.ClustersCollapsed)
	fmt.Fprintf(&b, "- Severity disagreements: %d\n", summary.SeverityDisagreements)
	if summary.AuthorityPromoted > 0 {
		// Surface PageRank authority promotions (Epic 13.5) to report-only readers
		// so a misfiring promotion is visible without reading summary.json. Rendered
		// only when nonzero, keeping report.md byte-identical on the common path.
		fmt.Fprintf(&b, "- Authority promoted: %d\n", summary.AuthorityPromoted)
	}
	if summary.ConsensusLevel != "" {
		// Rendered UNCONDITIONALLY (unlike the count below): the level is reachable
		// with no flag at all — from a checked-in .atcr/config.yaml or a machine-wide
		// ~/.config/atcr/registry.yaml — and a count of 0 cannot distinguish "the
		// filter was off" from "the filter ran and dropped nothing". A report that
		// omits it leaves no record of which configuration produced these artifacts.
		// Guarded on non-empty only so a Summary built by an older embedder (or a
		// hand-constructed one in a test) does not render an empty level.
		fmt.Fprintf(&b, "- Consensus level: %s\n", summary.ConsensusLevel)
	}
	if summary.ConsensusFiltered > 0 {
		// Surface epic-14.2 consensus filtering to report-only readers: uncorroborated
		// singletons routed to the ambiguous sidecar. Rendered only when nonzero so
		// report.md stays byte-identical on the common (small-panel) path.
		fmt.Fprintf(&b, "- Consensus filtered: %d (uncorroborated singletons routed to the ambiguous sidecar)\n", summary.ConsensusFiltered)
	}
	if summary.UnresolvedState != "" {
		// Rendered UNCONDITIONALLY (unlike the count below), for the same reason
		// Consensus level above is: a count of 0 cannot distinguish "the Tier 4
		// content check ran and routed nothing" from "it never ran at all" — the
		// opt-out, a missing tracked index, an over-cap index, and an incomplete
		// one all produce the same 0. (An index whose parser failed is the
		// exception: it WAS built and can route, so its 0 means "checked and
		// routed nothing" even though the state reads unavailable.) Guarded on
		// non-empty only so a Summary from a pure in-memory embedder (which never
		// runs content resolution) renders byte-identically to before.
		fmt.Fprintf(&b, "- Unresolved check: %s\n", summary.UnresolvedState)
	}
	if summary.UnresolvedFiltered > 0 {
		// Surface epic-35.16.6.5 Tier 4 routing the same way the consensus filter
		// above surfaces its own: rendered only when nonzero, so report.md stays
		// byte-identical on the common path where every finding cites real code.
		//
		// The two routed shapes are NOT the same claim and must not share one
		// sentence. A doc-shielded record's subject IS in the tracked tree —
		// namedInDocs proved it — just only in a file isDocExt classified as
		// prose. Telling the reader it had "no symbol correspondence" points them
		// at the opposite conclusion from the evidence, and the finding it
		// describes may be entirely real.
		switch {
		case docShielded == 0:
			fmt.Fprintf(&b, "- Unresolved findings: %d (no symbol correspondence in the tracked tree; routed to %s)\n", summary.UnresolvedFiltered, UnresolvedJSON)
		case docShielded >= summary.UnresolvedFiltered:
			fmt.Fprintf(&b, "- Unresolved findings: %d (named only in documentation, not in tracked source; routed to %s)\n", summary.UnresolvedFiltered, UnresolvedJSON)
		default:
			fmt.Fprintf(&b, "- Unresolved findings: %d (%d with no symbol correspondence in the tracked tree, %d named only in documentation; routed to %s)\n",
				summary.UnresolvedFiltered, summary.UnresolvedFiltered-docShielded, docShielded, UnresolvedJSON)
		}
	}
	if len(outOfScope) > 0 {
		fmt.Fprintf(&b, "- Out-of-scope findings: %d (annotated, excluded from the gate)\n", len(outOfScope))
	}
	if summary.Partial {
		b.WriteString("- Partial: yes (a source was missing or unreadable)\n")
	}
	b.WriteString("\n")
	writeSeverityConfidenceTable(&b, inScope)

	// Disagreement radar above the consensus findings (Epic 3.2). Nothing is
	// written when there is no tension, so report.md is byte-identical to the
	// pre-3.2 output for a review with no disagreements. The reconciled report
	// uses esc (verbatim/archival) for free-text body fields; the display view
	// in internal/report passes escTrunc through the same shared renderer.
	WriteRadarSection(&b, df, esc)

	if len(findings) == 0 {
		b.WriteString("\nNo findings.\n")
		_, err := w.Write(b.Bytes())
		return err
	}

	if len(inScope) > 0 {
		b.WriteString("\n## Findings\n")
		writeFindingsList(&b, inScope, roles)
	}
	if len(outOfScope) > 0 {
		b.WriteString("\n## Out-of-Scope Findings\n\nPre-existing issues outside the reviewed change — annotated for the record, excluded from the severity gate.\n")
		writeFindingsList(&b, outOfScope, roles)
	}
	_, err := w.Write(b.Bytes())
	return err
}

// writeFindingsList renders findings grouped by severity heading, in the order
// given (the caller passes sortMerged-ordered slices). It renders from the
// path-stamped JSONFinding records so the hallucinated-path warning (Epic 5.0)
// survives the library Merged dropping its path-validation fields (Phase 2
// Clarification Q1). roles labels the reviewers (ReviewerLabels).
func writeFindingsList(b *bytes.Buffer, findings []JSONFinding, roles map[string]string) {
	lastSev := ""
	for _, m := range findings {
		if m.Severity != lastSev {
			fmt.Fprintf(b, "\n### %s\n\n", esc(m.Severity))
			lastSev = m.Severity
		}
		fmt.Fprintf(b, "- %s — confidence %s, reviewers: %s\n",
			codeSpan(m.File, m.Line), esc(m.Confidence), esc(joinOrNone(ReviewerLabels(m.Reviewers, roles))))
		if m.PathWarning != "" {
			// Hallucinated path (Epic 5.0): the finding is kept, not dropped — the
			// path is flagged so a user can correct it. A candidate-index
			// suggestion (Epic 5.4), when present, points at the real file. esc()
			// neutralizes any markup in the reviewer-controlled path; the
			// suggestion comes from git ls-files but is esc'd for symmetry.
			label := "File not found"
			if m.PathWarning != stream.PathNotFoundWarning {
				label = esc(m.PathWarning)
			}
			if m.PathSuggestion != "" {
				fmt.Fprintf(b, "  - ⚠️ %s: %s (did you mean %s?)\n", label, esc(m.File), esc(m.PathSuggestion))
			} else {
				fmt.Fprintf(b, "  - ⚠️ %s: %s\n", label, esc(m.File))
			}
		}
		if m.Disagreement != "" {
			fmt.Fprintf(b, "  - Severity disagreement: %s\n", esc(m.Disagreement))
		}
		fmt.Fprintf(b, "  - Problem: %s\n", esc(m.Problem))
		if m.Fix != "" {
			fmt.Fprintf(b, "  - Fix: %s\n", esc(m.Fix))
		}
		if m.Evidence != "" {
			fmt.Fprintf(b, "  - Evidence: %s\n", esc(m.Evidence))
		}
		WriteVisualEvidence(b, m.VisualEvidence)
	}
}

// WriteVisualEvidence renders a finding's browser evidence (Epic 36.0.3) as
// sub-items of its list entry: one "![screenshot](visual/<file>)" image per
// screenshot, then the console log name with its excerpt in a fenced block
// indented to the sub-item, so the block stays inside the finding. Shared by
// the reconciled report.md and the `atcr report` markdown view. Paths are
// re-validated (validVisualRef) and the excerpt re-bounded, since the report
// view reads a findings.json that may have been edited. A nil or empty ve
// writes nothing, keeping report.md byte-identical without a visual run.
func WriteVisualEvidence(b *bytes.Buffer, ve *VisualEvidence) {
	if ve == nil {
		return
	}
	for _, uri := range ScreenshotURIs(ve) {
		fmt.Fprintf(b, "  - Screenshot: ![screenshot](%s)\n", uri)
	}
	excerpt := renderableExcerpt(ve.ConsoleExcerpt)
	if strings.TrimSpace(excerpt) == "" {
		excerpt = ""
	}
	logValid := validVisualRef(ve.ConsoleLog)
	if !logValid && excerpt == "" {
		return
	}
	b.WriteString("  - Console:")
	if logValid {
		// A valid reference holds no backtick, so the code span cannot break.
		fmt.Fprintf(b, " `%s`", ve.ConsoleLog)
	}
	b.WriteString("\n")
	if excerpt == "" {
		return
	}
	fence := codeFence(excerpt)
	fmt.Fprintf(b, "    %stext\n", fence)
	for _, line := range strings.Split(excerpt, "\n") {
		if line != "" {
			b.WriteString("    ")
			b.WriteString(line)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(b, "    %s\n", fence)
}

// writeSeverityConfidenceTable writes the counts-by-severity x confidence grid.
func writeSeverityConfidenceTable(b *bytes.Buffer, findings []JSONFinding) {
	type cell struct{ high, medium, low int }
	order := []string{SevCritical, SevHigh, SevMedium, SevLow}
	counts := map[string]*cell{}
	for _, s := range order {
		counts[s] = &cell{}
	}
	for _, m := range findings {
		c, ok := counts[m.Severity]
		if !ok {
			continue
		}
		switch m.Confidence {
		case ConfHigh:
			c.high++
		case ConfMedium:
			c.medium++
		default:
			c.low++
		}
	}
	b.WriteString("| Severity | HIGH conf | MEDIUM conf | LOW conf |\n")
	b.WriteString("|----------|-----------|-------------|----------|\n")
	for _, s := range order {
		c := counts[s]
		fmt.Fprintf(b, "| %s | %d | %d | %d |\n", s, c.high, c.medium, c.low)
	}
}

// renderIndentedJSON writes v as 2-space-indented JSON with a trailing newline.
func renderIndentedJSON(w io.Writer, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// newlineFlattener collapses CR/LF to a space so a free-text field cannot break
// out of its markdown list item onto fresh lines (forged headings/bullets).
var newlineFlattener = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

// codeSpan renders FILE:LINE inside a backtick code span so a normal path is
// byte-identical (unicode-safe). A path containing a backtick (a valid filename
// character) would close the span, and one with CR/LF would break the span, so
// such paths fall back to Esc, which wraps the whole field in a fence-extended
// code span instead. Same defense as internal/report/render.go codeSpan
// (AC 01-06 Security).
func codeSpan(file string, line int) string {
	if strings.ContainsRune(file, '`') || strings.ContainsAny(file, "\r\n") {
		return esc(fmt.Sprintf("%s:%d", file, line))
	}
	return fmt.Sprintf("`%s:%d`", file, line)
}

// mdSpanActive lists the characters that stop markdown from reading a field as
// literal text: a backtick opens (or closes) a code span, "<" and "&" open raw
// HTML and character references, ">" can open blockquote context, and a pipe
// breaks markdown tables. A field carrying any of them is wrapped in a code
// span so every character reads back exactly as written — the operator-facing
// bug this fixes (EST-11090): `i <= len(xs)` used to print as `i &lt;= len(xs)`
// in the markdown reports, which markdown readers show verbatim.
const mdSpanActive = "`<>&|"

// Esc makes a free-text field render literally AND safely in markdown: CR/LF
// is flattened (so a field cannot inject markdown structure or escape its list
// item), and a field containing a markdown/HTML-active character — a backtick,
// "<", ">", "&" or "|" — is wrapped in a backtick code span whose fence is
// longer than the longest backtick run inside it, so the whole field (active
// characters included) renders inert and verbatim. A field with no active
// character renders plain, byte-identical to the pre-EST-11090 output. It is
// the single source of truth for this contract; report/render.go's esc
// delegates here so the two packages cannot drift apart.
func Esc(s string) string {
	s = newlineFlattener.Replace(s)
	if !strings.ContainsAny(s, mdSpanActive) {
		return s
	}
	return mdCodeSpan(s)
}

// mdCodeSpan wraps s (already newline-flattened and known to contain an active
// character) in a backtick code span: the fence is one backtick longer than the
// longest backtick run inside s, so an embedded backtick can never close the
// span, and a space pads each side whenever the fence is longer than one — or
// the field starts or ends with a space — so an edge backtick run cannot merge
// with the fence into an invalid delimiter and the padding pair is stripped
// back on render.
func mdCodeSpan(s string) string {
	fence := strings.Repeat("`", longestBacktickRun(s)+1)
	if fence != "`" || strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ") {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

// longestBacktickRun returns the length of the longest run of backticks in s.
func longestBacktickRun(s string) int {
	longest, run := 0, 0
	for _, r := range s {
		if r != '`' {
			run = 0
			continue
		}
		run++
		if run > longest {
			longest = run
		}
	}
	return longest
}

// esc is the package-local alias for Esc, kept so existing callers in this
// package continue to compile unchanged.
func esc(s string) string { return Esc(s) }

// ReviewerLabels returns the reviewer names as the markdown reports show them:
// `name (role)` for a name roles maps to a non-blank role, the bare name
// otherwise (a reviewer with no persona, such as host). Only the markdown
// writers use it; findings.json, axi, pipe and sarif keep bare names (Epic 83.0
// T5). The caller escapes the joined result.
func ReviewerLabels(names []string, roles map[string]string) []string {
	if len(roles) == 0 {
		return names
	}
	out := make([]string, len(names))
	for i, n := range names {
		if role := strings.TrimSpace(roles[n]); role != "" {
			out[i] = n + " (" + role + ")"
		} else {
			out[i] = n
		}
	}
	return out
}

// joinOrNone joins names with ", " or returns "(none)" for an empty list.
func joinOrNone(names []string) string {
	if len(names) == 0 {
		return "(none)"
	}
	out := names[0]
	for _, n := range names[1:] {
		out += ", " + n
	}
	return out
}

// countDocShielded counts the routed records the doc-extension heuristic
// explains: their subject IS named in the tracked tree, only in a file isDocExt
// classified as prose. Summary carries no split of its own — the field lives in
// the PUBLISHED reconcile module and cannot gain one until the go.mod pin moves
// — so the count is derived here from the routed records and threaded into the
// renderer.
func countDocShielded(unresolved []JSONFinding) int {
	n := 0
	for _, f := range unresolved {
		if f.UnresolvedReason == UnresolvedReasonDocShield {
			n++
		}
	}
	return n
}
