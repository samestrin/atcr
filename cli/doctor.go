package cli

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/samestrin/atcr/internal/doctor"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"
)

// newDoctorCmd builds `atcr doctor`: a pre-flight self-test that invokes every
// configured model endpoint once and reports which agents can actually be
// reached, so misconfiguration is caught before a real review run.
func newDoctorCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Self-test every configured model endpoint",
		Long: "Resolve the effective roster (agents + serial_agents, including fallback\n" +
			"chains), deduplicate to distinct (provider, model, base_url, max_tokens)\n" +
			"targets — a differing declared max_tokens is a different invocation, so it\n" +
			"probes separately — and\n" +
			"invoke each one once with a trivial nonce prompt. Reports a per-agent table\n" +
			"(or --json) and exits 0 when every agent has a working invocation path, 1\n" +
			"when any agent has none, and 2 for usage/configuration errors.\n\n" +
			"For agents on the Synthetic base_url it also fetches <base_url>/models once\n" +
			"and warns when a configured model id is not listed, naming the model the\n" +
			"endpoint served or the newest id of its family. The warning never changes\n" +
			"the exit code.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runDoctor,
	}
	markAXIDefault(cmd)
	// payload.DefaultOutputTokens, matching the review fan-out's own
	// defaultMaxTokens (both reference the same constant, so they cannot drift).
	// A probe is only
	// evidence about the invocation it reproduces, and for an agent that declares no
	// max_tokens the invocation `atcr review` makes is capped at 8192 - so a probe at
	// the old 2048 reproduced a call review never makes, at a quarter the output
	// budget, and then reported the tier as "default" as though the two agreed. That
	// produced ok_warning on agents review runs fine, and the documented remedy (raise
	// the declaration) could make things worse: the cap is reserved out of the context
	// window, so raising it on a proxy-alias model can collapse the input budget to 0.
	cmd.Flags().Int("max-tokens", payload.DefaultOutputTokens, "completion budget per self-test call; matches the review fan-out's default so an undeclared agent is probed at the cap review will use")
	cmd.Flags().Int("timeout", 60, "per-call timeout in seconds")
	cmd.Flags().Bool("json", false, "emit machine-readable JSON to stdout instead of the table")
	cmd.Flags().StringSlice("agents", nil, "subset of listed agents to test (comma-separated or repeated; default: all)")
	return cmd
}

// doctorModelsCheck builds the /models check from the embedded quickstart
// manifest. A variable so tests can point the Synthetic base_url at a fake.
var doctorModelsCheck = func() (doctor.ModelsCheck, error) {
	m, err := quickstart.LoadManifest()
	if err != nil {
		return doctor.ModelsCheck{}, err
	}
	return doctor.ModelsCheck{
		BaseURL:  m.Provider.BaseURL,
		Families: m.Families,
		Fetch: func(ctx context.Context, baseURL, apiKey string) ([]byte, error) {
			return quickstart.FetchModels(ctx, nil, baseURL, apiKey)
		},
	}, nil
}

