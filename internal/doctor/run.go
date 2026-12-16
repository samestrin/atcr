package doctor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/stream"
)

// Status classes for a single endpoint probe. ok means the nonce marker came
// back in visible content; the rest are failure or warning classes.
const (
	StatusOK            = "ok"             // marker found in response content
	StatusOKWarning     = "ok_warning"     // HTTP 200 but marker absent/empty, or found only in reasoning rather than content (salvaged or think-block)
	StatusAuthFailed    = "auth_failed"    // 401/403
	StatusNotFound      = "not_found"      // 404 (model or base_url)
	StatusRateLimited   = "rate_limited"   // 429
	StatusProviderError = "provider_error" // 5xx or other non-classified HTTP error
	StatusNetworkError  = "network_error"  // transport-level failure
	StatusTimeout       = "timeout"        // per-call deadline exceeded
	StatusMissingKey    = "missing_key"    // API key env var unset (no network call)
	StatusInvalidConfig = "invalid_config" // base_url empty/malformed (no network call)
	StatusShortReply    = "short_reply"    // review-shaped probe reply under SmokeTokenFloor
)

// SmokeTokenFloor is the fewest completion tokens the review-shaped probe's reply
// may carry (epic 113 T2). That probe plants a defect, so a reviewer that finds it
// writes one finding of seven keys, well over the floor; a bare {"findings":[]} is
// about five. Under the floor is the near-empty reply of a chat-template or
// stop-token fault (gemma4:31b answered reviews in about 4 tokens), and a model in
// that state scores its setup, not its reviewing. The marker probe has no floor: a
// correct echo of the marker is only a few tokens.
const SmokeTokenFloor = 16

// defaultConcurrency bounds simultaneous target probes when Options leaves it
// unset. Targets are independent; a small pool keeps a large roster civil to
// providers without serializing the self-test.
const defaultConcurrency = 8

// healthy reports whether a status counts as a working invocation path.
// StatusOKWarning counts — including the salvaged-reasoning class, whose hint
// says the agent answered on the reasoning channel rather than with content: the
// exit code is an endpoint-reachability contract, so verdict and hint
// deliberately differ there (documented in docs/registry.md's status table; TD
// internal/doctor/run.go:581, clarified 2026-09-29: keep exit 0, no
// verdict-semantics change).
func healthy(status string) bool { return status == StatusOK || status == StatusOKWarning }

// thinkingProbeWorthwhile reports that a thinking verdict is meaningful on a row
// with this endpoint status: healthy rows always, and failed rows only when the
// failure is transient (rate limit, provider 5xx, timeout) so a re-run could reach
// a verdict — or when the verdict needs no re-run at all: StatusProviderError
// also covers permanent 4xx (400/422), which probeThinking resolves to
// not_honored via its control call, so those rows are probed too. Permanent
// failures — auth, bad model name, transport — repeat
// identically, and an unverified verdict on them only buries the real cause.
func thinkingProbeWorthwhile(status string) bool {
	switch status {
	case StatusRateLimited, StatusProviderError, StatusTimeout:
		return true
	default:
		return healthy(status)
	}
}

// Completer is the subset of llmclient.Client the doctor needs. Tests inject a
// fake; production passes a real *llmclient.Client.
//
// CompleteWithMeta, not Complete: the thinking verdict reads the reply's
// reasoning signal (Usage.ReasoningTokens and Reasoning), which a bare content
// string cannot carry.
//
// Chat is required, not type-asserted: the response_format probes send messages and
// tool definitions through it, and an optional assertion would let a Completer
// without Chat skip them silently — the declared-but-unverified failure they exist
// to catch.
type Completer interface {
	CompleteWithMeta(ctx context.Context, inv llmclient.Invocation) (llmclient.Completion, error)
	Chat(ctx context.Context, inv llmclient.Invocation, messages []llmclient.Message, toolDefs []llmclient.ToolDef) (*llmclient.ChatResponse, error)
}

// Options tune the self-test.
type Options struct {
	MaxTokens int // completion budget (generous so thinking models emit the marker)
	// MaxTokensSet reports that MaxTokens came from an explicit --max-tokens rather
	// than the flag's default. Without it the two are indistinguishable (the default
	// is a real number), and a target's declared max_tokens could never take
	// precedence — which is the whole point of consulting the declaration.
	MaxTokensSet bool
	Timeout      time.Duration // per-call deadline (0 = inherit ctx only)
	Nonce        string        // marker token embedded in the prompt
	Concurrency  int           // max concurrent probes (0 = defaultConcurrency)
}

// Marker is the exact token a healthy endpoint must echo back.
func Marker(nonce string) string { return "ATCR-OK-" + nonce }

// Prompt is the trivial echo prompt sent to each endpoint.
func Prompt(nonce string) string { return "Reply with exactly: " + Marker(nonce) }

