package cli

import "github.com/spf13/cobra"

// The debt capture and locks help[] keys (epic 165.2 T5): debt list, debt add,
// debt resolve, debt lock, debt unlock, debt locks and ignore. Registered from
// init() through registerSuggestions so this group owns its keys in its own
// file and cli/suggestions.go stays one map literal.
//
// The steps are bare commands: --store is not on carryAllowlist
// (TestSuggestions_RegistryCarriesOnlyAllowlistedFlags), so a typed store
// value never rides into agent-facing help. ignore's steps are review-scoped.
const (
	suggestDebtList        suggestionKey = "debt:list"
	suggestDebtAdd         suggestionKey = "debt:add"
	suggestDebtResolve     suggestionKey = "debt:resolve"
	suggestDebtResolveList suggestionKey = "debt:resolve:list"
	suggestDebtLock        suggestionKey = "debt:lock"
	suggestDebtUnlock      suggestionKey = "debt:unlock"
	suggestDebtLocks       suggestionKey = "debt:locks"
	suggestIgnore          suggestionKey = "ignore"
)

func init() {
	registerSuggestions(suggestDebtList,
		nextStep{Command: "debt resolve"},
		nextStep{Command: "debt resolve", Args: []string{idPlaceholder}},
	)
	registerSuggestions(suggestDebtAdd,
		nextStep{Command: "debt list"},
		nextStep{Command: "debt resolve", Args: []string{idPlaceholder}},
	)
	registerSuggestions(suggestDebtResolve,
		nextStep{Command: "debt list"},
	)
	registerSuggestions(suggestDebtResolveList,
		nextStep{Command: "debt resolve", Args: []string{idPlaceholder}},
		nextStep{Command: "debt list"},
	)
	registerSuggestions(suggestDebtLock,
		nextStep{Command: "debt locks"},
		nextStep{Command: "debt unlock", Args: []string{idPlaceholder}},
	)
	registerSuggestions(suggestDebtUnlock,
		nextStep{Command: "debt locks"},
	)
	registerSuggestions(suggestDebtLocks,
		nextStep{Command: "debt unlock", Args: []string{"--holder", "<holder>", idPlaceholder}},
	)
	registerSuggestions(suggestIgnore,
		nextStep{Command: "reconcile", Args: []string{idPlaceholder}},
		nextStep{Command: "review"},
	)
}

// debtAXIInvocation is what the debt help[] renderers know about the run. No
// debt step carries a flag today (--store is not allowlisted); the invocation
// keeps the renderer call sites uniform with the other AXI surfaces.
func debtAXIInvocation(cmd *cobra.Command) invocation {
	return invocation{Flags: invocationFlags(cmd)}
}
