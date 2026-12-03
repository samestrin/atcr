package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	commpersonas "github.com/samestrin/atcr/internal/personas"
	"github.com/samestrin/atcr/internal/scorecard"
	"github.com/spf13/cobra"

	toon "github.com/toon-format/toon-go"
)

// personasScoreData carries the per-reviewer corroboration rates (keyed by
// lowercase reviewer name) for `personas list --scores`, plus the scorecard
// path checked. An empty rates map drives the "no data" footer.
type personasScoreData struct {
	rates map[string]float64
	// details is the explainability companion from scorecard.ExplainTrustPriors,
	// keyed identically to rates: a persona is never present in one and missing
	// from the other. Both are loaded with minRuns=0, so NO membership floor is
	// applied on this path — a lens is absent from both maps only when it has no
	// usable history at all, never for being under-sampled. (The floor would omit
	// from both if it were applied; it is not, which is why formatScoreDetail
	// marks a thin sample rather than relying on its absence to hide one.)
	details map[string]scorecard.PersonaScoreDetail
	path    string
	// inUse is the priors map reconcile actually acts on (ResolveTrustPriors:
	// windowed, floored). Only its keys are read — they name the lenses that
	// clear the production floor, which the all-history columns cannot show.
	inUse map[string]float64
	// records is the number of reviewer records in the store, counted only
	// when rates is empty, so the footer can tell an empty store from one whose
	// every record the scoring chain excluded.
	records int
}

// personasScores loads corroboration rates from the scorecard store. A package
// var so tests inject a fake without filesystem access — and so the baseline
// `list` path can be verified never to call it.
var personasScores = loadPersonasScores

// loadPersonasScores reads the scorecard store and keys the corroboration rate
// by lowercase reviewer name via scorecard.TrustPriors. minRuns=0 applies no
// floor — `--scores` shows every reviewer with any history at all, degrading to
// an all-n/a table with a footer when the store has none. The io.Writer param
// is unused (TrustPriors has no diagnostics sink of its own) but kept so
// loadPersonasScores still matches the personasScores var's injectable shape.
func loadPersonasScores(_ io.Writer) (personasScoreData, error) {
	dir, err := scorecard.DefaultDir()
	if err != nil {
		return personasScoreData{}, err
	}
	// TrustPriorsAndDetails reads the store ONCE and returns both maps, with
	// each map identical to the corresponding public face over the same store
	// (pinned scorecard-side). Both faces are best-effort by contract — they
	// never return a non-nil error — so the combined call keeps that shape.
	rates, details, _ := scorecard.TrustPriorsAndDetails(dir, 0)
	data := personasScoreData{rates: rates, details: details, path: dir, inUse: scorecard.ResolveTrustPriors()}
	// Only an empty rates map needs the count, so only that path pays the
	// second read. A read error leaves it at zero: the "no data" footer.
	if len(rates) == 0 {
		if recs, err := scorecard.ReadSince(dir, 0, time.Now(), scorecard.ReadOpts{Writer: io.Discard}); err == nil {
			for _, r := range recs {
				if r.RecordType == scorecard.RecordTypeReviewer {
					data.records++
				}
			}
		}
	}
	return data, nil
}

// personasPairData carries the per-pair disagreement tallies for
// `personas list --pairs`, keyed by scorecard.PairKey, plus the scorecard path
// read, which the empty-state line names.
type personasPairData struct {
	tallies map[string]scorecard.PairTally
	path    string
}

// personasPairs loads the pair tallies from the scorecard store. A package var
// so tests inject a fake without filesystem access, and so the other list modes
// can be verified never to call it.
var personasPairs = loadPersonasPairs

// loadPersonasPairs reads the pair tallies via scorecard.PairDisagreements,
// whose read is best-effort: a missing or unreadable store yields an empty map,
// which renders the empty-state line rather than an error.
func loadPersonasPairs() (personasPairData, error) {
	dir, err := scorecard.DefaultDir()
	if err != nil {
		return personasPairData{}, err
	}
	tallies, _ := scorecard.PairDisagreements(dir)
	return personasPairData{tallies: tallies, path: dir}, nil
}

// personasDir resolves the community personas directory. A package var so tests
// can point it at a temp directory.
var personasDir = commpersonas.PersonasDir

// personasListTiers lists the three resolver tiers for the bare `personas list`.
// A package var so tests can drive the empty-roster state, which the embedded
// built-ins otherwise never allow.
var personasListTiers = commpersonas.ListTiers

// personasClient is the HTTP client used for community-repo fetches. Tests point
// ATCR_PERSONAS_URL at an httptest server and let the default client hit it.
var personasClient commpersonas.HTTPClient = &http.Client{Timeout: 30 * time.Second}

// personasFixtureRunner runs a persona's fixture for `atcr personas test`.
// The production default renders built-in persona templates against their
// embedded patch fixtures without a live LLM call. Tests inject stubs via
// withFixtureRunner to exercise pass/fail paths with controlled outcomes.
var personasFixtureRunner commpersonas.FixtureRunner = commpersonas.TemplateFixtureRunner{
	PersonasDir: func() (string, error) { return personasDir() },
}

// personasGitHub is the injectable gh/git seam for `personas submit`'s fork+PR
// flow (Phase 2), matching the personasClient/personasFixtureRunner pattern. Tests
// replace it with a stub so no real gh binary or network call occurs. It is
// defined independently of internal/ghaction.Client.
var personasGitHub commpersonas.GitHubSubmitter = commpersonas.NewGitHubSubmitter()

// personasSubmissionsDir resolves the per-user submitted-marker storage directory
// (a sibling of personasDir, outside the vetted community tree). A package var so
// tests can point the marker write at a temp dir instead of the real ~/.config,
// matching the personasDir seam convention.
var personasSubmissionsDir = commpersonas.SubmissionsDir

// personasSubmitTimeout bounds the whole fork/branch/push/PR-create sequence so a
// stalled network fails fast with a clear error instead of hanging the CLI.
const personasSubmitTimeout = 90 * time.Second

// newPersonasCmd builds `atcr personas`: a parent command hosting the seven
// community-persona lifecycle sub-subcommands.
func newPersonasCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "personas",
		Short: "Manage community reviewer personas",
		Long: "Manage community-contributed reviewer personas: install, list, search,\n" +
			"remove, test, and upgrade personas fetched from a configurable repository,\n" +
			"and submit a locally-tuned persona back to the community library via a fork+PR.\n\n" +
			"Installed personas live under ~/.config/atcr/personas/ and are available to\n" +
			"the reviewer panel on the next review. The repository base URL defaults to\n" +
			"the public community repo and is overridable via ATCR_PERSONAS_URL.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(
		newPersonasInstallCmd(),
		newPersonasListCmd(),
		newPersonasSearchCmd(),
		newPersonasRemoveCmd(),
		newPersonasTestCmd(),
		newPersonasUpgradeCmd(),
		newPersonasSubmitCmd(),
	)
	return cmd
}

