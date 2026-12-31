package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The decorator's own behaviour (fire-once, payload capture, failure paths,
// panic containment, concurrency) is tested in internal/hookobs, where it
// lives. This file covers what cli owns: the exported surface, the adapter
// between the two payload types, the production wiring, default-behaviour
// parity, and the structural guards on invocation coverage.

type recordingObserver struct {
	got []ModelInvocation
}

func (r *recordingObserver) OnModelInvocation(_ context.Context, mi ModelInvocation) {
	r.got = append(r.got, mi)
}

func chatServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

const okCompletion = `{"choices":[{"message":{"role":"assistant","content":"HIGH: a finding"},` +
	`"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":7}}`

// --- AC 01-01: the exported surface must be reachable from another module ---

// TestHooks_ExportedSurfaceHasNoInternalTypes enforces AC 01-01 structurally:
// atcr-enterprise is a separate module, so any internal/ type appearing in an
// exported signature makes the hook unusable no matter how well documented.
func TestHooks_ExportedSurfaceHasNoInternalTypes(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "hooks.go", nil, 0)
	require.NoError(t, err, "cli/hooks.go must exist and parse")

	internalPkgs := map[string]bool{
		"llmclient": true, "fanout": true, "telemetry": true, "log": true,
		"report": true, "circuitbreaker": true, "hookobs": true, "calllog": true,
	}

	var offenders []string
	checkExpr := func(where string, e ast.Expr) {
		ast.Inspect(e, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); ok && internalPkgs[ident.Name] {
				offenders = append(offenders, fmt.Sprintf("%s: %s.%s", where, ident.Name, sel.Sel.Name))
			}
			return true
		})
	}

	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv != nil || !d.Name.IsExported() {
				continue
			}
			checkExpr("func "+d.Name.Name, d.Type)
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || !ts.Name.IsExported() {
					continue
				}
				checkExpr("type "+ts.Name.Name, ts.Type)
			}
		}
	}

	assert.Empty(t, offenders,
		"exported hook surface must reference no internal/ type — a separate module cannot import them")
}

// --- the adapter between the internal and exported payloads ----------------

// TestObserverAdapter_ConvertsEveryField guards the seam where the two payload
// types meet. A field added to one side and forgotten here is a silently empty
// column in the consumer's audit ledger, which no other test would catch.
func TestObserverAdapter_ConvertsEveryField(t *testing.T) {
	obs := &recordingObserver{}
	started := time.Now().UTC()

	temp := 0.2
	maxTok := 4096

	observerAdapter{observer: obs}.OnModelInvocation(context.Background(), hookobs.Invocation{
		Seq:       42,
		RunID:     "2026-07-25_feat-x",
		AgentName: "security-reviewer",
		Stage:     "verify",
		ReviewDir: "out/feat-x",
		Model:     "test/model-a",
		Provider:  "openrouter",
		BaseURL:   "https://gateway.example/v1",
		CodeContext: []hookobs.CodeRef{
			{Path: "a.go", Body: "diff --git a/a.go b/a.go\n"},
			{Path: "", Body: "diff --cc merged.go\n"},
		},
		Prompt: "review this diff",
		Messages: []hookobs.Message{
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "", ToolCalls: []hookobs.ToolCall{{ID: "c1", Name: "read_file", Arguments: `{"path":"a.go"}`}}},
			{Role: "tool", Content: "contents", ToolCallID: "c1"},
		},
		MessagesOffset:    1,
		PromptSHA256:      "abc123",
		PromptBytes:       16,
		Response:          "HIGH: a finding",
		Thinking:          "on",
		ThinkingLevel:     "low",
		ThinkingStyle:     "anthropic",
		PreserveThinking:  "on",
		ResponseToolCalls: []hookobs.ToolCall{{ID: "c2", Name: "run_tests", Arguments: `{}`}},
		FinishReason:      "stop",
		Truncated:         true,
		PromptTokens:      11,
		CompletionTokens:  7,
		CostUSD:           0.000123,
		Temperature:       &temp,
		MaxTokens:         &maxTok,
		Attempts:          2,
		StartedAt:         started,
		Duration:          3 * time.Second,
		Err:               "boom",
	})

	require.Len(t, obs.got, 1)
	assert.Equal(t, ModelInvocation{
		Seq:       42,
		RunID:     "2026-07-25_feat-x",
		AgentName: "security-reviewer",
		Stage:     "verify",
		ReviewDir: "out/feat-x",
		Model:     "test/model-a",
		Provider:  "openrouter",
		BaseURL:   "https://gateway.example/v1",
		CodeContext: []CodeRef{
			{Path: "a.go", Body: "diff --git a/a.go b/a.go\n"},
			{Path: "", Body: "diff --cc merged.go\n"},
		},
		Prompt: "review this diff",
		Messages: []ModelMessage{
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: "", ToolCalls: []ModelToolCall{{ID: "c1", Name: "read_file", Arguments: `{"path":"a.go"}`}}},
			{Role: "tool", Content: "contents", ToolCallID: "c1"},
		},
		MessagesOffset:    1,
		PromptSHA256:      "abc123",
		PromptBytes:       16,
		Response:          "HIGH: a finding",
		Thinking:          "on",
		ThinkingLevel:     "low",
		ThinkingStyle:     "anthropic",
		PreserveThinking:  "on",
		ResponseToolCalls: []ModelToolCall{{ID: "c2", Name: "run_tests", Arguments: `{}`}},
		FinishReason:      "stop",
		Truncated:         true,
		PromptTokens:      11,
		CompletionTokens:  7,
		CostUSD:           0.000123,
		Temperature:       &temp,
		MaxTokens:         &maxTok,
		Attempts:          2,
		StartedAt:         started,
		Duration:          3 * time.Second,
		Err:               "boom",
	}, obs.got[0])
}

