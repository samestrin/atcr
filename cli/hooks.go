package cli

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
)

// ModelInvocation is one observed model call: the request that went out, the
// response that came back, and the telemetry surrounding it.
//
// SENSITIVE DATA. Four fields carry the model exchange verbatim, and the
// exposure is wider than "the diff under review":
//
//   - Prompt and Response hold the single-shot exchange: diff hunks, file
//     paths, and source lines, plus anything a reviewer persona template
//     interpolated into the prompt.
//   - Messages holds the multi-turn history for tool-enabled agents, which
//     includes role:"tool" results. Those are the raw output of the agent's
//     tools — whole file contents from anywhere in the repository (not only the
//     reviewed diff), directory listings, grep hits, and for script execution
//     the command's stdout, which can contain environment-derived secrets.
//   - ResponseToolCalls holds the arguments the model asked those tools to run
//     with, revealing the paths and patterns it probed.
//
// Bounding your redaction to "the diff" will therefore under-redact. This type
// applies no masking, redaction, or truncation of its own, deliberately: the
// public core stays generic and cannot know which values a given deployment
// considers secret. A consumer that persists, forwards, or logs these fields is
// responsible for redacting them first, for the durability and access controls
// of wherever they land, and for any retention obligations that follow. If that
// is not something you want to own, do not register a hook.
//
// Every field is a plain type. Nothing here exposes an internal/ package,
// because the intended consumer is a separate Go module (the private
// atcr-enterprise wrapper) for which internal/ types are unreachable by
// construction.
type ModelInvocation struct {
	// Seq is a process-wide monotonic sequence number assigned when the call
	// completes. Reviewer agents run concurrently and `atcr serve` runs
	// concurrent detached reviews, so timestamps alone do not give a total
	// order over the stream.
	//
	// Delivery order may differ from Seq order: two concurrent calls can take
	// sequence numbers and then reach the observer in the opposite order. Sort
	// by Seq; do not treat the order records arrive in (or are appended to a
	// ledger in) as the sequence.
	Seq int64
	// RunID identifies the review these invocations belong to (e.g.
	// "2026-07-25_feat-x"). Empty for a call made outside a review.
	//
	// It is the review id when the invoking layer knows it, and the review
	// directory's basename otherwise. Those are the same value on the default
	// layout, but they diverge under --output-dir, where the directory is the
	// operator's path and the id stays the derived ReviewID. Within one process
	// the outermost layer wins, so a review that chains into --verify/--debate/
	// --auto-fix keeps one id across every stage. Across processes it cannot:
	// `atcr review --output-dir out/foo` followed by a separate `atcr verify
	// out/foo` reports the id for the first and "foo" for the second, because
	// the second process has no way to recover the id. Group on RunID, but do
	// not assume two stages of the same review always share one when
	// --output-dir is in play.
	RunID string
	// AgentName is the reviewer persona that made the call, empty when the call
	// did not originate from the fan-out engine.
	AgentName string
	// Stage is which part of the pipeline made the call: "review", "resume",
	// "verify", "autofix", "debate", or "benchmark". Empty when not
	// attributable. A review that chains into --verify/--debate/--auto-fix
	// reports the inner stage for those calls while keeping the review's RunID,
	// so one run's records stay correlated across stages.
	Stage string
	// ReviewDir is the folder the review's artifacts are written to. It is the
	// operator's path under --output-dir, where it diverges from RunID. Empty
	// when the invoking layer named no folder.
	ReviewDir string
	// Model is the provider-qualified model identifier as configured, e.g.
	// "anthropic/claude-sonnet-4.5".
	Model string
	// Provider is the logical provider name the fan-out engine attached to the
	// call (e.g. "openrouter"). It falls back to BaseURL when the call runs
	// outside the engine and no provider was attached.
	Provider string
	// BaseURL is the configured provider base URL. The request itself goes to
	// this value plus the chat-completions path, which the client appends. Any
	// userinfo credentials embedded in the configured URL are stripped before
	// the value reaches this field, matching what the client does before
	// building the request — so a config of https://user:pass@host/v1 is
	// reported as https://host/v1.
	BaseURL string
	// CodeContext is the per-file breakdown of the payload this invocation was
	// sent: the files that went to the model on this call, each paired with its
	// slice of the payload verbatim.
	//
	// It is the structured view of content Prompt already carries as one blob.
	// A consumer building an audit trail wants both — the prompt is what the
	// model actually received, while this is what an auditor can query on
	// ("which files went to which provider on this run"). The split is done by
	// the same parser that builds the payload in the first place, so renames,
	// binary-file markers, and multi-file boundaries are handled identically.
	//
	// It is per-invocation, not per-run: the chunked review strategy gives each
	// call a different subset of the diff, and this reports that subset.
	//
	// It is nil when the call carried no attributable file payload — a
	// tool-loop turn, a payload shape the parser cannot split, or a call made
	// outside a review (verify, debate, benchmark). Nil is normal, not an
	// error; fall back to Prompt when you need content regardless.
	CodeContext []CodeRef
	// Prompt is the single-shot prompt text. On a multi-turn tool-loop turn it
	// is the invocation's base prompt; Messages carries that turn's history.
	Prompt string
	// Messages is the conversation history sent on a multi-turn (tool-loop)
	// turn, in wire order. It is nil for single-shot invocations.
	//
	// Deliberately NOT the wire body: replayed assistant reasoning
	// (reasoning_content, reasoning, reasoning_details, thinking_blocks) is
	// omitted from these records even though any tool-loop agent whose provider
	// returned reasoning sends it on every tool-loop turn after the first —
	// declared thinking or not (docs/registry.md, "Reasoning replay"): replay
	// is independent of any thinking declaration. A consumer reconstructing or
	// replaying the exchange from Messages builds a SMALLER request than the
	// one that actually left the process — and the omitted members are the
	// most sensitive content in it. Redact accordingly, and do not treat this
	// field as a byte-faithful replay source.
	Messages []ModelMessage
	// MessagesOffset is how many leading Messages an earlier call of the same
	// tool loop already sent, so Messages[MessagesOffset:] is what this turn
	// added. Messages itself is always whole. Zero means the whole history is
	// new, or that the loop reported no offset.
	MessagesOffset int
	// PromptSHA256 is a hex SHA-256 over Prompt and the messages as given to
	// the client, including multimodal parts that Messages does not carry.
	// Equal values mean the same prompt was sent again. Replayed reasoning is
	// not covered, and it is not a hash of the wire body. It holds no text, but
	// it can confirm a guess at the prompt.
	PromptSHA256 string
	// PromptBytes is the size in bytes of the text PromptSHA256 covers: Prompt,
	// message content, tool call arguments and multimodal parts, with an image
	// counted as its URL or data URI. It is not the size of the wire body.
	PromptBytes int
	// Response is the assistant's content for this call. It is empty when the
	// provider returned only tool calls (an assistant turn with content:null),
	// and when the invocation failed before producing content.
	Response string
	// ResponseFormat is the declared JSON output mode the request carried
	// ("json_object" when the agent declared response_format, empty otherwise),
	// so a provider 400 caused by the declaration is attributable in the record.
	ResponseFormat string
	// Thinking, ThinkingLevel, ThinkingStyle, and PreserveThinking are the
	// agent's declared registry thinking keys ("on"/"off", "low".."max", and
	// the wire style), copied verbatim and empty when undeclared. They record
	// what the operator declared, not the provider-specific field it was sent
	// as. ThinkingStyle is empty unless Thinking or ThinkingLevel is set,
	// because a style alone sends nothing. That gate is enforced by the
	// producer (hookobs.base blanks the style when nothing is declared) and
	// pinned by TestNewCompleter_StyleAloneRecordsNoThinkingStyle; this adapter
	// copies verbatim and deliberately does not re-apply the predicate, so the
	// declared-ness rule keeps one definition.
	Thinking         string
	ThinkingLevel    string
	ThinkingStyle    string
	PreserveThinking string
	// ResponseToolCalls is the tool calls the assistant requested on this turn.
	// A tool-enabled agent's response is frequently a tool call with no text at
	// all, so Response alone would misreport the exchange.
	ResponseToolCalls []ModelToolCall
	// FinishReason is the provider's stop reason for the call ("stop",
	// "length", "tool_calls", ...).
	//
	// It is fully reported only on multi-turn (tool-loop) invocations. The
	// single-shot path does not surface the raw reason — the underlying client
	// decodes it into a truncation flag and discards the string — so there it
	// is synthesized: "length" when truncated, empty otherwise. An empty value
	// on a single-shot invocation therefore means "not truncated", NOT "the
	// provider omitted a stop reason". Use Truncated as the reliable signal.
	FinishReason string
	// Truncated reports that the provider stopped on finish_reason "length" —
	// the token budget was exhausted and Response may be partial.
	//
	// It is reported on the truncation-aware single-shot path (the one the
	// fan-out engine prefers) and on multi-turn turns. It is always false on
	// the plain Complete and CompleteWithUsage paths, which the engine selects
	// only for a completer that cannot report truncation at all.
	Truncated bool
	// PromptTokens and CompletionTokens are the provider-reported token counts
	// for this call. Both are zero when the provider omitted the usage block,
	// which is graceful degradation rather than an error, and on failure paths.
	PromptTokens     int
	CompletionTokens int
	// CostUSD is the estimated cost derived from the token counts above, using
	// the same rate table atcr uses internally. It is computed here because that
	// table is not importable from another module. Zero when the model is not in
	// the table or the provider reported no usage.
	CostUSD float64
	// Temperature and MaxTokens are the sampling parameters the call was made
	// with; nil means the provider's own default applied.
	Temperature *float64
	MaxTokens   *int
	// Attempts is the number of HTTP round-trips the call took, retries
	// included. Duration spans all of them.
	Attempts int
	// StartedAt is when the call was dispatched, in UTC.
	StartedAt time.Time
	// Duration is the wall-clock time the call took, including retries.
	Duration time.Duration
	// Err is the invocation's error message, empty on success. A failed call is
	// still reported exactly once, with whatever partial data was recovered, so
	// a consumer building an audit trail can account for it.
	Err string
}

