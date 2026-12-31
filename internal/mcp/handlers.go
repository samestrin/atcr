package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	reclib "github.com/samestrin/atcr/reconcile"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samestrin/atcr/internal/calllog"
	"github.com/samestrin/atcr/internal/debate"
	"github.com/samestrin/atcr/internal/fanout"
	"github.com/samestrin/atcr/internal/gitrange"
	"github.com/samestrin/atcr/internal/hookobs"
	"github.com/samestrin/atcr/internal/localdebt"
	"github.com/samestrin/atcr/internal/log"
	"github.com/samestrin/atcr/internal/metrics"
	"github.com/samestrin/atcr/internal/payload"
	"github.com/samestrin/atcr/internal/reconcile"
	"github.com/samestrin/atcr/internal/registry"
	"github.com/samestrin/atcr/internal/report"
	"github.com/samestrin/atcr/internal/scorecard"
	"github.com/samestrin/atcr/internal/verify"
)

// engine is the shared state every handler closes over. Handlers are thin
// wrappers: they translate tool args into engine calls against the same
// internal packages the CLI uses, and translate results back. No business logic
// lives here (AC 04-03/04-04). root is the repo/.atcr location ("." in serve
// mode, a temp dir in tests); completer drives the fan-out; log writes to
// stderr in serve mode. bg tracks in-flight background reviews so the server can
// drain them on shutdown rather than orphaning a review mid-write.
type engine struct {
	root      string
	completer fanout.Completer
	log       *slog.Logger
	diag      io.Writer
	bg        sync.WaitGroup
	// shutdownCtx is cancelled (via shutdownCancel) when the server begins
	// shutdown — Serve fires it after the transport loop returns, before drain.
	// Detached background reviews tie their cancellation to it (withShutdownCancel)
	// so a server shutdown cuts them off like the CLI's SIGINT path and they record
	// Interrupted=true, while a handler returning normally leaves them untouched
	// (epic 4.1.2). nil when the engine is built outside buildServer (NewServer
	// discards its engine; tests may construct &engine{} directly).
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
}

// diagWriter resolves the engine's scorecard-diagnostics sink: the injected
// writer, or os.Stderr when unset. It mirrors scorecard's own default-to-stderr
// rule at the MCP construction site so a nil diag never reaches EmitOpts as a
// surprise (Epic 3.4 AC4).
//
// This guard intentionally covers only the plain e.diag==nil case. The typed-nil
// guard — a non-nil io.Writer wrapping a nil pointer, e.g. (*bytes.Buffer)(nil) —
// is delegated to scorecard.diagWriter, which re-applies its isNilPointer check
// downstream before any write. The typed-nil normalization lives in one place
// (the scorecard package that owns the diagnostics contract) rather than being
// duplicated at every call site.
func (e *engine) diagWriter() io.Writer {
	if e.diag == nil {
		return os.Stderr
	}
	return e.diag
}

// logger returns the engine's logger, or a no-op discard logger when log is
// nil. Mirrors the nil-logger guard in buildServer so direct engine{} test
// construction is safe even when the log field is omitted.
func (e *engine) logger() *slog.Logger {
	if e.log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return e.log
}

// reviewContext detaches ctx for the background fan-out (so the run is not
// cancelled when the handler returns) and seeds it with the server logger tagged
// by review_id, so every fan-out log line for this review is greppable by
// review_id (AC9). This mirrors the CLI review path (cli/review.go
// correlateReviewID) for the MCP entry point; Phase 4 fan-out reads the logger
// back via log.FromContext.
//
// secrets are the resolved registry API key values (PreparedReview.SecretValues);
// they are passed by value into NewRedactor so the exact-value scrub is live in
// serve mode (epic 4.9) — non-sk-/non-Bearer keys are scrubbed by value, not only
// by token shape — and are never logged.
func (e *engine) reviewContext(ctx context.Context, reviewID string, secrets ...string) context.Context {
	// Seed review_id and enforce sink-level redaction (configured secret values +
	// secret-shaped tokens → AC5, absolute paths under the repo root → AC6) so the
	// serve-mode fan-out matches the CLI path's single-sink redaction contract
	// (TD-007). Resolve the root to absolute first — e.root is "." in serve mode and
	// relativizePaths no-ops on ".", so AC6 needs the concrete root.
	root := e.root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	logger := log.WithRedactor(log.WithReviewID(e.logger(), reviewID), log.NewRedactor(root, secrets...))
	return log.NewContext(context.WithoutCancel(ctx), logger)
}

// withShutdownCancel derives a child of ctx that is cancelled when the server
// begins shutdown — and ONLY then. The server-lifecycle signal (e.shutdownCtx,
// fired by Serve after the transport loop returns) is the sole cancellation
// source; the request handler returning never reaches it, because the ctx passed
// here is already detached via reviewContext's context.WithoutCancel. So a
// detached review stays detached across a normal handler return (AC2) but is cut
// off like the CLI's SIGINT path on server shutdown (AC1), letting ExecuteReview's
// existing ctx.Err()==Canceled marker record Interrupted=true with no out-of-band
// manifest write (no race with the fan-out's own write).
//
// The returned cancel MUST be deferred by the caller for the lifetime of the
// review: it stops the AfterFunc registration so a completed review does not
// retain its cancelCtx on e.shutdownCtx until process exit. When e.shutdownCtx is
// nil (engine built outside buildServer), it is a no-op passthrough.
//
// If shutdown already fired, AfterFunc has concurrently invoked cancel and stop()
// returns false; the returned closure then calls cancel() a second time — a
// deliberate idempotent no-op, as context.CancelFunc is safe to call repeatedly.
func (e *engine) withShutdownCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	if e.shutdownCtx == nil {
		return ctx, func() {}
	}
	cctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.shutdownCtx, cancel)
	return cctx, func() { stop(); cancel() }
}

