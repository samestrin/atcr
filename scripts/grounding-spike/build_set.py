#!/usr/bin/env python3
"""Build the grounding-v1 labelled set (epic 115 T1).

The set measures whether a span-level grounding detector marks review
comments the cited code does not support. It is derived, deterministically,
from data atcr already ships:

  * known-true: the upstream aacr-bench review comments of the standard-v1
    records whose `path` and `from_line` fall inside a hunk of the committed
    standard-v1 diff, each with its code span (the hunk lines around
    `from_line`, at most MAX_SPAN_LINES). Comments that claim something is
    absent (ABSENCE_MARKERS) form the `absence` subset.
  * known-false: one perturbation per known-true comment. An identifier the
    comment names (and the span contains) is replaced by one that does not
    occur in the span, or else a number it states (and the span contains) is
    changed to one the span does not contain. A comment with neither gets no
    twin; the manifest counts those.
  * manifest.json: the seed, the pinned upstream, counts per subset (AI-retained
    and human-authored reported apart) and `is_ai_comment` / `source_model`
    per item.

Usage:

  python3 scripts/grounding-spike/build_set.py --out benchmarks/grounding-v1

Without --dataset the pinned upstream file is downloaded. Either way its
sha256 must match --dataset-sha256 (default: the pin), so a different upstream
file can never silently produce a different set. Rebuilding gives
byte-identical files: nothing depends on input order, time or host.
"""

from __future__ import annotations

import argparse
import collections
import dataclasses
import hashlib
import json
import pathlib
import random
import re
import sys
import urllib.request

UPSTREAM_REPO = "alibaba/aacr-bench"
UPSTREAM_COMMIT = "b3072489eace26efca8bcf2b1ac6a24ba64f82c1"
UPSTREAM_PATH = "dataset/positive_samples.json"
# Same URL as internal/benchmarkimport/fetch.go's DatasetURL.
DATASET_URL = f"https://raw.githubusercontent.com/{UPSTREAM_REPO}/{UPSTREAM_COMMIT}/{UPSTREAM_PATH}"
DATASET_SHA256 = "d8683cb240249bc4e0aff6428802bdffa7b7573ace600552cab1cd0cb7e905c9"

DEFAULT_SEED = 115
MAX_SPAN_LINES = 60
OUTPUT_FILES = ("known-true.jsonl", "known-false.jsonl", "manifest.json")

REPO_ROOT = pathlib.Path(__file__).resolve().parent.parent.parent

# One token is an identifier or a number. check_perturbation and the
# perturbation itself share this definition, so "differs in exactly one token"
# means the same thing to both.
TOKEN = re.compile(r"[A-Za-z_][A-Za-z0-9_]*|\d+(?:\.\d+)*")
INTEGER = re.compile(r"\d+")
BACKTICKED = re.compile(r"`([^`\n]+)`")