// CodeRef is one file's contribution to the payload an invocation was sent —
// or, with an empty Path, the engine-rendered prefix that belongs to no single
// file (see Path).
//
// SENSITIVE DATA. Body is source code, verbatim — the same content
// ModelInvocation.Prompt carries, split per file. Everything that type says
// about redacting before persisting applies here identically.
type CodeRef struct {
	// Path is the file the content came from, relative to the repository root.
	//
	// It is EMPTY on the ORDINARY range review, not only in rare unattributable
	// cases. The engine prepends its synthetic sections — the claim ledger and
	// the Context Definitions block — above the first per-file marker, and that
	// prefix is reported as a record of its own with no path
	// (internal/payload/rendered.go:83-86). A section that genuinely cannot be
	// attributed to one file (a combined/merge diff, say) is reported the same
	// way; the Body is still reported either way, because an unattributed record
	// is worth more to an auditor than a missing one.
	//
	// That empty-Path record is also the one MOST likely to need redaction: its
	// Body is not one file's source but retrieved snippets drawn from files the
	// diff never touched, plus commit prose. A consumer that redacts or routes by
	// Path must treat the empty path as "engine-rendered, out-of-diff content"
	// rather than as an unknown rare case, or it silently under-redacts the
	// largest sensitive record in the payload.
	Path string
	// Body is this file's slice of the payload, verbatim and untruncated.
	Body string
}