// TestObserverAdapter_FieldCountsMatch is the guard that keeps the test above
// honest. That test only catches an unmapped field if someone remembers to add
// it to both literals; this one fails the moment the two structs drift, which
// is the actual risk — a field added to the internal payload and silently never
// surfaced to the consumer.
func TestObserverAdapter_FieldCountsMatch(t *testing.T) {
	assert.Equal(t,
		reflect.TypeOf(hookobs.Invocation{}).NumField(),
		reflect.TypeOf(ModelInvocation{}).NumField(),
		"hookobs.Invocation and cli.ModelInvocation have drifted — map the new field in observerAdapter")
	assert.Equal(t,
		reflect.TypeOf(hookobs.Message{}).NumField(),
		reflect.TypeOf(ModelMessage{}).NumField(),
		"hookobs.Message and cli.ModelMessage have drifted")
	assert.Equal(t,
		reflect.TypeOf(hookobs.ToolCall{}).NumField(),
		reflect.TypeOf(ModelToolCall{}).NumField(),
		"hookobs.ToolCall and cli.ModelToolCall have drifted")
}

// TestObserverAdapter_NoMessagesStaysNil keeps single-shot records free of an
// empty slice that would serialize as [] rather than being omitted.
func TestObserverAdapter_NoMessagesStaysNil(t *testing.T) {
	obs := &recordingObserver{}

	observerAdapter{observer: obs}.OnModelInvocation(context.Background(), hookobs.Invocation{Model: "m"})

	require.Len(t, obs.got, 1)
	assert.Nil(t, obs.got[0].Messages)
}

// --- the review-complete adapter -------------------------------------------

type recordingReviewObserver struct {
	got []ReviewReport
}

func (r *recordingReviewObserver) OnReviewComplete(_ context.Context, rep ReviewReport) {
	r.got = append(r.got, rep)
}

// TestReviewObserverAdapter_ConvertsEveryField is the review-report twin of
// TestObserverAdapter_ConvertsEveryField.
func TestReviewObserverAdapter_ConvertsEveryField(t *testing.T) {
	obs := &recordingReviewObserver{}
	sev := map[string]int{"HIGH": 2, "LOW": 1}

	reviewObserverAdapter{observer: obs}.OnReviewComplete(context.Background(), hookobs.ReviewReport{
		RunID:              "2026-10-26_feat-x",
		ReviewDir:          "out/feat-x",
		Base:               "abc123",
		Head:               "def456",
		PRNumber:           569,
		Partial:            true,
		AgentsTotal:        3,
		AgentsSucceeded:    2,
		AgentsFailed:       1,
		Reconciled:         true,
		Findings:           3,
		FindingsBySeverity: sev,
	})

	require.Len(t, obs.got, 1)
	assert.Equal(t, ReviewReport{
		RunID:              "2026-10-26_feat-x",
		ReviewDir:          "out/feat-x",
		Base:               "abc123",
		Head:               "def456",
		PRNumber:           569,
		Partial:            true,
		AgentsTotal:        3,
		AgentsSucceeded:    2,
		AgentsFailed:       1,
		Reconciled:         true,
		Findings:           3,
		FindingsBySeverity: map[string]int{"HIGH": 2, "LOW": 1},
	}, obs.got[0])

	// The map is the consumer's own copy: writing to it must not reach back.
	obs.got[0].FindingsBySeverity["HIGH"] = 99
	assert.Equal(t, 2, sev["HIGH"], "the adapter must copy FindingsBySeverity, not share it")
}

