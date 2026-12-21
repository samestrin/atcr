package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/report"
)

// --fields on the report and review renderers (epic 165.1.1 T1, owner decision
// 2026-11-27, EST-9320 Q3).

// TestReportFields_Default pins the four-field findings default at the command.
func TestReportFields_Default(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "r")
	require.Equal(t, 0, code)
	assert.Equal(t, `findings[1]{id,severity,"file:line",problem}:`, firstLine(out))
	assert.True(t, strings.HasSuffix(out, wantReportHelp), "the help[] block still follows")
}

// TestReportFields_CallerOrder pins that --fields emits the columns in the
// caller's order.
func TestReportFields_CallerOrder(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "--fields", "reviewers,problem,est_minutes", "r")
	require.Equal(t, 0, code)
	assert.Equal(t, `findings[1]{reviewers,problem,est_minutes}:`, firstLine(out))
	assert.Contains(t, out, `"greta,host",boom,10`)
}

// TestReportFields_AllRestoresFullColumns pins the full restore: --fields all is
// byte-identical to the shared renderer's AllFields payload.
func TestReportFields_AllRestoresFullColumns(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	code, out, _ := execCmdSplit(t, "report", "--format", "axi", "--fields", "all", "r")
	require.Equal(t, 0, code)
	var fs []reconcile.JSONFinding
	require.NoError(t, json.Unmarshal([]byte(oneFinding), &fs))
	var want bytes.Buffer
	require.NoError(t, report.RenderAXIPaginated(&want, fs, report.AXIMaxLinesDefault, report.AllFields))
	assert.Equal(t, want.String()+wantReportHelp, out)
	assert.Equal(t, `findings[1]{severity,"file:line",problem,fix,category,est_minutes,evidence,reviewers,confidence,id}:`, firstLine(out))
}

// TestReportFields_UnknownFieldIsStructuredError pins the unknown-field error:
// exit 2, and in AXI mode an error document on stdout whose message names
// every valid field.
func TestReportFields_UnknownFieldIsStructuredError(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	code, out, errOut := mainPiped(t, "report", "--format", "axi", "--fields", "id,sevrity", "r")
	require.Equal(t, exitUsage, code)
	msg, _ := errorDoc(t, out, exitUsage)["message"].(string)
	assert.Contains(t, msg, "sevrity")
	for _, f := range report.FindingsFields {
		assert.Contains(t, msg, f, "the error names valid field %q", f)
	}
	assert.Empty(t, errOut)
}

// TestReportFields_RefusedOutsideStandardAXI pins that --fields never half
// applies: JSON, markdown and the legacy pipe encoder refuse it.
func TestReportFields_RefusedOutsideStandardAXI(t *testing.T) {
	for _, args := range [][]string{
		{"--format", "json"},
		{"--json"},
		{"--format", "md"},
		{"--format", "pipe"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			isolate(t)
			fixtureReconciled(t, "r", oneFinding)
			full := append(append([]string{"report"}, args...), "--fields", "id", "r")
			code, out := execCmdCapture(t, full...)
			require.Equal(t, exitUsage, code, out)
			assert.Contains(t, out, "--fields")
		})
	}
}

// TestReportFields_JSONUnchanged pins that --format json still carries every
// field: the four-field default is an AXI projection only.
func TestReportFields_JSONUnchanged(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	code, out, _ := execCmdSplit(t, "report", "--format", "json", "r")
	require.Equal(t, 0, code)
	var fs []reconcile.JSONFinding
	require.NoError(t, json.Unmarshal([]byte(oneFinding), &fs))
	var want bytes.Buffer
	require.NoError(t, report.Render(&want, fs, report.FormatJSON))
	assert.Equal(t, want.String(), out)
	for _, k := range []string{`"fix"`, `"category"`, `"est_minutes"`, `"evidence"`, `"reviewers"`, `"confidence"`} {
		assert.Contains(t, out, k)
	}
}