// ModelMessage is one chat message in a multi-turn invocation. Content is
// flattened to a string: a nil (content:null) assistant tool-call turn is
// reported as an empty string.
//
// Replayed assistant reasoning members (reasoning_content, reasoning,
// reasoning_details, thinking_blocks) are deliberately not carried here —
// see ModelInvocation.Messages.
type ModelMessage struct {
	Role    string
	Content string
	// ToolCalls is present on an assistant turn that requested tools;
	// ToolCallID ties a role:"tool" result back to the call that produced it.
	ToolCalls  []ModelToolCall
	ToolCallID string
}

// ModelToolCall is one model-requested tool invocation. Arguments is the tool's
// argument object as JSON, normalised to the decoded form so it does not vary
// with the provider's wire encoding (some send a JSON-encoded string, others a
// bare object).
type ModelToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// ModelInvocationObserver receives one call per model invocation.
//
// The fan-out engine runs reviewer agents concurrently, so implementations MUST
// be safe for concurrent use. Implementations should also return promptly:
// OnModelInvocation runs inline on the invocation path, so time spent here is
// time added to the review.
//
// The context is the one the model call itself was made with. An observer that
// performs I/O — appending to a ledger, POSTing to a collector — should use it,
// so a cancelled or timed-out run cancels the observer's work too instead of
// leaving it to outlive the run.
//
// There is deliberately no error return. An observer cannot fail the run it is
// observing: a panic is recovered at the seam, reported on stderr, and
// execution continues with an unchanged exit code. An audit problem must never
// change the outcome of a command that has nothing to do with auditing. If your
// compliance posture requires "no audit, no run", enforce it before invoking
// the CLI, not from inside the hook.
type ModelInvocationObserver interface {
	OnModelInvocation(context.Context, ModelInvocation)
}

