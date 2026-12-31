package calltrace

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/hookobs"
)

// writeLog writes lines as dir's log, each ended by a newline.
func writeLog(t *testing.T, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return dir
}

func line(t *testing.T, r calllog.Record) string {
	t.Helper()
	b, err := json.Marshal(r)
	require.NoError(t, err)
	return string(b)
}

func read(t *testing.T, dir string) Trace {
	t.Helper()
	tr, err := Read(dir, "rev")
	require.NoError(t, err)
	return tr
}

func checksOf(tr Trace, typ string) []Check {
	var out []Check
	for _, c := range tr.Checks {
		if c.Type == typ {
			out = append(out, c)
		}
	}
	return out
}

// TestNoNetworkImport is the epic's import check: nothing the reader is built
// from, at any depth, is a network package.
func TestNoNetworkImport(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	deps := strings.Fields(string(out))
	require.Contains(t, deps, "encoding/json", "the check must have read the graph")
	for _, dep := range deps {
		assert.False(t, dep == "net" || strings.HasPrefix(dep, "net/"), dep)
	}
}

// TestCallMatchesTheWritersRecord ties the reader's fields to the writer's: a
// renamed or retyped log field would otherwise read back as zero.
func TestCallMatchesTheWritersRecord(t *testing.T) {
	assert.Equal(t, calllog.FileName, FileName)
	written := map[string]reflect.Type{}
	rec := reflect.TypeOf(calllog.Record{})
	for i := range rec.NumField() {
		name, _, _ := strings.Cut(rec.Field(i).Tag.Get("json"), ",")
		written[name] = rec.Field(i).Type
	}
	c := reflect.TypeOf(call{})
	for i := range c.NumField() {
		tag := c.Field(i).Tag.Get("json")
		assert.Equal(t, written[tag], c.Field(i).Type, "log field %q", tag)
	}
}

// TestRead_WrittenLog reads what the real writer wrote, in the mode that holds
// the most.
func TestRead_WrittenLog(t *testing.T) {
	dir := t.TempDir()
	w := calllog.New(calllog.ModeFull, io.Discard)
	for i := range 2 {
		w.OnModelInvocation(context.Background(), hookobs.Invocation{
			Seq: int64(i + 1), RunID: "run", AgentName: "bruce", Stage: "review", ReviewDir: dir, Model: "m",
			Prompt: "a prompt\nof two lines", PromptSHA256: "d1", PromptTokens: 10, CompletionTokens: 4,
			CostUSD: 0.1, Attempts: 1, Duration: 1500 * time.Millisecond, FinishReason: "stop",
		})
	}
	tr := read(t, dir)
	want := Metrics{Calls: 2, PromptTokens: 20, CompletionTokens: 8, CostUSD: 0.2, TotalDurationMS: 3000, LongestDurationMS: 1500}
	assert.Equal(t, Trace{
		ReviewID: "rev", RunID: "run", Metrics: want,
		Agents: []Agent{{Agent: "bruce", Metrics: want}},
		Stages: []Stage{{Stage: "review", Agent: "bruce", Metrics: want}},
		Checks: []Check{{Type: CheckDuplicate, Seqs: []int64{1, 2}, Occurrences: 2, Agent: "bruce", Stage: "review",
			Model: "m", Attempts: 2, FinishReason: "stop", PromptSHA256: "d1", WastedPromptTokens: 10}},
	}, tr)
}