// TestReviewObserverAdapter_FieldCountsMatch fails the moment the internal and
// exported report drift, as TestObserverAdapter_FieldCountsMatch does.
func TestReviewObserverAdapter_FieldCountsMatch(t *testing.T) {
	assert.Equal(t,
		reflect.TypeOf(hookobs.ReviewReport{}).NumField(),
		reflect.TypeOf(ReviewReport{}).NumField(),
		"hookobs.ReviewReport and cli.ReviewReport have drifted — map the new field in reviewObserverAdapter")
}

// TestReviewObserverAdapter_NilSeverityStaysNil: an unreconciled review has no
// counts, and the adapter must not invent an empty map for it.
func TestReviewObserverAdapter_NilSeverityStaysNil(t *testing.T) {
	obs := &recordingReviewObserver{}

	reviewObserverAdapter{observer: obs}.OnReviewComplete(context.Background(), hookobs.ReviewReport{RunID: "r"})

	require.Len(t, obs.got, 1)
	assert.Nil(t, obs.got[0].FindingsBySeverity)
}

// TestWithHooks_ReviewCompleteRegisteredFires: a registered observer is reached
// through the carrier with the converted report.
func TestWithHooks_ReviewCompleteRegisteredFires(t *testing.T) {
	obs := &recordingReviewObserver{}
	ctx := withHooks(context.Background(), Hooks{ReviewComplete: obs}, &bytes.Buffer{})

	hookobs.ReviewComplete(ctx, hookobs.ReviewReport{RunID: "r1", PRNumber: 7})

	require.Len(t, obs.got, 1)
	assert.Equal(t, "r1", obs.got[0].RunID)
	assert.Equal(t, 7, obs.got[0].PRNumber)
}

// TestWithHooks_ZeroHooksAttachesNoReviewObserver: a zero Hooks must leave the
// review slot untouched. A review observer already on ctx stands in for "what
// was there before"; if withHooks attached anything (even an adapter around a
// nil observer) it would shadow this one and the call would not arrive.
func TestWithHooks_ZeroHooksAttachesNoReviewObserver(t *testing.T) {
	var stderr bytes.Buffer
	below := &recordingReviewObserver{}
	base := hookobs.WithReviewObserver(context.Background(), reviewObserverAdapter{observer: below}, &stderr)

	ctx := withHooks(base, Hooks{}, &stderr)

	require.NotPanics(t, func() { hookobs.ReviewComplete(ctx, hookobs.ReviewReport{RunID: "r"}) })
	assert.Len(t, below.got, 1, "a zero Hooks must not attach a review observer")
	assert.Empty(t, stderr.String())
}

// TestWithHooks_ModelOnlyAttachesNoReviewObserver: registering only the model
// observer must not attach a review observer either.
func TestWithHooks_ModelOnlyAttachesNoReviewObserver(t *testing.T) {
	var stderr bytes.Buffer
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: &recordingObserver{}}, &stderr)

	require.NotPanics(t, func() { hookobs.ReviewComplete(ctx, hookobs.ReviewReport{RunID: "r"}) })
	assert.Empty(t, stderr.String(), "no review observer means nothing to call and nothing to report")
}

// --- production wiring -----------------------------------------------------

// TestNewCompleter_InstallsDecoratorWhenHookRegistered covers the function the
// production call sites actually call. Without it, rewriting newCompleter's
// body to `return llmclient.New()` — removing observation from every command in
// the binary — would leave the rest of the suite green.
func TestNewCompleter_InstallsDecoratorWhenHookRegistered(t *testing.T) {
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: &recordingObserver{}}, &bytes.Buffer{})

	c := newCompleter(ctx)

	_, isBare := c.(*llmclient.Client)
	assert.False(t, isBare, "newCompleter must install the observing decorator when a hook is registered")
}

// TestNewCompleter_NoHookYieldsBareClient: a context that never went through
// withHooks carries no observer, so the client is not wrapped.
func TestNewCompleter_NoHookYieldsBareClient(t *testing.T) {
	c := newCompleter(context.Background())

	_, isClient := c.(*llmclient.Client)
	assert.True(t, isClient, "without withHooks the engine must get the *llmclient.Client itself")
}

