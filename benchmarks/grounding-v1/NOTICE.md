# NOTICE — `grounding-v1` labelled set

This directory contains content derived from **[`alibaba/aacr-bench`](https://github.com/alibaba/aacr-bench)**,
licensed under the **Apache License 2.0**.

- **Upstream commit:** `b3072489eace26efca8bcf2b1ac6a24ba64f82c1`
- **Derived from:** `dataset/positive_samples.json` at that commit (the same
  pinned file `internal/benchmarkimport/fetch.go`'s `DatasetURL` and
  [`../standard-v1/SPOT-CHECK.md`](../standard-v1/SPOT-CHECK.md) cite). The
  builder refuses any file whose sha256 differs from the pin recorded in
  `manifest.json`.
- **Paper:** [arXiv:2601.19494](https://arxiv.org/abs/2601.19494)

Unlike `standard-v1`, this set **does** redistribute upstream comment text:
each item's `note` is an upstream review comment (whitespace-trimmed), or, in
`known-false.jsonl`, that comment with one token changed. Upstream's comments
are expert-retained, not all human-authored: most carry `is_ai_comment: true`
and a `source_model`. Both fields are kept per item, and `manifest.json`
counts the AI-retained and human-authored subsets apart.

## Code spans

Each item's `span` is up to 60 lines of a hunk copied from one of
[`../standard-v1`](../standard-v1)'s committed `*.diff` files. Those diffs come
from **separate third-party open-source projects, each under its own license**;
the case id at the start of each item id (`<owner>-<repo>-pr-<number>`) names
the source repository and pull request. This notice records attribution for
the aacr-bench dataset only; it grants no rights to the projects' code, which
each source repository's license continues to govern.

## Files

| file | contents |
|---|---|
| `known-true.jsonl` | upstream comments of the 17 `standard-v1` records whose `path` and `from_line` fall inside a committed hunk, each with its code span; `absence: true` marks a comment that claims something is absent (the markers are listed in `manifest.json`) |
| `known-false.jsonl` | one twin per known-true comment that names an identifier or a number the span contains: that one token is replaced by one the span does not contain (`perturbation` records which). Comments with neither have no twin; `manifest.json` counts them under `excluded.no_known_false_twin` |
| `manifest.json` | seed, pinned upstream, counts per subset (`absence` counts known-true items), and `is_ai_comment` / `source_model` per item |

## Rebuilding

```
python3 scripts/grounding-spike/build_set.py --out benchmarks/grounding-v1
```

The builder downloads the pinned upstream file (or takes `--dataset <path>`),
checks its sha256, and rewrites the three files above. Rebuilding gives
byte-identical files; CI checks that against this directory.
