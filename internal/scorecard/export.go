package scorecard

import (
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/samestrin/atcr/internal/version"
)

// ErrNoExportRecords is returned by Export when no record survives the filters
// (or the store is empty). The CLI maps it to exit 1 and prints the canonical
// user-facing guidance (AC 04-04); callers write no output on this path.
var ErrNoExportRecords = errors.New("no records match the export filters")

// ErrNoCurrentEraRecords is returned when the caller's filters DID match records
// but every one of them was written under a raised_denominator this binary does
// not implement, so the era pass excluded them all.
//
// It is separate from ErrNoExportRecords because the two states call for opposite
// operator actions. "No records match the export filters" tells the operator to
// widen --since or drop --model/--persona; here that advice cannot work — the
// records are inside the window and the filters selected them. The store was
// written by a newer atcr, and the fix is to upgrade this binary (or export from
// the one that wrote it), not to change the query.
var ErrNoCurrentEraRecords = errors.New("no records remain after the raised_denominator era filter: every selected record carries a raised_denominator this atcr does not implement — upgrade atcr (or export with the version that wrote the store); a hand-edited or benchmark-stamped denominator reads the same way")

// SubmissionSchema is the version of the PUBLIC leaderboard submission format
// (Epic 10.0). It is intentionally decoupled from the on-disk store's
// SchemaVersion: the local record format and the public submission format evolve
// independently, so bumping one must not silently change the other.
//
// The constant is SHARED: both ExportEnvelope (production `leaderboard --export`)
// and benchmark.Submission (`benchmark export`) stamp it, so a bump made for one
// producer versions the other. Version 2 is such a bump — it was made for the
// benchmark side, which gained suite_case_ids/reviewer_coverage in epic 35.16.6.2.
//
// The bump is ADDITIVE on both producers: no field of ExportEnvelope or
// PublicRecord has ever been renamed, retyped, or removed.
//
// It is NOT true that a version-2 submission differs from a version-1 one only in
// this integer — that held when the bump landed and stopped holding in epic
// 35.16.6.8, which added raised_denominator to PublicRecord. The constant did not
// move for it, deliberately: the addition is additive, and moving the version
// would make every board pinned to 2 reject every new submission — an outage
// where the defect is a legibility gap. See the "Schema versioning" section of
// docs/scorecard.md for the consumer-side coordination note.
const SubmissionSchema = 2

// PublicRecord is one aggregated reviewer row of the public submission schema,
// matching the Epic 10.0 spec JSON exactly. It is an allowlist: only these fields
// are ever emitted, so anything not here (run_id, paths, hostnames, keys, raw
// token/cost/count internals) cannot leak. SurvivedSkepticRate and
// CostPerCorroboratedFindingUSD are omitempty fields — a nil pointer omits the
// key, which distinguishes "no verification ran for this group" / "cost-per is
// undefined because nothing corroborated" (key absent) from a real value that
// happens to be 0.0 (key present, e.g. "every finding was refuted" or "reviewer
// was genuinely free").
type PublicRecord struct {
	Model                         string   `json:"model"`
	Persona                       string   `json:"persona"`
	Runs                          int      `json:"runs"`
	FindingsRaisedAvg             float64  `json:"findings_raised_avg"`
	CorroborationRate             float64  `json:"corroboration_rate"`
	SurvivedSkepticRate           *float64 `json:"survived_skeptic_rate,omitempty"`
	CostPerCorroboratedFindingUSD *float64 `json:"cost_per_corroborated_finding_usd,omitempty"`
	LatencyP50MS                  int64    `json:"latency_p50_ms"`
	// RaisedDenominator says which definition of "findings raised" produced this
	// row's FindingsRaisedAvg and CorroborationRate. See RaisedDenominatorCurrent
	// for the values.
	//
	// WHY IT IS ON THE RECORD AND NOT THE ENVELOPE: this is the one type the two
	// public producers actually share. ExportEnvelope and benchmark.Submission are
	// separate structs that happen to stamp the same SubmissionSchema constant, so
	// a field added to the envelope reaches one producer only; a field added here
	// reaches both, which is the point — a benchmark submission and a production
	// submission are ranked on the same board and must be comparable on the same
	// terms. It is also where the field belongs semantically: the era describes
	// how THESE numbers were computed.
	//
	// WHY NOT submission_schema: the rate's meaning changed while no field was
	// renamed, retyped, or removed. Moving the schema version would make every
	// board pinned to the current one reject every new submission — an outage
	// where the actual defect is a legibility gap. Additive-only, per the rule the
	// schema-2 bump established.
	//
	// Not omitempty: a submission that does not say which definition it used is
	// exactly the ambiguity this exists to remove, so the key is always present.
	RaisedDenominator int `json:"raised_denominator"`
}