// personasSubmitContinuation is the seam the local gate hands off to once a
// persona clears name validation + the fixture check. Its production default
// drives the gh fork+PR flow behind personasGitHub under a bounded context and
// prints the resulting PR URL to stdout. Tests swap it for a spy to assert the
// gate reaches the continuation only on a full fixture pass and never on a
// failure — the structural guarantee that no fork/PR/`gh` side effect can precede
// a passing gate.
var personasSubmitContinuation = func(cmd *cobra.Command, name string) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), personasSubmitTimeout)
	defer cancel()
	dir, err := personasDir()
	if err != nil {
		return err
	}
	subDir, err := personasSubmissionsDir()
	if err != nil {
		return err
	}
	url, err := commpersonas.Submit(ctx, personasGitHub, dir, subDir, name)
	if err != nil {
		return err
	}
	if axiFromContext(cmd.Context()) {
		return writeAXIResult(cmd.OutOrStdout(), axiResult{
			Summary: []toon.Field{{Key: "name", Value: name}, {Key: "pr_url", Value: url}},
			Help:    renderSuggestions(suggestPersonasSubmit, personasAXIInvocation(cmd)),
		})
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), url)
	return nil
}

// personasAXIInvocation is what the personas help[] renderers know about the
// run. No personas step carries a flag; the invocation keeps the call sites
// uniform with the other AXI surfaces.
func personasAXIInvocation(cmd *cobra.Command) invocation {
	return invocation{Flags: invocationFlags(cmd)}
}

// writePersonaReceipt is a write command's agent-path receipt: the persona
// acted on and what happened to it.
func writePersonaReceipt(cmd *cobra.Command, key suggestionKey, name, status string) error {
	return writeAXIResult(cmd.OutOrStdout(), axiResult{
		Summary: []toon.Field{{Key: "name", Value: name}, {Key: "status", Value: status}},
		Help:    renderSuggestions(key, personasAXIInvocation(cmd)),
	})
}

func newPersonasInstallCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "install <namespace/name>",
		Short: "Install a community persona from the repository",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := personasDir()
			if err != nil {
				return err
			}
			name := args[0]
			if bundleName, ok := strings.CutPrefix(name, "bundle/"); ok {
				if bundleName == "" {
					return usageError(fmt.Errorf("bundle name is required (e.g. bundle/security)"))
				}
				return installBundle(cmd, dir, bundleName)
			}
			// InstallUnit delivers the complete self-contained unit — the YAML plus
			// its co-located custom prompt (<name>.md) when present — and enforces
			// the C3 fetched-prompt guardrails, so `personas install` and the
			// init/quickstart fetch-and-pin path deliver identical units (C2).
			if err := commpersonas.InstallUnit(personasClient, commpersonas.BaseURL(), name, dir); err != nil {
				return err
			}
			if axiFromContext(cmd.Context()) {
				return writePersonaReceipt(cmd, suggestPersonasInstall, name, "installed")
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Installed persona %q\n", name)
			return nil
		},
	})
}

// installBundle expands a bundle into its member personas and installs each,
// reporting per-member outcome. An unknown bundle exits non-zero with a clear
// message; a member fetch/write failure is reported but does not abort the
// remaining members, and the command exits non-zero if any member failed.
func installBundle(cmd *cobra.Command, dir, bundleName string) error {
	outcomes, err := commpersonas.InstallBundle(personasClient, commpersonas.BaseURL(), bundleName, dir)
	if err != nil {
		return err // includes ErrUnknownBundle ("unknown bundle: \"<name>\"")
	}
	axi := axiFromContext(cmd.Context())
	var failed int
	items := make([]toon.Object, 0, len(outcomes))
	for _, o := range outcomes {
		status := "installed"
		switch {
		case o.Err != nil:
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "failed to install %s: %v\n", o.Name, o.Err)
			failed++
			status = "failed"
		case o.AlreadyPresent:
			status = "already_present"
			if !axi {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s already present\n", o.Name)
			}
		default:
			if !axi {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Installed %s\n", o.Name)
			}
		}
		items = append(items, toon.NewObject(
			toon.Field{Key: "name", Value: o.Name},
			toon.Field{Key: "status", Value: status},
		))
	}
	if axi {
		// The rows are the result; a failed member is ok: false here and the
		// summary error below reaches stderr, since stdout already has a payload.
		if err := writeAXIResult(cmd.OutOrStdout(), axiResult{
			Failed:    failed > 0,
			Summary:   []toon.Field{{Key: "bundle", Value: bundleName}},
			List:      true,
			Items:     items,
			EmptyHelp: personasSearchHelp,
			Help:      renderSuggestions(suggestPersonasInstall, personasAXIInvocation(cmd)),
		}); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d bundle personas failed to install", failed, len(outcomes))
	}
	return nil
}

func newPersonasListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List installed personas (built-in and community)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := personasDir()
			if err != nil {
				return err
			}
			detail, _ := cmd.Flags().GetString("detail")
			if scores, _ := cmd.Flags().GetBool("scores"); scores {
				if cmd.Flags().Changed("detail") {
					return listExcludedCases(cmd, dir, detail)
				}
				return listPersonasWithScores(cmd, dir)
			}
			if cmd.Flags().Changed("detail") {
				return usageError(fmt.Errorf("--detail requires --scores"))
			}
			if pairs, _ := cmd.Flags().GetBool("pairs"); pairs {
				return listPersonaPairs(cmd, dir)
			}
			// Show all three resolver tiers (project > community > built-in).
			projectDir := filepath.Join(".atcr", "personas")
			metas, listErr := personasListTiers(projectDir, dir)
			if listErr != nil {
				// Degrade gracefully: warn but still render the built-ins.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", listErr)
			}
			if boolFlag(cmd, "json") {
				return renderPersonaListJSON(cmd.OutOrStdout(), metas)
			}
			if axiFromContext(cmd.Context()) {
				return renderPersonaListAXI(cmd, metas)
			}
			return renderPersonaList(cmd.OutOrStdout(), metas)
		},
	}
	cmd.Flags().Bool("scores", false, "show each persona's corroboration rate from past review runs (n/a when no run history)")
	cmd.Flags().Bool("pairs", false, "show persona pairs that clear the pair floors, with their disagreement rate and a DROP-CANDIDATE marker")
	cmd.Flags().String("detail", "", "with --scores, list the named persona's excluded cases, one line per run id with its exclusion reason")
	// Each mode's --json is its own array; both on one stdout would not parse.
	cmd.MarkFlagsMutuallyExclusive("scores", "pairs")
	addJSONFlag(cmd)
	// Only the bare list renders TOON; --scores, --pairs and --detail keep
	// their text and --json forms on the agent path.
	return markAXIDefault(cmd)
}

