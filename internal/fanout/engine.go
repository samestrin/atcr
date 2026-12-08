package fanout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samestrin/atcr/internal/circuitbreaker"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/metrics"
	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/stream"
	"github.com/samestrin/atcr/internal/tools"
)

// errTruncatedZeroFindings marks a reviewer slot demoted by the truncation-
// failover policy: the response hit finish_reason=length with zero parsed
// findings, so it is failed (not recorded as a clean review) to engage the
// fallback chain (Epic 19.5).
var errTruncatedZeroFindings = errors.New("response truncated (finish_reason=length) with zero parsed findings")

// errEmptyResponse marks a slot demoted because the reviewer returned no
// content at all. Unlike a truncated runaway it carries no provider flag, so
// without this gate nothing notices it: the slot is recorded as a clean
// zero-finding review, which on a leaderboard is the opposite of what happened.
// This is the case agent brad hit on four cases of the 35.16.2 dry-run while
// kai, which DID set the truncation flag, failed over correctly.
var errEmptyResponse = errors.New("reviewer returned an empty response")

// The silent-lane thresholds (Epic 35.16.11.2.2.7 T1). A thinking-declared
// reviewer that answers the clean-review sentinel in fewer than
// silentLaneMaxTokensOut output tokens on more than silentLaneMinTokensIn input
// tokens most likely skipped its review rather than finished it: ronin-backup
// replied NO FINDINGS in 10 tokens on about 158k in. Both bounds are strict.
// Named, not inlined, because Epic 35.16.11.2.2.8 counts silent chunks
// (`silent_chunks`) on the same two numbers.
const (
	silentLaneMaxTokensOut = 50
	silentLaneMinTokensIn  = 10000
)

// isSilentLane is the one silent-lane predicate (Epic 35.16.11.2.2.8 T1): the
// 35.16.11.2.2.7 warning and the per-chunk SilentChunks count both call it, so
// the two cannot drift. noFindings is stream.IsNoFindings of the think-stripped
// reply, computed once by the caller, which reuses it for the unparseable
// check; tokens are the one attempt's, never a chunked persona's sum.
//
// An attempt's tokens are still summed across its turns: a tool-loop agent's
// usage covers every tool round-trip, not just the final answer. So a tool
// agent whose final turn answered NO FINDINGS in a handful of tokens can read
// as not silent here, and its chunk is not counted in `silent_chunks` — a
// false `fit`. The sum only grows the token counts, so it can never make a
// genuine review read as silent: never a false `unfit`. Documented, not
// changed (Epic 71): per-turn usage is not recorded.
func isSilentLane(noFindings bool, tokensIn, tokensOut int, inv llmclient.Invocation) bool {
	return noFindings && tokensOut < silentLaneMaxTokensOut &&
		tokensIn > silentLaneMinTokensIn &&
		registry.ThinkingEnabled(inv.Thinking, inv.ThinkingLevel)
}

// Completer abstracts the LLM chat call so the engine can be driven by a fake in
// tests (deterministic concurrency/fallback assertions) while production uses
// *llmclient.Client. The engine consumes the interface; the client returns a
// concrete type.
type Completer interface {
	Complete(ctx context.Context, inv llmclient.Invocation) (string, error)
}

// UsageCompleter is the optional usage-reporting extension of Completer: it
// returns the same content plus the provider's token usage for the call. The
// single-shot path type-asserts for it (the same pattern as ChatCompleter) so a
// completer that does not implement it degrades to the plain Complete path with
// zero usage. *llmclient.Client satisfies it via CompleteWithUsage.
type UsageCompleter interface {
	CompleteWithUsage(ctx context.Context, inv llmclient.Invocation) (string, llmclient.UsageData, []llmclient.CallRecord, error)
}

// MetaCompleter is the truncation-aware extension of Completer: it returns the
// content plus the provider's response metadata (token usage, per-call records,
// and whether the response was truncated on finish_reason "length"). The
// single-shot path type-asserts for it FIRST — before UsageCompleter — so a
// completer that reports truncation surfaces it onto the Result; a completer that
// implements only UsageCompleter or Complete degrades gracefully with
// ResponseTruncated false and zero usage. *llmclient.Client satisfies it via
// CompleteWithMeta (Epic 19.5).
type MetaCompleter interface {
	CompleteWithMeta(ctx context.Context, inv llmclient.Invocation) (llmclient.Completion, error)
}

// ChatCompleter is the multi-turn extension of Completer: it carries a message
// history plus tool definitions and returns the assistant turn (which may
// request tool_calls). The engine selects it via a type assertion only when an
// agent has Tools enabled; a completer that does not implement it (or a missing
// dispatcher) degrades the agent to the single-shot Complete path. *llmclient.Client
// implements both Complete and Chat, so production agents loop while the doctor
// package's separate Completer is unaffected.
type ChatCompleter interface {
	Completer
	Chat(ctx context.Context, inv llmclient.Invocation, messages []llmclient.Message, toolDefs []llmclient.ToolDef) (*llmclient.ChatResponse, error)
}

// reviewCache is the diff cache (Epic 5.2) the engine consults for non-tool
// (single-shot) agents: Get replays a prior reviewer output for an unchanged
// payload+model+persona, Put stores a fresh one. *cache.Store satisfies it; the
// interface keeps the engine decoupled from the storage implementation (mirrors
// toolDispatcher). nil (the default) disables caching entirely.
type reviewCache interface {
	Get(key string) (string, bool, error)
	Put(key, content string) error
}

// toolDispatcher executes a single tool call against the snapshot sandbox,
// returning bounded content (never panicking — a tool failure is a *tools.ToolError
// the loop relays to the model as a role:"tool" result). *tools.Dispatcher
// satisfies it; tests inject a fake. The interface is the only coupling between
// the agent loop and the tool harness.
type toolDispatcher interface {
	Execute(ctx context.Context, name string, args json.RawMessage) (tools.ToolResult, error)
}

// Agent is a fully-resolved reviewer ready to invoke: the LLM call parameters,
// the rendered persona prompt, the payload mode it saw, and any byte-budget
// truncation recorded for its status.json.
type Agent struct {
	Name string
	// Provider is the logical provider name (the registry Providers map key). The
	// engine threads it onto the request context in invokeAgent so llmclient.send
	// can key the per-provider circuit breaker (Epic 4.5). It is intentionally NOT
	// a field on Invocation: BaseURL is a lossy proxy for provider identity (two
	// providers can share a base_url; trailing-slash variants splinter one). Empty
	// (direct construction / a fallback that did not set it) no-ops the breaker.
	Provider    string
	Invocation  llmclient.Invocation
	Prompt      string
	PayloadMode string
	Truncation  payload.Truncation

	// DiffTruncation is the diff-wide byte-budget shed this agent's payload was
	// built under, stamped only on chunk-slots (the bulk path records the real
	// value in Truncation above). invokeAgent copies it to Result, where
	// mergeResultGroup promotes it onto the merged persona record. See
	// Result.DiffTruncation for why it cannot live in Truncation per chunk.
	DiffTruncation payload.Truncation

	// CodeContext is the per-file breakdown of the payload THIS agent was sent,
	// recovered by renderAgent from the same payload text it renders into the
	// prompt (Epic 35.0). The chunked strategy gives each chunk-slot a different
	// subset of the diff, so this is per-agent, not per-review — an audit
	// consumer asking "which files did this call see" cannot answer it from the
	// review-wide file list. Nil on a bare/direct-constructed Agent (doctor,
	// tests) and on any payload shape the parser cannot attribute to files,
	// which observers treat as "no code context" rather than as an error.
	CodeContext []hookobs.CodeRef
	// TimeoutSecs bounds this single agent's call within the global deadline; 0
	// means "use the global context deadline only".
	TimeoutSecs int

	// ChunkTotal is the number of chunk-Slots this persona's diff was split into by
	// the chunked strategy (Epic 19.10 F3/F6). 0 or 1 means unchunked — a single
	// call. invokeAgent reads it to scale this call's deadline (scaledTimeoutSecs)
	// and stamps it onto Result.ChunkCount for diagnosability (F8). Run reads the
	// slot primary's value to scale the unit deadline (unitDeadline) the same way.
	// A bare/direct-constructed Agent (doctor, tests) leaves it 0 — zero
	// regression.
	ChunkTotal int

	// Per-agent payload-sizing record (Epic 19.10 F8), computed by buildSlots/
	// renderAgent from this agent's OWN model window and stamped onto Result by
	// invokeAgent so status.json/summary.json can report why the payload was sized
	// as it was. A fallback carries its OWN re-derived budget/window. All zero on a
	// bare/direct-constructed Agent, so unsized paths stay byte-identical (omitempty
	// downstream). EffectiveBudget is the input byte budget the payload was shed
	// to: the PAYLOAD-TIER budget — the agent's own EffectiveByteBudget, capped by
	// payload_byte_budget — LESS the SCOPE CONSTRAINT block the prompt actually
	// carries. WHICH block that is depends on the path, so a consumer normalizing
	// two agents must read the path off the record before applying a formula:
	//
	//   review_strategy: chunked, multi-chunk DIFF — the CHUNK-TIER block
	//     (chunkScopeConstraint, capped against min(agent budget,
	//     chunk_byte_budget)), so the two operands deliberately sit at different
	//     tiers. The budget operand stays payload-tier because switching it to
	//     chunkPlanBudget would misreport the global shed (review.go's chunked
	//     sizing record explains).
	//   BASELINE multi-chunk (--all / --dir) and BULK — the PAYLOAD-TIER block
	//     (agentScopeConstraint, capped against the agent budget). chunk_byte_budget
	//     is not consulted on a baseline scan at all, so a reader who sees
	//     ChunkTotal > 1 must NOT assume the chunk-tier formula above: baseline
	//     records also carry ChunkTotal > 1.
	//
	// On EITHER path EffectiveBudget is NOT the size any individual chunk was cut
	// to, because the per-chunk line budget is separately clamped by
	// cfg.Settings.ChunkByteBudget, an operator-settable ceiling that can sit far
	// below payload_byte_budget (the two are equal only when chunk_byte_budget is
	// unset and inherits it). Read it as "what the whole payload was shed to", which
	// is the quantity that decides which files were DROPPED, and read
	// chunk_byte_budget for the chunk regime. ResolvedWindow is the model's context
	// window (tokens);
	// ReservedOutputTokens the output cap held back — the RESOLVED per-agent value
	// (resolveMaxTokens: --max-tokens -> the agent's max_tokens -> defaultMaxTokens),
	// not a constant a consumer may substitute; and
	// DegradationAction which action fired ("chunk"/"truncate"/"" for none).
	EffectiveBudget      int64
	ResolvedWindow       int
	ReservedOutputTokens int
	// ReasoningReserveTokens is the EXTRA output-token reservation a tool-loop
	// agent's sizing holds back for replayed reasoning, on top of
	// ReservedOutputTokens. 0 for a single-shot agent (it replays nothing) and for an
	// unfunded one. Separate from ReservedOutputTokens because that field's value is
	// the resolved output cap and is pinned as such; the two are read together to
	// recover the reservation the payload was actually sized against
	// (TD internal/fanout/review.go:3115).
	ReasoningReserveTokens int
	DegradationAction      string

	// ResolvedMaxTokens is the output cap resolved for this agent, recorded
	// UNCONDITIONALLY whenever the agent was sized — unlike ReservedOutputTokens,
	// which is what the budget could actually FUND and is therefore 0 on the
	// zero-budget arm.
	//
	// The two differ exactly where it matters. On a record with effective_budget 0 and
	// degradation_action overflow, ReservedOutputTokens is 0 (correctly: nothing was
	// funded) and the cap that consumed the window appeared nowhere — not here, not in
	// payload.Manifest, which records max_parallel and timeout_secs but no cap, and not
	// recoverable from config, since --max-tokens is re-resolved from live config on a
	// resume. So an operator reading the artifact afterwards could not tell whether the
	// WINDOW or the CAP closed the budget, which is the one question the zero-budget
	// remedy asks them to decide.
	ResolvedMaxTokens int

	// chunkFiles is the set of repo-relative file paths THIS agent's baseline
	// (--all/--dir) chunk carries; nil means the slot vouches for NOTHING. See
	// uncoveredBaselineFiles for the attribution contract and the nil polarity.
	chunkFiles []string

	// chunkMaxLines is the per-model chunk line budget (Epic 19.10 F3) this agent's
	// payload was sized under. Unexported because it is never persisted, only folded
	// into the diff-cache sizing token (F7) and reused by buildFallbackAgent so a
	// fallback keys under the SAME chunk regime with its OWN byte budget. 0 on the
	// bulk (non-chunked) path.
	chunkMaxLines int

	// swap records what the response_format ## Output Format swap changed
	// (output_format_swap.go). buildFallbackAgent rebuilds the pre-swap text from
	// it on demand — swapSpan.rebuildUnswapped — and re-applies the swap keyed on
	// the FALLBACK's own declaration, so a fallback never inherits its primary's
	// prompt contract. Storing the span instead of the pre-swap text keeps a
	// declared agent from holding a second full copy of the prompt (payload
	// included) for the whole run. Zero value = no swap: the unswapped text IS
	// Prompt (undeclared or hand-built agent).
	swap swapSpan
	// payloadStart is where the rendered payload begins in the unswapped text
	// (swapSpan.rebuildUnswapped); the swap only searches the text before it. 0 on
	// a hand-built Agent, so a declared fallback of one appends the shared block
	// rather than search.
	payloadStart int
	// secretGuarded marks a prompt whose payload already passed the secret
	// guard (Epic 35.20) in renderAgent. A fallback that inherits it ships the
	// same payload, so it does not scan (and warn) a second time. False on a
	// hand-built Agent, whose fallback therefore scans its inherited prompt.
	secretGuarded bool

	// Retry/backoff (Epic 4.6): the agent's effective retry budget and base
	// delay (ms), resolved by renderAgent from the per-agent override layered over
	// the global Settings. invokeAgent threads them onto the call context so the
	// shared client's dispatch honors them. InitialBackoffMs > 0 is the
	// "configured" sentinel: a bare Agent (doctor/direct construction) leaves it
	// 0 and keeps the client's own default budget. MaxRetries 0 is a valid
	// budget (single attempt) and is applied whenever InitialBackoffMs is set.
	MaxRetries       int
	InitialBackoffMs int

	// Tool-loop configuration (Epic 2.0). Tools enables the multi-turn agent
	// loop; when false the agent runs single-shot exactly as in 1.x. MaxTurns
	// caps Chat-with-tools turns (default 10 applied at registry load when
	// Tools is true); ToolBudgetBytes caps cumulative tool-result bytes (0 =
	// unlimited). These are threaded from the resolved AgentConfig by renderAgent.
	Tools           bool
	MaxTurns        int
	ToolBudgetBytes int64
	// SupportsFC is this agent's model's function-calling capability, threaded
	// from the registry (per-agent, not per-lane). A tools:true agent whose model
	// lacks it degrades to single-shot regardless of the harness being wired.
	SupportsFC bool
	// ReplayReasoningOff is this agent's own replay_reasoning: off (Epic
	// 35.16.11.2.2.9), threaded from the registry per agent, never from a
	// primary to its fallback. When true the tool loop re-sends each assistant
	// turn without its reasoning members and counts no replayed reasoning bytes.
	ReplayReasoningOff bool

	// Exec marks an execution-enabled agent (Epic 11.0). When true AND the
	// dispatcher has a sandbox backend wired (EnableExecution), this agent is
	// offered the run_tests/run_script tools so it can reproduce findings by
	// running code. It is gated by the `--exec` opt-in and is false for every
	// agent otherwise, preserving the read-only contract for the rest of the pool.
	Exec bool

	// Review-constraint guardrails (Epic 2.2), threaded from the resolved
	// AgentConfig by renderAgent and carried onto the Result so findingsFor can
	// enforce them. Scope is applied earlier (as soft prompt injection) and is
	// not carried here. A fallback inherits these from its primary (the
	// constraint follows the slot, like the persona prompt).
	MinSeverity string
	MaxFindings *int

	// rePacked marks an agent whose payload was RE-PACKED against its own byte
	// budget rather than inherited from the primary it substitutes for (Epic
	// 35.16.5.4 T2). Only a fallback can carry it. It is what tells baseline
	// coverage that this slot's "all succeeded" no longer implies "everything the
	// slot was tagged with was reviewed" — the inference the allOK short-circuit
	// rests on.
	rePacked bool

	// CacheKey is the diff-cache key (Epic 5.2) for this agent's review call,
	// derived by renderAgent/buildFallbackAgent from the FULL rendered prompt
	// (which subsumes payload, persona, the per-agent scope focus, and the
	// base/head refs — every text input to the model), the model id, and the
	// temperature. The engine uses it to look up / store this agent's raw review
	// output, so a re-run over an unchanged diff replays the prior result without
	// an API call. Empty means "not cacheable" (a directly-constructed Agent, the
	// doctor self-test) and the engine always calls live for it.
	CacheKey string
}

