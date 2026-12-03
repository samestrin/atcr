package reconcile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samestrin/atcr/internal/stream"
	"github.com/stretchr/testify/require"
)

// The EST-10375 acceptance run, reduced: the real AST grouper keys lines 10 and
// 11 of FindUser alike, and penny reports two different problems there (a
// resource leak on the signature, SQL injection on the query). Each must merge
// only with the findings that describe the same defect (issue 10463).
func TestReconcile_ASTGrouperAdjacentDifferentProblemsInOneFunction(t *testing.T) {
	dir := t.TempDir()
	src := "package users\n\nimport (\n\t\"database/sql\"\n)\n\n" +
		"// FindUser looks up a user by name.\n" +
		"// It returns the matching rows.\n" +
		"\n" +
		"func FindUser(db *sql.DB, name string) (*sql.Rows, error) {\n" + // line 10
		"\treturn db.Query(\"SELECT id FROM users WHERE name = '\" + name + \"'\")\n" + // line 11
		"}\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "users.go"), []byte(src), 0o644))
	g, cleanup := astGrouperFor(dir)
	defer cleanup()
	require.NotNil(t, g)
	k10 := g.GroupKey(Finding{File: "users.go", Line: 10})
	require.NotEmpty(t, k10)
	require.Equal(t, k10, g.GroupKey(Finding{File: "users.go", Line: 11}), "both lines key to FindUser")

	const (
		leakProblem = "A single-row by-name lookup returns *sql.Rows, which allocates the Rows machinery per call and pins a pooled connection until every caller remembers to Close it; one forgotten Close under load drains the connection pool"
		leakFix     = "Return a single row via QueryRow and Scan the id, so no Rows value escapes"
	)
	sqli := func(reviewer string, line int, problem, fix string) Source {
		return Source{Name: reviewer, Findings: []stream.Finding{{Severity: SevCritical, File: "users.go", Line: line, Reviewer: reviewer, Problem: problem, Fix: fix}}}
	}
	sources := []Source{
		sqli("bruce", 10, "SQL injection: name is concatenated into the query string, so a quote in name rewrites the SQL statement",
			"Use a driver-appropriate placeholder and pass name as a separate query argument."),
		{Name: "penny", Findings: []stream.Finding{
			{Severity: SevMedium, File: "users.go", Line: 10, Reviewer: "penny", Problem: leakProblem, Fix: leakFix},
			{
				Severity: SevHigh, File: "users.go", Line: 11, Reviewer: "penny",
				Problem: "SQL injection: the caller-supplied name is concatenated directly into the query text, so any name containing a quote rewrites the statement",
				Fix:     "Parameterize the query: db.Query(\"SELECT id FROM users WHERE name = ?\", name)",
			},
		}},
		sqli("sasha", 11, "The name parameter is concatenated into the SQL query, a SQL injection: a quote in name changes the statement",
			"Pass name as a bound query argument instead of concatenating it"),
	}
	res := Reconcile(sources, Options{Grouper: g, Consensus: "off"})

	require.Len(t, res.Findings, 2, "one SQL-injection finding and one resource-leak finding")
	for _, f := range res.Findings {
		if strings.Contains(f.Problem, "SQL injection") {
			require.Equal(t, []string{"bruce", "penny", "sasha"}, f.Reviewers)
			require.NotContains(t, f.Fix, "QueryRow", "SQL-injection finding carries a SQL-injection fix")
			continue
		}
		require.Equal(t, []string{"penny"}, f.Reviewers)
		require.Equal(t, leakProblem, f.Problem)
		require.Equal(t, leakFix, f.Fix, "the leak finding carries the leak's own fix")
	}
}