func TestRead_TotalsAndRowOrder(t *testing.T) {
	dir := writeLog(t,
		line(t, calllog.Record{Seq: 3, RunID: "r", Agent: "greta", Stage: "verify", DurationMS: 30, PromptTokens: 5, CompletionTokens: 1, CostUSD: 0.2, Attempts: 3}),
		line(t, calllog.Record{Seq: 1, RunID: "r", Agent: "greta", Stage: "review", DurationMS: 70, PromptTokens: 7, CompletionTokens: 2, CostUSD: 0.1, Attempts: 1, Error: "boom"}),
		line(t, calllog.Record{Seq: 2, RunID: "r", Agent: "bruce", Stage: "review", DurationMS: 10, PromptTokens: 11, CompletionTokens: 3, Attempts: 1}),
	)
	tr := read(t, dir)
	assert.Equal(t, Metrics{Calls: 3, PromptTokens: 23, CompletionTokens: 6, CostUSD: 0.3, TotalDurationMS: 110,
		LongestDurationMS: 70, RetriedCalls: 1, ErroredCalls: 1}, tr.Metrics, "0.1 + 0.2 is 0.3, not 0.30000000000000004")
	bruce := Metrics{Calls: 1, PromptTokens: 11, CompletionTokens: 3, TotalDurationMS: 10, LongestDurationMS: 10}
	assert.Equal(t, []Agent{
		{Agent: "bruce", Metrics: bruce},
		{Agent: "greta", Metrics: Metrics{Calls: 2, PromptTokens: 12, CompletionTokens: 3, CostUSD: 0.3, TotalDurationMS: 100, LongestDurationMS: 70, RetriedCalls: 1, ErroredCalls: 1}},
	}, tr.Agents)
	assert.Equal(t, []Stage{
		{Stage: "review", Agent: "bruce", Metrics: bruce},
		{Stage: "review", Agent: "greta", Metrics: Metrics{Calls: 1, PromptTokens: 7, CompletionTokens: 2, CostUSD: 0.1, TotalDurationMS: 70, LongestDurationMS: 70, ErroredCalls: 1}},
		{Stage: "verify", Agent: "greta", Metrics: Metrics{Calls: 1, PromptTokens: 5, CompletionTokens: 1, CostUSD: 0.2, TotalDurationMS: 30, LongestDurationMS: 30, RetriedCalls: 1}},
	}, tr.Stages)
}

// TestRead_ChecksPerCall: one call can be in more than one check, a clean call is
// in none, and rows go by type and then by seq, whatever the file's order.
func TestRead_ChecksPerCall(t *testing.T) {
	tr := read(t, writeLog(t,
		line(t, calllog.Record{Seq: 9, Agent: "a", Stage: "review", Model: "m", Attempts: 1, FinishReason: "length", Truncated: true, PromptSHA256: "d9"}),
		line(t, calllog.Record{Seq: 4, Agent: "a", Stage: "debate", Model: "m", Attempts: 3, FinishReason: "length", Truncated: true, Error: "late", PromptSHA256: "d4"}),
		line(t, calllog.Record{Seq: 1, Agent: "a", Stage: "review", Model: "m", Attempts: 1, FinishReason: "stop", PromptSHA256: "d1"}),
	))
	four := Check{Seqs: []int64{4}, Occurrences: 1, Agent: "a", Stage: "debate", Model: "m", Attempts: 3, FinishReason: "length", Error: "late", PromptSHA256: "d4"}
	want := []Check{four, {Type: CheckTruncated, Seqs: []int64{9}, Occurrences: 1, Agent: "a", Stage: "review", Model: "m", Attempts: 1, FinishReason: "length", PromptSHA256: "d9"}, four, four}
	want[0].Type, want[2].Type, want[3].Type = CheckTruncated, CheckError, CheckRetried
	assert.Equal(t, want, tr.Checks)
}

