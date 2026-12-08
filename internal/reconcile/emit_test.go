package reconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/stream"
	reclib "github.com/samestrin/atcr/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func recAt() Options { return Options{ReconciledAt: time.Unix(1700000000, 0).UTC()} }

func TestReconcile_TwoReviewersAgreeHighConfidence(t *testing.T) {
	sources := []Source{
		{Name: "pool", Findings: []stream.Finding{
			mf("HIGH", "auth.go", 42, "token never expires here", "fix", "security", 15, "e", "greta"),
		}},
		{Name: "host", Findings: []stream.Finding{
			mf("HIGH", "auth.go", 43, "token never expires here", "fix", "security", 15, "e", "host"),
		}},
	}
	res := Reconcile(sources, recAt())
	require.Len(t, res.Findings, 1, "co-located identical findings collapse")
	assert.Equal(t, ConfHigh, res.Findings[0].Confidence)
	assert.Equal(t, []string{"greta", "host"}, res.Findings[0].Reviewers)
	assert.Equal(t, 1, res.Summary.ClustersCollapsed)
	assert.Equal(t, map[string]int{"pool": 1, "host": 1}, res.Summary.PerSourceCounts)
}

func TestReconcile_SortedBySeverityThenLocation(t *testing.T) {
	// All findings share one reviewer so the panel stays below the consensus-filter
	// floor (consensusMinReviewers): this test isolates sort order, so the epic-14.2
	// singleton filter must not fire and drop the LOW/MEDIUM findings under test.
	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("LOW", "z.go", 5, "p1", "f", "style", 1, "e", "a"),
		mf("CRITICAL", "a.go", 1, "p2", "f", "sec", 9, "e", "a"),
		mf("MEDIUM", "m.go", 3, "p3", "f", "test", 4, "e", "a"),
	}}}
	res := Reconcile(sources, recAt())
	require.Len(t, res.Findings, 3)
	assert.Equal(t, "CRITICAL", res.Findings[0].Severity)
	assert.Equal(t, "MEDIUM", res.Findings[1].Severity)
	assert.Equal(t, "LOW", res.Findings[2].Severity)
}

func TestReconcile_AmbiguousAlwaysWrittenEvenWhenEmpty(t *testing.T) {
	res := Reconcile(nil, recAt())
	assert.NotNil(t, res.Ambiguous)
	assert.Empty(t, res.Ambiguous)
	assert.Equal(t, 0, res.Summary.TotalFindings)
}

func TestEmit_WritesAllArtifacts(t *testing.T) {
	dir := t.TempDir()
	sources := []Source{
		{Name: "pool", Findings: []stream.Finding{
			mf("CRITICAL", "auth.go", 42, "token never expires", "guard it", "security", 15, "saw it", "greta"),
		}},
		{Name: "host", Findings: []stream.Finding{
			mf("LOW", "auth.go", 42, "token never expires", "guard it", "security", 15, "also", "host"),
		}},
	}
	res := Reconcile(sources, Options{ReconciledAt: time.Unix(1700000000, 0).UTC()})
	require.NoError(t, Emit(dir, res))

	for _, name := range []string{FindingsTxt, FindingsJSON, ReportMD, SummaryJSON, AmbiguousJSON, DisagreementsJSON} {
		assert.FileExists(t, filepath.Join(dir, name))
	}

	// findings.txt parses back as 9-col reconciled with REVIEWERS + CONFIDENCE.
	tdata, _ := os.ReadFile(filepath.Join(dir, FindingsTxt))
	parsed, err := stream.ParseReconciled(tdata)
	require.NoError(t, err)
	require.Len(t, parsed.Findings, 1)
	assert.Equal(t, "CRITICAL", parsed.Findings[0].Severity, "max severity")
	assert.ElementsMatch(t, []string{"greta", "host"}, parsed.Findings[0].Reviewers)
	assert.Equal(t, "HIGH", parsed.Findings[0].Confidence)
	assert.Contains(t, parsed.Findings[0].Evidence, "disagreement: LOW vs CRITICAL",
		"disagreement folded into evidence for the flat contract")

	// findings.json carries the disagreement as a structured field.
	jdata, _ := os.ReadFile(filepath.Join(dir, FindingsJSON))
	var jf []JSONFinding
	require.NoError(t, json.Unmarshal(jdata, &jf))
	require.Len(t, jf, 1)
	assert.Equal(t, "LOW vs CRITICAL", jf[0].Disagreement)
	assert.Equal(t, []string{"greta", "host"}, jf[0].Reviewers)

	// summary.json has the required fields.
	sdata, _ := os.ReadFile(filepath.Join(dir, SummaryJSON))
	var sum Summary
	require.NoError(t, json.Unmarshal(sdata, &sum))
	assert.Equal(t, 1, sum.TotalFindings)
	assert.Equal(t, 1, sum.SeverityDisagreements)
	assert.Equal(t, "2023-11-14T22:13:20Z", sum.ReconciledAt)
	assert.ElementsMatch(t, []string{"pool", "host"}, sum.SourcesScanned)
}

func TestSummary_SkippedSourcesRecorded(t *testing.T) {
	// Files Discover skipped (read error / bad header) must surface in
	// summary.json as skipped_sources + skipped_source_count (TD-020) — v1 is
	// warn-and-continue, so the record is the loud signal, not a non-zero exit.
	sources := []Source{
		{Name: "ci", SkippedFiles: []string{"sources/ci/findings.txt"}},
		{Name: "host", Findings: []stream.Finding{
			mf("HIGH", "a.go", 1, "p", "f", "sec", 10, "e", "host"),
		}},
	}
	res := Reconcile(sources, recAt())
	assert.Equal(t, []string{"sources/ci/findings.txt"}, res.Summary.SkippedSources)
	assert.Equal(t, 1, res.Summary.SkippedSourceCount)

	// Zero-skip runs serialize as an empty array, not null.
	res2 := Reconcile(nil, recAt())
	assert.NotNil(t, res2.Summary.SkippedSources)
	assert.Empty(t, res2.Summary.SkippedSources)
	assert.Equal(t, 0, res2.Summary.SkippedSourceCount)
}

