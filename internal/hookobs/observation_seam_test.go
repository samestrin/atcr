package hookobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/samestrin/atcr/internal/llmclient"
)

// observeChat makes one Chat call under c and returns the record it produced.
func observeChat(t *testing.T, c Call, prompt string, messages []llmclient.Message) Invocation {
	t.Helper()
	inv := testInvocation(t, chatServer(t, http.StatusOK, okCompletion))
	inv.Prompt = prompt
	inv.SupportsVision = true
	obs := &recordingObserver{}
	ctx := WithCall(observedCtx(obs, &bytes.Buffer{}), c)

	_, err := Wrap(ctx, llmclient.New()).Chat(ctx, inv, messages, nil)
	require.NoError(t, err)
	require.Len(t, obs.calls(), 1)
	return obs.calls()[0]
}

// toolHistory is a tool-loop history with every member the digest covers. Each
// call builds a fresh value, so equal digests cannot come from shared pointers.
func toolHistory() []llmclient.Message {
	return []llmclient.Message{
		{Role: "user", Content: strPtr("find bugs")},
		{Role: "assistant", ToolCalls: []llmclient.ToolCall{{
			ID: "call_1", Type: "function",
			Function: llmclient.FunctionCall{Name: "read_file", Arguments: json.RawMessage(`{"path":"a.go"}`)},
		}}},
		{Role: "tool", Content: strPtr("package a"), ToolCallID: "call_1"},
	}
}

func visualMessages(image string) []llmclient.Message {
	return []llmclient.Message{{Role: "user", Parts: []llmclient.ContentPart{
		llmclient.TextPart("describe the page"), llmclient.ImageURLPart(image),
	}}}
}

// --- ReviewDir -------------------------------------------------------------

// TestWithCall_ReviewDirIsOutermostWins: a review that chains into verify must
// keep every record in the one folder the outer layer named.
func TestWithCall_ReviewDirIsOutermostWins(t *testing.T) {
	ctx := WithCall(context.Background(), Call{ReviewDir: "/out/foo", Stage: "review"})
	ctx = WithCall(ctx, Call{ReviewDir: "/elsewhere", Stage: "verify"})
	ctx = WithCall(ctx, Call{Stage: "autofix"})

	assert.Equal(t, "/out/foo", CallFrom(ctx).ReviewDir)
	assert.Equal(t, "autofix", CallFrom(ctx).Stage)
}

// TestWithCall_InnerReviewDirAppliesWhenNoOuter covers standalone `atcr
// verify`, and an outer layer that knows the run id but not the folder.
func TestWithCall_InnerReviewDirAppliesWhenNoOuter(t *testing.T) {
	ctx := WithCall(context.Background(), Call{RunID: "run-1"})
	ctx = WithCall(ctx, Call{ReviewDir: "/out/foo"})

	assert.Equal(t, "/out/foo", CallFrom(ctx).ReviewDir)
}

func TestWrap_RecordsReviewDir(t *testing.T) {
	got := observeChat(t, Call{ReviewDir: "/out/foo"}, "p", toolHistory())
	assert.Equal(t, "/out/foo", got.ReviewDir)

	got = observeChat(t, Call{Stage: "benchmark"}, "p", toolHistory())
	assert.Empty(t, got.ReviewDir, "a call with no review folder must say so")
}

// --- PromptSHA256 ----------------------------------------------------------

// TestWrap_PromptDigestIsStable: equal requests must share a digest, or trace
// cannot find a prompt that was sent twice.
func TestWrap_PromptDigestIsStable(t *testing.T) {
	a := observeChat(t, Call{}, "base", toolHistory())
	b := observeChat(t, Call{AgentName: "other", ReviewDir: "/x"}, "base", toolHistory())

	assert.Len(t, a.PromptSHA256, sha256.Size*2)
	assert.Equal(t, a.PromptSHA256, b.PromptSHA256, "only the prompt and messages count")
}

// TestWrap_PromptDigestEncodingAgnosticArguments: the client sends both
// provider encodings of a tool call's arguments as the same wire bytes, so they
// are the same prompt.
func TestWrap_PromptDigestEncodingAgnosticArguments(t *testing.T) {
	quoted := toolHistory()
	quoted[1].ToolCalls[0].Function.Arguments = json.RawMessage(`"{\"path\":\"a.go\"}"`)

	assert.Equal(t, promptDigest("base", toolHistory()), promptDigest("base", quoted))
}