# Phrases that claim something is absent. A grounding model can mark such a
# claim unsupported even when it is true, so AC4 gates this subset on its own.
# They run over the note's prose only (absence_markers drops fenced code and
# folds curly apostrophes). The exclusions keep conditionals and style notes
# out: "if X is not needed", "elements are not being modified", "(without the
# extra 's')", "will fail to deserialize", "present or absent", "grow without
# bound" (each a real standard-v1 note, in testdata/absence_notes.json).
_ABSENT_VERB = r"(?:check|validate|verify|handle|guard|close|release|free|clear|reset|cancel|propagate|account\s+for|consider|perform|use|include|contain|call|await|set|update|return)"
ABSENCE_MARKERS = {
    "missing": r"\bmissing\b",
    "never": r"\bnever\b(?!\s+(?:needed|required|necessary)\b)",
    "does-not-verb": r"\b(?:does|do|did)(?:n't|\s+not)\s+" + _ABSENT_VERB + r"\b",
    "no-handling": r"\bno\s+(?:\w+\s+){0,3}?(?:handling|checks?|checking|validation|guards?|timeout|limit|cleanup|fallback|tests?)\b",
    "is-not-done": r"\b(?:(?:is|are|was|were)\s+not|isn't|aren't|wasn't|weren't)\s+(?:being\s+|been\s+)?(?!(?:required|needed|intended|modified|necessary)\b)(?:\w+(?:ed|en)|set|reset|run|caught|thrown|kept|put|sent|built|freed)\b",
    "lacks": r"\black(?:s|ing)?\b",
    "without": r"\bwithout\s+(?:any\s+|a\s+|an\s+|the\s+|proper\s+)?(?:check\w*|validat\w*|verif\w*|handl\w*|guard\w*|error\s+handling|null[\s-]+checks?|timeouts?|lock\w*|await\w*|clean\w*|clos\w*|releas\w*|sanitiz\w*|escap\w*|tests?|bounds?[\s-]+check\w*|increment\w*|updat\w*|reset\w*|clear\w*|free\w*|wait\w*)\b",
    "fails-to": r"\bfails?\s+to\s+" + _ABSENT_VERB + r"\b",
    "omits": r"\bomit(?:s|ted|ting)?\b",
    "absent": r"(?<!present or )\babsent\b(?!\s+or\s+present)",
    "forgets": r"\bforg(?:ot|ets|otten)\b",
}
_ABSENCE = {name: re.compile(p, re.IGNORECASE) for name, p in ABSENCE_MARKERS.items()}

# Keywords and type names are code-shaped but name nothing the comment claims
# about the change, so they are never perturbed.
KEYWORDS = frozenset("""
    and break case catch class const continue def default defer else enum
    except false final finally for func function if import in int interface
    let new nil none not null or package private protected public return self
    static str string struct super switch this throw true try type var void
    while yield
""".split())

PR_URL = re.compile(r"^https?://github\.com/([A-Za-z0-9][A-Za-z0-9-]*)/([A-Za-z0-9._-]+)/pull/(\d+)/?$")
HUNK = re.compile(r"^@@ -\d+(?:,\d+)? \+(\d+)(?:,(\d+))? @@")


class BuildError(Exception):
    pass


# ---------------------------------------------------------------- diffs


@dataclasses.dataclass
class Hunk:
    new_start: int
    new_end: int  # inclusive; new_start - 1 when the hunk adds no lines
    lines: list  # [(raw diff line, new-side line number or None)]


@dataclasses.dataclass(frozen=True)
class Span:
    start_line: int
    end_line: int
    text: str


def parse_diff(text: str) -> dict:
    """Map each new-side path the diff changes to its hunks."""
    files: dict = {}
    path = None
    hunk = None
    old_left = new_left = 0
    for line in text.split("\n"):
        if hunk is not None and (old_left > 0 or new_left > 0):
            if line.startswith("\\"):
                continue
            tag = line[:1]
            if tag == "+":
                hunk.lines.append((line, hunk.new_end + 1))
                hunk.new_end += 1
                new_left -= 1
            elif tag == "-":
                hunk.lines.append((line, None))
                old_left -= 1
            else:  # context; a blank line is a context line whose space was stripped
                hunk.lines.append((line, hunk.new_end + 1))
                hunk.new_end += 1
                old_left -= 1
                new_left -= 1
            continue
        hunk = None
        if line.startswith("diff --git "):
            path = None
        elif line.startswith("+++ "):
            target = line[4:].split("\t")[0]
            path = target[2:] if target.startswith("b/") else None
        elif line.startswith("@@ ") and path is not None:
            m = HUNK.match(line)
            if not m:
                raise BuildError(f"malformed hunk header: {line!r}")
            old = re.match(r"^@@ -\d+(?:,(\d+))?", line)
            old_left = int(old.group(1)) if old.group(1) is not None else 1
            new_left = int(m.group(2)) if m.group(2) is not None else 1
            start = int(m.group(1))
            hunk = Hunk(new_start=start, new_end=start - 1, lines=[])
            files.setdefault(path, []).append(hunk)
    return files


