package report

import (
	"bytes"
	"encoding/json"
	reclib "github.com/samestrin/atcr/reconcile"
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderDisagreementsJSON_RoundTripAndTrailingNewline(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "x.go", Line: 1, Problem: "p",
			Reviewers: []string{"a"}, Confidence: "MEDIUM"},
	}
	df := reconcile.BuildDisagreements(findings, nil)

	var buf bytes.Buffer
	require.NoError(t, RenderDisagreementsJSON(&buf, df))
	out := buf.String()

	require.True(t, strings.HasSuffix(out, "\n"), "JSON output must end with a trailing newline")

	var roundTrip reconcile.DisagreementsFile
	require.NoError(t, json.Unmarshal([]byte(out), &roundTrip))
	assert.Equal(t, df.SchemaVersion, roundTrip.SchemaVersion)
	assert.Len(t, roundTrip.Items, len(df.Items))
}

func TestRenderDisagreements_EmptyIsExplicit(t *testing.T) {
	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, reconcile.DisagreementsFile{
		SchemaVersion: reconcile.DisagreementsSchemaVersion,
	}))
	out := buf.String()
	assert.Contains(t, out, "Disagreement Radar")
	assert.Contains(t, out, "No disagreements")
}

func TestRenderDisagreements_RanksHighestTensionFirst(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "MEDIUM", File: "split.go", Line: 5, Problem: "low-vs-medium split",
			Reviewers: []string{"greta", "kai"}, Confidence: "HIGH", Disagreement: "LOW vs MEDIUM"},
		{Severity: "CRITICAL", File: "big.go", Line: 9, Problem: "critical-vs-low split",
			Reviewers: []string{"greta", "kai"}, Confidence: "HIGH", Disagreement: "LOW vs CRITICAL"},
	}
	df := reconcile.BuildDisagreements(findings, nil)

	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	out := buf.String()

	// Highest score (CRITICAL-vs-LOW, spread 3 x indep 2 = 6) renders before the
	// LOW-vs-MEDIUM split (spread 1 x indep 2 = 2).
	assert.Less(t, strings.Index(out, "big.go:9"), strings.Index(out, "split.go:5"))
	assert.Contains(t, out, "LOW vs CRITICAL")
	assert.Contains(t, out, "score 6")
}

func TestRenderDisagreements_GrayZoneShowsPositionsSideBySide(t *testing.T) {
	clusters := []reclib.AmbiguousCluster{{
		ID: "amb-1", File: "g.go", Line: 7, Similarity: 0.55,
		Findings: []reconcile.Finding{
			{Severity: "HIGH", File: "g.go", Line: 7, Problem: "buffer overrun risk", Reviewer: "greta"},
			{Severity: "LOW", File: "g.go", Line: 8, Problem: "minor bounds note", Reviewer: "kai"},
		},
	}}
	df := reconcile.BuildDisagreements(nil, clusters)

	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	out := buf.String()
	assert.Contains(t, out, "greta")
	assert.Contains(t, out, "kai")
	assert.Contains(t, out, "buffer overrun risk")
	assert.Contains(t, out, "minor bounds note")
	assert.Contains(t, out, "0.55")
}

func TestRenderMarkdownWithDisagreements_RadarAboveFindings(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "CRITICAL", File: "a.go", Line: 1, Problem: "boom",
			Reviewers: []string{"greta", "host"}, Confidence: "HIGH", Disagreement: "LOW vs CRITICAL"},
	}
	df := reconcile.BuildDisagreements(findings, nil)
	var buf bytes.Buffer
	require.NoError(t, RenderMarkdownWithDisagreements(&buf, findings, df))
	out := buf.String()
	require.Contains(t, out, "## Disagreements")
	require.Contains(t, out, "## Findings")
	assert.Less(t, strings.Index(out, "## Disagreements"), strings.Index(out, "## Findings"))
}

func TestRenderMarkdownWithDisagreements_EmptyMatchesPlainRender(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "a.go", Line: 1, Problem: "p",
			Reviewers: []string{"greta", "host"}, Confidence: "HIGH"},
	}
	df := reconcile.BuildDisagreements(findings, nil) // no tension → empty
	var withRadar, plain bytes.Buffer
	require.NoError(t, RenderMarkdownWithDisagreements(&withRadar, findings, df))
	require.NoError(t, Render(&plain, findings, FormatMarkdown))
	assert.Equal(t, plain.String(), withRadar.String(),
		"no disagreements → byte-identical to the plain markdown report")
}

