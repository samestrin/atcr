package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	reclib "github.com/samestrin/atcr/reconcile"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samestrin/atcr/internal/atomicwrite"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/llmclient"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/repro"
	"github.com/samestrin/atcr/internal/sandbox"
	"github.com/samestrin/atcr/internal/tools"
)

// thoroughVotes is the skeptic count --thorough forces, overriding the registry
// verify.votes default: three skeptics with the strict-majority rule
// aggregateVerdicts applies (Epic 3.0 / AC 04-01 Scenario 3).
const thoroughVotes = 3

// logPipelineWarning emits a pipeline-level warning (prior load failures, key
// mismatches) through the context logger, so verify-stage diagnostics share the
// single internal/log sink and honor LOG_LEVEL/--log-format instead of writing
// raw to os.Stderr. The class goes to Warn (visible at the default level); the
// detail can carry path-bearing context (e.g. a finding's File:Line) and is held
// to Debug so it does not leak at the default level — mirroring logSkepticFailure's
// path-at-debug discipline. Newlines in detail are flattened so a crafted value
// cannot forge an extra log line.
func logPipelineWarning(logger *slog.Logger, class, detail string) {
	logger.Warn("pipeline warning", "class", class)
	logPipelineDetail(logger, class, detail)
}

// logPipelineDetail emits only the Debug half of the pipeline record, for classes
// that must stay traceable without warning on every occurrence — a per-finding
// class at Warn level drowns the run output and trains the reader to ignore it.
// It applies the same newline flattening as logPipelineWarning, so a class cannot
// forge an extra log line by taking the quieter path.
func logPipelineDetail(logger *slog.Logger, class, detail string) {
	logger.Debug("pipeline warning detail", "class", class, "detail", strings.ReplaceAll(detail, "\n", " "))
}

// Options are the verify-stage run controls, set from CLI flags or MCP args.
// MinSeverity is the floor below which a finding keeps its v1 confidence and is
// never sent to a skeptic; "" means "use the registry default" (MEDIUM). Fresh
// re-verifies findings that already carry a verdict; Thorough raises the vote
// count to three with majority rule.
type Options struct {
	Fresh       bool
	Thorough    bool
	MinSeverity string
	// SharedTimeoutSecs is the resolved shared verify timeout (Settings.TimeoutSecs)
	// the fix-generation phase applies as a per-call executor deadline when the
	// executor sets no fix_timeout of its own. Zero falls back to the 600s default
	// inside ExecutorConfig.EffectiveExecutorTimeoutSecs, so a caller that cannot
	// resolve Settings (e.g. the MCP path) still gets a bounded executor call.
	SharedTimeoutSecs int

	// Execution reproduction (Epic 11.0). When ExecBackend is non-nil, skeptics
	// are offered the run_tests/run_script tools (wired into the dispatcher) and
	// can prove a finding by reproducing it in the sandbox. nil keeps the
	// read-only contract (the default). Resolved by ResolveExecBackend behind the
	// `--exec` gate; the pipeline never enables execution implicitly.
	ExecBackend sandbox.Backend
	ExecTestCmd []string
	ExecTimeout time.Duration

	// Redactor scrubs configured secrets (and relativizes repo paths) from a
	// reproduced run's captured output before it is persisted onto a finding's
	// evidence_exec block. Exec evidence reaches findings.json as data, not a log
	// line, so it bypasses the log sink's redactor (Epic 4.9) and must be scrubbed
	// here. nil disables redaction (no review secrets / non-exec runs); the default.
	Redactor *log.Redactor
}

// Result is the verify-stage outcome the CLI and MCP render. VerdictCounts is
// the tally written to verification.json/summary.json; FindingsProcessed is the
// number of findings selected for live skeptic review this run — jobs with at least
// one eligible skeptic AND a live dispatcher at plan time (skipped/below-floor/
// no-eligible-skeptic findings are excluded); DurationMs is the wall-clock cost.
// SmellRetries is the number of diff-smell-gate retries the executor phase
// attempted — each doubles a finding's model spend, so a systematically rejected
// executor is visible rather than silent (TD: executor.go:395).
type Result struct {
	VerdictCounts     VerdictCounts
	FindingsProcessed int
	DurationMs        int
	SmellRetries      int
	// HarnessUnavailable counts the findings this run sent to a skeptic that
	// came back unverifiable because the tool harness could not be built, and
	// HarnessReason says why without the error detail (which can carry a path).
	// When it is non-zero every finding selected this run is unverifiable, so
	// the CLI fails the run instead of printing a normal summary (EST-5102).
	HarnessUnavailable int
	HarnessReason      string
}

// ErrNoManifestHead reports a review whose manifest records no head commit,
// so the skeptics' snapshot cannot be taken: a review made from a diff file, a
// baseline (--all/--scope) scan of a tree with uncommitted changes, or one made
// before baseline scans recorded HEAD.
var ErrNoManifestHead = errors.New("manifest has no head SHA")

// ErrNoReconciledFindings is returned when reviewDir has no reconciled
// findings.json — the caller renders the "run 'atcr reconcile' first" guidance.
// It wraps os.ErrNotExist so errors.Is keeps working for callers that probe it.
var ErrNoReconciledFindings = errors.New("no reconciled findings")