// runDoctor loads config, resolves targets, probes them, and renders the
// report. Config/usage problems map to exit 2; an unreachable agent maps to
// exit 1 with the report still printed.
func runDoctor(cmd *cobra.Command, _ []string) error {
	maxTokens, _ := cmd.Flags().GetInt("max-tokens")
	timeoutSecs, _ := cmd.Flags().GetInt("timeout")
	asJSON, _ := cmd.Flags().GetBool("json")
	agentsFilter, _ := cmd.Flags().GetStringSlice("agents")

	if maxTokens <= 0 {
		return usageError(fmt.Errorf("--max-tokens must be positive"))
	}
	if timeoutSecs <= 0 {
		return usageError(fmt.Errorf("--timeout must be positive (seconds)"))
	}

	regPath, err := registry.DefaultRegistryPath()
	if err != nil {
		return usageError(err)
	}
	// Merge the optional project registry overlay so doctor self-tests project
	// definitions too; the merged loader enforces the project-provider trust gate.
	reg, err := registry.LoadMergedRegistry(regPath, ".")
	if err != nil {
		return usageError(err)
	}
	if banner := reg.ProjectProviderBanner(); banner != "" {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), banner)
	}
	proj, err := registry.LoadProjectConfig(registry.DefaultProjectConfigPath("."))
	if err != nil {
		return usageError(err)
	}
	if err := proj.ValidateAgainst(reg); err != nil {
		return usageError(err)
	}

	if len(agentsFilter) > 0 {
		proj, err = filterRoster(proj, agentsFilter)
		if err != nil {
			return usageError(err)
		}
	}

	// The override reaches target IDENTITY, not just probe time: when it is set every
	// declaration is overridden, so agents sharing an endpoint make the same call and
	// must share one probe rather than paying for N identical ones.
	override := 0
	if cmd.Flags().Changed("max-tokens") {
		override = maxTokens
	}
	res, err := doctor.ResolveWithCap(reg, proj, override)
	if err != nil {
		return usageError(err)
	}

	nonce, err := doctor.RandomNonce()
	if err != nil {
		return usageError(fmt.Errorf("generating self-test nonce: %w", err))
	}

	rep := doctor.Run(cmd.Context(), llmclient.New(), res, doctor.Options{
		MaxTokens: maxTokens,
		// Changed(), not a value comparison: the flag's default is a real number, so
		// only cobra can distinguish "operator typed 2048" from "operator typed
		// nothing" — and that distinction is what lets a declared max_tokens apply.
		MaxTokensSet: cmd.Flags().Changed("max-tokens"),
		Timeout:      time.Duration(timeoutSecs) * time.Second,
		Nonce:        nonce,
	})

	// Model ids the Synthetic endpoint no longer lists. Advisory: the probe above
	// already decided whether the agent works, so the exit code is unchanged.
	if mc, err := doctorModelsCheck(); err != nil {
		rep.ModelNotes = append(rep.ModelNotes, "the model check was skipped: "+err.Error())
	} else {
		doctor.CheckModels(cmd.Context(), res, rep, mc)
	}

	// Panel-composition warning: the built-in class guard walks embedded built-ins
	// only (community personas are a deliberate Out-of-Scope exclusion), so an
	// agent configured with a community persona can sit on a panel where every
	// built-in carries the panel-wide predicate-exhaustiveness rule and its
	// prompt does not — observable until now only as a quieter member in review
	// output. Name the gap at pre-flight; exit code is unchanged (this is
	// composition, not invocation health).
	// DIRECTLY-LISTED agents only, not res.Agents. doctor.Resolve registers every
	// node of every fallback chain in res.Agents, but a fallback's OWN persona is
	// never rendered: internal/fanout resolves the persona by the PRIMARY's name, so
	// a -backup entry's prompt reaches no review. Scanning the chain therefore named
	// agents whose rule gap cannot affect anything and sent the operator to edit a
	// file with no effect — an over-report whose prescribed remedy does nothing.
	// (Over-report only: a listed head is still scanned, so no real gap is missed.)
	listed := make([]string, 0, len(proj.Agents)+len(proj.SerialAgents))
	listed = append(listed, proj.Agents...)
	listed = append(listed, proj.SerialAgents...)
	agentToPersona := make(map[string]string, len(listed))
	for _, name := range listed {
		if ac, ok := reg.Agents[name]; ok {
			agentToPersona[name] = ac.Persona // loader defaults an empty persona to the agent name
		}
	}
	personaDirs := registry.PersonaDirs{
		Project:  filepath.Join(".atcr", "personas"),
		Registry: filepath.Join(filepath.Dir(regPath), "personas"),
	}
	rep.PredicateRuleGaps, rep.PersonaResolutionErrors = registry.PredicateRuleGaps(agentToPersona, personaDirs)
	// Staleness names the FILE behind the drift, which the rule-gap list cannot: it
	// catches any embedded persona edit, not only the predicate rule, and tells a
	// copy that fell behind from one an operator edited. Advisory like the rule
	// gaps — the copy was read and reviews run on it — so the exit code is unchanged.
	for _, sp := range registry.StalePersonas(agentToPersona, personaDirs) {
		rep.StalePersonas = append(rep.StalePersonas, doctor.StalePersona{
			File: sp.File, Agents: sp.Agents, Edited: sp.Edited, Stamped: sp.Stamped,
		})
	}
	// The staleness scan above reads a damaged stamp as no stamp, by design; this
	// is the separate signal that keeps that fallback from being silent. Advisory,
	// so the exit code is unchanged.
	rep.PersonaStampDamaged = registry.PersonaStampDamaged(personaDirs.Project)

	// A persona that cannot be RESOLVED is invocation health, not composition, so it
	// fails the exit code. The command's contract is "exits 0 when every agent has a
	// working invocation path, 1 when any agent has none", and `atcr review` resolves
	// these same personas and hard-fails the run — so such an agent has none.
	//
	// The "exit code is unchanged" rationale above belongs to PredicateRuleGaps, whose
	// personas WERE read and whose reviews run fine; it was carried onto this list by
	// proximity. Only this one is folded in.
	//
	// It matters most under --json, which skips the human warning entirely: a consumer
	// checking the exit code alone saw nothing, and a CI gate concluded from exit 0
	// that review would run, exactly when it would not.
	// Whether the ENDPOINT verdict already failed is captured before the persona
	// fold below overwrites the exit code: once ExitCode is 1 the two causes are
	// indistinguishable, and the message at the bottom would then name only one of
	// them — sending an operator with a dead key to the persona files (or the
	// reverse, the mis-routing this block's comment already warns against).
	// Compared against 1, not non-zero: exit 2 is exitVerdict's "no agents
	// configured", a different verdict an endpoint-probe failure, and "an endpoint
	// probe failed" would misname it if persona errors ever coexisted with it.
	endpointFailed := rep.ExitCode == 1
	if len(rep.PersonaResolutionErrors) > 0 && rep.ExitCode == 0 {
		rep.ExitCode = 1
	}

	if asJSON {
		if err := doctor.RenderJSON(cmd.OutOrStdout(), rep); err != nil {
			return err
		}
	} else if axiFromContext(cmd.Context()) {
		// Agent path: one TOON result document, one row per endpoint with the
		// minimal default fields. The extra columns and the advisory stderr
		// warnings stay behind --human / --json; a failing endpoint's help[]
		// points at them (epic 165.2 T2).
		if err := writeAXIResult(cmd.OutOrStdout(), doctorAXIResult(rep)); err != nil {
			return err
		}
	} else {
		if err := doctor.RenderTableError(cmd.OutOrStdout(), rep); err != nil {
			return err
		}
		// Emit a CI-readable one-line summary to stderr after the table so log
		// scanners get a status signal without parsing the table output.
		var okCount int
		for _, a := range rep.Agents {
			if a.Status == doctor.StatusOK || a.Status == doctor.StatusOKWarning {
				okCount++
			}
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "doctor: %d ok / %d failed\n", okCount, len(rep.Agents)-okCount)
		// Both persona scans cover whatever filterRoster left in proj, so with
		// --agents they cover the SELECTED subset — not the roster. Naming the real
		// scope is what keeps either warning from implying the unselected agents
		// were checked and found clean.
		scope := "roster agents"
		if len(agentsFilter) > 0 {
			scope = "selected agents"
		}
		if len(rep.PredicateRuleGaps) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: WARNING — predicate-exhaustiveness rule gaps: these %s resolve "+
					"to personas that do not carry the panel-wide rule (built-ins are test-enforced; "+
					"community and project personas are not): %s\n",
				scope, strings.Join(rep.PredicateRuleGaps, ", "))
		}
		if len(rep.StalePersonas) > 0 {
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), stalePersonaWarning(rep.StalePersonas, scope))
		}
		if rep.PersonaStampDamaged {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: note — %s is damaged (it is not a regular file, is over 1 MiB, cannot be read, "+
					"does not parse or has no \"files\" object), so persona copies were checked as if unstamped; "+
					"run `atcr init --refresh-personas` to rewrite it (it also brings every built-in persona copy "+
					"under .atcr/personas back to the embedded content, edited ones included, not only the ones doctor listed)\n",
				registry.PersonaStampPath(personaDirs.Project))
		}
		// Named by agent AND model, since the mismatch belongs to the model behind the
		// declaration. The endpoint answered, so the ok/failed count and the exit code
		// above stand; this is a warning, not a failure.
		var notHonored []string
		for _, a := range rep.Agents {
			if a.ResponseFormatStatus == doctor.ResponseFormatNotHonored {
				notHonored = append(notHonored, a.Agent+" ("+a.Model+")")
			}
		}
		if len(notHonored) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: WARNING — response_format not honored: these agents declare "+
					"response_format but the probe was rejected or got the wrong shape back; "+
					"the review parser still runs, but drop the declaration or change the model "+
					"(see the HINT column or --json for why): %s\n",
				strings.Join(notHonored, ", "))
		}
		// A DISTINCT line, not folded into the warning above. These agents' probes
		// never reached a verdict (429, 5xx, timeout, cut-off reply), so unlike the
		// not-honored case nothing says the declaration is wrong — and unlike the
		// not-honored case the one-line summary above reads as a clean run. Named by
		// agent AND model, for the same reason as the not-honored line: the probe
		// outcome belongs to the model behind the declaration.
		var unverified []string
		for _, a := range rep.Agents {
			if a.ResponseFormatStatus == doctor.ResponseFormatUnverified {
				unverified = append(unverified, a.Agent+" ("+a.Model+")")
			}
		}
		if len(unverified) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: WARNING — response_format unverified: these agents declare "+
					"response_format but the probe reached no verdict, so nothing is known "+
					"about the declaration either way; re-run doctor to retry: %s\n",
				strings.Join(unverified, ", "))
		}
		// The thinking verdict gets the same treatment. The not-honored warning is
		// split by DECLARED polarity (TD-017): a declared off that was ignored
		// leaves a runaway thinker, so a larger max_tokens is still a real remedy;
		// a declared on/level that produced no signal will not think harder with
		// more budget, so only another style or model is left.
		var thinkingUnverified []string
		for _, a := range rep.Agents {
			if a.ThinkingStatus == doctor.ThinkingUnverified {
				thinkingUnverified = append(thinkingUnverified, a.Agent+" ("+a.Model+")")
			}
		}
		for _, line := range thinkingNotHonoredWarnings(rep) {
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), line)
		}
		if len(thinkingUnverified) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: WARNING — thinking unverified: these agents declare thinking but "+
					"the probe reached no verdict, so nothing is known about the declaration "+
					"either way; re-run doctor to retry: %s\n",
				strings.Join(thinkingUnverified, ", "))
		}
		for _, w := range rep.ModelWarnings {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "doctor: WARNING — model not in /models: %s\n", w.Message)
		}
		for _, n := range rep.ModelNotes {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "doctor: note — %s\n", n)
		}
		// A DISTINCT line, not folded into the warning above. These agents were not
		// found to lack the rule — their prompt could not be read at all, so no
		// verdict was reached — and `atcr review` hard-fails on the same config that
		// doctor would otherwise report as clean.
		if len(rep.PersonaResolutionErrors) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"doctor: WARNING — persona resolution errors: these agents' personas could not be "+
					"resolved, so no rule verdict was reached for them (`atcr review` resolves the same "+
					"personas and fails the run): %s\n",
				strings.Join(rep.PersonaResolutionErrors, ", "))
		}
	}

	if rep.ExitCode != 0 {
		// A short_reply row answered, so "no working endpoint" alone would send the
		// operator to the key and base_url. Name the model, which is what failed.
		// Collected BEFORE the persona branches below: a short_reply row can coexist
		// with persona errors in both of them (the row itself fails the endpoint
		// verdict; or a working fallback covers it, leaving the row in the report at
		// endpoint exit 0 while the persona fold fails the run), and those branches
		// used to return without naming it — the same mis-routing one cause down.
		var short []string
		for _, a := range rep.Agents {
			if a.Status == doctor.StatusShortReply {
				short = append(short, a.Agent+" ("+a.Model+")")
			}
		}
		shortClause := ""
		if len(short) > 0 {
			shortClause = fmt.Sprintf("; a review-shaped reply was under the %d-token floor for: %s",
				doctor.SmokeTokenFloor, strings.Join(short, ", "))
		}
		// The cause is named, because the two are repaired in different files: an
		// endpoint failure is a key or base_url, an unresolvable persona is a missing
		// prompt. A single "no working endpoint" sent the operator to the wrong one.
		// The short_reply clause rides along for the same reason: it is a third
		// cause with a third repair (the model's chat template or stop tokens).
		if len(rep.PersonaResolutionErrors) > 0 {
			if endpointFailed {
				return fmt.Errorf("one or more agents have no working invocation path "+
					"(an endpoint probe failed, and personas could not be resolved for: %s%s)",
					strings.Join(rep.PersonaResolutionErrors, ", "), shortClause)
			}
			return fmt.Errorf("one or more agents have no working invocation path "+
				"(persona could not be resolved for: %s%s)",
				strings.Join(rep.PersonaResolutionErrors, ", "), shortClause)
		}
		if len(short) > 0 {
			return fmt.Errorf("one or more agents have no working endpoint (a review-shaped reply was under the %d-token floor for: %s)",
				doctor.SmokeTokenFloor, strings.Join(short, ", "))
		}
		return fmt.Errorf("one or more agents have no working endpoint")
	}
	return nil
}

