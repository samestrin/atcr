// Package internal_test verifies the internal package layout and its
// dependency direction. Each internal package is a black box with a single
// responsibility; lower layers must never import higher ones.
package internal_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const modulePath = "github.com/samestrin/atcr"

// allowedInternalImports maps every top-level internal package to the set of
// internal packages it may import (subpackages inherit their top-level
// entry). Absence of a directory here fails the completeness check.
var allowedInternalImports = map[string][]string{
	"atomicfs":        {},
	"atomicwrite":     {"atomicfs"},
	"cache":           {"atomicfs"},                                                                                                                                                                                                   // diff cache leaf; atomicfs for atomic entry writes (epic 5.2)
	"stream":          {"metrics", "gitexec", "jsonrepair"},                                                                                                                                                                           // metrics: observability counters for a git-unavailable file index and indeterminate/unresolvable path validation (stdlib-only leaf, no cycle); gitexec: hardened `git ls-files` for BuildFileIndex (sprint 32.4); jsonrepair: last-try repair of a fenced findings value (epic 35.16.11.2.2.10)
	"gitrange":        {"gitexec"},                                                                                                                                                                                                    // gitexec: hardened git subprocess constructor (sprint 32.4)
	"webhook":         {"gitexec", "integrations", "registry", "log", "atomicfs"},                                                                                                                                                     // Epic 49.0: the `atcr webhook` daemon core; gitexec: hardened git that fetches refs/pull/<n>/head of an allowlisted checkout into a throwaway worktree (checkout.go); integrations: Slack request verification and event parsing for the listener (server.go); registry: the webhook listen/body-cap/timeout defaults; log: the shared secret and token-shape redactor that scrubs finding titles before a Slack reply (review.go); atomicfs: the auto-fix state file's fsynced 0600 write through WriteFileAtomicWith (epic 87.0 T2); atomicfs imports no internal package, so the edge is downward and cycle-free
	"gitexec":         {},                                                                                                                                                                                                             // shared hardened git subprocess wrapper (GIT_CONFIG_NOSYSTEM/GLOBAL); os/exec-only leaf, imports no internal package (sprint 32.4)
	"security":        {},                                                                                                                                                                                                             // repo-relative protected-path blocklist (pathguard.IsProtectedPath); path/filepath + strings only, imports no internal package (sprint 32.4)
	"sast":            {},                                                                                                                                                                                                             // epic 50.0: SAST Runner interface + SARIF 2.1.0 reader that confines finding paths to the scan root; stdlib-only leaf, imports no internal package
	"log":             {},                                                                                                                                                                                                             // single diagnostic sink; stdlib-only (epic 4.0)
	"errors":          {},                                                                                                                                                                                                             // error-classification taxonomy; stdlib-only (epic 4.0)
	"registry":        {"stream", "atomicfs"},                                                                                                                                                                                         // stream is the canonical zero-dependency severity leaf (epic 3.5); atomicfs: WritePersonaStamp writes .atcr/personas/.stamp.json by an atomic temp-file write (epic 35.16.16) — atomicfs imports no internal package, so the edge is downward and cycle-free
	"tools":           {"sandbox", "gitexec"},                                                                                                                                                                                         // sandbox: run_tests/run_script execute in the container backend (epic 11.0, opt-in --exec); gitexec: hardened git for the snapshot/worktree helper (sprint 32.4)
	"sandbox":         {"log"},                                                                                                                                                                                                        // container-isolated executor for --exec reproduction; log: structured audit line per sandbox run (epic 11.0)
	"repro":           {"reconcile", "sandbox"},                                                                                                                                                                                       // 2-run determinism + evidence_exec write-back: runs the sandbox, stamps reconcile findings (epic 11.0)
	"pathutil":        {},                                                                                                                                                                                                             // epic 43.0: the `~` display pair (RelHome / ExpandHome) behind cli's relHome and expandHome; home is passed in as a resolver so cli keeps its homeUserDir seam; stdlib-only leaf
	"metrics":         {},                                                                                                                                                                                                             // in-process metrics collector; stdlib-only leaf (epic 4.4)
	"jsonrepair":      {},                                                                                                                                                                                                             // last-try syntax repair of model-reply JSON plus its synthetic fixture corpus; stdlib-only leaf (epic 35.16.11.2.2.10)
	"version":         {},                                                                                                                                                                                                             // build-version holder (atcr_version in the leaderboard submission); stdlib-only leaf, no imports (epic 10.0)
	"circuitbreaker":  {"metrics"},                                                                                                                                                                                                    // per-provider breaker; pushes state to the metrics gauge (epic 4.5)
	"validation":      {},                                                                                                                                                                                                             // user-input validators; stdlib-only leaf (epic 4.3)
	"modelslug":       {},                                                                                                                                                                                                             // epic 35.17 AC6: the one validator for the unhashed model slug in the outbound telemetry payloads; stdlib-only leaf so scorecard and telemetry share it without either importing the other
	"timewindow":      {},                                                                                                                                                                                                             // the one grammar behind every --since-style window flag (Nd/Nw/Nm plus "all"); stdlib-only leaf so both history and scorecard can share it without either depending on the other
	"history":         {"stream", "timewindow"},                                                                                                                                                                                       // Epic 19.0: parses pool findings.txt via stream.ParseSource to persist the append-only finding-history ledger; stream is the zero-dependency findings leaf
	"localdebt":       {"history", "reconcile", "fanout", "registry", "validation", "gitexec"},                                                                                                                                        // Epic 20.1: .atcr/debt/ append-only public TD store; imports history for FindingID identity only (not its .planning/-scoped storage), mirrors the scorecard ledger mechanics. reconcile + fanout (sprint 35.13 T6): PersistForReconcile is the ONE persistence bridge both `atcr reconcile` and the MCP atcr_reconcile handler call, so it consumes reconcile.Result and fanout.ReadPoolSummary/ReadManifest directly — the exact shape and rationale of scorecard's own {llmclient, reconcile, fanout, version} entry below. Acyclic: neither reconcile nor fanout imports localdebt. Duplicating the bridge into internal/mcp instead would let the two entry points diverge, which is the defect this closes. registry + validation (epic 92 T4): StoreDir, the ONE store resolver every reader and the writer call, reads debt.store from .atcr/config.yaml and the user registry through registry's permissive readers, and guards a user-tier path with validation.FilePath, the check --store already gets. Acyclic: neither registry nor validation imports localdebt. gitexec (epic 93 T1): the per-item locks (itemlock.go) push and read refs on the store remote, and gitexec is the one hardened constructor every host git subprocess must go through (its AC4 invariant). gitexec imports no internal package, so the edge is downward and cycle-free
	"audit":           {"stream"},                                                                                                                                                                                                     // Epic 19.1: parses pool findings.txt via stream.ParseSource to summarize findings-by-severity into the append-only per-run audit ledger; stream is the zero-dependency findings leaf
	"payload":         {"gitrange", "atomicfs", "log", "gitexec", "stream", "cache", "astgroup", "semindex", "sast", "security"},                                                                                                      // log: single diagnostic sink, injected via context (epic 4.0 phase 4.1); gitexec: hardened git diff/show subprocess (sprint 32.4); stream: BuildFileIndex git ls-files tracked-file enumeration for the --all/--dir baseline scan walker (fullrepo.go, sprint 35.0); cache: HashText "sha256:<hex>" digest for the incremental file-hash skip (fullrepo.go/filehash.go, sprint 35.0 — format reuse only, NOT cache.Store); astgroup: HEAD-tree skeleton extraction + McCabe score for per-file payload escalation (skeleton.go, epic 35.1) — astgroup imports no internal package, so the edge is strictly downward and cycle-free, and reconcile already depends on it for the same reason; semindex: the optional similarity-snippet tier beneath the 35.16.8 pre-fetch (epic 35.16.12) — semindex imports only {log, metrics}, so the edge is downward and cycle-free; sast: SASTBlock renders the scanner's findings as the fenced reviewer-prompt section (epic 50.0); sast is a stdlib-only leaf, so the edge is downward and cycle-free; security: IsCredentialPath keeps .env and key files out of every payload (EST-8260); security imports no internal package, so the edge is downward and cycle-free
	"semindex":        {"log", "metrics"},                                                                                                                                                                                             // epic 35.16.12: the one seam onto an external embedding endpoint + qdrant collection; stdlib net/http plus log (failure line via context) and metrics (configured-but-unreachable counter), both stdlib-only leaves, so it stays a leaf
	"llmclient":       {"registry", "errors", "circuitbreaker", "payload", "log"},                                                                                                                                                     // circuitbreaker: per-provider fail-fast on the API call path (epic 4.5); payload: ScanPayloadContext/RedactSecrets for the outbound secret_guard scan in Chat (epic 106.2 T1; payload imports no llmclient path, so the edge is cycle-free); log: the context logger that carries its warnings
	"hookobs":         {"llmclient", "circuitbreaker", "registry"},                                                                                                                                                                    // Epic 35.0: model-invocation observation seam. Sits below cli/fanout/verify/debate/mcp so each can wrap its client or stamp call identity; It imports three packages: llmclient for the call signatures it decorates, circuitbreaker for the logical provider name it reads off the context, and registry for ThinkingDeclared, which gates the ThinkingStyle echo (epic 35.16.11.2.2.3; llmclient already imports registry, and registry imports only stream, so the edge is downward). Imports nothing above llmclient/circuitbreaker, so any current or future call site can use it without a cycle.
	"calllog":         {"hookobs", "log"},                                                                                                                                                                                             // Epic 186: local per-call model log. hookobs: the Observer it implements and the Invocation it records (types only, held by its import test); log: the redactor on the context
	"calltrace":       {},                                                                                                                                                                                                             // Epic 186.2: totals a review's calls.jsonl for `atcr trace`; stdlib-only leaf that names the log's fields itself, because calllog reaches net/http through hookobs
	"doctor":          {"llmclient", "registry", "payload", "stream", "quickstart"},                                                                                                                                                   // stream: the response_format probe judges a reply with the review engine's own ParseModelOutput/IsNoFindings, so "parseable" means what a real review accepts (sprint 35.16.11.2.1); stream imports metrics/gitexec (internal) plus the published reconcile module, and registry already depends on it, so the edge is downward and cycle-free (but see CLAUDE.md's GOWORK=off pin rule for the nested module). payload: ResolveContextWindow is the single source of truth for the declaration -> static table -> default chain, so the pre-flight WINDOW column reports the window the review will ACTUALLY size against (epic 35.16.5.1 TD). Re-deriving it here would let the diagnostic and the behavior it diagnoses drift, which is the whole failure the column exists to catch. Strictly downward and cycle-free: payload imports no package above it and never imports doctor. quickstart: the model check (epic 175) fetches /models through quickstart.FetchModels, the one fetcher quickstart and doctor share, and picks the replacement with SelectFamilies over the manifest's families; quickstart imports only the modelslug leaf and never doctor, so the edge is downward and cycle-free
	"fanout":          {"llmclient", "registry", "stream", "payload", "tools", "log", "metrics", "circuitbreaker", "validation", "atomicfs", "cache", "gitexec", "hookobs", "semindex", "sast", "atomicwrite", "sandbox", "security"}, // security: RefuseSymlinkUnder refuses a symlinked .atcr/reviews before a review dir is created (EST-8260); stdlib-only leaf; // sandbox: the Playwright browser backend runs the model-written spec only through a sandbox.Backend (epic 36.0.1); sandbox imports only {log}, so the edge is downward and cycle-free; atomicwrite: the visual-spec author writes e2e/felix-<run id>.spec.ts with the shared group-write helper verify/debate already import (epic 36.0.2); stdlib-only leaf, so the edge is downward and cycle-free; semindex: builds the optional similarity retriever from the resolved context_prefetch.semantic block, since payload must not import registry (epic 35.16.12.1); semindex imports only {log, metrics}, so the edge is downward and cycle-free; hookobs: attaches the agent identity to the call context at the same chokepoint as the circuit-breaker provider, so an audit observer can attribute an invocation to a persona (epic 35.0); gitexec: hardened `git rev-parse` in resolveHeadSHA (sprint 32.4); // log: WithAgent per-agent correlation (epic 4.0 phase 4.2); metrics: fan-out instrumentation (epic 4.4); circuitbreaker: provider threaded onto the call context (epic 4.5); validation: engine-level --output-dir system-path reject for non-CLI callers (stdlib-only leaf); atomicfs: CopyPath for the EXDEV copy-fallback in backupExisting's crash-safe swap, the shared low-level fs leaf reconcile/verify already import (epic 4.7.1); cache: diff-cache replay on the single-shot review path (epic 5.2); sast: PrepareReview runs the optional SAST pre-filter through sast.Runner (epic 50.0); stdlib-only leaf
	"reconcile":       {"stream", "atomicfs", "astgroup", "metrics", "llmclient", "history", "sast"},                                                                                                                                  // history (epic 35.16.11.3 T1): FindingID stamps the wire id on each findings.json record — the SAME function localdebt.StampID uses, so the stream id equals the stored debt id; re-deriving the hash here is the drift that would break that equality. Cycle-free: history imports only {stream, timewindow}, neither reaches internal/reconcile. astgroup: AST-isomorphism grouper wired as the primary clustering signal (epic 13.1); metrics: observability counter for a Tier 4 symbol index that could not be built (epic 35.16.6.5) — the SAME case stream carries metrics for, one layer down: when Tier 4 is silently off every lookup reports "could not check", nothing is ever routed to the sidecar, and the run is indistinguishable from a healthy one. metrics is a stdlib-only leaf importing no internal package, so the edge is strictly downward and cycle-free; llmclient (sprint 35.16.11.2.2.4, TD internal/reconcile/justification.go:322): buildAnchorIndex must exclude the lines of a leading inline-reasoning run, or a file:line the model wrote in a DISCARDED draft outranks the real prose and is published as the reviewer justification. llmclient is the repo'"'"'s ONE owner of what a think tag looks like (SplitThink), and re-deriving the rule here is the drift that rule exists to prevent. Cycle-free: llmclient imports {registry, errors, circuitbreaker} and nothing in that closure reaches internal/reconcile. Narrower alternative, deliberately not taken here: move the two pure tag helpers (strings+unicode only) into a stdlib-only leaf both packages import — the right shape, but it relocates a security-critical API used by six packages and belongs with TD internal/llmclient/think.go:113, which asks the same "who owns the walker" question; sast (epic 50.0 T4): RunReconcile reads the review dir's sast.json through sast.ReadReport, the one reader that re-checks the sidecar's paths and scanner name, and merges the scanner findings into the reconciled report. sast is a stdlib-only leaf, so the edge is downward and cycle-free
	"scorecard":       {"llmclient", "reconcile", "fanout", "version", "timewindow", "modelslug"},                                                                                                                                     // version: atcr_version stamped into the public submission envelope (epic 10.0)
	"telemetrytest":   {"telemetry"},                                                                                                                                                                                                  // Epic 35.12 TD: shared test-suite hermeticity guard (consent-env pin + transport interceptor); an ordinary package because a _test.go symbol cannot cross a package boundary, so cli and cmd/atcr can both import it. Imported only by _test.go files, never linked into the shipped binary.
	"telemetry":       {"log", "version", "modelslug"},                                                                                                                                                                                // Sprint 28.0: fire-and-forget usage-ping client; log: debug-level swallowed-failure logging via context (stdlib net/http otherwise)
	"threatmap":       {"llmclient", "payload", "registry"},                                                                                                                                                                           // Epic 37.0 T2: the threat-model mapper; one call to the agent settings.threat_map.agent names, prompt rendered from its persona
	"tddedupe":        {"stream", "reconcile"},                                                                                                                                                                                        // Epic 110 T2: reads td-dedupe reviewer streams; v1/v2 through ParseSource, categories through CanonicalCategory (D2); reconcile: adapter.ToFinding
	"personas":        {"registry", "payload", "gitexec", "modelslug"},                                                                                                                                                                // community persona lifecycle: validates fetched YAML via registry.ValidateAgentYAML; built-in roster from top-level personas/ (non-internal) (epic 9.0); payload: TemplateFixtureRunner calls RenderPrompt to validate built-in templates against embedded fixtures (TD-012); gitexec: hardened git for runGit/gitHasStagedChanges (sprint 32.4); modelslug: the shared pre-release token list (epic 175)
	"report":          {"stream", "reconcile"},
	"ghaction":        {"reconcile"},                                                                                                                                                                     // GitHub Action renderer/client: reads reconciled findings, posts check runs (epic 7.3)
	"integrations":    {},                                                                                                                                                                                // external chat/ticketing inbound verification and parsing; stdlib only (epic 49.0)
	"verify":          {"reconcile", "stream", "registry", "fanout", "payload", "tools", "llmclient", "hookobs", "atomicfs", "atomicwrite", "log", "sandbox", "repro", "jsonrepair", "metrics"},          // hookobs: skeptic + fix-executor clients are observed for the enterprise audit trail (epic 35.0); log: skeptic-failure routing (epic 4.0 phase 4.2); atomicwrite: shared group-write helper; sandbox: --exec backend resolution + dispatcher wiring (epic 11.0); repro: evidence_exec write-back stamping (epic 11.0); jsonrepair: second-pass repair of skeptic verdict candidates; metrics: atcr_json_repaired_total{lane="verdict"} (epic 35.16.11.2.2.10). Both are stdlib-only leaves, so the edges are downward and cycle-free
	"debate":          {"reconcile", "stream", "registry", "fanout", "payload", "tools", "llmclient", "hookobs", "atomicfs", "atomicwrite", "log"},                                                       // hookobs: seat clients are observed for the enterprise audit trail (epic 35.0); cross-examination stage; mirrors verify's harness; atomicwrite shared group-write helper (epic 6.0)
	"mcp":             {"gitrange", "payload", "registry", "llmclient", "fanout", "stream", "reconcile", "report", "verify", "debate", "scorecard", "localdebt", "log", "metrics", "hookobs", "calllog"}, // localdebt (sprint 35.13 T6): handleReconcile persists through the same localdebt.PersistForReconcile bridge the CLI calls, closing the MCP-never-persists boundary (TD-002); mirrors the scorecard edge immediately above it in the handler
	"benchmarkimport": {"benchmark", "gitexec"},                                                                                                                                                          // authoring-time aacr-bench → standard-v1 ingestion; benchmark for the Manifest/Case contract it emits against, gitexec for the hardened clone fallback (epic 35.16.2)
	"benchmark":       {"scorecard", "version", "gitexec"},                                                                                                                                               // standard-suite contract + suite-tagged submission envelope; reuses scorecard.PublicRecord for one public reviewer schema, version for atcr_version (epic 10.0); gitexec: repo-state-v1 materializes each case into a real git repository so the review RANGE — and with it the claim ledger and pre-fetching this tier measures — exists at all (epic 35.16.10), the same hardened-git edge benchmarkimport already carries
	"astgroup":        {},                                                                                                                                                                                // AST-isomorphism grouper: wazero host + embedded .wasm parsers; imports the external reconcile library (Grouper seam) + wazero only, no internal package (epic 13.1)
	"quickstart":      {"modelslug"},                                                                                                                                                                     // `atcr quickstart` data layer: synthetic manifest + registry.yaml/workflow generators + refresh transform; stdlib + embed, plus the modelslug leaf for its pre-release token list (epic 16.0, epic 175)
	// autofix is the --auto-fix local write-path (Sprint 17.0). apply.go wraps
	// go-gitdiff behind ApplyPatch and consumes payload.FileEntry (input shape)
	// and atomicfs (crash-safe backup + atomic write); revert.go (Phase 3) builds
	// on the same two, plus log for the AC 03-04 restore-failure contract — a
	// failed restore is both Warn-logged (operational visibility) and returned as
	// a hard error, mirroring fanout's restorePriorBackup Warn-not-swallow precedent.
	// security (Sprint 32.4): applyOne's fail-closed workspace-integrity gate calls
	// security.IsProtectedPath before writing, refusing protected host-execution/
	// config paths (Host Trust Transposition defense).
	"autofix": {"payload", "atomicfs", "log", "security"},
	// integration holds only end-to-end _test.go files (no production code).
	// The dependency-direction walk skips _test.go, so this entry exists to
	// satisfy the allowlist-completeness check; it records the packages those
	// tests exercise (epic 4.0 phase 5.2).
	"integration": {"fanout", "llmclient", "log", "errors", "registry", "mcp"},
}