// Verify runs the adversarial verification stage over a review's reconciled
// findings: it selects an eligible skeptic per finding (different model than any
// crediting reviewer), drives each through the Epic 2.0 tool loop to try to
// refute the finding, aggregates the verdicts, recomputes confidence (confidence
// v2), and re-emits all four artifacts (verification.json, findings.json with
// verification blocks, manifest stages, summary verdictCounts).
//
// It is the single orchestrator shared by `atcr verify`, `atcr review --verify`,
// and the atcr_verify MCP tool, so all three produce identical artifacts for the
// same input (AC 04-03/04-04). repoRoot is the git repo the skeptics' read-only
// snapshot is taken from; reviewDir is the review whose reconciled/ tree is read
// and re-emitted.
//
// Failure isolation holds end to end: a skeptic that errors, times out, or trips
// a budget yields an "unverifiable" verdict, never a dropped finding or a failed
// run. The only errors returned are setup failures (missing reconciled findings,
// unreadable artifacts) before any verdict could be recorded.
//
// Findings are processed concurrently via a bounded worker pool
// (reg.Verify.MaxParallel, default 4). Each finding's skeptics run sequentially
// within their goroutine. The pool bounds peak provider concurrency for cost control.
func Verify(ctx context.Context, repoRoot, reviewDir string, reg *registry.Registry, opts Options) (Result, error) {
	// Production harness: a real chat client plus a read-only snapshot dispatcher
	// of repoRoot at the review's head SHA. Built lazily (only when a skeptic will
	// run) so a no-work or no-eligible-skeptic verify does no git/provider I/O.
	harness := func() (fanout.ChatCompleter, Dispatcher, func(), error) {
		disp, cleanup, err := buildDispatcher(repoRoot, reviewDir, opts.ExecBackend, opts.ExecTestCmd, opts.ExecTimeout)
		if err != nil {
			return nil, nil, nil, err
		}
		return hookobs.Wrap(ctx, llmclient.New()), disp, cleanup, nil
	}
	return runVerify(ctx, reviewDir, reg, opts, harness)
}

// secretGuardPolicy is the secret_guard policy the skeptic and executor prompts
// are sent under: the registry's own, redact (registry.DefaultSecretGuard) when
// it sets none. llmclient reads "" as off, so the default is resolved here rather
// than left to the client.
func secretGuardPolicy(reg *registry.Registry) string {
	if p := strings.TrimSpace(reg.SecretGuard); p != "" {
		return p
	}
	return registry.DefaultSecretGuard
}

// harnessFunc lazily builds the tool harness (chat completer + dispatcher) a
// skeptic needs. It is the seam that lets tests drive the verify pipeline with a
// scripted completer and a fake dispatcher instead of a real provider + git
// snapshot; production wires it to llmclient.New() + buildDispatcher in Verify.
type harnessFunc func() (fanout.ChatCompleter, Dispatcher, func(), error)