// drain waits up to timeout for in-flight background reviews to finish, so a
// near-complete run is not abandoned mid-write when the client disconnects. A
// review still running past timeout is left to the process exit.
func (e *engine) drain(timeout time.Duration) {
	done := make(chan struct{})
	go func() { e.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// handleRange resolves a git range and returns its base/head plus commit and
// file counts. An empty diff is NOT an error here (unlike the CLI): it returns
// zero counts so a client can pre-flight "nothing to review" without exception
// handling (AC 04-04 Edge Case 5).
func (e *engine) handleRange(ctx context.Context, _ *mcpsdk.CallToolRequest, in RangeArgs) (*mcpsdk.CallToolResult, RangeResult, error) {
	if err := validateRangeArgs(in.Base, in.Head, in.MergeCommit); err != nil {
		return nil, RangeResult{}, err
	}
	res, err := gitrange.Resolve(ctx, e.root, gitrange.Options{Base: in.Base, Head: in.Head, MergeCommit: in.MergeCommit})
	if err != nil {
		if errors.Is(err, gitrange.ErrEmptyRange) {
			return nil, RangeResult{Base: in.Base, Head: in.Head, CommitCount: 0, FileCount: 0}, nil
		}
		return nil, RangeResult{}, rangeError(err)
	}
	fileCount, err := changedFileCount(ctx, e.root, res.Base, res.Head)
	if err != nil {
		return nil, RangeResult{}, fmt.Errorf("failed to resolve range: %w", err)
	}
	return nil, RangeResult{
		Base:          res.Base,
		Head:          res.Head,
		CommitCount:   res.CommitCount,
		FileCount:     fileCount,
		DetectionMode: res.DetectionMode,
		DefaultBranch: res.DefaultBranch,
		Shallow:       res.Shallow,
	}, nil
}

// handleReview resolves the range, loads config, scaffolds the review directory,
// and starts the fan-out in the background — returning immediately with the
// review id/path/agent-count and status "running". The fan-out continues in the
// server process (context detached from the request so it is not cancelled when
// the handler returns); clients poll atcr_status for completion (AC 04-03).
func (e *engine) handleReview(ctx context.Context, _ *mcpsdk.CallToolRequest, in ReviewArgs) (*mcpsdk.CallToolResult, ReviewResult, error) {
	if err := validateRangeArgs(in.Base, in.Head, in.MergeCommit); err != nil {
		return nil, ReviewResult{}, err
	}
	res, err := gitrange.Resolve(ctx, e.root, gitrange.Options{Base: in.Base, Head: in.Head, MergeCommit: in.MergeCommit})
	if err != nil {
		if errors.Is(err, gitrange.ErrNotARepository) {
			return nil, ReviewResult{}, fmt.Errorf("not a git repository: run atcr init first")
		}
		// An empty range is an error for review (unlike the atcr_range pre-flight):
		// scaffolding a review and firing the pool at an empty payload would waste
		// provider calls and repoint .atcr/latest at a no-op run.
		if errors.Is(err, gitrange.ErrEmptyRange) {
			return nil, ReviewResult{}, fmt.Errorf("nothing to review: %w", err)
		}
		return nil, ReviewResult{}, fmt.Errorf("resolve range: %w", err)
	}

	cfg, err := fanout.LoadReviewConfig(e.root, registry.CLIOverrides{})
	if err != nil {
		return nil, ReviewResult{}, err
	}
	logMode, err := callLogMode(cfg.Project)
	if err != nil {
		return nil, ReviewResult{}, err
	}

	now := time.Now()
	prep, err := fanout.PrepareReview(ctx, cfg, fanout.ReviewRequest{
		Repo: e.root,
		Root: e.root,
		Range: fanout.ReviewRange{
			Base:          res.Base,
			Head:          res.Head,
			DetectionMode: res.DetectionMode,
			DefaultBranch: res.DefaultBranch,
			CommitCount:   res.CommitCount,
		},
		Branch:     gitrange.CurrentBranch(ctx, e.root),
		Date:       now.Format("2006-01-02"),
		TimeSuffix: now.Format("150405"),
		StartedAt:  now,
		IDOverride: in.ID,
	})
	if err != nil {
		// The explicit-id collision message names CLI-only flags (--resume/--force);
		// re-message it for MCP clients, which have neither.
		var existsErr *fanout.ReviewDirExistsError
		if errors.As(err, &existsErr) {
			return nil, ReviewResult{}, fmt.Errorf("review %s already exists; choose a different id or remove the existing review to re-run", existsErr.ID)
		}
		return nil, ReviewResult{}, err
	}
	// Reviewer roles for report.md's `name (role)` labels (Epic 83.0 T5), the
	// same record `atcr review` writes; display metadata, so a failed write
	// leaves bare names.
	_ = reconcile.WriteReviewerRoles(prep.Dir, registry.ReviewerRoles(cfg.Registry.Agents, cfg.PersonaDirs))

	// Run the fan-out after the handler returns. Detach from the request context
	// (cancelled on return) so the run continues in the server process; the
	// per-agent/global timeout is still enforced inside ExecuteReview. Completion
	// and the partial flag are observed via atcr_status / manifest.json on disk.
	// The goroutine is tracked (bg) so the server can drain it on shutdown, and a
	// recover() guard ensures a panic in the fan-out never crashes the server
	// process and its protocol connection.
	e.bg.Add(1)
	go func() {
		defer e.bg.Done()
		defer func() {
			if r := recover(); r != nil {
				e.logger().Error("review fan-out panicked", "review_id", prep.ID, "panic", r)
			}
		}()
		// Detach for handler-return (reviewContext: WithoutCancel), then re-attach a
		// cancellation tied to server shutdown only. cancel is deferred so a review
		// that finishes before any shutdown releases its AfterFunc registration.
		secrets, secretWarnings := prep.SecretValues()
		for _, w := range secretWarnings {
			e.logger().Debug(w, "review_id", prep.ID)
		}
		rctx, cancel := e.withShutdownCancel(e.reviewContext(ctx, prep.ID, secrets...))
		defer cancel()
		// Audit identity (Epic 35.0). Concurrent detached reviews share this
		// process and run the same persona roster, so without the run id an
		// observer cannot tell two in-flight reviews apart — the agent name
		// repeats and only the sequence differs. ReviewDir keeps each review's
		// call records in its own folder.
		rctx = calllog.WithMode(rctx, logMode)
		rctx = hookobs.WithCall(rctx, hookobs.Call{RunID: prep.ID, ReviewDir: prep.Dir, Stage: "review"})
		rr, err := fanout.ExecuteReview(rctx, e.completer, prep)
		if err != nil {
			e.logger().Error("review fan-out finished with errors", "review_id", prep.ID, "error", err)
		} else {
			// Review-complete hook (Epic 41.0). This path writes no history or
			// audit ledger, so the firing point is the successful return. The
			// handler does not reconcile, so findings are left uncounted.
			hookobs.ReviewComplete(rctx, hookobs.ReviewReport{
				RunID:           rr.ID,
				ReviewDir:       rr.Dir,
				Base:            res.Base,
				Head:            res.Head,
				Partial:         rr.Summary.Partial,
				AgentsTotal:     rr.Summary.Total,
				AgentsSucceeded: rr.Summary.Succeeded,
				AgentsFailed:    rr.Summary.Failed,
			})
		}
		// Observability parity with the CLI's "review interrupted by signal"
		// (epic 4.1/4.1.1): when server shutdown cut this detached review off,
		// emit a greppable structured Warn so monitoring/CI finds interrupted
		// serve-mode reviews in logs, not only via the on-disk manifest.
		if e.shutdownCtx != nil && e.shutdownCtx.Err() != nil {
			e.logger().Warn("review interrupted by server shutdown", "review_id", prep.ID)
		}
	}()

	return nil, ReviewResult{
		ReviewID:   prep.ID,
		ReviewPath: prep.Dir,
		Status:     runningStatus,
		AgentCount: prep.AgentCount(),
	}, nil
}

// handleReconcile merges a review's sources into reconciled artifacts and gates
// on fail_on. fail_on is validated before any work (AC 04-03 Edge Case 5). A
// review with no agent results is an error, not an empty success (Edge Case 3).
// readUnresolvedSidecar is the Tier 4 sidecar reader handleReconcile consumes.
//
// It no longer sources the `unresolved` field — that comes from res.Unresolved,
// so a concurrent rewrite cannot erase this run's own records. Its remaining
// production caller reads the sidecar purely to report whether the PERSISTED
// artifact is readable, via UnresolvedReadError. See handleReconcile for why
// that is a narrower job than it sounds.
//
// It stays a package var for two reasons. The handler writes the sidecar
// (through RunReconcile) immediately before reading it, so no on-disk fixture
// can make the real read fail without also failing the write — swapping this is
// the only way to reach the read-error branch at all. And swapping it is how a
// test stands in for a racing writer, to prove the handler no longer depends on
// what the sidecar says by the time the result is assembled. Mirrors the
// newTier4Index seam documented in internal/reconcile/doc.go — tests that swap
// it must not run in parallel.
var readUnresolvedSidecar = reconcile.ReadUnresolvedFindings

func (e *engine) handleReconcile(ctx context.Context, _ *mcpsdk.CallToolRequest, in ReconcileArgs) (*mcpsdk.CallToolResult, ReconcileResult, error) {
	// Gate precedence parity with the CLI: explicit fail_on argument > project
	// config > user-global registry (no embedded default). Resolved and
	// validated before any work (AC 04-03 Edge Case 5).
	// Consensus precedence parity with the CLI: explicit consensus argument >
	// project config > user-global registry, with "" mapping to strict. Both
	// shared settings come from ONE tier load (the CLI does the same) so they can
	// never be resolved from different tiers within a single reconcile.
	rawGate, rawConsensus, err := registry.ResolveSharedSettings(e.root, in.FailOn, in.Consensus)
	if err != nil {
		return nil, ReconcileResult{}, err
	}
	threshold := ""
	if rawGate != "" {
		t, perr := reconcile.ParseSeverity(rawGate)
		if perr != nil {
			return nil, ReconcileResult{}, perr
		}
		threshold = t
	}

	// Report the resolved raw value, not in.Consensus: an invalid level may have
	// come from the config tier with no argument passed at all.
	consensusLevel, ok := reclib.NormalizeConsensus(rawConsensus)
	if !ok {
		return nil, ReconcileResult{}, reclib.InvalidConsensusError(rawConsensus)
	}
	// Record the effective level for the same reason the CLI does: it reaches an
	// MCP-driven reconcile from .atcr/config.yaml or the machine-wide registry
	// with no argument passed at all, and the persisted summary.json records only
	// ConsensusFiltered (0 under both "off" and "strict with nothing to filter").
	// Logged at resolve time, not post-run, so the level is still recorded when
	// the reconcile below fails.
	e.logger().Info("consensus filter level resolved", "consensus", consensusLevel)

	// --require-verified is meaningless without a gate (the same fail-fast rule as
	// the CLI, AC 05-01 EC3): a strict gate that never runs gives false confidence.
	if in.RequireVerified && threshold == "" {
		return nil, ReconcileResult{}, fmt.Errorf("require_verified requires fail_on")
	}

	dir, id, err := e.resolveReviewDir(in.IDOrPath)
	if err != nil {
		return nil, ReconcileResult{}, err
	}

	// A running fan-out is rejected before any reconcile work: reading a
	// partially-written agent set would emit complete-looking artifacts and a
	// pass verdict computed from a subset of agents.
	if err := fanout.EnsureReviewComplete(dir, id); err != nil {
		return nil, ReconcileResult{}, err
	}

	// Fail-before-emit (mirrors the CLI's resolveReviewDir pre-check): a review
	// with no findings sources is rejected before RunReconcile so empty
	// reconciled artifacts are never written to disk as a side effect.
	sources, err := reconcile.Discover(filepath.Join(dir, "sources"), nil)
	if err != nil {
		return nil, ReconcileResult{}, err
	}
	if len(sources) == 0 {
		return nil, ReconcileResult{}, fmt.Errorf("no agent results found in review %s; run atcr_review first", id)
	}

	// Resolve the store root BEFORE RunReconcile (TD-019): finding-path validation
	// runs against the SAME root the findings persist under. When the root
	// resolves (explicit repo or the review manifest's recorded root — never the
	// server's CWD, which is whatever launched it and is exactly as CWD-fragile as
	// e.root's hardcoded "."), a finding whose path does not exist in the reviewed
	// repo is PathWarning-stamped and the persistence bridge drops it — closing
	// the hole where an MCP store accumulated findings against paths a CLI run
	// would have rejected as hallucinated. When the root does NOT resolve,
	// validation stays a no-op (Root: "") and persistence is skipped — the
	// pre-existing pair, never a fall-through to a guessed tree.
	//
	// A RELATIVE repo argument is refused before the resolver ever sees it (TD
	// internal/mcp/handlers.go:401): the explicit tier resolves it with
	// filepath.Abs, which is relative to the SERVER's process CWD, not to
	// anything the caller can see. `repo: "."` — the value a model reaches for
	// first, and the one every CLI doc teaches — would therefore name the
	// server's own directory, which carries .atcr/ by construction and
	// self-validates, walking straight past the AllowCWD:false invariant. A path
	// the caller cannot have meant is an INVALID claim, so it stops here rather
	// than falling through to the manifest tier (root.go:44).
	storeRoot, storeOK := "", false
	debtSkippedReason := ""
	if explicit := strings.TrimSpace(in.Repo); explicit != "" && !filepath.IsAbs(explicit) {
		debtSkippedReason = fmt.Sprintf("repo root %q must be an absolute path (a relative one resolves against the MCP server's working directory, not the reviewed repo)", explicit)
		_, _ = fmt.Fprintf(e.diagWriter(), "localdebt: %s; skipping local debt persistence\n", debtSkippedReason)
	} else {
		// The resolver states WHY it refused only through Diag, and on the MCP
		// path that sink is the server's stderr — invisible to a stdio client.
		// Tee it so the refusal can be echoed back in the tool result (TD
		// internal/mcp/tools.go:169) instead of being lost.
		var why bytes.Buffer
		storeRoot, storeOK = localdebt.ResolveStoreRoot(localdebt.RootOpts{
			Explicit: in.Repo, ReviewDir: dir, AllowCWD: false, RequireMarker: true,
			Diag: io.MultiWriter(e.diagWriter(), &why),
		})
		if !storeOK {
			debtSkippedReason = debtSkipReason(why.String())
		}
	}
	validationRoot := ""
	if storeOK && storeRoot != "" {
		validationRoot = storeRoot
	}

	trustPriors, opportunityScoped, unmeasured := scorecard.ResolveTrustPriorsForReview(dir)
	res, err := reconcile.RunReconcile(ctx, dir, nil, reclib.Options{
		ReconciledAt: time.Now(),
		Partial:      fanout.ReadManifestPartial(dir),
		// Empty root (unresolved store root): the MCP server operates on a
		// review-artifact dir, not a checked-out source tree, so it must NOT
		// assume its cwd is the reviewed repo. An empty root hard-disables AST
		// file reads (proximity fallback) and makes finding-path validation a
		// no-op, rather than keying findings off unrelated same-named files
		// under the server's cwd (Epic 13.1 TD). A resolved root names the
		// reviewed repo itself, so validation and AST grouping run against the
		// right tree (TD-019).
		Root:              validationRoot,
		TrustPriors:       trustPriors,
		OpportunityScoped: opportunityScoped,
		Consensus:         consensusLevel, // epic 35.9.1: strict (default) | lenient | off
	})
	if err != nil {
		return nil, ReconcileResult{}, err
	}

	// Same signal the CLI reconcile logs: the priors come from a 180d windowed
	// store read (epic 35.11), so a reviewer with no runs inside the window drops
	// out of the map and silently loses trust exemption/demotion. A drop in this
	// count between runs is the only observable trace without an all-history read.
	e.logger().Info("trust priors resolved", "reviewers", res.Summary.TrustPriorsResolved, "unmeasured_outcome", unmeasured)

	// Emit the per-run scorecard (Epic 3.3) via the same shared bridge the CLI
	// reconcile uses, so MCP-driven and CLI-driven reconciles produce identical
	// scorecard records (TD-005 — no entry-point divergence). The MCP path has no
	// suppression flag, so it always emits. Scorecard diagnostics route to the
	// engine's diag sink — os.Stderr by default (the documented MCP default,
	// which has no cobra cmd to source a writer from), or an injected writer in
	// tests so the wiring is assertable (Epic 3.4 AC4). Best-effort.
	scorecard.EmitForReconcile(dir, res, scorecard.EmitOpts{Diag: e.diagWriter()})

	// Persist the run's reconciled findings into the .atcr/-scoped local TD store
	// through the same shared bridge the CLI reconcile calls, so the two entry points
	// cannot drift in how a record is built, deduped, or compacted (closes TD-002).
	// The root was resolved BEFORE RunReconcile (above), so validation and
	// persistence agree on which store this run's findings belong to: findings the
	// resolved root PathWarning-stamped on their anchored File (a bad sibling alone
	// does not count, Epic 35.16.15) are dropped by the bridge here, matching
	// the CLI's exclusion set (TD-019). Best-effort and non-fatal, exactly like
	// the scorecard emit above: it never fails the reconcile or changes
	// ReconcileResult.
	// no_local_debt is the MCP mirror of the CLI's --no-local-debt: the only lever
	// a read-only-mount or consent-sensitive deployment has to stop this tool
	// growing .atcr/debt/ under a caller-selected repo, short of disabling the
	// tool outright. Like the flag it mirrors, it suppresses only this write.
	debtPersisted := false
	switch {
	case storeOK && in.NoLocalDebt:
		debtSkippedReason = "suppressed by no_local_debt"
	case storeOK:
		// AutoCompact is left zero: the MCP path takes the production thresholds
		// (100k records / 100 MiB). The cli-side autoCompactPolicy var is a test
		// seam for cli tests only and deliberately does not reach here.
		// Context makes the persist abandonable at its phase boundaries (TD
		// internal/mcp/handlers.go:406). A serve-mode handler has no human with
		// Ctrl-C: without it a client timeout or disconnect left the store read,
		// the lock wait and a full compaction running, and the server draining
		// them on shutdown. The CLI call sites deliberately pass nothing.
		localdebt.PersistForReconcile(dir, res, localdebt.PersistOpts{Root: storeRoot, Diag: e.diagWriter(), Context: ctx})
		debtPersisted = true
	}

	// TD-004: warn when the gate would trivially pass everything — because verify
	// never ran, or because every verdict came back unverifiable. verr names which.
	if in.RequireVerified {
		if verr := reconcile.ValidateRequireVerified(dir); verr != nil {
			e.logger().Warn("require_verified: no verified findings for the gate to count", "detail", verr.Error())
		}
	}

	// `unresolved` is reported from res.Unresolved — the records THIS run routed,
	// already in hand — not from a re-read of reconciled/unresolved.json.
	//
	// The re-read was there so the field would be "exactly what a human would
	// recover from disk". Nothing serializes two atcr_reconcile calls on the same
	// review directory, so a second call could atomically rewrite the sidecar to
	// [] between this run's reconcile and this line. That produced a result
	// carrying unresolved_filtered > 0, no `unresolved`, and no read error — a
	// combination UnresolvedReadError's own contract promises a client can
	// distinguish. Reporting from memory closes that window: the count and the
	// records now come from the same run.
	//
	// The sidecar is still read, but ONLY to report whether the persisted artifact
	// is readable, and that is a NARROWER job than it sounds — narrower than the
	// race above, and unrelated to it. Emit publishes unresolved.json through
	// atomicfs.WriteFileAtomic, so a racing atcr_reconcile can only ever leave a
	// valid file behind, never a torn one. UnresolvedReadError therefore fires
	// only on corruption from outside atcr: a disk fault, a lost permission, a
	// third-party writer. That failure mode predates this change and is not what
	// the switch above fixed; it is still worth reporting, because the artifact a
	// human or a later tool opens is the one on disk.
	//
	// Best-effort like every other post-reconcile surface here: it never fails
	// the reconcile.
	unresolved := res.Unresolved
	unresolvedReadErr := ""
	unresolvedStale := ""
	if persisted, uerr := readUnresolvedSidecar(dir); uerr != nil {
		e.logger().Warn("unresolved sidecar unreadable", "detail", uerr.Error())
		// Transmit the reason too: the Warn reaches the server's own logger, which
		// a stdio client never sees.
		unresolvedReadErr = uerr.Error()
	} else if unresolvedDigest(persisted) != unresolvedDigest(unresolved) {
		// A valid read whose content disagrees with this run's routing means a
		// concurrent atcr_reconcile rewrote the sidecar in between (atomicfs makes
		// a torn file impossible). Signal it on its own field — never through
		// unresolved_read_error, whose contract is that nothing failed to READ.
		//
		// CONTENT, not length: a racing run that routes the same NUMBER of
		// different findings is the case a length check misses, and the field's
		// contract is that an empty value means the on-disk artifact equals what
		// the client was handed. The counts are still reported because they are
		// the useful half of the message when they do differ.
		e.logger().Warn("unresolved sidecar rewritten by a concurrent run",
			"persisted", len(persisted), "reported", len(unresolved))
		unresolvedStale = fmt.Sprintf("sidecar was rewritten by a concurrent run (persisted %d record(s), this run routed %d)",
			len(persisted), len(unresolved))
	}

	out := ReconcileResult{
		ReviewID:            id,
		Pass:                true,
		TotalFindings:       res.Summary.TotalFindings,
		Partial:             res.Summary.Partial,
		FailOn:              threshold,
		Consensus:           consensusLevel,
		UnresolvedFiltered:  res.Summary.UnresolvedFiltered,
		UnresolvedState:     res.Summary.UnresolvedState,
		Unresolved:          unresolved,
		UnresolvedReadError: unresolvedReadErr,
		UnresolvedStale:     unresolvedStale,
		DebtPersisted:       debtPersisted,
		DebtSkippedReason:   debtSkippedReason,
	}
	if threshold != "" && reconcile.CountAtOrAbove(res.Findings, threshold, in.RequireVerified) > 0 {
		out.Pass = false
		out.Findings = failingFindings(res, threshold, in.RequireVerified)
	}
	return nil, out, nil
}

// debtSkipReason turns ResolveStoreRoot's diagnostic line into the value carried
// back in ReconcileResult.DebtSkippedReason: the LAST line written (a refusal is
// the last thing the resolver says), stripped of the "localdebt: " prefix and the
// "; skipping local debt persistence" tail that the field name already states.
//
// It never returns "" for a refusal — a reason field that is empty when the write
// was skipped reproduces the silence this exists to end (TD internal/mcp/tools.go:169).
func debtSkipReason(diag string) string {
	reason := ""
	for _, line := range strings.Split(strings.TrimSpace(diag), "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			reason = trimmed
		}
	}
	reason = strings.TrimPrefix(reason, "localdebt: ")
	reason = strings.TrimSuffix(reason, "; skipping local debt persistence")
	if reason == "" {
		return "the repository root for the local TD store could not be resolved"
	}
	return reason
}

// handleReport renders a view over a review's reconciled findings. The format is
// validated both by the JSON Schema enum (before dispatch) and here as defense
// in depth for programmatic/in-process callers (AC 04-04 Edge Case 2).
func (e *engine) handleReport(ctx context.Context, _ *mcpsdk.CallToolRequest, in ReportArgs) (*mcpsdk.CallToolResult, ReportResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, ReportResult{}, err
	}
	format := in.Format
	if format == "" {
		format = report.FormatMarkdown
	}
	// Defense in depth for programmatic callers that bypass the JSON Schema enum:
	// reject any format outside the MCP-facing allow list. report.ValidFormat("axi")
	// is true (axi is a valid CLI format), so validating against ValidFormat would
	// leak CLI-only formats onto the MCP surface — mcpReportFormats() is the single
	// set both the schema enum and this guard consult (Design Decision #3, AC 01-05).
	if !slices.Contains(mcpReportFormats(), format) {
		return nil, ReportResult{}, fmt.Errorf("invalid format: %s; must be one of: %s", format, mcpReportFormatsText())
	}

	dir, id, err := e.resolveReviewDir(in.IDOrPath)
	if err != nil {
		return nil, ReportResult{}, err
	}

	findings, err := reconcile.ReadReconciledFindings(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Distinguish "fan-out still running" from "reconcile not run yet" so
			// the guidance does not send a client to atcr_reconcile mid-review.
			if gerr := fanout.EnsureReviewComplete(dir, id); gerr != nil {
				return nil, ReportResult{}, gerr
			}
			return nil, ReportResult{}, fmt.Errorf("review %s has no reconciliation results; run atcr_reconcile first", id)
		}
		return nil, ReportResult{}, err
	}

	var buf bytes.Buffer
	if format == report.FormatMarkdown {
		// The markdown report carries the disagreement radar above its findings
		// (Epic 3.2). A corrupt ambiguous.json degrades to a findings-only radar
		// rather than failing the report.
		//
		// MCP/CLI parity: this embedded markdown radar is identical to the CLI's —
		// both call report.RenderMarkdownWithRoles (cli/report.go). The
		// CLI's standalone --disagreements ranked view (RenderDisagreements /
		// RenderDisagreementsJSON) is intentionally NOT exposed over MCP; MCP clients
		// receive the radar markdown-embedded only. Any renderer-dedup work belongs
		// to Epic 15.0 (radar-renderer-consolidation), not this surface.
		// Reviewers read `name (role)` from the roles the review recorded
		// (Epic 83.0 T5), as in the CLI report.
		df := reconcile.LoadDisagreements(dir, findings)
		if err := report.RenderMarkdownWithRoles(&buf, findings, df, report.ContestedReport{}, reconcile.ReadReviewerRoles(dir)); err != nil {
			return nil, ReportResult{}, err
		}
	} else if err := report.Render(&buf, findings, format); err != nil {
		return nil, ReportResult{}, err
	}
	return nil, ReportResult{Format: format, Content: buf.String()}, nil
}