// ExportEnvelope is the top-level public submission document (Epic 10.0 spec).
// The active filters are deliberately NOT echoed: they would leak query
// parameters about the submitter's local dataset, and a public submission is
// defined as an aggregate over the selected slice, not a description of the query.
type ExportEnvelope struct {
	SubmissionSchema int            `json:"submission_schema"`
	AtcrVersion      string         `json:"atcr_version"`
	SubmittedAt      string         `json:"submitted_at"`
	Reviewers        []PublicRecord `json:"reviewers"`
}

// reviewerAcc accumulates the raw per-run inputs for one (persona, model) group.
// The public per-reviewer metrics are derived ONLY at finalize() time: an average
// (findings_raised_avg), a median (latency_p50_ms), and a ratio-of-totals
// (cost_per_corroborated, corroboration_rate) cannot be composed from per-run
// PublicRecords without bias, so aggregation works from raw records and the
// public row is computed once at the end. persona/model are scrubbed at ingestion
// (the single anonymization point), so finalize() never re-scrubs.
//
// Records are bucketed by era (the byEra map), not summed flat: the era pass keys
// on strings.ToLower(Reviewer) while this accumulator keys on the scrubbed
// (persona, model) pair, so two identities differing only by a non-printing rune
// form ONE group here but TWO era groups there. When such a group ends up
// holding two definitions, finalize() computes from the newest era's bucket
// alone — a blended sum stamped with one label is the defect raised_denominator
// exists to prevent, and the era pass cannot catch it at this key.
type reviewerAcc struct {
	persona string
	model   string
	// raisedDenominator is the newest FindingsRaised definition seen in this
	// group; it rides onto the public row so a board can tell two submitters'
	// numbers apart when they were computed under different rules, and it selects
	// the bucket finalize() reads.
	raisedDenominator int
	byEra             map[int]*eraAcc
}

// eraAcc holds one definition's worth of raw sums inside a reviewerAcc group.
type eraAcc struct {
	runs            int
	raisedTotal     int
	corroborated    int
	costTotal       float64
	costCorrob      int // corroborated findings of the usage-reported runs costTotal covers
	latencies       []int64
	verified        int
	refuted         int
	storedRates     []float64
	hasVerification bool
}

func (a *reviewerAcc) add(r Record) {
	d := raisedDenominatorOf(r)
	if d > a.raisedDenominator {
		a.raisedDenominator = d
	}
	if a.byEra == nil {
		a.byEra = make(map[int]*eraAcc)
	}
	e := a.byEra[d]
	if e == nil {
		e = &eraAcc{}
		a.byEra[d] = e
	}
	e.runs++
	e.raisedTotal += clampNonNeg(r.FindingsRaised)
	e.corroborated += clampNonNeg(r.FindingsCorroborated)
	// Usage-gated, as in Aggregate: see usageReported.
	if usageReported(r) {
		e.costTotal = clampNonNegF(e.costTotal + clampNonNegF(r.CostUSD))
		e.costCorrob += clampNonNeg(r.FindingsCorroborated)
		e.latencies = append(e.latencies, clampNonNeg64(r.LatencyMS))
	}
	// Any verification pointer present marks the group as verified; the counts
	// sum only over the runs that actually carried verification data.
	if r.FindingsVerified != nil {
		e.verified += clampNonNeg(*r.FindingsVerified)
		e.hasVerification = true
	}
	if r.FindingsRefuted != nil {
		e.refuted += clampNonNeg(*r.FindingsRefuted)
		e.hasVerification = true
	}
	if r.SurvivedSkepticRate != nil {
		e.storedRates = append(e.storedRates, clampRate(*r.SurvivedSkepticRate))
		e.hasVerification = true
	}
}