// Hooks is the set of observers an embedding binary can register. The zero
// value registers nothing and is exactly equivalent to not using hooks at all:
// MainWithHooks(ctx, stdout, stderr, Hooks{}) behaves identically to Main.
//
// It is a struct rather than a bare interface so future observation points can
// be added as new fields without breaking existing consumers. The unexported
// field enforces that: it makes a positional literal (cli.Hooks{obs}) a compile
// error, so every consumer must use keyed fields and a later field addition
// cannot break them.
type Hooks struct {
	_ struct{}

	// ModelInvocation observes model calls. Coverage is every client built
	// through internal/hookobs.Wrap: the review and resume fan-out, benchmark,
	// the MCP server, verify's skeptics, verify's fix executor (--auto-fix),
	// and debate's seats. That spans `atcr review` including its --verify,
	// --debate, and --auto-fix stages, plus the standalone `atcr verify` and
	// `atcr debate` commands and their MCP tool equivalents.
	//
	// Two documented gaps:
	//
	// `atcr doctor` is not covered — its provider self-test builds its own
	// client through a separate interface in internal/doctor and never reaches
	// this seam, so a doctor run produces no observations.
	//
	// A diff-cache hit produces no observation either, because no model call is
	// made: the engine replays a stored reviewer output for an unchanged
	// payload+model+persona. That content still reaches the deliverable, so a
	// ledger built from these observations will have no entry for a replayed
	// agent. Run with --no-cache when a complete per-run record matters.
	ModelInvocation ModelInvocationObserver

	// ReviewComplete observes completed reviews: one call per successful
	// review, after its artifacts are written. A failed review does not fire
	// it, and neither does a standalone `atcr reconcile`.
	ReviewComplete ReviewCompleteObserver

	// FixApplied observes `atcr review --auto-fix`: one call per run whose
	// patch applied and passed local validation, after its backups are dropped
	// and before any GitHub call. A run that reverts — apply failure,
	// validation failure, validation that cannot run — does not fire it.
	FixApplied FixAppliedObserver
}

// FixApplied is one validated auto-fix: the files it left applied in the
// working tree.
//
// SENSITIVE DATA. Diff is source code, verbatim, written by a model; it can
// carry anything the code under review does. Everything ModelInvocation says
// about redacting before persisting applies here identically.
type FixApplied struct {
	// RunID is the review id, as in ModelInvocation.RunID. Empty when the
	// fix ran outside a review that stamped one.
	RunID string
	// Files is every file the fix applied, in apply order. Validation is
	// all-or-nothing, so a reported fix never carries a file that was reverted.
	Files []AppliedFile
}

// AppliedFile is one file of an applied fix.
type AppliedFile struct {
	// Path is relative to the repository root, as named in the diff.
	Path string
	// Diff is the unified diff applied to Path, verbatim.
	Diff string
}

// FixAppliedObserver receives one call per validated auto-fix. It has the same
// contract as ReviewCompleteObserver: safe for concurrent use, prompt, no
// error return, and a panic is recovered and reported on stderr without
// changing the run's outcome.
type FixAppliedObserver interface {
	OnFixApplied(context.Context, FixApplied)
}

