package reconcile

// Composite edge-weight distance for Epic 13.2 bipartite matching / DBSCAN.
//
// The dependency note for 13.2 requires the 13.1 AST-isomorphism metric to be
// usable as an edge weight (13.0 NCD was falsified and not adopted). The signal
// is therefore composite and per-pair:
//
//   - at most keyedSpan when two findings share the same non-empty AST
//     GroupKey: they sit at structurally-isomorphic code, the strongest
//     available duplicate signal. Within that span the distance still follows
//     the PROBLEM text (keyedSpan * (1 - Jaccard)), because the key names a
//     place, not a problem: one reviewer can report two different problems in
//     one function, and the matching must pair each with the finding it reads
//     like rather than break a tie arbitrarily (issue 10463).
//   - 1 - token-set Jaccard otherwise (proximity-grouped or unkeyed findings),
//     reusing the integer-authoritative similarity classify already computes so
//     the distance is deterministic and stdlib-only.
//
// distanceCeiling bounds the metric to [0,1]. The merge and
// gray-zone distance cutoffs (1 - MergeThreshold, 1 - GrayLow) live with the
// matching and DBSCAN passes that consume them.
const distanceCeiling = 1.0

// keyedSpan bounds the distance between two findings that share an AST key. It
// is far below the merge cutoff (1 - MergeThreshold), so a shared key still
// outranks any text-only match; it only orders candidates that share a key.
const keyedSpan = 0.01

// keyedDistance is the distance between two findings sharing a non-empty AST
// key whose PROBLEM texts have token-set Jaccard similarity sim.
func keyedDistance(sim float64) float64 {
	return keyedSpan * (distanceCeiling - sim)
}

// pairDistance returns the composite edge-weight distance between two findings,
// given their precomputed AST group keys and PROBLEM-text token sets. Token sets
// are precomputed by the caller so the O(V^2) matrix build stays cheap. The
// computation is symmetric in its arguments.
func pairDistance(keyA, keyB string, tokA, tokB map[string]struct{}) float64 {
	_, sim := classify(tokA, tokB)
	if keyA != "" && keyA == keyB {
		return keyedDistance(sim)
	}
	return distanceCeiling - sim
}
