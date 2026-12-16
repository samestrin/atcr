package quickstart

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/samestrin/atcr/internal/modelslug"
)

// modelEntry is the part of one OpenAI-compatible /models entry the family
// selection reads. AliasOf is Synthetic's routing marker; other providers omit
// it, which reads as "not an alias".
type modelEntry struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Description string   `json:"description"`
	Categories  []string `json:"categories"`
	Created     int64    `json:"created"`
	AliasOf     *string  `json:"alias_of"`
}

// SelectFamilies picks one model id per family from a /models response body.
// A family's eligible entries are those whose id starts with its prefix,
// contains none of its exclude substrings, carries no alias_of, and is not
// marked pre-release (a preview token as a whole word in the id, display_name
// or description, or a "beta" category). The newest by created wins, and a tie
// goes to the lexically greatest id, so the list order never matters.
//
// ids holds the picks in family order. missing names, in family order, each
// family with no eligible entry; it is never silently dropped. err is set when
// the body is not a /models list or a pick could not be written as a plain
// registry.yaml value, and then ids and missing are nil. The families come
// from the manifest, so nothing here is specific to one provider.
func SelectFamilies(body []byte, families []Family) (ids []string, missing []string, err error) {
	var resp struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, fmt.Errorf("parsing /models response: %w", err)
	}
	if len(resp.Data) == 0 || bytes.Equal(resp.Data, []byte("null")) {
		return nil, nil, fmt.Errorf("parsing /models response: no data list")
	}
	var entries []modelEntry
	if err := json.Unmarshal(resp.Data, &entries); err != nil {
		return nil, nil, fmt.Errorf("parsing /models response: %w", err)
	}

	for _, f := range families {
		var best *modelEntry
		for i := range entries {
			e := &entries[i]
			if !f.Matches(e.ID) || isAlias(e) || isPreRelease(e) {
				continue
			}
			if best == nil || e.Created > best.Created || (e.Created == best.Created && e.ID > best.ID) {
				best = e
			}
		}
		if best == nil {
			missing = append(missing, f.Name)
			continue
		}
		if err := checkModelID(best.ID); err != nil {
			return nil, nil, fmt.Errorf("family %q: newest id %q %w", f.Name, best.ID, err)
		}
		ids = append(ids, best.ID)
	}
	return ids, missing, nil
}

func isAlias(e *modelEntry) bool {
	return e.AliasOf != nil && *e.AliasOf != ""
}

// isPreRelease reports a beta category, or a preview token (the list
// modelslug.IsPreviewToken holds) as a whole word in the id, display_name or
// description. Whole words only: "Alphabet" and "betamax" are not marked.
func isPreRelease(e *modelEntry) bool {
	for _, c := range e.Categories {
		if strings.EqualFold(c, "beta") {
			return true
		}
	}
	for _, s := range []string{e.ID, e.DisplayName, e.Description} {
		words := strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		for _, w := range words {
			if modelslug.IsPreviewToken(w) {
				return true
			}
		}
	}
	return false
}