// handleStatus reports a review's fan-out progress, read from manifest.json and
// the pool summary.json. A missing review is "not found"; a corrupt manifest is
// a structured error, never a guessed result (AC 04-04 Edge Case 6).
func (e *engine) handleStatus(ctx context.Context, _ *mcpsdk.CallToolRequest, in StatusArgs) (*mcpsdk.CallToolResult, StatusResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, StatusResult{}, err
	}
	dir, id, err := e.resolveReviewDir(in.IDOrPath)
	if err != nil {
		return nil, StatusResult{}, err
	}
	st, err := fanout.ReadReviewStatus(dir, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, StatusResult{}, fmt.Errorf("review not found: %s", id)
		}
		return nil, StatusResult{}, err
	}
	return nil, *st, nil
}

// handleMetrics renders the process-wide metrics registry in Prometheus text
// exposition format (Epic 4.4). The epic's AC4 named an HTTP /metrics endpoint,
// but atcr serve is a stdio JSON-RPC server with no HTTP listener, so metrics
// are surfaced as this tool instead (see the epic Clarifications). Metrics are
// cumulative since the server started.
//
// Security posture: this tool is unauthenticated by design. atcr serve binds
// only a stdio transport (server.go) — there is no network listener to reach it
// over — so process-local access IS the accepted control (epic Risk table +
// 2026-06-19 Clarification, which mark an HTTP /metrics listener out of scope).
// Token validation presupposes a networked transport that does not exist; add it
// only if such a transport is ever introduced.
func (e *engine) handleMetrics(ctx context.Context, _ *mcpsdk.CallToolRequest, _ MetricsArgs) (*mcpsdk.CallToolResult, MetricsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, MetricsResult{}, err
	}
	return nil, MetricsResult{Format: "prometheus", Content: metrics.DefaultRegistry.WritePrometheus()}, nil
}