// ReviewReport is the summary of one completed review. It carries no diff
// content and no findings text, only identity and counts, so unlike
// ModelInvocation it is not sensitive in itself. Every field is a plain type,
// for the same reason as ModelInvocation's.
type ReviewReport struct {
	// RunID is the review id; ReviewDir is the directory its artifacts were
	// written to. They diverge under --output-dir, where the directory is the
	// operator's path and the id stays the derived one.
	RunID     string
	ReviewDir string
	// Base and Head are the resolved range SHAs. PRNumber is 0 when the review
	// was not run for a pull request.
	Base     string
	Head     string
	PRNumber int
	// Partial and the Agents counts come from the fan-out summary. Partial is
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

// ReviewCompleteObserver receives one call per completed review.
//
// It has the same contract as ModelInvocationObserver: implementations MUST be
// safe for concurrent use (`atcr serve` runs reviews in parallel) and should
// return promptly, the context is the review's own, and there is no error
// return. A panic is recovered at the seam, reported on stderr, and the review
// keeps its exit code. An observer reports on a review; it cannot change it.
type ReviewCompleteObserver interface {
	OnReviewComplete(context.Context, ReviewReport)
}

// The context carrier itself lives in internal/hookobs, not here, because
// internal/verify, internal/debate, internal/fanout and internal/mcp also need
// it and cannot import cli (cli imports them). See that package's doc.

// observerAdapter converts the low-level observation into the exported shape
// and forwards it to the consumer's observer. It is the only place the two
// payload types meet, so the exported surface can evolve independently of the
// internal one.
type observerAdapter struct {
	observer ModelInvocationObserver
}

func (a observerAdapter) OnModelInvocation(ctx context.Context, in hookobs.Invocation) {
	mi := ModelInvocation{
		Seq:              in.Seq,
		RunID:            in.RunID,
		AgentName:        in.AgentName,
		Stage:            in.Stage,
		ReviewDir:        in.ReviewDir,
		Model:            in.Model,
		Provider:         in.Provider,
		BaseURL:          in.BaseURL,
		Prompt:           in.Prompt,
		MessagesOffset:   in.MessagesOffset,
		PromptSHA256:     in.PromptSHA256,
		PromptBytes:      in.PromptBytes,
		Response:         in.Response,
		ResponseFormat:   in.ResponseFormat,
		Thinking:         in.Thinking,
		ThinkingLevel:    in.ThinkingLevel,
		ThinkingStyle:    in.ThinkingStyle,
		PreserveThinking: in.PreserveThinking,
		FinishReason:     in.FinishReason,
		Truncated:        in.Truncated,
		PromptTokens:     in.PromptTokens,
		CompletionTokens: in.CompletionTokens,
		CostUSD:          in.CostUSD,
		// Copied, not shared: the call log reads the same invocation next.
		Temperature: copyPtr(in.Temperature),
		MaxTokens:   copyPtr(in.MaxTokens),
		Attempts:    in.Attempts,
		StartedAt:   in.StartedAt,
		Duration:    in.Duration,
		Err:         in.Err,
	}
	mi.CodeContext = adaptCodeRefs(in.CodeContext)
	mi.ResponseToolCalls = adaptToolCalls(in.ResponseToolCalls)
	if len(in.Messages) > 0 {
		mi.Messages = make([]ModelMessage, len(in.Messages))
		for i, m := range in.Messages {
			mi.Messages[i] = ModelMessage{
				Role:       m.Role,
				Content:    m.Content,
				ToolCalls:  adaptToolCalls(m.ToolCalls),
				ToolCallID: m.ToolCallID,
			}
		}
	}
	a.observer.OnModelInvocation(ctx, mi)
}

// copyPtr returns a pointer to a copy of what p points to, nil for nil.
func copyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// callLogTee reports each model call to the wrapper's observer, then to the
// call log.
type callLogTee struct {
	wrapper hookobs.Observer // nil when no hook is registered
	log     *calllog.Writer
}

func (t callLogTee) OnModelInvocation(ctx context.Context, in hookobs.Invocation) {
	// Deferred so that a call whose wrapper panics is logged too. The panic is
	// not recovered here: hookobs reports it, as it does without the log.
	defer t.log.OnModelInvocation(ctx, in)
	if t.wrapper != nil {
		t.wrapper.OnModelInvocation(ctx, in)
	}
}

// adaptCodeRefs converts the internal code-ref shape into the exported one.
//
// It allocates a fresh slice rather than reslicing the internal one. The engine
// shares a single backing array across every invocation an agent makes (and, on
// the fallback path, across two agents), so handing it out directly would let
// one observer's write reach another invocation's record — the same aliasing
// hazard copyFloat64 exists for. The strings themselves are immutable and are
// shared, so this stays O(number of files), not O(payload bytes).
func adaptCodeRefs(refs []hookobs.CodeRef) []CodeRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]CodeRef, len(refs))
	for i, r := range refs {
		out[i] = CodeRef{Path: r.Path, Body: r.Body}
	}
	return out
}

