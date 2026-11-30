package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/samestrin/atcr/internal/registry"
	toon "github.com/toon-format/toon-go"
)

// newConfigCmd builds `atcr config`: a thin mutation namespace over the
// project's .atcr/config.yaml. It follows the newDebtCmd subcommand-group
// pattern (a parent whose RunE prints help, with the real work in children).
// Its children are `set`, whose settable keys are the telemetry opt-out
// (Sprint 28.0) and the quality_signal opt-in (Sprint 30.0), and
// `reset-install-id` (Epic 109), which resets the quality signal's per-user
// install ID.
func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Update project configuration (.atcr/config.yaml)",
		Long: "atcr config edits the project-level configuration in .atcr/config.yaml.\n" +
			"It exposes two mutations — the telemetry opt-out and the quality-signal\n" +
			"opt-in — via `atcr config set <telemetry|quality_signal> <true|false>`;\n" +
			"run that from the repo root. `atcr config reset-install-id` resets the\n" +
			"quality signal's anonymous install ID (stored per user in ~/.config/atcr/).",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newConfigSetCmd(), newConfigResetInstallIDCmd())
	return cmd
}

// newConfigResetInstallIDCmd builds `atcr config reset-install-id`. It removes
// the stored install ID; the next opted-in quality-signal send makes a new one
// and prints the first-use notice. It never makes an ID itself, so it is safe
// to run with the quality signal off.
func newConfigResetInstallIDCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "reset-install-id",
		Short: "Reset the quality signal's anonymous install ID",
		Long: "atcr config reset-install-id removes the anonymous install ID the quality\n" +
			"signal stores in ~/.config/atcr/install_id. The next opted-in run makes a new\n" +
			"random ID, so later signals are not linked to earlier ones. Nothing is sent,\n" +
			"and no ID is made while the quality signal is off.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := defaultInstallIDDir()
			if err != nil {
				return err
			}
			if err := resetInstallID(dir); err != nil {
				return err
			}
			if axiFromContext(cmd.Context()) {
				return writeAXIResult(cmd.OutOrStdout(), axiResult{
					Summary: []toon.Field{{Key: "reset", Value: "install_id"}},
					Help:    renderSuggestions(suggestConfigResetInstallID, invocation{}),
				})
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "install ID reset; a new one is made the next time the quality signal is sent")
			return nil
		},
	})
}

// newConfigSetCmd builds `atcr config set <key> <value>`. The key is restricted
// to an allowlist of exactly `telemetry` and `quality_signal` (any other key is a
// usage error), and the value must parse as a boolean. It persists to
// .atcr/config.yaml via the registry's surgical yaml-node edit, leaving every
// other key untouched.
func newConfigSetCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "set <key> <value>",
		Short: "Set a project config key (telemetry or quality_signal)",
		Long: "atcr config set persists a single project-config key to .atcr/config.yaml.\n\n" +
			"Supported keys:\n" +
			"  telemetry <true|false>       Enable or disable the anonymous usage ping.\n" +
			"                               Accepts the strconv.ParseBool vocabulary:\n" +
			"                               true/false, 1/0, t/f, True/False, TRUE/FALSE.\n" +
			"  quality_signal <true|false>  Opt in or out of the community prompt quality\n" +
			"                               signal (opt-in, content-free; off by default).\n" +
			"                               Same boolean vocabulary.\n\n" +
			"telemetry is OPT-OUT: it is enabled by default and disabled whenever EITHER\n" +
			"the ATCR_TELEMETRY env var OR `telemetry false` says so; neither can re-enable\n" +
			"what the other disabled. Note the inverse boolean direction versus\n" +
			"ATCR_DISABLE_AST_GROUPING: ATCR_TELEMETRY names the ENABLED state directly, so\n" +
			"`ATCR_TELEMETRY=0` (not `=1`) disables telemetry.\n\n" +
			"quality_signal is OPT-IN: it is disabled by default and enabled whenever EITHER\n" +
			"the ATCR_QUALITY_SIGNAL env var OR `quality_signal true` opts in — the exact\n" +
			"inverse consent model. The two settings are fully independent: neither key's\n" +
			"value has any bearing on the other.\n\n" +
			"An opted-in quality signal also sends a random, pseudonymous install_id (see\n" +
			"docs/telemetry.md). Run `atcr config reset-install-id` to discard it and start\n" +
			"a new one.\n\n" +
			"On I/O failure (missing/unwritable .atcr/config.yaml) the command returns exit 1.",
		Args: usageArgs(cobra.ExactArgs(2)),
		RunE: runConfigSet,
	})
}

func runConfigSet(cmd *cobra.Command, args []string) error {
	key, raw := args[0], args[1]
	// The settable-key allowlist is an explicit two-entry switch, never a loosened
	// prefix/fuzzy match — an unrecognized key is always a usage error. The same
	// switch selects the key's persister, so adding a key touches exactly one
	// place. Each persister mutates only its own key via a surgical yaml-node
	// edit, so the two settings never interfere.
	var persist func(root string, enabled bool) error
	switch key {
	case "telemetry":
		persist = registry.SetTelemetrySetting
	case "quality_signal":
		persist = registry.SetQualitySignalSetting
	default:
		return usageError(fmt.Errorf("unsupported config key %q: only \"telemetry\" and \"quality_signal\" are supported", key))
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		return usageError(fmt.Errorf("invalid value %q for %s: must be a boolean (true/false/1/0)", raw, key))
	}
	// Resolve the repo root so `config set` works from any subdirectory, not
	// just the directory that happens to contain .atcr/config.yaml.
	root, err := repoRoot()
	if err != nil {
		return err
	}
	// An I/O failure (missing/unwritable file) is an environment error (exit 1),
	// NOT a usage mistake — config set never silently creates the file. A missing
	// file is re-wrapped with the same actionable guidance LoadProjectConfig
	// gives for the same condition, so both entry points hint at `atcr init`.
	if err := persist(root, enabled); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no roster found: .atcr/config.yaml not found (looked at %s) — run 'atcr init': %w",
				registry.DefaultProjectConfigPath(root), err)
		}
		return err
	}
	if axiFromContext(cmd.Context()) {
		// Only the allowlisted key and the parsed boolean are echoed; the raw
		// input spelling never reaches stdout (a non-boolean is a usage error
		// above, whose message goes through terminalErrorLine's redaction).
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			Summary: []toon.Field{{Key: "key", Value: key}, {Key: "value", Value: enabled}},
			Help:    renderSuggestions(suggestConfigSet, invocation{}),
		})
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "set %s = %t in .atcr/config.yaml\n", key, enabled)
	return nil
}
