// Package hookobs carries a caller-supplied model-invocation observer on the
// request context and decorates the LLM client so every model call is reported
// exactly once.
//
// It exists as its own low-level package for a structural reason. The public
// cli package owns the exported hook API (cli.Hooks, cli.MainWithHooks), but
// model invocations do not all originate under cli: internal/verify's skeptics,
// its fix executor, and internal/debate's seats each construct their own client
// and call providers directly. Those packages cannot import cli — cli imports
// them — so the context key and the decorator have to live below all of them.
// internal/fanout imports it too, to stamp the agent identity at the same
// chokepoint that attaches the circuit-breaker provider. The layering rule is
// therefore not "leaf" but "imports nothing above llmclient and
// circuitbreaker", which keeps it usable from any current or future call site
// without a cycle.
//
// The payoff is that observation resolves from the context at the point a
// client is built, rather than being threaded through every call site as a
// parameter. A new model-invocation site is covered by calling Wrap; it cannot
// silently bypass observation by forgetting to forward an argument, which is
// the failure mode that left verify/debate uncovered in the first place.
//
// This package deliberately defines its own payload type rather than importing
// the exported one: the dependency has to point this way (cli depends on
// hookobs), and cli adapts between the two.
package hookobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/samestrin/atcr/internal/circuitbreaker"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/registry"
)

// Invocation is one observed model call. It mirrors the exported
// cli.ModelInvocation; cli converts between the two.
//
// SENSITIVE DATA: Prompt and Response hold the model exchange verbatim. This
// package applies no masking beyond stripping credentials from the endpoint.
// One deliberate omission: Messages flattens away the replayed assistant
// reasoning members (reasoning_content, reasoning, reasoning_details,
// thinking_blocks) that any tool-loop agent whose provider returned reasoning
// sends on every tool-loop turn after the first — declared thinking or not
// (replay is independent of thinking declaration; docs/registry.md,
// "Reasoning replay") — so the record is NOT a byte-faithful wire body, and
// its most sensitive content (chain-of-thought) is present on the wire but
// absent from Messages.
type Invocation struct {
	// Seq is a process-wide monotonic sequence number assigned when the call
	// completes. The engine runs agents concurrently and `atcr serve` runs
	// concurrent detached reviews, so wall-clock timestamps alone do not give a
	// consumer a total order over an interleaved stream.
	//
	// Delivery order may differ from Seq order: two concurrent calls can take
	// sequence numbers and then reach the observer in the opposite order. Sort
	// by Seq; do not treat the order records arrive in (or are appended in) as
	// the sequence.
	Seq int64
	// RunID, AgentName, and Stage identify which unit of work this call belongs
	// to. Without them an observer receives a flat interleaved stream it cannot
	// group into a per-run record. Each is best-effort: a layer contributes what
	// it knows, so a call made outside a review may carry none of them.
	RunID     string
	AgentName string
	Stage     string
	// ReviewDir is the folder the review's artifacts are written to, empty for
	// a call made outside a review. It is not derivable from RunID: the two
	// diverge under --output-dir.
	ReviewDir string

	// CodeContext is the per-file payload this invocation was sent, split by
	// the canonical payload parser. It is nil when the call carried no
	// file-shaped payload — a tool-loop turn, a non-diff payload mode the
	// parser cannot attribute, or a call made outside a review.
	CodeContext []CodeRef

	Model    string
	Provider string
	BaseURL  string
	Prompt   string
	Messages []Message
	// MessagesOffset is how many leading Messages an earlier call of the same
	// tool loop already sent, so Messages[MessagesOffset:] is what this turn
	// added. Messages itself is always whole. It is always within the bounds of
	// Messages, and zero when the whole history is new.
	MessagesOffset int
	// PromptSHA256 is the hex digest of the request's Prompt and raw messages
	// (see promptDigest). It is set on every call, including a visual one whose
	// content is multimodal parts that Messages does not carry, so equal
	// digests mean the same prompt was sent again.
	PromptSHA256 string
	// PromptBytes is the size of the text PromptSHA256 covers (see promptBytes).
	// Like the digest it counts multimodal parts, so a visual call is not zero.
	PromptBytes int
	Response    string
	// ResponseFormat is the declared JSON output mode the request carried
	// ("json_object" when the agent declared response_format, empty otherwise).
	// A provider 400 caused by the declaration is otherwise indistinguishable
	// from any other failure: without it the record cannot answer "what output
	// contract was this call made under".
	ResponseFormat string
	// Thinking, ThinkingLevel, ThinkingStyle, and PreserveThinking are the
	// agent's declared thinking keys, copied verbatim (empty when undeclared),
	// so a record can answer "what reasoning setting was this call made under".
	// ThinkingStyle is empty unless Thinking or ThinkingLevel is set: a style
	// alone sends no field (registry.ThinkingDeclared).
	Thinking         string
	ThinkingLevel    string
	ThinkingStyle    string
	PreserveThinking string
	// ResponseToolCalls is the tool calls the assistant requested on this turn.
	// A tool-enabled agent's "response" is frequently a tool call with no text
	// at all, so a record omitting these would misreport the exchange.
	ResponseToolCalls []ToolCall
	FinishReason      string
	Truncated         bool
	PromptTokens      int
	CompletionTokens  int
	// CostUSD is the estimated cost from the provider-reported token counts. It
	// is computed here because the rate table lives in an internal package that
	// an external consumer cannot reach. Zero when the model is not in the rate
	// table or the provider reported no usage.
	CostUSD float64
	// Temperature and MaxTokens are the sampling parameters the call was made
	// with; nil means the provider default applied. A record of a model
	// interaction that omits them cannot answer "what settings produced this".
	Temperature *float64
	MaxTokens   *int
	// Attempts is the number of HTTP round-trips the call actually took,
	// retries included. Duration spans all of them.
	Attempts  int
	StartedAt time.Time
	Duration  time.Duration
	Err       string
}