// Slot is one reviewer position in the roster: a primary agent plus its
// resolved fallback chain (each a full Agent). Serial marks slots that must run
// sequentially in the serial lane (rate-limited providers). The engine tries
// Primary, then each Fallback in order, until one succeeds.
type Slot struct {
	Primary   Agent
	Fallbacks []Agent
	Serial    bool

	// entries is the payload this slot was built from, as the FileEntry list its
	// Primary actually shipped — the re-pack source a fallback needs to shed
	// against its OWN budget (Epic 35.16.5.4 T1). Unexported: it is fan-out
	// internal state, not part of the engine's public contract.
	//
	// It is carried rather than recovered because recovery is shape-dependent:
	// Agent.CodeContext comes from EntriesFromRenderedPayload, which does not
	// recognize every payload shape and yields nothing for the ones it misses
	// (see inheritedPayloadFits). A re-fit driven off that would silently shed
	// EVERY file for exactly the payloads nothing else can vouch for, which
	// looks like a working re-fit and is not one.
	//
	// EMPTY means "this slot's payload was never entry-decomposed", never "this
	// slot shipped nothing" — the review_strategy=chunked diff path splits text
	// on diff markers (chunkDiff) and has no FileEntry list at all. That
	// polarity is load-bearing: buildFallbackAgent must decline to re-fit an
	// entry-less slot and keep the honest warn-and-ship, rather than re-pack
	// against an empty list.
	entries []payload.FileEntry

	// deferredBins is set only on a baseline persona's LAST chunk slot when the
	// maxChunksPerAgent ceiling cut its partition (Epic 35.16.13 T2): the file
	// sets of the bins past the ceiling, in partition order. They are never
	// dispatched; the chunks.json ledger records them as deferred after the
	// persona's dispatched bins.
	deferredBins [][]string

	// resumedBin marks a baseline bin a chunk-aware resume rebuilt from the
	// persona's prior chunks.json (Epic 35.16.13 T4). Such a bin is recorded in
	// the chunk ledger even when it is the persona's only dispatched bin, so the
	// resume merges it with the bins already reviewed instead of overwriting them.
	resumedBin bool

	// overWindow marks a baseline bin holding a single file larger than its
	// reviewer's context window (Epic 35.16.14 fix AC1b). It is still dispatched
	// once, since a fallback with a bigger window may serve it, but the outer
	// per-unit retry never requeues it, and chunks.json records why it went
	// unreviewed (chunkRecordBin.OverWindow).
	overWindow bool

	// render, when set, rebuilds this unit's prompts — the primary's and every
	// fallback's — when a worker leases it (Epic 35.16.14 F1). Such a slot is held
	// in the plan with its rendered prompt text dropped (deferRender), so the
	// prompt bytes resident during a run follow the units in flight, which
	// max_parallel bounds, rather than the number of units planned. Everything
	// else on the slot is the prepare-time render's, and render reproduces it: it
	// re-runs the same deterministic build from the same inputs, quietly, since
	// that build already emitted its warnings. nil (every non-baseline slot and
	// any hand-built one) means the slot already carries its prompts.
	render func() (Slot, error)
}

// leased returns the slot a worker runs: s itself, or for a slot that defers its
// render, the freshly rendered unit. The caller drops it once the unit settles.
func (s Slot) leased() (Slot, error) {
	if s.render == nil {
		return s, nil
	}
	return s.render()
}

// deferRender returns s as the plan holds it until lease time: every agent's
// prompt-bearing text dropped and render set to rebuild it.
func (s Slot) deferRender(render func() (Slot, error)) Slot {
	s.Primary = s.Primary.withoutPrompt()
	fbs := make([]Agent, len(s.Fallbacks))
	for i, fb := range s.Fallbacks {
		fbs[i] = fb.withoutPrompt()
	}
	s.Fallbacks = fbs
	s.render = render
	return s
}

// withoutPrompt drops every field of a that holds rendered prompt text: the
// prompt itself, the per-file CodeContext (its bodies are substrings of the
// payload and would keep it alive), and the output-format swap span (its section
// is a substring of the prompt). Nothing reads them before a call.
func (a Agent) withoutPrompt() Agent {
	a.Prompt, a.Invocation.Prompt = "", ""
	a.CodeContext = nil
	a.swap = swapSpan{}
	return a
}

