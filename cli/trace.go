package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	goaxi "github.com/samestrin/go-axi"
	"github.com/spf13/cobra"
	toon "github.com/toon-format/toon-go"

	"github.com/samestrin/atcr/internal/calltrace"
	"github.com/samestrin/atcr/internal/report"
)

// The columns --fields selects from: unscoped names are the agents columns, the
// others are written stages.<column> and checks.<column>. They are the JSON keys
// of the calltrace rows, in the same order.
var (
	traceMetricFields = []string{"calls", "prompt_tokens", "completion_tokens", "cost_usd", "total_duration_ms", "longest_duration_ms", "retried_calls", "errored_calls"}

	traceAgentFieldsAll     = append([]string{"agent"}, traceMetricFields...)
	traceAgentFieldsDefault = []string{"agent", "calls", "prompt_tokens", "completion_tokens"}
	traceStageFieldsAll     = append([]string{"agent", "stage"}, traceMetricFields...)
	traceStageFieldsDefault = []string{"agent", "stage", "calls", "total_duration_ms"}
	traceCheckFieldsAll     = []string{"type", "seqs", "occurrences", "agent", "stage", "model", "attempts", "finish_reason", "error", "prompt_sha256", "wasted_prompt_tokens"}
	traceCheckFieldsDefault = []string{"type", "seqs", "occurrences", "wasted_prompt_tokens"}

	traceFieldsValid = slices.Concat(traceAgentFieldsAll, scopedFields("stages", traceStageFieldsAll), scopedFields("checks", traceCheckFieldsAll))
)

// newTraceCmd builds `atcr trace [review-id]`: what a review's model calls cost,
// per agent and per stage, and which of them deserve a look. It reads the
// calls.jsonl in the review folder and nothing else, and makes no network call.
func newTraceCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "trace [review-id]",
		Short: "Total a review's logged model calls per agent and stage, and list the truncated, failed, retried and duplicate ones",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE:  runTrace,
	}
	cmd.Flags().Bool("json", false, "emit the totals, agents, stages and checks as JSON")
	cmd.Flags().Bool("axi", false, "emit the totals, agents, stages and checks as a token-dense TOON payload for agent consumption")
	cmd.Flags().String("fields", "", "with axi output, the comma-separated agents columns to emit, in your order (default "+strings.Join(traceAgentFieldsDefault, ",")+
		"); name the stages columns stages.<column> (default "+strings.Join(traceStageFieldsDefault, ",")+
		") and the checks columns checks.<column> (default "+strings.Join(traceCheckFieldsDefault, ",")+"); "+report.FieldsAllKeyword+" restores every column")
	// Registered and rejected for the reason status gives.
	cmd.Flags().Bool("legacy-pipe", false, "not supported by this command; rejected")
	_ = cmd.Flags().MarkHidden("legacy-pipe")
	cmd.Annotations = map[string]string{noLegacyPipeAnnotation: "true"}
	return cmd
}

func runTrace(cmd *cobra.Command, args []string) error {
	if boolFlag(cmd, "legacy-pipe") {
		return usageError(errors.New("--legacy-pipe is not supported by trace; --axi emits standard TOON"))
	}
	axi := axiFromContext(cmd.Context())
	fields, err := fieldsFlag(cmd, traceFieldsValid, axi)
	if err != nil {
		return err
	}
	cols, err := resolveTraceColumns(fields)
	if err != nil {
		return err
	}

	arg := ""
	if len(args) == 1 {
		arg = args[0]
	}
	// anchorDir and not resolveReviewDir: a review with no sources/ can still
	// have made calls.
	dir, err := anchorDir(arg)
	if err != nil {
		return usageError(err)
	}
	// The folder's own name, also for a path such as ".".
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	id := filepath.Base(dir)
	if fi, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) || (err == nil && !fi.IsDir()) {
		return usageError(fmt.Errorf("review not found: %s", id))
	}
	trace, err := calltrace.Read(dir, id)
	if err != nil {
		return fmt.Errorf("reading the call log: %w", err)
	}

	out, steps := cmd.OutOrStdout(), traceSteps(trace)
	if axi {
		return writeAXIHelp(out, traceAXIPayload(trace, cols), steps)
	}
	if boolFlag(cmd, "json") {
		err = writeJSON(out, trace)
	} else {
		err = renderTrace(out, trace)
	}
	if err != nil {
		return err
	}
	writeNextCommands(cmd, steps)
	return nil
}

