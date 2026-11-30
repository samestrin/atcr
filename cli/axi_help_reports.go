package cli

// The reports group's help[] keys (epic 165.2 T4): history, scorecard,
// audit-report, quality-report and leaderboard register their next steps here,
// through registerSuggestions, so cli/suggestions.go stays untouched.

const (
	suggestHistory       suggestionKey = "history"
	suggestScorecard     suggestionKey = "scorecard"
	suggestAuditReport   suggestionKey = "audit-report"
	suggestQualityReport suggestionKey = "quality-report"
	suggestLeaderboard   suggestionKey = "leaderboard"
)

func init() {
	// history counts findings over time; the debt list and the cross-run
	// leaderboard are the two views an agent usually wants next.
	registerSuggestions(suggestHistory,
		nextStep{Command: "debt list"},
		nextStep{Command: "leaderboard"},
	)
	// scorecard is one run's per-reviewer table; leaderboard aggregates the
	// same records across runs, history counts the findings over time.
	registerSuggestions(suggestScorecard,
		nextStep{Command: "leaderboard"},
		nextStep{Command: "history"},
	)
	// audit-report is one PR's compliance trail; history is the wider
	// finding-count view over the same ledger's runs.
	registerSuggestions(suggestAuditReport,
		nextStep{Command: "history"},
	)
	// quality-report ranks prompts by dismissal rate; the debt list holds the
	// items behind the counters, leaderboard the reviewers' corroboration.
	registerSuggestions(suggestQualityReport,
		nextStep{Command: "debt list"},
		nextStep{Command: "leaderboard"},
	)
	// leaderboard aggregates runs; scorecard drills into one run (its id is a
	// placeholder the CLI cannot know), history counts findings over time.
	registerSuggestions(suggestLeaderboard,
		nextStep{Command: "scorecard", Args: []string{idPlaceholder}},
		nextStep{Command: "history"},
	)
}