// Result is the outcome of one slot after fallback resolution. Status is one of
// StatusOK/StatusFailed/StatusTimeout. FallbackUsed/FallbackFrom record which
// agent actually answered when a fallback took over. Agent names the agent that
// produced the result (the primary's name — attribution follows the slot, not
// the substitute), while FallbackFrom records the primary when a fallback ran.
// FallbackModel records the model that ACTUALLY SERVED the slot when a fallback
// ran — the substituted-TO net model. It is distinct from FallbackFrom (the
// substituted-FROM primary/persona name): reconcile's distinct-reviewer
// de-weighting (Epic 19.10 F5) collapses on FallbackModel, since two personas
// backed by the SAME net model are one independent voice, whereas each persona's
// FallbackFrom is its own unique name and would never collapse.
type Result struct {
	Agent         string
	Content       string
	Status        string
	Err           error
	DurationMS    int64
	FallbackUsed  bool
	FallbackFrom  string
	FallbackModel string
	PayloadMode   string
	Truncation    payload.Truncation

	// Requeues counts the times the unit failed retryably and went back to the
	// work queue (Epic 35.16.14 T3); UnitAttempts is how many times it was
	// leased in all. Both stay zero for a unit that never requeued, so status.json
	// is unchanged for it. A merged persona sums Requeues and keeps the highest
	// UnitAttempts.
	Requeues     int
	UnitAttempts int
	// failedFastOnly marks a failed walk on which every chain member failed fast
	// on an open circuit breaker, so no call was made (Epic 35.16.14 fix AC1a).
	// Only such a lease waits for the breaker without spending an attempt; a walk
	// whose primary made a real call and whose fallback then failed fast spent
	// one. In-process only, read by the outer retry.
	failedFastOnly bool
	// primaryServerErr marks a walk whose primary answered HTTP 5xx, whether a
	// fallback then served it or the whole chain failed: the throttle counts the
	// primary's lane, not the walk's outcome. In-process only.
	primaryServerErr bool

	// DiffTruncation is the DIFF-WIDE byte-budget shed (buildPayloads' global
	// ApplyByteBudgetPreferEscalated pass), carried alongside — never instead of —
	// the per-slot Truncation above.
	//
	// It exists because the chunked strategy renders every chunk-slot with a neutral
	// Truncation on purpose: the shed is a property of the whole payload, so a
	// per-chunk copy would have each chunk claim dropped files that never appeared in
	// it. Left only there, the fact reached no artifact at all — every chunked agent's
	// status.json reported truncated=false while 40 of 73 files had been shed
	// (observed 2026-08-15), contradicting AgentStatus' "never silent (AC 06-03)".
	//
	// Promoted into the merged persona's Truncation at BOTH of mergeChunkResults'
	// exits — mergeResultGroup for a multi-chunk persona, and promoteDiffTruncation
	// directly on the single-result fast path (chunker.go) — so the diff-wide fact is
	// recorded exactly ONCE per agent rather than once per chunk, and whether a
	// persona's chunk set happened to collapse to one result cannot change what its
	// status.json reports. The bulk path never sets it — it already carries the real
	// value in Truncation.
	DiffTruncation payload.Truncation
	// ThreatMapDropped is the run's threat-map drop list (Epic 37.0), stamped
	// onto each merged result by runEngine and published as status.json
	// threat_map_dropped. nil when the run did not map.
	ThreatMapDropped []string
	// ImagesSentOffMachine marks the visual review's result when its
	// screenshots went to a non-loopback vision endpoint (--allow-cloud-vision,
	// Epic 36.0.2), published as status.json images_sent_off_machine.
	ImagesSentOffMachine bool

	// servedChunkFiles is the baseline coverage tag of the chain member that
	// ACTUALLY SERVED this slot (Epic 35.16.5.4 T3), stamped by invokeSlot. It
	// equals the primary's tag in every case except a re-packed fallback, which
	// reviewed a strict subset — so attributing coverage to the primary's tag
	// would mark files as reviewed that nothing read, and CommitBaselineIndex
	// would then skip them on the next scan.
	//
	// Unexported for the same reason Agent.chunkFiles is: it is fan-out-internal
	// attribution state, not part of the engine's public result contract. nil
	// means "this slot's server vouches for nothing" — never "for everything";
	// see uncoveredBaselineFiles for why that polarity is load-bearing.
	servedChunkFiles []string
	// servedRePacked is true when the serving agent re-packed its payload. It
	// gates the allOK short-circuit: "every slot succeeded" only implies "the
	// whole payload was covered" while every slot reviewed its full tagged set,
	// and a re-pack is precisely the case where that stops being true.
	servedRePacked bool

	// Review-constraint guardrails (Epic 2.2), threaded from the resolved
	// AgentConfig by renderAgent so findingsFor can enforce them per source.
	// MinSeverity drops findings below the floor; MaxFindings caps the count
	// (severity-sorted). Both empty/nil mean "no constraint".
	MinSeverity string
	MaxFindings *int

	// ResponseTruncated is true when the provider stopped this agent's
	// content-bearing response on finish_reason "length" (token budget exhausted),
	// as reported by the single-shot MetaCompleter path or the tool loop's final
	// Chat turn. It is DISTINCT from Truncation above (byte-budget payload
	// truncation): this marks the MODEL response as cut off. The reviewer
	// truncation-failover policy (WithTruncationFailover) uses it to demote a
	// truncated-and-empty slot to StatusFailed so the fallback chain engages, and
	// statusFor surfaces it as the per-agent response_truncated marker (Epic 19.5).
	ResponseTruncated bool

	// Salvaged marks that the provider returned EMPTY content and the client
	// promoted its chain-of-thought into Content (llmclient.Completion.Salvaged).
	// Distinct from ResponseTruncated: a stop-reason salvage is NOT truncated,
	// so it slips past every truncation gate while carrying one model's raw
	// reasoning as a purported review. The diff cache refuses to store it (a
	// later same-diff run would replay the reasoning as a clean review), and
	// consumers that trust Content as a statement or verdict (debate seats,
	// the skeptic) must read it (TD internal/llmclient/client.go:394). So does
	// this package's own findings parser: parseFindings refuses a salvaged
	// reply only when it is also response-truncated (Salvaged AND
	// ResponseTruncated); a salvage on a stop reason is a finished answer and is
	// parsed. Per chunk the test is the bin's own SalvagedOnStop instead.
	Salvaged bool

	// SalvagedOnStop is WHY a single reply salvaged: the provider stopped on a
	// finish reason other than a length cutoff, so the salvage is a finished answer
	// on the reasoning channel rather than an abandoned draft
	// (llmclient.Completion.SalvagedOnStop). invokeSlot copies it from the
	// Completion; the ErrSalvagedReply arm leaves it false, since no Completion
	// reached it to read a reason from. It is a per-reply fact: mergeResultGroup
	// does not fold it onto a merged result, it keeps it per bin in
	// chunkSalvagedOnStop instead.
	SalvagedOnStop bool

	// UnparseableResponse marks a StatusOK reviewer response that carried content
	// but yielded zero parseable findings. It is deliberately NOT a failure: that
	// is exactly what a genuine clean review looks like, and failing it over
	// would spend the backup model on every no-findings case. It exists so a
	// reader can tell "reviewed and found nothing" from "produced nothing a
	// parser could use" — on a leaderboard those score identically but mean
	// opposite things. The unambiguous shape (no content at all) is handled by
	// the failover gate instead, and never sets this.
	UnparseableResponse bool

	// ThinkSuppressed marks a StatusOK reply whose ENTIRE content was consumed
	// by a leading think run (the strip left an empty answer). It refines
	// UnparseableResponse: "the model produced nothing but reasoning" is a
	// different failure from "produced nothing a parser could use" — the first
	// is a model/tag-habit signal an operator can act on (switch models or fix
	// the chat template), the second a data-shape signal. Distinct signal per TD
	// internal/fanout/engine.go:533. Set only alongside UnparseableResponse.
	ThinkSuppressed bool

	// ThinkOnlyAttempts counts the chain members whose reply was wholly a leading
	// think run on THIS walk. Accumulated on the Result rather than only in a local,
	// because the gate that demotes a TRUNCATED think-only reply increments a local
	// and then the StatusOK block — which unconditionally returns — swallowed the
	// non-truncated arm entirely, so the walk-level warning could never fire for the
	// finish_reason=stop shape it was written for (TD internal/fanout/engine.go:1083).
	//
	// An IN-PROCESS diagnostic by choice, not a published one: it is not copied into
	// AgentStatus (artifacts.go), so status.json and summary.json never carry it, and
	// its only reader is mergeResultGroup's per-persona sum (chunker.go). The walk's
	// think-only cost reaches the operator through the warn line invokeSlot logs
	// when the walk ends, and the reply shape through think_suppressed. Publishing the
	// count would add a status.json field for a number that line already shows, so
	// the stamps below exist for that sum, and for whatever in-process reader comes
	// next (TD internal/fanout/engine.go:1160).
	ThinkOnlyAttempts int

	// UnparseableChunks counts a chunked persona's chunks that set
	// UnparseableResponse. mergeResultGroup sets it; the merged
	// UnparseableResponse means zero parseable findings persona-wide.
	UnparseableChunks int

	// SilentChunks counts the chunks whose reply met the silent-lane predicate
	// (isSilentLane): a thinking-declared reviewer answering NO FINDINGS in very
	// few tokens on a large payload. invokeSlot sets it to 1 on such a reply, so a
	// single-shot persona carries it directly; mergeResultGroup sums it over a
	// chunked persona's chunks. A fit signal only — no outcome reads it.
	SilentChunks int

	// Tool-loop accounting (Epic 2.0). Tools records that this was a tool-enabled
	// agent (so status.json emits explicit zero counters even on the degrade
	// path, while pure single-shot agents keep them absent). Turns/ToolCalls/
	// ToolBytes are the actual loop usage; ToolsDegraded marks a tool agent that
	// fell back to single-shot; TrippedBudgets names every budget that halted the
	// loop ("max_turns", "tool_budget_bytes", "timeout_secs"). ToolsRequested
	// preserves the original tools:true intent even when the agent degraded, so
	// status.json can show what was asked for versus what ran.
	Tools          bool
	Turns          int
	ToolCalls      int
	ToolBytes      int64
	ToolsDegraded  bool
	ToolsRequested bool
	TrippedBudgets []string
	// ToolsDegradedReason names WHY this agent fell back to single-shot, from
	// the closed vocabulary in degradeReason* below. Empty whenever
	// ToolsDegraded is false. Recorded because tools_degraded alone cannot
	// distinguish an incapable backup model from an unwired harness.
	ToolsDegradedReason string

	// CacheHit marks a result served from the diff cache (Epic 5.2) instead of a
	// live API call. The replayed result carries the cached Content with zero
	// token usage and no CallRecords, so the run's API-call and cost metrics
	// reflect that no provider round-trip happened.
	CacheHit bool

	// UnreviewedChunks is the number of a chunked persona's bins (Epic 14.3) that
	// failed so their files went unreviewed, while the persona still reports
	// StatusOK because at least one chunk succeeded. Zero for the common
	// full-coverage and bulk-strategy cases. mergeResultGroup sets it; statusFor
	// surfaces it in status.json/summary.json so a CI gate can react to partial
	// coverage instead of trusting a green status that hid unreviewed files.
	UnreviewedChunks int

	// UnreviewedFiles and DeferredFiles are a baseline persona's file-level gap
	// (Epic 35.16.13 T6). UnreviewedFiles counts every file the persona planned
	// (its slots' tagged files plus its deferred bins) that no succeeded slot of
	// its own reviewed; DeferredFiles is the subset the maxChunksPerAgent ceiling
	// deferred. runEngine stamps both from the raw pre-merge results
	// (unreviewedFileCounts), because the merge discards chunk identity. Zero for
	// a diff review and for a fully-covered persona.
	UnreviewedFiles int
	DeferredFiles   int

	// Per-agent payload-sizing / degradation record (Epic 19.10 F8). Stamped by
	// invokeAgent from the serving Agent so status.json/summary.json record why this
	// agent's payload was sized as it was: the effective input byte budget it was
	// shed/sized to, the resolved model context window (tokens), the reserved
	// output-token cap, the number of chunks its diff was split into, and which
	// degradation action fired ("chunk"/"truncate"/"" for none). All zero/empty for
	// an agent that never went through per-model sizing (bare fixture, pre-19.10
	// run), so statusFor's omitempty tags keep those artifacts byte-identical.
	// A chunked persona's merged Result inherits these from its first chunk
	// (mergeResultGroup's out := g[0]) since every chunk shares the same values.
	EffectiveBudget      int64
	ResolvedWindow       int
	ReservedOutputTokens int
	// ReasoningReserveTokens mirrors Agent.ReasoningReserveTokens: the extra
	// output-token reservation a tool-loop agent held back for replayed reasoning.
	ReasoningReserveTokens int
	ChunkCount             int
	DegradationAction      string

	// ResolvedMaxTokens is the output cap resolved for this agent, recorded
	// UNCONDITIONALLY whenever the agent was sized — unlike ReservedOutputTokens,
	// which is what the budget could actually FUND and is therefore 0 on the
	// zero-budget arm.
	//
	// The two differ exactly where it matters. On a record with effective_budget 0 and
	// degradation_action overflow, ReservedOutputTokens is 0 (correctly: nothing was
	// funded) and the cap that consumed the window appeared nowhere — not here, not in
	// payload.Manifest, which records max_parallel and timeout_secs but no cap, and not
	// recoverable from config, since --max-tokens is re-resolved from live config on a
	// resume. So an operator reading the artifact afterwards could not tell whether the
	// WINDOW or the CAP closed the budget, which is the one question the zero-budget
	// remedy asks them to decide.
	ResolvedMaxTokens int

	// Per-agent usage accounting (Epic 3.3 scorecard). Model is the configured
	// model id; TokensIn/TokensOut are the provider-reported token counts,
	// accumulated across every Chat() turn on the tool-loop path and taken from
	// the single CompleteWithUsage() call on the single-shot path. They are
	// persisted into status.json (AgentStatus) so the reconcile-time scorecard
	// emitter — which runs in a separate process from the review — can source
	// per-reviewer model/tokens and derive cost. Zero when the completer does not
	// report usage (graceful degradation, never an error).
	Model     string
	TokensIn  int
	TokensOut int

	// Per-call client telemetry (Epic 4.11). CallRecords holds one entry per HTTP
	// attempt the client made for this agent — retries included, accumulated across
	// every Chat() turn on the tool-loop path and taken from the single
	// CompleteWithUsage() call on the single-shot path. recordAgentOutcome derives
	// the API-call count (records that ReachedWire) and the per-call latency
	// histogram from it. Nil when the completer surfaces no per-call data (a
	// Complete-only test double, or a circuit-open fail-fast), in which case
	// recordAgentOutcome falls back to the Turns-based count.
	CallRecords []llmclient.CallRecord

	// parsedFindingCount caches the number of findings parseFindings reads —
	// stream.ParseModelOutput over the think-STRIPPED content, per chunk for a
	// merged result — so the truncation-failover gate and findingsFor can share a
	// single parse instead of each parsing the content independently (TD-019).
	parsedFindingCount    int
	parsedFindingCountSet bool

	// parsedFindings is the parsed findings SLICE behind parsedFindingCount, so
	// the gate's parse and findingsFor's parse are literally the same one —
	// every result that HAS findings runs ParseModelOutput once, not twice (once
	// via ParsedFindingCount at the gate, once via parseFindings in findingsFor).
	// The cached slice is returned by reference: findingsFor mutates it in place
	// (Reviewer stamping, and enforceConstraints' severity sort on a cap) — both
	// idempotent against the cache, since every consumer of this Result lineage
	// stamps the same Agent and re-derives downstream output from the slice.
	parsedFindings    []stream.Finding
	parsedFindingsSet bool

	// chunkContents holds the non-empty chunk outputs mergeResultGroup joined
	// into Content. parseFindings parses each one on its own, so a chunk cut off
	// inside a ```json block or an unfenced array cannot swallow the next
	// chunk's findings (TD-048). Nil for an unchunked result.
	chunkContents []string

	// chunkSalvaged is chunkContents' salvage flags, same length and same order,
	// written by mergeResultGroup. Salvaged is a PER-CHUNK wire fact (each bin is
	// its own API call) that the merged Result flattens into one persona-wide bit,
	// so parseFindings needs this to refuse only the bins the client salvaged
	// rather than the whole persona. Nil for an unchunked result.
	chunkSalvaged []bool

	// chunkSalvagedOnStop is each bin's SalvagedOnStop, same length and same order
	// as chunkSalvaged, written in the same mergeResultGroup branch. It tells
	// parseFindings which salvaged bins finished on a stop reason (kept) and which
	// were cut off (refused). Nil for an unchunked result.
	chunkSalvagedOnStop []bool
}

// parseFindings returns the findings in r's model output: the union of each
// chunk's findings for a merged result, else those in Content.
//
// Inline <think> reasoning is stripped first (LEADING-ONLY — see
// llmclient.SplitThink), at this one choke point both ParsedFindingCount and
// findingsFor share, so a draft finding a model writes inside a <think> block
// and drops before its real answer is not counted as real. The strip lives HERE
// and not inside ParseModelOutput: internal/doctor calls that parser directly
// for its own probe, which must keep seeing raw output. Content and
// chunkContents are read, never reassigned, so review.md still writes the raw
// reply.
//
// Accepted limits, all pinned (full rationale lives in llmclient.SplitThink's
// comment and docs/findings-format.md — not duplicated here):
//
//   - A <think> block placed AFTER the answer reaches the parser intact, so a
//     forged row inside it counts — an accepted loss; the grounding gate is the
//     only residual defence (TD artifacts.go:339). Pinned by
//     TestMergeResultGroup_RealThenThinkForgedRow_IsAcceptedLoss.
//   - A LEADING opener with no canonical closer takes the whole reply as
//     reasoning (variant-closer, cut-off, and unlabelled-cut arms alike): the
//     real-finding loss and the failover-vs-unparseable split are stated in
//     full at llmclient.SplitThink and pinned by
//     TestResult_ParseFindings_UnclosedLeadingOpenerLosesTheReply and
//     TestInvokeSlot_TruncatedThinkOnlyReply_DemotesToFailover. Re-parsing the
//     raw content instead would return the DRAFT — tested and rejected at the
//     sprint 35.16.11.2.2.4 Phase 2 review.
//   - A SALVAGED reply yields nothing, PER CHUNK (chunkSalvaged, not the
//     persona-wide OR-fold — a salvaged bin must not discard its siblings'
//     real findings, which would falsify docs/findings-format.md's chunk
//     contract). Deliberately NOT ResponseTruncated || Salvaged like the
//     verify/debate lanes: a truncated review's partial findings are real ones,
//     and the truncationFailover gate exists to separate them from
//     truncated-with-nothing. Pinned by
//     TestResult_ParseFindings_TruncatedButNotSalvagedKeepsItsFindings and
//     TestMergeResultGroup_SalvagedLaterChunkKeepsSiblingFindings.
//   - On the UNCHUNKED path that refusal is Salvaged AND ResponseTruncated, not
//     Salvaged alone. Salvaged is a CHANNEL fact — llmclient.CompleteWithMeta sets
//     it on empty content plus non-empty reasoning (client.go:428-455) — so on
//     finish_reason "stop" it marks a FINISHED answer that merely arrived on
//     reasoning_content, the standard shape for several reasoning deployments.
//     Refusing on the channel destroyed those reviewers' entire real output with no
//     failover and no log line (TD internal/fanout/engine.go:604). Truncation is what
//     distinguishes a thought cut off mid-sentence from a completed answer on the
//     other channel, so the two flags are read as a pair. Pinned by
//     TestResult_ParseFindings_SalvagedOnStopKeepsItsFindings, whose two subtests are
//     the two directions.
//
// The chunked arms make the same distinction per bin, but NOT by pairing
// chunkSalvaged with ResponseTruncated: mergeResultGroup OR-folds ResponseTruncated
// across every bin, so one bin's truncation would suppress a sibling bin's
// salvaged-but-complete findings. They read chunkSalvagedOnStop instead, the
// client's per-reply reason (TD-018), and skip a bin only when it salvaged AND
// not on a stop reason. A missing or misaligned chunkSalvagedOnStop reads as
// not-on-stop, so every salvaged bin is refused as before: fail closed.
func (r *Result) parseFindings() []stream.Finding {
	if r.parsedFindingsSet {
		return r.parsedFindings
	}
	var out []stream.Finding
	if r.chunkContents == nil {
		if r.Salvaged && r.ResponseTruncated {
			return r.cacheParsedFindings(nil)
		}
		answer, _ := llmclient.SplitThink(r.Content)
		return r.cacheParsedFindings(stream.ParseModelOutput([]byte(answer)))
	}
	// mergeResultGroup writes chunkSalvaged beside chunkContents, so the lengths
	// agree for every Result the chunked path produces. If they ever do not, there
	// is no way to tell WHICH bin salvaged, so the persona-wide bit refuses the
	// whole result: fail closed, never parse salvaged reasoning as findings.
	perChunk := len(r.chunkSalvaged) == len(r.chunkContents)
	if !perChunk && r.Salvaged {
		return r.cacheParsedFindings(nil)
	}
	onStop := perChunk && len(r.chunkSalvagedOnStop) == len(r.chunkContents)
	for i, c := range r.chunkContents {
		// Name the two per-bin facts the skip turns on: the bin salvaged only
		// reasoning, and the bin finished on a stop reason. Guard each read by the
		// slice alignment checks above so a missing or misaligned slice reads as
		// "not salvaged" / "not on-stop".
		binSalvaged := perChunk && r.chunkSalvaged[i]
		binOnStop := onStop && r.chunkSalvagedOnStop[i]
		if binSalvaged && !binOnStop {
			continue
		}
		answer, _ := llmclient.SplitThink(c)
		out = append(out, stream.ParseModelOutput([]byte(answer))...)
	}
	return r.cacheParsedFindings(out)
}