// traceSteps is what to do about a trace, each line a command and why: one per
// kind of check it holds, one for a partial log, and how to get a log when it
// holds no calls.
func traceSteps(t calltrace.Trace) []string {
	var steps []string
	for _, r := range []struct{ check, step string }{
		{calltrace.CheckTruncated, "atcr review --max-tokens <n>  # truncated: the answer reached its output cap; raise it here or as the agent's max_tokens"},
		{calltrace.CheckError, "atcr doctor  # error: check each agent's provider, key and model"},
		{calltrace.CheckRetried, "atcr review --max-parallel <n>  # retried: fewer calls at once, if the provider is rate limiting"},
		{calltrace.CheckDuplicate, "atcr verify " + idPlaceholder + "  # duplicate: one agent was sent the same prompt again; without --reverify, verify skips findings that have a verdict"},
	} {
		if slices.ContainsFunc(t.Checks, func(c calltrace.Check) bool { return c.Type == r.check }) {
			steps = append(steps, r.step)
		}
	}
	switch {
	case t.SkippedLines > 0:
		steps = append(steps, fmt.Sprintf("atcr review  # partial log: %s of %s could not be read, as when a run is killed, and the totals leave that out; a new review writes a whole log",
			countOf(t.SkippedLines, "line"), calltrace.FileName))
	case t.Calls == 0:
		steps = append(steps, "atcr review  # no calls logged: a review writes "+calltrace.FileName+" unless --log-calls or log_calls in the config is off")
	}
	return steps
}

// traceColumns is the columns each of the AXI payload's arrays projects onto.
type traceColumns struct {
	agents, stages, checks []string
}

func resolveTraceColumns(fields report.Fields) (traceColumns, error) {
	agents, err := fields.Unscoped("stages", "checks").Select(traceAgentFieldsDefault, traceAgentFieldsAll, traceAgentFieldsAll)
	if err != nil {
		return traceColumns{}, err
	}
	stages, err := fields.Scope("stages").Select(traceStageFieldsDefault, traceStageFieldsAll, traceStageFieldsAll)
	if err != nil {
		return traceColumns{}, err
	}
	checks, err := fields.Scope("checks").Select(traceCheckFieldsDefault, traceCheckFieldsAll, traceCheckFieldsAll)
	if err != nil {
		return traceColumns{}, err
	}
	return traceColumns{agents: agents, stages: stages, checks: checks}, nil
}

// traceAXIPayload is the JSON document as TOON, its rows projected onto cols. A
// check's seqs are one comma-joined cell, since a table cell cannot hold a list.
func traceAXIPayload(t calltrace.Trace, cols traceColumns) toon.Object {
	agents := make([]toon.Object, 0, len(t.Agents))
	for _, a := range t.Agents {
		row := append([]toon.Field{{Key: "agent", Value: goaxi.SanitizeString(a.Agent)}}, traceMetricCells(a.Metrics)...)
		agents = append(agents, toon.NewObject(report.Project(row, cols.agents)...))
	}
	stages := make([]toon.Object, 0, len(t.Stages))
	for _, s := range t.Stages {
		row := append([]toon.Field{
			{Key: "agent", Value: goaxi.SanitizeString(s.Agent)},
			{Key: "stage", Value: goaxi.SanitizeString(s.Stage)},
		}, traceMetricCells(s.Metrics)...)
		stages = append(stages, toon.NewObject(report.Project(row, cols.stages)...))
	}
	checks := make([]toon.Object, 0, len(t.Checks))
	for _, c := range t.Checks {
		checks = append(checks, toon.NewObject(report.Project([]toon.Field{
			{Key: "type", Value: c.Type},
			{Key: "seqs", Value: joinSeqs(c.Seqs)},
			{Key: "occurrences", Value: c.Occurrences},
			{Key: "agent", Value: goaxi.SanitizeString(c.Agent)},
			{Key: "stage", Value: goaxi.SanitizeString(c.Stage)},
			{Key: "model", Value: goaxi.SanitizeString(c.Model)},
			{Key: "attempts", Value: c.Attempts},
			{Key: "finish_reason", Value: goaxi.SanitizeString(c.FinishReason)},
			{Key: "error", Value: goaxi.SanitizeString(c.Error)},
			{Key: "prompt_sha256", Value: goaxi.SanitizeString(c.PromptSHA256)},
			{Key: "wasted_prompt_tokens", Value: c.WastedPromptTokens},
		}, cols.checks)...))
	}

	doc := []toon.Field{
		{Key: "review_id", Value: goaxi.SanitizeString(t.ReviewID)},
		{Key: "run_id", Value: goaxi.SanitizeString(t.RunID)},
	}
	doc = append(doc, traceMetricCells(t.Metrics)...)
	return toon.NewObject(append(doc,
		toon.Field{Key: "skipped_lines", Value: t.SkippedLines},
		toon.Field{Key: "agents", Value: agents},
		toon.Field{Key: "stages", Value: stages},
		toon.Field{Key: "checks", Value: checks},
	)...)
}