// CodeRef is one file's contribution to the payload an invocation was sent —
// or, with an empty Path, the engine-rendered prefix that belongs to no single
// file (see Path).
//
// This is the type the engine actually POPULATES (codeContextFor, internal/fanout/review.go:3635);
// cli.CodeRef is the export DTO adapted from it (cli/hooks.go:341). The Path
// contract below is stated on both deliberately — a consumer redacting by Path may
// hold either one, and the hazard it describes belongs wherever the value does.
//
// Body is a substring of the rendered payload, not a copy, so carrying these
// through the engine costs no additional allocation.
//
// SENSITIVE DATA: Body is source code. It is the same content the prompt
// carries, structured — see Invocation's warning.
type CodeRef struct {
	// Path is the file the content came from, relative to the repository root.
	//
	// It is EMPTY on the ORDINARY range review, not only in rare unattributable
	// cases. The engine prepends its synthetic sections — the claim ledger and the
	// Context Definitions block — above the first per-file marker, and that prefix
	// is reported as a record of its own with no path
	// (internal/payload/rendered.go:83-86). A section that genuinely cannot be
	// attributed to one file (a combined/merge diff, say) is reported the same way;
	// the Body is still reported either way, because an unattributed record is worth
	// more to an auditor than a missing one.
	//
	// That empty-Path record is also the one MOST likely to need redaction: its Body
	// is not one file's source but retrieved snippets drawn from files the diff never
	// touched, plus commit prose. A consumer that redacts or routes by Path must treat
	// the empty path as "engine-rendered, out-of-diff content" rather than as an
	// unknown rare case, or it silently under-redacts the largest sensitive record in
	// the payload.
	Path string
	// Body is this file's slice of the payload, verbatim and untruncated.
	Body string
}

// ToolCall is one model-requested tool invocation, flattened for export.
// Arguments is the tool's argument object as JSON, normalised to the decoded
// form so it does not vary with the provider's encoding.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Message is one chat message in a multi-turn invocation, with a nil
// (content:null) assistant tool-call turn flattened to an empty string.
// Replayed assistant reasoning members are deliberately dropped here — see
// the SENSITIVE DATA note on Invocation.
type Message struct {
	Role    string
	Content string
	// ToolCalls is present on an assistant turn that requested tools;
	// ToolCallID ties a role:"tool" result back to the call that produced it.
	// Without both, a multi-turn record cannot be reassembled into the exchange
	// that actually happened.
	ToolCalls  []ToolCall
	ToolCallID string
}

// Observer receives one call per model invocation. Implementations must be safe
// for concurrent use: the fan-out engine runs reviewer agents in parallel.
//
// The context is the one the model call itself was made with, so an observer
// doing I/O (writing to a network sink, say) can honour the run's cancellation
// and deadline rather than outliving it.
type Observer interface {
	OnModelInvocation(context.Context, Invocation)
}