// cacheParsedFindings stores the parse result on both memos (count and slice)
// and returns it, so a later ParsedFindingCount or findingsFor call on this
// Result lineage reuses the parse instead of repeating it.
func (r *Result) cacheParsedFindings(out []stream.Finding) []stream.Finding {
	r.parsedFindings = out
	r.parsedFindingsSet = true
	r.parsedFindingCount = len(out)
	r.parsedFindingCountSet = true
	return out
}

// ParsedFindingCount returns the number of parseable findings in r's output after
// parseFindings strips a leading <think> run, so the counted text is not r.Content
// itself. It is 0 for an UNCHUNKED salvaged reply, which parseFindings refuses
// outright; for a chunked one it excludes only the salvaged bins, so a persona
// with one salvaged bin beside a clean sibling returns a NON-ZERO count (see
// parseFindings and TestMergeResultGroup_SalvagedLaterChunkKeepsSiblingFindings).
// It computes and caches the count on first use.
func (r *Result) ParsedFindingCount() int {
	if r.Content == "" {
		return 0
	}
	if r.parsedFindingCountSet {
		return r.parsedFindingCount
	}
	r.parsedFindingCount = len(r.parseFindings())
	r.parsedFindingCountSet = true
	return r.parsedFindingCount
}

// Engine fans a review out to a roster across a parallel lane (default) and a
// serial lane (rate-limited providers), both running concurrently.
type Engine struct {
	completer Completer
	// maxParallel is the parallel lane's worker count: at most this many units
	// are in flight, and at most this many workers exist. 0 (the default) means
	// unbounded: one worker per unit, every unit in flight at once.
	maxParallel int
	// unitTimeoutSecs, when positive, bounds each leased unit from the moment a
	// worker takes it (unitDeadline). 0 (the default) leaves units bounded only
	// by their per-call deadlines and the caller's context.
	unitTimeoutSecs int
	// dispatcher executes tool calls for tool-enabled agents. nil (the default)
	// means no tool harness is wired, so a tool-enabled agent degrades to
	// single-shot. It is shared across all agents in a review (one snapshot).
	dispatcher toolDispatcher
	// transcript builds a per-agent transcript writer for the tool loop. nil (the
	// default) disables transcript recording — the loop runs exactly as before.
	// Each agent gets its own writer (concurrent loops, separate files); the loop
	// closes it when the agent finishes (Epic 2.0, AC 05-01/05-02).
	transcript func(agentName string) *tools.Transcript
	// log is the engine's diagnostic logger. nil (the default) falls back to a
	// no-op discard logger via logger(). ExecuteReview injects the review_id-
	// correlated context logger via WithLogger, so invokeAgent's per-agent
	// WithAgent scoping produces lines carrying both review_id and agent_name.
	log *slog.Logger
	// cache is the optional diff cache (Epic 5.2). nil (the default) disables
	// caching, preserving the pre-5.2 always-live behavior. Only non-tool
	// (single-shot) agents with a cache key are cached; tool-loop agents read
	// live code and are never cached.
	cache reviewCache
	// cacheNoRead, when true, bypasses cache READS (the --no-cache flag) while
	// still WRITING fresh results, so a flagged run refreshes stale entries and
	// every subsequent run benefits. No effect when cache is nil.
	cacheNoRead bool
	// truncationFailover, when true, makes invokeSlot demote a reviewer response
	// that was truncated (finish_reason=length) AND parsed to zero findings to
	// StatusFailed, so the fallback chain engages instead of recording a silent
	// false "no issues found". Only the review pipeline enables it via
	// WithTruncationFailover; the executor's engine leaves it false and handles
	// fixer truncation itself (Epic 19.5).
	truncationFailover bool
	// slotDone, when set, is called once per slot the moment that slot's Result
	// is final — before the run advances past it, on every assignment path
	// (success, fallback, failure, recovered panic, cancellation). It is the
	// per-bin completion hook the durable chunks.json record hangs off (Epic
	// 35.16.13 T1): without it a chunk's outcome exists only in memory until Run
	// returns, so a killed run leaves nothing. Called concurrently from the
	// parallel lane; the callee must serialise its own state. nil (the default)
	// makes Run behave exactly as before.
	slotDone func(i int, r Result)
	// slotStart, when set, is called once per slot the moment a worker takes it
	// (after the parallel lane's semaphore token is won, or when the serial lane
	// reaches it), before the provider is called. It is the work ledger's lease
	// hook (Epic 35.16.14 T1). A slot the run's cancellation reaches first never
	// starts. Called concurrently; nil makes Run behave as before.
	slotStart func(i int)
	// requeueable, when set, names the slots the outer per-unit retry covers
	// (Epic 35.16.14 T3): a covered unit that fails retryably goes back to the
	// queue under its failure class's backoff instead of resolving. nil (the
	// default) requeues nothing, so the run behaves as before.
	requeueable func(i int) bool
	// slotRequeue, when set, is called once per requeue, before the unit goes
	// back to the queue: the ledger records the attempt and returns the bin to
	// pending. Called concurrently.
	slotRequeue func(i int, r Result)
	// retry is the outer budget; clock times its backoffs. Tests replace both.
	retry unitRetryPolicy
	clock unitClock
	// breakerState reads a provider's circuit for the lease throttle; nil reads
	// circuitbreaker.DefaultRegistry. Tests replace it.
	breakerState func(provider string) circuitbreaker.State
}

// EngineOption configures an Engine at construction.
type EngineOption func(*Engine)

// WithMaxParallel sizes the parallel lane's worker pool to n. n <= 0 leaves
// the lane unbounded (the documented escape hatch). The serial lane is
// unaffected — it is already sequential. With WithUnitRetry the width is a
// ceiling per provider and model: a model that rate-limits, or a provider with
// an open breaker, is leased less (Epic 35.16.14 T4, throttle.go).
func WithMaxParallel(n int) EngineOption {
	return func(e *Engine) { e.maxParallel = n }
}

// WithUnitTimeout gives every unit a deadline of secs (scaled by its chunk
// count) that starts when a worker leases it, so a unit leased late in a long
// run gets the same budget as the first (Epic 35.16.14 T2). secs <= 0 sets no
// unit deadline.
func WithUnitTimeout(secs int) EngineOption {
	return func(e *Engine) { e.unitTimeoutSecs = secs }
}

// WithDispatcher wires the tool harness into the engine so tool-enabled agents
// run the multi-turn loop. Without it (or with a completer that does not
// implement ChatCompleter), a tool-enabled agent degrades to single-shot and
// records tools_degraded. The dispatcher is bound to one snapshot and is shared,
// read-only, across the run's agents.
func WithDispatcher(d toolDispatcher) EngineOption {
	return func(e *Engine) { e.dispatcher = d }
}

// WithTranscript wires a per-agent transcript factory: for each tool-enabled
// agent the loop calls f(agentName) to obtain a writer, records every turn's
// tool_calls/tool_results and the final message, and closes it when the agent
// finishes. The factory is called concurrently — once per agent, possibly
// simultaneously — and must be goroutine-safe: it must not mutate unsynchronized
// shared state (maps, counters, pools) without its own synchronization. Without
// it (the default), no transcript is recorded. Recording is best-effort: a
// writer that fails to open or write logs and continues, never failing the
// review.
func WithTranscript(f func(agentName string) *tools.Transcript) EngineOption {
	return func(e *Engine) { e.transcript = f }
}

// WithCache wires the diff cache (Epic 5.2). When set, a non-tool agent whose
// payload+model+persona key already has a stored result replays it instead of
// calling the provider; a fresh successful result is stored. noRead bypasses
// the read (the --no-cache flag) but still writes. Without this option the
// engine never touches a cache and always calls live.
func WithCache(c reviewCache, noRead bool) EngineOption {
	return func(e *Engine) {
		e.cache = c
		e.cacheNoRead = noRead
	}
}

// WithTruncationFailover makes invokeSlot treat a reviewer response that was
// truncated on finish_reason "length" AND parsed to zero findings as a failure
// (StatusFailed), so the slot's fallback chain runs instead of the run recording
// a silent false "no issues found". A truncated response that still parsed >=1
// finding is left StatusOK — its partial findings are kept and its
// ResponseTruncated marker is preserved. Only the review pipeline enables this;
// the executor's engine does not (it classifies fixer truncation itself). Epic 19.5.
func WithTruncationFailover() EngineOption {
	return func(e *Engine) { e.truncationFailover = true }
}

// WithSlotDone wires a per-slot completion hook: f(i, results[i]) runs once for
// every slot as soon as its Result is final, while other slots may still be in
// flight. i is the slot's index in the slice passed to Run. f is called
// concurrently and must be goroutine-safe. A panic in f is NOT recovered by the
// engine, so f must not panic; log and continue instead.
func WithSlotDone(f func(i int, r Result)) EngineOption {
	return func(e *Engine) { e.slotDone = f }
}

// WithSlotStart wires a per-slot lease hook: f(i) runs once for every slot a
// worker takes, before its provider call, and is always followed by the slot's
// WithSlotDone hook. The converse does not hold: a slot the run's cancellation
// reaches before a worker takes it (including every slot when ctx is already
// cancelled when Run is called) gets a WithSlotDone call with no f(i) before
// it, so a slotDone hook must not assume its slot was leased. f is called
// concurrently and must be goroutine-safe and must not panic.
func WithSlotStart(f func(i int)) EngineOption {
	return func(e *Engine) { e.slotStart = f }
}

// WithUnitRetry turns on the outer per-unit retry for the slots eligible names
// (Epic 35.16.14 T3). A covered unit whose attempt fails with a 429, a 5xx, a
// transport error or a timeout is returned to the queue and leased again after
// a backoff, until it succeeds or exhausts unitMaxAttempts / unitBackoffBudget.
// A 429 requeues on the primary without walking the fallback chain; the other
// classes walk the chain first. requeued, when non-nil, runs before each
// requeue; it is called concurrently and must not panic.
func WithUnitRetry(eligible func(i int) bool, requeued func(i int, r Result)) EngineOption {
	return func(e *Engine) {
		e.requeueable = eligible
		e.slotRequeue = requeued
	}
}

// WithLogger injects the engine's diagnostic logger. Pass the review_id-
// correlated logger from the request context (log.FromContext) so every agent
// log line is greppable by review. Without it, the engine logs to a no-op
// discard sink (logger()), preserving the original silent behavior in tests
// that construct an Engine without a logger.
func WithLogger(l *slog.Logger) EngineOption {
	return func(e *Engine) { e.log = l }
}

// logger returns the engine's logger, or a no-op discard logger when none was
// injected (mirrors internal/mcp/handlers.go's nil-safe guard) so direct
// construction and WithLogger-less tests never nil-panic or reach the global
// slog default.
func (e *Engine) logger() *slog.Logger {
	if e.log == nil {
		return log.Discard()
	}
	return e.log
}