func (a *reviewerAcc) finalize() PublicRecord {
	e := a.byEra[a.raisedDenominator]
	if e == nil {
		e = &eraAcc{} // unreachable through add(); keeps a zero-value acc safe
	}
	pr := PublicRecord{
		Model:             a.model,
		Persona:           a.persona,
		Runs:              e.runs,
		FindingsRaisedAvg: avgPerRun(e.raisedTotal, e.runs),
		CorroborationRate: clampRate(ratio(e.corroborated, e.raisedTotal)),
		LatencyP50MS:      medianInt64(e.latencies),
		RaisedDenominator: a.raisedDenominator,
	}
	pr.CostPerCorroboratedFindingUSD = costPer(e.costTotal, e.costCorrob)
	// Emit the rate ONLY when real verdict data backs it. hasVerification merely
	// records that some verification pointer was present; a degenerate record can
	// carry zero counts AND no stored rate (verified+refuted==0, storedRates empty),
	// in which case there is no rate to report and the key must stay absent — a 0.0
	// here would be indistinguishable from a genuine all-refuted rate.
	if e.hasVerification && (e.verified+e.refuted > 0 || len(e.storedRates) > 0) {
		// Count-based aggregation (verified/(verified+refuted)) is authoritative
		// when verdict counts are present — AC 01-05 EC3 (rate from totals, not an
		// average of per-run rates). Only when NO counts survive in the group (a
		// corrupt/partial record carrying a rate pointer but nil count pointers, a
		// shape the public Record type permits) do we fall back to the mean of the
		// stored rates, rather than forcing ratio(0,0)=0 and silently zeroing a real
		// public value.
		var rate float64
		if e.verified+e.refuted > 0 {
			rate = clampRate(ratio(e.verified, e.verified+e.refuted))
		} else {
			sum := 0.0
			for _, v := range e.storedRates {
				sum += v
			}
			rate = clampRate(sum / float64(len(e.storedRates)))
		}
		pr.SurvivedSkepticRate = &rate
	}
	return pr
}

// AnonymizeRecord maps one internal Record to a single-run PublicRecord, scrubbing
// the persona/model identities and deriving the public metrics as if the record
// were a one-run group (avg == its raised, p50 == its latency, cost-per ==
// cost/corroborated). It shares the reviewerAcc finalize path so the allowlist
// and the derivation math live in exactly one place.
func AnonymizeRecord(raw Record) PublicRecord {
	a := reviewerAcc{persona: scrubField(raw.Reviewer), model: scrubField(raw.Model)}
	a.add(raw)
	return a.finalize()
}

// ScrubPublicRecord re-applies the identity-field scrub to the two string fields
// a PublicRecord carries (Model, Persona). It exists for callers that wrap an
// externally-supplied PublicRecord into a public artifact WITHOUT having gone
// through AnonymizeRecord's ingestion scrub — notably benchmark.BuildSubmission,
// which consumes a hand-suppliable run-result file. The numeric metrics are
// governed by the PublicRecord allowlist and are left untouched. Idempotent: a
// record already scrubbed at ingestion passes through unchanged.
func ScrubPublicRecord(r PublicRecord) PublicRecord {
	r.Model = ScrubPublicString(r.Model)
	r.Persona = ScrubPublicString(r.Persona)
	return r
}

// ScrubPublicString applies the identity-field scrub to one untrusted string. It is
// the field-level core of ScrubPublicRecord, exported for callers whose values are
// not (Model, Persona) pairs but share the same envelope and the same "no paths,
// emails, or credentials in a public submission" contract — benchmark suite case
// ids above all (benchmark.scrubID, cli.validateScrubbedCaseIDs). Laundering those
// through a synthetic PublicRecord{Model: s} coupled them to the Model field's
// semantics, so this is the supported path. The coupling is still real, one level
// down: any identity-specific rule added to scrubField rewrites published case ids
// too — deliberately (the rules must not diverge), but a rule that only makes sense
// for model/provider ids does not belong in scrubField. Idempotent for the same
// reason scrubField is.
func ScrubPublicString(s string) string {
	return scrubField(s)
}