func runVerify(ctx context.Context, reviewDir string, reg *registry.Registry, opts Options, newHarness harnessFunc) (Result, error) {
	start := time.Now()
	guard := secretGuardPolicy(reg)

	// Stage/run identity for audit observers (Epic 35.0): skeptic and
	// fix-executor calls are attributed to this verify run rather than landing
	// unlabelled. RunID is outermost-wins, so a review that chained into
	// --verify keeps its own id and this basename applies only to a standalone
	// `atcr verify`.
	ctx = hookobs.WithCall(ctx, hookobs.Call{Stage: "verify", RunID: filepath.Base(reviewDir), ReviewDir: reviewDir})

	findings, err := reconcile.ReadReconciledFindings(reviewDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Result{}, fmt.Errorf("%w: %s", ErrNoReconciledFindings, reviewDir)
		}
		return Result{}, err
	}

	minSev := opts.MinSeverity
	if minSev == "" {
		minSev = reg.Verify.MinSeverity
	}
	if minSev == "" {
		minSev = registry.DefaultVerifyMinSeverity
	}
	votes := reg.Verify.Votes
	if votes <= 0 {
		votes = registry.DefaultVerifyVotes
	}
	if opts.Thorough {
		votes = thoroughVotes
	}

	// Plan the work first: which findings need a skeptic, and who is eligible.
	// Doing this before any provider/snapshot setup means a run with nothing to
	// verify (all skipped or below floor) does no I/O against git or a provider.
	type job struct {
		finding  reconcile.JSONFinding
		key      FindingKey
		skeptics []Skeptic
	}
	var jobs []job
	needTool := false
	for _, f := range findings {
		if !opts.Fresh && hasTrustedVerdict(f.Verification) {
			continue // skip-already-verified (AC 04-05); --fresh forces re-verification
		}
		if !meetsSeverityFloor(f.Severity, minSev) {
			continue // below floor: keep v1 confidence, no skeptic (cost control)
		}
		// scores is nil until T6 (Epic 9.0 Phase 5) wires scorecard.Aggregate()
		// here; nil is the documented "no score data" signal — language routing
		// still applies, with the matched partition ordered alphabetically.
		// Key convention when wired: keyed by skeptic registry name (reg.Agents key),
		// not reviewer name — a mismatch silently reverts every skeptic to zero score.
		sk := SelectEligibleSkeptics(reg, f, votes, nil)
		if len(sk) > 0 {
			needTool = true
		}
		jobs = append(jobs, job{finding: f, key: FindingKey{File: f.File, Line: f.Line, Problem: f.Problem}, skeptics: sk})
	}

	// Fix phase (Epic 7.0) also needs the snapshot, to read code context around a
	// finding. Build the harness when an executor is configured AND at least one
	// finding could qualify for a fix on severity alone (the confidence gate is
	// applied post-recompute in generateFixes). This runs over every finding —
	// including ones skipped for verification — so a verified-but-skipped finding
	// still gets a fix.
	//
	// anyFixEligible mirrors generateFixes' full eligibility (confidence, severity
	// floor, AND complexity/severity ceilings) so a registry with an executor but only
	// low-confidence or over-ceiling findings does not build a snapshot that yields zero
	// fixes. This branch runs only when no
	// skeptic needs the tool harness, so no finding here will be promoted to VERIFIED
	// by verification — current confidence is the final confidence for the gate.
	if reg.Executor != nil && !needTool && anyFixEligible(findings, reg.Executor) {
		needTool = true
	}

	// Build the tool harness (snapshot → jail → dispatcher) only when at least
	// one finding has an eligible skeptic. A snapshot failure is non-fatal: the
	// affected findings degrade to unverifiable rather than failing the run.
	var disp Dispatcher
	var cc fanout.ChatCompleter
	var harnessReason string
	if needTool {
		c, d, cleanup, herr := newHarness()
		if herr != nil {
			log.FromContext(ctx).Warn("tool harness unavailable; skeptics degrade to unverifiable")
			harnessReason = harnessUnavailableReason(herr)
		} else {
			cc = c
			disp = d
			if cleanup != nil {
				defer cleanup()
			}
		}
	}

	type jobResult struct {
		ver *reclib.Verification
		vr  VerificationResult
		ev  *reconcile.EvidenceExec
	}
	jobResults := make([]jobResult, len(jobs))

	maxPar := reg.Verify.MaxParallel
	if maxPar <= 0 {
		maxPar = 4
	}
	sem := make(chan struct{}, maxPar)
	var wg sync.WaitGroup
	for i, j := range jobs {
		// Bail promptly on cancellation: without this the pool keeps dispatching
		// every remaining skeptic job even after ctx is done (mirrors executor.go
		// and debate.go).
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, jb job) {
			defer wg.Done()
			defer func() { <-sem }()
			ver, vr, ev := verifyFinding(ctx, jb.finding, jb.skeptics, cc, disp, opts.ExecBackend != nil, guard)
			jobResults[idx] = jobResult{ver: ver, vr: vr, ev: ev}
		}(i, j)
	}
	wg.Wait()

	verdicts := make(map[FindingKey]*reclib.Verification, len(jobs))
	rich := make(map[FindingKey]VerificationResult, len(jobs))
	evidences := make(map[FindingKey]*reconcile.EvidenceExec, len(jobs))
	for i, j := range jobs {
		verdicts[j.key] = jobResults[i].ver
		rich[j.key] = jobResults[i].vr
		evidences[j.key] = jobResults[i].ev
	}

	// Apply the VERIFIED guard then mutate findings in-memory: update verdicts and
	// recompute confidence. Skipped and below-floor findings keep their existing
	// on-disk blocks because they are not in the verdicts map.
	if err := checkVERIFIEDGuard(findings, verdicts); err != nil {
		return Result{}, err
	}
	for i := range findings {
		key := FindingKey{File: findings[i].File, Line: findings[i].Line, Problem: findings[i].Problem}
		v, ok := verdicts[key]
		if !ok || v == nil {
			continue
		}
		findings[i].Verification = v
		findings[i].Confidence = confidenceV2(findings[i].Confidence, v.Verdict)
		// Repro write-back (Epic 11.0 SC-3/SC-4): when an --exec skeptic reproduced
		// this finding, stamp the execution evidence onto it so evidence_exec reaches
		// findings.json and the report's Reproduced badge. Stamp never downgrades the
		// verdict, so the confirmed verdict (and its skeptic) is preserved.
		if ev := evidences[key]; ev != nil {
			redactEvidence(ev, opts.Redactor)
			repro.Stamp(&findings[i], v.Verdict, ev)
		}
	}

	// Fix-generation phase (Epic 7.0): once confidence is final, ask the single
	// executor model for a minimal fix on every HIGH-or-better finding above the
	// fix severity floor, populating the FIX column before the artifacts are
	// serialized. A nil executor leaves findings untouched (no behavior change).
	// Gate client construction on the same confidence+severity eligibility scan the
	// snapshot pre-check uses: when no finding qualifies for a fix, neither the
	// snapshot harness nor the executor client is built (the scan here sees the final
	// post-verification confidence, so a finding promoted to VERIFIED still qualifies).
	smellRetries := 0
	if reg.Executor != nil && anyFixEligible(findings, reg.Executor) {
		// The fix executor generates patches that get applied to the repo, which
		// is a materially different action from a skeptic reading and judging;
		// a compliance record must be able to tell them apart.
		fixCtx := hookobs.WithCall(ctx, hookobs.Call{Stage: "autofix"})
		smellRetries = generateFixes(fixCtx, findings, reg.Executor, reg, newExecutorClient(fixCtx), cc, disp, opts.SharedTimeoutSecs)
	}

	// Build the complete verification.json from in-memory findings (no disk
	// round-trip) so a no-op re-run reproduces the same snapshot rather than an
	// empty file: every finding that carries a verdict is recorded, using this
	// run's rich record when available and, for a finding skipped this run,
	// rebuilding from the on-disk findings.json block enriched with the prior
	// run's audit metadata (TD-007: a verdict whose key matched no finding is
	// surfaced below rather than silently dropped).
	// Load the prior verification.json LAZILY: only when at least one finding is
	// skipped this run (already verified, no --fresh). A skipped finding carries
	// its rich audit metadata (Model/DurationMs/TrippedBudgets) forward from the
	// prior instead of being re-synthesized as a lossy compact record — the
	// findings.json block lacks those fields (AC4). A missing or unreadable prior
	// degrades to no carry-forward rather than failing the run. Loading eagerly
	// caused a spurious stderr warning when the prior was corrupt but no finding
	// was skipped (the prior data was never consulted).
	var priorByKey map[FindingKey]VerificationResult
	var priorLoaded, priorLoadFailed bool
	// loadPrior builds an in-memory map from verification.json. A streaming decoder
	// is not warranted at current scale: one record per finding, < 1 MB for any
	// realistic review run (10–500 findings). The closure is lazy — only fires when
	// at least one finding is skipped — so the memory cost is deferred and bounded.
	loadPrior := func() map[FindingKey]VerificationResult {
		if priorLoaded {
			return priorByKey
		}
		priorLoaded = true
		prior, perr := ReadVerificationResults(reviewDir)
		if perr != nil {
			priorLoadFailed = true
			logPipelineWarning(log.FromContext(ctx), "prior_unreadable", fmt.Sprintf("skip-path metadata not carried forward: %v", perr))
			return nil
		}
		priorByKey = make(map[FindingKey]VerificationResult, len(prior))
		for _, r := range prior {
			priorByKey[FindingKey{File: r.File, Line: r.Line, Problem: r.Problem}] = r
		}
		return priorByKey
	}

	matched := make(map[FindingKey]bool, len(rich))
	results := make([]VerificationResult, 0, len(findings))
	for _, f := range findings {
		if f.Verification == nil {
			continue
		}
		key := FindingKey{File: f.File, Line: f.Line, Problem: f.Problem}
		if r, ok := rich[key]; ok {
			matched[key] = true
			results = append(results, r)
			continue
		}
		// Skipped this run: keep the authoritative verdict/skeptic/reasoning from the
		// findings.json block (AC4).
		rec := VerificationResult{
			File: f.File, Line: f.Line, Problem: f.Problem,
			Verdict:   f.Verification.Verdict,
			Skeptic:   f.Verification.Skeptic,
			Reasoning: f.Verification.Notes,
		}
		// Carry Model/DurationMs/TrippedBudgets forward from the prior
		// verification.json — but only when the prior verdict still matches the
		// current block. A stale or hand-edited prior with a different verdict must
		// not lend its audit metadata to a now-different outcome (zero values left
		// if no prior, or a mismatched one, exists). The EqualFold comparison is
		// intentional: parseVerdict normalizes verdicts to lowercase on write, so
		// EqualFold is harmless for the normal path and protective for hand-edited
		// verification.json files where a human might write "Confirmed" or "CONFIRMED".
		//
		// This carry-forward is PARTIAL by design, and that desyncs it from the
		// truncated flag on the findings.json block, which always survives: a
		// re-verify over a review whose verification.json was missing, corrupt or
		// verdict-shifted rebuilds this record with no budgets at all, while the
		// block still says the verdict was answered from a shortened read.
		//
		// That IS a score decision. internal/scorecard excludes a truncated verdict
		// from the reviewer's durable survived_skeptic_rate and keys the exclusion on
		// trippedBudgets HERE, not on findings.json's flag — deliberately, because
		// RunReconcile strips every verification block before the scorecard is
		// emitted, so keying on findings.json would read an artifact that is empty by
		// then (internal/scorecard/scorecard.go:543-551). A dropped entry therefore
		// republishes a partial-read confirm as a clean one and credits it to the
		// reviewer permanently.
		//
		// The reject arms below re-derive the entry from the block's own flag rather
		// than carrying the prior's list, which describes the run they just rejected.
		// max_turns and timeout trips are not recoverable that way and are genuinely
		// lost on those arms; neither reaches the ratio, which reads only
		// tool_budget_bytes.
		pk := loadPrior()
		var prior VerificationResult
		var hadPrior bool
		if pk != nil {
			prior, hadPrior = pk[key]
		}
		// Distinguish "no attribution existed" from "an attribution was rejected".
		// Both leave Model empty, and until this marker they were the same bytes on
		// disk — see the three-cause note on VerificationResult. Only the reject arms
		// stamp a reason; a first-ever verify and the carry-forward path leave it
		// unset, and so does the debate arm below, whose marker is DebateJudge.
		// carried is the single decision the rest of this block reads: the switch's
		// default arm IS the carry-forward case, so naming it here keeps the reason
		// stamped, the caveat re-derived, and the metadata carried from ever
		// disagreeing about which arm this record took.
		carried := false
		switch {
		case priorLoadFailed:
			rec.ModelWithheldReason = withheldPriorUnreadable
		case !hadPrior:
			// Nothing to carry and nothing withheld.
		case !strings.EqualFold(strings.TrimSpace(prior.Verdict), strings.TrimSpace(f.Verification.Verdict)):
			rec.ModelWithheldReason = withheldVerdictShifted
		default:
			carried = true
		}
		// The re-derivation itself runs AFTER the carry block below, on every arm — see
		// the comment there. Scoping it to `!carried` made it forward-only: it repaired
		// the record the next time a prior was rejected and could never repair one
		// already on disk.
		if carried {
			// Verdict equality alone is no longer sufficient evidence that the prior
			// describes the SAME run. internal/debate writes a judge's verdict into
			// verification.json (syncVerificationTruncation), which makes the two
			// artifacts agree by construction on an overturn — the guard above then
			// matches on precisely the records whose Model/DurationMs belong to the
			// skeptic run the judge REPLACED, and re-applies that mis-attribution on
			// every re-verify. DebateJudge is what the rewrite does not equalise: it
			// is empty on every record the verify stage alone produced.
			if prior.DebateJudge == "" {
				rec.Model = prior.Model
				rec.DurationMs = prior.DurationMs
				// The reason travels with the values it explains. A marker stamped on
				// one run is read back by the NEXT one against a prior whose verdict now
				// matches by construction — this branch — so without carrying it the
				// marker lasts exactly one generation and the record decays to bytes
				// indistinguishable from "no skeptic ran".
				//
				// The `prior.Model == ""` guard ENFORCES the precondition rather than
				// assuming it: in-tree only the two reject arms originate a reason and
				// both leave Model empty, but a hand-edited or foreign verification.json
				// can carry both. Copying there propagates a record that names a model
				// AND claims its attribution was withheld — two incompatible statements
				// about one field, on the artifact the audit trail is read from — and
				// re-propagates it on every later run, because the verdicts now match by
				// construction and this branch is the one that fires. Dropping it is what
				// the pre-carry code did implicitly (the record was rebuilt from the
				// findings.json block and the reason was never re-derived), and it is the
				// safe direction: the model is evidence, the reason contradicts it.
				if prior.Model == "" {
					rec.ModelWithheldReason = prior.ModelWithheldReason
				}
			}
			// TrippedBudgets is exempt from that split: it records what the run cost,
			// not who produced the verdict, and debate's rewrite already corrected the
			// one entry a ruling invalidates. Dropping it here would lose the max_turns
			// and timeout trips that rewrite deliberately preserved.
			rec.TrippedBudgets = prior.TrippedBudgets
			// Keys the record type does not model travel with TrippedBudgets, for the same
			// reason: they belong to the run the prior recorded, not to whoever produced
			// the verdict. This record is rebuilt from the findings.json block on every
			// re-verify, so without carrying them the codec's catch-all preserves nothing
			// on the only path that actually re-emits the file.
			rec.Extra = prior.Extra
			// The judge attribution DOES describe the standing verdict, so it survives
			// the re-verify rather than being silently dropped along with the metadata
			// it exists to disclaim.
			rec.DebateJudge = prior.DebateJudge
			rec.DebateReasoning = prior.DebateReasoning
		}
		// Re-derive the truncation caveat from the block's own flag on EVERY arm,
		// including the carry arm, so the record SELF-HEALS.
		//
		// The flag describes THIS verdict and always survives; the carried list does not
		// have to. A record holding an empty list beside a truncated block is a stable
		// state, not a transient one: the two verdicts then agree by construction on
		// every later run, so the skip path takes the carry arm, copies the empty list
		// forward, and the record can never recover. internal/scorecard reads
		// truncatedRead([]) as false and credits a partial-read confirm to the
		// reviewer's durable survived_skeptic_rate, permanently. Every artifact written
		// before the caveat existed — and one from a partly-completed publish, where
		// findings.json is renamed first — holds exactly that shape.
		//
		// It APPENDS rather than replaces: max_turns and timeout trips are recorded
		// nowhere else (the flag covers only the byte budget), so overwriting the
		// carried list would drop them on every re-verify. The membership check keeps it
		// idempotent across repeated re-verifies of the same record.
		//
		// It is one-directional on purpose. An untruncated block does NOT strip a
		// carried tool_budget_bytes entry: the flag is evidence that this verdict was
		// answered from a shortened read, not evidence that it was not, and a prior's
		// entry may record a trip the block never modelled.
		if f.Verification.Truncated && !slices.Contains(rec.TrippedBudgets, budgetToolBytes) {
			rec.TrippedBudgets = append(rec.TrippedBudgets, budgetToolBytes)
		}
		// Coerce nil TrippedBudgets to empty slice to avoid null in JSON output.
		if rec.TrippedBudgets == nil {
			rec.TrippedBudgets = []string{}
		}
		results = append(results, rec)
	}
	// TD-007: a verdict computed this run whose key matched no re-emitted finding
	// indicates a key-construction mismatch; surface it on stderr rather than
	// dropping it silently. Keys are built from the same findings slice, so this
	// should never fire — but a future merge-text change would make it visible.
	for key := range rich {
		if !matched[key] {
			logPipelineWarning(log.FromContext(ctx), "orphan_verdict", fmt.Sprintf("%s:%d matched no finding (dropped)", key.File, key.Line))
		}
	}

	// Compute all 4 artifact byte-slices then flush in a single atomic group to
	// minimise the partial-write window (atomicwrite.WriteGroup stages every file
	// to a temp before the first rename, then renames them in sequence).
	counts := CountVerdicts(results)

	findingsPath, findingsData, err := computeFindingsBytes(findings, reviewDir)
	if err != nil {
		return Result{}, err
	}
	verPath, verData, err := computeVerificationBytes(reviewDir, results, counts)
	if err != nil {
		return Result{}, err
	}
	mfPath, mfData, mfNoOp, err := computeManifestStageBytes(reviewDir)
	if err != nil {
		return Result{}, err
	}
	sumPath, sumData, err := computeSummaryVerdictsBytes(reviewDir, counts)
	if err != nil {
		return Result{}, err
	}

	artifacts := []atomicwrite.Entry{
		{Path: findingsPath, Data: findingsData},
		{Path: verPath, Data: verData},
		{Path: sumPath, Data: sumData},
	}
	if !mfNoOp {
		artifacts = append(artifacts, atomicwrite.Entry{Path: mfPath, Data: mfData})
	}
	// Idempotency (Epic 4.7 AC5): this flush overwrites verification.json AND
	// re-writes the reconcile-owned findings.json/summary.json as one atomic group.
	// By deliberate design the verify stage snapshots only its own verification.json
	// to verification.json.bak before the flush; findings.json/summary.json are
	// reconcile-owned and are overwritten in place here with no verify-stage backup
	// (their prior state is captured in reconciled.bak/ only by RunReconcile, never
	// here). A first-ever verify has no prior verification.json and this is a no-op.
	if err := backupExistingVerification(reviewDir); err != nil {
		return Result{}, err
	}
	if err := atomicwrite.WriteGroup(artifacts); err != nil {
		return Result{}, err
	}

	processed, harnessDown := 0, 0
	for _, j := range jobs {
		if len(j.skeptics) > 0 {
			if disp != nil {
				processed++
			} else {
				harnessDown++
			}
		}
	}
	res := Result{
		VerdictCounts:     counts,
		FindingsProcessed: processed,
		DurationMs:        int(time.Since(start).Milliseconds()),
		SmellRetries:      smellRetries,
	}
	if harnessDown > 0 {
		res.HarnessUnavailable, res.HarnessReason = harnessDown, harnessReason
	}
	return res, nil
}