func TestEmit_DeterministicOutput(t *testing.T) {
	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("HIGH", "a.go", 1, "alpha", "f", "sec", 10, "e", "greta"),
		mf("MEDIUM", "b.go", 9, "beta", "f", "test", 5, "e", "kai"),
	}}}
	d1, d2 := t.TempDir(), t.TempDir()
	require.NoError(t, Emit(d1, Reconcile(sources, recAt())))
	require.NoError(t, Emit(d2, Reconcile(sources, recAt())))
	for _, name := range []string{FindingsTxt, FindingsJSON, ReportMD, SummaryJSON, DisagreementsJSON} {
		a, _ := os.ReadFile(filepath.Join(d1, name))
		b, _ := os.ReadFile(filepath.Join(d2, name))
		assert.Equal(t, string(a), string(b), "%s must be byte-identical across runs", name)
	}
}

func TestRenderMarkdown_InjectionRendersInertAndZeroFindings(t *testing.T) {
	var empty strings.Builder
	require.NoError(t, RenderMarkdown(&empty, Reconcile(nil, recAt())))
	assert.Contains(t, empty.String(), "No findings.")

	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("HIGH", "a.go", 1, "<script>alert(1)</script>", "f", "sec", 10, "e", "greta"),
	}}}
	var b strings.Builder
	require.NoError(t, RenderMarkdown(&b, Reconcile(sources, recAt())))
	// EST-11090: the payload must render literally INSIDE a code span — inert to
	// every markdown renderer, and free of HTML entities.
	assert.Contains(t, b.String(), "Problem: `<script>alert(1)</script>`",
		"injection payload must render inside a code span")
	assert.NotContains(t, b.String(), "&lt;", "no HTML entities in the markdown report")
	assert.NotContains(t, b.String(), "&#96;", "no HTML entities in the markdown report")
}

func TestReconcile_OutOfScopeAnnotatedNotGated(t *testing.T) {
	// AC 06-04: out-of-scope findings are annotated (kept in the artifacts),
	// counted in summary.json, listed in a separate report section, and
	// excluded from the severity gate.
	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("CRITICAL", "a.go", 1, "pre-existing issue untouched by this change", "f", CategoryOutOfScope, 10, "e", "greta"),
		mf("HIGH", "b.go", 2, "real issue in the change", "f", "security", 10, "e", "greta"),
	}}}
	res := Reconcile(sources, recAt())
	assert.Equal(t, 1, res.Summary.OutOfScope, "summary carries the out-of-scope count")
	assert.Equal(t, 2, res.Summary.TotalFindings, "annotated, not dropped")
	assert.Equal(t, 1, CountAtOrAbove(res.Findings, SevHigh, false), "the out-of-scope CRITICAL must not trip --fail-on HIGH")

	var b strings.Builder
	require.NoError(t, RenderMarkdown(&b, res))
	out := b.String()
	require.Contains(t, out, "## Out-of-Scope Findings")
	main := out[:strings.Index(out, "## Out-of-Scope Findings")]
	assert.NotContains(t, main, "pre-existing issue", "out-of-scope finding lives only in its own section")
	assert.Contains(t, out, "pre-existing issue", "still listed for the human reader")
	assert.Contains(t, main, "real issue in the change")
}

func TestRenderMarkdown_BacktickFilePathRendersInert(t *testing.T) {
	// A model-controlled File containing a backtick would close a single-fence
	// code span and let trailing text render as live markdown — the same injection
	// class AC 01-06 fixed in the report view (report/render.go codeSpan). Such
	// paths fall back to Esc, which re-fences the whole field with a longer fence
	// so the embedded backtick can never close the span.
	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("HIGH", "a`<i>.go", 1, "p", "f", "sec", 10, "e", "greta"),
	}}}
	var b strings.Builder
	require.NoError(t, RenderMarkdown(&b, Reconcile(sources, recAt())))
	out := b.String()
	assert.NotContains(t, out, "`a`", "backtick in path must not open/close a code span")
	assert.Contains(t, out, "- `` a`<i>.go:1 `` ", "path renders inside a fence-extended code span")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the markdown report")
	assert.NotContains(t, out, "&#96;", "no HTML entities in the markdown report")
}

func TestRenderMarkdown_PathWarningEscapesBacktickAndHTML(t *testing.T) {
	// The "did you mean ..." warning line renders File and PathSuggestion through
	// esc(), so backticks and HTML in those fields must be neutralized just like
	// in report/render.go esc() (TD reconcile emit.go:332).
	// Path-validation fields ride on the JSONFinding (stamped after JSONFindings
	// by validateFindingPaths, Epic 8.0 Phase 2 Clarification Q1), not on Merged.
	rec := JSONFinding{
		Severity: "HIGH", File: "a`<i>.go", Line: 1, Problem: "p", Fix: "f", Category: "security",
		EstMinutes: 10, Evidence: "e", Reviewers: []string{"greta"}, Confidence: "MEDIUM",
		PathWarning: "file not found", PathSuggestion: "b`<i>.go",
	}
	res := Result{Findings: []Merged{{Finding: mfL("HIGH", "a`<i>.go", 1, "p", "f", "security", 10, "e", "greta")}}, jsonFindings: []JSONFinding{rec}}

	var b bytes.Buffer
	require.NoError(t, RenderMarkdown(&b, res))
	out := b.String()
	assert.Contains(t, out, "`` a`<i>.go ``", "File with backtick renders inside a fence-extended span")
	assert.Contains(t, out, "`` b`<i>.go ``", "PathSuggestion with backtick renders inside a fence-extended span")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the markdown report")
	assert.NotContains(t, out, "&#96;", "no HTML entities in the markdown report")
}