// clampNonNeg* / clampRate guard the public submission against a corrupt-but-
// parseable source record: a negative count or an out-of-[0,1] rate in a public
// leaderboard is worse than a dropped value, so ingested metrics are bounded
// before they reach aggregation or serialization.
func clampNonNeg(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

func clampNonNeg64(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

func clampNonNegF(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0
	}
	return f
}

func clampRate(f float64) float64 {
	switch {
	case math.IsNaN(f):
		return 0
	case math.IsInf(f, 1):
		return 1
	case math.IsInf(f, -1):
		return 0
	case f < 0:
		return 0
	case f > 1:
		return 1
	default:
		return f
	}
}

// Export filters, anonymizes, aggregates, and serializes the scorecard records
// into a deterministic public submission document. Filters are applied BEFORE
// anonymization (AC 04-04). Records are aggregated by (persona, model) — role is
// dropped from the public schema and is a constant ("reviewer") for reconcile
// records anyway — then sorted ascending by (model, persona), so the same input
// and exportedAt always produce byte-identical output. exportedAt is used both as
// the envelope timestamp and as the --since window anchor, so the document is
// fully reproducible (no hidden time.Now()).
func Export(records []Record, opts FilterOpts, exportedAt time.Time) ([]byte, error) {
	filtered, err := PublishedSet(records, opts, exportedAt)
	if err != nil {
		return nil, err
	}
	return ExportSelected(filtered, exportedAt)
}

// ExportSelected anonymizes, aggregates, and serializes an already-selected set (see
// PublishedSet). It is split out of Export so leaderboard --export can validate the
// published identities and serialize them from ONE selection instead of computing the
// selection twice over a store the export path deliberately reads in full.
//
// The empty check moved behind the era pass with this split. unresolvedEraRuns
// falls back rather than excluding for every era it KNOWS — a record is kept when
// its reviewer has no current-era record at all, and when a reviewer does have
// one, that record itself is kept — so a pre-epic or mixed-era selection can never
// come out empty here. The one exception is a selection made ENTIRELY of records
// ABOVE the current definition, which the pass excludes outright; that case raises
// ErrNoCurrentEraRecords, not ErrNoExportRecords, because the operator action it
// calls for (upgrade atcr) is the opposite of widening a filter.
//
// ErrNoExportRecords therefore reports that nothing publishable remained — which is
// not guaranteed to be exactly what the user's own filters selected: a caller can
// shrink a non-empty selection to empty between PublishedSet and this call. The
// leaderboard export does exactly that, skipping records whose published identity is
// empty once scrubbed (selectPublishableRecordIdentities, cli/leaderboard.go), so a
// user whose filters matched every record can still see the sentinel; the per-record
// skip lines on stderr precede it, so the outcome is discoverable.
//
// Only `record_type: "reviewer"` records are published. That is not a precondition on
// the caller: this function enforces it, because it is exported and skips the
// ApplyFilters pass that would otherwise be the rule's only home.
func ExportSelected(filtered []Record, exportedAt time.Time) ([]byte, error) {
	// A fresh cache, so even a caller with nothing to hand over gets the within-pass
	// dedupe: a store has far fewer distinct identities than records.
	return ExportSelectedCached(filtered, exportedAt, ScrubCache{})
}

// ScrubCache memoizes ScrubPublicString by RAW input value.
//
// It exists because the export path scrubs each identity twice: once in the caller's
// publishability guard (cli/leaderboard.go) and again here when the group key is built.
// scrubField is a fixed-point loop over 7 compiled regexes that BREAKS on the first
// pass that changes nothing, so one call costs 7 executions for a value needing no
// scrubbing and 14 for one that changes once. Doubled over the two sites that is
// 14-28 regex executions per field per record — over the whole unrotated store, since
// the export path forces window 0. The scrubPasses cap of 8 bounds the pathological
// case at 56 per call, 112 over both sites; no current rule reaches it.
//
// Keyed on the VALUE, deliberately, rather than threading an index-aligned parallel
// slice of pre-scrubbed identities from the caller. ExportSelectedCached runs
// unresolvedEraRuns, which filters and reorders `filtered` before the loop that
// consumes the identities, so a positional slice built by the caller would be
// misaligned by the time it is read — and the failure mode of that misalignment is
// publishing a record under ANOTHER reviewer's identity, silently. A value key has no
// alignment to break. It also dedupes WITHIN one pass, which a per-record slice cannot:
// a 50k-record store with 30 reviewers does 30 scrubs, not 100k.
//
// Safe to share across calls: scrubField is pure and deterministic. Not safe to share
// across goroutines — it is a plain map, and the export path is single-threaded.
type ScrubCache map[string]string

// Scrub returns ScrubPublicString(s), computing it at most once per distinct s.
// A nil ScrubCache is valid and simply does not memoize.
func (c ScrubCache) Scrub(s string) string {
	if c == nil {
		return scrubField(s)
	}
	if v, ok := c[s]; ok {
		return v
	}
	v := scrubField(s)
	c[s] = v
	return v
}

// ExportSelectedCached is ExportSelected with a caller-supplied scrub memo, so an
// identity the caller already scrubbed is not scrubbed again here. Pass nil (or
// ScrubCache{}) for no sharing; behaviour is identical either way, since the cache only
// ever returns what scrubField would have.
func ExportSelectedCached(filtered []Record, exportedAt time.Time, cache ScrubCache) ([]byte, error) {
	_, data, err := ExportSelectedEnvelope(filtered, exportedAt, cache)
	return data, err
}

// ExportSelectedEnvelope is ExportSelectedCached that also returns the envelope the
// bytes encode, so a caller that reports on the export (the --output receipt in
// cli/leaderboard.go) reads its fields from memory instead of re-parsing the
// document it just wrote. The reviewer count is len(env.Reviewers), not the length
// of the input: records group by (persona, model), so many records make one row.
func ExportSelectedEnvelope(filtered []Record, exportedAt time.Time, cache ScrubCache) (ExportEnvelope, []byte, error) {
	if len(filtered) == 0 {
		return ExportEnvelope{}, nil, ErrNoExportRecords
	}

	// The era pass is structural HERE, not the caller's contract: an embedder
	// calling this exported function with a mixed-era slice would otherwise
	// publish blended counts stamped with the newest label — an averaged number
	// presented as a pure one, the defect raised_denominator exists to prevent.
	// Mirroring PublishedSet, the pass separates each reviewer's eras
	// prefer-newest and excludes above-current records outright. It falls back
	// rather than emptying a pre-epic store, so this cannot turn a publishable
	// selection into no rows.
	kept := unresolvedEraRuns(filtered)
	if len(kept) == 0 {
		// Non-empty in, empty out: every record was above the current definition.
		// Reporting the filter error here would tell an embedder to widen a window
		// this function does not even apply.
		return ExportEnvelope{}, nil, ErrNoCurrentEraRecords
	}
	filtered = kept

	type key struct{ persona, model string }
	groups := map[key]*reviewerAcc{}
	order := make([]key, 0)

	for _, r := range filtered {
		// ApplyFilters is the only other place this is dropped on the export path, and
		// this function deliberately skips it. Leaving the rule to the caller made an
		// EXPORTED symbol's central invariant unenforceable from inside the package: an
		// aggregate record sums every reviewer's findings, so publishing one would enter
		// the board as a phantom reviewer, with an empty identity, outscoring the real
		// rows it is the sum of. The one live caller passes PublishedSet output, so this
		// costs nothing today and removes the way a future caller gets it wrong.
		if r.RecordType != RecordTypeReviewer {
			continue
		}
		// Scrub once, at ingestion: keying and storage use the scrubbed identity,
		// so finalize() never re-scrubs and two records that scrub to the same
		// identity merge into one group.
		// Normalized before scrubbing, so the two spellings one agent has on
		// disk (pre- and post-lower-casing builds) publish as one row.
		persona := cache.Scrub(normalizeReviewerName(r.Reviewer))
		model := cache.Scrub(r.Model)
		k := key{persona, model}
		a, ok := groups[k]
		if !ok {
			a = &reviewerAcc{persona: persona, model: model}
			groups[k] = a
			order = append(order, k)
		}
		a.add(r)
	}

	// Re-checked AFTER the reviewer filter above: a selection of nothing but
	// non-reviewer records is empty of anything publishable, and must read as the
	// ordinary no-records error rather than an envelope with zero rows.
	if len(order) == 0 {
		return ExportEnvelope{}, nil, ErrNoExportRecords
	}

	rows := make([]PublicRecord, 0, len(order))
	for _, k := range order {
		rows = append(rows, groups[k].finalize())
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Model != rows[j].Model {
			return rows[i].Model < rows[j].Model
		}
		return rows[i].Persona < rows[j].Persona
	})

	env := ExportEnvelope{
		SubmissionSchema: SubmissionSchema,
		AtcrVersion:      version.Version,
		SubmittedAt:      exportedAt.UTC().Format(time.RFC3339),
		Reviewers:        rows,
	}
	data, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return ExportEnvelope{}, nil, err
	}
	return env, data, nil
}