// renderPersonaListAXI writes the bare list's agent-path result: one row per
// persona with the minimal default fields (name, role, version, source), and
// installed, the community personas (what `personas install` puts under the
// personas dir; project copies from `atcr init` are not installs). installed: 0
// is the definitive "none installed" state; help[] leads with how to find one.
func renderPersonaListAXI(cmd *cobra.Command, metas []commpersonas.PersonaMeta) error {
	items := make([]toon.Object, 0, len(metas))
	installed := 0
	for _, m := range metas {
		if m.Source == "community" {
			installed++
		}
		items = append(items, toon.NewObject(
			toon.Field{Key: "name", Value: m.Name},
			toon.Field{Key: "role", Value: m.Role},
			toon.Field{Key: "version", Value: m.Version},
			toon.Field{Key: "source", Value: m.Source},
		))
	}
	return writeAXIResult(cmd.OutOrStdout(), axiResult{
		Summary:   []toon.Field{{Key: "installed", Value: installed}},
		List:      true,
		Items:     items,
		EmptyHelp: personasEmptyRosterHelpLine,
		Help:      renderSuggestions(suggestPersonasList, personasAXIInvocation(cmd)),
	})
}

// personasExcludedCases loads every lens's excluded cases (keyed by lowercase
// reviewer name) from the scorecard store. A package var so tests inject a fake
// without filesystem access. minRuns=0 matches the --scores table, so the lines
// printed here are the cases behind that table's "N excluded" figure.
var personasExcludedCases = func() (map[string][]scorecard.ExcludedCase, error) {
	dir, err := scorecard.DefaultDir()
	if err != nil {
		return nil, err
	}
	details, _ := scorecard.ExplainTrustPriorsWithOpts(dir, 0, scorecard.ExplainOpts{ExcludedCases: true})
	out := make(map[string][]scorecard.ExcludedCase, len(details))
	for name, d := range details {
		out[name] = d.ExcludedCases
	}
	return out, nil
}

// excludedCaseJSON is one row of `personas list --scores --detail <name> --json`.
type excludedCaseJSON struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason"`
}

// listExcludedCases prints one line per case the scoring chain dropped for the
// named lens: the run id and the ScoreReasons() label that dropped it. A name
// that is neither a persona in the roster nor a lens with history is a usage
// error; a known lens with nothing excluded prints an explicit line, not nothing.
func listExcludedCases(cmd *cobra.Command, dir, name string) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" {
		return usageError(fmt.Errorf("--detail needs a persona name"))
	}
	cases, err := personasExcludedCases()
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not read scorecard data: %v\n", err)
	}
	_, hasHistory := cases[key]
	known := hasHistory
	if !known {
		metas, listErr := commpersonas.ListTiers(filepath.Join(".atcr", "personas"), dir)
		if listErr != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", listErr)
		}
		for _, m := range metas {
			if strings.EqualFold(m.Name, key) {
				known = true
				break
			}
		}
	}
	if !known {
		return usageError(fmt.Errorf("unknown persona %q: run 'atcr personas list' for the installed names", name))
	}
	list := append([]scorecard.ExcludedCase(nil), cases[key]...)
	sort.Slice(list, func(i, j int) bool {
		if list[i].RunID != list[j].RunID {
			return list[i].RunID < list[j].RunID
		}
		return list[i].Reason < list[j].Reason
	})
	if boolFlag(cmd, "json") {
		rows := make([]excludedCaseJSON, 0, len(list))
		for _, c := range list {
			rows = append(rows, excludedCaseJSON{RunID: c.RunID, Reason: c.Reason})
		}
		return encodePersonasJSON(cmd.OutOrStdout(), rows)
	}
	if len(list) == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No excluded cases for %s\n", key)
		return nil
	}
	rows := make([]string, len(list))
	for i, c := range list {
		rows[i] = sanitizeCell(c.RunID) + "\t" + sanitizeCell(c.Reason)
	}
	return writeTable(cmd.OutOrStdout(), "RUN ID\tREASON", rows)
}

// listPersonaPairs renders the read-only pair section: one row per pair that
// clears the floors (PairTally.Sufficient), ordered by key. A pair whose member
// is not in the persona roster is omitted without error (AC 05-02 Edge Case 2):
// a renamed or removed persona's history stays in the store, and a row naming a
// lens the panel can no longer run is advice nobody can act on.
func listPersonaPairs(cmd *cobra.Command, dir string) error {
	data, err := personasPairs()
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not read scorecard data: %v\n", err)
	}
	projectDir := filepath.Join(".atcr", "personas")
	metas, listErr := commpersonas.ListTiers(projectDir, dir)
	if listErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", listErr)
	}
	pairs := resolvablePairs(data.tallies, metas)
	if boolFlag(cmd, "json") {
		return renderPairsJSON(cmd.OutOrStdout(), pairs)
	}
	if len(pairs) == 0 {
		if err != nil {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No persona pair clears the floors (scorecard data location could not be resolved: %v)\n", err)
			return nil
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No persona pair clears the floors in the scorecard store at %s\n", data.path)
		return nil
	}
	return renderPairs(cmd.OutOrStdout(), pairs)
}

// personaPair is one renderable pair: its key and its tally.
type personaPair struct {
	key   string
	tally scorecard.PairTally
}