// NewEngine builds an Engine over the given completer. A nil completer is a
// programming error and panics at construction rather than nil-panicking deep
// inside the first agent invocation. Options tune optional behavior (e.g.
// WithMaxParallel); the zero-option call preserves the original unbounded lane.
func NewEngine(c Completer, opts ...EngineOption) *Engine {
	if c == nil {
		panic("fanout: NewEngine called with nil Completer")
	}
	e := &Engine{completer: c, retry: defaultUnitRetryPolicy(), clock: wallClock{}}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// resultFromPanic builds a failed result for a slot whose goroutine recovered
// from a panic. It preserves the slot's identity/provenance and stamps the
// wall-clock elapsed since Run started.
func resultFromPanic(s Slot, start time.Time, r any) Result {
	return Result{
		Agent:       s.Primary.Name,
		Status:      StatusFailed,
		Err:         fmt.Errorf("panic: %v", r),
		DurationMS:  time.Since(start).Milliseconds(),
		PayloadMode: s.Primary.PayloadMode,
		Truncation:  s.Primary.Truncation,
		// Carried on every Result-construction path, not just the happy one: a
		// persona whose chunks panicked or failed is exactly as truncated as one
		// whose chunks returned, and mergeResultGroup must be able to say so.
		DiffTruncation: s.Primary.DiffTruncation,
	}
}

// recordRecoveredPanic records the metrics a recovered agent panic would
// otherwise skip. invokeAgent increments atcr_agents_total (engine.go:430)
// before dispatchAgent runs, so a panic there leaves the agent counted in the
// total but never in an outcome counter or the duration histogram (433-434 are
// unwound past). Recording the outcome + duration here — and deliberately NOT
// re-incrementing atcr_agents_total — counts the panicked agent exactly once and
// preserves the invariant agents_total == succeeded + failed + timed_out. The
// duration uses the recover wrapper's start, matching resultFromPanic's own
// DurationMS for the same result.
func recordRecoveredPanic(res Result, start time.Time) {
	metrics.Histogram(metrics.NameAgentDurationSeconds).Observe(time.Since(start).Seconds())
	recordAgentOutcome(res)
}

// Run executes every slot and returns one Result per slot in input order. That
// index correspondence is LOAD-BEARING beyond diagnostics: uncoveredBaselineFiles
// (baseline_coverage.go) attributes a failed baseline chunk to the files it carried
// by pairing results[i] with slots[i], and the incremental hash index's correctness
// depends on it — reordering or compacting this slice would let unreviewed files be
// recorded as reviewed. Every assignment path below must keep results[i] aligned
// with slots[i]; TestEngineRun_ResultsMatchSlotInputOrder pins it.
//
// Parallel-lane slots are units in a work queue drained by a pool of workers
// (Epic 35.16.14 T2): poolWorkers(units, maxParallel) goroutines each lease the
// next unit, run it to its result, and only then lease another, so the live
// goroutine count and the payloads in flight follow max_parallel rather than
// the number of units. Serial-lane slots run sequentially in a single goroutine
// (ctx checked before each invocation), concurrent with the pool. Each unit runs
// under its own deadline from lease time (WithUnitTimeout); ctx is the run-level
// ceiling. The WaitGroup always drains — even when ctx is cancelled mid-flight —
// so no goroutine is leaked. A cancelled context surfaces as StatusTimeout for
// the affected slots without a provider call; other slots still complete.
//
// With WithUnitRetry, a covered unit whose attempt fails retryably goes back to
// its lane's queue with a backoff instead of resolving (Epic 35.16.14 T3); its
// completion hook fires once, when it finally resolves. A requeued unit waits
// behind the units already pending, so it never holds a worker while it backs
// off.
func (e *Engine) Run(ctx context.Context, slots []Slot) []Result {
	start := time.Now()
	results := make([]Result, len(slots))
	var wg sync.WaitGroup

	// done reports slot i's final Result to the completion hook. Each unit defers
	// it BEFORE registering the panic recover, so it runs once results[i] is
	// final on every path (including a recovered panic) and before the worker
	// leases its next unit.
	done := func(i int) {
		if e.slotDone != nil {
			e.slotDone(i, results[i])
		}
	}
	// lease reports to the lease hook that a worker took slot i. A slot taken
	// after the run was cancelled makes no call, so it is not leased.
	lease := func(i int) {
		if e.slotStart != nil && ctx.Err() == nil {
			e.slotStart(i)
		}
	}
	// invoke runs slot i under its unit deadline, which starts now that a worker
	// holds it. A unit that may still requeue on a rate limit holds its 429 on
	// the primary instead of walking the fallback chain.
	retry := make([]unitRetryState, len(slots))
	// A slot that defers its render is rendered here, so its prompts live only
	// while a worker holds it.
	invoke := func(i int) Result {
		s, err := slots[i].leased()
		if err != nil {
			return Result{
				Agent:          slots[i].Primary.Name,
				Status:         StatusFailed,
				Err:            fmt.Errorf("render unit at lease: %w", err),
				PayloadMode:    slots[i].Primary.PayloadMode,
				Truncation:     slots[i].Primary.Truncation,
				DiffTruncation: slots[i].Primary.DiffTruncation,
				MinSeverity:    slots[i].Primary.MinSeverity,
				MaxFindings:    slots[i].Primary.MaxFindings,
			}
		}
		uctx, cancel := unitDeadline(ctx, e.unitTimeoutSecs, s)
		defer cancel()
		holdRateLimit := false
		if e.requeueable != nil && e.requeueable(i) {
			_, holdRateLimit = e.retry.next(failureRateLimit, retry[i].calls()+1, retry[i].spent)
		}
		return e.invokeSlotWithRetry(uctx, s, holdRateLimit)
	}
	// recoverUnit turns a panic in slot i into a failed result so the worker
	// survives to lease the next unit.
	recoverUnit := func(i int) {
		if r := recover(); r != nil {
			res := resultFromPanic(slots[i], start, r)
			results[i] = res
			recordRecoveredPanic(res, start)
		}
	}
	// settle decides what slot i's attempt res means: requeue (with the backoff
	// to wait out) or a final result. Only a covered unit that failed with a
	// retryable class while the run is still live requeues; one that has no
	// budget left is marked failed with a warn line.
	settle := func(i int, res Result) (time.Duration, bool, Result) {
		st := &retry[i]
		st.attempts++
		if e.requeueable == nil || !e.requeueable(i) || res.Status == StatusOK || ctx.Err() != nil {
			return 0, false, res
		}
		class := classifyUnitFailure(res.Err)
		if class == failureFinal {
			return 0, false, res
		}
		if class == failureCircuitOpen && !res.failedFastOnly {
			// A chain member made a real call before the walk ended on an open
			// breaker: the lease spent an attempt, as any transport failure does.
			class = failureTransport
		}
		// A fail-fast on an open breaker made no call: it waits for the breaker
		// on its own budget and spends none of the attempt or backoff budget.
		var backoff time.Duration
		var ok bool
		if class == failureCircuitOpen {
			st.circuitWaits++
			backoff, ok = e.retry.nextCircuitWait(st.circuitSpent)
		} else {
			backoff, ok = e.retry.next(class, st.calls(), st.spent)
		}
		if !ok {
			res.Status = StatusFailed
			e.logger().Warn("unit exhausted its retry budget; marking it failed",
				"agent", slots[i].Primary.Name, "unit", i, "class", class.String(),
				"attempts", st.attempts, "requeues", st.requeues, "backoff", st.spent.String(),
				"max_attempts", e.retry.maxAttempts, "backoff_budget", e.retry.budget.String(),
				"circuit_wait", st.circuitSpent.String(), "circuit_wait_budget", e.retry.circuitBudget.String(),
				"err", res.Err)
			return 0, false, res
		}
		st.requeues++
		if class == failureCircuitOpen {
			st.circuitSpent += backoff
		} else {
			st.spent += backoff
		}
		e.logger().Info("unit failed retryably; requeued",
			"agent", slots[i].Primary.Name, "unit", i, "class", class.String(),
			"attempt", st.attempts, "backoff", backoff.String(), "err", res.Err)
		return backoff, true, res
	}
	// runUnit runs one lease of slot i. A requeued unit goes back to q and its
	// completion hook does not fire; every other path resolves it. A unit
	// re-leased after the run was cancelled keeps its last attempt's result
	// rather than a synthesized timeout, so its real failure is what is reported.
	runUnit := func(q *unitQueue, i int, serial bool) {
		var backoff time.Duration
		requeued := false
		defer func() {
			if requeued {
				q.requeue(i, backoff, results[i])
				return
			}
			if st := retry[i]; st.requeues > 0 {
				results[i].Requeues = st.requeues
				results[i].UnitAttempts = st.attempts
			}
			done(i)
			q.release(i, results[i])
		}()
		defer recoverUnit(i)
		if retry[i].attempts > 0 && ctx.Err() != nil {
			return
		}
		s := slots[i]
		// Honor cancellation before starting each serial invocation so a
		// cancelled run does not keep firing requests down the lane. The
		// short-circuited slot records the wall-clock elapsed since Run started,
		// not 0 — real time passed before the cancellation.
		if err := ctx.Err(); serial && err != nil {
			results[i] = Result{
				Agent:          s.Primary.Name,
				Status:         classifyStatus(err),
				Err:            err,
				DurationMS:     time.Since(start).Milliseconds(),
				PayloadMode:    s.Primary.PayloadMode,
				Truncation:     s.Primary.Truncation,
				DiffTruncation: s.Primary.DiffTruncation,
				MinSeverity:    s.Primary.MinSeverity,
				MaxFindings:    s.Primary.MaxFindings,
			}
			return
		}
		lease(i)
		d, again, res := settle(i, invoke(i))
		results[i] = res
		if again {
			if e.slotRequeue != nil {
				e.slotRequeue(i, res)
			}
			backoff, requeued = d, true
		}
	}

	var serialIdx, parallelIdx []int
	for i, s := range slots {
		if s.Serial {
			serialIdx = append(serialIdx, i)
		} else {
			parallelIdx = append(parallelIdx, i)
		}
	}

	// work drains q, one unit at a time.
	work := func(q *unitQueue, serial bool) {
		defer wg.Done()
		for {
			i, ok := q.lease(ctx)
			if !ok {
				return
			}
			runUnit(q, i, serial)
		}
	}

	// The pool. A unit leased after the run's ctx is done still resolves —
	// invokeSlot short-circuits to a timeout result without a provider call — so
	// every slot gets a Result and the queue always drains.
	// With the outer retry on, the pool's width is a ceiling per provider and
	// model: a model that rate-limits, or a provider with an open breaker, gets
	// fewer leases and waits behind the healthy ones (Epic 35.16.14 T4). Without it the pool
	// leases in order, as before.
	workers := poolWorkers(len(parallelIdx), e.maxParallel)
	pool := newUnitQueue(parallelIdx, e.clock)
	if e.requeueable != nil {
		pool.throttle = newProviderThrottle(workers, pool.clock, e.logger(),
			func(i int) leaseKey {
				return leaseKey{provider: slots[i].Primary.Provider, model: slots[i].Primary.Invocation.Model}
			}, e.breakerState)
	}
	for w := workers; w > 0; w-- {
		wg.Add(1)
		go work(pool, false)
	}

	// The serial lane: one worker, so its units never overlap. A requeued serial
	// unit waits out its backoff behind the lane's other pending units.
	if len(serialIdx) > 0 {
		wg.Add(1)
		go work(newUnitQueue(serialIdx, e.clock), true)
	}

	wg.Wait()
	return results
}

// invokeSlot tries the primary agent, then each fallback in order, until one
// succeeds. The first success wins; if all fail, the last real failure is
// reported with the slot marked failed (or timeout when ctx expired before any
// attempt ran). Attribution stays with the primary agent name;
// FallbackUsed/FallbackFrom record the substitution. On failure the primary's
// payload provenance is always recorded so status.json reflects the slot, not a
// substitute that may have seen a different payload. DurationMS covers the
// whole chain — a failed primary's wall time counts toward the slot, so a slow
// primary plus fast fallback is not misreported as a fast slot.
//
// BASELINE COVERAGE (Epic 35.16.5.4 T3): the succeeding attempt also stamps the
// coverage tag of the agent that actually served, because a re-packed fallback
// reviews a strict SUBSET of the files its primary was tagged with. Attribution
// by name still follows the slot — only the coverage tag follows the server.
func (e *Engine) invokeSlot(ctx context.Context, s Slot) Result {
	return e.invokeSlotWithRetry(ctx, s, false)
}

// invokeSlotWithRetry is invokeSlot for a unit the outer retry may still
// requeue. With holdRateLimit set, a primary that answers HTTP 429 ends the walk
// there: the unit will be requeued on its primary once the rate-limit window
// has had time to pass, so the fallback chain is not spent absorbing a rate
// limit (Epic 35.16.14 T3). Every other failure walks the chain as before.
func (e *Engine) invokeSlotWithRetry(ctx context.Context, s Slot, holdRateLimit bool) Result {
	start := time.Now()
	thinkOnlyAttempts := 0
	madeCall := false
	// The cap the primary LAST ran under: the resolved one, or the doubled one once
	// the truncation retry below has fired. The failed-slot tail reports it.
	primaryMaxTokens := s.Primary.ResolvedMaxTokens
	chain := append([]Agent{s.Primary}, s.Fallbacks...)
	var last Result
	primary5xx := false
	// The truncated reply the truncation retry replaced, kept so its usage is
	// still counted once the retry's reply has been judged.
	var discarded Result
	for i, a := range chain {
		// Stop descending the chain once the context is done — further attempts
		// would only fail the same way and waste the remaining budget. Preserve a
		// prior real failure's diagnostics; only synthesize a timeout/cancel
		// result when no attempt has run yet.
		if err := ctx.Err(); err != nil {
			if last.Err == nil {
				last = Result{Agent: s.Primary.Name, Status: classifyStatus(err), Err: err}
			}
			break
		}
		r := e.invokeAgent(ctx, a)
		var co *llmclient.CircuitOpenError
		if !errors.As(r.Err, &co) {
			madeCall = true
		}
		if i > 0 {
			r.FallbackUsed = true
			r.FallbackFrom = s.Primary.Name
			// The model that actually served this slot — the substituted-TO net model,
			// NOT the primary name. reconcile's F5 de-weighting collapses two personas
			// on the SAME served model into one voice; keying on the persona name (as
			// FallbackFrom does, for attribution) would never collapse since each name
			// is unique.
			r.FallbackModel = a.Invocation.Model
			r.Agent = s.Primary.Name // attribution follows the slot, not the substitute
			// Failing over to a backup that lacks function calling is a distinct
			// diagnosis from a primary that never had it — the first points at the
			// backup declaration in the registry, the second at the primary's. Only
			// the incapable-model reason is promoted: a missing dispatcher or
			// non-chat completer is engine-wide and identical on every attempt.
			if r.ToolsDegradedReason == degradeReasonModelNotCapable {
				r.ToolsDegradedReason = degradeReasonFallbackNotCapable
			}
		}
		// Truncation retry (Epic 89 T5): before the gate below fails the primary
		// over, ask the primary ONCE more at twice its resolved output cap. A
		// reasoning model that ran out of max_tokens mid-thought is the commonest
		// shape of this reply, and the same model with room to finish is a better
		// answer than a backup that never saw the problem. Only the primary is
		// retried, and only once; the retry's reply then meets the gate below like
		// any other attempt, so a second truncation fails over exactly as it did
		// before this retry existed.
		//
		// A SALVAGED truncation is excluded (EST-11089): its content was empty and
		// the cut-off reasoning was promoted in its place, so the reply the gate
		// read as "truncated with zero findings" was never an answer at all — it
		// was reasoning text. A larger cap does not complete it, it buys more
		// reasoning: on Synthetic's GLM-5.3 (which answers on the reasoning channel
		// only) the doubled reply truncated again in two of three live runs, so the
		// retry burned the primary's budget for nothing and the fallback still
		// served. It fails over below instead, where its line already names the
		// salvage.
		if i == 0 && e.truncationFailover && r.truncatedWithZeroFindings() && !r.Salvaged && ctx.Err() == nil {
			if retryMax, ok := truncationRetryMaxTokens(a, r); ok {
				args := []any{"agent", a.Name, "model", a.Invocation.Model,
					"max_tokens", a.ResolvedMaxTokens, "retry_max_tokens", retryMax}
				if r.Salvaged {
					args = append(args, "salvaged", true, "reason", "truncated reply was a promoted reasoning draft")
				}
				log.FromContext(ctx).Warn("reviewer response truncated with zero findings; retrying on the primary at a larger output cap", args...)
				// The discarded reply is NOT counted in thinkOnlyAttempts even when it
				// was wholly a think run: that total drives the "exhausted the
				// fallback chain" wording, and a one-agent slot whose retry was also
				// think-only would claim a chain walk that never happened (TD
				// internal/fanout/engine.go:1143). The line above records the attempt.
				a = a.withRetryMaxTokens(retryMax)
				primaryMaxTokens = retryMax
				discarded = r
				r = e.invokeAgent(ctx, a)
			}
		}
		// Tested after the retry, so the reply it reads is the primary's last: a
		// 5xx on the retry is the primary's lane answering 5xx too.
		if i == 0 && r.Status != StatusOK && classifyUnitFailure(r.Err) == failureServer {
			primary5xx = true
		}
		// Truncation failover (Epic 19.5): a reviewer response that hit
		// finish_reason=length with zero pre-grounding parsed findings
		// (stream.ParseModelOutput over the think-stripped content, before grounding)
		// is a runaway that would otherwise be recorded as a silent
		// clean review. Demote it to StatusFailed so the loop descends to the next
		// agent in the chain. A truncated response that still parsed >=1 finding stays
		// StatusOK (its ResponseTruncated marker is preserved for status.json).
		// NOTE: this gate keys on the pre-grounding parsed count (of the
		// think-stripped content), whereas the run-level
		// truncated_zero_findings tally (artifacts.go) keys on the GROUNDED
		// FindingsCount; a response whose think-stripped content pre-grounds >=1
		// finding later dropped as
		// ungrounded/below-min-severity stays StatusOK here yet is tallied there. That
		// divergence is deferred TD (no ChangedLines at this call site to ground
		// against), not reconciled in this epic. Applied per attempt, so a truncated
		// fallback also fails over to the next one.
		if e.truncationFailover && r.truncatedWithZeroFindings() {
			r.Status = StatusFailed
			r.Err = errTruncatedZeroFindings
			// A truncated reply whose content was WHOLLY a think run fails
			// identically on every chain member (same tag habit) — count it so the
			// end-of-walk line can name the wasted spend (TD engine.go:602).
			//
			// The test itself lives in thinkSuppressedContent, which is the SAME
			// predicate the StatusOK block and the cache gate apply. Three callers,
			// one predicate. It was inlined here as a copy while that function's doc
			// claimed "two callers, one predicate", so a later edit to the predicate
			// would have left this arm testing the old rule — the divergence the
			// hoist exists to make impossible (TD internal/fanout/engine.go:1018).
			// The empty/whitespace-only exclusions the old inline comment spelled
			// out are stated on the predicate's own doc.
			if thinkSuppressedContent(r.Content) {
				thinkOnlyAttempts++
				r.ThinkOnlyAttempts++
			}
			// A salvaged truncation is named on the line (Epic 35.16.11.2.2.4.5.1 T5):
			// the answer channel was empty and the cut-off reasoning was promoted in
			// its place, which "truncated with zero findings" alone does not say. The
			// unsalvaged line keeps its exact text, so existing greps still match.
			if r.Salvaged {
				log.FromContext(ctx).Warn("reviewer response truncated with zero findings; failing over",
					"agent", a.Name, "model", a.Invocation.Model,
					"salvaged", true, "reason", "truncated reply was a promoted reasoning draft")
			} else {
				log.FromContext(ctx).Warn("reviewer response truncated with zero findings; failing over",
					"agent", a.Name, "model", a.Invocation.Model)
			}
		}
		// The same runaway with no flag on it: a provider that returns a null or
		// empty completion without ever setting finish_reason=length slips past
		// the gate above and is recorded as a clean review. Demote it too — there
		// is no content that could have parsed, so nothing distinguishes it from a
		// dead call.
		//
		// This overrides the prompt contract's "if there are no findings, emit
		// nothing" (now the NO FINDINGS rule, personas/_base.md:49): a clean
		// review must now be positively signalled rather than inferred from
		// silence, because silence is also what a failed call looks like. See
		// the TD row filed alongside this change for the prompt-side follow-up.
		//
		// Scoped deliberately to EMPTY content. The adjacent shape — content
		// present, nothing parseable — is left alone: routing that through
		// failover would spend the backup model on every plausible clean review.
		// It is recorded instead, just below.
		//
		// A SALVAGED reply never reaches this gate either: its content is non-empty
		// (the salvage filled it). A truncated salvage with no findings is already
		// failed over by the truncation gate above. A stop-reason salvage is NOT
		// failed over, by decision (TD-018, Epic 35.16.11.2.2.4.5.1): the provider
		// finished it, so it is a committed answer that merely arrived on the
		// reasoning channel — its findings parse, a bare NO FINDINGS scores clean,
		// and prose scores unparseable just as prose on the content channel does.
		// The rationale above applies unchanged: failing it over would spend the
		// backup on every plausible clean review delivered on that channel. Pinned
		// by TestInvokeSlot_TruncationFailoverLine_NamesTheSalvage.
		if e.truncationFailover && r.Status == StatusOK && r.Content == "" {
			r.Status = StatusFailed
			r.Err = errEmptyResponse
			log.FromContext(ctx).Warn("reviewer returned an empty response; failing over",
				"agent", a.Name, "model", a.Invocation.Model)
		}
		// Recorded, never failed — the ambiguous half of the same signal. Its
		// findings_count is 0 either way, so this marker is the only thing
		// separating "reviewed and found nothing" from "emitted prose no parser
		// could use": identical scores, opposite meanings.
		//
		// The clean-review sentinel is excluded: it IS the specified way to report
		// nothing, so flagging it would mark every clean review as anomalous and
		// destroy the distinction this marker exists to draw.
		//
		// The sentinel is matched against STRIPPED content, for the same reason
		// parseFindings parses stripped content. IsNoFindings returns false on any
		// text besides the sentinel, so a clean review from a thinking-inline model
		// ("<think>checked every file</think>\nNO FINDINGS") would read as prose no
		// parser could use — and ReviewerOutcome ranks unparseable ABOVE clean, so
		// the false flag would reach the scorecard and the reviewer's trust prior.
		// Stripped into a local: r.Content stays raw for review.md.
		//
		// A salvaged reply reaches the sentinel read only when it salvaged on a STOP
		// reason (Epic 35.16.11.2.2.4.5 AC4). Salvaged is a channel fact — the answer
		// arrived on reasoning_content — and SalvagedOnStop is why: the provider
		// finished the reply rather than cutting it off. A finished reply whose whole
		// answer is the sentinel is the model saying, in the specified form, that it
		// found nothing; it is the same committed answer parseFindings already accepts
		// from this shape when it carries findings (TD internal/fanout/engine.go:604),
		// and scoring it unparseable ranked a correct clean review below clean. So it
		// falls through to IsNoFindings like any other reply: exactly `NO FINDINGS`
		// scores clean, and prose on the same channel still scores unparseable.
		//
		// Every other salvage stays fail-closed and is recorded unparseable whatever
		// its text: a truncated salvage is a cut-off thought, not a committed report,
		// and a salvage with no recorded reason (the ErrSalvagedReply arm, or a
		// completer that cannot say) is treated as one. This arm never fails a reply
		// over, by decision (TD-018): a truncated salvage with zero findings was
		// already routed to the backup by the truncation gate when failover is on,
		// and a stop-reason salvage is a finished reply, scored, not retried. Pinned,
		// both halves, by TestInvokeSlot_SalvagedSentinelShapedReply_IsCleanOnlyOnAStopReasonSalvage;
		// the untouched backup by TestInvokeSlot_TruncationFailoverLine_NamesTheSalvage.
		if r.Status == StatusOK && r.Content != "" && r.ParsedFindingCount() == 0 {
			if r.Salvaged && !r.SalvagedOnStop {
				r.UnparseableResponse = true
			} else {
				answer, _ := llmclient.SplitThink(r.Content)
				// Evaluated once: the silent-lane predicate and the unparseable
				// check below both read it.
				noFindings := stream.IsNoFindings(answer)
				// Silent lane (Epic 35.16.11.2.2.7 T1): a clean review this short
				// on a payload this large is more likely a reasoner that skipped
				// the review than one that finished it. A warning only — status,
				// findings and status.json are untouched, and the slot is not
				// failed over, which would spend the backup on every real clean
				// review. Gated on declared thinking: a non-reasoning model's
				// genuine clean review IS the ~3-token sentinel. Checked per
				// attempt, so a chunk is judged before chunker.go sums tokens.
				//
				// The same predicate counts the chunk as silent (Epic 35.16.11.2.2.8
				// T1), so the warning and the fit signal cannot drift.
				if isSilentLane(noFindings, r.TokensIn, r.TokensOut, a.Invocation) {
					r.SilentChunks = 1
					log.FromContext(ctx).Warn("reviewer answered NO FINDINGS in very few tokens on a large payload; the lane may have skipped its review",
						"agent", a.Name, "model", a.Invocation.Model,
						"tokens_in", r.TokensIn, "tokens_out", r.TokensOut)
				}
				if !noFindings {
					r.UnparseableResponse = true
					// Distinct signal (TD engine.go:533): the strip consumed the WHOLE
					// reply as reasoning — content was entirely a think run, not merely
					// garbled.
					//
					// Blank is TrimSpace-blank, matching loop.go's historyMessage and
					// debate's silentArguingSeats. SplitThink keeps the whitespace after
					// the run it consumed, so the routine `<think>…</think>\n` shape
					// returns "\n"; an exact `== ""` test read that as an answer and
					// dropped the signal on the commonest input it has.
					//
					// Paired with the length test for the same reason as the chain-walk
					// counter above: TrimSpace alone would also claim a whitespace-only
					// reply, which carries no think markup and is a different failure.
					if thinkSuppressedContent(r.Content) {
						r.ThinkSuppressed = true
						// Counted BOTH ways: on the Result so the fact survives, and in
						// the walk-level local so the warning below this block's return
						// reports the same total the truncated path would.
						r.ThinkOnlyAttempts++
						thinkOnlyAttempts++
					}
				}
			}
		}
		// The reply the truncation retry discarded was a real call: fold its tokens
		// and call records into the primary's attempt so the run's cost and API-call
		// metrics count it. Folded only here, after every per-attempt check above:
		// the silent-lane predicate reads one attempt's tokens, never a sum.
		if i == 0 {
			r.TokensIn += discarded.TokensIn
			r.TokensOut += discarded.TokensOut
			if len(discarded.CallRecords) > 0 {
				r.CallRecords = append(discarded.CallRecords, r.CallRecords...)
			}
		}
		if r.Status == StatusOK {
			r.DurationMS = time.Since(start).Milliseconds()
			// The coverage evidence this slot produced is the SERVING agent's, not
			// the slot's (Epic 35.16.5.4 T3). For the primary and for a fallback that
			// shipped the inherited payload these are the same list — buildFallbackAgent
			// copies the primary's tag onto every fallback — so a run with no re-pack
			// records byte-identical coverage. Only a re-packed fallback differs, and
			// it is exactly the case where the primary's tag would vouch for files
			// nothing read. servedCoverage's re-pack guard leans on these two
			// stamps coming from the same agent in the same block.
			r.servedChunkFiles = a.chunkFiles
			r.servedRePacked = a.rePacked
			// Invariant, derived here because rePacked is DECLARED upstream, not
			// derived from the payload actually shipped: a served tag that differs
			// from the primary's without the re-pack flag breaks the assumption
			// servedCoverage's guard rests on (a future re-fit arm that sets its
			// own chunkFiles but forgets the flag would otherwise pass the guard
			// silently). Promote the divergence to re-packed — the differing tag
			// governs attribution, allOK declines to short-circuit, and a nil tag
			// vouches for nothing — and make it loud.
			if !r.servedRePacked && !slices.Equal(r.servedChunkFiles, s.Primary.chunkFiles) {
				log.FromContext(ctx).Warn("baseline coverage: the serving agent's tag differs from its primary's without the re-pack flag set — promoting to re-packed (fail-open) rather than trusting a possibly-stale tag",
					"agent", a.Name, "slot", s.Primary.Name)
				r.servedRePacked = true
			}
			// This block RETURNS, so the after-loop warning cannot see an increment
			// made here. Warn from HERE when the final, untruncated reply was wholly a
			// think run — the finish_reason=stop shape, where nothing demotes the reply
			// and the walk simply ends. Emitting from this site rather than deferring
			// the return is what keeps the warning attached to the walk it describes
			// (TD internal/fanout/engine.go:1083).
			//
			// The guard used to read `thinkOnlyAttempts > 0 && r.ThinkSuppressed`,
			// whose first conjunct is DEAD: the block that sets r.ThinkSuppressed
			// increments thinkOnlyAttempts two lines earlier, so the count is always
			// at least 1 here. That made a single-shot agent with no fallbacks report
			// "exhausted the fallback chain" for one reply — a false claim, since no
			// chain was walked. Branch on the count instead, so the wording matches
			// what happened (TD internal/fanout/engine.go:1143).
			//
			// The count alone is not enough for the chain wording, though: the
			// truncated-failover arm increments thinkOnlyAttempts WITHOUT setting
			// r.ThinkSuppressed and continues the walk, so two truncated think-only
			// attempts followed by a finding-bearing reply reach here with a count of
			// 2 and a successful final reply. Nothing was exhausted and the walk
			// bought findings, so that walk logs nothing; the r.ThinkSuppressed
			// conjunct is live on this arm (TD internal/fanout/engine.go:1175).
			//
			// The same shape with a final reply that parsed ZERO findings (an
			// unparseable answer or a committed clean NO FINDINGS) fell through both
			// arms and logged nothing, losing the burned-attempt count. It gets its
			// own line: the attempts were burned, but a member answered, so the
			// chain was not exhausted and the chain wording would be false.
			if thinkOnlyAttempts > 1 && r.ThinkSuppressed {
				log.FromContext(ctx).Warn("think-only replies exhausted the fallback chain: the walk bought zero findings",
					"agent", s.Primary.Name, "attempts", len(chain), "think_only_attempts", thinkOnlyAttempts)
			} else if r.ThinkSuppressed {
				log.FromContext(ctx).Warn("the reply was a think-only run, so the walk bought zero findings",
					"agent", s.Primary.Name, "attempts", len(chain), "think_only_attempts", thinkOnlyAttempts)
			} else if thinkOnlyAttempts > 1 && r.ParsedFindingCount() == 0 {
				log.FromContext(ctx).Warn("think-only attempts burned before a reply with zero findings",
					"agent", s.Primary.Name, "attempts", len(chain), "think_only_attempts", thinkOnlyAttempts)
			}
			// Carry the WALK total onto the returned Result. `r` is fresh per chain
			// member, so its own ThinkOnlyAttempts counts at most this member; the
			// local is the only real total, and the field's doc promises exactly that
			// (TD internal/fanout/engine.go:429). In-process only: status.json does
			// not carry it (see the field's doc).
			r.ThinkOnlyAttempts = thinkOnlyAttempts
			r.primaryServerErr = primary5xx
			return r
		}
		// Failover reason (Epic 35.16.11.2.2.7 T2): any other failed attempt — a
		// provider error, a timeout on this call alone — used to move to the next
		// agent with no line at all, so the operator saw a backup serve the slot and
		// never learned why. Logged only when a failover actually follows: a next
		// agent exists and the context is still live (the loop breaks at its top on
		// a done context, so a line here would claim a failover that never runs).
		// The two demotions above already log their own line; skipping them keeps
		// each failover at exactly one line. r.Err is bounded (4 KiB error snippet)
		// and the context logger's handler redacts keys and tokens.
		if i == 0 && holdRateLimit && len(chain) > 1 && classifyUnitFailure(r.Err) == failureRateLimit {
			log.FromContext(ctx).Info("reviewer rate-limited; requeueing on the primary instead of failing over",
				"agent", a.Name, "model", a.Invocation.Model)
			last = r
			break
		}
		if i+1 < len(chain) && ctx.Err() == nil &&
			!errors.Is(r.Err, errTruncatedZeroFindings) && !errors.Is(r.Err, errEmptyResponse) {
			log.FromContext(ctx).Warn("reviewer attempt failed; failing over",
				"agent", a.Name, "model", a.Invocation.Model, "err", r.Err)
		}
		last = r
	}
	// Slot failed: stamp the primary's identity, payload provenance, and F8
	// diagnosability fields. The last attempt may have been a fallback with its own
	// budget/window, but the slot is reported under the primary's name, so the
	// sizing signal must describe the primary's regime.
	//
	// The walk is over: if think-only replies burned attempts, say so in one warn
	// line — N backup calls bought zero findings because the replies were wholly
	// reasoning (TD engine.go:602). The failover cost stays pinned accepted loss;
	// this only makes it visible instead of discoverable by diffing status.json.
	if thinkOnlyAttempts > 0 {
		log.FromContext(ctx).Warn("think-only replies exhausted the fallback chain: the walk bought zero findings",
			"agent", s.Primary.Name, "attempts", len(chain), "think_only_attempts", thinkOnlyAttempts)
	}
	last.Agent = s.Primary.Name
	last.PayloadMode = s.Primary.PayloadMode
	last.Truncation = s.Primary.Truncation
	last.DiffTruncation = s.Primary.DiffTruncation
	last.MinSeverity = s.Primary.MinSeverity
	last.MaxFindings = s.Primary.MaxFindings
	last.EffectiveBudget = s.Primary.EffectiveBudget
	last.ResolvedWindow = s.Primary.ResolvedWindow
	last.ReservedOutputTokens = s.Primary.ReservedOutputTokens
	last.ReasoningReserveTokens = s.Primary.ReasoningReserveTokens
	// The cap the primary last asked for, so a slot whose truncation retry also
	// truncated records the doubled cap that still was not enough (Epic 89 T5).
	last.ResolvedMaxTokens = primaryMaxTokens
	last.ChunkCount = s.Primary.ChunkTotal
	last.DegradationAction = s.Primary.DegradationAction
	// Same reason as the StatusOK exit above: the returned Result must describe the
	// WALK, so stamp the local total rather than leaving `last`'s at-most-one
	// (TD internal/fanout/engine.go:429). In-process only, as above.
	last.ThinkOnlyAttempts = thinkOnlyAttempts
	last.primaryServerErr = primary5xx
	last.failedFastOnly = !madeCall && classifyUnitFailure(last.Err) == failureCircuitOpen
	last.DurationMS = time.Since(start).Milliseconds()
	return last
}

// truncatedWithZeroFindings is the truncation gate's predicate: a reply the
// provider cut off on finish_reason=length that parsed to zero findings. The
// retry and the failover arms in invokeSlotWithRetry both test it, so the reply
// that is retried is exactly the reply that would otherwise fail over.
func (r *Result) truncatedWithZeroFindings() bool {
	return r.Status == StatusOK && r.ResponseTruncated && r.ParsedFindingCount() == 0
}

// truncationRetryMaxTokens is the output cap the one truncation retry asks for
// (Epic 89 T5): twice the agent's resolved cap, clamped by registry.MaxTokensCap
// and by the context window. Input and output share the window, so when the
// truncated reply was a single call that reported its prompt tokens, the window
// clamp is the window less those tokens. A tool loop's TokensIn sums every turn,
// which is no single call's input, so there the clamp is the window alone.
//
// ok is false when there is nothing larger to ask for: an unsized agent (no
// resolved cap or window, so no doubling the payload layer vouched for), or a
// clamp that leaves the retry cap at or below the cap that just truncated.
func truncationRetryMaxTokens(a Agent, r Result) (int, bool) {
	if a.ResolvedMaxTokens <= 0 || a.ResolvedWindow <= 0 {
		return 0, false
	}
	limit := a.ResolvedWindow
	if toolLoop := r.Tools && !r.ToolsDegraded; !toolLoop && r.TokensIn > 0 {
		limit -= r.TokensIn
	}
	retry := min(2*a.ResolvedMaxTokens, registry.MaxTokensCap, limit)
	if retry <= a.ResolvedMaxTokens {
		return 0, false
	}
	return retry, true
}

// withRetryMaxTokens is a copy of the agent asking for maxTokens instead of its
// resolved cap. The copy gets its own pointer, so the slot's primary still asks
// the resolved cap when the outer retry requeues the unit. ResolvedMaxTokens
// follows the wire value, which is what status.json's resolved_max_tokens then
// shows. The cache key is dropped: it was derived from the resolved cap
// (cacheKeyInputs.MaxTokens), so it does not describe this call, and a reply
// stored under it would be replayed for a call that asked for less.
func (a Agent) withRetryMaxTokens(maxTokens int) Agent {
	mt := maxTokens
	a.Invocation.MaxTokens = &mt
	a.ResolvedMaxTokens = maxTokens
	a.CacheKey = ""
	return a
}

// invokeAgent performs a single agent's LLM call and classifies the outcome on
// the actual error returned (not ambient ctx state): a context deadline/cancel
// surfaces as StatusTimeout, any other error as StatusFailed. Classifying on the
// error itself avoids mislabeling a genuine failure (auth, malformed response)
// as a timeout just because a sibling slot's deadline happened to fire. The raw
// assistant content is returned on success for the artifact layer to persist.
func (e *Engine) invokeAgent(ctx context.Context, a Agent) Result {
	// A per-agent timeout further bounds this call within the global deadline;
	// when it fires only this agent times out — siblings keep running. The tool
	// loop runs under this same deadline, so timeout_secs covers the whole loop.
	if a.TimeoutSecs > 0 {
		var cancel context.CancelFunc
		// Epic 19.10 F6: a persona fanned into many chunks on a slow local backend
		// needs proportionally more per-call wall clock. scaledTimeoutSecs raises
		// this call's deadline by the persona's chunk count (clamped), and is a no-op
		// (returns a.TimeoutSecs unchanged) for the unchunked case (ChunkTotal <= 1).
		scaled := scaledTimeoutSecs(a.TimeoutSecs, a.ChunkTotal)
		ctx, cancel = context.WithTimeout(ctx, time.Duration(scaled)*time.Second)
		defer cancel()
	}
	// Apply this agent's effective retry budget (Epic 4.6) for the whole dispatch
	// — single-shot, tool loop, and degraded paths all run under this ctx, so the
	// shared client's dispatch picks it up via WithRetryOverride. The InitialBackoffMs>0
	// sentinel makes this a deliberate three-state contract:
	//   - both fields set (renderAgent-resolved): the override applies.
	//   - both fields 0 (bare Agent — doctor/direct construction): the override is
	//     skipped and the client's own default budget governs.
	//   - MaxRetries set but InitialBackoffMs still 0: the override is ALSO skipped,
	//     so that MaxRetries is intentionally ignored — there is no resolved base
	//     delay to pair it with. This mirrors how an unset TimeoutSecs means "parent
	//     deadline only" rather than a resolved value; a caller wanting a custom
	//     retry budget on a bare Agent must set initial_backoff_ms as well.
	if a.InitialBackoffMs > 0 {
		ctx = llmclient.WithRetryOverride(ctx, a.MaxRetries, time.Duration(a.InitialBackoffMs)*time.Millisecond)
	}
	// Scope a per-agent logger so every line emitted while this agent runs carries
	// agent_name (AC10). The engine logger already carries review_id (seeded by
	// ExecuteReview), so agent lines carry both. Thread it through ctx so downstream
	// calls (tool loop, llmclient) inherit the agent scope via log.FromContext.
	agentLogger := log.WithAgent(e.logger(), a.Name)
	ctx = log.NewContext(ctx, agentLogger)
	// Thread the logical provider name onto the context so llmclient.send can key
	// the per-provider circuit breaker without a Provider field on Invocation
	// (Epic 4.5). One chokepoint: this covers single-shot, the tool loop, and the
	// verify path (all run through here). Empty provider no-ops the breaker.
	if a.Provider == "" && a.Tools {
		// Doctor/direct-construction paths use Tools=false and are intentionally exempt.
		agentLogger.Warn("tools-enabled agent has no provider set; circuit breaker bypassed", "agent", a.Name)
	}
	ctx = circuitbreaker.NewContext(ctx, a.Provider)
	// Same chokepoint, same reason: attach the agent identity so an audit
	// observer can attribute an invocation to the persona that made it. Every
	// path (single-shot, tool loop, verify) runs through here (Epic 35.0).
	ctx = hookobs.WithCall(ctx, hookobs.Call{AgentName: a.Name, CodeContext: a.CodeContext})
	agentLogger.Debug("invoking agent", "tools", a.Tools, "model", a.Invocation.Model, "max_retries", a.MaxRetries, "initial_backoff_ms", a.InitialBackoffMs)

	// Metrics (Epic 4.4): count the agent invocation and time the whole dispatch
	// (including any tool loop). The per-agent API-call count and outcome tally
	// are derived from the returned Result in recordAgentOutcome — a tool-loop
	// agent makes one provider call per turn, so counting from Result.Turns there
	// reflects real round-trips rather than a flat one-per-invocation.
	metrics.Counter(metrics.NameAgentsTotal).Inc()
	start := time.Now()
	r := e.dispatchAgent(ctx, a)
	metrics.Histogram(metrics.NameAgentDurationSeconds).Observe(time.Since(start).Seconds())
	// Diagnosability (Epic 19.10 F8): stamp the serving agent's per-model sizing /
	// degradation record onto its result. Cache-hit, single-shot, and tool-loop all
	// funnel through dispatchAgent, so this is the single seam. A fallback stamps its
	// OWN re-derived values (a is the fallback here). Zero values stay absent from
	// status.json/summary.json via statusFor's omitempty tags.
	r.EffectiveBudget = a.EffectiveBudget
	r.ResolvedWindow = a.ResolvedWindow
	r.ReservedOutputTokens = a.ReservedOutputTokens
	r.ReasoningReserveTokens = a.ReasoningReserveTokens
	r.ResolvedMaxTokens = a.ResolvedMaxTokens
	r.ChunkCount = a.ChunkTotal
	r.DegradationAction = a.DegradationAction
	// The diff-wide shed belongs here, with the other F8 fields, and NOT in each
	// success-path Result constructor. invokeSlot stamps it at its tail (:844), but
	// that runs only after the chain FAILS — a StatusOK slot returns earlier, so on a
	// successful chunked run promoteDiffTruncation copied a zero value over a zero
	// value and status.json reported truncated=false while whole files were dropped.
	// Stamping at this seam makes all three dispatch paths (single-shot, cache hit,
	// tool loop) inherit it uniformly.
	r.DiffTruncation = a.DiffTruncation
	recordAgentOutcome(r)
	return r
}

// dispatchAgent selects the execution path for an agent: the multi-turn tool
// loop when the model is declared function-calling-capable AND both a
// ChatCompleter and a dispatcher are wired, the degraded single-shot path when a
// tool agent's harness is unavailable, or the plain single-shot path for a
// non-tool agent (the unchanged 1.x path). Split from invokeAgent so the metrics
// wrapper there spans every path uniformly.
func (e *Engine) dispatchAgent(ctx context.Context, a Agent) Result {
	if a.Tools {
		// The three causes are distinguishable here and nowhere later, so each
		// one is named as the branch is taken rather than inferred afterward
		// from a registry the run does not carry.
		reason := degradeReasonModelNotCapable
		if a.SupportsFC {
			cc, ok := e.completer.(ChatCompleter)
			switch {
			case ok && e.dispatcher != nil:
				return e.invokeToolLoop(ctx, a, cc, e.dispatcher)
			case !ok:
				reason = degradeReasonNoChatCompleter
			default:
				reason = degradeReasonNoDispatcher
			}
		}
		// A degraded tool agent runs single-shot but is intentionally NOT cached:
		// it was configured to read live code via the tool loop, so its output is
		// not a pure function of the payload and a payload-keyed cache could serve
		// a stale degraded answer. Tool agents always call live.
		return e.invokeDegraded(ctx, a, reason)
	}
	return e.invokeCachedSingleShot(ctx, a)
}

// thinkSuppressedContent reports whether a raw reply is entirely a leading think
// run — the test invokeSlot applies when it sets ThinkSuppressed, hoisted here so
// the cache gate can consult it BEFORE the reply is stored. Three callers, one
// predicate: the StatusOK block that records the flag, the truncated-failover arm
// that counts the wasted spend, and the cache gate. A reply this returns true for
// must never be cached, and must be recorded think-suppressed rather than
// unparseable.
// No empty-content guard, deliberately. One stood here and was redundant: an empty
// reply already answers false through the length test, because SplitThink("")
// returns ("", "") and `0 < 0` is false. It was an uncovered line that SURVIVED
// mutation — deleting it left the suite green — which is the signature of an arm
// that cannot change an answer, so no test could ever have pinned it. Deleting it
// and stating the equivalence is the honest close; keeping it would mean keeping a
// line the suite can never exercise (TD internal/fanout/engine.go:1309). The
// equivalence itself IS pinned, by TestThinkSuppressedContent's empty case.
func thinkSuppressedContent(content string) bool {
	answer, _ := llmclient.SplitThink(content)
	return len(answer) < len(content) && strings.TrimSpace(answer) == ""
}

// invokeCachedSingleShot wraps the single-shot path with the diff cache (Epic
// 5.2). It is the only cache integration point: tool agents (live or degraded)
// never reach it. With no cache wired, or an agent with no cache key, it is a
// transparent pass-through to invokeSingleShot, preserving the pre-5.2 behavior.
//
// On a cache hit it returns a synthesized OK result carrying the cached Content
// with zero token usage and no CallRecords — the agent is still counted by the
// invokeAgent metrics wrapper (it produced a result), but no provider round-trip
// is recorded, which is the whole point. On a miss it calls live and stores a
// successful result; a failed/timed-out review is never cached.
//
// Because a hit carries no usage, the silent-lane predicate (isSilentLane)
// never fires on it: a replayed NO FINDINGS is never counted in
// `silent_chunks`, whatever the original live call's token counts were.
// Documented, not changed (Epic 71): the cache entry stores no usage.
func (e *Engine) invokeCachedSingleShot(ctx context.Context, a Agent) Result {
	if e.cache == nil || a.CacheKey == "" {
		return e.invokeSingleShot(ctx, a)
	}
	key := a.CacheKey
	if !e.cacheNoRead {
		content, hit, err := e.cache.Get(key)
		if err != nil {
			// A cache read fault is never fatal: log and fall through to a live
			// call so a corrupt/unreadable cache degrades to the uncached path.
			log.FromContext(ctx).Warn("diff cache read failed; calling live", "agent", a.Name, "err", err)
		} else if hit {
			log.FromContext(ctx).Debug("diff cache hit; replaying without API call", "agent", a.Name, "model", a.Invocation.Model)
			return Result{
				Agent:       a.Name,
				Content:     content,
				Status:      StatusOK,
				PayloadMode: a.PayloadMode,
				Truncation:  a.Truncation,
				MinSeverity: a.MinSeverity,
				MaxFindings: a.MaxFindings,
				// Mirror invokeSingleShot's OK shape: it always carries
				// ToolsRequested (=a.Tools) so a degraded tool agent reports it.
				// Only non-tool agents reach this cached path today (a.Tools is
				// false), so this is shape-consistency insurance against drift if
				// the cache scope ever widens — not an observable behavior change.
				ToolsRequested: a.Tools,
				Model:          a.Invocation.Model,
				CacheHit:       true,
			}
		}
	}
	r := e.invokeSingleShot(ctx, a)
	// Never cache a salvaged response either (TD internal/llmclient/client.go:394):
	// its Content is one model's chain-of-thought, not a review, and a later
	// same-diff run would replay it as a clean StatusOK review.
	// That holds for BOTH reasons a reply salvages, SalvagedTruncated and
	// SalvagedOnStop, even though invokeSlot now accepts a stop-reason salvage as a
	// committed answer. The store keeps Content only (internal/cache/store.go Put),
	// and a hit is rebuilt above as a clean StatusOK Result, so a replay would drop
	// Salvaged and SalvagedOnStop both: the disclosure marker would vanish, and the
	// sentinel arm could no longer tell the reply's channel. Caching a stop-reason
	// salvage would need the flag stored beside Content and a kv=3 bump of the key
	// version in review.go so no kv=2 entry is read as carrying it.
	// Never cache a truncated response (Epic 19.5). invokeSingleShot returns a
	// truncated runaway as StatusOK here — the truncation-failover demotion happens
	// LATER in invokeSlot — so caching on StatusOK alone would persist the runaway
	// content and replay it on a later same-diff run as a clean StatusOK review with
	// ResponseTruncated unset, bypassing the failover gate (the exact silent
	// all-clean the epic prevents). A truncated-with-findings response is likewise
	// skipped so its partial content is re-fetched fresh rather than replayed as
	// clean. Only a clean, complete StatusOK result is cacheable.
	// A reply whose ENTIRE content is a leading think run contributes nothing, and
	// that fact is only visible from the strip — invokeSlot computes ThinkSuppressed
	// later, so the gate could not see it. Cache it and every later same-diff run
	// re-serves a reviewer that provably produced nothing, losing even the chance of
	// different sampling (TD internal/fanout/engine.go:1319).
	if r.Status == StatusOK && !r.ResponseTruncated && !r.Salvaged && !thinkSuppressedContent(r.Content) {
		if err := e.cache.Put(key, r.Content); err != nil {
			// A write fault only forfeits the future speed-up; the live result is
			// already correct, so the review proceeds.
			log.FromContext(ctx).Warn("diff cache write failed", "agent", a.Name, "err", err)
		}
	}
	return r
}

// invokeSingleShot performs one chat completion and classifies the outcome on
// the actual error returned (a context deadline/cancel → StatusTimeout, any
// other error → StatusFailed). This is the unchanged 1.x path.
func (e *Engine) invokeSingleShot(ctx context.Context, a Agent) Result {
	start := time.Now()
	// Capture usage when the completer reports it (CompleteWithUsage); otherwise
	// take the plain content-only path with zero usage. Same optional-interface
	// pattern as the tool-loop ChatCompleter.
	var (
		content   string
		usage     llmclient.UsageData
		records   []llmclient.CallRecord
		truncated bool
		salvaged  bool
		onStop    bool
		err       error
	)
	// Prefer the truncation-aware MetaCompleter so a finish_reason=length response
	// is observable on the Result; fall back to UsageCompleter (usage only) and then
	// plain Complete. Only the Meta path can set truncated — the others leave it
	// false (no signal available).
	if mc, ok := e.completer.(MetaCompleter); ok {
		var comp llmclient.Completion
		comp, err = mc.CompleteWithMeta(ctx, a.Invocation)
		content, usage, records, truncated = comp.Content, comp.Usage, comp.CallRecords, comp.Truncated
		salvaged, onStop = comp.Salvaged, comp.SalvagedOnStop
	} else if uc, ok := e.completer.(UsageCompleter); ok {
		content, usage, records, err = uc.CompleteWithUsage(ctx, a.Invocation)
	} else {
		content, err = e.completer.Complete(ctx, a.Invocation)
	}
	r := Result{
		Agent:             a.Name,
		DurationMS:        time.Since(start).Milliseconds(),
		PayloadMode:       a.PayloadMode,
		Truncation:        a.Truncation,
		MinSeverity:       a.MinSeverity,
		MaxFindings:       a.MaxFindings,
		ResponseTruncated: truncated,
		Salvaged:          salvaged,
		SalvagedOnStop:    onStop,
		// Preserve the original tool request even on the single-shot path so a
		// degraded tool agent (invokeDegraded reuses this) reports tools_requested.
		ToolsRequested: a.Tools,
		Model:          a.Invocation.Model,
		TokensIn:       usage.PromptTokens,
		TokensOut:      usage.CompletionTokens,
		CallRecords:    records,
	}
	if err != nil {
		r.Err = err
		r.Status = classifyStatus(err)
		// The narrow signatures cannot carry Completion.Salvaged, so a salvaged
		// reply arrives as ErrSalvagedReply. Without this the disclosure channel
		// reports ZERO on that path — salvaged:false, salvaged_count 0, no warning,
		// WholePersonaSalvaged false — and a reviewer whose whole reply was promoted
		// reasoning is indistinguishable from one that hit a transport failure
		// (TD internal/fanout/engine.go:1433).
		if errors.Is(err, llmclient.ErrSalvagedReply) {
			r.Salvaged = true
			// No Completion reached this arm, so there is no reason to read:
			// SalvagedOnStop stays false and the reply stays fail-closed.
			r.SalvagedOnStop = false
		}
		// Status stays StatusFailed, so the slot still walks the fallback chain —
		// deliberately unchanged here. Flipping StatusOK on an error return would
		// alter failover semantics (a paid backup would no longer be tried), which
		// is a behavior change beyond restoring the disclosure. The divergence from
		// the Meta path (StatusOK + Salvaged) is latent: every production completer
		// is hookobs-wrapped and implements CompleteWithMeta, which the selector
		// above asserts first, so no production path takes this arm.
		return r
	}
	r.Content = content
	r.Status = StatusOK
	return r
}

// The closed vocabulary for Result.ToolsDegradedReason. Every value is decided
// at dispatchAgent — the single site that chooses the degraded path — except
// degradeReasonFallbackNotCapable, which invokeSlot promotes
// degradeReasonModelNotCapable to once it knows the attempt was a fallback. The
// set is deliberately small: these are the only ways the tool harness can be
// unavailable to an agent that asked for it.
const (
	degradeReasonModelNotCapable    = "model_not_capable"
	degradeReasonFallbackNotCapable = "fallback_not_capable"
	degradeReasonNoChatCompleter    = "no_chat_completer"
	degradeReasonNoDispatcher       = "no_dispatcher"
)

// invokeDegraded runs a tool-enabled agent through the single-shot path because
// the harness is unavailable (the completer is not a ChatCompleter, or no
// dispatcher was wired). The result is marked Tools+ToolsDegraded so status.json
// records the degrade with explicit zero counters (AC 01-05, AC 02-04 EC3).
// reason carries WHY, from the degradeReason* vocabulary, so the artifacts
// record the cause instead of leaving it to be reconstructed from a live
// registry probe after the fact.
func (e *Engine) invokeDegraded(ctx context.Context, a Agent, reason string) Result {
	r := e.invokeSingleShot(ctx, a)
	r.Tools = true
	r.ToolsDegraded = true
	r.ToolsDegradedReason = reason
	return r
}

// addUsage accumulates one turn's provider-reported token usage onto the result.
// The tool-loop path calls it after every Chat() (each turn plus the final-answer
// call) so a multi-turn agent's tokens are the sum across turns, not just the
// last turn's (TD-002). Negative counts are already clamped to zero at the
// llmclient decode boundary, so the sum is always non-negative.
func (r *Result) addUsage(u llmclient.UsageData) {
	r.TokensIn += u.PromptTokens
	r.TokensOut += u.CompletionTokens
}

// addCallRecords appends one turn's per-attempt client telemetry onto the result.
// The tool-loop path calls it after every Chat() (each turn plus the final-answer
// call) so a multi-turn agent's CallRecords span every HTTP attempt across the
// loop, mirroring addUsage. A nil/empty slice is a no-op.
func (r *Result) addCallRecords(recs []llmclient.CallRecord) {
	r.CallRecords = append(r.CallRecords, recs...)
}

// addTripped records a tripped budget name on the result, de-duplicating so a
// budget is never listed twice when more than one halt path records it.
func (r *Result) addTripped(name string) {
	for _, b := range r.TrippedBudgets {
		if b == name {
			return
		}
	}
	r.TrippedBudgets = append(r.TrippedBudgets, name)
}

// classifyStatus maps an error to a status code. A context deadline or
// cancellation (anywhere in the wrap chain) is a timeout; everything else is a
// genuine failure — including CircuitOpenError, which deliberately lands here so
// invokeSlot advances the fallback chain (AC6).
func classifyStatus(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return StatusTimeout
	}
	return StatusFailed
}