// harnessUnavailableReason names why the skeptics' harness could not be built,
// in words safe to print: only the headless-manifest case is named, because
// any other error's text can carry a repository path.
func harnessUnavailableReason(err error) string {
	if errors.Is(err, ErrNoManifestHead) {
		return "the review recorded no head commit to snapshot (a baseline scan of a tree with uncommitted changes, or a review made before baseline scans recorded HEAD)"
	}
	return "the repository snapshot at the review's head could not be built"
}

// faultVerification is the unverifiable verdict verifyFinding synthesises when
// invokeSkeptic returns an error. The error text lands in Notes, which
// combineReasonings scans for the engine marker by prefix, so it is passed
// through neutraliseMarkerTokens like every other non-engine Notes.
func faultVerification(skeptic string, err error) *reclib.Verification {
	return &reclib.Verification{Verdict: verdictUnverifiable, Notes: neutraliseMarkerTokens(err.Error()), Skeptic: skeptic}
}

// verifyFinding produces the verdict (the compact block for findings.json) and
// the rich record (for verification.json) for one finding. With no eligible
// skeptic it records unverifiable/no_eligible_skeptic; with the tool harness
// unavailable it records unverifiable/tool_harness_unavailable; otherwise it
// drives every selected skeptic through invokeSkeptic and aggregates the votes.
// It never returns an error — failure isolation is the stage's contract.
func verifyFinding(ctx context.Context, f reconcile.JSONFinding, skeptics []Skeptic, cc fanout.ChatCompleter, disp Dispatcher, exec bool, guard string) (*reclib.Verification, VerificationResult, *reconcile.EvidenceExec) {
	base := VerificationResult{File: f.File, Line: f.Line, Problem: f.Problem}
	// Initialize TrippedBudgets to empty slice to avoid null in JSON output.
	base.TrippedBudgets = []string{}

	if len(skeptics) == 0 {
		v := &reclib.Verification{Verdict: verdictUnverifiable, Notes: "no_eligible_skeptic"}
		base.Verdict, base.Reasoning = v.Verdict, v.Notes
		return v, base, nil
	}
	if disp == nil {
		v := &reclib.Verification{Verdict: verdictUnverifiable, Notes: "tool_harness_unavailable"}
		base.Verdict, base.Reasoning = v.Verdict, v.Notes
		return v, base, nil
	}

	prompt := buildSkepticPrompt(f, nil) // nil entries: the skeptic reads code via the tool loop
	start := time.Now()
	perSkeptic := make([]*reclib.Verification, 0, len(skeptics))
	perTripped := make([][]string, 0, len(skeptics))
	perRec := make([]*execEvidenceRecorder, 0, len(skeptics))
	for _, sk := range skeptics {
		// Wrap the dispatcher per skeptic so each skeptic's reproduced run_tests/
		// run_script result is captured as execution evidence without changing the
		// invokeSkeptic contract.
		rec := &execEvidenceRecorder{inner: disp}
		v, tripped, ierr := invokeSkeptic(ctx, sk, prompt, cc, rec, exec, guard)
		if ierr != nil {
			// invokeSkeptic errors only on programming faults (nil ctx/cc/disp);
			// none can occur here, but log it so the impossible case is visible if it
			// ever fires, then synthesize an unverifiable verdict rather than dropping
			// the finding.
			logSkepticFailure(log.FromContext(ctx), sk.Name, "programming_fault", ierr.Error())
			v = faultVerification(sk.Name, ierr)
			tripped = []string{}
		}
		perSkeptic = append(perSkeptic, v)
		perTripped = append(perTripped, tripped)
		perRec = append(perRec, rec)
	}
	ver := aggregateVerdicts(perSkeptic)

	// Surface reproduction evidence only for a confirmed verdict (SC-3: evidence_exec
	// accompanies a confirmed verdict) AND only when the reproduction is DETERMINISTIC
	// (Epic 11.0 T3): the confirming skeptic's repro is re-run twice more and evidence
	// is surfaced only if the failure reproduces with a stable non-zero exit. A flaky
	// repro (exit codes disagree, a timeout, or a pass) yields no evidence, so the
	// Reproduced badge a downstream report renders cannot outrun a non-deterministic
	// reproduction. The pass runs on exec runs only (a non-exec skeptic made no call).
	var ev *reconcile.EvidenceExec
	if exec && ver.Verdict == verdictConfirmed {
		for i, sv := range perSkeptic {
			if sv != nil && sv.Verdict == verdictConfirmed && perRec[i] != nil && perRec[i].lastName != "" {
				if rv, rev := perRec[i].reproduceAgain(ctx, exec); rv == verdictConfirmed {
					ev = rev
				}
				break
			}
		}
	}

	base.Verdict = ver.Verdict
	base.Skeptic = ver.Skeptic
	base.Reasoning = ver.Notes
	// Attribute Model/TrippedBudgets to the skeptics that produced the recorded
	// verdict: on a decisive vote, only the winners; on a tie (unverifiable), every
	// participant — never a blind skeptics[0..n] (see winningAttribution) (AC2/AC1).
	base.Model, base.TrippedBudgets = winningAttribution(skeptics, perSkeptic, perTripped, ver.Verdict)
	if base.TrippedBudgets == nil {
		base.TrippedBudgets = []string{}
	}
	base.DurationMs = int(time.Since(start).Milliseconds())
	return ver, base, ev
}

