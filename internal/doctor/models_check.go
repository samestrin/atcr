package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode"

	"github.com/samestrin/atcr/internal/quickstart"
	"github.com/samestrin/atcr/internal/registry"
)

// ModelsCheck configures CheckModels.
type ModelsCheck struct {
	// BaseURL is the quickstart manifest's Synthetic base_url. Only targets
	// resolved to it are checked; trailing slashes on either side are ignored,
	// as the probe ignores them.
	BaseURL string
	// Families are the manifest's model families, used to name the newest
	// replacement for an absent id.
	Families []quickstart.Family
	// Fetch returns the <baseURL>/models body (quickstart.FetchModels in the
	// CLI). apiKey is "" when the target's key env var is unset.
	Fetch func(ctx context.Context, baseURL, apiKey string) ([]byte, error)
}

// ModelWarning is one configured model id that the provider's live /models
// list does not carry, with the agents configured on it.
type ModelWarning struct {
	Agents  []string `json:"agents"`
	Model   string   `json:"model"`
	BaseURL string   `json:"base_url"`
	// ServedModel is the model the probe reply said it served instead, when
	// the endpoint named one. It is the replacement the message names.
	ServedModel string `json:"served_model,omitempty"`
	// Family is the manifest family the id belongs to ("" for none), and Pick
	// the newest eligible id of that family on /models ("" when it has none).
	// The message names Pick only when there is no ServedModel.
	Family string `json:"family,omitempty"`
	Pick   string `json:"newest,omitempty"`
	// Message is the human warning: the agents, the id, the replacement when
	// one is known, and the fix.
	Message string `json:"message"`
	// Fix is Message's fix clause alone, for the AXI help[] line, with the
	// provider-controlled values cleaned and capped (sanitizeAXIToken). --json
	// keeps carrying the raw clause inside Message only.
	Fix string `json:"-"`
}

// CheckModels compares each resolved target on the Synthetic base_url against
// that endpoint's live /models list, fetched at most once, and records an
// absent id as a ModelWarning on rep. It is advisory: rep.ExitCode is never
// touched. A failed fetch, a body SelectFamilies rejects, or an empty list adds
// one note to rep.ModelNotes and no warning, since none of them shows an id
// is absent. rep.Agents must line up with res.Agents, as Run builds it.
func CheckModels(ctx context.Context, res *Resolution, rep *Report, mc ModelsCheck) {
	synthetic := strings.TrimRight(mc.BaseURL, "/")
	if synthetic == "" || mc.Fetch == nil {
		return
	}

	// One fetch, made the first time a target on the Synthetic base_url turns
	// up, with the first set key among the targets on it (Synthetic serves
	// /models without one). fetched/ok/ids/body/picks are its result.
	var (
		fetched, ok bool
		ids         map[string]bool
		body        []byte
		picks       = map[string]string{} // family name -> newest eligible id ("" none)
	)
	fetch := func() {
		fetched = true
		key := ""
		for _, t := range res.Targets {
			if strings.TrimRight(t.BaseURL, "/") == synthetic && t.APIKeyEnv != "" {
				if key = os.Getenv(t.APIKeyEnv); key != "" {
					break
				}
			}
		}
		b, err := mc.Fetch(ctx, synthetic, key)
		if err != nil {
			rep.ModelNotes = append(rep.ModelNotes, fmt.Sprintf(
				"could not fetch %s/models (%s), so the model ids on it were not checked",
				synthetic, quickstart.LookupFailure(err)))
			return
		}
		if _, _, err := quickstart.SelectFamilies(b, mc.Families); err != nil {
			rep.ModelNotes = append(rep.ModelNotes, fmt.Sprintf(
				"%s/models did not return a usable model list (%v), so the model ids on it were not checked",
				synthetic, err))
			return
		}
		// SelectFamilies accepted the body, so it is a data list of entries.
		var list struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(b, &list)
		// SelectFamilies accepts an empty list, but an empty list would make
		// every configured id look absent, so it is treated as unusable.
		if len(list.Data) == 0 {
			rep.ModelNotes = append(rep.ModelNotes, fmt.Sprintf(
				"%s/models returned an empty model list, so the model ids on it were not checked",
				synthetic))
			return
		}
		ids = map[string]bool{}
		for _, e := range list.Data {
			ids[e.ID] = true
		}
		body, ok = b, true
	}

	var warnings []ModelWarning
	var tiers []string
	byKey := map[string]int{}
	for i, at := range res.Agents {
		tgt := res.Targets[at.TargetIdx]
		if strings.TrimRight(tgt.BaseURL, "/") != synthetic {
			continue
		}
		if !fetched {
			fetch()
		}
		if !ok || ids[tgt.Model] {
			continue
		}
		served := ""
		if i < len(rep.Agents) {
			served = rep.Agents[i].ServedModel
		}
		// Tier joins the key because the fix names the file the agent is in, and
		// the served model because the fix names it: agents on different targets
		// can be served different models for one id.
		k := tgt.Model + "\x00" + at.Source + "\x00" + served
		if idx, found := byKey[k]; found {
			warnings[idx].Agents = append(warnings[idx].Agents, at.Agent)
			continue
		}
		byKey[k] = len(warnings)
		w := ModelWarning{Agents: []string{at.Agent}, Model: tgt.Model, BaseURL: synthetic, ServedModel: served}
		for _, f := range mc.Families {
			if f.Matches(tgt.Model) {
				w.Family = f.Name
				break
			}
		}
		if w.Family != "" {
			pick, seen := picks[w.Family]
			if !seen {
				for _, f := range mc.Families {
					if f.Name == w.Family {
						if ids, _, err := quickstart.SelectFamilies(body, []quickstart.Family{f}); err == nil && len(ids) == 1 {
							pick = ids[0]
						}
					}
				}
				picks[w.Family] = pick
			}
			w.Pick = pick
		}
		warnings = append(warnings, w)
		tiers = append(tiers, at.Source)
	}
	// The message is built once every sharing agent has joined its warning.
	for i := range warnings {
		warnings[i].Message, warnings[i].Fix = modelWarningMessage(warnings[i], tiers[i])
	}
	rep.ModelWarnings = append(rep.ModelWarnings, warnings...)
}

