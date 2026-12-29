package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calltrace"
)

const traceMetricHeader = "calls,prompt_tokens,completion_tokens,cost_usd,total_duration_ms,longest_duration_ms,retried_calls,errored_calls"

func traceAXI(t *testing.T, args ...string) string {
	t.Helper()
	code, stdout, stderr := execCmdSplit(t, append([]string{"trace", "--axi"}, args...)...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Empty(t, stderr, "help[] is in the document")
	return stdout
}

// traceHeaders returns the {columns} of each tabular array in out.
func traceHeaders(t *testing.T, out string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		name, rest, ok := strings.Cut(l, "[")
		if _, cols, found := strings.Cut(rest, "{"); ok && found && !strings.HasPrefix(l, " ") {
			got[name] = strings.TrimSuffix(cols, "}:")
		}
	}
	return got
}

func TestTraceAXI_Goldens(t *testing.T) {
	repo, err := os.Getwd()
	require.NoError(t, err)
	for _, state := range traceStates {
		t.Run(state, func(t *testing.T) {
			t.Chdir(repo)
			traceFixture(t, state)
			out := traceAXI(t, state)
			assertTraceGolden(t, repo, state+".golden.toon", out)

			doc := decodeAXI(t, out)
			assert.Equal(t, state, doc["review_id"])
			for _, key := range []string{"agents", "stages", "checks"} {
				assert.IsType(t, []any{}, doc[key], "%s is an array even when empty", key)
			}
		})
	}
}

// TestTraceAXI_DefaultMode: piped output is the TOON document, a terminal gets
// the tables, and --human beats the pipe.
func TestTraceAXI_DefaultMode(t *testing.T) {
	traceFixture(t, "populated")
	want := traceAXI(t, "populated")
	_, piped, _ := execPiped(t, "trace", "populated")
	assert.Equal(t, want, piped)
	_, human, _ := execPiped(t, "trace", "populated", "--human")
	assert.True(t, strings.HasPrefix(human, "Review populated: "), human)
	fakeTTY(t)
	_, tty, _ := execPiped(t, "trace", "populated")
	assert.Equal(t, human, tty)
}

// TestTraceAXI_Help: one remedy per kind of check that is present, and none on a
// clean log.
func TestTraceAXI_Help(t *testing.T) {
	traceFixture(t, "populated")
	lines := helpLines(t, decodeAXI(t, traceAXI(t, "populated")))
	require.Len(t, lines, 4)
	for i, want := range []string{"--max-tokens", "atcr doctor", "--max-parallel", "--reverify"} {
		assert.Contains(t, lines[i], want)
	}
	for _, l := range lines {
		cmd, reason, ok := strings.Cut(l, "  # ")
		assert.True(t, ok && strings.HasPrefix(cmd, "atcr ") && reason != "", l)
	}

	require.NoError(t, os.Mkdir("clean", 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("clean", calltrace.FileName), []byte(`{"seq":1,"agent":"a","attempts":1}`+"\n"), 0o600))
	assert.NotContains(t, decodeAXI(t, traceAXI(t, "./clean")), "help")

	// A log with no record left names the partial log, not a missing one.
	require.NoError(t, os.WriteFile(filepath.Join("clean", calltrace.FileName), []byte("{\n{\n"), 0o600))
	lines = helpLines(t, decodeAXI(t, traceAXI(t, "./clean")))
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "2 lines")
}

func TestTraceAXI_Fields(t *testing.T) {
	traceFixture(t, "populated")
	defaults := map[string]string{
		"agents": "agent,calls,prompt_tokens,completion_tokens",
		"stages": "agent,stage,calls,total_duration_ms",
		"checks": "type,seqs,occurrences,wasted_prompt_tokens",
	}
	for spec, override := range map[string]map[string]string{
		"":                                  {},
		"cost_usd,agent":                    {"agents": "cost_usd,agent"},
		"stages.errored_calls,stages.stage": {"stages": "errored_calls,stage"},
		"checks.error,calls,checks.type":    {"checks": "error,type", "agents": "calls"},
		"all": {
			"agents": "agent," + traceMetricHeader,
			"stages": "agent,stage," + traceMetricHeader,
			"checks": "type,seqs,occurrences,agent,stage,model,attempts,finish_reason,error,prompt_sha256,wasted_prompt_tokens",
		},
	} {
		t.Run(spec, func(t *testing.T) {
			args := []string{"populated"}
			if spec != "" {
				args = append(args, "--fields", spec)
			}
			want := map[string]string{}
			for k, v := range defaults {
				want[k] = v
			}
			for k, v := range override {
				want[k] = v
			}
			assert.Equal(t, want, traceHeaders(t, traceAXI(t, args...)))
		})
	}
}

// TestTraceAXI_AllMatchesJSON: --fields all holds every value the JSON does, so
// a cell mapped to the wrong field cannot pass.
func TestTraceAXI_AllMatchesJSON(t *testing.T) {
	traceFixture(t, "populated")
	doc := decodeAXI(t, traceAXI(t, "populated", "--fields", "all"))
	delete(doc, "help")
	for _, c := range doc["checks"].([]any) {
		row := c.(map[string]any)
		row["seqs"] = strings.Split(row["seqs"].(string), ",")
	}
	_, stdout, _ := execCmdSplit(t, "trace", "populated", "--json")
	want := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(stdout), &want))
	for _, c := range want["checks"].([]any) {
		row := c.(map[string]any)
		row["seqs"] = seqStrings(row["seqs"].([]any))
	}
	assert.EqualValues(t, want, doc)
}

func TestTraceAXI_FieldsRefused(t *testing.T) {
	traceFixture(t, "populated")
	for _, spec := range []string{"agnet", "stage", "stages.model", "checks.cost_usd", "seqs", "agents.calls"} {
		code, _, stderr := execCmdSplit(t, "trace", "populated", "--axi", "--fields", spec)
		assert.Equal(t, exitUsage, code, spec)
		assert.Contains(t, stderr, spec)
		assert.Contains(t, stderr, "checks.wasted_prompt_tokens", "the error lists the valid names")
	}
	for _, mode := range []string{"--json", "--human"} {
		code, stdout, stderr := execCmdSplit(t, "trace", "populated", mode, "--fields", "agent")
		assert.Equal(t, exitUsage, code, mode)
		assert.Contains(t, stderr, "--fields applies only to standard AXI output")
		assert.Empty(t, stdout)
	}
	code, _, stderr := execCmdSplit(t, "trace", "populated", "--axi", "--legacy-pipe")
	assert.Equal(t, exitUsage, code)
	assert.Contains(t, stderr, "--legacy-pipe is not supported by trace")
}

// seqStrings is a JSON seqs array as the TOON cell splits.
func seqStrings(seqs []any) []string {
	out := make([]string, len(seqs))
	for i, s := range seqs {
		out[i] = fmt.Sprint(s)
	}
	return out
}