// winningAttribution derives the audit Model and TrippedBudgets for a finding
// from the skeptics that produced the recorded verdict — mirroring how
// joinSkeptics names contributors, but resolving who "won".
//
// perSkeptic[i] and perTripped[i] are the verdict and tripped-budget slice of
// skeptics[i] (verifyFinding builds the three slices together, so indices align).
// Models are deduplicated and joined in selection order, and so are the tripped
// budgets of every skeptic credited. Most trips do collapse their skeptic to
// unverifiable, but not all: invokeSkeptic exempts a trip on a window-DERIVED
// tool ceiling, so a confirmed or refuted winner can legitimately carry
// tool_budget_bytes. The loop below therefore credits budgets by who WON, never
// by what they voted — attaching them to unverifiable alone would drop exactly
// the audit line that says a decisive skeptic answered from a truncated read.
//
// Attribution depends on whether `winner` was decisive or a tie sentinel:
//   - Decisive (a strict plurality, e.g. 2 confirmed > 1 refuted → confirmed):
//     record only the skeptics whose verdict equals `winner` (AC2) — the losers'
//     models are dropped.
//   - Tie (aggregateVerdicts emits unverifiable with Skeptic naming every voter,
//     e.g. 1 confirmed + 1 refuted, or 1+1+1): no skeptic "won", so record every
//     participant's model so Model stays consistent with Skeptic rather than
//     misattributing the outcome to the lone unverifiable voter.
//
// Model and TrippedBudgets part company on the tie arm, and deliberately. Model
// is a roster — who spoke — so a tie lists everyone. A budget is a CAUSAL claim:
// "this is why the record says unverifiable". On a tie the cause is the tie, so
// only a participant whose own verdict was unverifiable contributes a budget.
// Crediting everyone collapsed three distinguishable histories into one record:
// (a) a DECLARED budget voided a skeptic's verdict; (b) a DERIVED ceiling
// truncated a read and the verdict stood; (c) a tie produced unverifiable and
// some participant happened to be truncated. Case (c) was impossible before the
// derived-ceiling exemption — a tripped skeptic was always itself unverifiable,
// so it was never a distinct contributor — and it is the one this rule
// separates, without touching (b) on the decisive arm.
func winningAttribution(skeptics []Skeptic, perSkeptic []*reclib.Verification, perTripped [][]string, winner string) (string, []string) {
	// A verdict is decisive when no other verdict matches or exceeds its count;
	// equality anywhere means aggregateVerdicts resolved a tie to unverifiable.
	// Precondition: every perSkeptic verdict is already canonical — parseVerdict
	// maps unknown verdicts to unverifiable and the error/early exits hardcode
	// canonical verdicts — so counting them directly stays consistent with
	// aggregateVerdicts' canonical-only fold; no separate filter is needed here.
	counts := map[string]int{}
	for _, v := range perSkeptic {
		if v != nil {
			counts[v.Verdict]++
		}
	}
	decisive := true
	for verdict, n := range counts {
		if verdict != winner && n >= counts[winner] {
			decisive = false
			break
		}
	}

	var models, budgets []string
	seenModel := map[string]bool{}
	seenBudget := map[string]bool{}
	for i, v := range perSkeptic {
		if v == nil {
			continue
		}
		if i >= len(skeptics) || i >= len(perTripped) {
			continue
		}
		if decisive && v.Verdict != winner {
			continue // decisive vote: skip the losers
		}
		if m := skeptics[i].Config.Model; m != "" && !seenModel[m] {
			seenModel[m] = true
			models = append(models, m)
		}
		// On a TIE, credit a budget only from a participant whose OWN verdict was
		// unverifiable. Model is still taken from everyone (above) so it stays
		// consistent with Skeptic, but a budget is a causal claim, not a roster:
		// crediting a skeptic that voted confirmed while carrying an exempted
		// derived trip makes a tie serialize identically to a verdict a declared
		// budget actually voided. See the three histories in the doc above.
		if !decisive && v.Verdict != verdictUnverifiable {
			continue
		}
		for _, b := range perTripped[i] {
			if !seenBudget[b] {
				seenBudget[b] = true
				budgets = append(budgets, b)
			}
		}
	}
	// Coerce nil budgets to empty slice to avoid null in JSON output.
	if budgets == nil {
		budgets = []string{}
	}
	return strings.Join(models, ", "), budgets
}

