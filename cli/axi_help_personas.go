package cli

// The personas group's help[] keys (epic 165.2.1 T1): list, search, install,
// remove, test, submit and upgrade register their next steps here, through
// registerSuggestions, so cli/suggestions.go stays untouched.

const (
	suggestPersonasList    suggestionKey = "personas:list"
	suggestPersonasSearch  suggestionKey = "personas:search"
	suggestPersonasInstall suggestionKey = "personas:install"
	suggestPersonasRemove  suggestionKey = "personas:remove"
	suggestPersonasTest    suggestionKey = "personas:test"
	suggestPersonasSubmit  suggestionKey = "personas:submit"
	suggestPersonasUpgrade suggestionKey = "personas:upgrade"
)

// The placeholders the personas steps carry: the CLI cannot know which persona
// or keyword the agent wants next.
const (
	personaNamePlaceholder      = "<name>"
	personaInstallPlaceholder   = "<namespace/name>"
	personaKeywordPlaceholder   = "<keyword>"
	personaModelPlaceholder     = "<model>"
	personasSearchHelp          = "atcr personas search " + personaKeywordPlaceholder
	personasSearchByModelHelp   = "atcr personas search --model " + personaModelPlaceholder
	personasEmptyRosterHelpLine = "atcr init"
)

func init() {
	// list shows the roster; search finds more to install, test checks one.
	registerSuggestions(suggestPersonasList,
		nextStep{Command: "personas search", Args: []string{personaKeywordPlaceholder}},
		nextStep{Command: "personas test", Args: []string{personaNamePlaceholder}},
	)
	registerSuggestions(suggestPersonasSearch,
		nextStep{Command: "personas install", Args: []string{personaInstallPlaceholder}},
	)
	registerSuggestions(suggestPersonasInstall,
		nextStep{Command: "personas list"},
		nextStep{Command: "personas test", Args: []string{personaNamePlaceholder}},
	)
	registerSuggestions(suggestPersonasRemove,
		nextStep{Command: "personas list"},
	)
	// A passing fixture is submit's gate, so submit is the step after test.
	registerSuggestions(suggestPersonasTest,
		nextStep{Command: "personas submit", Args: []string{personaNamePlaceholder}},
	)
	registerSuggestions(suggestPersonasSubmit,
		nextStep{Command: "personas list"},
	)
	registerSuggestions(suggestPersonasUpgrade,
		nextStep{Command: "personas list"},
		nextStep{Command: "personas test", Args: []string{personaNamePlaceholder}},
	)
}
