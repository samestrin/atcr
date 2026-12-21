package cli

import (
	"errors"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/report"
)

// fieldsFlag resolves --fields (epic 165.1.1 T1) against valid, the columns of
// the row the command emits. Unset, it is the renderer's four-field default. It
// is a usage error (exit 2) unless the command emits standard AXI output: JSON
// always carries every field, and human and legacy pipe output have fixed
// shapes, so the flag is refused there rather than silently ignored.
func fieldsFlag(cmd *cobra.Command, valid []string, standardAXI bool) (report.Fields, error) {
	if !cmd.Flags().Changed("fields") {
		return report.Fields{}, nil
	}
	if !standardAXI {
		return report.Fields{}, usageError(errors.New("--fields applies only to standard AXI output, not human, JSON or legacy pipe output"))
	}
	spec, _ := cmd.Flags().GetString("fields")
	f, err := report.ParseFields(spec, valid)
	if err != nil {
		return report.Fields{}, usageError(err)
	}
	return f, nil
}

// fullFlag reads --full, which restores the cells AXI output cuts at 500
// characters. No other output cuts them that way, so off standard AXI it is a
// usage error (exit 2) rather than a flag that silently does nothing, as
// fieldsFlag refuses --fields. refusal is the command's own message. Call it
// after fieldsFlag, so a command that gets both flags off AXI names --fields.
func fullFlag(cmd *cobra.Command, standardAXI bool, refusal string) (bool, error) {
	full := boolFlag(cmd, "full")
	if full && !standardAXI {
		return false, usageError(errors.New(refusal))
	}
	return full, nil
}

// axiListColumns is the --fields contract of one AXI list (epic 165.1.1 fix
// AC5-E2, axi.md Principle 2): all is every column the rows carried before the
// default, in that order; defaults is the three-or-four-field default; extra
// are selectable columns all does not emit, such as a file:line composite.
type axiListColumns struct {
	all, defaults, extra []string
}

// valid is every name --fields accepts for the list.
func (c axiListColumns) valid() []string {
	return append(slices.Clone(c.all), c.extra...)
}

// addFlag registers --fields on cmd.
func (c axiListColumns) addFlag(cmd *cobra.Command) {
	cmd.Flags().String("fields", "", "with axi output, the comma-separated item columns to emit, in your order (default "+
		strings.Join(c.defaults, ",")+"); "+report.FieldsAllKeyword+" restores every column")
}

// names resolves --fields to the columns each row emits, refusing the flag off
// the standard AXI path as fieldsFlag does.
func (c axiListColumns) names(cmd *cobra.Command, standardAXI bool) ([]string, error) {
	f, err := fieldsFlag(cmd, c.valid(), standardAXI)
	if err != nil {
		return nil, err
	}
	return f.Select(c.defaults, c.all, c.valid())
}

// projectAXIItems returns items with each row cut to names, in that order.
// Every row must carry every name (the renderer builds each row from valid).
func projectAXIItems(items []toon.Object, names []string) []toon.Object {
	out := make([]toon.Object, len(items))
	for i, it := range items {
		out[i] = toon.NewObject(report.Project(it.Fields, names)...)
	}
	return out
}