func TestRead_Duplicates(t *testing.T) {
	rec := func(seq int64, agent, model, digest string, tokens int) calllog.Record {
		return calllog.Record{Seq: seq, Agent: agent, Stage: "review", Model: model, PromptSHA256: digest, PromptTokens: tokens, Attempts: 1, FinishReason: "stop"}
	}
	t.Run("waste is every occurrence after the first by seq", func(t *testing.T) {
		tr := read(t, writeLog(t, line(t, rec(8, "a", "m", "d", 300)), line(t, rec(2, "a", "m", "d", 100)), line(t, rec(5, "a", "m", "d", 200))))
		dups := checksOf(tr, CheckDuplicate)
		require.Len(t, dups, 1)
		assert.Equal(t, []int64{2, 5, 8}, dups[0].Seqs)
		assert.Equal(t, 3, dups[0].Occurrences)
		assert.Equal(t, 500, dups[0].WastedPromptTokens)
		assert.Equal(t, 3, dups[0].Attempts)
	})
	t.Run("groups are ordered by first seq", func(t *testing.T) {
		tr := read(t, writeLog(t, line(t, rec(1, "b", "m", "z", 1)), line(t, rec(2, "a", "m", "y", 1)), line(t, rec(3, "a", "m", "y", 1)), line(t, rec(4, "b", "m", "z", 1))))
		dups := checksOf(tr, CheckDuplicate)
		require.Len(t, dups, 2)
		assert.Equal(t, []int64{1, 4}, dups[0].Seqs)
		assert.Equal(t, []int64{2, 3}, dups[1].Seqs)
	})
	for name, pair := range map[string][2]calllog.Record{
		"across two agents": {rec(1, "a", "m", "d", 1), rec(2, "b", "m", "d", 1)},
		"across two models": {rec(1, "a", "m", "d", 1), rec(2, "a", "n", "d", 1)},
		"no digest":         {rec(1, "a", "m", "", 1), rec(2, "a", "m", "", 1)},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Empty(t, read(t, writeLog(t, line(t, pair[0]), line(t, pair[1]))).Checks)
		})
	}
	t.Run("values its calls do not share are left empty", func(t *testing.T) {
		second := rec(2, "a", "m", "d", 1)
		second.Stage, second.FinishReason, second.Error = "verify", "", "boom"
		dups := checksOf(read(t, writeLog(t, line(t, rec(1, "a", "m", "d", 1)), line(t, second))), CheckDuplicate)
		require.Len(t, dups, 1)
		assert.Empty(t, dups[0].Stage+dups[0].FinishReason+dups[0].Error)
	})
}

// TestRead_SeqStartsOverPerProcess: a resume counts from 1 again, so equal seqs
// are ordered by when the calls started.
func TestRead_SeqStartsOverPerProcess(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	tr := read(t, writeLog(t,
		line(t, calllog.Record{Seq: 1, Agent: "a", Model: "m", PromptSHA256: "d", PromptTokens: 50, StartedAt: at.Add(time.Hour)}),
		line(t, calllog.Record{Seq: 1, Agent: "a", Model: "m", PromptSHA256: "d", PromptTokens: 40, StartedAt: at}),
	))
	require.Len(t, tr.Checks, 1)
	assert.Equal(t, 50, tr.Checks[0].WastedPromptTokens, "the earlier call is the first occurrence")
}

// TestRead_SkipsAndCounts: a line that holds no record is counted, wherever it
// is, and the records around it still are.
func TestRead_SkipsAndCounts(t *testing.T) {
	good := line(t, calllog.Record{Seq: 1, Agent: "a"})
	for name, bad := range map[string]string{
		"torn":          good[:len(good)/2],
		"not json":      "oops",
		"null":          "null",
		"other object":  `{"id":"TD-1"}`,
		"wrong type":    `{"seq":"one"}`,
		"two records":   good + good,
		"over the size": `{"seq":2,"prompt":"` + strings.Repeat("x", 1<<20) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			for _, lines := range [][]string{{bad, good}, {good, bad, good}} {
				tr := read(t, writeLog(t, lines...))
				assert.Equal(t, 1, tr.SkippedLines)
				assert.Equal(t, len(lines)-1, tr.Calls)
			}
			// The last line of a killed run has no newline either.
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte(good+"\n"+bad), 0o600))
			tr := read(t, dir)
			assert.Equal(t, 1, tr.SkippedLines)
			assert.Equal(t, 1, tr.Calls)
		})
	}
	t.Run("blank lines are not records", func(t *testing.T) {
		tr := read(t, writeLog(t, good, "", good))
		assert.Equal(t, 0, tr.SkippedLines)
		assert.Equal(t, 2, tr.Calls)
	})
	t.Run("a whole last line without its newline counts", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, FileName), []byte(good), 0o600))
		assert.Equal(t, 1, read(t, dir).Calls)
	})
}

