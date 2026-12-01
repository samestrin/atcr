package cli

// help[] next steps for the setup commands (epic 165.2 T3). Registered from
// this file's init() so cli/suggestions.go's map literal stays untouched and
// each 165.2 group owns its own keys.

const (
	suggestInit        suggestionKey = "init"
	suggestInitRefresh suggestionKey = "init:refresh"
	suggestQuickstart  suggestionKey = "quickstart"
	suggestSkill       suggestionKey = "skill"
	suggestSkillExport suggestionKey = "skill:export"
	suggestSetup       suggestionKey = "setup"
)

func init() {
	// init scaffolds the workspace but defines no providers: quickstart layers
	// them on, and doctor checks the endpoints once they exist.
	registerSuggestions(suggestInit,
		nextStep{Command: "quickstart"},
		nextStep{Command: "doctor"},
	)
	registerSuggestions(suggestInitRefresh,
		nextStep{Command: "review"},
	)
	// quickstart's export hint is prepended by quickstartAXIResult (it is an
	// shell export line, not an atcr command); these are the atcr steps after it.
	registerSuggestions(suggestQuickstart,
		nextStep{Command: "doctor"},
		nextStep{Command: "review"},
	)
	registerSuggestions(suggestSkill,
		nextStep{Command: "skill export"},
	)
	registerSuggestions(suggestSkillExport,
		nextStep{Command: "review"},
	)
	// setup installs the session-start hook; the next agent session starts
	// with the home view, and doctor checks the providers a review needs.
	registerSuggestions(suggestSetup,
		nextStep{Command: "doctor"},
		nextStep{Command: "review"},
	)
}
