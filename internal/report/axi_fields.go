package report

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	goaxi "github.com/samestrin/go-axi"
	toon "github.com/toon-format/toon-go"
)

// Field selection for the AXI rows (epic 165.1.1 T1, owner decision 2026-11-27,
// EST-9320 Q3; axi.md Principle 2). A row carries four default fields; --fields
// names any existing fields in the caller's order, or `all` for every column
// the renderer emitted before the default existed. Only the AXI encoding is
// projected: the JSON contract keeps every field.

// FieldsAllKeyword is the --fields value that restores every column.
const FieldsAllKeyword = "all"

// FindingsFieldsDefault is the default findings row.
var FindingsFieldsDefault = []string{"id", "severity", "file:line", "problem"}

// ReviewSummaryFieldsDefault is the default review_summary row.
var ReviewSummaryFieldsDefault = []string{"id", "dir", "agents_succeeded", "findings_total"}

// FindingsFields is every findings column, in the order `all` emits them: the
// nine base columns, id, then the optional signal columns.
var FindingsFields = []string{
	"severity", "file:line", "problem", "fix", "category", "est_minutes", "evidence", "reviewers", "confidence", "id",
	"disagreement",
	"verification.verdict", "verification.skeptic", "verification.notes", "verification.challenge_survived",
	"evidence_exec.command", "evidence_exec.exit_code", "evidence_exec.output_excerpt",
	"fix_warning", "fix_review",
}

// ReviewSummaryFields is every review_summary column: the base columns, then
// the coverage columns.
var ReviewSummaryFields = append(append([]string(nil), reviewSummaryAXIHeader...), reviewSummaryCoverageHeader...)

// Fields is a --fields selection. The zero value selects the renderer's
// four-field default; AllFields selects every column.
type Fields struct {
	names []string
	all   bool
}

// AllFields selects every column, as the renderers emitted them before the
// four-field default.
var AllFields = Fields{all: true}

// UnknownFieldError is a --fields name that is not a column of the row. Field
// is sanitized; Valid lists every name the row accepts.
type UnknownFieldError struct {
	Field string
	Valid []string
}

func (e *UnknownFieldError) Error() string {
	return fmt.Sprintf("unknown field %q in --fields: valid fields are %s, or %s for every column",
		e.Field, strings.Join(e.Valid, ", "), FieldsAllKeyword)
}

// ParseFields parses a comma-separated --fields value against valid. Names are
// trimmed; an empty list, an empty entry, a duplicate, or `all` beside other
// names is an error, and a name not in valid is an *UnknownFieldError.
func ParseFields(spec string, valid []string) (Fields, error) {
	parts := strings.Split(spec, ",")
	if len(parts) == 1 && strings.TrimSpace(parts[0]) == FieldsAllKeyword {
		return AllFields, nil
	}
	names := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		switch {
		case name == "":
			return Fields{}, errors.New("empty field in --fields: give a comma-separated list of field names")
		case name == FieldsAllKeyword:
			return Fields{}, errors.New("--fields " + FieldsAllKeyword + " cannot be combined with other fields")
		case !slices.Contains(valid, name):
			return Fields{}, &UnknownFieldError{Field: goaxi.SanitizeString(name), Valid: slices.Clone(valid)}
		case seen[name]:
			return Fields{}, fmt.Errorf("duplicate field %q in --fields", name)
		}
		seen[name] = true
		names = append(names, name)
	}
	return Fields{names: names}, nil
}

// resolve returns the names f selects: defaults for the zero value, nil for
// AllFields (the caller keeps its full row). A name outside valid is an
// *UnknownFieldError, so a selection parsed for another row is refused rather
// than rendered with missing cells.
func (f Fields) resolve(defaults, valid []string) ([]string, error) {
	if f.all {
		return nil, nil
	}
	if f.names == nil {
		return defaults, nil
	}
	for _, n := range f.names {
		if !slices.Contains(valid, n) {
			return nil, &UnknownFieldError{Field: n, Valid: slices.Clone(valid)}
		}
	}
	return f.names, nil
}

// Select returns the columns f selects for one row kind (epic 165.1.1 T2):
// defaults for the zero value, all for AllFields, the caller's names otherwise.
// A name outside valid is an *UnknownFieldError.
func (f Fields) Select(defaults, all, valid []string) ([]string, error) {
	names, err := f.resolve(defaults, valid)
	if err != nil {
		return nil, err
	}
	if names == nil {
		return all, nil
	}
	return names, nil
}

// Scope returns the part of f that selects the rows under key, in a payload
// with more than one row kind: the names written key.<name>, with the prefix
// removed. A selection that names none of them is the zero value, so those
// rows keep their default; AllFields stays AllFields.
func (f Fields) Scope(key string) Fields {
	if f.all {
		return f
	}
	var names []string
	for _, n := range f.names {
		if rest, ok := strings.CutPrefix(n, key+"."); ok {
			names = append(names, rest)
		}
	}
	return Fields{names: names}
}

// Unscoped returns the part of f that selects the primary rows: the names
// written under none of keys' prefixes. Like Scope, a selection that names
// none of them is the zero value.
func (f Fields) Unscoped(keys ...string) Fields {
	if f.all {
		return f
	}
	var names []string
	for _, n := range f.names {
		if !slices.ContainsFunc(keys, func(k string) bool { return strings.HasPrefix(n, k+".") }) {
			names = append(names, n)
		}
	}
	return Fields{names: names}
}

// Project returns the fields of row named by names, in that order. Every name
// must be a key of row (Select checked it against the row's valid list).
func Project(row []toon.Field, names []string) []toon.Field {
	return project(row, names)
}

// project returns the fields of row named by names, in that order. Every name
// must be a key of row (resolve checked it against the same valid list).
func project(row []toon.Field, names []string) []toon.Field {
	byKey := make(map[string]any, len(row))
	for _, fl := range row {
		byKey[fl.Key] = fl.Value
	}
	out := make([]toon.Field, len(names))
	for i, n := range names {
		out[i] = toon.Field{Key: n, Value: byKey[n]}
	}
	return out
}
