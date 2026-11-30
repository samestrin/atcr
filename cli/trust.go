package cli

import (
	"fmt"
	"path/filepath"
	"sort"
	"text/tabwriter"

	"github.com/samestrin/atcr/internal/registry"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"
)

// newTrustCmd builds `atcr trust`: review and authorize the providers a project
// defines in .atcr/registry.yaml. A project-defined provider can direct requests
// to an arbitrary base_url under any api_key_env, so it cannot receive a key
// until it is explicitly trusted here. Project agents that reference an existing
// user-defined provider need no authorization.
//
//	atcr trust            list project providers and their trust status
//	atcr trust <name>...  authorize the named project providers
//	atcr trust --all      authorize every project provider
func newTrustCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trust [provider...]",
		Short: "Authorize project-defined providers (.atcr/registry.yaml)",
		Long: "Project-defined providers can direct requests to an arbitrary base_url under\n" +
			"any api_key_env, so atcr refuses to send a key to one until you authorize it.\n" +
			"Run with no arguments to list project providers and their trust status; pass\n" +
			"provider names (or --all) to pin them in ~/.config/atcr/trusted_providers.yaml.\n" +
			"Trust pins the (base_url, api_key_env) pair: change either and you must re-trust.",
		Args: usageArgs(cobra.ArbitraryArgs),
		RunE: runTrust,
	}
	cmd.Flags().Bool("all", false, "authorize every project-defined provider")
	return markAXIDefault(cmd)
}

// runTrust lists or authorizes project-defined providers. Configuration
// problems map to exit 2.
func runTrust(cmd *cobra.Command, args []string) error {
	all, _ := cmd.Flags().GetBool("all")
	axi := axiFromContext(cmd.Context())

	pr, err := registry.LoadProjectRegistry(registry.DefaultProjectRegistryPath("."))
	if err != nil {
		return usageError(err)
	}
	if pr == nil || len(pr.Providers) == 0 {
		if axi {
			return writeAXIResult(cmd.OutOrStdout(), axiResult{
				List:      true,
				EmptyHelp: "define providers in .atcr/registry.yaml",
				Help:      renderSuggestions(suggestTrust, invocation{}),
			})
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No project-defined providers in .atcr/registry.yaml.")
		return nil
	}

	regPath, err := registry.DefaultRegistryPath()
	if err != nil {
		return usageError(err)
	}
	storePath := registry.DefaultTrustStorePath(filepath.Dir(regPath))
	store, err := registry.LoadTrustStore(storePath)
	if err != nil {
		return usageError(err)
	}

	// No selection → list status and exit.
	if !all && len(args) == 0 {
		if axi {
			return writeAXIResult(cmd.OutOrStdout(), trustListAXIResult(pr, store))
		}
		listProjectProviders(cmd, pr, store)
		return nil
	}

	// --all and positional args are mutually exclusive: mixing them is ambiguous
	// (did the user want all, or just the named ones?).
	if all && len(args) > 0 {
		return usageError(fmt.Errorf("--all takes no provider arguments; omit names or drop --all"))
	}

	// Resolve the selection.
	want := args
	if all {
		want = sortedProviderNames(pr)
	}

	// Validate the full want set before printing or mutating anything so we
	// never claim a write that was rolled back by a later unknown-name error.
	for _, name := range want {
		if _, ok := pr.Providers[name]; !ok {
			return usageError(fmt.Errorf("%q is not a project-defined provider in .atcr/registry.yaml", name))
		}
	}

	var trusted int
	items := make([]toon.Object, 0, len(want))
	for _, name := range want {
		p := pr.Providers[name]
		if store.IsTrusted(p) {
			if axi {
				items = append(items, trustRow(name, "action", "already_trusted"))
			} else {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "already trusted: %s\n", name)
			}
			continue
		}
		if !axi {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"trusting %s → base_url=%s  api_key_env=%s\n", name, p.BaseURL, p.APIKeyEnv)
		}
		store.Trust(name, p)
		trusted++
		if axi {
			items = append(items, trustRow(name, "action", "trusted"))
		}
	}
	if trusted > 0 {
		if err := store.Save(); err != nil {
			return usageError(err)
		}
		if !axi {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "wrote %d new trust entr%s to %s\n", trusted, plural(trusted), storePath)
		}
	}
	if axi {
		// The authorize receipt: one row per selected provider with the action
		// taken. No base_url or key value rides in a row (epic 165.2 T2).
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			List:      true,
			Items:     items,
			EmptyHelp: "define providers in .atcr/registry.yaml",
			Help:      renderSuggestions(suggestTrust, invocation{}),
		})
	}
	return nil
}

// trustRow is one AXI trust row: the provider name and a second field — its
// trust status (list) or the action taken (authorize). The credential-bearing
// base_url and the key value never ride in a row; the human table keeps them
// behind --human.
func trustRow(name, field, value string) toon.Object {
	return toon.NewObject(
		toon.Field{Key: "name", Value: name},
		toon.Field{Key: field, Value: value},
	)
}

// trustListAXIResult builds the agent-path trust listing: one row per project
// provider with its trusted/untrusted status. Reached only with providers
// present (the empty case returns earlier), so the list is populated.
func trustListAXIResult(pr *registry.ProjectRegistry, store *registry.TrustStore) axiResult {
	names := sortedProviderNames(pr)
	items := make([]toon.Object, 0, len(names))
	for _, name := range names {
		status := "untrusted"
		if store.IsTrusted(pr.Providers[name]) {
			status = "trusted"
		}
		items = append(items, trustRow(name, "status", status))
	}
	return axiResult{
		List:      true,
		Items:     items,
		EmptyHelp: "define providers in .atcr/registry.yaml",
		Help:      renderSuggestions(suggestTrust, invocation{}),
	}
}

// listProjectProviders prints each project provider with its endpoint and a
// trusted/untrusted marker.
func listProjectProviders(cmd *cobra.Command, pr *registry.ProjectRegistry, store *registry.TrustStore) {
	tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "PROVIDER\tBASE_URL\tAPI_KEY_ENV\tTRUST")
	for _, name := range sortedProviderNames(pr) {
		p := pr.Providers[name]
		status := "UNTRUSTED"
		if store.IsTrusted(p) {
			status = "trusted"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, p.BaseURL, p.APIKeyEnv, status)
	}
	_ = tw.Flush()
}

// sortedProviderNames returns the project provider names in sorted order.
func sortedProviderNames(pr *registry.ProjectRegistry) []string {
	names := make([]string, 0, len(pr.Providers))
	for name := range pr.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}