// state is what travels on the context. stderr is carried alongside the
// observer so the panic report goes to the writer the caller supplied.
type state struct {
	observer Observer
	stderr   io.Writer
	// stderrMu serializes panic-path writes to stderr. It lives here rather
	// than on the decorator because Wrap is called at several independent sites
	// (cli, verify's pipeline and fix executor, debate), each producing its own
	// decorator around the SAME caller-supplied writer. A per-decorator lock
	// would leave those writing concurrently — under `atcr serve`, two parallel
	// verify/debate tool calls do exactly that.
	stderrMu *sync.Mutex
}

type ctxKey struct{}

// Call identifies the unit of work an invocation belongs to. Layers contribute
// what they know — cli sets RunID and Stage, the fan-out engine sets AgentName,
// verify/debate/the fix executor set Stage — and WithCall merges rather than
// replaces so a later layer cannot erase an earlier one's contribution.
type Call struct {
	RunID     string
	AgentName string
	Stage     string
	// ReviewDir is the folder the review's artifacts are written to.
	ReviewDir string
	// MessagesOffset is how many leading messages of the next Chat call were
	// already sent by an earlier turn. Only a tool loop sets it.
	MessagesOffset int
	// CodeContext is the per-file payload the unit of work was built over. Only
	// the fan-out engine sets it, at the same chokepoint as AgentName, because
	// only it knows which slice of the diff this agent received.
	CodeContext []CodeRef
}

type callKey struct{}

// WithCall merges c into any Call already on ctx. The fields merge with
// deliberately different rules, because they answer different questions:
//
//   - RunID is OUTERMOST-WINS: once set it is never overwritten. The outermost
//     layer knows the real review id; inner layers only have the review
//     directory to work from, and those diverge under --output-dir (the id
//     stays the derived ReviewID while the directory is the operator's path).
//     Letting an inner layer overwrite would split one review's records across
//     two ids — the exact correlation failure this field exists to prevent.
//     An inner layer's RunID still applies when there is no outer one, which is
//     the standalone `atcr verify` / `atcr debate` case.
//   - ReviewDir is OUTERMOST-WINS, like RunID: one review's records belong in
//     one folder, whichever stage made the call.
//   - Stage is INNERMOST-WINS: inner layers legitimately refine it, so a
//     review that chains into --verify reports "verify" for those calls.
//   - AgentName is INNERMOST-WINS: only the fan-out engine sets it.
//   - CodeContext is INNERMOST-WINS, for the same reason as AgentName: only the
//     fan-out engine sets it, and a chunked agent's slice of the diff is more
//     specific than anything an outer layer could supply.
//   - MessagesOffset is INNERMOST-WINS: each tool-loop turn stamps its own. Zero
//     reads as unset, so a turn that restarts the history must stamp a context
//     that never carried an offset.
//
// An empty field never overwrites a set one, so a layer contributing nothing
// cannot erase what an earlier layer knew.
func WithCall(ctx context.Context, c Call) context.Context {
	if ctx == nil {
		return ctx
	}
	merged := CallFrom(ctx)
	if merged.RunID == "" {
		merged.RunID = c.RunID
	}
	if merged.ReviewDir == "" {
		merged.ReviewDir = c.ReviewDir
	}
	if c.AgentName != "" {
		merged.AgentName = c.AgentName
	}
	if c.Stage != "" {
		merged.Stage = c.Stage
	}
	if len(c.CodeContext) > 0 {
		merged.CodeContext = c.CodeContext
	}
	if c.MessagesOffset != 0 {
		merged.MessagesOffset = c.MessagesOffset
	}
	return context.WithValue(ctx, callKey{}, merged)
}

// CallFrom returns the Call attached to ctx, or its zero value. Exported so the
// layers that stamp identity can be tested against the production path.
func CallFrom(ctx context.Context) Call {
	if ctx == nil {
		return Call{}
	}
	c, _ := ctx.Value(callKey{}).(Call)
	return c
}

// seq assigns each observation a process-wide monotonic sequence number.
var seq atomic.Int64

// NewContext returns ctx carrying obs, to be picked up by Wrap wherever a
// client is constructed. A nil observer is stored as-is and Wrap treats it as
// "no observation", so callers need not branch.
func NewContext(ctx context.Context, obs Observer, stderr io.Writer) context.Context {
	if ctx == nil {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, state{observer: obs, stderr: stderr, stderrMu: &sync.Mutex{}})
}