// resolvablePairs keeps the sufficient pairs whose two members both name a
// persona in the roster, ordered by key. Names match case-insensitively, the
// way PairKey normalizes them.
func resolvablePairs(tallies map[string]scorecard.PairTally, metas []commpersonas.PersonaMeta) []personaPair {
	roster := make(map[string]bool, len(metas))
	for _, m := range metas {
		roster[strings.ToLower(strings.TrimSpace(m.Name))] = true
	}
	out := make([]personaPair, 0, len(tallies))
	for key, t := range tallies {
		if !t.Sufficient {
			continue
		}
		if !roster[strings.ToLower(strings.TrimSpace(t.A))] || !roster[strings.ToLower(strings.TrimSpace(t.B))] {
			continue
		}
		out = append(out, personaPair{key: key, tally: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// renderPairs writes the PAIR/CASES/RATE/MARKER table.
func renderPairs(w io.Writer, pairs []personaPair) error {
	rows := make([]string, len(pairs))
	for i, p := range pairs {
		marker := ""
		if p.tally.DropCandidate {
			marker = "DROP-CANDIDATE"
		}
		rows[i] = fmt.Sprintf("%s\t%d\t%.1f%%\t%s",
			sanitizeCell(p.key), p.tally.Cases, p.tally.DisagreementRate()*100, marker)
	}
	return writeTable(w, "PAIR\tCASES\tRATE\tMARKER", rows)
}

// pairJSON is one row of `personas list --pairs --json`: the table's columns,
// with the rate's numerator and denominator alongside it.
type pairJSON struct {
	Key              string  `json:"key"`
	A                string  `json:"a"`
	B                string  `json:"b"`
	Cases            int     `json:"cases"`
	Agreed           int     `json:"agreed"`
	Disagreed        int     `json:"disagreed"`
	DisagreementRate float64 `json:"disagreement_rate"`
	DropCandidate    bool    `json:"drop_candidate"`
}

// renderPairsJSON writes the rows renderPairs prints as a JSON array, [] rather
// than null when there are none.
func renderPairsJSON(w io.Writer, pairs []personaPair) error {
	rows := make([]pairJSON, 0, len(pairs))
	for _, p := range pairs {
		rows = append(rows, pairJSON{
			Key: p.key, A: p.tally.A, B: p.tally.B, Cases: p.tally.Cases,
			Agreed: p.tally.Agreed, Disagreed: p.tally.Disagreed,
			DisagreementRate: p.tally.DisagreementRate(), DropCandidate: p.tally.DropCandidate,
		})
	}
	return encodePersonasJSON(w, rows)
}

// listPersonasWithScores renders the persona table with a CORROBORATION column,
// joining each persona to its scorecard rate. When the scorecard store has no
// data, every row shows n/a and a footer names the path that was checked.
func listPersonasWithScores(cmd *cobra.Command, dir string) error {
	// The err != nil branch below (and its "is unreadable" footer) is unreachable
	// via the real loadPersonasScores today: scorecard.TrustPriors is best-effort
	// by contract and never returns a non-nil error, so a permission-denied or
	// corrupted store now degrades to the "no data" footer instead. The branch is
	// kept because personasScores is an injectable seam — tests still exercise it
	// via a fake — and because DefaultDir() itself can still fail.
	data, err := personasScores(cmd.ErrOrStderr())
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not read scorecard data: %v\n", err)
	}
	// Use the same three-tier resolver ordering as the plain list so the Source
	// column is consistent and project overrides shadow community/built-ins.
	projectDir := filepath.Join(".atcr", "personas")
	scored, listErr := commpersonas.ListTiersWithScores(projectDir, dir, data.rates, toPersonaDetails(data.details))
	if listErr != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", listErr)
	}
	// The JSON carries the rows only. The footers below explain an empty or
	// fully excluded store in prose, which a consumer reads from the rows
	// instead (every score null); the in-use footer becomes a per-row field.
	if boolFlag(cmd, "json") {
		return renderScoredListJSON(cmd.OutOrStdout(), scored, data.inUse)
	}
	if err := renderScoredList(cmd.OutOrStdout(), scored); err != nil {
		return err
	}
	switch {
	case err != nil:
		// The only reachable load error — DefaultDir failing — returns a ZERO
		// personasScoreData with path == "", so interpolating data.path here
		// printed "Scorecard data at  is unreadable": a double space and no
		// location, on the one path where naming the location is the whole point.
		// Name the underlying error instead.
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nScorecard data location could not be resolved: %v\n", err)
	case len(data.rates) == 0 && data.records > 0:
		// Not an empty store: every record was excluded from scoring (records
		// written before the outcome field, failed runs, non-strict runs, or
		// out-of-remit cases). The remedy is more scored runs, not a store fix.
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nScorecard store at %s holds %d reviewer record(s), but every one was excluded from scoring\n"+
			"(records from before this build carry no outcome and are never scored). New reconcile runs will be scored.\n",
			data.path, data.records)
	case len(data.rates) == 0:
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nNo scorecard data found at %s\n", data.path)
	default:
		renderScoresScope(cmd.OutOrStdout(), data.inUse)
	}
	return nil
}

// renderScoresScope names the population each figure describes. The columns
// are loaded with minRuns=0 over all history, while reconcile acts on
// ResolveTrustPriors — a windowed read under DefaultTrustMinRuns. Without this
// footer the table reads as the rates reconcile uses, and for a lens under the
// production floor it describes a decision reconcile never made.
//
// The in-use list is read persona-only (ResolveTrustPriors), while reconcile keys
// each prior on the model the persona runs on in that review. The last line says
// so: without it the list can name a persona that reconcile treats as neutral
// after a model switch.
func renderScoresScope(w io.Writer, inUse map[string]float64) {
	names := make([]string, 0, len(inUse))
	for name := range inUse {
		names = append(names, sanitizeCell(name))
	}
	sort.Strings(names)
	used := "none"
	if len(names) > 0 {
		used = strings.Join(names, ", ")
	}
	_, _ = fmt.Fprintf(w, "\nCORROBORATION, RAISED and CASES cover all run history with no run floor.\n"+
		"Reconcile uses only the last %d days with a %d-run floor.\nIn use by reconcile: %s\n"+
		"Reconcile scores a persona only on the model it runs on in that review, so a persona that\n"+
		"switched models is neutral there until it has %d runs on the new model.\n",
		int(scorecard.DefaultTrustWindow.Hours()/24), scorecard.DefaultTrustMinRuns, used, scorecard.DefaultTrustMinRuns)
}

func newPersonasSearchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "search [keyword]",
		Short: "Search the community repository by keyword, --model, or --provider",
		Long: "Search community personas. A positional keyword matches a persona's name,\n" +
			"description, provider, or model. --model and --provider filter on the\n" +
			"structured index fields only (never free text) and combine with the keyword\n" +
			"and each other as AND conditions. Discover a persona by the model you hold:\n" +
			"`atcr personas search --model deepseek`.",
		// Relaxed from ExactArgs(1): a --model/--provider-only invocation needs no
		// positional keyword. The RunE guard rejects the all-empty case.
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			var keyword string
			if len(args) == 1 {
				keyword = strings.TrimSpace(args[0])
			}
			model, _ := cmd.Flags().GetString("model")
			provider, _ := cmd.Flags().GetString("provider")
			model = strings.TrimSpace(model)
			provider = strings.TrimSpace(provider)

			// At least one non-empty filter is required; an all-empty invocation must
			// not silently run an unfiltered whole-index match (AC 03-03).
			if keyword == "" && model == "" && provider == "" {
				return usageError(fmt.Errorf("provide a keyword, --model, or --provider"))
			}
			cols, err := personasSearchAXIColumns.names(cmd, axiFromContext(cmd.Context()))
			if err != nil {
				return err
			}

			entries, err := commpersonas.SearchWithOptions(personasClient, commpersonas.BaseURL(),
				commpersonas.SearchOptions{Keyword: keyword, Model: model, Provider: provider})
			if err != nil {
				return err
			}
			if axiFromContext(cmd.Context()) {
				return renderPersonaSearchAXI(cmd, keyword, model, provider, entries, cols)
			}
			if len(entries) == 0 {
				// Preserve the exact "matching <keyword>" wording for the keyword path
				// (AC 03-02 Edge Case 1); a flag-only search has no single keyword.
				if keyword != "" {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No personas found matching %q\n", keyword)
				} else {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No personas found")
				}
				return nil
			}
			return renderPersonaSearch(cmd.OutOrStdout(), entries)
		},
	}
	cmd.Flags().String("model", "", "filter by the persona's bound model (structured field; substring, case-insensitive)")
	cmd.Flags().String("provider", "", "filter by the persona's routing-endpoint provider key (structured field)")
	personasSearchAXIColumns.addFlag(cmd)
	return markAXIDefault(cmd)
}