// avgPerRun returns total/runs as a float, or 0.0 when runs == 0.
func avgPerRun(total, runs int) float64 {
	if runs <= 0 {
		return 0
	}
	return float64(total) / float64(runs)
}

// costPer returns total cost divided by the corroborated-finding count, or nil
// when there are no corroborated findings — the metric is undefined in that case
// (paid-but-uncorroborated vs genuinely-free are otherwise indistinguishable),
// so the caller omits the JSON key rather than emitting a misleading 0.0. A
// non-nil result is never Inf/NaN (corroborated > 0 is guaranteed by the guard).
func costPer(totalCost float64, corroborated int) *float64 {
	// corroborated is always a clampNonNeg-accumulated sum (export.go:81) and can
	// never go negative; <= 0 (rather than == 0) is kept only for consistency with
	// the identical guard in avgPerRun (export.go:264).
	if corroborated <= 0 {
		return nil
	}
	v := totalCost / float64(corroborated)
	return &v
}

// medianInt64 returns the p50 (median) of the latencies: the middle element for
// an odd count, and for an even count the integer median — the FLOOR of the
// average of the two middle elements (p50 is an int64 millisecond field, so it is
// reported as a whole millisecond, never rounded up). Empty slice returns 0. The
// input is copied before sorting so the caller's accumulator order is not mutated.
func medianInt64(xs []int64) int64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	sorted := make([]int64, n)
	copy(sorted, xs)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	if n%2 == 1 {
		return sorted[n/2]
	}
	// lo + (hi-lo)/2 is the overflow-safe form of (lo+hi)/2: it never sums two
	// near-MaxInt64 values, while still yielding floor((lo+hi)/2) since hi >= lo.
	lo, hi := sorted[n/2-1], sorted[n/2]
	return lo + (hi-lo)/2
}