// fromContext returns the observer attached to ctx, if any.
func fromContext(ctx context.Context) (state, bool) {
	if ctx == nil {
		return state{}, false
	}
	s, ok := ctx.Value(ctxKey{}).(state)
	return s, ok
}

// ReviewReport is the summary of one completed review. It mirrors the exported
// cli.ReviewReport; cli converts between the two. It lives here, below cli,
// because internal/mcp fires it too and cannot import cli.
type ReviewReport struct {
	// RunID is the review id; ReviewDir is the directory its artifacts were
	// written to. They diverge under --output-dir.
	RunID     string
	ReviewDir string
	// Base and Head are the resolved range SHAs; PRNumber is 0 when the review
	// was not run for a pull request.
	Base     string
	Head     string
	PRNumber int
	// Partial and the Agents counts come from the fan-out summary: Partial is
	// true when at least one agent failed but at least one succeeded.
	Partial         bool
	AgentsTotal     int
	AgentsSucceeded int
	AgentsFailed    int
	// Reconciled is true when the in-process reconcile ran, and only then are
	// Findings and FindingsBySeverity filled from its result. A false value
	// means "not counted", not "no findings".
	Reconciled         bool
	Findings           int
	FindingsBySeverity map[string]int
}

// ReviewObserver receives one call per completed review. Like Observer it has
// no error return: it reports on a review, it cannot change it. Implementations
// must be safe for concurrent use, since `atcr serve` runs reviews in parallel.
type ReviewObserver interface {
	OnReviewComplete(context.Context, ReviewReport)
}

// reviewState is what travels on the context for the review observer. It uses
// its own key so attaching it and attaching the model observer (NewContext)
// cannot erase each other, whichever order the caller does them in.
type reviewState struct {
	observer ReviewObserver
	stderr   io.Writer
	stderrMu *sync.Mutex
}

type reviewKey struct{}

// WithReviewObserver returns ctx carrying obs, to be fired by ReviewComplete. A
// nil observer is stored as-is and ReviewComplete treats it as "no observation",
// so callers need not branch.
//
// When ctx already carries a model observer over the same stderr writer, its
// lock is reused, so a review-hook panic report and a model-hook panic report
// cannot interleave on the one writer.
func WithReviewObserver(ctx context.Context, obs ReviewObserver, stderr io.Writer) context.Context {
	if ctx == nil {
		return ctx
	}
	mu := &sync.Mutex{}
	if s, ok := fromContext(ctx); ok && s.stderrMu != nil && sameWriter(s.stderr, stderr) {
		mu = s.stderrMu
	}
	return context.WithValue(ctx, reviewKey{}, reviewState{observer: obs, stderr: stderr, stderrMu: mu})
}

// sameWriter reports whether a and b are the same writer. Interface == panics
// when the dynamic type is not comparable (a struct value holding a slice, say),
// so such a writer is treated as distinct rather than allowed to crash the run.
func sameWriter(a, b io.Writer) bool {
	if a == nil || b == nil {
		return false
	}
	ta := reflect.TypeOf(a)
	if ta != reflect.TypeOf(b) || !ta.Comparable() {
		return false
	}
	return a == b
}

// reviewFromContext returns the review observer attached to ctx, if any.
func reviewFromContext(ctx context.Context) (reviewState, bool) {
	if ctx == nil {
		return reviewState{}, false
	}
	s, ok := ctx.Value(reviewKey{}).(reviewState)
	return s, ok
}

// ReviewComplete reports one completed review to the observer on ctx, if any.
// It does nothing when no observer, or a nil one, is attached. A consumer panic
// is recovered and reported on stderr exactly as emit does for model calls: a
// broken hook must never change the outcome of the review it is observing.
func ReviewComplete(ctx context.Context, rep ReviewReport) {
	s, ok := reviewFromContext(ctx)
	if !ok || s.observer == nil {
		return
	}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// Nil-guarded and serialized for the same reasons as in emit.
		if s.stderr == nil {
			return
		}
		if s.stderrMu != nil {
			s.stderrMu.Lock()
			defer s.stderrMu.Unlock()
		}
		_, _ = fmt.Fprintf(s.stderr, "atcr: review-complete hook panicked, continuing without it: %v\n", r)
	}()
	s.observer.OnReviewComplete(ctx, rep)
}