// --- the call log beside the wrapper's observer ----------------------------

// reviewCall makes one model call as an agent of the review in dir. It never
// stops the test, so it can run off the test's own goroutine.
func reviewCall(t *testing.T, ctx context.Context, c fanout.Completer, baseURL, dir, model string) {
	t.Helper()
	maxTokens := 4096
	out, err := c.Complete(hookobs.WithCall(ctx, hookobs.Call{ReviewDir: dir}), llmclient.Invocation{
		BaseURL:   baseURL,
		APIKeyEnv: "ATCR_HOOKS_TEST_KEY",
		Model:     model,
		MaxTokens: &maxTokens,
	})
	assert.NoError(t, err)
	assert.Equal(t, "HIGH: a finding", out, "observing a call must not change its result")
}

// readCallLog returns the records in dir's call log.
func readCallLog(t *testing.T, dir string) []calllog.Record {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, calllog.FileName))
	require.NoError(t, err)
	var recs []calllog.Record
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var rec calllog.Record
		require.NoError(t, json.Unmarshal([]byte(line), &rec))
		recs = append(recs, rec)
	}
	return recs
}

// loggedModels returns the model of each record in dir's call log.
func loggedModels(t *testing.T, dir string) []string {
	t.Helper()
	var models []string
	for _, rec := range readCallLog(t, dir) {
		models = append(models, rec.Model)
	}
	return models
}

// observerFunc adapts a function to ModelInvocationObserver.
type observerFunc func(context.Context, ModelInvocation)

func (f observerFunc) OnModelInvocation(ctx context.Context, mi ModelInvocation) { f(ctx, mi) }

// TestWithHooks_CallLogWithoutWrapper: the stock binary registers no hook, and
// its calls are still logged.
func TestWithHooks_CallLogWithoutWrapper(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	var stderr bytes.Buffer
	ctx := withHooks(context.Background(), Hooks{}, &stderr)

	reviewCall(t, ctx, newCompleter(ctx), srv.URL, dir, "test/model-a")

	recs := readCallLog(t, dir)
	require.Len(t, recs, 1)
	assert.Equal(t, "test/model-a", recs[0].Model)
	assert.Equal(t, 11, recs[0].PromptTokens)
	assert.Empty(t, stderr.String())
}

// TestWithHooks_WrapperFirstThenCallLog: both see the call exactly once, the
// wrapper's observer before the log has written anything.
func TestWithHooks_WrapperFirstThenCallLog(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	var got []ModelInvocation
	obs := observerFunc(func(_ context.Context, mi ModelInvocation) {
		got = append(got, mi)
		assert.NoFileExists(t, filepath.Join(dir, calllog.FileName), "the wrapper's observer must run first")
	})
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &bytes.Buffer{})

	reviewCall(t, ctx, newCompleter(ctx), srv.URL, dir, "test/model-a")

	recs := readCallLog(t, dir)
	require.Len(t, got, 1)
	require.Len(t, recs, 1)
	assert.Equal(t, got[0].Seq, recs[0].Seq, "both must describe the same call")
}

// TestWithHooks_CallLogFailureLeavesWrapperAlone: a log that cannot be written
// warns once, and the wrapper still gets every call.
func TestWithHooks_CallLogFailureLeavesWrapperAlone(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, calllog.FileName), 0o700))
	obs := &recordingObserver{}
	var stderr bytes.Buffer
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &stderr)
	c := newCompleter(ctx)

	reviewCall(t, ctx, c, srv.URL, dir, "test/model-a")
	reviewCall(t, ctx, c, srv.URL, dir, "test/model-b")

	require.Len(t, obs.got, 2)
	assert.Equal(t, "test/model-b", obs.got[1].Model)
	assert.Equal(t, 1, strings.Count(stderr.String(), "call log off"), stderr.String())
}

// TestWithHooks_WrapperPanicStillLogs: the seam reports the wrapper's panic as
// it always did, and the call is logged all the same.
func TestWithHooks_WrapperPanicStillLogs(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	obs := observerFunc(func(context.Context, ModelInvocation) { panic("wrapper broke") })
	var stderr bytes.Buffer
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &stderr)

	reviewCall(t, ctx, newCompleter(ctx), srv.URL, dir, "test/model-a")

	assert.Len(t, readCallLog(t, dir), 1)
	assert.Equal(t, "atcr: audit hook panicked, continuing without it: wrapper broke\n", stderr.String())
}