// doctorAXIResult builds the agent-path result: one row per endpoint with the
// minimal default fields (name, status, latency_ms). ok reflects the run
// verdict; a failing endpoint's help[] points at the human view (the HINT
// column carries the fix) and --json (the full report). The extra per-endpoint
// fields and the advisory persona/response_format/thinking warnings stay behind
// those flags; a model warning adds one help[] line with its fix. An empty
// roster never reaches here — LoadProjectConfig refuses it first (exit 2) — so
// the list is always populated; EmptyHelp is a safeguard.
func doctorAXIResult(rep *doctor.Report) axiResult {
	items := make([]toon.Object, 0, len(rep.Agents))
	for _, a := range rep.Agents {
		items = append(items, toon.NewObject(
			toon.Field{Key: "name", Value: a.Agent},
			toon.Field{Key: "status", Value: a.Status},
			toon.Field{Key: "latency_ms", Value: a.LatencyMS},
		))
	}
	r := axiResult{
		Failed:    rep.ExitCode != 0,
		List:      true,
		Items:     items,
		EmptyHelp: "atcr init",
	}
	// A model warning is one help[] line with the fix, never the list (that
	// stays behind --json). renderSuggestions takes no Report, so the line is
	// added here, ahead of the next steps. It leaves ok and the exit code alone.
	switch n := len(rep.ModelWarnings); {
	case n == 1:
		w := rep.ModelWarnings[0]
		r.Help = append(r.Help, fmt.Sprintf("model `%s` is not in /models; fix: %s", w.Model, w.Fix))
	case n > 1:
		r.Help = append(r.Help, fmt.Sprintf("%d model ids are not in /models; run `atcr doctor --human` for the fix to each", n))
	}
	if rep.ExitCode != 0 {
		r.Help = append(r.Help, renderSuggestions(suggestDoctorFailed, invocation{})...)
	} else {
		r.Help = append(r.Help, renderSuggestions(suggestDoctor, invocation{})...)
	}
	return r
}