// FixReport is one validated auto-fix: the files it left applied in the
// working tree. It mirrors the exported cli.FixApplied; cli converts between
// the two. It lives here beside ReviewReport so the fix observer shares the
// review observer's carrier rules and stderr lock.
type FixReport struct {
	// RunID is the review id the fix belongs to, empty when none is known.
	RunID string
	// Files is every file the fix applied, in apply order.
	Files []FixedFile
}

// FixedFile is one applied file: its repo-relative path and the unified diff
// that was applied to it, verbatim.
type FixedFile struct {
	Path string
	Diff string
}

// FixObserver receives one call per validated auto-fix. Like ReviewObserver it
// has no error return and must be safe for concurrent use.
type FixObserver interface {
	OnFixApplied(context.Context, FixReport)
}

// fixState is reviewState's counterpart for the fix observer, under its own key
// so attaching one observer cannot erase another.
type fixState struct {
	observer FixObserver
	stderr   io.Writer
	stderrMu *sync.Mutex
}

type fixKey struct{}

// WithFixObserver returns ctx carrying obs, to be fired by FixApplied. It has
// the same nil and stderr-lock rules as WithReviewObserver.
func WithFixObserver(ctx context.Context, obs FixObserver, stderr io.Writer) context.Context {
	if ctx == nil {
		return ctx
	}
	mu := &sync.Mutex{}
	if s, ok := fromContext(ctx); ok && s.stderrMu != nil && sameWriter(s.stderr, stderr) {
		mu = s.stderrMu
	}
	return context.WithValue(ctx, fixKey{}, fixState{observer: obs, stderr: stderr, stderrMu: mu})
}

// FixApplied reports one validated auto-fix to the observer on ctx, if any. It
// does nothing when no observer, or a nil one, is attached. A consumer panic is
// recovered and reported on stderr exactly as in ReviewComplete.
func FixApplied(ctx context.Context, rep FixReport) {
	if ctx == nil {
		return
	}
	s, ok := ctx.Value(fixKey{}).(fixState)
	if !ok || s.observer == nil {
		return
	}
	defer func() {
		r := recover()
		if r == nil || s.stderr == nil {
			return
		}
		if s.stderrMu != nil {
			s.stderrMu.Lock()
			defer s.stderrMu.Unlock()
		}
		_, _ = fmt.Fprintf(s.stderr, "atcr: fix-applied hook panicked, continuing without it: %v\n", r)
	}()
	s.observer.OnFixApplied(ctx, rep)
}

// Client is the completer capability set the fan-out engine selects between by
// type assertion. Wrap returns this interface so the no-observer path can hand
// back the untouched *llmclient.Client: every method is present, so a value of
// this type still satisfies fanout.Completer, UsageCompleter, MetaCompleter,
// and ChatCompleter at the call sites.
type Client interface {
	Complete(ctx context.Context, inv llmclient.Invocation) (string, error)
	CompleteWithUsage(ctx context.Context, inv llmclient.Invocation) (string, llmclient.UsageData, []llmclient.CallRecord, error)
	CompleteWithMeta(ctx context.Context, inv llmclient.Invocation) (llmclient.Completion, error)
	Chat(ctx context.Context, inv llmclient.Invocation, messages []llmclient.Message, toolDefs []llmclient.ToolDef) (*llmclient.ChatResponse, error)
}

// Wrap returns client unchanged when no observer is registered, so the default
// path adds no wrapper, no allocation, and no behavioural difference at all —
// the engine's capability type-assertions resolve exactly as they did before
// this package existed.
func Wrap(ctx context.Context, client *llmclient.Client) Client {
	s, ok := fromContext(ctx)
	if !ok || s.observer == nil {
		return client
	}
	return &observingClient{inner: client, observer: s.observer, stderr: s.stderr, stderrMu: s.stderrMu}
}

// observingClient decorates the real client, reporting each call exactly once —
// on the success and failure paths alike.
//
// It implements the full capability set deliberately. The engine prefers the
// richest interface available (MetaCompleter, then UsageCompleter, then plain
// Complete), so a partial implementation would silently downgrade every agent
// to the no-usage, no-truncation path and emit observations that look valid but
// carry zero token counts.
//
// Each method delegates to the corresponding method on the inner client — never
// to a sibling method on the decorator — so exactly one observation is emitted
// per model call whichever entry point the engine chose.
type observingClient struct {
	inner    *llmclient.Client
	observer Observer
	stderr   io.Writer
	// stderrMu is shared with every other decorator built from the same
	// NewContext (see state), so concurrent panic reports from different call
	// sites cannot interleave or race on one writer. It is never taken on the
	// normal invocation path, so it adds no contention.
	stderrMu *sync.Mutex
}