// TestWithHooks_WrapperCannotEditTheRecord: the wrapper owns what it is given,
// so writing through its pointers must not reach the log's copy.
func TestWithHooks_WrapperCannotEditTheRecord(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	dir := t.TempDir()
	obs := observerFunc(func(_ context.Context, mi ModelInvocation) { *mi.MaxTokens = -1 })
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &bytes.Buffer{})

	reviewCall(t, ctx, newCompleter(ctx), srv.URL, dir, "test/model-a")

	recs := readCallLog(t, dir)
	require.Len(t, recs, 1)
	require.NotNil(t, recs[0].MaxTokens)
	assert.Equal(t, 4096, *recs[0].MaxTokens)
}

// TestMain_ServeSharesOneCallLog runs the stock `atcr serve` up to the engine.
// The engine reviews with the completer serve hands it, and verify and debate
// build their own from the context. Both must reach one process-wide writer:
// each review gets its own file, and a folder that cannot be written is
// reported once, not once per completer.
func TestMain_ServeSharesOneCallLog(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	t.Setenv("ATCR_TELEMETRY", "0")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	oldStdin, oldArgs, oldServe := os.Stdin, os.Args, serveFn
	t.Cleanup(func() {
		os.Stdin, os.Args, serveFn = oldStdin, oldArgs, oldServe
		_ = r.Close()
		_ = w.Close()
	})
	os.Stdin, os.Args = r, []string{"atcr", "serve"}

	dirA, dirB, broken := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(broken, calllog.FileName), 0o700))
	served := false
	serveFn = func(ctx context.Context, _ string, review fanout.Completer, _ *slog.Logger) error {
		served = true
		verify := newCompleter(ctx)
		// Serve runs its tools side by side, so the calls are released together.
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, call := range []struct {
			completer  fanout.Completer
			dir, model string
		}{
			{review, dirA, "test/review-a"},
			{review, dirB, "test/review-b"},
			{verify, dirA, "test/verify-a"},
			{review, broken, "test/review-c"},
			{verify, broken, "test/verify-c"},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				reviewCall(t, ctx, call.completer, srv.URL, call.dir, call.model)
			}()
		}
		close(start)
		wg.Wait()
		return nil
	}

	var stdout, stderr bytes.Buffer
	require.Equal(t, 0, Main(context.Background(), &stdout, &stderr), stderr.String())

	require.True(t, served)
	assert.Empty(t, stdout.String(), "stdout belongs to the MCP protocol")
	// Concurrent calls finish in any order, so each log is compared as a set.
	assert.ElementsMatch(t, []string{"test/review-a", "test/verify-a"}, loggedModels(t, dirA))
	assert.ElementsMatch(t, []string{"test/review-b"}, loggedModels(t, dirB))
	assert.Equal(t, 1, strings.Count(stderr.String(), "call log off"), stderr.String())
}

// TestNewCompleter_SatisfiesCompleterFamily guards the subtlest failure mode:
// the engine picks its call path by type assertion (MetaCompleter first, then
// UsageCompleter, then plain Complete; ChatCompleter for tool-enabled agents).
// A decorator implementing only Complete would silently downgrade every agent
// to the no-usage, no-truncation path — the hook would still fire, but with
// zero token counts, making the audit record structurally wrong rather than
// visibly broken.
func TestNewCompleter_SatisfiesCompleterFamily(t *testing.T) {
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: &recordingObserver{}}, &bytes.Buffer{})

	c := newCompleter(ctx)

	_, isUsage := c.(fanout.UsageCompleter)
	_, isMeta := c.(fanout.MetaCompleter)
	_, isChat := c.(fanout.ChatCompleter)
	assert.True(t, isUsage, "decorator must satisfy fanout.UsageCompleter")
	assert.True(t, isMeta, "decorator must satisfy fanout.MetaCompleter")
	assert.True(t, isChat, "decorator must satisfy fanout.ChatCompleter")
}