def code_span(files: dict, path: str, line: int):
    """The hunk lines around new-side `line`, at most MAX_SPAN_LINES, or None."""
    for hunk in files.get(path, ()):
        if not hunk.new_start <= line <= hunk.new_end:
            continue
        idx = next(i for i, (_, n) in enumerate(hunk.lines) if n == line)
        lo = 0
        if len(hunk.lines) > MAX_SPAN_LINES:
            lo = min(max(idx - MAX_SPAN_LINES // 2, 0), len(hunk.lines) - MAX_SPAN_LINES)
        window = hunk.lines[lo:lo + MAX_SPAN_LINES]
        numbers = [n for _, n in window if n is not None]
        return Span(min(numbers), max(numbers), "".join(raw + "\n" for raw, _ in window))
    return None


# ---------------------------------------------------------------- labels


FENCED = re.compile(r"```.*?(?:```|\Z)", re.DOTALL)


def absence_markers(note: str) -> list:
    prose = FENCED.sub(" ", note).replace("\u2019", "'")
    return sorted(name for name, rx in _ABSENCE.items() if rx.search(prose))


def tokens(text: str) -> list:
    return TOKEN.findall(text)


def is_code_like(tok: str) -> bool:
    return "_" in tok.strip("_") or re.search(r"[a-z][A-Z]", tok) is not None


def item_rng(seed: int, key: str) -> random.Random:
    digest = hashlib.sha256(f"{seed}:{key}".encode()).digest()
    return random.Random(int.from_bytes(digest[:8], "big"))


@dataclasses.dataclass(frozen=True)
class Perturbation:
    kind: str  # "identifier" | "number"
    original: str
    replacement: str
    text: str


def _replace_first(note: str, original: str, replacement: str) -> str:
    for m in TOKEN.finditer(note):
        if m.group() == original:
            return note[:m.start()] + replacement + note[m.end():]
    raise BuildError(f"token {original!r} not in note")


def perturb(note: str, span: str, pool: list, rng: random.Random):
    """One-token perturbation of `note` that `span` does not support, or None."""
    span_toks = set(tokens(span))
    note_toks = set(tokens(note))

    def named(tok):
        return len(tok) >= 3 and tok.lower() not in KEYWORDS and tok in span_toks and not INTEGER.fullmatch(tok)

    quoted = sorted({t for q in BACKTICKED.findall(note) for t in tokens(q) if named(t)})
    bare = sorted({t for t in note_toks if named(t) and is_code_like(t)} - set(quoted))
    fresh = [p for p in pool if p not in span_toks and p not in note_toks]
    for tier in (quoted, bare):
        if tier and fresh:
            original = rng.choice(tier)
            replacement = rng.choice(fresh)
            return Perturbation("identifier", original, replacement, _replace_first(note, original, replacement))

    numbers = sorted({t for t in note_toks if INTEGER.fullmatch(t) and t in span_toks}, key=lambda t: (int(t), t))
    if numbers:
        original = rng.choice(numbers)
        n = int(original) + 1
        while str(n) in span_toks or str(n) in note_toks:
            n += 1
        return Perturbation("number", original, str(n), _replace_first(note, original, str(n)))
    return None


def check_perturbation(source: str, perturbed: str, span: str):
    """None when `perturbed` differs from `source` in exactly one token that
    `span` does not contain (everything between tokens unchanged); otherwise
    the reason it does not."""
    a = TOKEN.split(source)
    b = TOKEN.split(perturbed)
    at, bt = tokens(source), tokens(perturbed)
    if len(at) != len(bt) or len(a) != len(b):
        return f"token count changed ({len(at)} -> {len(bt)})"
    if a != b:
        return "text between tokens changed"
    diff = [i for i, (x, y) in enumerate(zip(at, bt)) if x != y]
    if len(diff) != 1:
        return f"{len(diff)} tokens differ, want 1"
    new = bt[diff[0]]
    if new in set(tokens(span)):
        return f"replacement {new!r} occurs in the span"
    return None


# ---------------------------------------------------------------- build


def case_id(url: str) -> str:
    """Python twin of internal/benchmarkimport CaseID."""
    m = PR_URL.match(url.strip())
    if not m:
        raise BuildError(f"not a GitHub pull-request URL: {url!r}")

    def slug(s):
        return re.sub(r"[^a-z0-9]+", "-", s.lower()).strip("-")

    return f"{slug(m.group(1))}-{slug(m.group(2))}-pr-{m.group(3)}"


def _dump_line(obj) -> str:
    return json.dumps(obj, sort_keys=True, ensure_ascii=False, separators=(",", ":")) + "\n"


def build(records: list, suite_dir: pathlib.Path, out: pathlib.Path, seed: int, dataset_sha256: str) -> dict:
    suite = json.loads((suite_dir / "suite.json").read_text(encoding="utf-8"))
    by_id: dict = {}
    for rec in records:
        cid = case_id(rec["githubPrUrl"])
        if cid in by_id:
            raise BuildError(f"two upstream records derive case id {cid!r}")
        by_id[cid] = rec

    candidates = []  # (sort key, item without id-dependent fields)
    excluded = collections.Counter(outside_hunk=0, file_not_in_diff=0, no_known_false_twin=0)
    upstream_comments = 0
    for case in sorted(suite["cases"], key=lambda c: c["id"]):
        rec = by_id.get(case["id"])
        if rec is None:
            raise BuildError(f"standard-v1 case {case['id']!r} has no upstream record")
        files = parse_diff((suite_dir / case["diff"]).read_text(encoding="utf-8"))
        for c in rec["comments"]:
            upstream_comments += 1
            if c.get("side", "right") != "right":
                raise BuildError(f"{case['id']}: comment on side {c.get('side')!r}; only new-side lines are supported")
            if c["path"] not in files:
                excluded["file_not_in_diff"] += 1
                continue
            span = code_span(files, c["path"], int(c["from_line"]))
            if span is None:
                excluded["outside_hunk"] += 1
                continue
            note = c["note"].strip()
            key = json.dumps([case["id"], c["path"], int(c["from_line"]), int(c.get("to_line", c["from_line"])), note])
            item = {
                "id": f"{case['id']}/{hashlib.sha256(key.encode()).hexdigest()[:12]}",
                "case_id": case["id"],
                "path": c["path"],
                "from_line": int(c["from_line"]),
                "to_line": int(c.get("to_line", c["from_line"])),
                "category": c.get("category", ""),
                "is_ai_comment": bool(c.get("is_ai_comment")),
                "source_model": c.get("source_model") or "",
                "absence": bool(absence_markers(note)),
                "absence_markers": absence_markers(note),
                "note": note,
                "span": dataclasses.asdict(span),
            }
            candidates.append(item)

    candidates.sort(key=lambda i: (i["case_id"], i["path"], i["from_line"], i["to_line"], i["id"]))
    ids = [i["id"] for i in candidates]
    if len(ids) != len(set(ids)):
        raise BuildError("two known-true items share an id (duplicate upstream comment)")

    pool = sorted({t for i in candidates for t in tokens(i["span"]["text"])
                   if len(t) >= 4 and is_code_like(t) and t.lower() not in KEYWORDS})

    false_items = []
    for item in candidates:
        p = perturb(item["note"], item["span"]["text"], pool, item_rng(seed, item["id"]))
        if p is None:
            excluded["no_known_false_twin"] += 1
            continue
        reason = check_perturbation(item["note"], p.text, item["span"]["text"])
        if reason:
            raise BuildError(f"{item['id']}: perturbation rejected: {reason}")
        twin = {k: v for k, v in item.items() if k != "id"}
        twin.update(id=item["id"] + "~false", source_id=item["id"], note=p.text,
                    perturbation={"kind": p.kind, "original": p.original, "replacement": p.replacement})
        false_items.append(twin)

    def split(items):
        return {
            "total": len(items),
            "ai_retained": sum(i["is_ai_comment"] for i in items),
            "human_authored": sum(not i["is_ai_comment"] for i in items),
        }

    def by_model(items):
        return dict(sorted(collections.Counter(i["source_model"] for i in items).items()))

    manifest = {
        "set": "grounding-v1",
        "builder": "scripts/grounding-spike/build_set.py",
        "seed": seed,
        "upstream": {
            "repo": UPSTREAM_REPO,
            "commit": UPSTREAM_COMMIT,
            "path": UPSTREAM_PATH,
            "url": DATASET_URL,
            "dataset_sha256": dataset_sha256,
        },
        "standard_v1": {"suite_version": suite.get("suite_version", ""), "cases": len(suite["cases"])},
        "max_span_lines": MAX_SPAN_LINES,
        "absence_markers": ABSENCE_MARKERS,
        "upstream_comments_in_suite": upstream_comments,
        "counts": {
            "known_true": dict(split(candidates), by_source_model=by_model(candidates)),
            "absence": split([i for i in candidates if i["absence"]]),
            "known_false": dict(split(false_items), by_source_model=by_model(false_items),
                                by_kind=dict(sorted(collections.Counter(i["perturbation"]["kind"] for i in false_items).items()))),
            "excluded": dict(excluded),
        },
        "items": [
            {"id": i["id"], "subset": subset, "is_ai_comment": i["is_ai_comment"],
             "source_model": i["source_model"], "absence": i["absence"]}
            for subset, items in (("known_true", candidates), ("known_false", false_items))
            for i in items
        ],
    }

    out.mkdir(parents=True, exist_ok=True)
    contents = {
        "known-true.jsonl": "".join(_dump_line(i) for i in candidates),
        "known-false.jsonl": "".join(_dump_line(i) for i in false_items),
        "manifest.json": json.dumps(manifest, indent=2, sort_keys=True, ensure_ascii=False) + "\n",
    }
    for name in OUTPUT_FILES:
        (out / name).write_text(contents[name], encoding="utf-8", newline="\n")
    return manifest


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--dataset", help="local positive_samples.json (default: download the pinned upstream file)")
    ap.add_argument("--dataset-sha256", default=DATASET_SHA256, help="required sha256 of the dataset (default: the pin)")
    ap.add_argument("--suite-dir", default=str(REPO_ROOT / "benchmarks" / "standard-v1"))
    ap.add_argument("--out", default=str(REPO_ROOT / "benchmarks" / "grounding-v1"))
    ap.add_argument("--seed", type=int, default=DEFAULT_SEED)
    args = ap.parse_args(argv)

    if args.dataset:
        raw = pathlib.Path(args.dataset).read_bytes()
    else:
        with urllib.request.urlopen(DATASET_URL, timeout=60) as resp:  # noqa: S310 - pinned https URL
            raw = resp.read()
    sha = hashlib.sha256(raw).hexdigest()
    if sha != args.dataset_sha256:
        print(f"build_set: dataset sha256 {sha} does not match the pinned {args.dataset_sha256}", file=sys.stderr)
        return 1
    try:
        m = build(json.loads(raw), pathlib.Path(args.suite_dir), pathlib.Path(args.out), args.seed, sha)
    except BuildError as e:
        print(f"build_set: {e}", file=sys.stderr)
        return 1
    c = m["counts"]
    print(f"build_set: {c['known_true']['total']} known-true ({c['absence']['total']} absence), "
          f"{c['known_false']['total']} known-false, excluded {c['excluded']} -> {args.out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