// repoRoot walks up from the working directory to the directory containing
// go.mod. Robust under -trimpath, unlike runtime.Caller paths.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent, "go.mod not found above working directory")
		dir = parent
	}
}

// internalImports walks internal/<name> recursively and returns, per Go file
// (including _test.go files and files behind build tags), the union of all
// import paths. Parsing with go/parser ImportsOnly sidesteps host build
// constraints entirely.
func internalImports(t *testing.T, root, name string) []string {
	t.Helper()
	pkgDir := filepath.Join(root, "internal", name)
	seen := map[string]bool{}
	fset := token.NewFileSet()

	err := filepath.WalkDir(pkgDir, func(path string, d os.DirEntry, err error) error {
		require.NoError(t, err)
		if d.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		// The dependency-direction rule governs production code only: test
		// files do not ship and cannot create production import cycles, and
		// cross-boundary test imports are how enum-parity tests (e.g.
		// registry's TestPayloadModeEnumParity) detect drift between packages
		// the boundary keeps apart.
		if strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		require.NoError(t, perr, "every Go file under internal/%s must parse", name)
		for _, imp := range f.Imports {
			p, uerr := strconv.Unquote(imp.Path.Value)
			require.NoError(t, uerr)
			seen[p] = true
		}
		return nil
	})
	require.NoError(t, err, "internal/%s must exist", name)

	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// TestExecEligibility_GrantedOnlyByFanoutAndVerify locks the closed caller set
// for tools.WithExecEligibility (Epic 11 exec gate). The function must stay
// exported (context-key pattern, like WithRefusalLogger), but granting exec
// eligibility is a trust-surface decision: only the fan-out loop and the verify
// evidence stage are authorized to call it. Any other production package
// referencing it widens the surface the structural exec gate aims to narrow and
// must be reviewed before this allowlist is extended.
func TestExecEligibility_GrantedOnlyByFanoutAndVerify(t *testing.T) {
	root := repoRoot(t)
	const ident = "WithExecEligibility"
	authorized := []string{
		filepath.Join("internal", "fanout"),
		filepath.Join("internal", "verify"),
	}
	toolsPkg := filepath.Join("internal", "tools") // defines the function; not a caller
	var offenders []string

	for _, base := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, base), func(path string, d os.DirEntry, err error) error {
			require.NoError(t, err)
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, rerr := filepath.Rel(root, path)
			require.NoError(t, rerr)
			dir := filepath.Dir(rel)
			if dir == toolsPkg || strings.HasPrefix(dir, toolsPkg+string(filepath.Separator)) {
				return nil
			}
			data, rerr := os.ReadFile(path)
			require.NoError(t, rerr)
			if !strings.Contains(string(data), ident) {
				return nil
			}
			for _, auth := range authorized {
				if dir == auth || strings.HasPrefix(dir, auth+string(filepath.Separator)) {
					return nil
				}
			}
			offenders = append(offenders, rel)
			return nil
		})
		require.NoError(t, err)
	}

	assert.Empty(t, offenders,
		"tools.WithExecEligibility may only be referenced by internal/fanout and internal/verify; "+
			"a new caller widens the exec trust surface and must be reviewed: %v", offenders)
}