// filterRoster restricts the roster to the named subset, preserving each
// agent's original lane. Every requested name must be a directly-listed agent.
// --agents is a StringSlice, so names arrives already comma-split and
// repeat-accumulated by pflag.
func filterRoster(proj *registry.ProjectConfig, names []string) (*registry.ProjectConfig, error) {
	want := map[string]bool{}
	for _, name := range names {
		if n := strings.TrimSpace(name); n != "" {
			want[n] = true
		}
	}
	if len(want) == 0 {
		return nil, fmt.Errorf("--agents was set but lists no agent names")
	}

	listed := map[string]bool{}
	for _, n := range proj.Agents {
		listed[n] = true
	}
	for _, n := range proj.SerialAgents {
		listed[n] = true
	}
	for n := range want {
		if !listed[n] {
			return nil, fmt.Errorf("--agents: %q is not a listed agent in .atcr/config.yaml", n)
		}
	}

	out := &registry.ProjectConfig{}
	for _, n := range proj.Agents {
		if want[n] {
			out.Agents = append(out.Agents, n)
		}
	}
	for _, n := range proj.SerialAgents {
		if want[n] {
			out.SerialAgents = append(out.SerialAgents, n)
		}
	}
	return out, nil
}

// stalePersonaWarning renders the stale-persona warning: each file under
// `.atcr/personas/` by name, the agents it serves, whether it was hand edited
// (a refresh would overwrite the edit) or carries no stamp (so whether it was
// edited is unknown), and the command that brings it up to date. scope names
// which agents the scan covered ("roster agents" or "selected agents"). The
// refresh is wider than that scope — it rewrites every built-in copy that
// differs (cli/init.go runRefreshPersonas) — so the warning says so.
func stalePersonaWarning(stale []doctor.StalePersona, scope string) string {
	files := make([]string, 0, len(stale))
	for _, sp := range stale {
		entry := sp.File + " (" + strings.Join(sp.Agents, ", ")
		switch {
		case sp.Edited:
			entry += "; edited"
		case !sp.Stamped:
			entry += "; no stamp, edits unknown"
		}
		files = append(files, entry+")")
	}
	return fmt.Sprintf("doctor: WARNING — stale persona files: these copies under %s "+
		"serve the %s and have fallen behind the personas built into this atcr, so reviews run the older prompt; "+
		"run `atcr init --refresh-personas` to update them (it overwrites every built-in persona copy "+
		"that differs from the embedded one, edited ones included, not only the ones listed here; "+
		"add --dry-run to preview): %s\n",
		filepath.Join(".atcr", "personas"), scope, strings.Join(files, ", "))
}