// RandomNonce returns a fresh per-run nonce so a cached or replayed response
// cannot masquerade as a live success.
func RandomNonce() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// AgentResult is one row of the doctor report.
type AgentResult struct {
	Agent     string `json:"agent"`
	Serial    bool   `json:"serial"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Status    string `json:"status"`
	LatencyMS int64  `json:"latency_ms"`
	Hint      string `json:"hint,omitempty"`
	Detail    string `json:"detail,omitempty"` // bounded error snippet; for network_error may include base_url host/path — never the API key, which lives only in Authorization headers
	Source    string `json:"source,omitempty"` // definition tier: user | project
	// ContextWindowTokens is the window the payload layer will size this agent's
	// prompt against, and WindowSource the tier it came from (declaration |
	// table | default) — the pre-flight view of a context_window_tokens
	// declaration, which is otherwise observable only as a failed provider call.
	ContextWindowTokens int    `json:"context_window_tokens,omitempty"`
	WindowSource        string `json:"window_source,omitempty"`
	// MaxTokens is the output cap this agent's probe actually ran at, after the
	// flag → declaration → unset resolution in probe(). Reported for the same reason
	// ContextWindowTokens is: the cap is applied silently, so an ok_warning row is
	// otherwise unreadable — the operator cannot tell whether the probe ran at the
	// agent's declaration or at doctor's default, which is exactly what decides
	// whether raising the declaration would change anything.
	//
	// ALWAYS present (deliberately NOT omitempty), matching the discipline
	// PoolSummary.TruncatedZeroFindings and FallbackCount state for themselves: a 0
	// must be distinguishable from a report written before this field existed. 0 here
	// means NO CAP WAS APPLIED, which arises two ways: the probe short-circuited on
	// invalid_config or missing_key above the budget resolution, or the resolved budget
	// was non-positive and probe() sent the request uncapped.
	//
	// The second case is unreachable through the CLI — cli/doctor.go rejects a
	// --max-tokens at or below 0, and an agent declaration is validated into
	// 1..MaxTokensCap — but Run is exported and probe() deliberately keeps the branch
	// rather than relying on that check one layer up, so the field's contract states it
	// too. MaxTokensSource is empty in both cases. Under omitempty these states would
	// collapse into one absent key.
	MaxTokens int `json:"max_tokens"`
	// MaxTokensSource names the tier MaxTokens resolved from — flag, declaration, or
	// default — the cap's counterpart to WindowSource, and for the same reason: the
	// number alone cannot show whether a declaration took effect, since an agent
	// declaring exactly doctor's default is indistinguishable from one declaring
	// nothing. Empty when no call was placed (MaxTokens 0).
	MaxTokensSource string `json:"max_tokens_source,omitempty"`
	// ReviewMaxTokens is the cap `atcr review` will resolve for this agent absent a
	// review-side --max-tokens: the agent's own declaration, or the shared default
	// when undeclared. It can differ from MaxTokens — doctor's --max-tokens caps the
	// PROBE only, while the zero-budget verdict and its ok_warning hint speak for the
	// REVIEW run — so publishing both keeps the hint's operand visible in the WINDOW
	// cell and lets a --json consumer re-derive the budget atcr actually warned about.
	// Always present, like MaxTokens, for the same distinguishability rule.
	ReviewMaxTokens int `json:"review_max_tokens"`
	// ResponseFormatStatus is the outcome of the response_format probes for an agent
	// that declares response_format (honored | not_honored), and ResponseFormatDetail
	// says why. Separate from Status and Hint: the marker-echo probe's verdict is
	// unchanged by this one, and "marker absent" must stay distinguishable from
	// "response_format not honored". Empty (omitted) for an undeclared agent, so its
	// report is unchanged, and when the endpoint probe failed, so no call was made.
	ResponseFormatStatus string `json:"response_format_status,omitempty"`
	ResponseFormatDetail string `json:"response_format_detail,omitempty"`
	// ThinkingStatus is the thinking verdict for an agent that declares thinking or
	// thinking_level (honored | not_honored | unverified), and ThinkingDetail says
	// why. Like ResponseFormatStatus it never changes Status or the exit code, and it
	// is empty (omitted) for an undeclared agent and when no call was placed.
	ThinkingStatus string `json:"thinking_status,omitempty"`
	ThinkingDetail string `json:"thinking_detail,omitempty"`
	// ThinkingPolarity names the declared thinking polarity the verdict measured —
	// "off", "on", or the declared thinking_level (a level implies on) — so the
	// cli warning and --json consumers can split remedies by polarity without
	// parsing ThinkingDetail prose (TD cli/doctor.go:255). Empty (omitted) for an
	// undeclared agent and when no call was placed, like ThinkingStatus. The
	// JSON key stays thinking_declared (the wire contract predates the rename;
	// TD internal/registry/config.go:261, clarified 2026-09-29: the registry
	// predicate keeps the "declared" name — it IS the declaration — while this
	// field holds a polarity).
	ThinkingPolarity string `json:"thinking_declared,omitempty"`
	// ThinkingPreserve records that the flagged probe itself sent
	// preserve_thinking, so a provider 4xx caused by that flag is attributable:
	// the cli warning names "retry without preserve_thinking" as the first remedy
	// (TD cli/doctor.go:367) and a --json consumer can see the flag was on the
	// wire without parsing ThinkingDetail prose. Empty (omitted) exactly when
	// ThinkingPolarity is — the flag only matters when a verdict was reached.
	ThinkingPreserve string `json:"thinking_preserve,omitempty"`
	// ServedModel is the model the endpoint's marker reply says it served, when
	// that differs from Model: a router or alias answered with something other
	// than what was asked for. Empty (omitted) when the reply named no model,
	// named the requested one, or no call was placed.
	ServedModel string `json:"served_model,omitempty"`
}

// The outcomes ResponseFormatStatus can name.
const (
	ResponseFormatHonored    = "honored"     // every response_format probe passed
	ResponseFormatNotHonored = "not_honored" // a probe was rejected or got the wrong shape back
	// ResponseFormatUnverified means no probe failed, but one could not reach a verdict:
	// a rate limit, a 5xx, a timeout, or a transport error says nothing about whether
	// the field is honored, so it must not tell the operator to drop the declaration.
	ResponseFormatUnverified = "unverified"
)

// The outcomes ThinkingStatus can name.
const (
	ThinkingHonored    = "honored"     // the reply's reasoning signal matched the declaration
	ThinkingNotHonored = "not_honored" // the reply's reasoning signal contradicted it
	// ThinkingUnverified means no verdict was reached: the call failed, the reply was
	// cut off before a signal showed, or the provider reported no reasoning signal
	// at all, so silence could not be told apart from "cannot report".
	ThinkingUnverified = "unverified"
)

// The tiers MaxTokensSource can name, mirroring payload.WindowSource* for the window.
const (
	MaxTokensSourceFlag        = "flag"        // an explicit --max-tokens
	MaxTokensSourceDeclaration = "declaration" // the agent's own max_tokens
	MaxTokensSourceDefault     = "default"     // doctor's built-in probe budget
)

// Report is the full doctor outcome. ExitCode is 0 when every directly-listed
// roster agent has a working invocation path, 1 otherwise.
type Report struct {
	Agents   []AgentResult `json:"agents"`
	ExitCode int           `json:"-"`
	// PredicateRuleGaps names the effective-roster agents whose resolved persona
	// prompt does NOT carry the panel-wide predicate-exhaustiveness rule. The
	// built-in class guard walks embedded built-ins only (community personas are
	// a deliberate exclusion), so this composition gap is invisible to the suite
	// and would otherwise surface only as a quieter panel member in review
	// output. Populated by cli/doctor.go AFTER Run — Run probes endpoints; this
	// is roster-composition, not invocation health — and rendered as a stderr
	// warning in table mode and as this field in --json. Empty (omitted) when
	// every roster persona carries the rule or resolves.
	PredicateRuleGaps []string `json:"predicate_rule_gaps,omitempty"`
	// PersonaResolutionErrors names the roster agents whose persona could not be
	// RESOLVED at all. They are deliberately not PredicateRuleGaps entries — a
	// prompt nobody read supports no rule-absence verdict — but they must not be
	// silent either, which is what they were: doctor reported a clean roster while
	// `atcr review` hard-failed on the same config. Separating the two lists is what
	// makes an empty PredicateRuleGaps mean "read, and carries the rule".
	PersonaResolutionErrors []string `json:"persona_resolution_errors,omitempty"`
	// StalePersonas names each built-in persona copy under `.atcr/personas/` that
	// has fallen behind the binary's embedded content (registry.StalePersonas,
	// Epic 35.16.16). Populated by cli/doctor.go after Run, like PredicateRuleGaps,
	// and advisory like it: the copy was read and reviews run on it, so the exit
	// code is unchanged. Empty (omitted) when every copy is current.
	StalePersonas []StalePersona `json:"stale_personas,omitempty"`
	// PersonaStampDamaged is true when `.atcr/personas/.stamp.json` exists but
	// does not parse or has no `files` object (Epic 66). The staleness verdict
	// still takes the no-stamp path, as registry.ReadPersonaStamp has it; this
	// field only stops that degradation from being silent. Populated by
	// cli/doctor.go after Run, advisory like StalePersonas, so the exit code is
	// unchanged. False (omitted) when the stamp is missing or valid.
	PersonaStampDamaged bool `json:"persona_stamp_damaged,omitempty"`
	// ModelWarnings names each configured model id the Synthetic endpoint's live
	// /models list does not carry (CheckModels). Populated by cli/doctor.go after
	// Run and advisory, so the exit code is unchanged. Empty (omitted) when every
	// checked id is listed or nothing was checked.
	ModelWarnings []ModelWarning `json:"model_warnings,omitempty"`
	// ModelNotes says why a base_url's ids were NOT checked (the /models fetch
	// failed, or its body was not a model list), so an empty ModelWarnings is
	// not read as "every id is served". Empty (omitted) otherwise.
	ModelNotes []string `json:"model_notes,omitempty"`
}

// StalePersona is the --json shape of one stale persona copy. It restates
// registry.StalePersona with json tags so the doctor schema does not move when
// the registry type does.
type StalePersona struct {
	// File is the copy's base name under `.atcr/personas/` ("bruce.md", "_base.md").
	File string `json:"file"`
	// Agents are the roster agents whose persona resolves to this file, sorted.
	Agents []string `json:"agents"`
	// Edited is true when the file also differs from what init wrote, so
	// `atcr init --refresh-personas` would overwrite a hand edit.
	Edited bool `json:"edited"`
	// Stamped is false when the file has no stamp entry (a workspace initialized
	// before the stamp existed); the verdict then comes from the predicate-rule
	// check and Edited is unknown, reported false.
	Stamped bool `json:"stamped"`
}

// probeResult is the outcome of one distinct target.
type probeResult struct {
	status    string
	latencyMS int64
	hint      string
	detail    string
	// maxTokens is the resolved output cap the probe ran at (0 when none was
	// applied). Carried on the result rather than re-derived in Run so the reported
	// value cannot drift from the one actually sent.
	maxTokens int
	// maxTokensSource is the tier maxTokens came from, carried for the same reason.
	maxTokensSource string
	// responseFormatStatus and responseFormatDetail are the response_format probes'
	// outcome; empty when the target declares none or the endpoint probe failed.
	responseFormatStatus string
	responseFormatDetail string
	// shortReply is the hint for a review-shaped probe reply under
	// SmokeTokenFloor; empty when the reply met it or no count was reported.
	shortReply string
	// called reports that the marker call was placed, and comp/callErr are its
	// result: the thinking verdict reads the declared call's reasoning signal.
	called  bool
	comp    llmclient.Completion
	callErr error
	// thinkingStatus and thinkingDetail are the thinking verdict; empty when the
	// target declares none or no call was placed.
	thinkingStatus string
	thinkingDetail string
	// markerInReasoning reports a StatusOKWarning whose marker WAS found, but only in
	// reasoning rather than content — salvaged chain-of-thought (the salvaged field
	// names that case) or a leading inline think block the lane strips before
	// parsing — so consumers that read StatusOKWarning as "marker absent" can tell
	// the two apart.
	markerInReasoning bool
	// salvaged reports that the reply carried no content and its reasoning was
	// promoted into Content — set on BOTH classify salvage branches, so the
	// zero-budget verdict (which replaces the hint wholesale when the marker is
	// absent) can re-attach the salvage note it would otherwise drop (TD
	// internal/doctor/run.go:337).
	salvaged bool
}

// Run probes every distinct target once (bounded concurrency), maps results
// back to every effective-roster agent, and computes the exit verdict. It never
// returns an error: configuration/transport problems are encoded as per-agent
// statuses so the report is always complete.
func Run(ctx context.Context, c Completer, res *Resolution, opts Options) *Report {
	results := make([]probeResult, len(res.Targets))

	conc := opts.Concurrency
	if conc <= 0 {
		conc = defaultConcurrency
	}
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	for i := range res.Targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			pr := probe(ctx, c, res.Targets[i], opts)
			// Only a working endpoint is worth a JSON-mode probe: against a failed
			// one it can only fail the same way and bury the real cause.
			if res.Targets[i].ResponseFormat != "" && healthy(pr.status) {
				pr.responseFormatStatus, pr.responseFormatDetail, pr.shortReply = probeResponseFormat(ctx, c, res.Targets[i], opts, pr.maxTokens)
			}
			// Unlike response_format, a failed call still gets a verdict (unverified):
			// the marker call IS the declared thinking call, and its failure is the
			// reason no verdict was reached. No call placed means nothing to report.
			// But only a failure a re-run could plausibly fix: an auth refusal, a 404,
			// or a transport error repeats identically, so like the response_format
			// probe (which skips unhealthy endpoints because one "can only fail the
			// same way and bury the real cause") those rows get no thinking verdict at
			// all rather than a second, competing warning. Transient classes — 429, a
			// 5xx, a timeout — keep unverified: a retry really can reach a verdict.
			// The 4xx members of provider_error (400/422) are permanent, but
			// probeThinking resolves them to not_honored via its control call — a
			// verdict that needs no retry — so they are probed too.
			// A cut-off reply is the exception: its empty-completion error classifies
			// as network_error, yet it is the runaway thinker the verdict exists to
			// name, so it still gets one carrying the cut-off remedy.
			if res.Targets[i].declaresThinking() && pr.called && (thinkingProbeWorthwhile(pr.status) || pr.comp.Truncated) {
				pr.thinkingStatus, pr.thinkingDetail = probeThinking(ctx, c, res.Targets[i], opts, pr.maxTokens, pr.comp, pr.callErr)
			}
			// Round-trip bound: a declared target can cost up to three live calls
			// inside this semaphore — the marker, the response_format probe(s), and
			// the thinking control call when the marker reply is silent. Against a
			// quota-limited shared upstream the extra call can draw a 429 that lands
			// on OTHER targets' marker probes (the hazard resolve.go widens target
			// identity to avoid), and doctor's wall time doubles per silent target.
			// Skipping the control call on a reported reasoning-token count of 0
			// would misjudge leveled declarations (a level may legitimately produce
			// zero tokens — see probeThinking), and a per-run call budget would
			// thread new state through the probe plumbing, so the bound is
			// documented here rather than restructured.

			// The floor fails the row, so it is applied after the thinking verdict,
			// which reads the marker call and gates on the endpoint status.
			if pr.shortReply != "" {
				pr.status, pr.hint = StatusShortReply, pr.shortReply
			}
			results[i] = pr
		}(i)
	}
	wg.Wait()

	rep := &Report{}
	for _, at := range res.Agents {
		tgt := res.Targets[at.TargetIdx]
		pr := results[at.TargetIdx]
		status, hint := pr.status, pr.hint
		reviewCap := reviewMaxTokens(at.DeclaredMaxTokens)
		// zeroBudgetVerdict reads StatusOKWarning as "marker absent". A marker found only
		// in salvaged reasoning is not that, so it is judged as a found marker and the
		// salvage hint is kept alongside the budget one rather than replaced by it.
		// Only on a healthy row: a short_reply row keeps markerInReasoning from its
		// marker call, and judging it as StatusOK would let the verdict below rewrite
		// a failed row into ok_warning.
		zbStatus := status
		if pr.markerInReasoning && healthy(status) {
			zbStatus = StatusOK
		}
		if s, h, ok := zeroBudgetVerdict(tgt.Model, at.ContextWindowTokens, reviewCap, pr.maxTokens, zbStatus, at.ToolLoop); ok {
			if pr.markerInReasoning {
				h += " Separately: " + hint
			} else if pr.salvaged {
				// The marker was absent, so the branch above did not fire and
				// zeroBudgetVerdict replaced classify's hint — including the
				// salvage note — wholesale. Re-attach it: "the reply was
				// reasoning-only" is a separate fact from the budget one, and
				// the remedy differs (repoint vs. resize) (TD
				// internal/doctor/run.go:337).
				h += " Separately: the reply carried no content; its reasoning was salvaged"
			}
			status, hint = s, h
		}
		if clause, ok := smallWindowClause(tgt.Model, at.ContextWindowTokens, at.DeclaredMaxTokens, at.WindowSource, status); ok {
			// zeroBudgetVerdict co-fires only while the window is at or below
			// maxTokens + the prompt overhead. The skeptic lane's floor now reaches
			// much further up (it refuses any derived ceiling below one tool
			// result), so above that point there is no payload hint to append to
			// and the clause stands alone — appending to "" would leak the
			// separator as leading whitespace and read as a continuation of
			// nothing. Where zeroBudget DID fire, this still APPENDS rather than
			// replaces: both consequences are real, they share one remedy, and
			// zeroBudget's marker/probe remedies stay intact for those rows.
			status = StatusOKWarning
			if hint == "" {
				hint = "endpoint is healthy, but " + clause
			} else {
				hint += " Separately: " + clause
			}
		}
		rep.Agents = append(rep.Agents, AgentResult{
			Agent:                at.Agent,
			Serial:               at.Serial,
			Provider:             tgt.Provider,
			Model:                tgt.Model,
			Status:               status,
			LatencyMS:            pr.latencyMS,
			Hint:                 hint,
			Detail:               pr.detail,
			Source:               at.Source,
			ContextWindowTokens:  at.ContextWindowTokens,
			WindowSource:         at.WindowSource,
			MaxTokens:            pr.maxTokens,
			MaxTokensSource:      pr.maxTokensSource,
			ReviewMaxTokens:      reviewCap,
			ResponseFormatStatus: pr.responseFormatStatus,
			ResponseFormatDetail: pr.responseFormatDetail,
			ThinkingStatus:       pr.thinkingStatus,
			ThinkingDetail:       pr.thinkingDetail,
			ThinkingPolarity:     thinkingDeclaredForm(tgt, pr.thinkingStatus),
			ThinkingPreserve:     thinkingPreserveForm(tgt, pr.thinkingStatus),
			ServedModel:          servedModel(tgt.Model, pr.comp.ServedModel),
		})
	}
	rep.ExitCode = exitVerdict(res, results)
	return rep
}

// servedModel is the served model worth reporting: empty when the endpoint
// named none or named the model that was requested.
func servedModel(requested, served string) string {
	if served == requested {
		return ""
	}
	return served
}

// zeroBudgetRemedy names the two declarations that can close an agent's input budget.
// Deliberately worded to match internal/fanout's constant of the same name, which the
// review fan-out prints when it hits this state at dispatch: doctor is the pre-flight
// surface for exactly that failure, and an operator who meets it in both places must not
// be handed two different remedies for one condition.
const zeroBudgetRemedy = "lower its max_tokens, or raise (or drop) its context_window_tokens declaration"

// zeroBudgetVerdict reports the warning doctor owes an agent whose resolved window funds
// NO input budget once its resolved output cap and the fixed prompt overhead are
// reserved — plus, when toolLoop is true, the replayed-reasoning reserve review sizes a
// tool-loop agent with (payload.SizingOutputTokens), so doctor and review judge the
// same budget. It returns ok=false when there is nothing to say.
//
// doctor is the only surface holding both operands, and it printed them side by side
// without comparing them — so an agent `atcr review` cannot size a payload for reported
// `ok` at exit 0. The probe cannot catch this itself: the nonce prompt is trivial, so it
// succeeds at any cap, which is precisely why the verdict has to be derived here from the
// numbers rather than observed from the response.
//
// The budget is asked of payload.EffectiveByteBudget rather than recomputed, so doctor
// and the fan-out cannot disagree about where the threshold sits — the overhead constant
// stays owned by the package that reserves it.
//
// The cap operand is REVIEW's, never the probe's — see reviewMaxTokens. That choice is
// what removed the guard this function used to carry against MaxTokensSourceFlag. The
// old guard suppressed the verdict outright whenever doctor's own --max-tokens was
// typed, which fixed a real false positive (`atcr doctor --max-tokens 30000` downgrading
// every agent on the 32768 default window) by discarding a real true positive with it:
// an agent whose OWN declaration closes the budget could no longer be reported at all
// under that flag. Drawing the operand from review's resolution order instead settles
// both cases without a tier special case — the false positive disappears because
// doctor's flag is not in that order, and the true positive survives because the
// declaration is. classify()'s rule still holds: no branch may assert which knob governs
// the real run. This one does not; it reports what review resolves ABSENT a review-side
// flag, which is the only claim available here and the one the hint is worded to make.
//
// Three guards, all load-bearing:
//   - maxTokens 0 means NO CAP APPLIES, not a cap of zero. Run cannot produce it —
//     reviewMaxTokens floors at the built-in default — so this guards the function's
//     contract for any other caller rather than a state the report can reach. Without it
//     a window too small to fund even the prompt overhead reports a closed budget and
//     blames a cap that is not there, pointing the operator at the wrong knob when the
//     window is what is at fault.
//   - window 0 means the window did NOT RESOLVE, not a window of zero. Run cannot
//     produce it — at.ContextWindowTokens comes from payload.ResolveContextWindow,
//     documented as never returning zero — so like the maxTokens clause this guards
//     the function's contract for any other caller rather than a state the report
//     can reach (render.go's "-" cell is defensive for the same reason). For such a
//     caller, ResolveContextWindow ignores the non-positive value and falls back to
//     the 32768 default, so the budget computes to 0 for any cap at or above 28672
//     and the row is blamed on its output cap — the same misattribution the
//     maxTokens guard prevents, from the other operand.
//   - only a HEALTHY probe is touched. A row already reporting auth_failed or missing_key
//     has a louder problem, and overwriting it with a budget warning would hide the
//     failure the operator has to fix first.
//
// An already-warning row (marker absent) is REPHRASED rather than skipped, and that case
// is the reason this exists at all: the marker-absent hint tells the operator to raise
// max_tokens, and at a closed budget that advice is actively harmful — the cap is
// reserved out of the same window, so following it makes the run worse, and the probe
// then passes at the higher cap because the nonce prompt is trivial. Leaving the row's
// original hint in place there would have preserved the exact trap this row was filed
// for.
//
// smallWindowVerdict extends this pattern to the skeptic lane's own floor: a
// DECLARED window at or below the prompt overhead derives no tool ceiling at
// all, so every verification that agent reviews collapses to unverifiable — a
// consequence this verdict's hint (about review's payload sizing) never named.
// See smallWindowVerdict below; it runs after this one in Run, so the more
// specific verification-lane warning wins the row where both fire.
func zeroBudgetVerdict(model string, window, maxTokens, probeMaxTokens int, status string, toolLoop bool) (string, string, bool) {
	if !healthy(status) || maxTokens <= 0 || window <= 0 {
		return "", "", false
	}
	if payload.EffectiveByteBudget(model, &window, payload.SizingOutputTokens(toolLoop, maxTokens)) > 0 {
		return "", "", false
	}
	// A tool-loop agent is sized with the replayed-reasoning reserve on top of
	// its cap, so the hint names it: the window the operator sees can hold the
	// cap alone, and "no input budget" would otherwise read as a wrong sum.
	// One wording for both lanes: review's zero-budget warnings print the same
	// clause from the same helper (`ReasoningReserveClause`, internal/fanout/review.go:2793),
	// so doctor cannot describe a reservation review states differently.
	reserveClause := payload.ReasoningReserveClause(toolLoop, maxTokens)
	lead := "endpoint is healthy, but"
	if status == StatusOKWarning {
		// Contradict the marker-absent remedy explicitly. An operator who reads only the
		// first clause and reaches for --max-tokens is the failure being prevented.
		lead = "the marker was absent AND"
	}
	// The cap is always named as REVIEW's, and disclaimed as the probe's ONLY when
	// the two are genuinely different numbers — under `atcr doctor --max-tokens N`
	// with an N that is not the cap review would resolve. There the row's max_tokens
	// column and this operand disagree, and the operator has to act on this one.
	//
	// Unflagged, probe() resolves the SAME cap reviewMaxTokens does (the agent's
	// declaration, else the shared default), render.go suppresses the "/ review cap"
	// suffix because they are equal, and an unconditional disclaimer then tells the
	// operator that the only cap on screen is a different cap than it is. The
	// disclaimer was added for the flag path; it belongs only there.
	disclaimer := ""
	if probeMaxTokens != maxTokens {
		disclaimer = " (not this probe's cap)"
	}
	// When BOTH conditions hold — the flag made the two caps differ AND the marker
	// was absent — classify() had already produced the probe-specific remedy ("this
	// probe was capped by your explicit --max-tokens; raise it to re-probe"), and
	// returning only the text below replaced it wholesale. The two remedies are not
	// in conflict; they name DIFFERENT knobs. "Do NOT raise the cap here" is about
	// the declaration reserved out of the window, while the row's max_tokens column
	// reads "N (flag)" — the cap the operator genuinely should raise to re-probe the
	// marker. The disclaimer above attaches to the operand clause, not to the "Do NOT
	// raise" sentence, so without this the probe remedy was unreachable under the
	// flag and nothing on screen said the probe cap was still theirs to raise.
	probeRemedy := ""
	if probeMaxTokens != maxTokens && status == StatusOKWarning {
		probeRemedy = fmt.Sprintf(" Separately, the marker check itself ran under your explicit --max-tokens (%d tokens): "+
			"raise THAT to re-probe the marker — it caps this probe only, not the review budget above.", probeMaxTokens)
	}
	return StatusOKWarning, fmt.Sprintf(
		"%s the resolved window (%d tokens) leaves no input budget once the %d-token output cap `atcr review` will "+
			"resolve for this agent%s%s and the fixed prompt overhead are reserved — review will ship "+
			"only the smallest single file, or refuse the run outright under on_overflow fail/fallback. Do NOT raise the "+
			"cap here: it is reserved out of this same window. Remedy: %s%s",
		lead, window, maxTokens, disclaimer, reserveClause, zeroBudgetRemedy, probeRemedy), true
}

// smallWindowClause reports the tool-lane consequences doctor owes an agent
// whose DECLARED context window sits at or below the prompt overhead. It
// extends the zeroBudgetVerdict pattern to the skeptic lane's own floor: the
// tool ceiling derives nothing there, so every verification that agent reviews
// yields unverifiable (notes window_below_prompt_overhead) — and reconcile's
// CI gate does not exclude unverifiable.
//
// It names the DEBATE lane too, because the protection is skeptic-lane-only and
// an operator told about one lane will not look at the other. internal/verify
// derives a ceiling, floors it, and clamps the dispatcher; internal/debate's
// driveSeat wires the dispatcher raw and buildDebateAgent forwards a nil
// ToolBudgetBytes as 0, which internal/fanout reads as UNLIMITED — so the same
// agent this clause refuses to run as a skeptic is, as judge or challenger,
// handed 64 KiB results into a window that cannot hold them. That failure is the
// worse of the two: it does not degrade to a named verdict, it overflows. The value is legal config (registry
// admits 1..10000000) nothing rejects at load, and the probe cannot catch it
// (the nonce prompt is trivial), so doctor is the one surface holding the
// number and the only place the operator hears it before a run spends its
// budget on guaranteed-unverifiable findings.
//
// Run APPENDS the returned clause to zeroBudgetVerdict's hint (which always
// fires for these windows — an at-or-below-overhead window closes review's
// input budget for any cap) rather than replacing it: both consequences are
// real, they share one remedy (zeroBudgetRemedy), and the payload hint's
// marker/probe remedies stay intact for the rows that need them.
//
// Guards, mirroring zeroBudgetVerdict: window 0 means the window did NOT
// resolve (defensive for other callers); only a HEALTHY probe is touched; and
// only a DECLARATION tier fires — a table/default row is the sizing layer's own
// conservative claim, not an operator statement, so warning on it would tell
// operators to change a number they never wrote. The room is asked of
// payload.InputRoomTokens rather than recomputed: the overhead constant stays
// owned by the package that reserves it, the same rule zeroBudgetVerdict
// follows for EffectiveByteBudget.
func smallWindowClause(model string, window, maxTokens int, windowSource, status string) (string, bool) {
	if !healthy(status) || window <= 0 || windowSource != payload.WindowSourceDeclaration {
		return "", false
	}
	if payload.WindowFundsAUsableRead(model, &window, &maxTokens) {
		return "", false
	}
	return fmt.Sprintf("the DECLARED context_window_tokens (%d tokens) is too small for the "+
		"skeptic lane to derive a trustworthy tool ceiling for this agent — it cannot fund even "+
		"one tool result — so every verification it reviews yields unverifiable (notes "+
		"window_below_prompt_overhead), and reconcile's CI gate does not exclude unverifiable. "+
		"The debate lane (judge and challenger seats) uses tools through the same window with NO "+
		"ceiling derived and no clamp applied, so there the same declaration overflows the window "+
		"rather than degrading to a named verdict. "+
		"The value is legal config, so nothing rejects it at load — the remedy is the window one "+
		"above: raise (or drop) the declaration.",
		window), true
}

// reviewDefaultMaxTokens is the cap `atcr review` applies to an agent that
// declares none (and the default cli/doctor.go gives --max-tokens for the same
// reason). It references payload.DefaultOutputTokens — the single source the
// fan-out's own defaultMaxTokens also references — so the two cannot drift;
// TestReviewMaxTokens_MirrorsTheFanOutDefault pins them together.
const reviewDefaultMaxTokens = payload.DefaultOutputTokens

// reviewMaxTokens is the output cap `atcr review` will resolve for an agent, given the
// agent's own declaration. It reproduces resolveMaxTokens MINUS review's own
// --max-tokens tier, which is unknowable from here: doctor cannot see how review will
// later be invoked, so it reports the cap review uses absent a review-side flag.
//
// Doctor's --max-tokens deliberately has no influence. It decides which invocation is
// PROBED, and probe evidence is about that invocation; the budget verdict is about the
// review run instead, and those two operands genuinely differ under the flag.
func reviewMaxTokens(declared int) int {
	if declared > 0 {
		return declared
	}
	return reviewDefaultMaxTokens
}

// exitVerdict returns 0 when every directly-listed agent has at least one
// healthy target along its path (primary or any fallback), 1 otherwise.
// An empty roster (no agents configured) returns 2 — a usage/config error,
// not a healthy result.
func exitVerdict(res *Resolution, results []probeResult) int {
	if len(res.Agents) == 0 {
		return 2 // no agents configured — nothing was tested
	}
	statusOf := map[string]string{}
	for _, at := range res.Agents {
		statusOf[at.Agent] = results[at.TargetIdx].status
	}
	for _, path := range res.Paths {
		working := false
		for _, node := range path {
			if healthy(statusOf[node]) {
				working = true
				break
			}
		}
		if !working {
			return 1
		}
	}
	return 0
}

// probe runs pre-flight checks (no network) then a single invocation, and
// classifies the outcome.
func probe(ctx context.Context, c Completer, tgt Target, opts Options) probeResult {
	if strings.TrimSpace(tgt.BaseURL) == "" {
		return probeResult{status: StatusInvalidConfig, hint: "provider base_url is empty — set it in registry.yaml"}
	}
	u, err := url.Parse(tgt.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return probeResult{status: StatusInvalidConfig, hint: "provider base_url is not a valid http(s) URL"}
	}
	if strings.HasSuffix(u.Path, "/chat/completions") || u.RawQuery != "" || u.Fragment != "" {
		return probeResult{status: StatusInvalidConfig, hint: "provider base_url should be the API base (e.g. https://api.openai.com/v1), not a full endpoint path or URL with query/fragment"}
	}
	if os.Getenv(tgt.APIKeyEnv) == "" {
		return probeResult{status: StatusMissingKey, hint: "set the " + tgt.APIKeyEnv + " environment variable"}
	}

	callCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	// An explicit --max-tokens is the operator's per-run choice and wins. Otherwise
	// the target's own declared cap applies, so an agent that declares 32000 is
	// probed at 32000 rather than at the default and then told to raise a cap it
	// already raised — the hint config.go cites as this field's motivation.
	//
	// The tier is recorded alongside the number because the number cannot carry it:
	// an agent declaring exactly doctor's default probes identically to one declaring
	// nothing, and the remedy differs between those cases.
	budget := opts.MaxTokens
	budgetSrc := MaxTokensSourceDefault
	if opts.MaxTokensSet {
		budgetSrc = MaxTokensSourceFlag
	}
	if !opts.MaxTokensSet && tgt.MaxTokens > 0 {
		budget = tgt.MaxTokens
		budgetSrc = MaxTokensSourceDeclaration
	}
	// A non-positive budget applies no cap at all, so it carries no tier either — the
	// field pair stays self-consistent for any caller rather than relying on the CLI's
	// rejection of a --max-tokens at or below 0 one layer up.
	if budget <= 0 {
		budgetSrc = ""
	}
	var maxTokens *int
	if budget > 0 {
		v := budget
		maxTokens = &v
	}

	start := time.Now()
	comp, err := c.CompleteWithMeta(callCtx, llmclient.Invocation{
		BaseURL:   tgt.BaseURL,
		APIKeyEnv: tgt.APIKeyEnv,
		Model:     tgt.Model,
		MaxTokens: maxTokens,
		Prompt:    Prompt(opts.Nonce),
		// The target's own declaration, so the thinking verdict measures the call
		// the agent makes rather than the provider default. Empty when undeclared.
		Thinking:         tgt.Thinking,
		ThinkingLevel:    tgt.ThinkingLevel,
		ThinkingStyle:    tgt.ThinkingStyle,
		PreserveThinking: tgt.PreserveThinking,
	})
	latency := time.Since(start).Milliseconds()
	// comp.Salvaged is a channel fact (the reply came back on the reasoning
	// channel), and the probe hint it drives states only that fact: the probe
	// cannot see the stop reason each lane's own salvage decision turns on.
	pr := classify(comp.Content, err, opts.Nonce, latency, tgt, budgetSrc, comp.Salvaged)
	// TD-020: this call carries the thinking declaration, so a --max-tokens at or
	// below an anthropic budget is rejected. Name the flag, since review at its own
	// cap may work fine.
	var se *llmclient.HTTPStatusError
	if errors.As(err, &se) && rejectsDeclaration(se.Status) {
		if tb := flagCapBelowAnthropicBudget(tgt, opts, budget); tb > 0 {
			pr.hint = fmt.Sprintf("--max-tokens %d is at or below this agent's thinking budget %d, and Anthropic rejects budget_tokens >= max_tokens — pass --max-tokens above %d", budget, tb, tb)
		}
	}
	pr.maxTokens = budget
	pr.maxTokensSource = budgetSrc
	pr.called, pr.comp, pr.callErr = true, comp, err
	return pr
}

// maxDetailBytes bounds a network-error detail string so a hostile or verbose
// transport error cannot bloat the report.
const maxDetailBytes = 512

// classify turns a completion result into a probe outcome. budgetSrc names the tier the
// probe's output cap resolved from, so the marker-absent remedy can point at the knob
// that actually governed THIS probe. salvaged reports that the reply carried no content
// and llmclient promoted the chain-of-thought into Content.
func classify(content string, err error, nonce string, latencyMS int64, tgt Target, budgetSrc string, salvaged bool) probeResult {
	if err == nil {
		// Strip the prompt text before checking for the marker so an endpoint
		// that echoes the request verbatim (a common misconfiguration) does not
		// produce a false-positive StatusOK.
		stripped := strings.ReplaceAll(content, Prompt(nonce), "")
		if strings.Contains(stripped, Marker(nonce)) {
			// A salvaged reply's Content is the promoted chain-of-thought, not the
			// model's answer (TD internal/doctor/run.go:660). Even when the reasoning
			// repeats the nonce marker, the provider answered on the reasoning channel,
			// so it must not read as a clean OK — collapse to a warning naming the
			// salvage. The hint states only that channel fact: whether a lane keeps
			// such a reply is that lane's own per-site decision (the review lane keeps
			// one that finished on a stop reason), which this probe does not see.
			if salvaged {
				return probeResult{
					status:            StatusOKWarning,
					latencyMS:         latencyMS,
					hint:              "reply had no content; the nonce marker was found only in salvaged reasoning — the provider answered on the reasoning channel, not with content — repoint the agent to a model that answers with content",
					markerInReasoning: true,
					salvaged:          true,
				}
			}
			// The review lane parses the reply with a leading think block stripped
			// off (fanout.Result.parseFindings), so a marker that lives only inside
			// that block is invisible to the lane this probe pre-flights. Reading
			// raw content reported a clean StatusOK for exactly that shape - the
			// pre-flight calling a healthy endpoint an agent whose every review will
			// be discarded (TD internal/doctor/run.go:737). Mirror the salvaged
			// branch above: a StatusOKWarning naming the channel the marker was
			// found in, so a consumer that reads StatusOKWarning as "marker absent"
			// can still tell the two apart.
			if answer, _ := llmclient.SplitThink(stripped); !strings.Contains(answer, Marker(nonce)) {
				return probeResult{
					status:            StatusOKWarning,
					latencyMS:         latencyMS,
					hint:              "the nonce marker was found only inside inline <think> reasoning, which the review lane strips before parsing - inline reasoning is not an answer; repoint the agent to a model that answers with content",
					markerInReasoning: true,
				}
			}
			return probeResult{status: StatusOK, latencyMS: latencyMS}
		}
		// The remedy names the knob that capped THIS probe. Which one that is depends on
		// the resolved tier: without --max-tokens the probe used the agent's declaration,
		// which `atcr review` also resolves; with it, the flag did, and telling the
		// operator to raise a declaration their own flag overrode is a no-op.
		//
		// Deliberately short. Neither branch asserts which knob "governs the real run" —
		// review has its own --max-tokens that overrides the declaration (resolveMaxTokens),
		// so any such claim is conditional on how review is later invoked and cannot be
		// made truthfully from here.
		hint := "HTTP 200 but marker absent/empty (thinking models spend the budget on reasoning) — raise this agent's max_tokens declaration, or pass `atcr review --max-tokens N`"
		if budgetSrc == MaxTokensSourceFlag {
			hint = "HTTP 200 but marker absent/empty (thinking models spend the budget on reasoning) — this probe was capped by your explicit --max-tokens; raise it to re-probe. `atcr review` resolves its own cap separately"
		}
		// A salvaged reply keeps the tier-specific remedy above (a larger cap may leave
		// room for content after the reasoning) and adds that it was reasoning-only.
		if salvaged {
			hint += ". The reply carried no content; its reasoning was salvaged"
		}
		return probeResult{
			status:    StatusOKWarning,
			latencyMS: latencyMS,
			hint:      hint,
			salvaged:  salvaged,
		}
	}

	var se *llmclient.HTTPStatusError
	if errors.As(err, &se) {
		status, hint := StatusProviderError, ""
		switch se.Status {
		case 401:
			status, hint = StatusAuthFailed, "check the API key in "+tgt.APIKeyEnv
		case 403:
			// A 403 is authenticated-but-refused: quota exhaustion, billing state,
			// or a permission scope far more often than a bad credential. Naming
			// the key here misdirects the whole investigation, so point at the
			// captured upstream body instead — it carries the real reason.
			status, hint = StatusAuthFailed, "authenticated but refused — likely quota, billing, or a permission scope; read detail for the upstream reason"
		case 404:
			status, hint = StatusNotFound, "check the model name and the provider base_url"
		case 429:
			status, hint = StatusRateLimited, "provider rate limit — retry later or test a smaller --agents subset"
		}
		return probeResult{status: status, latencyMS: latencyMS, hint: hint, detail: scrubCredentials(se.Snippet, tgt)}
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return probeResult{status: StatusTimeout, latencyMS: latencyMS, hint: "raise --timeout"}
	}
	if errors.Is(err, context.Canceled) {
		// Parent-context cancellation (e.g. Ctrl-C) is a teardown, not a slow
		// endpoint: keep the timeout class but do not advise raising --timeout.
		return probeResult{status: StatusTimeout, latencyMS: latencyMS, hint: "self-test canceled before the endpoint responded"}
	}

	detail := scrubCredentials(bounded(err.Error()), tgt)
	return probeResult{status: StatusNetworkError, latencyMS: latencyMS, detail: detail}
}

// responseFormatPrompt is the fixed prompt of the response_format probes. It names
// JSON, because some providers reject json_object when no message does, and plants
// one defect (a division by a count that can be zero) so a healthy model is expected
// to report one finding. An empty {"findings":[]} still passes response_format: it
// is the required object, just a less attentive answer. It is under
// SmokeTokenFloor, though, so a provider that reports its token count fails the
// row as short_reply.
const responseFormatPrompt = `Review this two-line Go function for bugs. Reply with exactly one JSON object and nothing else: {"findings":[...]}. The object has only that one key. Each finding has exactly these keys: "severity" (one of CRITICAL, HIGH, MEDIUM, LOW), "file_line" (a string such as "probe.go:2"), "problem", "fix", "category" (one lowercase word), "est_minutes" (an integer), "evidence" (all other values are strings). If nothing is wrong, reply {"findings":[]}.

probe.go:1: func percent(hits, total int) int {
probe.go:2: 	return hits * 100 / total }`

// probeToolDef is the one trivial tool the combined probe offers. It is never
// executed; the probe only checks whether the provider accepts it beside
// response_format.
var probeToolDef = llmclient.ToolDef{
	Name:        "read_file",
	Description: "Read a file from the repository under review.",
	Parameters: map[string]any{
		"type":       "object",
		"properties": map[string]any{"path": map[string]any{"type": "string"}},
		"required":   []string{"path"},
	},
}

// probeResponseFormat checks that a target declaring response_format gets a bare,
// parseable {"findings":[...]} object back under it, and, for a tool-loop target,
// that the provider also accepts tools and response_format in one request — the
// pair the real tool loop sends on every turn. budget is the cap the marker probe
// ran at (0 = uncapped). It never changes the marker probe's verdict; a mismatch is
// a warning, returned as ResponseFormatNotHonored with every failed probe's detail.
// A probe that reached no verdict yields ResponseFormatUnverified, unless another
// probe did fail. short is the plain probe's floor verdict (see replyFloor).
//
// A pass is strong evidence, not proof: a model that returns a bare object without
// JSON mode looks the same as one under it. What the probe does catch is a provider
// that rejects the field, or ignores it and lets the model drift into a fence or prose.
func probeResponseFormat(ctx context.Context, c Completer, tgt Target, opts Options, budget int) (outcome, detail, short string) {
	calls := [][]llmclient.ToolDef{nil}
	if tgt.Tools {
		calls = append(calls, []llmclient.ToolDef{probeToolDef})
	}
	byOutcome := map[string][]string{}
	for _, toolDefs := range calls {
		o, d, s := responseFormatCall(ctx, c, tgt, opts, budget, toolDefs)
		byOutcome[o] = append(byOutcome[o], d)
		if s != "" {
			short = s
		}
	}
	for _, o := range []string{ResponseFormatNotHonored, ResponseFormatUnverified} {
		if details := byOutcome[o]; len(details) > 0 {
			return o, strings.Join(details, "; "), short
		}
	}
	// An honored pass can still carry a note (the combined probe's "accepted;
	// shape not observed"), and --json consumers read it from this field.
	var honoredNotes []string
	for _, detail := range byOutcome[ResponseFormatHonored] {
		if detail != "" {
			honoredNotes = append(honoredNotes, detail)
		}
	}
	return ResponseFormatHonored, strings.Join(honoredNotes, "; "), short
}

// responseFormatCall places one response_format probe and returns its outcome and,
// unless honored, the reason, plus the plain probe's floor verdict (replyFloor).
// With toolDefs it is the combined probe, which also passes on a tool call and so
// is never held to the floor.
func responseFormatCall(ctx context.Context, c Completer, tgt Target, opts Options, budget int, toolDefs []llmclient.ToolDef) (string, string, string) {
	declared := "response_format: " + tgt.ResponseFormat
	if len(toolDefs) > 0 {
		declared = "tools: true with " + declared
	}
	// A provider can reject the COMBINATION (preserved thinking plus JSON mode
	// or tools), not response_format alone — name the whole request so the
	// not-honored/unverified details are attributable (TD internal/doctor/run.go:801).
	if tgt.declaresThinking() {
		declared += " with " + thinkingDeclaration(tgt)
	}
	callCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	var maxTokens *int
	if budget > 0 {
		v := budget
		maxTokens = &v
	}
	prompt := responseFormatPrompt
	resp, err := c.Chat(callCtx, llmclient.Invocation{
		BaseURL:          tgt.BaseURL,
		APIKeyEnv:        tgt.APIKeyEnv,
		Model:            tgt.Model,
		MaxTokens:        maxTokens,
		ResponseFormat:   tgt.ResponseFormat,
		Thinking:         tgt.Thinking,
		ThinkingLevel:    tgt.ThinkingLevel,
		ThinkingStyle:    tgt.ThinkingStyle,
		PreserveThinking: tgt.PreserveThinking,
	}, []llmclient.Message{{Role: "user", Content: &prompt}}, toolDefs)
	if err != nil {
		// Only a client-side refusal is a verdict on the declaration. The endpoint
		// just answered the marker probe, so a 4xx here points at what this call
		// added; a 429, a 408 (the provider timed out — the same no-verdict class as
		// the client-side deadline below), a 5xx, or a transport error points at
		// nothing.
		var se *llmclient.HTTPStatusError
		if errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != 429 && se.Status != 408 {
			return ResponseFormatNotHonored, fmt.Sprintf("the provider rejected %s (HTTP %d): %s", declared, se.Status, scrubCredentials(se.Snippet, tgt)), ""
		}
		if se != nil {
			return ResponseFormatUnverified, fmt.Sprintf("the %s probe got HTTP %d, so no verdict was reached: %s", declared, se.Status, scrubCredentials(se.Snippet, tgt)), ""
		}
		return ResponseFormatUnverified, fmt.Sprintf("the %s probe reached no verdict: %s", declared, scrubCredentials(bounded(err.Error()), tgt)), ""
	}
	// Completer is an exported interface: an implementation may return (nil, nil).
	// Reading resp below would panic inside a Run goroutine and kill the whole
	// self-test, violating Run's report-is-always-complete contract.
	if resp == nil {
		return ResponseFormatUnverified, fmt.Sprintf("the %s probe got no response back, so no verdict was reached", declared), ""
	}
	if len(toolDefs) > 0 && len(resp.Message.ToolCalls) > 0 {
		// A tool call proves the provider ACCEPTED tools beside response_format; it
		// does not observe the model's text shape. A provider that silently drops
		// response_format whenever tools are present would otherwise get a clean
		// pass, contrary to the "ignored field must warn" risk rule — so the pass
		// says what it actually saw, and --json can tell accepted from observed.
		return ResponseFormatHonored, "accepted; shape not observed (the combined probe passed on a tool call)", ""
	}
	// A reply cut off at the budget is invalid or empty JSON whatever the provider did
	// with the field — and a thinking model can spend the whole budget before answering.
	// Calling that not_honored would drop a model that honors it. With no budget
	// applied the provider's own default limit did the cutting, so the remedy cannot
	// name a cap the run never set.
	if resp.Truncated {
		// The remedy text is cutOff's, so the response_format and thinking arms
		// share one source and cannot drift the next time the wording changes.
		return ResponseFormatUnverified, fmt.Sprintf("the %s probe reply was %s, so no verdict was reached", declared, cutOff(budget)), ""
	}
	content := ""
	if resp.Message.Content != nil {
		content = *resp.Message.Content
	}
	// JSON mode guarantees one bare object. The parser alone is not enough: it also
	// reads a fenced block or prose around the value, which is exactly what a model
	// produces when the provider drops response_format.
	//
	// Read the same operand the review lane reads: it parses the reply with a leading
	// think block stripped off (fanout.Result.parseFindings), so a JSON-mode reply
	// that OPENS with such a block is a clean review to the lane this probe
	// pre-flights. Checking the raw content called that declaration broken, a false
	// misdiagnosis on exactly the thinking-inline endpoints doctor exists to check
	// (TD internal/doctor/run.go:958).
	answer, _ := llmclient.SplitThink(content)
	s := strings.TrimSpace(answer)
	// The floor is read before the shape: a near-empty reply is the stronger
	// signal, and it fails the row whatever response_format concludes.
	var short string
	if len(toolDefs) == 0 {
		short = replyFloor(tgt.Model, resp.Usage)
	}
	if s == "" || s[0] != '{' || !json.Valid([]byte(s)) {
		if len(toolDefs) > 0 {
			return ResponseFormatNotHonored, "declared " + declared + ", but the reply was neither a tool call nor a bare JSON object; the provider likely ignored response_format", short
		}
		return ResponseFormatNotHonored, "declared " + declared + ", but the reply was not a bare JSON object; the provider likely ignored response_format", short
	}
	// JSON mode held here; what failed is the shape of the object the model chose.
	if !stream.IsNoFindings(s) && len(stream.ParseModelOutput([]byte(s))) == 0 {
		return ResponseFormatNotHonored, "declared " + declared + `, and the reply was a bare JSON object, but the review parser read no findings from it (wrong keys or severity values); the model may not follow the {"findings":[...]} contract`, short
	}
	return ResponseFormatHonored, "", short
}

// replyFloor returns the short_reply hint when the review-shaped probe's reply is
// under SmokeTokenFloor, naming the model; "" when it met the floor or no count was
// reported. The count is the provider's completion_tokens less any reported
// reasoning tokens, since thinking is not the review. A provider that reports no
// usage gets no verdict: a byte estimate would be a guess the operator cannot check
// against the endpoint's own numbers.
func replyFloor(model string, usage llmclient.UsageData) string {
	if usage.CompletionTokens <= 0 {
		return ""
	}
	n := usage.CompletionTokens
	if usage.ReasoningTokensReported {
		n = max(n-usage.ReasoningTokens, 0)
	}
	if n >= SmokeTokenFloor {
		return ""
	}
	return fmt.Sprintf("model %s answered the review-shaped probe in %d tokens, under the %d-token floor; "+
		"a near-empty review usually means a chat-template or stop-token fault, so fix the model's "+
		"template and stop tokens before scoring it", model, n, SmokeTokenFloor)
}

// declaresThinking reports that the target's agents declared thinking or
// thinking_level. resolve.go sets the fields only then, since a style alone
// changes no request. It delegates to registry.ThinkingDeclared so the
// declared-ness rule keeps one definition (TD internal/registry/config.go:261);
// TestTarget_DeclaresThinkingMatchesRegistryPredicate pins the equivalence.
func (t Target) declaresThinking() bool {
	return registry.ThinkingDeclared(t.Thinking, t.ThinkingLevel)
}

// thinkingDeclaration names the declaration in a verdict detail, e.g.
// "thinking: off (qwen)" or "thinking_level: low (reasoning_effort)", plus
// ", preserve_thinking: on" when the target sends that flag too.
func thinkingDeclaration(t Target) string {
	d := "thinking_level: " + t.ThinkingLevel + " (" + t.ThinkingStyle + ")"
	if t.Thinking != "" {
		d = "thinking: " + t.Thinking + " (" + t.ThinkingStyle + ")"
	}
	if t.PreserveThinking != "" {
		d += ", preserve_thinking: " + t.PreserveThinking
	}
	return d
}

// thinkingDeclaredForm names the target's declared polarity the way the
// registry spells it: "off", the declared level (a level implies on), or "on".
// "" when the target declares no thinking or no verdict was reached, so the
// field stays omitted exactly when ThinkingStatus is (TD cli/doctor.go:255).
func thinkingDeclaredForm(t Target, status string) string {
	if status == "" || !t.declaresThinking() {
		return ""
	}
	if t.Thinking == registry.ThinkingOff {
		return registry.ThinkingOff
	}
	if t.ThinkingLevel != "" {
		return t.ThinkingLevel
	}
	return registry.ThinkingOn
}

// thinkingPreserveForm returns the target's declared preserve_thinking value
// when a verdict was reached, "" otherwise — mirroring thinkingDeclaredForm's
// omission rule so the field is present exactly when the verdict can name the
// flag as a culprit.
func thinkingPreserveForm(t Target, status string) string {
	if status == "" || !t.declaresThinking() {
		return ""
	}
	return t.PreserveThinking
}

// reasoningSignal describes the reasoning a reply carried, or "" when it carried
// none. Any signal alone counts: some upstreams never report reasoning_tokens,
// and a Qwen-family upstream can put its thinking inline as <think> in the
// content while a proxy still reports 0 reasoning tokens.
func reasoningSignal(comp llmclient.Completion) string {
	var parts []string
	if comp.Usage.ReasoningTokens > 0 {
		parts = append(parts, fmt.Sprintf("%d reasoning tokens", comp.Usage.ReasoningTokens))
	}
	if strings.TrimSpace(comp.Reasoning) != "" {
		parts = append(parts, fmt.Sprintf("reasoning content (%d bytes)", len(comp.Reasoning)))
	}
	if inlineThinking(comp.Content) {
		parts = append(parts, "inline <think> reasoning in the content")
	}
	return strings.Join(parts, " and ")
}

// inlineThinking reports non-blank reasoning text in the content. It is a thin
// wrapper over llmclient.HasThinkMarkup, which owns every tag rule; see its doc
// comment. Doctor keeps no tag matching of its own.
//
// HasThinkMarkup and llmclient.SplitThink share the tag LITERALS but not the tag
// RULES, so the probe and the review lane can disagree about what a think block
// LOOKS LIKE, not merely about what to do with one. The live disagreement is the
// bare closer: a lone </think> with text before it is markup to the detector
// (position-blind — HasThinkMarkup) and no tag at all to the strip, which is
// leading-only and leaves it in place (SplitThink). That rule difference is what
// flipped this probe's verdict when doctor adopted the detector; it is pinned by
// TestInlineThinkingDivergesFromTheStripOnABareCloser, so narrowing either side is
// a deliberate change with a failing test.
//
// The two BEHAVIOURAL divergences the same sprint opened are closed, each by
// reading the operand the review lane reads: responseFormatCall strips a leading
// block before its bare-object check (TD internal/doctor/run.go:958) and classify
// now checks the marker against the stripped answer (TD internal/doctor/run.go:737).
// A reply the review lane parses as clean is no longer a probe failure here.
//
// It reads the DETECTOR, not llmclient.SplitThink's leading-only strip: this
// prompt provably contains no tag, so a block after the marker is not the model
// quoting one — it is the runaway thinker the verdict exists to name.
func inlineThinking(content string) bool {
	return llmclient.HasThinkMarkup(content)
}

// probeThinking classifies whether the provider honored the target's thinking
// declaration, from the declared marker call's result (comp, err) and, when that
// reply is silent, one control call. budget is the cap the marker call ran at
// (0 = uncapped). The verdict never changes the endpoint status or the exit code.
//
// A reasoning signal on the declared call decides alone, even on a cut-off reply:
// a model that kept thinking under thinking: off and ran out of budget is exactly
// the failure this exists to name. Silence decides only once the provider is
// shown to report reasoning at all — by a reported reasoning-token count of zero,
// or by a signal on the control call, which is the same prompt without the
// declaration. Silence on both stays unverified, never honored: a provider that
// cannot report reasoning looks the same as one that did not reason.
//
// For thinking: on or a level, a signal shows only that thinking is on; it does
// not prove the provider applied the declared level. Under a level, silence is
// judged only against the control call (see leveled below).
func probeThinking(ctx context.Context, c Completer, tgt Target, opts Options, budget int, comp llmclient.Completion, err error) (string, string) {
	off := tgt.Thinking == registry.ThinkingOff
	declared := thinkingDeclaration(tgt)
	if err != nil {
		// A genuine 4xx is the provider rejecting the request, and the marker call is
		// the only one carrying the declaration. If the same prompt without it
		// succeeds, the declaration is what was rejected — that repeats on every run,
		// so it is not_honored, not a retryable no-verdict.
		var se *llmclient.HTTPStatusError
		// Unless --max-tokens sits at or below an anthropic budget: then the flag,
		// not the declaration, is the likely cause, and the endpoint hint says so.
		if errors.As(err, &se) && rejectsDeclaration(se.Status) && flagCapBelowAnthropicBudget(tgt, opts, budget) == 0 {
			if _, cerr := thinkingControlCall(ctx, c, tgt, opts, budget); cerr == nil {
				return ThinkingNotHonored, fmt.Sprintf("the provider rejected %s with HTTP %d (%s), but accepted the same prompt without the declaration", declared, se.Status, scrubCredentials(se.Snippet, tgt))
			}
		}
		detail := noVerdict("the thinking probe", err, tgt)
		if comp.Truncated {
			// An empty reply cut off at the cap is what a model thinking past the
			// budget looks like; the remedy must survive the error.
			detail += "; the reply was " + cutOff(budget)
		}
		return ThinkingUnverified, detail
	}
	if sig := reasoningSignal(comp); sig != "" {
		status, detail := ThinkingHonored, ""
		if off {
			status, detail = ThinkingNotHonored, "declared "+declared+", but the reply still carried "+sig
		} else if tgt.ThinkingLevel != "" {
			detail = "reasoning observed; the probe does not verify thinking_level " + tgt.ThinkingLevel
		}
		// TD-012: the probe is single-turn — honored only proves the flag was
		// accepted, never that reasoning was actually preserved.
		if tgt.PreserveThinking != "" {
			if detail == "" {
				detail = "the probe does not verify preserve_thinking (single-turn)"
			} else {
				detail += "; the probe does not verify preserve_thinking (single-turn)"
			}
		}
		if comp.Truncated {
			detail = strings.TrimPrefix(detail+"; the reply was also "+cutOff(budget), "; ")
		}
		return status, detail
	}
	if comp.Truncated {
		return ThinkingUnverified, "the thinking probe reply was " + cutOff(budget) + " before a reasoning signal showed, so no verdict was reached"
	}
	// A level legitimately lowers reasoning, and the short marker prompt can need
	// none, so silence under a level is no failure. Only reasoning on the control
	// call says anything: the declaration changed the reply, so it was honored.
	// A reported 0 is not enough here, since the level may have caused it.
	leveled := !off && tgt.ThinkingLevel != ""
	evidence := "a reasoning-token count of 0"
	if !comp.Usage.ReasoningTokensReported || leveled {
		ctrl, cerr := thinkingControlCall(ctx, c, tgt, opts, budget)
		if cerr != nil {
			return ThinkingUnverified, noVerdict("the thinking control probe (the same prompt without the declaration)", cerr, tgt)
		}
		sig := reasoningSignal(ctrl)
		if sig == "" && ctrl.Truncated {
			// A cut-off control reply reporting 0 stopped early; it proves nothing.
			return ThinkingUnverified, "no reasoning signal under " + declared + ", and the control probe without the declaration was " + cutOff(budget) + " before a reasoning signal showed, so no verdict was reached"
		}
		if sig == "" && !ctrl.Usage.ReasoningTokensReported {
			return ThinkingUnverified, "no reasoning signal under " + declared + ", and none from a control probe without the declaration either (no reasoning tokens, no reasoning content), so the provider may not report reasoning at all"
		}
		if leveled {
			if sig == "" {
				return ThinkingUnverified, "no reasoning signal under " + declared + ", and none from a control probe without the declaration either, so the probe cannot tell whether the level took effect"
			}
			return ThinkingHonored, "the declaration changed the reply: no reasoning under " + declared + ", " + sig + " without it; the probe does not verify thinking_level " + tgt.ThinkingLevel + " itself"
		}
		if sig == "" {
			sig = "a reasoning-token count of 0"
		}
		evidence = sig + " on a control probe without the declaration"
	}
	if off {
		return ThinkingHonored, "no reasoning signal under " + declared + "; the provider does report reasoning (" + evidence + ")"
	}
	return ThinkingNotHonored, "declared " + declared + ", but the reply carried no reasoning signal, and the provider does report reasoning (" + evidence + ")"
}

// rejectsDeclaration reports that a declared-call status can be the provider
// refusing the request itself: a 4xx other than auth (401/403), not-found (404),
// and the transient 408/429. Those never reach probeThinking or stay unverified.
func rejectsDeclaration(status int) bool {
	switch status {
	case 401, 403, 404, 408, 429:
		return false
	}
	return status >= 400 && status < 500
}

// flagCapBelowAnthropicBudget returns the anthropic thinking budget when an
// explicit --max-tokens is at or below it (Anthropic rejects budget_tokens >=
// max_tokens), else 0. Load time rejects a declared max_tokens that low, so only
// the flag can cause it.
func flagCapBelowAnthropicBudget(tgt Target, opts Options, budget int) int {
	if !opts.MaxTokensSet || budget <= 0 || tgt.ThinkingStyle != registry.ThinkingStyleAnthropic {
		return 0
	}
	if tb := registry.ThinkingBudgetTokens(tgt.Thinking, tgt.ThinkingLevel, tgt.ThinkingStyle); tb >= budget {
		return tb
	}
	return 0
}

// thinkingControlCall places the control call: the marker probe minus the thinking
// declaration, so a signal here shows the provider reports reasoning.
//
// Deadline bound (TD-019): the marker, response_format, and control calls each
// apply opts.Timeout independently, so a target that hangs to its deadline can
// hold its concurrency slot for roughly three timeouts. Sharing one deadline
// across a target's calls would change probe signatures, so the per-call bound
// is documented here rather than restructured; the control call's deadline is
// pinned by TestThinkingControlCallCarriesTheRunDeadline.
func thinkingControlCall(ctx context.Context, c Completer, tgt Target, opts Options, budget int) (llmclient.Completion, error) {
	callCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	var maxTokens *int
	if budget > 0 {
		v := budget
		maxTokens = &v
	}
	return c.CompleteWithMeta(callCtx, llmclient.Invocation{
		BaseURL:   tgt.BaseURL,
		APIKeyEnv: tgt.APIKeyEnv,
		Model:     tgt.Model,
		MaxTokens: maxTokens,
		Prompt:    Prompt(opts.Nonce),
	})
}

// cutOff names where a truncated thinking reply stopped and the remedy.
func cutOff(budget int) string {
	if budget <= 0 {
		return "cut off at the provider's default output limit (declare a higher max_tokens or pass --max-tokens)"
	}
	return fmt.Sprintf("cut off at the output cap (%d tokens) (raise this agent's max_tokens or pass --max-tokens)", budget)
}

// noVerdict is the detail for a thinking call that failed, scrubbed of credentials.
func noVerdict(what string, err error, tgt Target) string {
	var se *llmclient.HTTPStatusError
	if errors.As(err, &se) {
		return fmt.Sprintf("%s got HTTP %d, so no verdict was reached: %s", what, se.Status, scrubCredentials(se.Snippet, tgt))
	}
	// Scrub before bounding, so a key straddling the bound leaves no prefix.
	return what + " reached no verdict: " + bounded(scrubCredentials(err.Error(), tgt))
}

// scrubCredentials enforces credential exclusion on a detail string surfaced in
// the report or JSON output, rather than relying on upstream redaction. It removes
// the target's API key value and any base_url userinfo (username/password embedded
// in a misconfigured proxy URL). Applied to every error detail — both the
// HTTPStatusError snippet and the transport-error path — so the two paths cannot
// drift in what they exclude.
func scrubCredentials(detail string, tgt Target) string {
	if key := os.Getenv(tgt.APIKeyEnv); key != "" {
		detail = strings.ReplaceAll(detail, key, "[redacted]")
	}
	if u, uerr := url.Parse(tgt.BaseURL); uerr == nil && u.User != nil {
		if pass, ok := u.User.Password(); ok && pass != "" {
			detail = strings.ReplaceAll(detail, pass, "[redacted]")
		}
		if usr := u.User.Username(); usr != "" {
			detail = strings.ReplaceAll(detail, usr, "[redacted]")
		}
	}
	return detail
}

// bounded clamps a detail string to maxDetailBytes on a rune boundary so
// multi-byte UTF-8 sequences are never split, producing invalid output.
func bounded(s string) string { return clampRunes(s, maxDetailBytes) }

// clampRunes truncates s to at most max bytes, walking back to the last valid
// rune boundary. Shared by the probe's detail bound and the table renderer's
// tighter per-row bound so the two cannot drift in how they cut UTF-8.
func clampRunes(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	s = s[:limit]
	// Walk back to the last valid rune boundary (at most utf8.UTFMax-1 steps).
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
