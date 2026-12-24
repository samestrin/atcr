package cli

import (
	"fmt"

	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/localdebt"
)

func newDebtCompactCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "compact",
		Short: "Compact the public, .atcr/-scoped local TD store (drop superseded records)",
		Long: "atcr debt compact reads the public local technical-debt store (.atcr/debt/)\n" +
			"and folds it by id, dropping superseded records atomically so that\n" +
			"on-disk store size tracks live findings, not total history.\n\n" +
			"It folds month shards only. Event files (items/, the opt-in event\n" +
			"layout) are never rewritten or removed, so on an event-only store it\n" +
			"is a no-op.\n\n" +
			"A store holding a committed conversion is finished first; if that\n" +
			"conversion cannot be finished, compact exits with its error and\n" +
			"rewrites nothing. Run `atcr debt convert` to finish it.\n\n" +
			"It is the only irreversible subcommand in the namespace; run it with\n" +
			"--dry-run first to see what a real run would drop.",
		Args: usageArgs(cobra.NoArgs),
		RunE: runDebtCompact,
	}
	addDebtStoreFlag(cmd)
	cmd.Flags().Bool("dry-run", false, "report what would be dropped without rewriting the store")
	// AXI-capable (epic 165.2.1 T4): the agent path prints the compaction's
	// counts as TOON; the human sentences are unchanged.
	return markAXIDefault(cmd)
}

func runDebtCompact(cmd *cobra.Command, _ []string) error {
	dir, err := debtStoreDir(cmd)
	if err != nil {
		return err
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")

	opts := localdebt.ReadOpts{Writer: cmd.ErrOrStderr()}
	compact := localdebt.Compact
	if dryRun {
		compact = localdebt.CompactPlan
	}
	res, err := compact(dir, opts)
	if err != nil {
		return fmt.Errorf("compact: %w", err)
	}
	if axiFromContext(cmd.Context()) {
		return writeDebtCompactAXI(cmd, res, dryRun)
	}

	// The three no-op shapes are distinguished by the two counts, not by
	// StoreFound: it now answers only "is there a store here", so "no store" can no
	// longer be printed over records that exist (localdebt.CompactResult).
	if !res.StoreFound {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No local TD store to compact.")
		return nil
	}
	if res.RecordsBefore == 0 {
		// Records written by a newer atcr are kept verbatim rather than folded or
		// dropped. Say so, or the store looks stubbornly larger than the fold counts
		// imply and the natural next step is to go delete something.
		if res.Preserved > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"Nothing to compact: all %d record(s) were written by a newer atcr version and were left untouched. Upgrade to fold them.\n",
				res.Preserved)
			return nil
		}
		// A store whose shards hold nothing this binary can read at all: not "no
		// store", and not a fold either.
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Nothing to compact: the store holds no readable records.")
		return nil
	}
	// An event-only store (Epic 92 event layout) has nothing compaction may touch:
	// each event file is written once and kept as the item's history. Say why the
	// run did nothing, or it reads as a store with nothing superseded. The wording
	// is owed only when Preserved == 0: preserved shard lines are excluded from
	// RecordsBefore, so with any of them on disk the store is NOT all event files,
	// and the none-superseded branch below reports both halves instead.
	if res.EventRecords == res.RecordsBefore && res.Preserved == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"Nothing to compact: all %d record(s) are event files (items/), which compaction never rewrites or removes; each event is kept as history.\n",
			res.EventRecords)
		reportPreservedRecords(cmd, res)
		return nil
	}
	// Nothing superseded is a no-op too, in both modes, unless the rewrite drops
	// malformed lines: that is a change, reported below. "Compacted N records into
	// N (0 superseded dropped)" reads as a mutation that did not occur — and in the
	// real-run case the rewrite it announces is one the user has no reason to want.
	if res.Dropped == 0 && res.Malformed == 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"Nothing to compact: %d record(s), none superseded.\n", res.RecordsBefore)
		reportPreservedRecords(cmd, res)
		reportEventRecords(cmd, res)
		return nil
	}

	verb := "Compacted"
	if dryRun {
		verb = "Would compact"
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s %d records into %d (%d superseded dropped).\n",
		verb, res.RecordsBefore, res.RecordsAfter, res.Dropped)
	reportMalformedLines(cmd, res, dryRun)
	if dryRun {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Dry run: the store was not modified.")
	}
	reportPreservedRecords(cmd, res)
	reportEventRecords(cmd, res)
	return nil
}

// writeDebtCompactAXI is the agent-path result: every CompactResult counter,
// zeros included, so each of the human no-op sentences is readable from the
// counts alone (no store is store_found: false; an event-only store is
// event_records equal to records_before). The malformed lines' warnings went to
// stderr as they were read.
func writeDebtCompactAXI(cmd *cobra.Command, res localdebt.CompactResult, dryRun bool) error {
	summary := []toon.Field{
		{Key: "store_found", Value: res.StoreFound},
		{Key: "records_before", Value: res.RecordsBefore},
		{Key: "records_after", Value: res.RecordsAfter},
		{Key: "dropped", Value: res.Dropped},
		{Key: "preserved", Value: res.Preserved},
		{Key: "event_records", Value: res.EventRecords},
		{Key: "malformed", Value: res.Malformed},
	}
	if dryRun {
		summary = append(summary, toon.Field{Key: "dry_run", Value: true})
	}
	return writeDebtMaintResult(cmd, debtDryRunKey(dryRun, suggestDebtCompact, suggestDebtCompactDryRun),
		axiResult{Summary: summary})
}

// reportMalformedLines names the unreadable lines the rewrite drops, so a fold
// that removes data is never reported as "nothing superseded" (EST-8260).
func reportMalformedLines(cmd *cobra.Command, res localdebt.CompactResult, dryRun bool) {
	if res.Malformed == 0 {
		return
	}
	verb := "Removed"
	if dryRun {
		verb = "Would remove"
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"%s %d malformed line(s) that could not be read as records (see the warnings above).\n",
		verb, res.Malformed)
}

// reportEventRecords explains, on a store holding both layouts, that the counts
// include event files compaction left as they were: it folds month shards only.
func reportEventRecords(cmd *cobra.Command, res localdebt.CompactResult) {
	if res.EventRecords == 0 {
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Left %d record(s) in event files untouched (items/); compaction folds month shards only.\n",
		res.EventRecords)
}

// reportPreservedRecords explains any forward-incompatible lines carried through
// untouched, so the store's on-disk size not matching the fold counts reads as
// the documented preservation contract rather than a failed compaction.
func reportPreservedRecords(cmd *cobra.Command, res localdebt.CompactResult) {
	if res.Preserved == 0 {
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Kept %d record(s) written by a newer atcr version untouched; upgrade to fold them.\n",
		res.Preserved)
}