// hasTrustedVerdict reports whether a finding's existing verification block is a
// cached result safe to skip (AC 04-05). Only the three canonical verdicts are
// trusted; nil, empty, or an unknown verdict is treated as unverified so the
// finding is re-processed rather than trusting a corrupt block.
func hasTrustedVerdict(v *reclib.Verification) bool {
	if v == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(v.Verdict)) {
	case verdictConfirmed, verdictRefuted, verdictUnverifiable:
		return true
	default:
		return false
	}
}

// buildDispatcher reconstructs the read-only tool harness the skeptics use to
// inspect the code, mirroring fanout.ExecuteReview: a snapshot of repoRoot at the
// review's head SHA (read from the manifest), a path jail rooted at it, and a
// dispatcher with the default limits. The returned cleanup removes the snapshot;
// the caller defers it. Any failure (missing/headless manifest, snapshot or jail
// error) is returned so the caller can degrade affected findings to unverifiable.
// When execBackend is non-nil (Epic 11.0, `--exec`), the dispatcher additionally
// gets the run_tests/run_script execution tools wired to that backend, with the
// snapshot (jail root) mounted read-only into the sandbox. Without it the
// dispatcher stays exactly the three read-only tools.
func buildDispatcher(repoRoot, reviewDir string, execBackend sandbox.Backend, execTestCmd []string, execTimeout time.Duration) (Dispatcher, func(), error) {
	head, err := readManifestHead(reviewDir)
	if err != nil {
		return nil, nil, err
	}
	if head == "" {
		return nil, nil, ErrNoManifestHead
	}
	root, cleanup, err := tools.NewSnapshotManager(repoRoot).SnapshotFor(head)
	if err != nil {
		return nil, nil, err
	}
	jail, err := tools.NewJail(root)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	disp := tools.NewDispatcher(jail, tools.DefaultLimits())
	if execBackend != nil {
		disp.EnableExecution(execBackend, execTestCmd, execTimeout)
	}
	return disp, cleanup, nil
}

// readManifestHead reads reviewDir/manifest.json and returns its head SHA. A
// missing or malformed manifest is an error (the snapshot cannot be taken).
func readManifestHead(reviewDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(reviewDir, manifestFile))
	if err != nil {
		return "", err
	}
	var m payload.Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return "", fmt.Errorf("parsing manifest.json: %w", err)
	}
	return m.Head, nil
}