func TestRenderMarkdown_FlattensNewlineInjection(t *testing.T) {
	// A finding whose problem contains newlines must not inject markdown structure.
	sources := []Source{{Name: "pool", Findings: []stream.Finding{
		mf("HIGH", "a.go", 1, "line one\n## Forged Heading\n- forged bullet", "f", "sec", 10, "e", "greta"),
	}}}
	var b strings.Builder
	require.NoError(t, RenderMarkdown(&b, Reconcile(sources, recAt())))
	out := b.String()
	assert.NotContains(t, out, "\n## Forged Heading", "newlines flattened — no injected heading")
	assert.Contains(t, out, "line one ## Forged Heading - forged bullet")
}

// TestRenderMarkdown_ShowsAuthorityPromotedWhenNonzero pins TD emit.go:444: the
// authority_promoted summary stat (Epic 13.5) is emitted to summary.json but was
// invisible in the human-readable report.md, so a report-only reader could not see
// a misfiring PageRank authority promotion. The Summary line renders only when the
// count is nonzero, keeping report.md byte-identical on the common no-promotion path.
func TestRenderMarkdown_ShowsAuthorityPromotedWhenNonzero(t *testing.T) {
	finding := Merged{Finding: mfL("HIGH", "a.go", 1, "p", "f", "security", 10, "e", "greta")}

	var promoted bytes.Buffer
	require.NoError(t, RenderMarkdown(&promoted, Result{Findings: []Merged{finding}, Summary: Summary{AuthorityPromoted: 2}}))
	assert.Contains(t, promoted.String(), "- Authority promoted: 2", "report.md surfaces the authority-promoted count")

	var none bytes.Buffer
	require.NoError(t, RenderMarkdown(&none, Result{Findings: []Merged{finding}, Summary: Summary{AuthorityPromoted: 0}}))
	assert.NotContains(t, none.String(), "Authority promoted", "no line when nothing was promoted")
}

// TestReadReconciledFindings_SharedLoaderContract pins the single shared loader
// both the CLI report command and the MCP report handler must use (TD
// report.go:71 dedup): a missing findings.json surfaces the raw os.ErrNotExist
// sentinel so each layer phrases its own guidance, an empty or malformed file
// is a parse error, and a valid file round-trips the JSONFinding records.
func TestReadReconciledFindings_SharedLoaderContract(t *testing.T) {
	reviewDir := t.TempDir()

	// Missing file → os.ErrNotExist sentinel, not a wrapped guidance string.
	_, err := ReadReconciledFindings(reviewDir)
	require.ErrorIs(t, err, os.ErrNotExist)

	path := filepath.Join(reviewDir, reconciledSubdir, FindingsJSON)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))

	// Empty file → parse error.
	require.NoError(t, os.WriteFile(path, []byte("  \n"), 0o644))
	_, err = ReadReconciledFindings(reviewDir)
	require.ErrorContains(t, err, "empty")

	// Malformed JSON → parse error.
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o644))
	_, err = ReadReconciledFindings(reviewDir)
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrNotExist)

	// Valid file → records round-trip.
	body, jerr := json.Marshal([]JSONFinding{{Severity: "HIGH", File: "a.go", Line: 7, Problem: "p"}})
	require.NoError(t, jerr)
	require.NoError(t, os.WriteFile(path, body, 0o644))
	got, err := ReadReconciledFindings(reviewDir)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "a.go", got[0].File)
	assert.Equal(t, 7, got[0].Line)
}

// --- Epic 1.1: reserved per-finding verification block (absent in 1.x) ---

// TestJSONFinding_VerificationOmittedIn1x verifies a 1.x findings.json record
// (no verification produced) marshals without a "verification" key, so the
// reserved block is genuinely absent until a future stage populates it.
func TestJSONFinding_VerificationOmittedIn1x(t *testing.T) {
	f := JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Reviewers: []string{"greta"}, Confidence: "MEDIUM"}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "verification", "reserved verification block absent in 1.x")
	assert.Nil(t, f.Verification)
}