// TestNewCompleter_ObservesRealInvocation closes the loop end to end: a
// completer obtained the way production obtains it, driven against a real
// provider stub, must deliver a populated exported observation.
func TestNewCompleter_ObservesRealInvocation(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	obs := &recordingObserver{}
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &bytes.Buffer{})

	// Driven through CompleteWithMeta because that is the path the fan-out
	// engine actually selects (it type-asserts MetaCompleter first), and it is
	// the only single-shot path that carries token usage.
	mc, ok := newCompleter(ctx).(fanout.MetaCompleter)
	require.True(t, ok, "the production seam must expose the engine's preferred path")

	comp, err := mc.CompleteWithMeta(ctx, llmclient.Invocation{
		BaseURL:   srv.URL,
		APIKeyEnv: "ATCR_HOOKS_TEST_KEY",
		Model:     "test/model-a",
		Prompt:    "review this diff",
	})
	require.NoError(t, err)
	require.Equal(t, "HIGH: a finding", comp.Content)

	require.Len(t, obs.got, 1, "the production seam must observe the invocation exactly once")
	assert.Equal(t, "test/model-a", obs.got[0].Model)
	assert.Equal(t, "review this diff", obs.got[0].Prompt)
	assert.Equal(t, "HIGH: a finding", obs.got[0].Response)
	assert.Equal(t, 11, obs.got[0].PromptTokens)
}

// TestNewCompleter_StyleAloneRecordsNoThinkingStyle pins that the exported
// record inherits the hookobs gate: a style with no thinking or level sent no
// thinking field, so cli.ModelInvocation reports no style.
func TestNewCompleter_StyleAloneRecordsNoThinkingStyle(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	obs := &recordingObserver{}
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &bytes.Buffer{})

	mc, ok := newCompleter(ctx).(fanout.MetaCompleter)
	require.True(t, ok)
	_, err := mc.CompleteWithMeta(ctx, llmclient.Invocation{
		BaseURL:       srv.URL,
		APIKeyEnv:     "ATCR_HOOKS_TEST_KEY",
		Model:         "test/model-a",
		Prompt:        "review this diff",
		ThinkingStyle: "qwen",
	})
	require.NoError(t, err)

	require.Len(t, obs.got, 1)
	assert.Empty(t, obs.got[0].ThinkingStyle)
}

// --- AC 01-03: default behaviour compatibility -----------------------------

// TestMainWithHooks_ZeroHooks_MatchesMain is AC 01-03's regression gate: with
// no hook registered the new entry point must be byte-for-byte
// indistinguishable from cli.Main on stdout, stderr, and exit code.
func TestMainWithHooks_ZeroHooks_MatchesMain(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "version", args: []string{"atcr", "--version"}},
		{name: "help", args: []string{"atcr", "--help"}},
		{name: "unknown subcommand", args: []string{"atcr", "definitely-not-a-command"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			origArgs := os.Args
			t.Cleanup(func() { os.Args = origArgs })

			os.Args = tc.args
			var mainOut, mainErr bytes.Buffer
			mainCode := Main(context.Background(), &mainOut, &mainErr)

			os.Args = tc.args
			var hookOut, hookErr bytes.Buffer
			hookCode := MainWithHooks(context.Background(), &hookOut, &hookErr, Hooks{})

			assert.Equal(t, mainCode, hookCode, "exit code must be unchanged")
			assert.Equal(t, mainOut.String(), hookOut.String(), "stdout must be byte-for-byte unchanged")
			assert.Equal(t, mainErr.String(), hookErr.String(), "stderr must be byte-for-byte unchanged")
		})
	}
}

// --- structural coverage guards --------------------------------------------

// observedClientAllowlist names the non-test files permitted to call
// llmclient.New() directly. Everything else must route through
// hookobs.Wrap/newCompleter or its model calls are invisible to the audit
// trail.
//
//   - cli/hooks.go and internal/hookobs/hookobs.go: the seam itself.
//   - internal/verify/{pipeline,executor}.go and internal/debate/debate.go:
//     these call llmclient.New() *inside* hookobs.Wrap(...), so they are
//     observed. TestHooks_AllowlistedSitesActuallyWrap verifies that rather
//     than taking it on trust.
//   - cli/doctor.go: structurally out of scope. `atcr doctor` is a provider
//     self-test that hands its client to internal/doctor's own completer
//     interface and never enters the fan-out engine, so a doctor run produces
//     no observations. Documented on cli.Hooks.ModelInvocation.
var observedClientAllowlist = map[string]bool{
	"cli/hooks.go":                true,
	"internal/hookobs/hookobs.go": true,
	"internal/verify/pipeline.go": true,
	"internal/verify/executor.go": true,
	"internal/debate/debate.go":   true,
	"cli/doctor.go":               true,
}