// TestReviewFields_SummaryDefaultAndOrder pins the review_summary default and
// --fields order and full restore on a real review run.
func TestReviewFields_SummaryDefaultAndOrder(t *testing.T) {
	for _, tc := range []struct {
		fields []string
		header string
	}{
		{nil, "review_summary[1]{id,dir,agents_succeeded,findings_total}:"},
		{[]string{"--fields", "findings_total,id"}, "review_summary[1]{findings_total,id}:"},
		{[]string{"--fields", "all"}, "review_summary[1]{id,dir,agents_succeeded,agents_total,agents_failed,agents_timed_out,api_calls,findings_total,findings_critical,findings_high,findings_medium,findings_low}:"},
	} {
		t.Run(strings.Join(tc.fields, " "), func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, "secret")
			initGitRepoWithChange(t)
			srv := liveMockProvider(t)
			liveReviewConfig(t, srv.URL, "bruce")
			args := append([]string{"review", "--axi", "--base", "HEAD^"}, tc.fields...)
			code, stdout, _ := execCmdSplit(t, args...)
			require.Equal(t, 0, code)
			assert.Equal(t, tc.header, firstLine(stdout))
		})
	}
}

// TestReviewFields_RejectedBeforeTheReview pins that a bad --fields fails up
// front (exit 2) without running a review: an unknown name, a findings column
// on the summary, and --fields outside standard AXI.
func TestReviewFields_RejectedBeforeTheReview(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--axi", "--fields", "bogus"}, "findings_low"},
		{[]string{"--axi", "--fields", "problem"}, "agents_succeeded"},
		{[]string{"--axi", "--fields", "id,,dir"}, "empty field"},
		{[]string{"--human", "--fields", "id"}, "--fields"},
		{[]string{"--axi", "--legacy-pipe", "--fields", "id"}, "--fields"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			isolate(t)
			t.Setenv(testReviewKeyEnv, "secret")
			initGitRepoWithChange(t)
			srv := liveMockProvider(t)
			liveReviewConfig(t, srv.URL, "bruce")
			args := append([]string{"review", "--base", "HEAD^"}, tc.args...)
			code, out := execCmdCapture(t, args...)
			require.Equal(t, exitUsage, code, out)
			assert.Contains(t, out, tc.want)
			assert.NotContains(t, out, "review_summary[1]", "no review ran")
		})
	}
}

// TestFieldsThenFullRefusedOffAXI pins one validation order for the four
// commands that take both flags (epic 180 T2): off standard AXI, --fields and
// --full each exit 2 with the command's own message, and with both the
// --fields refusal wins because each command calls fieldsFlag before fullFlag.
func TestFieldsThenFullRefusedOffAXI(t *testing.T) {
	isolate(t)
	fixtureReconciled(t, "r", oneFinding)
	dir := longDebtStore(t)
	const fieldsMsg = "--fields applies only to standard AXI output, not human, JSON or legacy pipe output"
	for _, tc := range []struct {
		name    string
		args    []string
		fullMsg string
	}{
		{"debt filter", []string{"debt", "filter", "--dir", dir, "--json"}, "--full applies only to axi output, not JSON output"},
		{"debt group", []string{"debt", "group", "--dir", dir, "--json"}, "--full applies only to axi output, not JSON output"},
		{"debt clean", []string{"debt", "clean", "--dir", dir, "--json"}, "--full applies only to axi output, not JSON output"},
		{"report", []string{"report", "--format", "json", "r"}, "--full applies only to standard AXI output, not human, JSON or legacy pipe output"},
	} {
		for _, extra := range []struct {
			flags []string
			want  string
		}{
			{[]string{"--fields", "id"}, fieldsMsg},
			{[]string{"--full"}, tc.fullMsg},
			{[]string{"--full", "--fields", "id"}, fieldsMsg},
		} {
			args := append(slices.Clone(tc.args), extra.flags...)
			t.Run(tc.name+" "+strings.Join(extra.flags, " "), func(t *testing.T) {
				root := NewRootCmd()
				root.SetArgs(args)
				root.SetOut(io.Discard)
				root.SetErr(io.Discard)
				err := root.ExecuteContext(context.Background())
				assert.Equal(t, exitUsage, exitCode(err))
				assert.EqualError(t, err, extra.want)
			})
		}
	}
}