// modelWarningMessage words one warning. The named replacement is the served
// model when the probe reported one (that is what the endpoint already runs),
// else the family's newest pick; with neither, the fix points at the list.
// It returns the whole message and its fix clause alone.
func modelWarningMessage(w ModelWarning, tier string) (message, fix string) {
	file, quickstartFix := "~/.config/atcr/registry.yaml", true
	switch {
	case tier == registry.SourceProject:
		// quickstart rewrites only the local user registry, so it cannot fix
		// an agent defined in the project overlay.
		file, quickstartFix = ".atcr/registry.yaml", false
	case registry.UserRegistryIsRemote():
		// The local file is not read under ATCR_REGISTRY_URL, and quickstart
		// would write only that file. The env var is named, not its URL, which
		// can carry a token.
		file, quickstartFix = "the shared registry ATCR_REGISTRY_URL serves", false
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: model `%s` is not in /models at %s", strings.Join(w.Agents, ", "), w.Model, w.BaseURL)
	named := ""
	switch {
	case w.ServedModel != "":
		named = w.ServedModel
		fmt.Fprintf(&b, "; served as `%s`", named)
	case w.Pick != "":
		named = w.Pick
		fmt.Fprintf(&b, "; newest %s on /models is `%s`", w.Family, named)
	}
	// Message keeps the raw values the human path always printed; fix feeds
	// the AXI help[] line an agent follows, so its provider-controlled values
	// are cleaned and capped. For clean ids the two clauses are the same bytes.
	b.WriteString(". Fix: " + fixClause(file, named, w.BaseURL, quickstartFix))
	return b.String(), fixClause(file, sanitizeAXIToken(named), sanitizeAXIToken(w.BaseURL), quickstartFix)
}

// fixClause words the fix: set the model line to named, or, with none, to an id
// listed at baseURL's /models; plus the quickstart rerun where it applies.
func fixClause(file, named, baseURL string, quickstartFix bool) string {
	var fix string
	if named == "" {
		fix = fmt.Sprintf("edit the `model:` line in %s to an id listed at %s/models", file, baseURL)
	} else {
		fix = fmt.Sprintf("edit the `model:` line in %s to `%s`", file, named)
	}
	if quickstartFix {
		fix += ", or rerun `atcr quickstart --force`"
	}
	return fix
}

// axiTokenMax caps one provider-controlled value in the AXI fix line, in runes.
const axiTokenMax = 128

// sanitizeAXIToken makes a provider-controlled value safe to embed in the AXI
// fix line: whitespace runs (newlines included) collapse to one space, control
// and format characters (escapes, bidi overrides, zero-width) and backticks
// (which could close the code span and fake a command) are dropped, and a value
// over axiTokenMax runes is cut with a trailing "…" so the cut is visible.
func sanitizeAXIToken(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case r == '`', unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > axiTokenMax {
		s = string(r[:axiTokenMax-1]) + "…"
	}
	return s
}