// TestJSONFinding_VerificationRoundTrips verifies a findings.json record that
// carries a verification block parses into the struct and re-marshals intact —
// renderers and readers must tolerate its presence (forward compatibility).
func TestJSONFinding_VerificationRoundTrips(t *testing.T) {
	raw := `{"severity":"HIGH","file":"a.go","line":1,"problem":"p","fix":"f","category":"security","est_minutes":10,"evidence":"e","reviewers":["greta"],"confidence":"HIGH","verification":{"verdict":"confirmed","skeptic":"otto","notes":"reproduced"}}`
	var f JSONFinding
	require.NoError(t, json.Unmarshal([]byte(raw), &f))
	require.NotNil(t, f.Verification)
	assert.Equal(t, "confirmed", f.Verification.Verdict)
	assert.Equal(t, "otto", f.Verification.Skeptic)
	assert.Equal(t, "reproduced", f.Verification.Notes)

	out, err := json.Marshal(f)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"verification"`)
	assert.Contains(t, string(out), `"verdict":"confirmed"`)
}

// TestReadReconciledFindings_ToleratesVerificationPresenceAndAbsence verifies
// the shared findings.json reader handles records both with and without the
// reserved verification block.
func TestReadReconciledFindings_ToleratesVerificationPresenceAndAbsence(t *testing.T) {
	reviewDir := t.TempDir()
	dir := filepath.Join(reviewDir, reconciledSubdir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := `[
  {"severity":"HIGH","file":"a.go","line":1,"problem":"p1","reviewers":["greta"],"confidence":"MEDIUM"},
  {"severity":"LOW","file":"b.go","line":2,"problem":"p2","reviewers":["otto"],"confidence":"LOW","verification":{"verdict":"refuted","skeptic":"dax","notes":"n"}}
]`
	require.NoError(t, os.WriteFile(filepath.Join(dir, FindingsJSON), []byte(body), 0o644))
	got, err := ReadReconciledFindings(reviewDir)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Nil(t, got[0].Verification, "absent verification tolerated")
	require.NotNil(t, got[1].Verification, "present verification tolerated")
	assert.Equal(t, "refuted", got[1].Verification.Verdict)
}

// TestJSONFinding_EmptyVerdictLoadsDefensively verifies that a findings.json
// record carrying an empty verdict string loads without error. Per
// docs/findings-format.md, an absent or unrecognized verdict (including "")
// must be treated as "unverified" by consumers — the loader itself is not the
// validation boundary.
func TestJSONFinding_EmptyVerdictLoadsDefensively(t *testing.T) {
	reviewDir := t.TempDir()
	dir := filepath.Join(reviewDir, reconciledSubdir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := `[{"severity":"HIGH","file":"a.go","line":1,"problem":"p","reviewers":["greta"],"confidence":"MEDIUM","verification":{"verdict":"","skeptic":"otto","notes":""}}]`
	require.NoError(t, os.WriteFile(filepath.Join(dir, FindingsJSON), []byte(body), 0o644))
	got, err := ReadReconciledFindings(reviewDir)
	require.NoError(t, err, "empty verdict must load without error")
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Verification)
	assert.Equal(t, "", got[0].Verification.Verdict, "empty verdict preserved as-is; consumers treat it as unverified per docs/findings-format.md")
}

// TestJSONFindings_PopulatesEveryFieldExceptDownstreamOnly is a reflection-based
// drift guard: JSONFindings() hand-copies fields from Merged into JSONFinding with
// no compiler help, so a field added to the source without a matching copy here
// would be silently dropped. Given a Merged with every source field set non-zero,
// every JSONFinding field must be populated EXCEPT the three output-only fields
// (FixWarning, ClusterMerged, ClusterID) that downstream stages — the verify fix
// phase and the debate cluster-merge — set directly, and that reconcile-time
// producers must leave empty (see the field comments). Adding a fourth such
// downstream-only field means extending the allowlist here deliberately.
func TestJSONFindings_PopulatesEveryFieldExceptDownstreamOnly(t *testing.T) {
	// PathValid/PathWarning/PathSuggestion are stamped onto the JSONFinding AFTER
	// JSONFindings() by validateFindingPaths (Epic 8.0 Phase 2 Clarification Q1) —
	// the library Merged no longer carries them — so they join the other
	// downstream-only fields that JSONFindings() must NOT populate.
	downstreamOnly := map[string]bool{
		"FixWarning": true, "ClusterMerged": true, "ClusterID": true,
		"PathValid": true, "PathWarning": true, "PathSuggestion": true,
		// UnresolvedReason is stamped by validateFindingPaths on the same pass, and
		// only onto records the Tier 4 check routes — the library Merged has no
		// notion of routing at all — so it is downstream-only for the same reason.
		"UnresolvedReason": true,
		// EvidenceExec is stamped by the repro write-back (Epic 11.0), never by reconcile.
		"EvidenceExec": true,
		// Justification/SourceReport are stamped by stampJustifications (Epic 18.2)
		// AFTER JSONFindings() from the source review.md narratives — the library
		// Merged carries no narrative — so they are downstream-only here too.
		"Justification": true, "SourceReport": true,
		// FallbackReviewers is stamped by stampFallbackProvenance (Epic 19.10 F5)
		// AFTER JSONFindings() from the sources' per-slot status.json — the library
		// Merged carries no fallback provenance — so it is downstream-only here too.
		"FallbackReviewers": true,
		// FixReview is stamped by the diff-smell gate in the verify fix phase
		// (Epic 35.3, internal/verify/executor.go generateFixes) — same lifecycle as
		// FixWarning above — so it is downstream-only here too.
		"FixReview": true,
		// SuppressedBy is stamped by ignoredIndexes (Epic 40.0) AFTER
		// JSONFindings(), and only onto records an ignore rule routes into
		// Result.Suppressed, so it is downstream-only like UnresolvedReason.
		"SuppressedBy": true,
		// SiblingLocation is stamped by ToJSONFinding (Epic 35.16.15) from the
		// ATCR stream.Finding; the library Merged carries no routing marker.
		"SiblingLocation": true,
		// VisualEvidence is stamped by stampVisualEvidence (Epic 36.0.3) AFTER
		// JSONFindings() from the review's visual/ sidecar files, which the library
		// Merged knows nothing of, so it is downstream-only here too.
		"VisualEvidence": true,
	}
	m := Merged{
		Finding: Finding{
			Severity: "HIGH", File: "a.go", Line: 7, Problem: "p", Fix: "f", Category: "c",
			EstMinutes: 5, Evidence: "e", Reviewers: []string{"r"}, Confidence: "HIGH",
			Disagreement: "LOW vs HIGH",
			Verification: &Verification{Verdict: "confirmed"},
		},
		SourceCategories:   []SourceCategory{{Reviewer: "r", Category: "c"}},
		ConfidenceDiscount: PanelWideReason,
		SourceQuotes:       []reclib.SourceQuote{{Reviewer: "r", File: "a.go", Category: "c", Evidence: "e"}, {Reviewer: "s", File: "a.go", Category: "c", Evidence: "e"}},
	}
	got := Result{Findings: []Merged{m}}.JSONFindings()
	require.Len(t, got, 1)
	v := reflect.ValueOf(got[0])
	tp := v.Type()
	for i := 0; i < tp.NumField(); i++ {
		name := tp.Field(i).Name
		if downstreamOnly[name] {
			assert.True(t, v.Field(i).IsZero(), "%s is downstream-only and must not be populated by reconcile JSONFindings()", name)
			continue
		}
		assert.False(t, v.Field(i).IsZero(), "JSONFindings() did not copy field %s from Merged — field-addition drift", name)
	}
	// Explicit contract, not just the allowlist-loop consequence above: reconcile
	// must NEVER emit a FixReview — only the verify fix phase's diff-smell gate
	// stamps it (Epic 35.3). If a future edit copies it from a source, this fails.
	assert.Equal(t, "", got[0].FixReview, "JSONFindings() must leave FixReview empty; only the verify fix phase stamps it")
}

// TestJSONFindings_PreservesVerification verifies that a Merged finding with a
// non-nil Verification block is carried through JSONFindings into findings.json
// (Epic 3.0 forward-compatibility).
func TestJSONFindings_PreservesVerification(t *testing.T) {
	vf := mfL("HIGH", "a.go", 1, "p", "f", "security", 10, "e", "greta")
	vf.Verification = &Verification{Verdict: "confirmed", Skeptic: "otto", Notes: "reproduced"}
	res := Result{Findings: []Merged{{Finding: vf}}}

	got := res.JSONFindings()
	require.Len(t, got, 1)
	require.NotNil(t, got[0].Verification, "Verification must be preserved by JSONFindings")
	assert.Equal(t, "confirmed", got[0].Verification.Verdict)
	assert.Equal(t, "otto", got[0].Verification.Skeptic)
	assert.Equal(t, "reproduced", got[0].Verification.Notes)

	// Full RenderJSON/ReadReconciledFindings round-trip.
	dir := t.TempDir()
	reconDir := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, Emit(reconDir, res))
	readBack, err := ReadReconciledFindings(dir)
	require.NoError(t, err)
	require.Len(t, readBack, 1)
	require.NotNil(t, readBack[0].Verification, "Verification must survive round-trip")
	assert.Equal(t, "confirmed", readBack[0].Verification.Verdict)
	assert.Equal(t, "otto", readBack[0].Verification.Skeptic)
	assert.Equal(t, "reproduced", readBack[0].Verification.Notes)

	// A nil Verification must still marshal without a "verification" key.
	res2 := Result{Findings: []Merged{{Finding: mfL("LOW", "b.go", 2, "p2", "f2", "style", 1, "e", "bruce")}}}
	data, err := json.Marshal(res2.JSONFindings())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "verification", "nil Verification must stay omitted")
}

// TestJSONFinding_PathSuggestionOmittedWhenEmpty: a finding with no suggestion
// must serialize without a path_suggestion key — byte-identical to pre-5.4
// output (Epic 5.4 AC6 / Success Criteria: no findings.json change when absent).
func TestJSONFinding_PathSuggestionOmittedWhenEmpty(t *testing.T) {
	f := JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Reviewers: []string{"greta"}, Confidence: "MEDIUM"}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "path_suggestion", "empty suggestion must be omitted")
}

// TestJSONFinding_ClusterIDOmittedWhenEmpty: a non-merged finding (no ClusterID)
// must serialize without a cluster_id key — byte-identical to pre-6.2 output
// (Epic 6.2 AC1).
func TestJSONFinding_ClusterIDOmittedWhenEmpty(t *testing.T) {
	f := JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Reviewers: []string{"greta"}, Confidence: "MEDIUM"}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "cluster_id", "empty cluster_id must be omitted")
}

// TestJSONFinding_UnresolvedReasonWireKey pins the JSON wire key
// `unresolved_reason`: the routed record's reason rides the sidecar a consumer
// reads to tell a phantom charge from a doc_shield, so renaming the tag (e.g. to
// `reason`) must be a loud failure here, not a silent schema break. Also pins
// the empty-value omission — an unrouted finding carries no key at all.
func TestJSONFinding_UnresolvedReasonWireKey(t *testing.T) {
	f := JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Reviewers: []string{"greta"}, Confidence: "MEDIUM", UnresolvedReason: UnresolvedReasonDocShield}
	data, err := json.Marshal(f)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"unresolved_reason":"doc_shield"`,
		"the wire key and the doc_shield literal are the published contract (docs/code-review-backend.md)")

	empty := JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Reviewers: []string{"greta"}, Confidence: "MEDIUM"}
	data, err = json.Marshal(empty)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "unresolved_reason", "empty reason must be omitted")
}