// resolveReviewDir resolves the id_or_path anchor to an on-disk review directory
// and its id. An empty anchor falls back to .atcr/latest. A non-empty anchor is
// treated strictly as a review id and validated so a path separator, "..", an
// absolute path, or a leading dash can never escape .atcr/reviews/ — the MCP
// path-containment invariant (AC 04-03/04-04 Security). A missing or unusable
// latest pointer is the "no reviews found" error, wrapping ReadLatest's cause
// so a corrupt/tampered pointer is not misreported as absent.
func (e *engine) resolveReviewDir(idOrPath string) (dir, id string, err error) {
	id = idOrPath
	if id == "" {
		latest, lerr := fanout.ReadLatest(e.root)
		if lerr != nil {
			// Wrap rather than discard: ReadLatest distinguishes a missing file
			// from a corrupt/tampered pointer, and that cause must surface.
			return "", "", fmt.Errorf("no reviews found; run atcr_review first: %w", lerr)
		}
		id = latest
	} else if verr := fanout.ValidateReviewID(id); verr != nil {
		return "", "", fmt.Errorf("invalid review id %q: %w", id, verr)
	}
	return filepath.Join(fanout.ReviewsRoot(e.root), id), id, nil
}

// validateRangeArgs enforces the argument combinations gitrange.Options leaves
// to its callers: the CLI guarantees them in validateRangeFlags, and the MCP
// handlers are a second caller that must do the same. Without this, merge_commit
// alongside base+head is silently ignored (the explicit branch wins) and
// invalid pairings surface errors naming CLI flags that do not exist in the MCP
// arg vocabulary. The rules mirror validateRangeFlags: base-only is valid (head
// defaults to HEAD, the natural CI-gate invocation); head requires base. Errors
// are phrased in json field names (AC 04-04).
func validateRangeArgs(base, head, mergeCommit string) error {
	if mergeCommit != "" && (base != "" || head != "") {
		return fmt.Errorf("merge_commit cannot be combined with base or head")
	}
	if head != "" && base == "" {
		return fmt.Errorf("head requires base")
	}
	return nil
}