// personasSearchAXIColumns are the search's AXI row columns (epic 165.1.1 fix
// AC5-E2): the default keeps what identifies and describes a hit; provider,
// which --provider already filters on, is behind --fields.
var personasSearchAXIColumns = axiListColumns{
	all:      []string{"name", "version", "provider", "model", "description"},
	defaults: []string{"name", "version", "model", "description"},
}

// renderPersonaSearchAXI writes the search's agent-path result: the filters
// that ran (an unset one is omitted), one row per index hit with the human
// table's columns projected onto cols, and the definitive no-hits state.
func renderPersonaSearchAXI(cmd *cobra.Command, keyword, model, provider string, entries []commpersonas.PersonaIndexEntry, cols []string) error {
	var summary []toon.Field
	for _, f := range []toon.Field{{Key: "keyword", Value: keyword}, {Key: "model", Value: model}, {Key: "provider", Value: provider}} {
		if f.Value != "" {
			summary = append(summary, f)
		}
	}
	items := make([]toon.Object, 0, len(entries))
	for _, e := range entries {
		items = append(items, toon.NewObject(
			toon.Field{Key: "name", Value: e.Name},
			toon.Field{Key: "version", Value: e.Version},
			toon.Field{Key: "provider", Value: e.Provider},
			toon.Field{Key: "model", Value: e.Model},
			toon.Field{Key: "description", Value: e.Description},
		))
	}
	return writeAXIResult(cmd.OutOrStdout(), axiResult{
		Summary:   summary,
		List:      true,
		Items:     projectAXIItems(items, cols),
		EmptyHelp: personasSearchByModelHelp,
		Help:      renderSuggestions(suggestPersonasSearch, personasAXIInvocation(cmd)),
	})
}

func newPersonasRemoveCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "remove <namespace/name>",
		Short: "Remove an installed community persona",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := personasDir()
			if err != nil {
				return err
			}
			if err := commpersonas.Remove(args[0], dir); err != nil {
				return err
			}
			if axiFromContext(cmd.Context()) {
				return writePersonaReceipt(cmd, suggestPersonasRemove, args[0], "removed")
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed persona %q\n", args[0])
			return nil
		},
	})
}

func newPersonasTestCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "test <name>",
		Short: "Run a persona against its fixture and report pass/fail",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			// Resolution of the target (built-in vs. installed community persona) is
			// owned by personasFixtureRunner's PersonasDir seam, so the command does
			// not resolve the personas dir itself.
			outcome, err := commpersonas.TestPersona(name, personasFixtureRunner)
			if err != nil {
				return err
			}
			if axiFromContext(cmd.Context()) {
				return writePersonaTestAXI(cmd, name, outcome)
			}
			switch {
			case !outcome.HasFixture:
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No fixture defined for persona %q\n", name)
				return nil
			case outcome.Total == 0:
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARN: no test cases defined for persona %q\n", name)
				return nil
			case outcome.Passed == outcome.Total:
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "PASS: %s (%d/%d cases)\n", name, outcome.Passed, outcome.Total)
				return nil
			default:
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "FAIL: %s (%d/%d cases)\n", name, outcome.Passed, outcome.Total)
				return personaFixtureFailed(name, outcome)
			}
		},
	})
}

// personaFixtureFailed is the error a failing fixture exits 1 with, in both modes.
func personaFixtureFailed(name string, o commpersonas.FixtureOutcome) error {
	return fmt.Errorf("persona %q fixture failed: %d/%d cases passed", name, o.Passed, o.Total)
}

// writePersonaTestAXI writes the fixture run's agent-path result: the persona,
// its pass/fail result with the case counts behind it, and the definitive
// no_fixture and no_cases states. A failing fixture is ok: false and still
// exits 1; its error reaches stderr, since stdout already has the result.
func writePersonaTestAXI(cmd *cobra.Command, name string, o commpersonas.FixtureOutcome) error {
	result := "pass"
	switch {
	case !o.HasFixture:
		result = "no_fixture"
	case o.Total == 0:
		result = "no_cases"
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "WARN: no test cases defined for persona %q\n", name)
	case o.Passed != o.Total:
		result = "fail"
	}
	if err := writeAXIResult(cmd.OutOrStdout(), axiResult{
		Failed: result == "fail",
		Summary: []toon.Field{
			{Key: "name", Value: name},
			{Key: "result", Value: result},
			{Key: "passed", Value: o.Passed},
			{Key: "total", Value: o.Total},
		},
		Help: renderSuggestions(suggestPersonasTest, personasAXIInvocation(cmd)),
	}); err != nil {
		return err
	}
	if result == "fail" {
		return personaFixtureFailed(name, o)
	}
	return nil
}

// newPersonasSubmitCmd builds `atcr personas submit <name>`: the intake command
// that contributes a locally-tuned persona back to the community library. This
// phase wires only the local safety gate — name validation plus the reused
// fixture gate — behind commpersonas.SubmitGate; on a clean pass it hands off to
// personasSubmitContinuation, the stub Phase 2 replaces with the `gh` fork+PR
// flow. No `gh`/network code runs here: a failing gate returns before any
// continuation, so an unvetted or invalid persona never reaches GitHub.
func newPersonasSubmitCmd() *cobra.Command {
	return markAXIDefault(&cobra.Command{
		Use:   "submit <name>",
		Short: "Submit a locally-tuned persona back to the community library via a fork+PR",
		Long: "Contribute a locally-tuned reviewer persona back to the canonical library.\n" +
			"submit runs the persona's fixture gate locally and, only if it passes, opens\n" +
			"a fork+PR under your own gh authentication — no marketplace or hosted registry.\n" +
			"A missing or failing fixture, or an invalid name, blocks submission with no\n" +
			"fork/PR side effects.",
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			// Local gate first: validate the name and run the fixture check. Both
			// must pass before any GitHub interaction. SubmitGate returns a non-nil
			// error (exit 1 via main's mapping) on any failure, so control never
			// reaches the continuation on a blocked submission.
			if err := commpersonas.SubmitGate(name, personasFixtureRunner); err != nil {
				return err
			}
			// On a clean gate, hand off to the fork+PR continuation.
			return personasSubmitContinuation(cmd, name)
		},
	})
}

func newPersonasUpgradeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upgrade [name]",
		Short: "Upgrade an installed community persona (or all with --all)",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir, err := personasDir()
			if err != nil {
				return err
			}
			all, _ := cmd.Flags().GetBool("all")
			dryRun, _ := cmd.Flags().GetBool("dry-run")
			if all && len(args) > 0 {
				return usageError(fmt.Errorf("cannot specify both a persona name and --all"))
			}
			if !all && len(args) == 0 {
				return usageError(fmt.Errorf("requires a persona name or --all"))
			}
			cols, err := personasUpgradeAXIColumns.names(cmd, axiFromContext(cmd.Context()))
			if err != nil {
				return err
			}

			names := args
			if all {
				names, err = installedCommunityNames(dir)
				if err != nil {
					return err
				}
				if len(names) == 0 && !axiFromContext(cmd.Context()) {
					_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No community personas installed")
					return nil
				}
			}
			return runPersonaUpgrades(cmd, dir, names, dryRun, cols)
		},
	}
	cmd.Flags().Bool("all", false, "upgrade every installed community persona")
	cmd.Flags().Bool("dry-run", false, "report what would change without writing")
	personasUpgradeAXIColumns.addFlag(cmd)
	return markAXIDefault(cmd)
}

// personasUpgradeAXIColumns are the upgrade's AXI row columns (epic 165.1.1 fix
// AC5-E2): the default keeps the persona, what happened and the change;
// major_jump is behind --fields.
var personasUpgradeAXIColumns = axiListColumns{
	all:      []string{"name", "status", "from", "to", "major_jump"},
	defaults: []string{"name", "status", "from", "to"},
}

// isUpgradeInfraError reports whether err is a fetch or environment failure
// bubbled from the personas package, as opposed to a substantive per-persona
// failure (validation, not found, etc.). The error chain is inspected by
// message because the internal package does not export typed fetch errors.
func isUpgradeInfraError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "failed to fetch")
}

// runPersonaUpgrades upgrades each named persona sequentially, reporting per
// persona. A fetch/validation failure for one persona is reported and skipped;
// the command exits non-zero if any persona failed. Pure fetch/environment
// failures exit 2 (usage/command failure) so they are not mistaken for
// substantive upgrade results. The AXI rows are projected onto cols.
func runPersonaUpgrades(cmd *cobra.Command, dir string, names []string, dryRun bool, cols []string) error {
	axi := axiFromContext(cmd.Context())
	var failed, infra bool
	items := make([]toon.Object, 0, len(names))
	for _, name := range names {
		res, err := commpersonas.Upgrade(personasClient, commpersonas.BaseURL(), dir, name, dryRun)
		if err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "failed to upgrade %s: %v (skipping)\n", name, err)
			failed = true
			if isUpgradeInfraError(err) {
				infra = true
			}
			items = append(items, personaUpgradeRow(name, "failed", "", "", false))
			continue
		}
		if axi {
			items = append(items, personaUpgradeAXIRow(cmd, name, res, dryRun))
			continue
		}
		switch {
		case res.Resolved && res.FixtureBlocked:
			// 19.7 major-bump gate: the fixture re-check did not pass, so the lock
			// is withheld. Report the would-be slug and the reason; the lock stays.
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Blocked %s: %s → %s not applied — major version jump; %s (lock unchanged)\n", name, res.FromSlug, res.ToSlug, res.FixtureReason)
		case res.Resolved && res.SlugChanged && dryRun:
			// 19.7 resolved-lock path (dry run): report the before→after slug.
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Would upgrade %s: %s → %s\n", name, res.FromSlug, res.ToSlug)
		case res.Resolved && res.SlugChanged:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Upgraded %s: %s → %s\n", name, res.FromSlug, res.ToSlug)
		case res.Resolved:
			// Resolution ran but the lock did not advance — report explicitly, never omit.
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (unchanged)\n", name, res.ToSlug)
		case res.UpToDate:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s is already up to date (%s)\n", name, res.ToVersion)
		case dryRun:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Would upgrade %s: %s → %s\n", name, res.FromVersion, res.ToVersion)
		default:
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Upgraded %s: %s → %s\n", name, res.FromVersion, res.ToVersion)
		}
		// A major-version jump always surfaces the verify flag, independent of the
		// fixture outcome: a passing fixture proves the template renders, never that
		// the prompt is still well-tuned for the new major (AC 06-01 Edge Case 1).
		if res.MajorJump {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  ⚠ prompt tuned for the prior major — verify\n")
		}
	}
	if axi {
		// The rows are the result; a failed persona is ok: false here and the
		// summary error below reaches stderr, since stdout already has a payload.
		if err := writeAXIResult(cmd.OutOrStdout(), axiResult{
			Failed:    failed,
			Summary:   []toon.Field{{Key: "dry_run", Value: dryRun}},
			List:      true,
			Items:     projectAXIItems(items, cols),
			EmptyHelp: personasSearchHelp,
			Help:      renderSuggestions(suggestPersonasUpgrade, personasAXIInvocation(cmd)),
		}); err != nil {
			return err
		}
	}
	if infra {
		return usageError(fmt.Errorf("one or more persona upgrades failed due to a fetch or environment error"))
	}
	if failed {
		return fmt.Errorf("one or more personas failed to upgrade")
	}
	return nil
}

// personaUpgradeAXIRow maps one upgrade result to its agent-path row, with the
// same cases the human lines distinguish. from/to are the resolved-lock slugs
// for a bound persona and the versions otherwise. major_jump carries the human
// "verify" flag. A fixture-blocked row's reason goes to stderr, as a note.
func personaUpgradeAXIRow(cmd *cobra.Command, name string, res commpersonas.UpgradeResult, dryRun bool) toon.Object {
	from, to := res.FromVersion, res.ToVersion
	if res.Resolved {
		from, to = res.FromSlug, res.ToSlug
	}
	var status string
	switch {
	case res.Resolved && res.FixtureBlocked:
		status = "blocked"
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "blocked %s: major version jump; %s (lock unchanged)\n", name, res.FixtureReason)
	case res.Resolved && res.SlugChanged && dryRun:
		status = "would_upgrade"
	case res.Resolved && res.SlugChanged:
		status = "upgraded"
	case res.Resolved:
		status = "unchanged"
	case res.UpToDate:
		status = "up_to_date"
	case dryRun:
		status = "would_upgrade"
	default:
		status = "upgraded"
	}
	return personaUpgradeRow(name, status, from, to, res.MajorJump)
}

