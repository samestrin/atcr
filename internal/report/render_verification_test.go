package report

import (
	"bytes"
	"encoding/json"
	reclib "github.com/samestrin/atcr/reconcile"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadVerificationFixture reads testdata/findings-with-verification.json — four
// findings covering every verdict path: confirmed→VERIFIED, refuted→LOW,
// unverifiable→unchanged, and a v1 finding with no verification block.
func loadVerificationFixture(t *testing.T) []reconcile.JSONFinding {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "findings-with-verification.json"))
	require.NoError(t, err)
	var findings []reconcile.JSONFinding
	require.NoError(t, json.Unmarshal(data, &findings))
	require.Len(t, findings, 4)
	return findings
}

// TestRenderWithVerification pins the full v2 markdown render against the
// testdata/report-v2.md golden file (AC 06-01 Scenario 5). Regenerate with
// `go test ./internal/report -update`.
func TestRenderWithVerification(t *testing.T) {
	var b strings.Builder
	require.NoError(t, Render(&b, loadVerificationFixture(t), FormatMarkdown))
	got := b.String()
	path := filepath.Join("testdata", "report-v2.md")

	if *update {
		require.NoError(t, os.MkdirAll("testdata", 0o755))
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
		return
	}

	want, err := os.ReadFile(path)
	require.NoErrorf(t, err, "missing golden %s — run: go test ./internal/report -update", path)
	assert.Equalf(t, string(want), got, "v2 render drifted from golden report-v2.md; if intended, run -update")
}

// TestRenderReport_SkepticSection — a confirmed finding renders a Skeptic section
// with the skeptic name, verdict, and reasoning (AC 06-01 Scenario 1).
func TestRenderReport_SkepticSection(t *testing.T) {
	var b strings.Builder
	require.NoError(t, Render(&b, loadVerificationFixture(t), FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "Skeptic: otto — confirmed")
	assert.Contains(t, out, "expiresAt is parsed but never compared", "skeptic reasoning rendered")
}

// TestRenderReport_VerifiedTier — VERIFIED is rendered distinctly from v1 tiers,
// both on the finding line and as a column in the summary grid (AC 06-01 Scenario 3).
func TestRenderReport_VerifiedTier(t *testing.T) {
	var b strings.Builder
	require.NoError(t, Render(&b, loadVerificationFixture(t), FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "VERIFIED conf", "summary grid has a VERIFIED column when verification ran")
	assert.Contains(t, out, "confidence VERIFIED", "VERIFIED finding shows the VERIFIED tier label")
}

// TestRenderReport_RefutedSection — refuted findings appear ONLY in a collapsed
// <details> section at the bottom, not in the main Findings list (AC 06-01
// Scenario 2 + Edge Case 2).
func TestRenderReport_RefutedSection(t *testing.T) {
	var b strings.Builder
	require.NoError(t, Render(&b, loadVerificationFixture(t), FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "<details>")
	assert.Contains(t, out, "<summary>Refuted Findings (1)</summary>")
	assert.Contains(t, out, "</details>")
	assert.Contains(t, out, "the input is bound, not concatenated", "refuted skeptic reasoning shown in the section")

	// The refuted finding must not appear in the main Findings list — it lives
	// only in the collapsed section. Split on the Refuted marker and assert the
	// refuted file path is absent from the body above it.
	idx := strings.Index(out, "## Refuted Findings")
	require.Greater(t, idx, 0, "Refuted Findings section present")
	body := out[:idx]
	assert.NotContains(t, body, "db/query.go:13", "refuted finding excluded from the main Findings list")
}

// TestRenderReport_UnverifiableAnnotation — an unverifiable finding keeps its v1
// confidence (MEDIUM) and gains an annotation that the skeptic could not verify
// it (AC 06-01 Scenario 4).
func TestRenderReport_UnverifiableAnnotation(t *testing.T) {
	var b strings.Builder
	require.NoError(t, Render(&b, loadVerificationFixture(t), FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "confidence MEDIUM", "unverifiable finding retains its MEDIUM tier")
	assert.Contains(t, out, "Skeptic: otto — unverifiable", "skeptic verdict shown")
	assert.Contains(t, out, "could not verify", "annotation that the skeptic could not verify")
}

// TestRenderReport_NoRefutedSectionOmitted — when no finding is refuted the
// collapsed section is omitted entirely, no empty <details> block (AC 06-01 Edge
// Case 1).
func TestRenderReport_NoRefutedSectionOmitted(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "CRITICAL", File: "a.go", Line: 1, Problem: "p", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: "ok"}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.NotContains(t, out, "Refuted Findings")
	assert.NotContains(t, out, "<details>")
}

// TestRenderReport_EmptyNotes — a verified finding with empty Notes renders the
// Skeptic line without a Reasoning sub-line (AC 06-01 Edge Case 3).
func TestRenderReport_EmptyNotes(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: ""}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "Skeptic: otto — confirmed")
	assert.NotContains(t, out, "Reasoning:", "no reasoning line when notes are empty")
}

// TestRenderReport_MixedVerifiedAndUnverified — a finding with a verification
// block shows the Skeptic section; a finding without one renders as plain v1 (no
// skeptic info) (AC 06-01 Edge Case 2 / AC 06-02 Scenario 3).
func TestRenderReport_MixedVerifiedAndUnverified(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "verified.go", Line: 1, Problem: "p1", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: "confirmed it"}},
		{Severity: "HIGH", File: "plain.go", Line: 2, Problem: "p2", Confidence: "MEDIUM"},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "`verified.go:1`")
	assert.Contains(t, out, "Skeptic: otto — confirmed")
	// The plain finding must render without any skeptic annotation.
	plainIdx := strings.Index(out, "`plain.go:2`")
	require.Greater(t, plainIdx, 0)
	assert.NotContains(t, out[plainIdx:], "Skeptic:", "v1 finding renders without a skeptic section")
}

