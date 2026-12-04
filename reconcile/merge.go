package reconcile

import (
	"math"
	"sort"
	"strings"
)

// Severity values and their ordering. Higher rank (see SeverityRank) wins a merge.
const (
	SevCritical = "CRITICAL"
	SevHigh     = "HIGH"
	SevMedium   = "MEDIUM"
	SevLow      = "LOW"
)

// Confidence values. HIGH = 2+ distinct reviewers OR a single reviewer whose
// run authority exceeds the baseline (see promoteByAuthority), MEDIUM = single
// reviewer, LOW = untrusted-source singletons (assigned post-verify by a
// refuted verdict, and at reconcile time since epic 35.9's demoteByTrust).
const (
	ConfHigh   = "HIGH"
	ConfMedium = "MEDIUM"
	ConfLow    = "LOW"
)

// CategoryOutOfScope tags a finding as outside the reviewed change (a
// pre-existing issue in files mode, out-of-range in diff/blocks mode). Such
// findings are annotated rather than promoted: kept in the artifacts, counted in
// summaries, listed in a separate report section, and excluded from a severity
// gate.
const CategoryOutOfScope = "out-of-scope"

// Merged is one reconciled finding: the library Finding (with Reviewers,
// Confidence, the disagreement annotation, and any Verification block populated)
// is the wire record. It wraps Finding so callers can speak of a "merged
// finding" distinctly from a per-source input finding while sharing one struct.
//
// SourceCategories is the one thing it adds: each source finding's own
// CATEGORY, beside the cluster-modal Category. Merge collapses a group's
// categories to one vote, so without it a lens whose word lost the vote is
// unrecoverable from the merged record. It is in-process provenance and is
// never serialized (json:"-"), so a reconciled finding's wire shape is
// unchanged.
//
// ConfidenceDiscount is the reason Merge lowered Confidence below what
// ConfidenceFor gives the reviewer count, and is empty when it did not: today
// only PanelWideReason, set when the group is in the panel-wide-instruction
// class (IsPanelWideQuotes, DiscountedConfidence). An embedder that wants to
// record the discount copies it from here.
//
// SourceQuotes is the provenance the independence test reads: each source
// finding's reviewer, file, category and evidence, in group order. The merged
// Evidence joins the quotes into one string, which cannot be split back
// reliably, so an embedder that re-tests independence after a later merge (a
// union of reconciled records) unions these and calls IsPanelWideQuotes, the
// predicate Merge itself used. Like SourceCategories, both fields are
// in-process and never serialized.
type Merged struct {
	Finding
	SourceCategories   []SourceCategory `json:"-"`
	ConfidenceDiscount string           `json:"-"`
	SourceQuotes       []SourceQuote    `json:"-"`
}

// SourceQuote is one source finding as the panel-wide independence test sees
// it. Reviewer and Category are normalized exactly as in SourceCategory; File
// and Evidence are the finding's own, unmodified.
type SourceQuote struct {
	Reviewer string `json:"reviewer"`
	File     string `json:"file"`
	Category string `json:"category"`
	Evidence string `json:"evidence"`
}

// SourceCategory is one source finding's own category in a merged cluster.
// Reviewer is normalized exactly as Merged.Reviewers is (commas stripped), so
// the two match by string equality; Category is canonicalized (lower-cased,
// trimmed) exactly as ModalCategory compares it. A reviewer with two findings
// in one cluster appears twice, once per finding.
type SourceCategory struct {
	Reviewer string
	Category string
}

// Merge collapses a group of duplicate findings into one reconciled finding per
// the merge rules: REVIEWERS comma-joined+deduped+sorted; SEVERITY = max with a
// "<lo> vs <hi>" disagreement when lower severities are present; PROBLEM and
// FIX both from one finding, the Representative; CATEGORY = modal (alpha tiebreak); EST_MINUTES = max; EVIDENCE =
// reviewer-prefixed concatenation; CONFIDENCE and ConfidenceDiscount from
// DiscountedConfidence over the distinct-reviewer count, discounted to MEDIUM
// with PanelWideReason when the group is in the panel-wide-instruction class
// (IsPanelWideQuotes).
// The location is the first finding's file/line (the group is co-located within
// the cluster window). SourceCategories and SourceQuotes record each finding's
// own category and quote in group order.
//
// Input Verification blocks are intentionally NOT propagated: Verification is
// stamped post-reconcile by the caller after the verify stage resolves verdicts.
func Merge(group []Finding) Merged {
	if len(group) == 0 {
		return Merged{} // defensive: callers never pass an empty group
	}
	reviewers := distinctReviewers(group)
	maxSev, disagreement := MergeSeverity(group)

	category := ModalCategory(group)
	quotes := sourceQuotes(group)
	confidence, discount := DiscountedConfidence(len(reviewers), category, !IsPanelWideQuotes(quotes))

	rep := Representative(group)
	m := Finding{
		Severity:     maxSev,
		File:         group[0].File,
		Line:         group[0].Line,
		Problem:      rep.Problem,
		Fix:          rep.Fix,
		Category:     category,
		EstMinutes:   MaxEstMinutes(group),
		Evidence:     mergeEvidence(group),
		Reviewers:    reviewers,
		Confidence:   confidence,
		Disagreement: disagreement,
	}
	return Merged{Finding: m, SourceCategories: sourceCategories(group), ConfidenceDiscount: discount, SourceQuotes: quotes}
}