func traceMetricCells(m calltrace.Metrics) []toon.Field {
	return []toon.Field{
		{Key: "calls", Value: m.Calls},
		{Key: "prompt_tokens", Value: m.PromptTokens},
		{Key: "completion_tokens", Value: m.CompletionTokens},
		{Key: "cost_usd", Value: m.CostUSD},
		{Key: "total_duration_ms", Value: m.TotalDurationMS},
		{Key: "longest_duration_ms", Value: m.LongestDurationMS},
		{Key: "retried_calls", Value: m.RetriedCalls},
		{Key: "errored_calls", Value: m.ErroredCalls},
	}
}

func joinSeqs(seqs []int64) string {
	parts := make([]string, len(seqs))
	for i, s := range seqs {
		parts[i] = strconv.FormatInt(s, 10)
	}
	return strings.Join(parts, ",")
}

// renderTrace prints t for a person: the totals, then a table per array that has
// rows.
func renderTrace(w io.Writer, t calltrace.Trace) error {
	var b bytes.Buffer
	if t.Calls == 0 {
		_, _ = fmt.Fprintf(&b, "Review %s: no calls logged\n", cell(t.ReviewID))
	} else {
		_, _ = fmt.Fprintf(&b, "Review %s: %s, %d prompt + %d completion tokens, $%.4f\n",
			cell(t.ReviewID), countOf(t.Calls, "call"), t.PromptTokens, t.CompletionTokens, t.CostUSD)
		_, _ = fmt.Fprintf(&b, "Time in calls %s, longest %s; %d retried, %d errored\n",
			traceSeconds(t.TotalDurationMS), traceSeconds(t.LongestDurationMS), t.RetriedCalls, t.ErroredCalls)
	}
	if t.SkippedLines > 0 {
		_, _ = fmt.Fprintf(&b, "%s skipped\n", countOf(t.SkippedLines, "unreadable line"))
	}

	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	const metrics = "CALLS\tPROMPT\tCOMPLETION\tCOST\tTIME\tLONGEST\tRETRIED\tERRORED"
	if len(t.Agents) > 0 {
		_, _ = fmt.Fprintln(tw, "\nAGENT\t"+metrics)
		for _, a := range t.Agents {
			_, _ = fmt.Fprintf(tw, "%s\t%s\n", cell(a.Agent), traceMetricRow(a.Metrics))
		}
	}
	if len(t.Stages) > 0 {
		_, _ = fmt.Fprintln(tw, "\nAGENT\tSTAGE\t"+metrics)
		for _, s := range t.Stages {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", cell(s.Agent), cell(s.Stage), traceMetricRow(s.Metrics))
		}
	}
	if len(t.Checks) > 0 {
		_, _ = fmt.Fprintln(tw, "\nCHECK\tSEQS\tAGENT\tSTAGE\tMODEL\tDETAIL")
		for _, c := range t.Checks {
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
				c.Type, joinSeqs(c.Seqs), cell(c.Agent), cell(c.Stage), cell(c.Model), cell(traceCheckDetail(c)))
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := w.Write(b.Bytes())
	return err
}

func traceMetricRow(m calltrace.Metrics) string {
	return fmt.Sprintf("%d\t%d\t%d\t$%.4f\t%s\t%s\t%d\t%d", m.Calls, m.PromptTokens, m.CompletionTokens, m.CostUSD,
		traceSeconds(m.TotalDurationMS), traceSeconds(m.LongestDurationMS), m.RetriedCalls, m.ErroredCalls)
}

// countOf is n and noun, with an s unless n is 1.
func countOf(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func traceSeconds(ms int64) string { return fmt.Sprintf("%.1fs", float64(ms)/1000) }

// traceCheckDetail is the part of c its type is about.
func traceCheckDetail(c calltrace.Check) string {
	switch c.Type {
	case calltrace.CheckTruncated:
		return "finish reason " + c.FinishReason
	case calltrace.CheckError:
		return c.Error
	case calltrace.CheckRetried:
		return fmt.Sprintf("%d attempts", c.Attempts)
	default:
		return fmt.Sprintf("%d prompt tokens sent again", c.WastedPromptTokens)
	}
}