// personaUpgradeRow is one upgrade row's fields, before --fields projects them.
func personaUpgradeRow(name, status, from, to string, majorJump bool) toon.Object {
	return toon.NewObject(
		toon.Field{Key: "name", Value: name},
		toon.Field{Key: "status", Value: status},
		toon.Field{Key: "from", Value: from},
		toon.Field{Key: "to", Value: to},
		toon.Field{Key: "major_jump", Value: majorJump},
	)
}

// installedCommunityNames lists the names of community personas under dir that
// were INSTALLED from the community repo — the ones `personas remove` can act on.
//
// A community row can also be a bare <name>.md prompt file an operator dropped
// in. Remove resolves <name>.yaml and would report "persona is not installed"
// for every one of those, so `personas remove --all` would fail on a directory
// that is in a perfectly ordinary state. They are not removable through this
// command because atcr never installed them; deleting the file is the operator's
// own call.
func installedCommunityNames(dir string) ([]string, error) {
	metas, err := commpersonas.List(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range metas {
		if m.Source == "community" && commpersonas.IsCommunityInstalled(dir, m.Name) {
			names = append(names, m.Name)
		}
	}
	return names, nil
}

// writeTable renders a tab-separated table to w using a tabwriter. header is a
// tab-delimited column heading; rows are tab-delimited data lines.
func writeTable(w io.Writer, header string, rows []string) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, header)
	for _, row := range rows {
		_, _ = fmt.Fprintln(tw, row)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// formatLanguages returns a comma-joined language list, or "-" when empty.
func formatLanguages(langs []string) string {
	if len(langs) == 0 {
		return "-"
	}
	return strings.Join(langs, ", ")
}

// renderPersonaList writes the Name/Role/Version/Source/Language table. A
// persona whose prompt H1 names no role gets an empty ROLE cell.
func renderPersonaList(w io.Writer, metas []commpersonas.PersonaMeta) error {
	rows := make([]string, len(metas))
	for i, m := range metas {
		rows[i] = fmt.Sprintf("%s\t%s\t%s\t%s\t%s",
			sanitizeCell(m.Name), sanitizeCell(m.Role), sanitizeCell(m.Version), sanitizeCell(m.Source),
			sanitizeCell(formatLanguages(m.Language)))
	}
	return writeTable(w, "NAME\tROLE\tVERSION\tSOURCE\tLANGUAGE", rows)
}

// renderScoredList writes the Name/Role/Version/Source/Language/Corroboration/
// Raised/Cases table, rendering each persona's rate as "XX.X%" or "n/a".
func renderScoredList(w io.Writer, scored []commpersonas.ScoredPersona) error {
	rows := make([]string, len(scored))
	for i, s := range scored {
		rows[i] = fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s",
			sanitizeCell(s.Name), sanitizeCell(s.Role), sanitizeCell(s.Version), sanitizeCell(s.Source),
			sanitizeCell(formatLanguages(s.Language)), formatCorroboration(s.Rate, s.Detail),
			formatRaised(s.Detail), formatScoreDetail(s.Detail))
	}
	return writeTable(w, "NAME\tROLE\tVERSION\tSOURCE\tLANGUAGE\tCORROBORATION\tRAISED\tCASES", rows)
}

// personaJSON is one row of `personas list --json`: the table's columns, with
// Language as a list ([] rather than the table's "-") and Role as "" when the
// prompt H1 names none.
type personaJSON struct {
	Name     string   `json:"name"`
	Role     string   `json:"role"`
	Version  string   `json:"version"`
	Source   string   `json:"source"`
	Language []string `json:"language"`
}

func toPersonaJSON(m commpersonas.PersonaMeta) personaJSON {
	langs := m.Language
	if langs == nil {
		langs = []string{}
	}
	return personaJSON{Name: m.Name, Role: m.Role, Version: m.Version, Source: m.Source, Language: langs}
}

// scoredPersonaJSON is one row of `personas list --scores --json`. Score is null
// where the table prints n/a (no usable history), and InUseByReconcile carries
// the footer's "In use by reconcile" list per row.
type scoredPersonaJSON struct {
	personaJSON
	Score            *personaScoreJSON `json:"score"`
	InUseByReconcile bool              `json:"in_use_by_reconcile"`
}

// personaScoreJSON is the CORROBORATION, RAISED and CASES columns as numbers.
// Corroboration is null for a lens that raised nothing — the table's
// "n/a (raised 0)" — so a zero denominator never reads as a measured 0%.
// Reasons holds every reason count, the counted ones (unlabelled,
// not opportunity-scoped) as well as the excluding ones.
type personaScoreJSON struct {
	Corroboration *float64       `json:"corroboration"`
	Raised        int            `json:"raised"`
	Counted       int            `json:"counted"`
	Excluded      int            `json:"excluded"`
	Reasons       map[string]int `json:"reasons"`
}

// renderPersonaListJSON writes the rows renderPersonaList prints as a JSON
// array, [] rather than null when there are none.
func renderPersonaListJSON(w io.Writer, metas []commpersonas.PersonaMeta) error {
	rows := make([]personaJSON, 0, len(metas))
	for _, m := range metas {
		rows = append(rows, toPersonaJSON(m))
	}
	return encodePersonasJSON(w, rows)
}

// renderScoredListJSON writes the rows renderScoredList prints as a JSON array.
// inUse is the priors map renderScoresScope names in the footer, keyed by
// lowercase persona name the same way the rates are.
func renderScoredListJSON(w io.Writer, scored []commpersonas.ScoredPersona, inUse map[string]float64) error {
	rows := make([]scoredPersonaJSON, 0, len(scored))
	for _, s := range scored {
		row := scoredPersonaJSON{personaJSON: toPersonaJSON(s.PersonaMeta)}
		_, row.InUseByReconcile = inUse[strings.ToLower(s.Name)]
		if s.Detail != nil {
			score := &personaScoreJSON{
				Raised: s.Detail.Raised, Counted: s.Detail.Counted, Excluded: s.Detail.Excluded,
				Reasons: s.Detail.Reasons,
			}
			if score.Reasons == nil {
				score.Reasons = map[string]int{}
			}
			if s.Rate != nil && s.Detail.Raised > 0 {
				score.Corroboration = s.Rate
			}
			row.Score = score
		}
		rows = append(rows, row)
	}
	return encodePersonasJSON(w, rows)
}

// encodePersonasJSON encodes v as indented JSON followed by a newline.
func encodePersonasJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// formatCorroboration renders the rate, except for a lens that raised nothing.
// ratio returns 0 for a zero denominator, so that lens's rate is 0 — the same
// value as a lens that raised many findings and had none corroborated. Opposite
// facts, opposite actions; the zero-denominator case must not print 0.0%.
func formatCorroboration(rate *float64, d *commpersonas.ScoreDetail) string {
	if rate != nil && d != nil && d.Raised == 0 {
		return "n/a (raised 0)"
	}
	return commpersonas.FormatRate(rate)
}