func TestRenderDisagreements_ShowsVerificationSkepticSplit(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "v.go", Line: 3, Problem: "contested",
			Reviewers: []string{"greta"}, Confidence: "MEDIUM",
			Verification: &reclib.Verification{
				Verdict: reclib.VerdictUnverifiable, Skeptic: "skeptic-a, skeptic-b", Notes: "disagreed"}},
	}
	df := reconcile.BuildDisagreements(findings, nil)
	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	out := buf.String()
	assert.Contains(t, out, "Skeptics split: skeptic-a, skeptic-b")
}

func TestRenderDisagreements_InjectionRendersInert(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "x.go", Line: 1, Problem: "<script>alert(1)</script>",
			Reviewers: []string{"a"}, Confidence: "MEDIUM"},
	}
	df := reconcile.BuildDisagreements(findings, nil)
	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	// EST-11090: free text renders literally inside a code span — inert to every
	// markdown renderer, free of HTML entities.
	assert.Contains(t, buf.String(), "`<script>alert(1)</script>`", "payload must render inside a code span")
	assert.NotContains(t, buf.String(), "&lt;", "no HTML entities in the disagreement radar")
}

func TestRenderDisagreements_BackticksRenderInFenceExtendedSpans(t *testing.T) {
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "x.go", Line: 1, Problem: "problem",
			Reviewers: []string{"reviewer`name"}, Confidence: "MEDIUM", Disagreement: "a`b"},
	}
	df := reconcile.BuildDisagreements(findings, nil)
	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	out := buf.String()
	// Backticks in reviewer-controlled free text are re-fenced with a longer
	// fence so they can render literally without opening or closing a span.
	assert.Contains(t, out, "`` reviewer`name ``", "backtick field renders inside a fence-extended span")
	assert.Contains(t, out, "`` a`b ``", "backtick field renders inside a fence-extended span")
	assert.NotContains(t, out, "&#96;", "no HTML entities in the disagreement radar")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the disagreement radar")
}

func TestRenderDisagreements_GrayZoneEscapesAndTruncates(t *testing.T) {
	longProblem := strings.Repeat("A", 600)
	clusters := []reclib.AmbiguousCluster{{
		ID: "amb-1", File: "g.go", Line: 7, Similarity: 0.55,
		Findings: []reconcile.Finding{
			{Severity: "HIGH", File: "g.go", Line: 7, Problem: "<script>alert(1)</script>buffer overrun risk", Reviewer: "gre`ta"},
			{Severity: "LOW", File: "g.go", Line: 8, Problem: "minor bounds note", Reviewer: "kai"},
		},
	}}
	findings := []reconcile.JSONFinding{
		{Severity: "HIGH", File: "s.go", Line: 2, Problem: longProblem,
			Reviewers: []string{"a"}, Confidence: "MEDIUM", Disagreement: "a`b",
			Verification: &reclib.Verification{
				Verdict: reclib.VerdictUnverifiable, Skeptic: "skep`tic", Notes: "disagreed"}},
	}
	df := reconcile.BuildDisagreements(findings, clusters)

	var buf bytes.Buffer
	require.NoError(t, RenderDisagreements(&buf, df))
	out := buf.String()

	// EST-11090 injection defense: script tags and backticks render literally but
	// INSIDE code spans (fence-extended for backticked text), so they are inert to
	// every markdown renderer — and no HTML entity appears anywhere.
	assert.NotContains(t, out, "&lt;", "no HTML entities in the disagreement radar")
	assert.NotContains(t, out, "&#96;", "no HTML entities in the disagreement radar")
	assert.Contains(t, out, "- Problem: `<script>alert(1)</script>buffer overrun risk`",
		"script payload must render inside a code span")
	assert.Contains(t, out, "`` gre`ta ``", "backticked reviewer renders in a fence-extended span")
	assert.Contains(t, out, "`` a`b ``", "backticked disagreement renders in a fence-extended span")

	// escTrunc caps long fields at maxTextLen=500 total runes (497 content + "...").
	assert.Contains(t, out, strings.Repeat("A", 497)+"...", "escTrunc caps at 500 total runes")
	assert.NotContains(t, out, strings.Repeat("A", 498), "problem content must not exceed 497 runes before the ellipsis")

	// Structural pairing: each position line pairs reviewer, severity, and problem.
	assert.Contains(t, out, "`` gre`ta `` — HIGH: `<script>alert(1)</script>buffer overrun risk`",
		"reviewer must be paired with severity and problem on one line")
}