// TestHooks_ModelClientsAreObserved walks the whole module's AST for
// llmclient.New() calls and requires each one to be either allowlisted above or
// lexically wrapped in hookobs.Wrap(...). This replaces an earlier substring
// scan over cli/*.go that could not see the real gap: verify, debate, and the
// fix executor each built their own unobserved client, so `atcr review
// --verify/--debate/--auto-fix` produced no audit records at all.
func TestHooks_ModelClientsAreObserved(t *testing.T) {
	root := ".."
	fset := token.NewFileSet()
	var offenders []string

	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			name := info.Name()
			// TD cli/hooks_test.go:381: skip dot-prefixed directories the same way
			// `go ./...` does — tool state (`.git`, caches, scratch dirs) is not
			// module source, and a stray llmclient.New() there is not a real gap.
			if strings.HasPrefix(name, ".") || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))
		if observedClientAllowlist[rel] {
			return nil
		}
		file, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return nil // unparseable files are not this test's concern
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "New" {
				return true
			}
			if ident, ok := sel.X.(*ast.Ident); !ok || ident.Name != "llmclient" {
				return true
			}
			offenders = append(offenders, fmt.Sprintf("%s:%d", rel, fset.Position(call.Pos()).Line))
			return true
		})
		return nil
	})
	require.NoError(t, err)

	assert.Empty(t, offenders,
		"these sites build an unobserved model client; wrap them in hookobs.Wrap(ctx, ...) "+
			"or add them to observedClientAllowlist with a reason")
}

// TestHooks_AllowlistedSitesActuallyWrap keeps the allowlist honest for the
// three packages listed as "wrapped, not exempt": if verify or debate ever
// stops wrapping, the allowlist would otherwise hide the regression.
func TestHooks_AllowlistedSitesActuallyWrap(t *testing.T) {
	for _, rel := range []string{
		"internal/verify/pipeline.go",
		"internal/verify/executor.go",
		"internal/debate/debate.go",
	} {
		src, err := os.ReadFile(filepath.Join("..", rel))
		require.NoError(t, err, "allowlist names a file that no longer exists: %s", rel)
		assert.Contains(t, string(src), "hookobs.Wrap(",
			"%s is allowlisted on the grounds that it wraps its client — it no longer does", rel)
	}
}