// scrubField is defense-in-depth over the allowlist: reviewer/model/role are the
// only string fields the public schema carries, and they are controlled internal
// identities, but a crafted or corrupt source record could embed PII in them, so
// path-like, email, and credential-like substrings are stripped before emission.
// The allowlist (PublicRecord) is the primary guarantee — this is the backstop.
//
// An absolute path is a '/'-run whose '/' is NOT immediately preceded by an
// alphanumeric: that strips "/Users/sam", "=/etc/passwd", and "x:/tmp" while
// preserving a provider-prefixed model id like "anthropic/claude-3" (the '/' sits
// after an alnum). Windows paths and '~'-runs are stripped anywhere; the
// credential denylist covers common token/key shapes (it is necessarily
// incomplete — hence the allowlist as the real boundary). Whitespace is then
// collapsed.
// It is IDEMPOTENT, and that is load-bearing rather than incidental: this function is
// applied to the same identity by several layers on purpose — cli/benchmark_run.go
// scrubs at the fold, then benchmark.Score, benchmark.PerReviewerVocabulary and
// benchmark.BuildSubmission each re-scrub as defense-in-depth. Those layers are only
// safe if scrubbing twice equals scrubbing once. It did NOT hold: one pass could
// EXPOSE a new match for an earlier rule (removing the email-shaped prefix of
// "bedrock@us-east-1/claude" leaves "/claude", which only a later pass reads as an
// absolute path), so the same reviewer reached reviewers[] twice-scrubbed and
// reviewer_coverage[] once-scrubbed, and the positional join those arrays document
// stopped naming one reviewer.
//
// Iterating to a FIXED POINT fixes the class rather than that one ordering: any rule
// whose output feeds another rule's input converges here, including pairs added later.
// Termination is guaranteed because every rule only DELETES characters, so each pass
// strictly shortens the string or leaves it unchanged; scrubPasses is a backstop
// against a future non-shrinking rule, not a real bound.
func scrubField(s string) string {
	for i := 0; i < scrubPasses; i++ {
		next := scrubOnce(s)
		if next == s {
			break
		}
		s = next
	}
	return s
}

// scrubPasses bounds the fixed-point loop. Convergence is normally immediate (one
// extra confirming pass); the cap only guards against a future rule that can grow its
// input, which would otherwise spin here.
const scrubPasses = 8