// TestJSONFinding_ClusterIDRoundTrips: a findings.json record carrying a
// cluster_id parses into the struct and re-marshals intact (Epic 6.2 AC1) — the
// id rides alongside cluster_merged on an inline-merged survivor.
func TestJSONFinding_ClusterIDRoundTrips(t *testing.T) {
	raw := `{"severity":"HIGH","file":"a.go","line":1,"problem":"p","fix":"f","category":"security","est_minutes":10,"evidence":"e","reviewers":["greta"],"confidence":"HIGH","cluster_merged":true,"cluster_id":"amb-1"}`
	var f JSONFinding
	require.NoError(t, json.Unmarshal([]byte(raw), &f))
	assert.Equal(t, "amb-1", f.ClusterID)
	assert.True(t, f.ClusterMerged)

	out, err := json.Marshal(f)
	require.NoError(t, err)
	assert.Contains(t, string(out), `"cluster_id":"amb-1"`)
}

// TestJSONFindings_ReconcilePathNeverStampsClusterFields locks the AC1 negative
// invariant from the reconcile side: building a Result and running it through
// JSONFindings/RenderJSON must emit neither cluster_id nor cluster_merged, since
// those fields are stamped only by the debate inline-merge path, never at
// reconcile time. The existing cluster_id tests marshal a hand-built JSONFinding;
// this one exercises the Result -> JSONFindings -> RenderJSON pipeline so a future
// maintainer who adds ClusterID to Merged and wires it into JSONFindings trips a
// reconcile-package test instead of silently breaking byte-identity.
func TestJSONFindings_ReconcilePathNeverStampsClusterFields(t *testing.T) {
	res := Result{Findings: []Merged{
		{Finding: mfL("HIGH", "a.go", 1, "p1", "f1", "security", 10, "e1", "greta")},
		{Finding: mfL("LOW", "b.go", 2, "p2", "f2", "style", 1, "e2", "bruce")},
	}}

	data, err := json.Marshal(res.JSONFindings())
	require.NoError(t, err)
	assert.NotContains(t, string(data), "cluster_id", "reconcile JSONFindings must never emit cluster_id")
	assert.NotContains(t, string(data), "cluster_merged", "reconcile JSONFindings must never emit cluster_merged")

	var buf bytes.Buffer
	require.NoError(t, RenderJSON(&buf, res))
	assert.NotContains(t, buf.String(), "cluster_id", "RenderJSON must never emit cluster_id")
	assert.NotContains(t, buf.String(), "cluster_merged", "RenderJSON must never emit cluster_merged")
}

