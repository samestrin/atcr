package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/reconcile"
)

// chainAnswers is what each model of a chained review replies.
var chainAnswers = map[string]string{
	// Two severities for one finding, so there is a split to debate.
	"m-bruce": "CRITICAL|a.txt:2|Unchecked call|Guard it|security|15|two",
	"m-greta": "MEDIUM|a.txt:2|Unchecked call|Guard it|security|15|two",
	"m-sam":   `{"verdict":"confirmed","reasoning":"a.txt:2 is unchecked"}`,
	"m-fixer": `{"fix":"two, checked","explanation":"guards the call"}`,
	"m-judy":  `{"outcome":"uphold","settled_severity":"CRITICAL","reasoning":"it is reachable"}`,
}

// chainProvider is a fake endpoint that plays every role of a chained review,
// told apart by model, and tallies the requests it answered per model.
type chainProvider struct {
	*httptest.Server
	mu       sync.Mutex
	requests map[string]int
}

func newChainProvider(t *testing.T) *chainProvider {
	t.Helper()
	p := &chainProvider{requests: map[string]int{}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
			Tools []json.RawMessage `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		p.requests[req.Model]++
		p.mu.Unlock()

		message := map[string]any{"role": "assistant"}
		finish := "stop"
		answer, ok := chainAnswers[req.Model]
		switch {
		case !ok:
			http.Error(w, "unexpected model "+req.Model, http.StatusBadRequest)
			return
		case len(req.Messages) == 0:
			http.Error(w, "no messages for model "+req.Model, http.StatusBadRequest)
			return
		case len(req.Tools) > 0 && req.Messages[len(req.Messages)-1].Role != "tool":
			// A seat that is offered tools reads the file before it answers,
			// which makes its answer two model calls.
			finish = "tool_calls"
			message["tool_calls"] = []map[string]any{{"id": "c1", "type": "function",
				"function": map[string]string{"name": "read_file", "arguments": `{"path":"a.txt"}`}}}
		default:
			message["content"] = answer
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": message, "finish_reason": finish}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 5},
		})
	}))
	t.Cleanup(p.Close)
	return p
}

// TestChainProvider_ToolsRequestWithoutMessages: the endpoint answers a request
// it cannot read a turn from, so a broken caller sees a status and not a dropped
// connection.
func TestChainProvider_ToolsRequestWithoutMessages(t *testing.T) {
	srv := newChainProvider(t)
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"model":"m-sam","tools":[{}]}`))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	require.Equal(t, "no messages for model m-sam\n", string(body))
}

// configureChain sets up a repo whose review has one disputed finding, with every
// role of the chain filled from p. executor is added to the executor block.
func (p *chainProvider) configureChain(t *testing.T, executor string) {
	t.Helper()
	isolate(t)
	t.Setenv(testReviewKeyEnv, "secret")
	initGitRepoWithChange(t)
	liveReviewConfig(t, p.URL, "bruce", "greta")
	appendRegistry(t, "  sam:\n    provider: p\n    model: m-sam\n    role: skeptic\n    supports_function_calling: true\n"+
		"  judy:\n    provider: p\n    model: m-judy\n    role: judge\n"+
		"executor:\n  name: fixer\n  provider: p\n  model: m-fixer\n"+executor)
}

// answered returns how many requests the endpoint got per model.
func (p *chainProvider) answered() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]int{}
	for model, n := range p.requests {
		out[model] = n
	}
	return out
}

// callKind is what tells one model call of a chained review from another.
type callKind struct{ stage, model string }