// changedFileCount counts the changed files in base..head via the payload
// package's single name-status call — atcr_range is a cheap pre-flight, so it
// must not materialize per-file diff bodies just to count them. The returned
// count is ignore-filtered: it excludes files matched by repo-root .gitignore
// or .atcrignore rules, matching the default review payload.
func changedFileCount(ctx context.Context, root, base, head string) (int, error) {
	return payload.ChangedFileCount(ctx, root, base, head)
}

// rangeError maps a resolution failure to a client-facing error, surfacing the
// not-a-repository case with the AC-mandated message (AC 04-04 Edge Case 3).
func rangeError(err error) error {
	if errors.Is(err, gitrange.ErrNotARepository) {
		return fmt.Errorf("not a git repository")
	}
	return fmt.Errorf("failed to resolve range: %w", err)
}

// failingFindings returns the reconciled findings that fail the gate as JSON
// records, so a failing gate can render them inline (AC 04-03 Scenario 7). It
// applies the SAME reconcile.IsFailing predicate the count uses — refuted
// excluded, out-of-scope excluded, and under requireVerified only VERIFIED — so
// the inline list never diverges from the pass/fail verdict (AC 05-02). The JSON
// records preserve their 1:1 order with res.Findings, so the merged finding's
// verification block (if any) rides along.
func failingFindings(res reconcile.Result, threshold string, requireVerified bool) []reconcile.JSONFinding {
	jsons := res.JSONFindings()
	out := make([]reconcile.JSONFinding, 0, len(jsons))
	for i, m := range res.Findings {
		if reconcile.IsFailing(m.Severity, m.Category, m.Verification, threshold, requireVerified) {
			out = append(out, jsons[i])
		}
	}
	return out
}