// TestRenderReport_SkepticTextEscaped — skeptic name and notes are free text and
// must be HTML-escaped + newline-flattened so they cannot inject markup or escape
// the collapsed Refuted section (AC 06-01 Security Considerations).
func TestRenderReport_SkepticTextRendersInert(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Confidence: "LOW",
			Verification: &reclib.Verification{
				Verdict: "refuted", Skeptic: "otto",
				Notes: "<script>alert(1)</script>\n</details>\n## Forged Heading"}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	// EST-11090: the payload renders literally INSIDE a code span, so it is inert
	// to every markdown renderer and free of HTML entities.
	assert.Contains(t, out, "Reasoning: `<script>alert(1)</script> </details> ## Forged Heading`",
		"skeptic notes must render inside a code span")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the markdown report")
	assert.NotContains(t, out, "\n## Forged Heading", "newline-injected heading flattened")
	// The injected </details> inside the span must not prematurely close the
	// collapsed section: the real closing tag is the LAST </details> in the
	// output, and the first occurrence is span-wrapped (inert) text.
	assert.Less(t, strings.Index(out, "</details>"), strings.LastIndex(out, "</details>"),
		"the injected </details> must appear (inertly) before the real closing tag")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(out), "</details>"),
		"the real closing tag closes the section")
}

// TestRenderReport_AllRefuted — when every finding is refuted the main Findings
// list is empty (a note points to the collapsed section) and all findings appear
// in the Refuted section. The body never goes silently blank.
func TestRenderReport_AllRefuted(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p1", Confidence: "LOW",
			Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "otto", Notes: "n1"}},
		{Severity: "LOW", File: "b.go", Line: 2, Problem: "p2", Confidence: "LOW",
			Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "greta", Notes: "n2"}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "All findings were refuted")
	assert.Contains(t, out, "<summary>Refuted Findings (2)</summary>")
}

