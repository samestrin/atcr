package cli

// The CI-facing group's help[] keys (epic 165.2.1 T3): github and diff-smell
// (with its hidden verify diff alias). dedupe is a written exception and has
// none. They register their next steps here, through registerSuggestions, so
// cli/suggestions.go stays untouched.

const (
	// suggestGithub follows a posted check run: the findings it carried.
	suggestGithub suggestionKey = "github"
	// suggestDiffSmell follows a clean scan: the change is ready for review.
	suggestDiffSmell suggestionKey = "diff-smell"
	// suggestDiffSmellFound follows a scan with smells: the full JSON scan
	// carries the file split and the by-type counts the receipt leaves out.
	suggestDiffSmellFound suggestionKey = "diff-smell:found"
)

func init() {
	registerSuggestions(suggestGithub, nextStep{Command: "report"})
	registerSuggestions(suggestDiffSmell, nextStep{Command: "review"})
	registerSuggestions(suggestDiffSmellFound, nextStep{Command: "diff-smell", Args: []string{"--json"}})
}