// handleVerify runs adversarial verification over a review's reconciled findings
// and returns the verdict tally plus an optional gate status. It shares the
// internal/verify.Verify orchestration with the `atcr verify` CLI, so MCP and
// CLI emit identical artifacts for the same input (AC 04-03/04-04). failOn /
// requireVerified are validated before any work; missing reconciled findings
// yields the same reconcile-first guidance as the CLI. A skeptic failure becomes
// an unverifiable verdict, never a handler error (AC 04-03 Error Scenario 3).
func (e *engine) handleVerify(ctx context.Context, _ *mcpsdk.CallToolRequest, in VerifyArgs) (*mcpsdk.CallToolResult, VerifyResult, error) {
	minSev, err := parseOptionalSeverity(in.MinSeverity)
	if err != nil {
		return nil, VerifyResult{}, err
	}
	threshold, err := parseOptionalSeverity(in.FailOn)
	if err != nil {
		return nil, VerifyResult{}, err
	}
	if in.RequireVerified && threshold == "" {
		return nil, VerifyResult{}, fmt.Errorf("requireVerified requires failOn")
	}

	dir, id, err := e.resolveReviewDir(in.IDOrPath)
	if err != nil {
		return nil, VerifyResult{}, err
	}

	reg, logMode, err := e.loadVerifyRegistry(in.RegistryPath)
	if err != nil {
		return nil, VerifyResult{}, err
	}

	redactor := e.registryRedactor(reg)
	ctx = callLogContext(ctx, logMode, redactor)
	res, err := verify.Verify(ctx, e.root, dir, reg, verify.Options{
		Fresh:       in.Fresh,
		Thorough:    in.Thorough,
		MinSeverity: minSev,
		// This path loads only the registry (no resolved Settings), so leave the
		// shared timeout at 0; EffectiveExecutorTimeoutSecs falls back to the 600s
		// default, keeping the executor call bounded.
		SharedTimeoutSecs: 0,
		// Scrub configured registry secrets from reproduced exec evidence before it
		// is persisted into findings.json (Epic 11.0), mirroring reviewContext's
		// log-sink redactor for the data artifact the sink never sees.
		Redactor: redactor,
	})
	if err != nil {
		if errors.Is(err, verify.ErrNoReconciledFindings) {
			return nil, VerifyResult{}, fmt.Errorf("no reconciled findings found in %s — run 'atcr reconcile' first", dir)
		}
		return nil, VerifyResult{}, err
	}

	out := VerifyResult{
		ReviewID:          id,
		VerdictCounts:     res.VerdictCounts,
		FindingsProcessed: res.FindingsProcessed,
		DurationMs:        res.DurationMs,
	}
	if threshold != "" {
		findings, ferr := reconcile.ReadReconciledFindings(dir)
		if ferr != nil {
			return nil, VerifyResult{}, ferr
		}
		n := reconcile.CountFailingJSON(findings, threshold, in.RequireVerified)
		out.GateStatus = &GateStatus{Pass: n == 0, FailingCount: n, FailOn: threshold}
	}
	return nil, out, nil
}