// sourceQuotes returns each finding's quote, in group order, normalized as
// SourceQuote documents.
func sourceQuotes(group []Finding) []SourceQuote {
	out := make([]SourceQuote, 0, len(group))
	for _, f := range group {
		out = append(out, SourceQuote{
			Reviewer: strings.ReplaceAll(f.Reviewer, ",", ""),
			File:     f.File,
			Category: strings.ToLower(strings.TrimSpace(f.Category)),
			Evidence: f.Evidence,
		})
	}
	return out
}

// sourceCategories returns each finding's own category, in group order, with
// the reviewer and category normalized as distinctReviewers and ModalCategory
// normalize them.
func sourceCategories(group []Finding) []SourceCategory {
	out := make([]SourceCategory, 0, len(group))
	for _, f := range group {
		out = append(out, SourceCategory{
			Reviewer: strings.ReplaceAll(f.Reviewer, ",", ""),
			Category: strings.ToLower(strings.TrimSpace(f.Category)),
		})
	}
	return out
}

// distinctReviewers returns the sorted, deduplicated reviewer names in a group.
// Each input finding carries a single per-source Reviewer. Names are normalized
// to the no-comma invariant the comma-joined reviewers cell relies on (the v1
// findings wire format and the axi payload both join names with ','): any comma
// in a source name is stripped before dedup so one name can never read back as
// two in the joined cell — the invariant is enforced here, at reconcile time,
// regardless of what an upstream source emitted.
func distinctReviewers(group []Finding) []string {
	set := map[string]bool{}
	for _, f := range group {
		if r := strings.ReplaceAll(f.Reviewer, ",", ""); r != "" {
			set[r] = true
		}
	}
	out := make([]string, 0, len(set))
	for r := range set {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// MergeSeverity returns the max severity and, when the group spans more than one
// distinct known severity, the "<lo> vs <hi>" disagreement annotation. It is a
// building block shared by Merge and embedders that merge already-reconciled
// records.
func MergeSeverity(group []Finding) (max, disagreement string) {
	seen := map[string]bool{}
	maxRank, minRank := -1, math.MaxInt
	var minSev string
	for _, f := range group {
		norm := NormalizeSeverity(f.Severity)
		rank, ok := SeverityRank[norm]
		if !ok {
			continue // unknown severity ignored for max/min
		}
		// Track the normalized form so a mixed-case duplicate (e.g. "critical"
		// and "CRITICAL") counts as one severity, not a spurious disagreement,
		// and the returned max/min are canonical.
		seen[norm] = true
		if rank > maxRank {
			maxRank, max = rank, norm
		}
		if rank < minRank {
			minRank, minSev = rank, norm
		}
	}
	if max == "" {
		// No known severity in the group: fall back to the first value normalized
		// so casing is consistent with every known-severity path.
		max = NormalizeSeverity(group[0].Severity)
	}
	if len(seen) > 1 {
		disagreement = minSev + " vs " + max
	}
	return max, disagreement
}

// Representative returns the finding whose Problem and Fix stand for the
// group: the longest Problem among findings that carry a Fix, or the longest
// Problem overall when none does (ties keep the first seen). Both fields come
// from that one finding, because findings in a group can describe different
// defects at one place, and taking each field's longest value on its own paired
// one reviewer's Problem with another's Fix (issue 10463). Shared building
// block.
func Representative(group []Finding) Finding {
	best, found := -1, false
	for i, f := range group {
		hasFix := strings.TrimSpace(f.Fix) != ""
		switch {
		case best < 0, hasFix && !found:
			best, found = i, hasFix
		case hasFix == found && len(f.Problem) > len(group[best].Problem):
			best = i
		}
	}
	if best < 0 {
		return Finding{}
	}
	return group[best]
}

// LongestField returns the longest value of sel across the group (ties keep the
// first seen, for determinism). Shared building block.
func LongestField(group []Finding, sel func(Finding) string) string {
	best := ""
	for _, f := range group {
		if v := sel(f); len(v) > len(best) {
			best = v
		}
	}
	return best
}

// ModalCategory returns the most frequent CATEGORY, breaking ties
// alphabetically. Iteration is over sorted keys for determinism, and a non-empty
// category is preferred over the empty string on a tie so a single
// empty-category finding cannot hijack the modal result.
//
// out-of-scope is fail-closed: it wins only when EVERY finding in the group
// carries it. Any other value present (even one reviewer's) excludes
// out-of-scope from the vote, so a duplicate-majority cannot silently drop the
// real category and un-gate the finding. Shared building block.
func ModalCategory(group []Finding) string {
	counts := map[string]int{}
	allOutOfScope := true
	for _, f := range group {
		// Canonicalize (lower+trim) so non-canonical casings like "Out-Of-Scope"
		// or "SECURITY" collapse to the same key the gate, summary, and report
		// all compare against.
		cat := strings.ToLower(strings.TrimSpace(f.Category))
		counts[cat]++
		if cat != CategoryOutOfScope {
			allOutOfScope = false
		}
	}
	if allOutOfScope {
		return CategoryOutOfScope
	}
	delete(counts, CategoryOutOfScope)
	cats := make([]string, 0, len(counts))
	for cat := range counts {
		cats = append(cats, cat)
	}
	sort.Strings(cats)

	best, bestCount := "", -1
	for _, cat := range cats {
		c := counts[cat]
		switch {
		case c > bestCount:
			best, bestCount = cat, c
		case c == bestCount && best == "" && cat != "":
			best = cat // prefer a real category over the empty string on a tie
		}
	}
	return best
}

// MaxEstMinutes returns the most pessimistic estimate in the group. Shared
// building block.
func MaxEstMinutes(group []Finding) int {
	if len(group) == 0 {
		return 0
	}
	max := group[0].EstMinutes
	for _, f := range group {
		if f.EstMinutes > max {
			max = f.EstMinutes
		}
	}
	return max
}

// mergeEvidence concatenates each finding's evidence, reviewer-prefixed when
// more than one reviewer contributed, joined by " / " (the writer flattens any
// newline to a space, so a flat separator keeps the txt row stable). A single
// reviewer's evidence passes through unprefixed.
func mergeEvidence(group []Finding) string {
	if len(group) == 1 {
		return group[0].Evidence
	}
	parts := make([]string, 0, len(group))
	for _, f := range group {
		if f.Evidence == "" {
			continue
		}
		if f.Reviewer != "" {
			parts = append(parts, "["+f.Reviewer+"] "+f.Evidence)
		} else {
			parts = append(parts, f.Evidence)
		}
	}
	return strings.Join(parts, " / ")
}

// ConfidenceFor maps the distinct-reviewer count to a confidence level. Shared
// building block.
func ConfidenceFor(reviewerCount int) string {
	if reviewerCount >= 2 {
		return ConfHigh
	}
	return ConfMedium
}

// DiscountedConfidence is ConfidenceFor with the panel-wide-instruction
// discount (epic 35.16.17), returning the confidence together with the reason
// it was discounted, or an empty reason when it was not. It is the one place a
// discount and its reason are decided, so every caller that records a reason
// (Merge, and an embedder's own merge or recompute) takes it from here rather
// than inferring it by comparing the result to ConfidenceFor: a second discount
// class gets its own reason here instead of being mislabeled.
//
// Agreement among 2+ reviewers on a CategoryInvariant finding counts as
// corroboration only when it is independent. When it is not (independent is
// false; Merge passes !IsPanelWideQuotes of its quotes) the reviewers were all
// told to look there, so the finding is MEDIUM instead of HIGH, with
// PanelWideReason. It is discounted, never dropped. Any other category, and any
// independent agreement, gets exactly ConfidenceFor(reviewerCount) and no
// reason. The category is matched the way ModalCategory canonicalizes it.
//
// A singleton is never discounted, so a single-reviewer finding in the class that
// promoteByAuthority lifts to HIGH stays HIGH: its reviewer's run authority was
// earned by agreeing with other models elsewhere in the run, which is independent
// signal, not the panel-wide instruction.
func DiscountedConfidence(reviewerCount int, category string, independent bool) (confidence, reason string) {
	if reviewerCount >= 2 && !independent && strings.ToLower(strings.TrimSpace(category)) == CategoryInvariant {
		return ConfMedium, PanelWideReason
	}
	return ConfidenceFor(reviewerCount), ""
}

// ConfidenceForCategory is DiscountedConfidence without the reason.
func ConfidenceForCategory(reviewerCount int, category string, independent bool) string {
	confidence, _ := DiscountedConfidence(reviewerCount, category, independent)
	return confidence
}

// PoolText pools text values losslessly, so no distinct remedy is dropped. It
// trims each value and drops empty ones; drops a value equal to or contained in
// (ignoring case) one already kept; and when a value contains kept ones, keeps
// it in the first such slot and drops the rest, so the longer wins. Survivors
// keep input order and are joined with " // ". Shared building block.
func PoolText(vals []string) string {
	var kept []string
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v == "" {
			continue
		}
		lv := strings.ToLower(v)
		covered := false
		for _, k := range kept {
			if strings.Contains(strings.ToLower(k), lv) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		next := kept[:0:0]
		placed := false
		for _, k := range kept {
			if !strings.Contains(lv, strings.ToLower(k)) {
				next = append(next, k)
			} else if !placed {
				next = append(next, v)
				placed = true
			}
		}
		if !placed {
			next = append(next, v)
		}
		kept = next
	}
	return strings.Join(kept, " // ")
}