// formatRaised renders the rate's denominator, or "n/a" when there is no
// measurement — the same no-data marker the neighbouring cells use.
func formatRaised(d *commpersonas.ScoreDetail) string {
	if d == nil {
		return "n/a"
	}
	return strconv.Itoa(d.Raised)
}

// toPersonaDetails converts scorecard's explainability records into
// internal/personas' local DTO. cli/ is the layer that imports both, which is
// why the conversion lives here — see ScoreDetail's own comment for why
// internal/personas must not import internal/scorecard (the import allowlist in
// internal/boundaries_test.go, and the direction it protects).
//
// The Reasons map is copied rather than aliased: the two layers must not share a
// mutable header across a package boundary.
func toPersonaDetails(in map[string]scorecard.PersonaScoreDetail) map[string]commpersonas.ScoreDetail {
	if in == nil {
		return nil
	}
	out := make(map[string]commpersonas.ScoreDetail, len(in))
	for name, d := range in {
		reasons := make(map[string]int, len(d.Reasons))
		for k, v := range d.Reasons {
			reasons[k] = v
		}
		out[name] = commpersonas.ScoreDetail{Counted: d.Counted, Excluded: d.Excluded, Reasons: reasons, Raised: d.Raised}
	}
	return out
}

// formatScoreDetail renders one lens's explainability record as a SUMMARY cell,
// never a per-case dump: a thirteen-lens panel each listing every excluded case
// is unreadable, and the question the column answers — "can I drop or repoint
// this lens?" — needs the shape of the evidence, not its contents.
//
// It names at most ONE exclusion reason, the dominant one by count, because a
// maintainer acting on this decides between "its hosting is broken" and "it is
// out of remit here" and the largest bucket is what distinguishes them.
//
// TD-032's annotation renders separately and deliberately: those records were
// COUNTED, so folding them into the excluded figure would report a lens as less
// measured than it is. "unlabelled" is the operator-facing word for
// ReasonNoRecognizedCategory — the lens raised findings the scorer could not
// attribute to a topic.
//
// A nil detail renders "n/a", the same marker FormatRate uses for an absent
// rate, and for the same reason: scorecard omits a lens with no usable history
// from both maps, so "0 counted" would report an unmeasured lens as measured and
// empty. Absence never means "under-sampled" on this path — `--scores` loads
// with minRuns=0 — which is what the provisional marker below is for.
func formatScoreDetail(d *commpersonas.ScoreDetail) string {
	if d == nil {
		return "n/a"
	}
	out := fmt.Sprintf("%d counted", d.Counted)
	if n := d.Reasons[scorecard.ReasonNoRecognizedCategory]; n > 0 {
		out += fmt.Sprintf(" (%d unlabelled)", n)
	}
	// The unmapped scope statement renders separately and deliberately, like
	// TD-032's: those records were COUNTED too, so they belong beside the
	// counted figure, never in the excluded one (epic acceptance criterion 7 —
	// the five registry-only lenses must not read as silently different from
	// the nine grounded ones).
	if n := d.Reasons[scorecard.ReasonNotOpportunityScoped]; n > 0 {
		out += " · not opportunity-scoped: no in-repo persona definition"
	}
	// The excluded figure is ALWAYS rendered, including at zero, per AC 06-04's
	// "a persona with zero exclusions renders an explicit 0, distinct from the
	// n/a no-data case". Omitting the clause would leave a reader deciding
	// between "the gate ran and excluded nothing" and "this column just does not
	// say" — and those carry opposite weight when the question is whether to keep
	// a lens. "n/a" (nil detail) remains the only no-data marker.
	out += fmt.Sprintf(" · %d excluded", d.Excluded)
	if reason := dominantExclusionReason(d.Reasons); reason != "" {
		out += fmt.Sprintf(" (%s)", reason)
	}
	// A below-floor sample is MARKED, because nothing else on this surface says
	// so. `--scores` loads with minRuns=0, so DefaultTrustMinRuns never fires and
	// every lens with any history at all gets a rate; sortScoredPersonas then
	// ranks strictly by that rate with no sample-size term. On the live store
	// that puts `mira 100.0% (3 counted)` above `kai 33.3% (20 counted)` — the
	// ordering inverts the evidence on the one surface whose question is whether
	// to drop or repoint a lens.
	//
	// The marker rides this column rather than changing the sort: ordering by
	// sample size would mean sortScoredPersonas consulting Detail (its doc block
	// states it never does) and internal/personas importing internal/scorecard
	// for the floor — a coupling ScoreDetail exists as a local mirror to avoid.
	// The caveat printed beside the count is on the same row as the rate it
	// qualifies, which is where an operator reads it.
	//
	// The bound is `<`, not `<=`: a lens AT the floor is exactly what
	// DefaultTrustMinRuns admits, so marking it would contradict the constant.
	if d.Counted < scorecard.DefaultTrustMinRuns {
		out += fmt.Sprintf(" · provisional (under the %d-case trust floor)", scorecard.DefaultTrustMinRuns)
	}
	return out
}

// dominantExclusionReason returns the excluding reason with the most records, or
// "" when none fired.
//
// Ties break on ScoreReasons() order rather than on map iteration, and that is a
// correctness requirement rather than tidiness: Go randomises map iteration, so
// a tie resolved by "whichever key came out first" renders differently between
// two runs over identical data. A maintainer comparing today's table against
// yesterday's would read that as the panel changing.
func dominantExclusionReason(reasons map[string]int) string {
	best, bestN := "", 0
	for _, reason := range scorecard.ScoreReasons() {
		if !scorecard.ReasonExcludes(reason) {
			continue
		}
		if n := reasons[reason]; n > bestN {
			best, bestN = reason, n
		}
	}
	return best
}

// renderPersonaSearch writes the Name/Version/Provider/Model/Description table of
// index hits. Provider and Model let a user confirm which model a returned persona
// targets before installing. Empty Version/Provider/Model render as "-".
func renderPersonaSearch(w io.Writer, entries []commpersonas.PersonaIndexEntry) error {
	rows := make([]string, len(entries))
	for i, e := range entries {
		rows[i] = fmt.Sprintf("%s\t%s\t%s\t%s\t%s",
			sanitizeCell(e.Name), orDash(sanitizeCell(e.Version)), orDash(sanitizeCell(e.Provider)),
			orDash(sanitizeCell(e.Model)), sanitizeCell(e.Description))
	}
	return writeTable(w, "NAME\tVERSION\tPROVIDER\tMODEL\tDESCRIPTION", rows)
}

// orDash returns s, or "-" when s is empty — the placeholder convention shared by
// the persona table renderers for absent optional values.
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