func scrubOnce(s string) string {
	s = scrubWinPath.ReplaceAllString(s, "")
	s = scrubUNCPath.ReplaceAllString(s, "")
	s = scrubHome.ReplaceAllString(s, "")
	s = scrubEmbeddedPath.ReplaceAllString(s, "")
	s = scrubAbsPath.ReplaceAllString(s, "$1")
	s = scrubEmail.ReplaceAllString(s, "")
	s = scrubKey.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}

var (
	scrubWinPath = regexp.MustCompile(`[A-Za-z]:\\\S*`)
	// scrubUNCPath strips a Windows UNC token (\\host\share...). scrubWinPath only
	// covers drive-letter paths, so a leading double-backslash form would otherwise
	// survive the backstop.
	scrubUNCPath = regexp.MustCompile(`\\\\\S+`)
	scrubHome    = regexp.MustCompile(`~\S*`)
	// scrubEmbeddedPath removes a whole whitespace-delimited token that embeds a
	// known absolute-path root, even when the '/' is glued to a preceding
	// alphanumeric (e.g. "host/etc/passwd"). scrubAbsPath below deliberately keeps
	// an alnum-preceded '/' so provider-prefixed model ids like "anthropic/claude-3"
	// survive — but that allowance would otherwise leak an embedded system path. A
	// real path root never appears in a model id, so dropping the token is safe. The
	// root set covers the common FHS dirs that can hold sensitive paths.
	scrubEmbeddedPath = regexp.MustCompile(`\S*(?:/etc/|/Users/|/home/|/var/|/tmp/|/opt/|/srv/|/mnt/|/root/|/private/|/usr/)\S*`)
	// Leading capture preserves the non-path byte before the stripped '/'-run.
	scrubAbsPath = regexp.MustCompile(`(^|[^A-Za-z0-9])/\S*`)
	// scrubEmail strips addresses with OR without a TLD dot (user@host.com AND
	// user@localhost) — the backstop should not require a public-domain shape.
	scrubEmail = regexp.MustCompile(`[\w.+-]+@[\w.-]+`)
	// scrubKey covers common token/key shapes. sk-/sk_ (OpenAI-style, both hyphen
	// and underscore variants) and AIza (Google API key) are included alongside the
	// GitHub/GitLab/Slack/AWS/bearer shapes.
	scrubKey = regexp.MustCompile(`(?i)\b(sk[-_][a-z0-9_-]+|aiza[a-z0-9_-]+|ghp_\w+|gho_\w+|ghu_\w+|ghs_\w+|ghr_\w+|github_pat_\w+|glpat-\S+|xox[baprs]-\S+|xapp-\S+|akia[a-z0-9]{16}|asia[a-z0-9]+|bearer\s+\S+|(?:authorization|api[_-]?key|token)\s*[:=]\s*\S+)`)
)

// PublishedSet returns exactly the records Export publishes: ApplyFilters, then the
// unresolvedEraRuns era pass Export applies after it.
//
// It exists so the two producers of the SAME public envelope agree on one definition
// of "what publishes". leaderboard --export's identity guard previously ran
// ApplyFilters itself and inspected that superset, which had two consequences: a
// record the era rule drops still hard-failed an export whose envelope was clean, and
// the one path that deliberately reads ALL history walked the whole unrotated store
// twice, re-parsing every RunID through time.Parse on each pass.
//
// exportedAt is the --since anchor, threaded rather than re-read so the guard and the
// envelope resolve the window against the same instant.
func PublishedSet(records []Record, opts FilterOpts, exportedAt time.Time) ([]Record, error) {
	filtered, err := ApplyFilters(records, opts, exportedAt)
	if err != nil {
		return nil, err
	}
	// Keep ONE FindingsRaised definition, never a mix — the same prefer-current rule
	// TrustPriors applies, and for the same reason: Epic 35.16.6.5 put the Tier-4-routed
	// findings into the denominator, so corroboration_rate and findings_raised_avg
	// computed across both eras measure neither. It runs AFTER ApplyFilters so Export's
	// "no records" error still reports what the user's own filters selected rather than
	// an era they never asked about.
	//
	// The pass falls back rather than excluding for every era it KNOWS, so a pre-epic
	// store can never be emptied. It does exclude outright in one case — a record above
	// the current definition — and a selection made entirely of those comes out empty.
	// That is not a filter miss, so it is not reported as one.
	kept := unresolvedEraRuns(filtered)
	if len(kept) == 0 && len(filtered) > 0 {
		return nil, ErrNoCurrentEraRecords
	}
	return kept, nil
}