// TestJSONFindings_CarriesPathSuggestion: a Merged finding's PathSuggestion is
// carried into the JSON schema and survives a RenderJSON round-trip (AC6).
func TestJSONFindings_CarriesPathSuggestion(t *testing.T) {
	// Path-validation fields ride on the JSONFinding (Epic 8.0 Q1), so build the
	// path-stamped record the way validateFindingPaths would, then verify Emit
	// round-trips it.
	rec := JSONFinding{
		Severity: "HIGH", File: "internal/auth/validator.go", Line: 1, Problem: "p", Fix: "f",
		Category: "security", EstMinutes: 10, Evidence: "e", Reviewers: []string{"greta"}, Confidence: "MEDIUM",
		PathWarning: "file not found", PathSuggestion: "internal/auth/validate.go",
	}
	res := Result{
		Findings:     []Merged{{Finding: mfL("HIGH", "internal/auth/validator.go", 1, "p", "f", "security", 10, "e", "greta")}},
		jsonFindings: []JSONFinding{rec},
	}

	got := res.JSONFindings()
	require.Len(t, got, 1)
	assert.Equal(t, "internal/auth/validate.go", got[0].PathSuggestion)

	dir := t.TempDir()
	reconDir := filepath.Join(dir, reconciledSubdir)
	require.NoError(t, Emit(reconDir, res))
	readBack, err := ReadReconciledFindings(dir)
	require.NoError(t, err)
	require.Len(t, readBack, 1)
	assert.Equal(t, "internal/auth/validate.go", readBack[0].PathSuggestion)
	// The original hallucinated path is preserved (suggest-only, AC7).
	assert.Equal(t, "internal/auth/validator.go", readBack[0].File)
}

// TestRenderMarkdown_ShowsPathSuggestion: report.md renders a "(did you mean …)"
// clause next to the file-not-found warning when a suggestion exists (AC6).
func TestRenderMarkdown_ShowsPathSuggestion(t *testing.T) {
	rec := JSONFinding{
		Severity: "HIGH", File: "internal/auth/validator.go", Line: 1, Problem: "p", Fix: "f",
		Category: "security", EstMinutes: 10, Evidence: "e", Reviewers: []string{"greta"}, Confidence: "MEDIUM",
		PathWarning: "file not found", PathSuggestion: "internal/auth/validate.go",
	}
	res := Result{Findings: []Merged{{Finding: mfL("HIGH", "internal/auth/validator.go", 1, "p", "f", "security", 10, "e", "greta")}}, jsonFindings: []JSONFinding{rec}}

	var b bytes.Buffer
	require.NoError(t, RenderMarkdown(&b, res))
	out := b.String()
	assert.Contains(t, out, "File not found")
	assert.Contains(t, out, "did you mean")
	assert.Contains(t, out, "internal/auth/validate.go")
}

func TestRenderMarkdown_EscapesSourceNamesInSummary(t *testing.T) {
	// Source names are user-controlled filesystem paths; a name containing HTML
	// or markdown-active chars must be escaped in the "- Sources:" summary line.
	sources := []Source{{Name: "<evil>&source", Findings: []stream.Finding{
		mf("LOW", "a.go", 1, "p", "f", "style", 5, "e", "greta"),
	}}}
	var b strings.Builder
	require.NoError(t, RenderMarkdown(&b, Reconcile(sources, recAt())))
	out := b.String()
	assert.Contains(t, out, "- Sources: `<evil>&source`", "source name must render literally inside a code span")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the markdown report")
}

func TestRenderMarkdown_PathWarningLabelMapping(t *testing.T) {
	// Lock the contract at emit.go: m.PathWarning == stream.PathNotFoundWarning
	// must render as the Title-case "File not found" display label, not as the
	// raw constant value ("file not found"). Any other PathWarning renders verbatim.
	makeResult := func(file, pathWarning string) Result {
		rec := JSONFinding{
			Severity: "HIGH", File: file, Line: 1, Problem: "p", Fix: "f",
			Category: "security", EstMinutes: 10, Evidence: "e",
			Reviewers: []string{"greta"}, Confidence: "MEDIUM",
			PathWarning: pathWarning,
		}
		return Result{
			Findings:     []Merged{{Finding: mfL("HIGH", file, 1, "p", "f", "security", 10, "e", "greta")}},
			jsonFindings: []JSONFinding{rec},
		}
	}

	t.Run("PathNotFoundWarning constant renders as File not found", func(t *testing.T) {
		var b bytes.Buffer
		require.NoError(t, RenderMarkdown(&b, makeResult("missing.go", stream.PathNotFoundWarning)))
		out := b.String()
		assert.Contains(t, out, "File not found", "canonical warning must display as Title-case label")
		assert.NotContains(t, out, stream.PathNotFoundWarning, "raw lowercase constant must not appear verbatim in output")
	})

	t.Run("other PathWarning renders verbatim", func(t *testing.T) {
		var b bytes.Buffer
		require.NoError(t, RenderMarkdown(&b, makeResult("other.go", "disk quota exceeded")))
		out := b.String()
		assert.Contains(t, out, "disk quota exceeded", "non-canonical warning must render verbatim")
		assert.NotContains(t, out, "File not found", "File not found label must not appear for non-canonical warnings")
	})
}