// reviewObserverAdapter is observerAdapter's counterpart for completed
// reviews: the only place hookobs.ReviewReport and ReviewReport meet.
type reviewObserverAdapter struct {
	observer ReviewCompleteObserver
}

func (a reviewObserverAdapter) OnReviewComplete(ctx context.Context, in hookobs.ReviewReport) {
	rep := ReviewReport{
		RunID:           in.RunID,
		ReviewDir:       in.ReviewDir,
		Base:            in.Base,
		Head:            in.Head,
		PRNumber:        in.PRNumber,
		Partial:         in.Partial,
		AgentsTotal:     in.AgentsTotal,
		AgentsSucceeded: in.AgentsSucceeded,
		AgentsFailed:    in.AgentsFailed,
		Reconciled:      in.Reconciled,
		Findings:        in.Findings,
	}
	// Copied, not shared, so a consumer that writes to the map cannot reach
	// back into the producer's value.
	if in.FindingsBySeverity != nil {
		rep.FindingsBySeverity = make(map[string]int, len(in.FindingsBySeverity))
		for k, v := range in.FindingsBySeverity {
			rep.FindingsBySeverity[k] = v
		}
	}
	a.observer.OnReviewComplete(ctx, rep)
}

// fixObserverAdapter is the only place hookobs.FixReport and FixApplied meet.
type fixObserverAdapter struct {
	observer FixAppliedObserver
}

func (a fixObserverAdapter) OnFixApplied(ctx context.Context, in hookobs.FixReport) {
	fa := FixApplied{RunID: in.RunID}
	// Copied, not shared, so a consumer that writes to the slice cannot reach
	// back into the producer's value.
	if len(in.Files) > 0 {
		fa.Files = make([]AppliedFile, len(in.Files))
		for i, f := range in.Files {
			fa.Files[i] = AppliedFile{Path: f.Path, Diff: f.Diff}
		}
	}
	a.observer.OnFixApplied(ctx, fa)
}

// adaptToolCalls converts the internal tool-call shape into the exported one.
func adaptToolCalls(calls []hookobs.ToolCall) []ModelToolCall {
	if len(calls) == 0 {
		return nil
	}
	out := make([]ModelToolCall, len(calls))
	for i, c := range calls {
		out[i] = ModelToolCall{ID: c.ID, Name: c.Name, Arguments: c.Arguments}
	}
	return out
}

// callLogKey is the context key for the process's call log, which withHooks sets
// and executeRoot reads.
type callLogKey struct{}

// executeRoot runs the command, then reports the size of each full call log it
// wrote. Only then is a log at its final size, and runMain prints the command's
// error after this, so the error stays the last line on stderr.
func executeRoot(ctx context.Context, root *cobra.Command) (*cobra.Command, error) {
	cmd, err := root.ExecuteContextC(ctx)
	w, _ := ctx.Value(callLogKey{}).(*calllog.Writer)
	w.ReportSizes() // nil-safe: runMain can be called without withHooks
	return cmd, err
}

// withHooks attaches hooks to ctx so every client-construction site can find
// them. Unexported: registration is via Main and MainWithHooks, not by
// hand-building a context, which keeps the public surface to those two.
//
// The model observer is always attached, because the call log is part of it.
// withHooks runs once per process, so every review of an `atcr serve` shares
// one writer, which routes each record to its own review folder.
//
// The review observer is attached only when one is set: wrapping a nil
// ReviewComplete in the adapter would give hookobs a non-nil interface, and
// ReviewComplete would then call through to a nil observer.
func withHooks(ctx context.Context, hooks Hooks, stderr io.Writer) context.Context {
	tee := callLogTee{log: calllog.New(calllog.ModeMeta, stderr)}
	ctx = context.WithValue(ctx, callLogKey{}, tee.log)
	if hooks.ModelInvocation != nil {
		tee.wrapper = observerAdapter{observer: hooks.ModelInvocation}
	}
	ctx = hookobs.NewContext(ctx, tee, stderr)
	if hooks.ReviewComplete != nil {
		ctx = hookobs.WithReviewObserver(ctx, reviewObserverAdapter{observer: hooks.ReviewComplete}, stderr)
	}
	// Attached only when set, for the same reason as the review observer.
	if hooks.FixApplied != nil {
		ctx = hookobs.WithFixObserver(ctx, fixObserverAdapter{observer: hooks.FixApplied}, stderr)
	}
	return ctx
}