// TestWrap_PromptDigestSeesEveryMember changes one member at a time. The parts
// cases are the reason the digest is taken before flattening: Message has no
// Parts, so both would otherwise read as the same empty message.
func TestWrap_PromptDigestSeesEveryMember(t *testing.T) {
	const imgA, imgB = "data:image/png;base64,AAAA", "data:image/png;base64,BBBB"
	tests := []struct {
		name   string
		base   func() []llmclient.Message
		mutate func([]llmclient.Message) []llmclient.Message
	}{
		{"role", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[0].Role = "system"; return m }},
		{"content", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[2].Content = strPtr("package b"); return m }},
		{"null against empty content", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[1].Content = strPtr(""); return m }},
		{"tool result id", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[2].ToolCallID = "call_2"; return m }},
		{"tool call id", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[1].ToolCalls[0].ID = "call_2"; return m }},
		{"tool call name", toolHistory, func(m []llmclient.Message) []llmclient.Message {
			m[1].ToolCalls[0].Function.Name = "grep"
			return m
		}},
		{"tool call argument", toolHistory, func(m []llmclient.Message) []llmclient.Message {
			m[1].ToolCalls[0].Function.Arguments = json.RawMessage(`{"path":"b.go"}`)
			return m
		}},
		{"message order", toolHistory, func(m []llmclient.Message) []llmclient.Message { m[0], m[2] = m[2], m[0]; return m }},
		{"message count", toolHistory, func(m []llmclient.Message) []llmclient.Message { return m[:2] }},
		{"image part", func() []llmclient.Message { return visualMessages(imgA) },
			func([]llmclient.Message) []llmclient.Message { return visualMessages(imgB) }},
		{"text part", func() []llmclient.Message { return visualMessages(imgA) },
			func(m []llmclient.Message) []llmclient.Message { m[0].Parts[0].Text = "other"; return m }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := observeChat(t, Call{}, "base", tc.base())
			after := observeChat(t, Call{}, "base", tc.mutate(tc.base()))
			assert.NotEqual(t, before.PromptSHA256, after.PromptSHA256)
		})
	}

	t.Run("prompt", func(t *testing.T) {
		assert.NotEqual(t, observeChat(t, Call{}, "base", toolHistory()).PromptSHA256,
			observeChat(t, Call{}, "other", toolHistory()).PromptSHA256)
	})
}

// TestWrap_VisualCallWithEmptyPromptGetsDigest: the vision call carries its
// whole request in Parts and leaves Prompt empty.
func TestWrap_VisualCallWithEmptyPromptGetsDigest(t *testing.T) {
	got := observeChat(t, Call{}, "", visualMessages("data:image/png;base64,AAAA"))

	assert.Empty(t, got.Prompt)
	assert.Len(t, got.PromptSHA256, sha256.Size*2)
	assert.NotEqual(t, promptDigest("", nil), got.PromptSHA256, "the digest must cover the parts")
}

// TestWrap_PromptDigestOnEveryPath: the single-shot paths carry the digest too,
// and so does a call that failed, since a re-sent failing prompt also costs.
func TestWrap_PromptDigestOnEveryPath(t *testing.T) {
	want := promptDigest("review this diff", nil)
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		inv := testInvocation(t, chatServer(t, status, okCompletion))
		obs := &recordingObserver{}
		ctx := observedCtx(obs, &bytes.Buffer{})
		c := Wrap(ctx, llmclient.New())

		_, _ = c.Complete(ctx, inv)
		_, _, _, _ = c.CompleteWithUsage(ctx, inv)
		_, _ = c.CompleteWithMeta(ctx, inv)
		_, _ = c.Chat(ctx, inv, nil, nil)

		require.Len(t, obs.calls(), 4)
		for i, got := range obs.calls() {
			assert.Equal(t, want, got.PromptSHA256, "status %d, call %d", status, i)
		}
	}
}