func TestInternalPackages_AllowlistIsComplete(t *testing.T) {
	root := repoRoot(t)
	entries, err := os.ReadDir(filepath.Join(root, "internal"))
	require.NoError(t, err)

	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	keys := make([]string, 0, len(allowedInternalImports))
	for k := range allowedInternalImports {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, keys, dirs,
		"every internal/ directory must have an allowlist entry and vice versa")
}

func TestInternalPackages_AllowlistIsAcyclic(t *testing.T) {
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var visit func(string) bool
	visit = func(n string) bool {
		color[n] = gray
		for _, dep := range allowedInternalImports[n] {
			switch color[dep] {
			case gray:
				return false
			case white:
				if !visit(dep) {
					return false
				}
			}
		}
		color[n] = black
		return true
	}
	for n := range allowedInternalImports {
		if color[n] == white {
			assert.True(t, visit(n), "allowlist contains a dependency cycle through %s", n)
		}
	}
}

func TestInternalPackages_DependencyDirection(t *testing.T) {
	root := repoRoot(t)
	for name, allowed := range allowedInternalImports {
		t.Run(name, func(t *testing.T) {
			allowedSet := map[string]bool{}
			for _, a := range allowed {
				// A package may import its own subpackages and itself-adjacent
				// internal targets named in the allowlist.
				allowedSet[a] = true
			}
			for _, imp := range internalImports(t, root, name) {
				if imp != modulePath && !strings.HasPrefix(imp, modulePath+"/") {
					continue // stdlib or third-party
				}
				assert.False(t, imp == modulePath,
					"internal/%s must not import the module root package", name)
				assert.False(t, imp == modulePath+"/cmd" || strings.HasPrefix(imp, modulePath+"/cmd/"),
					"internal/%s must not import cmd packages (imports %s)", name, imp)

				rest, ok := strings.CutPrefix(imp, modulePath+"/internal/")
				if !ok {
					// Non-internal in-module packages (currently only
					// personas/, embedded data) are deliberately importable
					// from anywhere.
					continue
				}
				top := rest
				if i := strings.Index(rest, "/"); i >= 0 {
					top = rest[:i]
				}
				if top == name {
					continue // own subpackage
				}
				assert.True(t, allowedSet[top],
					"internal/%s imports %s which is not in its allowlist", name, imp)
			}
		})
	}
}