var _ Client = (*observingClient)(nil)

// base seeds the observation with everything known before the call is made, so
// a failure path still reports full request identity. messages is the raw
// history of a Chat call, nil on the single-shot paths; it is taken here because
// the digest needs members that flattening drops.
func (o *observingClient) base(ctx context.Context, inv llmclient.Invocation, messages []llmclient.Message, start time.Time) Invocation {
	endpoint := scrubUserinfo(inv.BaseURL)
	provider := circuitbreaker.ProviderFromContext(ctx)
	if provider == "" {
		provider = endpoint
	}
	c := CallFrom(ctx)
	// A style alone sends no thinking field, so it is not echoed (doctor's
	// rule; the cache key gates its ts= clause the same way, ThinkingDeclared
	// (internal/fanout/review.go:3594)). Every site that sets the
	// style, and the cli.ModelInvocation copy, inherits this one gate.
	style := inv.ThinkingStyle
	if !registry.ThinkingDeclared(inv.Thinking, inv.ThinkingLevel) {
		style = ""
	}
	// preserve_thinking renders on the wire only when thinking is enabled
	// (newThinkingFields sends it only under on), so it is gated the same way:
	// a record must not report a preserve flag for a body that carried neither
	// it nor the style that would explain it (TD internal/hookobs/hookobs.go:377).
	// registry.validateThinking already rejects preserve-with-thinking-off at
	// load, so this only binds hand-built invocations.
	preserve := inv.PreserveThinking
	if !registry.ThinkingEnabled(inv.Thinking, inv.ThinkingLevel) {
		preserve = ""
	}
	// Out of bounds, an offset would make a consumer slice past Messages.
	offset := c.MessagesOffset
	if offset < 0 || offset > len(messages) {
		offset = 0
	}
	return Invocation{
		RunID:            c.RunID,
		AgentName:        c.AgentName,
		Stage:            c.Stage,
		ReviewDir:        c.ReviewDir,
		CodeContext:      c.CodeContext,
		Model:            inv.Model,
		Provider:         provider,
		BaseURL:          endpoint,
		Prompt:           inv.Prompt,
		Messages:         flattenMessages(messages),
		MessagesOffset:   offset,
		PromptSHA256:     promptDigest(inv.Prompt, messages),
		PromptBytes:      promptBytes(inv.Prompt, messages),
		ResponseFormat:   inv.ResponseFormat,
		Thinking:         inv.Thinking,
		ThinkingLevel:    inv.ThinkingLevel,
		ThinkingStyle:    style,
		PreserveThinking: preserve,
		// The temperature the request carried, which a declared thinking
		// setting can drop (anthropic thinking on sends none).
		Temperature: copyFloat64(llmclient.SentTemperature(inv)),
		MaxTokens:   copyInt(inv.MaxTokens),
		StartedAt:   start.UTC(),
	}
}

// copyFloat64 and copyInt snapshot a sampling parameter instead of aliasing it.
// For fan-out agents these pointers belong to the loaded registry config and are
// shared by every invocation of that agent for the life of the process, so
// handing the raw pointer to an observer would both give it a value that can
// change under it and let it write through to reconfigure every subsequent
// model call — breaking the guarantee that an observer cannot alter the run it
// is observing.
func copyFloat64(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func copyInt(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// scrubUserinfo strips any user:password embedded in a configured base URL.
// llmclient does the same before building a request so credentials cannot
// surface in transport errors; an observation that reported the raw value would
// undo that, and would do it into a durable audit ledger. A URL that will not
// parse is returned unchanged: losing provider identity is worse than an odd
// string, and an unparseable value has no recoverable userinfo to strip.
func scrubUserinfo(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil || u.User == nil {
		return rawURL
	}
	u.User = nil
	return u.String()
}

// emit reports one observation, containing any consumer panic. A broken hook
// must never change the outcome of the run it is observing.
func (o *observingClient) emit(ctx context.Context, mi Invocation) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// Nil-guarded and serialized deliberately. This runs inside the
		// deferred recover, so a nil-writer panic here would replace the panic
		// just contained and kill the process — the exact outcome the recovery
		// exists to prevent. The engine also calls this from N agent
		// goroutines, so a caller-supplied non-file writer would otherwise be
		// written unsynchronized.
		if o.stderr == nil {
			return
		}
		if o.stderrMu != nil {
			o.stderrMu.Lock()
			defer o.stderrMu.Unlock()
		}
		_, _ = fmt.Fprintf(o.stderr, "atcr: audit hook panicked, continuing without it: %v\n", r)
	}()
	o.observer.OnModelInvocation(ctx, mi)
}