// TestPromptDigest_CanonicalForm pins the hashed bytes. A digest is stored and
// compared across runs, so a change to this form must raise the version.
func TestPromptDigest_CanonicalForm(t *testing.T) {
	messages := append(toolHistory(), visualMessages("https://x.test/a.png")...)
	want := sha256.Sum256([]byte(`{"v":1,"prompt":"base","messages":[` +
		`{"role":"user","content":"find bugs"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","name":"read_file","arguments":"{\"path\":\"a.go\"}"}]},` +
		`{"role":"tool","content":"package a","tool_call_id":"call_1"},` +
		`{"role":"user","content":null,"parts":[{"type":"text","text":"describe the page"},{"type":"image_url","image_url":"https://x.test/a.png"}]}]}`))

	assert.Equal(t, hex.EncodeToString(want[:]), promptDigest("base", messages))
}

// --- PromptBytes -----------------------------------------------------------

// TestWrap_RecordsPromptBytes: the size is taken from the raw messages, so a
// visual call, whose parts Messages does not carry, does not read as empty.
func TestWrap_RecordsPromptBytes(t *testing.T) {
	image := "data:image/png;base64,AAAA"

	got := observeChat(t, Call{}, "base", toolHistory())
	assert.Equal(t, len("base")+len("find bugs")+len(`{"path":"a.go"}`)+len("package a"), got.PromptBytes)

	got = observeChat(t, Call{}, "", visualMessages(image))
	assert.Equal(t, len("describe the page")+len(image), got.PromptBytes)
}

// TestWrap_PromptBytesOnSingleShot: a call with no history is its prompt alone,
// also when it failed.
func TestWrap_PromptBytesOnSingleShot(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusBadRequest} {
		inv := testInvocation(t, chatServer(t, status, okCompletion))
		obs := &recordingObserver{}
		ctx := observedCtx(obs, &bytes.Buffer{})

		_, _ = Wrap(ctx, llmclient.New()).CompleteWithMeta(ctx, inv)
		require.Len(t, obs.calls(), 1)
		assert.Equal(t, len(inv.Prompt), obs.calls()[0].PromptBytes, "status %d", status)
	}
}

// --- MessagesOffset --------------------------------------------------------

// TestWithCall_MessagesOffsetIsInnermostWins: each tool-loop turn stamps its
// own offset, and a layer that sets none must not erase it.
func TestWithCall_MessagesOffsetIsInnermostWins(t *testing.T) {
	ctx := WithCall(context.Background(), Call{MessagesOffset: 2})
	ctx = WithCall(ctx, Call{Stage: "verify"})
	assert.Equal(t, 2, CallFrom(ctx).MessagesOffset)

	ctx = WithCall(ctx, Call{MessagesOffset: 4})
	assert.Equal(t, 4, CallFrom(ctx).MessagesOffset)
}

// TestWrap_RecordsMessagesOffset: Messages stays whole for every observer; the
// offset only says where the new turns start. An offset outside the history
// would make a consumer slice out of range, so it reads as "all new".
func TestWrap_RecordsMessagesOffset(t *testing.T) {
	for _, tc := range []struct {
		name         string
		offset, want int
	}{
		{"first turn", 0, 0},
		{"later turn", 2, 2},
		{"nothing new", 3, 3},
		{"past the end", 4, 0},
		{"negative", -1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := observeChat(t, Call{MessagesOffset: tc.offset}, "base", toolHistory())
			assert.Equal(t, tc.want, got.MessagesOffset)
			assert.Len(t, got.Messages, 3)
		})
	}
}

// TestWrap_SingleShotHasNoMessagesOffset: a single-shot call has no history, so
// an offset inherited from the context means nothing there.
func TestWrap_SingleShotHasNoMessagesOffset(t *testing.T) {
	inv := testInvocation(t, chatServer(t, http.StatusOK, okCompletion))
	obs := &recordingObserver{}
	ctx := WithCall(observedCtx(obs, &bytes.Buffer{}), Call{MessagesOffset: 2})

	_, err := Wrap(ctx, llmclient.New()).CompleteWithMeta(ctx, inv)
	require.NoError(t, err)
	require.Len(t, obs.calls(), 1)
	assert.Zero(t, obs.calls()[0].MessagesOffset)
}
