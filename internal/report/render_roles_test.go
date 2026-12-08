package report

import (
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The markdown report names a reviewer with a role as name (role) and keeps a
// reviewer with no persona (host) bare (Epic 83.0 T5).
func TestRenderMarkdownWithRoles_LabelsReviewers(t *testing.T) {
	roles := map[string]string{"greta": "algorithmic correctness reviewer", "otto": "style <b>reviewer</b>"}
	var b strings.Builder
	require.NoError(t, RenderMarkdownWithRoles(&b, sample(), reconcile.DisagreementsFile{}, ContestedReport{}, roles))
	out := b.String()
	assert.Contains(t, out, "reviewers: greta (algorithmic correctness reviewer), host\n")
	// A role carrying markup renders literally inside a code span (EST-11090), so
	// a role read from a user prompt file stays inert — no HTML entities.
	assert.Contains(t, out, "reviewers: `otto (style <b>reviewer</b>)`\n",
		"a role with markup must render in a code span")
	assert.NotContains(t, out, "&lt;", "no HTML entities in the markdown report")
}

// No roles is the report as before: the same bytes as RenderMarkdownWithContested.
func TestRenderMarkdownWithRoles_NilRolesMatchesPlainReport(t *testing.T) {
	var plain, labelled strings.Builder
	require.NoError(t, RenderMarkdownWithContested(&plain, sample(), reconcile.DisagreementsFile{}, ContestedReport{}))
	require.NoError(t, RenderMarkdownWithRoles(&labelled, sample(), reconcile.DisagreementsFile{}, ContestedReport{}, nil))
	assert.Equal(t, plain.String(), labelled.String())
}