// TestRenderReport_VerifiedConfidenceWithoutBlock — a finding carrying VERIFIED
// confidence but no verification block (a writer contract violation) must still
// appear in the summary grid: the VERIFIED column shows and counts it, so the
// grid sum reconciles with "Total findings" rather than the finding silently
// vanishing from every column (5.2.A MEDIUM fix).
func TestRenderReport_VerifiedConfidenceWithoutBlock(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "CRITICAL", File: "a.go", Line: 1, Problem: "p", Confidence: "VERIFIED"},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "VERIFIED conf", "VERIFIED column shown when a finding has VERIFIED confidence")
	assert.Contains(t, out, "| CRITICAL | 1 | 0 | 0 | 0 |", "the VERIFIED finding is counted, not lost")
}

// TestRenderReport_TotalAnnotatesRefutedCount — when some findings are refuted
// the "Total findings" headline includes the refuted count so the headline
// reconciles with the visible main list (the refuted items live only in the
// collapsed Refuted Findings section).
func TestRenderReport_TotalAnnotatesRefutedCount(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p1", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: "ok"}},
		{Severity: "LOW", File: "b.go", Line: 2, Problem: "p2", Confidence: "LOW",
			Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "greta", Notes: "n"}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "Total findings: 2 (1 refuted, shown below)", "total annotates refuted count so headline reconciles with visible list")
}

// TestRenderReport_RefutedEmptySkeptic — a refuted finding with no skeptic name
// renders "(unknown)" in the Refuted section rather than an empty attribution.
func TestRenderReport_RefutedEmptySkeptic(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Confidence: "LOW",
			Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "", Notes: "n"}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	assert.Contains(t, b.String(), "skeptic: (unknown)")
}

// TestRenderReport_DebatedFindingRendersJudge — a finding that survived cross-
// examination (ChallengeSurvived) attributes the verdict to the judge, not a
// skeptic, so a human reviewer is not misled.
func TestRenderReport_DebatedFindingRendersJudge(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "carol", Notes: "upheld after challenge", ChallengeSurvived: true}},
	}
	var b strings.Builder
	require.NoError(t, Render(&b, findings, FormatMarkdown))
	out := b.String()
	assert.Contains(t, out, "Judge: carol — confirmed")
	assert.NotContains(t, out, "Skeptic: carol")
}

// TestRenderV1Findings — findings WITHOUT verification blocks render byte-identical
// to the pre-Epic-3.0 golden files (AC 06-02 Scenario 1). Reuses sample() (no
// verification) against the unchanged report.md / checklist.md goldens.
func TestRenderV1Findings(t *testing.T) {
	for _, tc := range []struct{ format, golden string }{
		{FormatMarkdown, "report.md"},
		{FormatChecklist, "checklist.md"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			var b strings.Builder
			require.NoError(t, Render(&b, sample(), tc.format))
			want, err := os.ReadFile(filepath.Join("testdata", tc.golden))
			require.NoError(t, err)
			assert.Equal(t, string(want), b.String(),
				"v1 findings (no verification) must render identically to the pre-Epic-3.0 golden")
		})
	}
}

// TD internal/verify/invoke.go:223 (HIGH): writeSkepticBlock cuts Notes at
// maxTextLen, so the fragment-grade marker reaches report.md only because verify
// now LEADS Notes with it. This pins the render half: a long reasoning behind the
// marker is cut, the marker is not.
func TestWriteSkepticBlock_FragmentGradeSurvivesLongReasoning(t *testing.T) {
	const marker = "[verdict_after_unopened_closer: 16 prefix byte(s) discarded]"
	notes := marker + " " + strings.Repeat("reasoning ", 60)
	require.Greater(t, len([]rune(notes)), 600)

	var b bytes.Buffer
	writeSkepticBlock(&b, &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: notes})

	var reasoning string
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.Contains(line, "Reasoning:") {
			reasoning = line
		}
	}
	require.NotEmpty(t, reasoning, "a Reasoning line is rendered")
	assert.Contains(t, reasoning, marker, "the marker survives the 500-rune cap")
	assert.Less(t, len([]rune(reasoning)), len([]rune(notes)), "and the reasoning behind it was in fact cut")
}

