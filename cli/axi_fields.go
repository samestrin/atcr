package cli

import (
	"errors"

	"github.com/spf13/cobra"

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
