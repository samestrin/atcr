package fanout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loopObserver records every observed model call, in the order they finish.
type loopObserver struct {
	mu  sync.Mutex
	inv []hookobs.Invocation
}

func (o *loopObserver) OnModelInvocation(_ context.Context, mi hookobs.Invocation) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.inv = append(o.inv, mi)
}

func (o *loopObserver) take() []hookobs.Invocation {
	o.mu.Lock()
	defer o.mu.Unlock()
	got := o.inv
	o.inv = nil
	return got
}

// observedToolLoop returns a run function for a tool agent with maxTurns turns,
// driven through the real observing client against a server that answers the
// first toolTurns requests of a run with one tool call each and the next with a
// final message. Every run shares one context, as a slot's agents do.
func observedToolLoop(t *testing.T, maxTurns, toolTurns int, policy string) func() ([]hookobs.Invocation, Result) {
	t.Helper()
	var turn atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n := turn.Add(1); n <= int64(toolTurns) {
			_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":null,`+
				`"tool_calls":[{"id":"c%d","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"f%d.go\"}"}}]}}]}`, n, n)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"NO FINDINGS"}}]}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ATCR_TEST_KEY", "k")

	obs := &loopObserver{}
	ctx := hookobs.NewContext(context.Background(), obs, io.Discard)
	ctx = hookobs.WithCall(ctx, hookobs.Call{RunID: "2026-12-28_main", Stage: "review"})
	cc := hookobs.Wrap(ctx, llmclient.New(llmclient.WithHTTPClient(srv.Client())))

	d := newFakeDispatcher()
	d.byName["read_file"] = tools.ToolResult{Content: "x"}
	a := toolAgent("a", maxTurns, 0)
	a.Invocation = llmclient.Invocation{Model: "m", Prompt: "review this", BaseURL: srv.URL, APIKeyEnv: "ATCR_TEST_KEY", SecretGuard: policy}

	return func() ([]hookobs.Invocation, Result) {
		turn.Store(0)
		r := toolEngine(cc, d).invokeAgent(ctx, a)
		require.Equal(t, StatusOK, r.Status)
		return obs.take(), r
	}
}

// requireDeltasRebuildHistory asserts that the messages past each call's offset,
// joined in call order, are exactly the last call's whole history: an observer
// that keeps only the new turns loses nothing and repeats nothing.
func requireDeltasRebuildHistory(t *testing.T, calls []hookobs.Invocation) {
	t.Helper()
	var joined []hookobs.Message
	for _, c := range calls {
		joined = append(joined, c.Messages[c.MessagesOffset:]...)
	}
	require.Equal(t, calls[len(calls)-1].Messages, joined)
}

// Epic 186 T2: each turn reports how many leading messages the previous turn
// sent. Turn 1 is new in full; every later turn adds the assistant tool call
// and its result.
func TestToolLoop_ReportsMessagesOffsetPerTurn(t *testing.T) {
	// The offset must not follow the secret_guard bookkeeping, which advances
	// under warn and block only.
	for _, policy := range []string{"", secretGuardOff, secretGuardWarn, secretGuardRedact, secretGuardBlock} {
		t.Run("policy="+policy, func(t *testing.T) {
			calls, r := observedToolLoop(t, 10, 2, policy)()
			require.Empty(t, r.TrippedBudgets)
			require.Len(t, calls, 3)

			assert.Zero(t, calls[0].MessagesOffset)
			require.Len(t, calls[0].Messages, 1, "the first call carries all initial messages")
			assert.Equal(t, "review this", calls[0].Messages[0].Content)

			assert.Equal(t, len(calls[0].Messages), calls[1].MessagesOffset)
			assert.Equal(t, len(calls[1].Messages), calls[2].MessagesOffset)
			assert.Equal(t, []int{0, 1, 3}, []int{calls[0].MessagesOffset, calls[1].MessagesOffset, calls[2].MessagesOffset})
			requireDeltasRebuildHistory(t, calls)

			for i, c := range calls {
				assert.Equal(t, "2026-12-28_main", c.RunID, "call %d", i+1)
				assert.Equal(t, "review", c.Stage, "call %d", i+1)
				assert.Equal(t, "a", c.AgentName, "call %d", i+1)
			}
		})
	}
}

// The forced final answer is one more call of the same loop, sent from
// requestFinalAnswer: its new messages are the last turn's and the user message
// that asks for the answer.
func TestToolLoop_FinalAnswerCallReportsMessagesOffset(t *testing.T) {
	calls, r := observedToolLoop(t, 2, 2, "")()
	require.Equal(t, []string{budgetMaxTurns}, r.TrippedBudgets, "the loop must reach requestFinalAnswer")
	require.Len(t, calls, 3)

	final := calls[2]
	assert.Equal(t, len(calls[1].Messages), final.MessagesOffset)
	added := final.Messages[final.MessagesOffset:]
	require.Len(t, added, 3)
	assert.Equal(t, []string{"assistant", "tool", "user"}, []string{added[0].Role, added[1].Role, added[2].Role})
	assert.Equal(t, finalAnswerMessage, added[2].Content)
	requireDeltasRebuildHistory(t, calls)
}

// A second loop on the same context, such as a fallback agent's, starts its own
// history, so its first call reports no offset.
func TestToolLoop_EachLoopRestartsMessagesOffset(t *testing.T) {
	run := observedToolLoop(t, 10, 2, "")
	first, _ := run()
	second, _ := run()
	require.Len(t, first, 3)
	require.Len(t, second, 3)
	assert.Equal(t, 3, first[2].MessagesOffset)
	assert.Zero(t, second[0].MessagesOffset)
	assert.Equal(t, 1, second[1].MessagesOffset)
}

// A tool call runs between two model calls, not inside one, so the context it
// gets carries no offset.
func TestToolLoop_ToolContextCarriesNoMessagesOffset(t *testing.T) {
	cc := &scriptedChat{turns: []chatTurn{
		{toolCalls: []llmclient.ToolCall{toolCall("c1", "read_file", `{"path":"a.go"}`)}},
		{toolCalls: []llmclient.ToolCall{toolCall("c2", "read_file", `{"path":"b.go"}`)}},
		{content: "NO FINDINGS"},
	}}
	d := &offsetDispatcher{}
	r := toolEngine(cc, d).invokeAgent(context.Background(), toolAgent("a", 10, 0))
	require.Equal(t, StatusOK, r.Status)
	assert.Equal(t, []int{0, 0}, d.offsets)
}

// offsetDispatcher records the messages offset on each tool call's context. The
// loop runs a turn's tools one at a time, so it needs no lock.
type offsetDispatcher struct{ offsets []int }

func (d *offsetDispatcher) Execute(ctx context.Context, _ string, _ json.RawMessage) (tools.ToolResult, error) {
	d.offsets = append(d.offsets, hookobs.CallFrom(ctx).MessagesOffset)
	return tools.ToolResult{Content: "x"}, nil
}