// TestEmit_ReportRecordsConsensusLevelUnconditionally pins the level onto
// report.md whether or not anything was filtered. `off` is reachable with no
// flag at all (a checked-in .atcr/config.yaml or a machine-wide
// ~/.config/atcr/registry.yaml), and both `off` and "strict with nothing to
// filter" render consensus_filtered 0 — so a count-gated line leaves the report
// silent about the configuration that produced it.
func TestEmit_ReportRecordsConsensusLevelUnconditionally(t *testing.T) {
	for _, level := range []string{reclib.ConsensusStrict, reclib.ConsensusLenient, reclib.ConsensusOff} {
		dir := t.TempDir()
		res := Reconcile(goldenCorpusSources(), Options{
			ReconciledAt: time.Unix(1700000000, 0).UTC(),
			Consensus:    level,
		})
		require.Equal(t, 0, res.Summary.ConsensusFiltered,
			"this corpus filters nothing at any level, which is the point")
		require.NoError(t, Emit(dir, res))

		got, err := os.ReadFile(filepath.Join(dir, ReportMD))
		require.NoError(t, err)
		assert.Contains(t, string(got), "- Consensus level: "+level,
			"report.md must name the level even when nothing was filtered")
	}
}

// writeVisualFile writes name under reviewDir/visual, creating the directory.
func writeVisualFile(t *testing.T, reviewDir, name, content string) {
	t.Helper()
	dir := filepath.Join(reviewDir, VisualDir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
}

// TestJSONFinding_VisualEvidenceField pins the additive visual_evidence field
// (Epic 36.0.3): present as an object when set, absent entirely when nil.
func TestJSONFinding_VisualEvidenceField(t *testing.T) {
	b, err := json.Marshal(JSONFinding{VisualEvidence: &VisualEvidence{
		Screenshots:    []string{"visual/home.png"},
		ConsoleLog:     "visual/console.log",
		ConsoleExcerpt: "TypeError: x is undefined",
	}})
	require.NoError(t, err)
	assert.Contains(t, string(b), `"visual_evidence":{"screenshots":["visual/home.png"],"console_log":"visual/console.log","console_excerpt":"TypeError: x is undefined"}`)

	b2, err := json.Marshal(JSONFinding{})
	require.NoError(t, err)
	assert.NotContains(t, string(b2), "visual_evidence")
}

// TestVisualRefs pins the EVIDENCE parser: only a token that starts with
// visual/ counts, sentence punctuation is trimmed, duplicates collapse, and a
// path that climbs out of the visual directory is dropped.
func TestVisualRefs(t *testing.T) {
	cases := []struct {
		name     string
		evidence string
		want     []string
	}{
		{"none", "token never expires here", nil},
		{"screenshot and log", "console error; screenshot visual/home.png, log visual/console.log.", []string{"visual/home.png", "visual/console.log"}},
		{"quoted and bracketed", "see (visual/a.png) and `visual/b.png`", []string{"visual/a.png", "visual/b.png"}},
		{"duplicate", "visual/a.png visual/a.png", []string{"visual/a.png"}},
		{"nested repo path is not a reference", "src/visual/logo.png is too large", nil},
		{"traversal dropped", "visual/../summary.json visual/./x.png", nil},
		{"bare directory", "artifacts in visual/", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, visualRefs(c.evidence))
		})
	}
}

// TestStampVisualEvidence_FillsFromEvidenceRefs is the T2 success case: a
// finding whose EVIDENCE names sidecar files that exist under the review's
// visual/ directory gets a visual_evidence object with the screenshot paths and
// an excerpt of the console log.
func TestStampVisualEvidence_FillsFromEvidenceRefs(t *testing.T) {
	reviewDir := t.TempDir()
	writeVisualFile(t, reviewDir, "home.png", "\x89PNG")
	writeVisualFile(t, reviewDir, "console.log", "[error] TypeError: x is undefined\n    at app.js:3\n")

	jf := []JSONFinding{
		{File: "e2e/atcr-visual.spec.ts", Line: 1, Category: "ui-console",
			Evidence: "TypeError: x is undefined; screenshot visual/home.png; log visual/console.log"},
		{File: "auth.go", Line: 42, Evidence: "token never expires here"},
	}
	stampVisualEvidence(jf, reviewDir)

	require.NotNil(t, jf[0].VisualEvidence)
	assert.Equal(t, []string{"visual/home.png"}, jf[0].VisualEvidence.Screenshots)
	assert.Equal(t, "visual/console.log", jf[0].VisualEvidence.ConsoleLog)
	assert.Equal(t, "[error] TypeError: x is undefined\n    at app.js:3", jf[0].VisualEvidence.ConsoleExcerpt)
	assert.Nil(t, jf[1].VisualEvidence, "a finding without a reference stays byte-identical")

	b, err := json.Marshal(jf[0])
	require.NoError(t, err)
	assert.Contains(t, string(b), `"visual_evidence":{`)
}

