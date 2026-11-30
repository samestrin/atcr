package cli

// The diagnostics group's help[] next steps (epic 165.2 T2). Each key is
// registered from this file's init() through registerSuggestions, so the one
// map literal in cli/suggestions.go is never edited by a second task.

const (
	// suggestConfigSet follows a project-config mutation: verify the setup.
	suggestConfigSet suggestionKey = "config set"
	// suggestConfigResetInstallID follows the install-ID reset.
	suggestConfigResetInstallID suggestionKey = "config reset-install-id"
	// suggestDoctor follows a clean pre-flight: proceed to the review.
	suggestDoctor suggestionKey = "doctor"
	// suggestDoctorFailed follows a pre-flight with a failing endpoint: the
	// human view carries the HINT column (the fix); --json the full report.
	suggestDoctorFailed suggestionKey = "doctor:failed"
	// suggestModels follows the bare model-binding listing: check for drift.
	suggestModels suggestionKey = "models"
	// suggestModelsCheck follows a clean drift check: proceed to the review.
	suggestModelsCheck suggestionKey = "models check"
	// suggestModelsCheckDrift follows a drift check that found conditions:
	// upgrade the persona to the suggested slug, then re-check.
	suggestModelsCheckDrift suggestionKey = "models check:drift"
	// suggestModelsRefresh follows a snapshot refresh: check against it.
	suggestModelsRefresh suggestionKey = "models refresh"
	// suggestTrust follows a trust listing or authorization: verify endpoints.
	suggestTrust suggestionKey = "trust"
)

func init() {
	registerSuggestions(suggestConfigSet, nextStep{Command: "doctor"})
	registerSuggestions(suggestConfigResetInstallID, nextStep{Command: "doctor"})
	registerSuggestions(suggestDoctor, nextStep{Command: "review"})
	registerSuggestions(suggestDoctorFailed,
		nextStep{Command: "doctor", Args: []string{"--human"}},
		nextStep{Command: "doctor", Args: []string{"--json"}},
	)
	registerSuggestions(suggestModels, nextStep{Command: "models check"})
	registerSuggestions(suggestModelsCheck, nextStep{Command: "review"})
	registerSuggestions(suggestModelsCheckDrift,
		nextStep{Command: "personas upgrade", Args: []string{idPlaceholder}},
		nextStep{Command: "models check"},
	)
	registerSuggestions(suggestModelsRefresh, nextStep{Command: "models check"})
	registerSuggestions(suggestTrust, nextStep{Command: "doctor"})
}