// handleDebate runs the cross-examination stage over a review's reconciled
// findings and returns the per-outcome tally plus an optional gate status. It
// shares the internal/debate.Debate orchestration with the `atcr debate` CLI and
// the `atcr review --debate` chain, so all three emit identical artifacts for the
// same input. failOn / requireVerified are validated before any work; missing
// reconciled findings yields the same reconcile-first guidance as the CLI. A seat
// failure becomes an unresolved item, never a handler error.
func (e *engine) handleDebate(ctx context.Context, _ *mcpsdk.CallToolRequest, in DebateArgs) (*mcpsdk.CallToolResult, DebateResult, error) {
	threshold, err := parseOptionalSeverity(in.FailOn)
	if err != nil {
		return nil, DebateResult{}, err
	}
	if in.RequireVerified && threshold == "" {
		return nil, DebateResult{}, fmt.Errorf("requireVerified requires failOn")
	}

	dir, id, err := e.resolveReviewDir(in.IDOrPath)
	if err != nil {
		return nil, DebateResult{}, err
	}

	reg, logMode, err := e.loadVerifyRegistry(in.RegistryPath)
	if err != nil {
		return nil, DebateResult{}, err
	}

	ctx = callLogContext(ctx, logMode, e.registryRedactor(reg))
	res, err := debate.Debate(ctx, e.root, dir, reg, debate.Options{SingleModel: in.SingleModel})
	if err != nil {
		if errors.Is(err, debate.ErrNoReconciledFindings) {
			return nil, DebateResult{}, fmt.Errorf("no reconciled findings found in %s — run 'atcr reconcile' first", dir)
		}
		return nil, DebateResult{}, err
	}

	out := DebateResult{
		ReviewID:   id,
		Selected:   res.Selected,
		Upheld:     res.Upheld,
		Overturned: res.Overturned,
		Split:      res.Split,
		Unresolved: res.Unresolved,
		Overflow:   res.Overflow,
		Withheld:   res.Withheld,
		DurationMs: res.DurationMs,
	}
	if threshold != "" {
		findings, ferr := reconcile.ReadReconciledFindings(dir)
		if ferr != nil {
			return nil, DebateResult{}, ferr
		}
		n := reconcile.CountFailingJSON(findings, threshold, in.RequireVerified)
		out.GateStatus = &GateStatus{Pass: n == 0, FailingCount: n, FailOn: threshold}
	}
	return nil, out, nil
}