// finish stamps duration and error onto the observation and emits it.
func (o *observingClient) finish(ctx context.Context, mi Invocation, start time.Time, err error) {
	mi.Duration = time.Since(start)
	mi.Seq = seq.Add(1)
	// Computed here rather than left to the consumer: the rate table lives in
	// internal/llmclient, which a separate module cannot import, so a downstream
	// ledger would otherwise have to fork and maintain a duplicate of it.
	mi.CostUSD = llmclient.ComputeCostUSD(mi.Model, mi.PromptTokens, mi.CompletionTokens)
	if err != nil {
		mi.Err = err.Error()
	}
	o.emit(ctx, mi)
}

// Complete observes the plain single-shot path.
func (o *observingClient) Complete(ctx context.Context, inv llmclient.Invocation) (string, error) {
	start := time.Now()
	mi := o.base(ctx, inv, nil, start)

	// Routed through CompleteWithUsage rather than Complete so Attempts is
	// populated here too — the inner Complete delegates to it anyway and
	// discards the extras, so this is the same call with nothing thrown away.
	content, usage, records, err := o.inner.CompleteWithUsage(ctx, inv)

	mi.Response = content
	mi.PromptTokens = usage.PromptTokens
	mi.CompletionTokens = usage.CompletionTokens
	mi.Attempts = len(records)
	o.finish(ctx, mi, start, err)
	return content, err
}

// CompleteWithUsage observes the usage-reporting single-shot path.
func (o *observingClient) CompleteWithUsage(ctx context.Context, inv llmclient.Invocation) (
	string, llmclient.UsageData, []llmclient.CallRecord, error) {
	start := time.Now()
	mi := o.base(ctx, inv, nil, start)

	content, usage, records, err := o.inner.CompleteWithUsage(ctx, inv)

	mi.Response = content
	mi.PromptTokens = usage.PromptTokens
	mi.CompletionTokens = usage.CompletionTokens
	mi.Attempts = len(records)
	o.finish(ctx, mi, start, err)
	return content, usage, records, err
}

// CompleteWithMeta observes the truncation-aware single-shot path, the one the
// engine prefers.
func (o *observingClient) CompleteWithMeta(ctx context.Context, inv llmclient.Invocation) (
	llmclient.Completion, error) {
	start := time.Now()
	mi := o.base(ctx, inv, nil, start)

	comp, err := o.inner.CompleteWithMeta(ctx, inv)

	mi.Response = comp.Content
	mi.PromptTokens = comp.Usage.PromptTokens
	mi.CompletionTokens = comp.Usage.CompletionTokens
	mi.Attempts = len(comp.CallRecords)
	mi.Truncated = comp.Truncated
	if comp.Truncated {
		mi.FinishReason = "length"
	}
	o.finish(ctx, mi, start, err)
	return comp, err
}

// Chat observes the multi-turn tool-loop path. The loop calls Chat once per
// turn and each turn is a distinct model invocation, so each is observed.
func (o *observingClient) Chat(ctx context.Context, inv llmclient.Invocation,
	messages []llmclient.Message, toolDefs []llmclient.ToolDef) (*llmclient.ChatResponse, error) {
	start := time.Now()
	mi := o.base(ctx, inv, messages, start)

	resp, err := o.inner.Chat(ctx, inv, messages, toolDefs)

	if resp != nil {
		// An assistant turn requesting tools carries content:null; report it as
		// an empty response rather than dereferencing a nil pointer.
		if resp.Message.Content != nil {
			mi.Response = *resp.Message.Content
		}
		mi.ResponseToolCalls = flattenToolCalls(resp.Message.ToolCalls)
		mi.Attempts = len(resp.CallRecords)
		mi.FinishReason = resp.FinishReason
		mi.Truncated = resp.Truncated
		mi.PromptTokens = resp.Usage.PromptTokens
		mi.CompletionTokens = resp.Usage.CompletionTokens
	}
	o.finish(ctx, mi, start, err)
	return resp, err
}

