package cli

// The benchmark group's help[] keys (epic 165.2.1 T2): verify, run, fit and
// export, plus leaderboard export, the production-side sibling of benchmark
// export. They register their next steps here, through registerSuggestions, so
// cli/suggestions.go stays untouched.

const (
	suggestBenchmarkVerify   suggestionKey = "benchmark:verify"
	suggestBenchmarkRun      suggestionKey = "benchmark:run"
	suggestBenchmarkFit      suggestionKey = "benchmark:fit"
	suggestBenchmarkExport   suggestionKey = "benchmark:export"
	suggestLeaderboardExport suggestionKey = "leaderboard:export"
)

// The placeholders the benchmark steps carry: the CLI cannot know which suite
// or run-result file the agent wants next.
const (
	benchmarkSuitePlaceholder     = "<dir>"
	benchmarkRunResultPlaceholder = "<run-result.json>"
)

func init() {
	// A valid suite is ready to run.
	registerSuggestions(suggestBenchmarkVerify,
		nextStep{Command: "benchmark run", Args: []string{"--suite-path", benchmarkSuitePlaceholder}},
	)
	// The run-result run writes is what export publishes and fit judges.
	registerSuggestions(suggestBenchmarkRun,
		nextStep{Command: "benchmark export", Args: []string{"--in", benchmarkRunResultPlaceholder}},
		nextStep{Command: "benchmark fit", Args: []string{"--in", benchmarkRunResultPlaceholder}},
	)
	// fit judges replicates; a pair judged on one call is judged again on more.
	registerSuggestions(suggestBenchmarkFit,
		nextStep{Command: "benchmark run", Args: []string{"--suite-path", benchmarkSuitePlaceholder, "--replicates", "<n>"}},
	)
	// The submission leaves atcr; the next suite to measure starts at verify.
	registerSuggestions(suggestBenchmarkExport,
		nextStep{Command: "benchmark verify", Args: []string{"--suite-path", benchmarkSuitePlaceholder}},
	)
	// The table the exported records came from.
	registerSuggestions(suggestLeaderboardExport,
		nextStep{Command: "leaderboard"},
	)
}
