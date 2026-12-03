package reconcile

import (
	"strings"
	"testing"
)

// Two different problems on adjacent lines of one function share an AST key.
// The key says "same place", not "same problem": when one reviewer reports both,
// the 1:1 matching must pair each with the other reviewers' finding it reads
// like, so no merged finding carries one defect's Problem and another's Fix
// (issue 10463: penny's resource leak took the SQL-injection cluster, and her
// SQL-injection finding was left solo).
func TestReconcile_AdjacentDifferentProblemsInOneFunctionStaySeparate(t *testing.T) {
	const (
		leakProblem = "A single-row by-name lookup returns *sql.Rows, which allocates the Rows machinery per call and pins a pooled connection until every caller remembers to Close it; one forgotten Close under load drains the connection pool"
		leakFix     = "Return a single row via QueryRow and Scan the id, so no Rows value escapes"
	)
	sources := []Source{
		{Name: "bruce", Findings: []Finding{{
			Severity: SevCritical, File: "users.go", Line: 10, Reviewer: "bruce",
			Problem: "SQL injection: name is concatenated into the query string, so a quote in name rewrites the SQL statement",
			Fix:     "Use a driver-appropriate placeholder and pass name as a separate query argument. Add a test containing quotes and SQL metacharacters to prove the input remains data.",
		}}},
		{Name: "penny", Findings: []Finding{
			{Severity: SevMedium, File: "users.go", Line: 10, Reviewer: "penny", Problem: leakProblem, Fix: leakFix},
			{
				Severity: SevHigh, File: "users.go", Line: 11, Reviewer: "penny",
				Problem: "SQL injection: the caller-supplied name is concatenated directly into the query text, so any name containing a quote rewrites the statement",
				Fix:     "Parameterize the query: db.Query(\"SELECT id FROM users WHERE name = ?\", name)",
			},
		}},
		{Name: "sasha", Findings: []Finding{{
			Severity: SevCritical, File: "users.go", Line: 11, Reviewer: "sasha",
			Problem: "The name parameter is concatenated into the SQL query, a SQL injection: a quote in name changes the statement",
			Fix:     "Pass name as a bound query argument instead of concatenating it",
		}}},
	}
	g := fakeGrouper{keys: map[int]string{10: "users.go\x00FindUser", 11: "users.go\x00FindUser"}}
	res := Reconcile(sources, Options{Grouper: g, Consensus: ConsensusOff})

	length(t, res.Findings, 2, "one SQL-injection finding and one resource-leak finding")
	var sqli, leak *Merged
	for i := range res.Findings {
		if strings.Contains(res.Findings[i].Problem, "SQL injection") {
			sqli = &res.Findings[i]
		} else {
			leak = &res.Findings[i]
		}
	}
	if sqli == nil || leak == nil {
		t.Fatalf("want one SQL-injection and one leak finding, got %+v", res.Findings)
	}
	deepEq(t, sqli.Reviewers, []string{"bruce", "penny", "sasha"}, "every SQL-injection report, penny's included, is in one finding")
	isTrue(t, !strings.Contains(sqli.Fix, "QueryRow"), "the SQL-injection finding carries a SQL-injection fix")
	deepEq(t, leak.Reviewers, []string{"penny"}, "the leak stays penny's own finding")
	eq(t, leak.Problem, leakProblem, "leak Problem")
	eq(t, leak.Fix, leakFix, "the leak finding carries the leak's own fix")
}