// promptDigestVersion is hashed with every digest. Raise it when the canonical
// form below changes, so digests of two forms never compare equal.
const promptDigestVersion = 1

// digestInput and the types under it are the canonical form promptDigest
// hashes. They are declared here rather than reusing the llmclient wire types,
// so a change to the wire encoding cannot silently change every digest.
type digestInput struct {
	Version  int             `json:"v"`
	Prompt   string          `json:"prompt"`
	Messages []digestMessage `json:"messages,omitempty"`
}

type digestMessage struct {
	Role       string           `json:"role"`
	Content    *string          `json:"content"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
	ToolCalls  []digestToolCall `json:"tool_calls,omitempty"`
	Parts      []digestPart     `json:"parts,omitempty"`
}

type digestToolCall struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type digestPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// promptDigest is the hex SHA-256 of the canonical JSON of prompt and messages.
// It reads the raw messages because flattening drops the multimodal parts. Tool
// call arguments are normalised as in flattenToolCalls, so the provider's
// encoding does not count. Replayed reasoning members are left out: they are the
// provider's own output, not part of what was asked.
func promptDigest(prompt string, messages []llmclient.Message) string {
	in := digestInput{Version: promptDigestVersion, Prompt: prompt}
	for _, m := range messages {
		dm := digestMessage{Role: m.Role, Content: m.Content, ToolCallID: m.ToolCallID}
		for _, c := range m.ToolCalls {
			dm.ToolCalls = append(dm.ToolCalls, digestToolCall{
				ID: c.ID, Type: c.Type, Name: c.Function.Name, Arguments: string(llmclient.ToolCallArguments(c)),
			})
		}
		for _, p := range m.Parts {
			dp := digestPart{Type: p.Type, Text: p.Text}
			if p.ImageURL != nil {
				dp.ImageURL = p.ImageURL.URL
			}
			dm.Parts = append(dm.Parts, dp)
		}
		in.Messages = append(in.Messages, dm)
	}
	b, err := json.Marshal(in)
	if err != nil {
		// Unreachable for strings and ints. Empty rather than the hash of
		// nothing, which would make unrelated prompts look like duplicates.
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// promptBytes is the size in bytes of prompt and the content of messages: text,
// tool call arguments and multimodal parts (an image counts as its URL or data
// URI). Roles, ids and JSON framing are not counted, and neither is replayed
// reasoning, as in promptDigest.
func promptBytes(prompt string, messages []llmclient.Message) int {
	n := len(prompt)
	for _, m := range messages {
		if m.Content != nil {
			n += len(*m.Content)
		}
		for _, c := range m.ToolCalls {
			n += len(llmclient.ToolCallArguments(c))
		}
		for _, p := range m.Parts {
			n += len(p.Text)
			if p.ImageURL != nil {
				n += len(p.ImageURL.URL)
			}
		}
	}
	return n
}

// flattenMessages converts the wire message history into the pointer-free
// shape, normalising content:null to an empty string.
func flattenMessages(messages []llmclient.Message) []Message {
	if len(messages) == 0 {
		return nil
	}
	out := make([]Message, len(messages))
	for i, m := range messages {
		out[i] = Message{
			Role:       m.Role,
			ToolCalls:  flattenToolCalls(m.ToolCalls),
			ToolCallID: m.ToolCallID,
		}
		if m.Content != nil {
			out[i].Content = *m.Content
		}
	}
	return out
}

// flattenToolCalls converts wire tool calls into the export shape. Arguments
// are normalised through llmclient.ToolCallArguments because providers disagree
// on the encoding — OpenAI-compatible ones send a JSON-encoded string, some
// local ones a bare object. Passing the raw form through would make the ledger
// column provider-dependent, so a consumer always receives the decoded JSON
// object, which is also what the tool harness itself acts on.
func flattenToolCalls(calls []llmclient.ToolCall) []ToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]ToolCall, len(calls))
	for i, c := range calls {
		out[i] = ToolCall{ID: c.ID, Name: c.Function.Name, Arguments: string(llmclient.ToolCallArguments(c))}
	}
	return out
}
