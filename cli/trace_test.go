package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calltrace"
	"github.com/samestrin/atcr/internal/fanout"
)

// updateTraceGolden rewrites the trace goldens from the current output; review
// the diff before committing it.
var updateTraceGolden = flag.Bool("update-trace-golden", false, "rewrite cli/testdata/trace/*.golden.*")

// traceStates are the three states a call log is read in. Each is the name of a
// review folder and of its goldens.
var traceStates = []string{"populated", "partial", "missing"}

// traceFixture copies the state's review folder into a fresh working directory's
// .atcr/reviews, so tests can name it by id. "missing" has no call log.
func traceFixture(t *testing.T, state string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "trace", state, calltrace.FileName))
	if state != "missing" {
		require.NoError(t, err)
	}
	isolate(t)
	clearOutputModeEnv(t)
	dir := filepath.Join(fanout.ReviewsRoot("."), state)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	if state != "missing" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, calltrace.FileName), b, 0o600))
	}
}

// assertTraceGolden compares got with testdata/trace/<name> byte for byte.
// repo is the package directory, since the fixtures change the working one.
func assertTraceGolden(t *testing.T, repo, name, got string) {
	t.Helper()
	path := filepath.Join(repo, "testdata", "trace", name)
	if *updateTraceGolden {
		require.NoError(t, os.WriteFile(path, []byte(got), 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

// traceRefusal runs trace with args, which must fail, and returns its error.
// Nothing may have been printed on stdout.
func traceRefusal(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	root := NewRootCmd()
	root.SetArgs(append([]string{"trace"}, args...))
	root.SetOut(&out)
	root.SetErr(io.Discard)
	err := root.ExecuteContext(context.Background())
	require.Error(t, err, args)
	assert.Equal(t, wantCode, exitCode(err), args)
	assert.Empty(t, out.String())
	return err.Error()
}

func traceJSON(t *testing.T, args ...string) calltrace.Trace {
	t.Helper()
	code, stdout, stderr := execCmdSplit(t, append([]string{"trace", "--json"}, args...)...)
	require.Equal(t, 0, code, "stderr: %s", stderr)
	var tr calltrace.Trace
	require.NoError(t, json.Unmarshal([]byte(stdout), &tr))
	return tr
}

func TestTrace_JSONGoldens(t *testing.T) {
	repo, err := os.Getwd()
	require.NoError(t, err)
	for _, state := range traceStates {
		t.Run(state, func(t *testing.T) {
			t.Chdir(repo)
			traceFixture(t, state)
			code, stdout, stderr := execCmdSplit(t, "trace", state, "--json")
			require.Equal(t, 0, code, "stderr: %s", stderr)
			assertTraceGolden(t, repo, state+".golden.json", stdout)
		})
	}
}

// TestTrace_Checks is the epic's list: each kind of call shows up as a check,
// and one prompt sent by two agents is not a duplicate.
func TestTrace_Checks(t *testing.T) {
	traceFixture(t, "populated")
	tr := traceJSON(t, "populated")
	assert.Equal(t, calltrace.Metrics{Calls: 6, PromptTokens: 48000, CompletionTokens: 9622, CostUSD: 0.3816,
		TotalDurationMS: 166500, LongestDurationMS: 65500, RetriedCalls: 1, ErroredCalls: 1}, tr.Metrics)
	got := map[string][]int64{}
	for _, c := range tr.Checks {
		assert.NotContains(t, got, c.Type, "one of each")
		got[c.Type] = c.Seqs
	}
	assert.Equal(t, map[string][]int64{"truncated": {2}, "error": {4}, "retried": {3}, "duplicate": {5, 6}}, got,
		"calls 1 and 2 share a prompt across two agents")
}

func TestTrace_MissingLogHasGuidanceAndExitsZero(t *testing.T) {
	for _, mode := range []string{"--json", "--human"} {
		t.Run(mode, func(t *testing.T) {
			traceFixture(t, "missing")
			code, _, stderr := execCmdSplit(t, "trace", "missing", mode)
			assert.Equal(t, 0, code)
			assert.Contains(t, stderr, "Next: atcr review")
			assert.Contains(t, stderr, "--log-calls")
		})
	}
	// Under JSON logging stderr stays one JSON object per line.
	t.Run("log format json", func(t *testing.T) {
		traceFixture(t, "missing")
		code, _, stderr := execCmdSplit(t, "trace", "missing", "--json", "--log-format", "json")
		require.Equal(t, 0, code)
		require.Contains(t, stderr, "Next: atcr review")
		for _, l := range strings.Split(strings.TrimSpace(stderr), "\n") {
			assert.True(t, json.Valid([]byte(l)), l)
		}
	})
}

// TestTrace_ReviewArgument: the argument means what it does to atcr status.
func TestTrace_ReviewArgument(t *testing.T) {
	t.Run("latest", func(t *testing.T) {
		traceFixture(t, "populated")
		require.NoError(t, os.MkdirAll(filepath.Join(fanout.ReviewsRoot("."), "older"), 0o755))
		require.NoError(t, fanout.WriteLatest(".", "populated"))
		assert.Equal(t, "populated", traceJSON(t).ReviewID)
	})
	t.Run("no latest", func(t *testing.T) {
		isolate(t)
		assert.Contains(t, traceRefusal(t, exitUsage, "--json"), "no usable .atcr/latest pointer")
	})
	t.Run("paths", func(t *testing.T) {
		traceFixture(t, "populated")
		rel := filepath.Join(fanout.ReviewsRoot("."), "populated")
		abs, err := filepath.Abs(rel)
		require.NoError(t, err)
		for _, arg := range []string{abs, "./" + filepath.ToSlash(rel), abs + "/"} {
			tr := traceJSON(t, arg)
			assert.Equal(t, 6, tr.Calls, arg)
			assert.Equal(t, "populated", tr.ReviewID, arg)
		}
		t.Chdir(rel)
		assert.Equal(t, "populated", traceJSON(t, ".").ReviewID)
	})
	t.Run("refused", func(t *testing.T) {
		traceFixture(t, "populated")
		for want, args := range map[string][]string{
			"invalid review id":         {".."},
			`invalid review id "-x"`:    {"--", "-x"},
			"review not found: nowhere": {"nowhere"},
			"accepts at most 1 arg(s)":  {"populated", "other"},
		} {
			assert.Contains(t, traceRefusal(t, exitUsage, append([]string{"--json"}, args...)...), want)
		}
		// A file is not a review folder.
		file := filepath.Join(fanout.ReviewsRoot("."), "populated", calltrace.FileName)
		assert.Contains(t, traceRefusal(t, exitUsage, "--json", file), "review not found")
	})
	t.Run("unreadable log", func(t *testing.T) {
		traceFixture(t, "missing")
		require.NoError(t, os.Mkdir(filepath.Join(fanout.ReviewsRoot("."), "missing", calltrace.FileName), 0o755))
		assert.Contains(t, traceRefusal(t, exitFailure, "--json", "missing"), "not a regular file")
	})
}

func TestTrace_Human(t *testing.T) {
	traceFixture(t, "populated")
	code, stdout, stderr := execCmdSplit(t, "trace", "populated", "--human")
	require.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Equal(t, `Review populated: 6 calls, 48000 prompt + 9622 completion tokens, $0.3816
Time in calls 166.5s, longest 65.5s; 1 retried, 1 errored

AGENT  CALLS  PROMPT  COMPLETION  COST     TIME   LONGEST  RETRIED  ERRORED
bruce  2      18000   8192        $0.0531  95.5s  65.5s    0        1
greta  4      30000   1430        $0.3285  71.0s  42.0s    1        0

AGENT  STAGE   CALLS  PROMPT  COMPLETION  COST     TIME   LONGEST  RETRIED  ERRORED
bruce  review  1      18000   8192        $0.0531  65.5s  65.5s    0        0
bruce  verify  1      0       0           $0.0000  30.0s  30.0s    0        1
greta  review  2      25000   1200        $0.0285  54.0s  42.0s    1        0
greta  verify  2      5000    230         $0.3000  17.0s  9.0s     0        0

CHECK      SEQS  AGENT  STAGE   MODEL    DETAIL
truncated  2     bruce  review  kimi-k3  finish reason length
error      4     bruce  verify  kimi-k3  chat completion: 503 service unavailable, giving up
retried    3     greta  review  glm-5    3 attempts
duplicate  5,6   greta  verify  glm-5    2500 prompt tokens sent again
`, stdout)

	t.Run("partial", func(t *testing.T) {
		repo := t.TempDir()
		dir := filepath.Join(repo, "r")
		require.NoError(t, os.Mkdir(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, calltrace.FileName),
			[]byte(`{"seq":1,"agent":"a\u001b[2Jb\tc"}`+"\n{"), 0o600))
		code, stdout, stderr := execCmdSplit(t, "trace", dir, "--human")
		require.Equal(t, 0, code)
		assert.Contains(t, stdout, "1 unreadable line skipped")
		assert.NotContains(t, stdout, "\x1b", "a name from the log cannot drive the terminal")
		assert.NotContains(t, stdout, "CHECK", "no checks, no table")
		assert.Contains(t, stderr, "Next: atcr review")
	})
	t.Run("missing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "r")
		require.NoError(t, os.Mkdir(dir, 0o755))
		_, stdout, _ := execCmdSplit(t, "trace", dir, "--human")
		assert.Equal(t, "Review r: no calls logged\n", stdout)
	})
}

// TestTrace_CommandImportsNoNetwork covers the command's own file; the package
// that reads the log checks its whole dependency graph. cobra reaches net
// through pflag's IP flags, so this file cannot be held to that.
func TestTrace_CommandImportsNoNetwork(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "trace.go", nil, parser.ImportsOnly)
	require.NoError(t, err)
	reads := false
	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		assert.False(t, path == "net" || strings.HasPrefix(path, "net/"), path)
		assert.NotContains(t, []string{"github.com/samestrin/atcr/internal/calllog", "github.com/samestrin/atcr/internal/llmclient"}, path,
			"that package reaches net/http")
		reads = reads || strings.HasSuffix(path, "/internal/calltrace")
	}
	assert.True(t, reads, "the command reads the log through calltrace")
}