// TestCallLogE2E_ChainedReview runs the whole chain in one command against a
// fake endpoint. calls.jsonl holds one line for each request the endpoint
// answered, whichever stage made it, and an embedding binary's observer sees the
// same calls.
func TestCallLogE2E_ChainedReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		executor string // extra keys of the registry's executor block
		fixCalls int
	}{
		// The two ways to ask for a fix go through different clients.
		{name: "single-shot fix", fixCalls: 1},
		{name: "agent-mode fix", executor: "  agent_mode: true\n", fixCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newChainProvider(t)
			srv.configureChain(t, tc.executor)

			obs := &lockedCallObserver{}
			code, out := execWithCallObserver(t, obs, "review", "--base", "HEAD^", "--verify", "--debate")
			require.Equal(t, 0, code, out)

			manifests, err := filepath.Glob(filepath.Join(fanout.ReviewsRoot("."), "*", "manifest.json"))
			require.NoError(t, err)
			require.Len(t, manifests, 1, out)
			dir := filepath.Dir(manifests[0])

			// Every stage did its work, so none is missing from the log because
			// it had nothing to do.
			findings, err := reconcile.ReadReconciledFindings(dir)
			require.NoError(t, err)
			require.Len(t, findings, 1, out)
			require.Contains(t, findings[0].Fix, "two, checked")
			require.Contains(t, findings[0].Evidence, "fix by fixer")
			require.NotNil(t, findings[0].Verification)
			require.True(t, findings[0].Verification.ChallengeSurvived, "the judge upheld the finding")

			want := map[callKind]int{
				{"review", "m-bruce"}:  1,
				{"review", "m-greta"}:  1,
				{"verify", "m-sam"}:    2, // the file read, then the verdict
				{"autofix", "m-fixer"}: tc.fixCalls,
				{"debate", "m-bruce"}:  1, // proposer
				{"debate", "m-sam"}:    2, // challenger: the file read, then the case
				{"debate", "m-judy"}:   1,
			}
			logged := map[callKind]int{}
			perModel := map[string]int{}
			seqs := map[int64]bool{}
			for _, rec := range readCallLog(t, dir) {
				logged[callKind{rec.Stage, rec.Model}]++
				perModel[rec.Model]++
				seqs[rec.Seq] = true
				require.Equal(t, filepath.Base(dir), rec.RunID)
				require.Equal(t, 1, rec.Attempts, "a retry would answer two requests with one line")
				require.Empty(t, rec.Error)
				require.Positive(t, rec.PromptBytes)
				require.Empty(t, rec.Prompt+rec.Response, "the default log holds no text")
				require.Empty(t, rec.Messages)
			}
			require.Equal(t, want, logged)
			require.Equal(t, srv.answered(), perModel)

			observed := obs.calls()
			require.Len(t, observed, len(seqs))
			for _, mi := range observed {
				require.True(t, seqs[mi.Seq], "call %d is not in the log", mi.Seq)
			}
		})
	}
}

// TestCallLogE2E_ChainedReviewOff: --log-calls=off covers the chained stages
// too, not only the fan-out.
func TestCallLogE2E_ChainedReviewOff(t *testing.T) {
	srv := newChainProvider(t)
	srv.configureChain(t, "")

	code, out := execWithCallObserver(t, nil, "review", "--base", "HEAD^", "--verify", "--debate", "--log-calls=off")
	require.Equal(t, 0, code, out)
	require.Equal(t, map[string]int{"m-bruce": 2, "m-greta": 1, "m-sam": 4, "m-fixer": 1, "m-judy": 1}, srv.answered())
	require.NoError(t, filepath.WalkDir(".", func(path string, _ os.DirEntry, err error) error {
		require.NotEqual(t, calllog.FileName, filepath.Base(path))
		return err
	}))
}

// TestCallLogE2E_SizeNotice drives Main itself, because the line is printed when
// the process ends: one for a chained full run, with the file's final size, and
// none for a default run.
func TestCallLogE2E_SizeNotice(t *testing.T) {
	for _, mode := range []calllog.Mode{calllog.ModeFull, calllog.ModeMeta} {
		t.Run(string(mode), func(t *testing.T) {
			srv := newChainProvider(t)
			srv.configureChain(t, "")
			savedArgs := os.Args
			t.Cleanup(func() { os.Args = savedArgs })
			os.Args = []string{"atcr", "review", "--base", "HEAD^", "--verify", "--debate", "--log-calls=" + string(mode)}

			var stdout, stderr bytes.Buffer
			require.Equal(t, 0, Main(context.Background(), &stdout, &stderr), stderr.String())
			require.NotContains(t, stdout.String(), calllog.FileName)

			if mode == calllog.ModeMeta {
				require.NotContains(t, stderr.String(), calllog.FileName)
				return
			}
			logs, err := filepath.Glob(filepath.Join(fanout.ReviewsRoot("."), "*", calllog.FileName))
			require.NoError(t, err)
			require.Len(t, logs, 1)
			info, err := os.Stat(logs[0])
			require.NoError(t, err)
			require.Equal(t, 1, strings.Count(stderr.String(), calllog.FileName), stderr.String())
			require.Contains(t, stderr.String(), fmt.Sprintf("%s is %.1f KiB", logs[0], float64(info.Size())/1024))
		})
	}
}