// shutdownSignalKey is the context key carrying the process-wide shutdown
// channel. Its own type keeps it from colliding with any other package's keys.
type shutdownSignalKey struct{}

// withShutdownSignal attaches the process shutdown channel to ctx. Unexported:
// the channel is created and closed by runMain's signal handling, and a caller
// that could attach its own would be able to fake a shutdown the process is not
// actually performing.
func withShutdownSignal(ctx context.Context, ch <-chan struct{}) context.Context {
	return context.WithValue(ctx, shutdownSignalKey{}, ch)
}

// ShutdownSignal returns a channel closed when the process begins a graceful
// shutdown, or nil when ctx carries no such signal.
//
// It exists because context cancellation alone cannot tell a hook WHY it was
// cancelled. The context handed to an observer is the per-agent context, which
// is also cancelled by that agent's own `--timeout` on an otherwise healthy
// run. An observer that treats every cancelled context as a shutdown will
// abandon work for ordinary per-agent timeouts; one that treats none of them as
// a shutdown will hold the process open past the graceful-shutdown budget. This
// channel is the distinction: it closes only when a signal actually arrived.
//
// A returned nil channel blocks forever in a select, so an observer written
// against this API degrades to "always wait" when it is absent — the behaviour
// before this signal existed — rather than to a new failure mode.
//
// The intended use bounds cleanup without truncating it on a healthy run:
//
//	select {
//	case err := <-done:
//		// delivered
//	case <-cli.ShutdownSignal(ctx):
//		// shutting down: stop waiting, report the record as unconfirmed
//	}
func ShutdownSignal(ctx context.Context) <-chan struct{} {
	ch, _ := ctx.Value(shutdownSignalKey{}).(<-chan struct{})
	return ch
}

// MainWithHooks is Main with caller-supplied observers. It runs the identical
// lifecycle — signal handling, telemetry drain, exit-code mapping — because it
// IS the same code path: both entry points delegate to runMain, neither wraps
// the other, and Main passes a zero Hooks. With a zero Hooks the behaviour is
// therefore identical to Main.
//
// Either way each model call that belongs to a review is also recorded in the
// local call log (internal/calllog). A registered observer is called first, and
// the log cannot change what it receives.
//
// Coverage: the observer fires for `atcr review` — including its --verify,
// --debate, and --auto-fix stages — plus `atcr review --resume`, `atcr verify`,
// `atcr debate`, `atcr benchmark run`, and the equivalent MCP tools served by
// `atcr serve`. It does NOT cover `atcr doctor`, whose provider self-test uses
// a separate completer interface and never reaches this seam, so a doctor run
// produces no observations.
//
// The intended caller is a wrapper binary that needs to observe model traffic
// without vendoring the command tree:
//
//	type auditGateway struct{ ... }
//
//	func (g auditGateway) OnModelInvocation(ctx context.Context, mi cli.ModelInvocation) {
//		g.record(ctx, mi) // redact before persisting — see ModelInvocation
//	}
//
//	func main() {
//		hooks := cli.Hooks{ModelInvocation: auditGateway{}}
//		os.Exit(cli.MainWithHooks(context.Background(), os.Stdout, os.Stderr, hooks))
//	}
//
// See ModelInvocation for the sensitive-data handling that registering an
// observer makes the caller responsible for.
func MainWithHooks(ctx context.Context, stdout, stderr io.Writer, hooks Hooks) int {
	return runMain(withHooks(ctx, hooks, stderr), stdout, stderr)
}

// newCompleter builds the completer the fan-out engine drives, wrapping it in
// the observing decorator that withHooks set up. Every cli call site that
// hands a completer to internal/fanout must go through here — a bare
// llmclient.New() at such a site is an invisible audit gap, which
// TestHooks_ModelClientsAreObserved guards against.
func newCompleter(ctx context.Context) fanout.Completer {
	return hookobs.Wrap(ctx, llmclient.New())
}