// TestRead_SkipsOutOfRange: a line with a value no call has is skipped whole and
// counted, and every total is that of the lines left.
func TestRead_SkipsOutOfRange(t *testing.T) {
	good := calllog.Record{Seq: 1, RunID: "r", Agent: "a", Stage: "review", PromptTokens: 10, CompletionTokens: 4, CostUSD: 0.1, DurationMS: 30, Attempts: 1}
	want := Metrics{Calls: 1, PromptTokens: 10, CompletionTokens: 4, CostUSD: 0.1, TotalDurationMS: 30, LongestDurationMS: 30}
	for name, spoil := range map[string]func(*calllog.Record){
		"negative prompt tokens":     func(r *calllog.Record) { r.PromptTokens = -1 },
		"negative completion tokens": func(r *calllog.Record) { r.CompletionTokens = -1 },
		"negative cost":              func(r *calllog.Record) { r.CostUSD = -0.01 },
		"negative duration":          func(r *calllog.Record) { r.DurationMS = -1 },
		"huge prompt tokens":         func(r *calllog.Record) { r.PromptTokens = 100_000_001 },
		"huge completion tokens":     func(r *calllog.Record) { r.CompletionTokens = 100_000_001 },
		"huge cost":                  func(r *calllog.Record) { r.CostUSD = 100_000.01 },
		"huge duration":              func(r *calllog.Record) { r.DurationMS = 604_800_001 },
	} {
		t.Run(name, func(t *testing.T) {
			// The bad line would show in a check too, and comes first by seq.
			bad := good
			bad.Seq, bad.RunID, bad.Truncated, bad.Error, bad.Attempts = 1, "other", true, "boom", 2
			spoil(&bad)
			tr := read(t, writeLog(t, line(t, bad), line(t, good)))
			assert.Equal(t, Trace{
				ReviewID: "rev", RunID: "r", Metrics: want, SkippedLines: 1,
				Agents: []Agent{{Agent: "a", Metrics: want}},
				Stages: []Stage{{Agent: "a", Stage: "review", Metrics: want}},
				Checks: []Check{},
			}, tr)
		})
	}
	t.Run("a value at its limit counts", func(t *testing.T) {
		tr := read(t, writeLog(t,
			line(t, calllog.Record{Seq: 1, PromptTokens: 100_000_000, CompletionTokens: 100_000_000, CostUSD: 100_000, DurationMS: 604_800_000}),
			line(t, calllog.Record{Seq: 2}),
		))
		assert.Equal(t, 0, tr.SkippedLines)
		assert.Equal(t, Metrics{Calls: 2, PromptTokens: 100_000_000, CompletionTokens: 100_000_000, CostUSD: 100_000,
			TotalDurationMS: 604_800_000, LongestDurationMS: 604_800_000}, tr.Metrics)
	})
}

func TestRead_NoLog(t *testing.T) {
	empty := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(empty, FileName), nil, 0o600))
	for _, dir := range []string{t.TempDir(), empty} {
		assert.Equal(t, Trace{ReviewID: "rev", Agents: []Agent{}, Stages: []Stage{}, Checks: []Check{}}, read(t, dir))
	}
}

// TestRead_RefusesWhatIsNotAFile: the writer never leaves anything but a regular
// file, and opening a planted FIFO would hang.
func TestRead_RefusesWhatIsNotAFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, FileName), 0o700))
	_, err := Read(dir, "rev")
	assert.ErrorContains(t, err, "not a regular file")

	target := writeLog(t, line(t, calllog.Record{Seq: 1}))
	link := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Skip("windows has no O_NOFOLLOW")
	}
	require.NoError(t, os.Symlink(filepath.Join(target, FileName), filepath.Join(link, FileName)))
	_, err = Read(link, "rev")
	assert.ErrorContains(t, err, "not a regular file")
}