// TestStampVisualEvidence_IgnoresMissingAndUnsafeFiles: a reference to a file
// the run did not write, a symlink, or a review with no visual/ directory never
// produces the object, so a review with no visual run is byte-identical.
func TestStampVisualEvidence_IgnoresMissingAndUnsafeFiles(t *testing.T) {
	t.Run("no visual dir", func(t *testing.T) {
		jf := []JSONFinding{{Evidence: "visual/home.png"}}
		stampVisualEvidence(jf, t.TempDir())
		assert.Nil(t, jf[0].VisualEvidence)
	})
	t.Run("missing file", func(t *testing.T) {
		reviewDir := t.TempDir()
		writeVisualFile(t, reviewDir, "other.png", "x")
		jf := []JSONFinding{{Evidence: "visual/home.png visual/console.log"}}
		stampVisualEvidence(jf, reviewDir)
		assert.Nil(t, jf[0].VisualEvidence)
	})
	t.Run("symlinked file", func(t *testing.T) {
		reviewDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "secret.log")
		require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(reviewDir, VisualDir), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(reviewDir, VisualDir, "console.log")))
		jf := []JSONFinding{{Evidence: "visual/console.log"}}
		stampVisualEvidence(jf, reviewDir)
		assert.Nil(t, jf[0].VisualEvidence)
	})
	t.Run("symlinked visual dir", func(t *testing.T) {
		reviewDir := t.TempDir()
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "home.png"), []byte("x"), 0o644))
		require.NoError(t, os.Symlink(outside, filepath.Join(reviewDir, VisualDir)))
		jf := []JSONFinding{{Evidence: "visual/home.png"}}
		stampVisualEvidence(jf, reviewDir)
		assert.Nil(t, jf[0].VisualEvidence)
	})
	t.Run("empty review dir", func(t *testing.T) {
		jf := []JSONFinding{{Evidence: "visual/home.png"}}
		stampVisualEvidence(jf, "")
		assert.Nil(t, jf[0].VisualEvidence)
	})
}

// TestStampVisualEvidence_TruncatesExcerpt bounds the console excerpt so a
// chatty page cannot bloat findings.json.
func TestStampVisualEvidence_TruncatesExcerpt(t *testing.T) {
	reviewDir := t.TempDir()
	var log strings.Builder
	for i := 0; i < 500; i++ {
		log.WriteString("[error] something failed again and again\n")
	}
	writeVisualFile(t, reviewDir, "console.log", log.String())
	jf := []JSONFinding{{Evidence: "visual/console.log"}}
	stampVisualEvidence(jf, reviewDir)
	require.NotNil(t, jf[0].VisualEvidence)
	ex := jf[0].VisualEvidence.ConsoleExcerpt
	assert.LessOrEqual(t, len(ex), visualExcerptMaxBytes)
	assert.LessOrEqual(t, strings.Count(ex, "\n")+1, visualExcerptMaxLines)
	assert.True(t, strings.HasPrefix(ex, "[error] something failed"))
}

// TestRunReconcile_StampsVisualEvidence runs the real pipeline: a reviewer
// finding whose EVIDENCE names a screenshot under the review's visual/ directory
// reaches findings.json with visual_evidence, and its neighbour does not.
func TestRunReconcile_StampsVisualEvidence(t *testing.T) {
	root := gitRepoWithSources(t, map[string]string{
		"e2e/atcr-visual.spec.ts": "test('home', async () => {})\n",
		"auth.go":                 "package auth\n",
	})
	reviewDir := t.TempDir()
	writeVisualFile(t, reviewDir, "home.png", "\x89PNG")
	writeFindings(t, filepath.Join(reviewDir, "sources"), "felix/findings.txt",
		"MEDIUM|e2e/atcr-visual.spec.ts:1|Uncaught TypeError on load|guard the lookup|ui-console|10|screenshot visual/home.png|felix\n"+
			"LOW|auth.go:1|package auth has no doc comment|add one|style|2|ev|felix\n")

	_, err := RunReconcile(context.Background(), reviewDir, nil, Options{
		ReconciledAt: time.Unix(1700000000, 0).UTC(),
		Root:         root,
	})
	require.NoError(t, err)

	got, err := ReadReconciledFindings(reviewDir)
	require.NoError(t, err)
	require.Len(t, got, 2)
	stamped := 0
	for _, f := range got {
		if f.Category == "ui-console" {
			require.NotNil(t, f.VisualEvidence)
			assert.Equal(t, []string{"visual/home.png"}, f.VisualEvidence.Screenshots)
			stamped++
		} else {
			assert.Nil(t, f.VisualEvidence)
		}
	}
	assert.Equal(t, 1, stamped)

	raw, err := os.ReadFile(filepath.Join(reviewDir, "reconciled", FindingsJSON))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(raw), `"visual_evidence"`))
}

func TestEsc_ActiveCharactersRenderLiterally(t *testing.T) {
	// EST-11090: `<`, `>`, `&`, `|` and backticks must read back exactly as
	// written — wrapped in a fence-extended code span, never HTML entities.
	assert.Equal(t, "`i <= len(xs) & a|b > 0`", Esc("i <= len(xs) & a|b > 0"))
	assert.Equal(t, "`x' OR '1'='1\" n >= len(xs) &name`", Esc(`x' OR '1'='1" n >= len(xs) &name`))
	assert.Equal(t, "`<script>alert(1)</script>`", Esc("<script>alert(1)</script>"))
	assert.Equal(t, "`` a`b c ``", Esc("a`b\nc"))
	// A field with no active character renders plain, byte-identical to the
	// pre-EST-11090 output, and newlines still flatten.
	assert.Equal(t, "plain text", Esc("plain text"))
	assert.Equal(t, "line one line two", Esc("line one\nline two"))
	// Long backtick runs get a longer fence so they can never close the span.
	assert.Equal(t, "``` a``b ```", Esc("a``b"))
}