// thinkingNotHonoredWarnings splits the "thinking not honored" warning by the
// DECLARED polarity (TD-017): a declared off that was ignored leaves a runaway
// thinker — the model thinks anyway — so a larger max_tokens is still a real
// remedy; a declared on/level that produced no signal will not think harder
// with more budget, so only another style or model is left. One line per
// non-empty polarity group, off-polarity first.
func thinkingNotHonoredWarnings(rep *doctor.Report) []string {
	var off, on, onPreserve []string
	for _, a := range rep.Agents {
		if a.ThinkingStatus != doctor.ThinkingNotHonored {
			continue
		}
		name := a.Agent + " (" + a.Model + ")"
		if a.ThinkingPolarity == registry.ThinkingOff {
			off = append(off, name)
		} else if a.ThinkingPreserve != "" {
			// A probe that itself sent preserve_thinking gets its own line: the
			// "retry without preserve_thinking" remedy is wrong for an agent that
			// never sent the flag (TD cli/doctor.go:361).
			onPreserve = append(onPreserve, name)
		} else {
			on = append(on, name)
		}
	}
	var lines []string
	if len(off) > 0 {
		lines = append(lines, fmt.Sprintf(
			"doctor: WARNING — thinking not honored: these agents declare thinking: off but "+
				"the reply still carried reasoning; the model likely ignores the declared "+
				"field, so try another thinking_style, a larger max_tokens, or a different "+
				"model (see the HINT column or --json for why): %s\n",
			strings.Join(off, ", ")))
	}
	// The preserve-sending group comes first: dropping the flag is the cheaper
	// remedy when the flagged culprit is the preserve flag itself (TD cli/doctor.go:367).
	if len(onPreserve) > 0 {
		lines = append(lines, fmt.Sprintf(
			"doctor: WARNING — thinking not honored: these agents declare thinking on (or a level) "+
				"but the reply carried no reasoning signal; retry without preserve_thinking first — "+
				"the provider may reject the flagged request outright — then try another "+
				"thinking_style or a different model (see the HINT column or --json for why): %s\n",
			strings.Join(onPreserve, ", ")))
	}
	if len(on) > 0 {
		lines = append(lines, fmt.Sprintf(
			"doctor: WARNING — thinking not honored: these agents declare thinking on (or a level) "+
				"but the reply carried no reasoning signal; the model likely ignores the declared "+
				"field, so try another thinking_style or a different model "+
				"(see the HINT column or --json for why): %s\n",
			strings.Join(on, ", ")))
	}
	return lines
}
