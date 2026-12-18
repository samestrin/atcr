#!/usr/bin/env python3
"""Select the real findings for the grounding spike (epic 115 T4).

Writes the unlabelled real50.json that score.py --real reads once the
operator has labelled every item (supported / not_supported / absence):

  python3 scripts/grounding-spike/select_real.py \\
      --reviews <checkout>/.atcr/reviews [--reviews ...] \\
      --out benchmarks/grounding-v1/real50.json

A candidate is a record of a stored reconciled run
(<reviews>/<run id>/reconciled/findings.json) with a cited FILE:LINE (a
non-empty `file` and a `line` above 0). Its id is atcr's finding id
(internal/history.FindingID: sha256 of file, line and problem, NUL-separated,
first 8 bytes in hex). Ids are content hashes, not unique keys: the same
finding in two runs keeps both records, ordered by (run id, original record
index). The first --count candidates (default 50) in (id, run id, index)
order whose code can be read are taken. The code span is at most 60 lines
around the cited line (29 before, 30 after, clamped to the file), read with
`git show <head>:<file>` from the checkout that owns the reviews directory,
at the head commit in the run's manifest.json. A candidate whose code cannot
be read, or whose file is not repo-relative, is skipped and recorded with the
reason.

The file records the selection inputs (run id, head commit, record count
and findings.json sha256 per run), the candidate count, the selected ids and
the skips. It holds no filesystem path; check the run ids and cited files
name no private repository before committing it. Rebuilding from the same
inputs gives a byte-identical file; an existing file is never overwritten.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import pathlib
import re
import subprocess
import sys

DEFAULT_COUNT = 50
SPAN_BEFORE, SPAN_LINES = 29, 60
RULE = (f"first COUNT records with a cited FILE:LINE (file non-empty, line > 0) from stored "
        f"reconciled runs, ordered by (id, run_id, index), id = atcr finding id; code span "
        f"= at most {SPAN_LINES} lines from line-{SPAN_BEFORE} at the run's head commit; "
        f"unreadable candidates skipped")

_UNSAFE_PATH = re.compile(r"^(?:/|\\|[A-Za-z]:)|(?:^|[/\\])\.\.(?:[/\\]|$)")


def finding_id(file: str, line: int, problem: str) -> str:
    """Mirror of internal/history.FindingID."""
    return hashlib.sha256(f"{file}\x00{line}\x00{problem}".encode()).hexdigest()[:16]


def _show(repo: pathlib.Path, head: str, file: str):
    p = subprocess.run(["git", "-C", str(repo), "show", f"{head}:{file}"], capture_output=True)
    if p.returncode != 0:
        return None
    return p.stdout.decode("utf-8", errors="replace")


def code_span(text: str, line: int):
    lines = text.splitlines(keepends=True)
    if line > len(lines):
        return None
    start = max(1, line - SPAN_BEFORE)
    end = min(len(lines), start + SPAN_LINES - 1)
    return {"start_line": start, "end_line": end, "text": "".join(lines[start - 1:end])}


def collect(reviews_dirs):
    """Candidates and per-run inputs from each reviews directory."""
    inputs, candidates = [], []
    for pos, reviews in enumerate(reviews_dirs):
        repo = reviews.resolve().parent.parent
        for run_dir in sorted(p for p in reviews.iterdir() if p.is_dir()):
            findings_path = run_dir / "reconciled" / "findings.json"
            manifest_path = run_dir / "manifest.json"
            if not findings_path.is_file() or not manifest_path.is_file():
                continue
            raw = findings_path.read_bytes()
            records = json.loads(raw) or []
            head = json.loads(manifest_path.read_text()).get("head") or ""
            inputs.append({"run_id": run_dir.name, "head": head, "findings": len(records),
                           "findings_sha256": hashlib.sha256(raw).hexdigest()})
            for index, rec in enumerate(records):
                file, line, problem = rec.get("file"), rec.get("line"), rec.get("problem")
                if not isinstance(file, str) or not file or not isinstance(line, int) or line <= 0 or not problem:
                    continue
                candidates.append({"id": finding_id(file, line, problem), "run_id": run_dir.name,
                                   "index": index, "pos": pos, "repo": repo, "head": head,
                                   "file": file, "line": line, "text": problem})
    inputs.sort(key=lambda r: (r["run_id"], r["findings_sha256"]))
    candidates.sort(key=lambda c: (c["id"], c["run_id"], c["index"], c["pos"]))
    return inputs, candidates


def select(reviews_dirs, count):
    inputs, candidates = collect(reviews_dirs)
    items, skipped = [], []
    for c in candidates:
        if len(items) == count:
            break
        where = {"id": c["id"], "run_id": c["run_id"], "index": c["index"]}
        if _UNSAFE_PATH.search(c["file"]):
            skipped.append(dict(where, reason="cited file is not repo-relative"))
            continue
        text = _show(c["repo"], c["head"], c["file"]) if c["head"] else None
        if text is None:
            skipped.append(dict(where, reason="cited file is not in the run's head commit"))
            continue
        span = code_span(text, c["line"])
        if span is None:
            skipped.append(dict(where, reason="cited line is past the end of the file"))
            continue
        items.append({"key": f"{c['run_id']}/{c['index']}", "id": c["id"], "run_id": c["run_id"],
                      "index": c["index"], "file": c["file"], "line": c["line"], "text": c["text"],
                      "span": span, "label": None})
    return {
        "version": 1,
        "selection": {"rule": RULE.replace("COUNT", str(count)), "count": count, "inputs": inputs,
                      "candidates": len(candidates), "ids": [i["id"] for i in items], "skipped": skipped},
        "items": items,
    }


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--reviews", action="append", required=True, help="a <checkout>/.atcr/reviews directory")
    ap.add_argument("--out", required=True)
    ap.add_argument("--count", type=int, default=DEFAULT_COUNT)
    args = ap.parse_args(argv)
    out = pathlib.Path(args.out)
    if out.exists():
        print(f"select_real: {out} exists (it may hold labels); not overwriting", file=sys.stderr)
        return 1
    dirs = [pathlib.Path(d) for d in args.reviews]
    for d in dirs:
        if not d.is_dir():
            print(f"select_real: {d} is not a directory", file=sys.stderr)
            return 2
    data = select(dirs, args.count)
    with open(out, "x", encoding="utf-8") as f:
        f.write(json.dumps(data, indent=2, sort_keys=True, ensure_ascii=False) + "\n")
    print(f"select_real: {len(data['items'])} of {data['selection']['candidates']} candidates, "
          f"{len(data['selection']['skipped'])} skipped -> {out}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