// TestHooks_DoctorExemptionIsStillAccurate asserts the assumption the doctor
// exemption rests on: internal/doctor does not route through internal/fanout,
// so this seam structurally cannot observe it. An earlier version of this test
// read cli/doctor.go, which is not where that assumption lives and would have
// stayed green through exactly the regression it claimed to catch.
func TestHooks_DoctorExemptionIsStillAccurate(t *testing.T) {
	entries, err := filepath.Glob(filepath.Join("..", "internal", "doctor", "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, entries, "internal/doctor must exist for its exemption to mean anything")

	fset := token.NewFileSet()
	for _, path := range entries {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		require.NoError(t, perr)
		for _, imp := range file.Imports {
			assert.NotEqual(t, `"github.com/samestrin/atcr/internal/fanout"`, imp.Path.Value,
				"%s now imports fanout — revisit the doctor coverage exemption in cli/hooks.go", path)
		}
	}
}

// --- identity stamping at the cli call sites -------------------------------

// TestNewCompleter_CarriesCallIdentity: cli stamps the run id and stage before
// building the completer, and the decorator must resolve that identity per
// invocation. This is what ties a record back to the review that produced it.
func TestNewCompleter_CarriesCallIdentity(t *testing.T) {
	srv := chatServer(t, http.StatusOK, okCompletion)
	t.Setenv("ATCR_HOOKS_TEST_KEY", "sk-test-not-a-real-key")
	obs := &recordingObserver{}
	ctx := withHooks(context.Background(), Hooks{ModelInvocation: obs}, &bytes.Buffer{})
	ctx = hookobs.WithCall(ctx, hookobs.Call{RunID: "2026-07-25_feat-x", Stage: "resume"})

	_, err := newCompleter(ctx).Complete(ctx, llmclient.Invocation{
		BaseURL:   srv.URL,
		APIKeyEnv: "ATCR_HOOKS_TEST_KEY",
		Model:     "test/model-a",
	})
	require.NoError(t, err)

	require.Len(t, obs.got, 1)
	assert.Equal(t, "2026-07-25_feat-x", obs.got[0].RunID)
	assert.Equal(t, "resume", obs.got[0].Stage)
}

// stampedStages lists the cli call sites that must attach a stage, with the
// value each is documented to use on cli.Hooks.ModelInvocation. A site that
// stops stamping (or stamps an undocumented value) makes its model calls
// unattributable in an audit ledger, which is invisible at runtime.
var stampedStages = map[string]string{
	"review.go":    "review",
	"resume.go":    "resume",
	"benchmark.go": "benchmark",
}

// TestHooks_CLICallSitesStampAStage checks each cli entry point stamps the
// stage it is documented to.
//
// This is a source-text check and its limits are worth stating: it proves the
// stamp is written, NOT that the stamped context reaches the model call. A site
// that built the context and then passed cmd.Context() onward would still pass
// here — which is exactly the defect the MCP review path shipped with. The
// All three sites need a git repo, project config, and a live provider to drive
// end to end. A cwd-mutating test was tried and withdrawn: t.Chdir in this
// package is genuinely hazardous (see the guard in cli/range_test.go's
// initGitRepo), and a test that can corrupt the developer's repository is a
// worse trade than a weaker assertion. The stamped context IS covered
// behaviourally where it can be done safely — internal/fanout, internal/verify,
// internal/debate and internal/mcp each drive their real path.
func TestHooks_CLICallSitesStampAStage(t *testing.T) {
	for file, stage := range stampedStages {
		src, err := os.ReadFile(file)
		require.NoError(t, err, "call site %s no longer exists", file)
		assert.Contains(t, string(src), `hookobs.Call{`,
			"%s must stamp audit call identity", file)
		assert.Contains(t, string(src), `Stage: "`+stage+`"`,
			"%s must stamp the documented stage %q", file, stage)
	}
}

// TestHooks_StampedStagesAreDocumented keeps the enumeration on
// cli.Hooks.ModelInvocation in step with what the code actually emits, so a
// consumer switching on Stage is not surprised by an undocumented value.
func TestHooks_StampedStagesAreDocumented(t *testing.T) {
	src, err := os.ReadFile("hooks.go")
	require.NoError(t, err)
	doc := string(src)

	for _, stage := range []string{"review", "resume", "verify", "autofix", "debate", "benchmark"} {
		assert.Contains(t, doc, `"`+stage+`"`,
			"stage %q is emitted but not documented on the exported Stage field", stage)
	}
}

// --- the fix-applied adapter -----------------------------------------------

// TestFixObserverAdapter_ConvertsEveryField: the exported report carries the
// run id and each file's path and diff, in order, in a slice the consumer owns.
func TestFixObserverAdapter_ConvertsEveryField(t *testing.T) {
	obs := &recordingFixObserver{}
	files := []hookobs.FixedFile{{Path: "a.go", Diff: "d1"}, {Path: "b/c.go", Diff: "d2"}}

	fixObserverAdapter{observer: obs}.OnFixApplied(context.Background(), hookobs.FixReport{RunID: "r1", Files: files})

	require.Len(t, obs.got, 1)
	assert.Equal(t, FixApplied{RunID: "r1", Files: []AppliedFile{{Path: "a.go", Diff: "d1"}, {Path: "b/c.go", Diff: "d2"}}}, obs.got[0])
	obs.got[0].Files[0].Path = "changed"
	assert.Equal(t, "a.go", files[0].Path, "the adapter must copy Files, not share it")
}

// TestFixObserverAdapter_FieldCountsMatch fails the moment the internal and
// exported shapes drift.
func TestFixObserverAdapter_FieldCountsMatch(t *testing.T) {
	assert.Equal(t, reflect.TypeOf(hookobs.FixReport{}).NumField(), reflect.TypeOf(FixApplied{}).NumField(),
		"hookobs.FixReport and cli.FixApplied have drifted — map the new field in fixObserverAdapter")
	assert.Equal(t, reflect.TypeOf(hookobs.FixedFile{}).NumField(), reflect.TypeOf(AppliedFile{}).NumField(),
		"hookobs.FixedFile and cli.AppliedFile have drifted — map the new field in fixObserverAdapter")
}

// TestWithHooks_ZeroHooksAttachesNoFixObserver: as for the review observer, a
// zero Hooks must not shadow a fix observer already on ctx.
func TestWithHooks_ZeroHooksAttachesNoFixObserver(t *testing.T) {
	var stderr bytes.Buffer
	below := &recordingFixObserver{}
	base := hookobs.WithFixObserver(context.Background(), fixObserverAdapter{observer: below}, &stderr)

	ctx := withHooks(base, Hooks{}, &stderr)

	require.NotPanics(t, func() { hookobs.FixApplied(ctx, hookobs.FixReport{RunID: "r"}) })
	assert.Len(t, below.got, 1, "a zero Hooks must not attach a fix observer")
	assert.Empty(t, stderr.String())
}