// TD internal/report/render_verification_test.go:283 (LOW): a Notes that is
// ONLY an engine marker (the skeptic's reasoning after the marker was empty)
// had no test in any of the four renderers that read Verification.Notes. This
// pins today's output, and today's output is the INTENDED output (epic 63,
// refine question 4): writeSkepticBlock and writeRefutedSection print the
// marker as `Reasoning: [marker]`, and the legacy pipe and standard AXI
// renderers print the Notes cell unlabelled, the marker verbatim. The
// `Reasoning:` label is accepted for a marker-only Notes; changing what any of
// the four renders for it is a separate tech-debt row, not an edit to this test.
func TestRenderers_MarkerOnlyNotesIsIntendedOutput(t *testing.T) {
	for _, marker := range []string{
		"[verdict_after_unopened_closer: 16 prefix byte(s) discarded]",
		"[verdict_before_unopened_closer: text after the closer ignored]",
	} {
		confirmed := reconcile.JSONFinding{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p1", Confidence: "VERIFIED",
			Verification: &reclib.Verification{Verdict: "confirmed", Skeptic: "otto", Notes: marker}}
		refuted := reconcile.JSONFinding{Severity: "LOW", File: "b.go", Line: 2, Problem: "p2", Confidence: "LOW",
			Verification: &reclib.Verification{Verdict: "refuted", Skeptic: "greta", Notes: marker}}
		findings := []reconcile.JSONFinding{confirmed, refuted}

		t.Run(marker, func(t *testing.T) {
			t.Run("writeSkepticBlock", func(t *testing.T) {
				var b bytes.Buffer
				writeSkepticBlock(&b, confirmed.Verification)
				assert.Equal(t, "  - Skeptic: otto — confirmed\n"+
					"    - Reasoning: "+marker+"\n", b.String())
			})
			t.Run("writeRefutedSection", func(t *testing.T) {
				var b bytes.Buffer
				writeRefutedSection(&b, []reconcile.JSONFinding{refuted})
				assert.Equal(t, "\n## Refuted Findings\n\n"+
					"<details>\n<summary>Refuted Findings (1)</summary>\n\n"+
					"- `b.go:2` — confidence LOW, skeptic: greta\n"+
					"  - Problem: p2\n"+
					"  - Reasoning: "+marker+"\n"+
					"\n</details>\n", b.String())
			})
			t.Run("renderPipeAXI", func(t *testing.T) {
				var b bytes.Buffer
				require.NoError(t, renderPipeAXI(&b, findings))
				assert.Equal(t, `findings[2|]{severity|"file:line"|problem|fix|category|est_minutes|evidence|reviewers|confidence|verification.verdict|verification.skeptic|verification.notes|verification.challenge_survived}:`+"\n"+
					`  HIGH|"a.go:1"|p1|""|""|0|""|""|VERIFIED|confirmed|otto|"`+marker+`"|false`+"\n"+
					`  LOW|"b.go:2"|p2|""|""|0|""|""|LOW|refuted|greta|"`+marker+`"|false`+"\n", b.String())
			})
			t.Run("renderAXI", func(t *testing.T) {
				var b bytes.Buffer
				require.NoError(t, renderAXI(&b, findings, AllFields))
				assert.Equal(t, `findings[2]{severity,"file:line",problem,fix,category,est_minutes,evidence,reviewers,confidence,id,verification.verdict,verification.skeptic,verification.notes,verification.challenge_survived}:`+"\n"+
					`  HIGH,"a.go:1",p1,"","",0,"","",VERIFIED,"",confirmed,otto,"`+marker+`",false`+"\n"+
					`  LOW,"b.go:2",p2,"","",0,"","",LOW,"",refuted,greta,"`+marker+`",false`+"\n", b.String())
			})
		})
	}
}