// loadVerifyRegistry resolves the registry the verify stage selects skeptics
// from: an explicit registryPath when supplied, else the user/project merged
// registry the other handlers use (so a default verify call sees the same
// roster as review/reconcile). It also returns the call log's mode, which is the
// project's own setting whichever registry is used.
func (e *engine) loadVerifyRegistry(path string) (*registry.Registry, calllog.Mode, error) {
	if p := strings.TrimSpace(path); p != "" {
		// Absolute paths are rejected upfront because filepath.Join appends them
		// rather than replacing the base, so the canonical check below would
		// incorrectly allow "/etc/passwd" as root+"/etc/passwd".
		if filepath.IsAbs(p) {
			return nil, "", fmt.Errorf("invalid registryPath %q: must be a relative path within the project", path)
		}
		// Canonical containment: filepath.Clean resolves all .. segments so balanced
		// traversals like "a/.." (which don't contain "../" as a substring) are
		// caught regardless of how .. segments balance.
		cleanRoot := filepath.Clean(e.root)
		resolved := filepath.Clean(filepath.Join(e.root, p))
		if !strings.HasPrefix(resolved, cleanRoot+string(filepath.Separator)) {
			return nil, "", fmt.Errorf("invalid registryPath %q: must be a relative path within the project", path)
		}
		reg, err := registry.LoadRegistry(resolved)
		if err != nil {
			return nil, "", err
		}
		// An explicit registry works without a project config, so only its absence
		// is skipped: one that cannot be read may say log_calls: off.
		proj, err := registry.LoadProjectConfig(registry.DefaultProjectConfigPath(e.root))
		if errors.Is(err, os.ErrNotExist) {
			proj, err = &registry.ProjectConfig{}, nil
		}
		if err != nil {
			return nil, "", err
		}
		mode, err := callLogMode(proj)
		return reg, mode, err
	}
	cfg, err := fanout.LoadReviewConfig(e.root, registry.CLIOverrides{})
	if err != nil {
		return nil, "", err
	}
	mode, err := callLogMode(cfg.Project)
	return cfg.Registry, mode, err
}

// callLogMode is what proj has a tool call write to calls.jsonl: its log_calls,
// else meta.
func callLogMode(proj *registry.ProjectConfig) (calllog.Mode, error) {
	mode, err := calllog.ParseMode(proj.LogCalls)
	if err != nil {
		return "", fmt.Errorf("log_calls: %w", err)
	}
	return mode, nil
}

// registryRedactor scrubs the keys reg configures, secret-shaped tokens and
// absolute paths under the root.
func (e *engine) registryRedactor(reg *registry.Registry) *log.Redactor {
	root := e.root
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	return log.NewRedactor(root, fanout.RegistrySecretValues(reg)...)
}

// callLogContext sets the call log's mode for one verify or debate and the
// redactor it is scrubbed with. Without the redactor a full log would hold a
// configured key that a provider echoed back.
func callLogContext(ctx context.Context, mode calllog.Mode, redactor *log.Redactor) context.Context {
	ctx = calllog.WithMode(ctx, mode)
	return log.NewContext(ctx, log.WithRedactor(log.FromContext(ctx), redactor))
}

// parseOptionalSeverity canonicalizes an optional severity arg: "" (or
// whitespace) means unset; any other value must be a valid severity or it is a
// handler error (the threshold-validation order is unaffected by other flags).
func parseOptionalSeverity(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	return reconcile.ParseSeverity(s)
}

// unresolvedDigest fingerprints a routed record set so unresolved_stale can
// compare CONTENT rather than length.
//
// The fields are the routing identity — where the finding points, how it was
// graded, what it says, and why Tier 4 routed it. That is enough to tell one
// run's routing from another's, and it deliberately excludes the fields a
// JSON round-trip does not reproduce exactly, so the persisted copy of an
// UNCHANGED sidecar always digests equal to the in-memory records it was written
// from. A false "stale" would be worse than the missed same-count rewrite this
// replaces: it would tell every client its artifact was raced when nothing was.
//
// Order matters, and should: the sidecar preserves this run's routing order, so
// a reordering is a rewrite.
//
// Every string field goes through jsonRoundTripString, which is what makes
// "digests equal" mean "same routing" rather than "same routing AND every field
// was already valid UTF-8". One invalid byte anywhere in File, Severity, Problem
// or the reason would otherwise make the two sides disagree forever, reporting a
// concurrent rewrite to every client on every run of that review dir.
func unresolvedDigest(findings []reconcile.JSONFinding) string {
	h := sha256.New()
	for _, f := range findings {
		// hash.Hash.Write never returns an error.
		_, _ = fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s\x00%s\x00",
			jsonRoundTripString(f.File), f.Line, jsonRoundTripString(f.Severity),
			jsonRoundTripString(f.Problem), jsonRoundTripString(f.UnresolvedReason))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// jsonRoundTripString returns s as it reads AFTER the JSON round trip the sidecar
// makes: encoding/json replaces every invalid UTF-8 byte with U+FFFD on the way
// out, and that is the only transform a string field does not survive intact
// (the HTML and U+2028/U+2029 escapes are escapes in the JSON TEXT — decoding
// restores the original runes).
//
// One U+FFFD per invalid BYTE, matching encoding/json exactly.
// strings.ToValidUTF8 collapses a RUN of invalid bytes into a single
// replacement, so it does NOT agree with the artifact and cannot be used here.
// TestJSONRoundTripString_MatchesEncodingJSON pins this against the real
// encoder so the reimplementation cannot drift from it.
func jsonRoundTripString(s string) string {
	if utf8.ValidString(s) {
		return s // the overwhelmingly common path — no allocation
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			i++
			continue
		}
		b.WriteString(s[i : i+size])
		i += size
	}
	return b.String()
}
