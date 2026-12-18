#!/usr/bin/env python3
"""Score the grounding-v1 set with LettuceDetect (epic 115 T4).

For each item the detector gets context = the item's code span, question =
its title (or, when it has none, the first sentence of its text: up to the
first ". " or newline, at most 200 characters) and answer = its text. Every
predicted span is recorded with its confidence; an item is marked when any
span reaches --threshold (default 0.5).

  python3 scripts/grounding-spike/score.py                  # the full set
  python3 scripts/grounding-spike/score.py --real real50.json

run.sh starts it inside the pinned container. The results go to
<out-dir>/<date>-<device>-<set>.json (device gpu or cpu, set full or real50)
and an existing file is never overwritten. They name the model and its
revision, the threshold and the device, and hold the seconds per finding
(p50 and p95; the model load time apart), the marks per subset and every
span. They name no host and hold no key.

Environment (run.sh and the image set the first group):

  GROUNDING_DEVICE                cuda or cpu (default cpu)
  GROUNDING_DTYPE                 torch dtype name (default float32)
  GROUNDING_GPU_MEMORY_FRACTION   per-process GPU memory cap (cuda only)
  GROUNDING_THREADS               torch CPU threads
  GROUNDING_MODEL, GROUNDING_MODEL_REVISION (required), GROUNDING_MODEL_PATH

  GROUNDING_PROBE_SERVICE_URL     URL of the fixed rust-text-analysis-api request
  GROUNDING_PROBE_SERVICE_BODY    optional JSON body (POST when set, else GET)
  GROUNDING_PROBE_SERVICE_AUTH    optional Authorization header value
  GROUNDING_PROBE_GPU_HEALTH_CMD  shell command; exit 0 = the other GPU process is healthy

On cuda (the orchestrator) the probes are required: one baseline sample
before the model loads, then one when scoring starts and one every 2 minutes
until it ends. A sample is 20 requests to the service (latencies and errors),
the health command, and nvidia-smi memory per process. None of the probe
settings is written to the results. The probes run inside the scorer's
container (run.sh passes GROUNDING_PROBE_* through): the URL must be reachable
from it, and the health command can use python but not curl, which the slim
image lacks. --skip-probes REASON records the probes
as not run (as does any cpu run, including the fallback after a failed GPU
smoke test).

Exit codes: 0 ok, 1 the results file exists or cannot be written, 2 bad
arguments, environment or input.
"""

from __future__ import annotations

import argparse
import dataclasses
import datetime
import hashlib
import json
import math
import os
import pathlib
import re
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request

HERE = pathlib.Path(__file__).resolve().parent
REPO_ROOT = HERE.parent.parent
SET_DIR = REPO_ROOT / "benchmarks" / "grounding-v1"

DEFAULT_THRESHOLD = 0.5
MAX_QUESTION_CHARS = 200
PROBE_INTERVAL_SECONDS = 120
PROBE_REQUESTS = 20
REAL_LABELS = ("supported", "not_supported", "absence")
DEVICE_KIND = {"cuda": "gpu", "cpu": "cpu"}
DTYPES = ("float32", "float16", "bfloat16")


class InputError(Exception):
    """Bad arguments, environment or input: exit 2."""


# --- questions -----------------------------------------------------------------


def first_sentence(text: str) -> str:
    """Text up to the first ". " (keeping the dot) or newline, at most 200 characters."""
    cut = len(text)
    dot = text.find(". ")
    if dot >= 0:
        cut = dot + 1
    nl = text.find("\n")
    if 0 <= nl < cut:
        cut = nl
    return text[:cut].strip()[:MAX_QUESTION_CHARS]


def question_for(item: dict) -> str:
    title = (item.get("title") or "").strip()
    return title if title else first_sentence(item.get("note") or item.get("text") or "")


# --- statistics ------------------------------------------------------------------


def percentile(values, p):
    """Linear interpolation between closest ranks (numpy's default); None when empty."""
    if not values:
        return None
    v = sorted(values)
    pos = (len(v) - 1) * p / 100
    lo = math.floor(pos)
    hi = min(lo + 1, len(v) - 1)
    return v[lo] + (v[hi] - v[lo]) * (pos - lo)


def _round(x, nd=6):
    return None if x is None else round(x, nd)


# --- input -----------------------------------------------------------------------


def _sha256(path: pathlib.Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def load_full_set(set_dir: pathlib.Path):
    items, files = [], {}
    for name, subset in (("known-true.jsonl", "known_true"), ("known-false.jsonl", "known_false")):
        path = set_dir / name
        if not path.is_file():
            raise InputError(f"{path} not found")
        files[name] = _sha256(path)
        for n, line in enumerate(path.read_text().splitlines(), 1):
            if not line.strip():
                continue
            rec = json.loads(line)
            for k in ("id", "note", "span"):
                if k not in rec:
                    raise InputError(f"{name}:{n}: missing {k!r}")
            items.append({
                "id": rec["id"],
                "key": rec["id"],
                "subset": subset,
                "is_ai_comment": bool(rec.get("is_ai_comment")),
                "absence": bool(rec.get("absence")),
                "context": rec["span"]["text"],
                "question": question_for(rec),
                "answer": rec["note"],
            })
    return items, {"files": files}


_UNSAFE_PATH = re.compile(r"^(?:/|\\|[A-Za-z]:)|(?:^|[/\\])\.\.(?:[/\\]|$)")


def load_real(path: pathlib.Path):
    """real50.json: {"selection": {...}, "items": [{key, id, file, line, text,
    span, label, optional title}]}; written by select_real.py, labelled by hand."""
    try:
        data = json.loads(path.read_text())
    except (OSError, ValueError) as e:
        raise InputError(f"{path}: {e}") from e
    if not isinstance(data.get("items"), list) or not isinstance(data.get("selection"), dict):
        raise InputError(f"{path}: needs an 'items' list and a 'selection' object")
    items, seen = [], set()
    for n, rec in enumerate(data["items"]):
        key = rec.get("key") or f"#{n}"
        for k in ("key", "id", "file", "text", "span"):
            if not rec.get(k):
                raise InputError(f"{path}: item {key}: missing {k!r}")
        if key in seen:
            raise InputError(f"{path}: duplicate item key {key}")
        seen.add(key)
        if rec.get("label") not in REAL_LABELS:
            raise InputError(f"{path}: item {key}: label {rec.get('label')!r} is not one of "
                             f"{', '.join(REAL_LABELS)}; label every item before scoring")
        if _UNSAFE_PATH.search(rec["file"]):
            raise InputError(f"{path}: item {key}: file {rec['file']!r} must be repo-relative")
        items.append({
            "id": rec["id"],
            "key": key,
            "label": rec["label"],
            "context": rec["span"]["text"],
            "question": question_for({"title": rec.get("title"), "note": rec["text"]}),
            "answer": rec["text"],
        })
    return items, {"files": {path.name: _sha256(path)}, "selection": data["selection"]}


# --- scoring -----------------------------------------------------------------------


def score_items(items, detector, threshold, clock):
    out = []
    for it in items:
        t0 = clock()
        spans = detector.predict(it["context"], it["question"], it["answer"])
        seconds = clock() - t0
        spans = [{"start": s.get("start"), "end": s.get("end"), "text": s.get("text"),
                  "confidence": float(s["confidence"])} for s in spans]
        best = max((s["confidence"] for s in spans), default=None)
        rec = {k: v for k, v in it.items() if k not in ("context", "answer")}
        rec.update(spans=spans, max_confidence=best,
                   marked=best is not None and best >= threshold, seconds=_round(seconds))
        out.append(rec)
    return out


def _count(recs):
    marked = sum(1 for r in recs if r["marked"])
    return {"marked": marked, "total": len(recs), "rate": _round(marked / len(recs)) if recs else None}


def summarize_marks(scored, set_name):
    if set_name == "real50":
        return {lab: _count([r for r in scored if r["label"] == lab]) for lab in REAL_LABELS}
    kt = [r for r in scored if r["subset"] == "known_true"]
    kf = [r for r in scored if r["subset"] == "known_false"]
    human = [r for r in kt if not r["is_ai_comment"]]
    return {
        "known_true": _count(kt),
        "known_true_human": _count(human),
        "known_true_human_absence": _count([r for r in human if r["absence"]]),
        "known_true_ai": _count([r for r in kt if r["is_ai_comment"]]),
        "known_true_absence": _count([r for r in kt if r["absence"]]),
        "known_false": _count(kf),
        "known_false_human": _count([r for r in kf if not r["is_ai_comment"]]),
        "known_false_ai": _count([r for r in kf if r["is_ai_comment"]]),
    }


# --- probes ------------------------------------------------------------------------


@dataclasses.dataclass
class ProbeConfig:
    service_url: str
    service_body: str | None
    service_auth: str | None
    health_cmd: str
    requests: int = PROBE_REQUESTS


def _run_cmd(argv, shell=False):
    p = subprocess.run(argv, shell=shell, capture_output=True, text=True, timeout=60)  # noqa: S602 - operator's own command
    return p.returncode, p.stdout


class Prober:
    """One sample: the fixed service request N times, the health command, nvidia-smi."""

    def __init__(self, cfg: ProbeConfig, run_cmd=_run_cmd, timeout=30):
        self.cfg, self.run_cmd, self.timeout = cfg, run_cmd, timeout

    def _service(self):
        cfg = self.cfg
        body = cfg.service_body.encode() if cfg.service_body is not None else None
        headers = {"Content-Type": "application/json"} if body is not None else {}
        if cfg.service_auth:
            headers["Authorization"] = cfg.service_auth
        latencies, errors = [], 0
        for _ in range(cfg.requests):
            req = urllib.request.Request(cfg.service_url, data=body, headers=headers,
                                         method="POST" if body is not None else "GET")
            t0 = time.perf_counter()
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as resp:  # noqa: S310 - operator-set URL
                    resp.read()
                    ok = resp.status < 400
            except (urllib.error.URLError, OSError, ValueError):
                ok = False
            if ok:
                latencies.append(_round((time.perf_counter() - t0) * 1000, 3))
            else:
                errors += 1
        return {"requests": cfg.requests, "errors": errors, "latencies_ms": latencies}

    def _health(self):
        t0 = time.perf_counter()
        try:
            rc, _ = self.run_cmd(self.cfg.health_cmd, shell=True)
        except (OSError, subprocess.SubprocessError):
            rc = None
        return {"ok": rc == 0, "exit_code": rc, "seconds": _round(time.perf_counter() - t0, 3)}

    def _gpu_memory(self):
        out = {"total_used_mib": None, "processes": []}
        try:
            rc, text = self.run_cmd(["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"])
            if rc == 0 and text.strip():
                out["total_used_mib"] = int(text.split()[0])
            rc, text = self.run_cmd(["nvidia-smi", "--query-compute-apps=pid,process_name,used_memory",
                                     "--format=csv,noheader,nounits"])
            for line in text.splitlines() if rc == 0 else []:
                parts = [p.strip() for p in line.split(",")]
                if len(parts) != 3:
                    continue
                # Basename only: a full path could name a private checkout.
                name = re.split(r"[/\\]", parts[1])[-1]
                out["processes"].append({"pid": int(parts[0]), "name": name, "used_mib": int(parts[2])})
        except (OSError, subprocess.SubprocessError, ValueError) as e:
            out["error"] = type(e).__name__
        return out

    def sample(self):
        return {"service": self._service(), "gpu_health": self._health(), "gpu_memory": self._gpu_memory()}


def _phase(samples):
    lat = [x for s in samples for x in s["service"]["latencies_ms"]]
    used = [s["gpu_memory"]["total_used_mib"] for s in samples if s["gpu_memory"]["total_used_mib"] is not None]
    return {
        "samples": samples,
        "service_p50_ms": _round(percentile(lat, 50), 3),
        "service_errors": sum(s["service"]["errors"] for s in samples),
        "health_failures": sum(1 for s in samples if not s["gpu_health"]["ok"]),
        "max_total_used_mib": max(used, default=None),
    }


def summarize_probes(baseline, during, spike_gpu_memory):
    b, d = _phase(baseline), _phase(during)
    ratio = None
    if b["service_p50_ms"] and d["service_p50_ms"] is not None:
        ratio = _round(d["service_p50_ms"] / b["service_p50_ms"], 4)
    return {
        "status": "run",
        "interval_seconds": PROBE_INTERVAL_SECONDS,
        "requests_per_sample": PROBE_REQUESTS,
        "baseline": b,
        "during": d,
        "service_p50_ratio": ratio,
        "spike_gpu_memory": spike_gpu_memory,
    }


def _timed(prober, start):
    s = prober.sample()
    s["t_seconds"] = _round(time.monotonic() - start, 1)
    return s


def probe_during(prober, stop, wait, samples, start):
    """Sample at once, then after each wait until wait says stop."""
    samples.append(_timed(prober, start))
    while not wait(stop, PROBE_INTERVAL_SECONDS):
        samples.append(_timed(prober, start))


# --- the real detector --------------------------------------------------------------


class LettuceDetector:
    def __init__(self, cfg):
        import torch
        from lettucedetect.models.inference import HallucinationDetector

        self.torch, self.cfg = torch, cfg
        if cfg["threads"]:
            torch.set_num_threads(cfg["threads"])
        if cfg["device"] == "cuda" and cfg["memory_fraction"]:
            torch.cuda.set_per_process_memory_fraction(cfg["memory_fraction"], 0)
        self.det = HallucinationDetector(method="transformer", model_path=cfg["model_path"],
                                         device=cfg["device"])
        self.det.detector.model.to(getattr(torch, cfg["dtype"]))

    def predict(self, context, question, answer):
        return self.det.predict(context=[context], question=question, answer=answer,
                                output_format="spans", min_confidence=0.0)

    def info(self):
        torch = self.torch
        if self.cfg["device"] != "cuda":
            return {"name": "cpu"}
        mib = 1024 * 1024
        total = torch.cuda.get_device_properties(0).total_memory
        return {
            "name": torch.cuda.get_device_name(0),
            "gpu_memory": {
                "peak_reserved_mib": _round(torch.cuda.max_memory_reserved(0) / mib, 1),
                "cap_mib": _round(total * (self.cfg["memory_fraction"] or 1.0) / mib, 1),
            },
        }


def _package_version():
    try:
        from importlib.metadata import version
        return version("lettucedetect")
    except Exception:  # noqa: BLE001 - absent outside the image
        return None


# --- main ---------------------------------------------------------------------------------


def _config(env):
    device = env.get("GROUNDING_DEVICE", "cpu")
    if device not in DEVICE_KIND:
        raise InputError(f"GROUNDING_DEVICE must be cuda or cpu, not {device!r}")
    dtype = env.get("GROUNDING_DTYPE", "float32")
    if dtype not in DTYPES:
        raise InputError(f"GROUNDING_DTYPE must be one of {', '.join(DTYPES)}, not {dtype!r}")
    revision = env.get("GROUNDING_MODEL_REVISION", "").strip()
    if not revision:
        raise InputError("GROUNDING_MODEL_REVISION is required (the image sets it)")
    try:
        threads = int(env["GROUNDING_THREADS"]) if env.get("GROUNDING_THREADS") else None
        fraction = float(env["GROUNDING_GPU_MEMORY_FRACTION"]) if env.get("GROUNDING_GPU_MEMORY_FRACTION") else None
    except ValueError as e:
        raise InputError(f"bad GROUNDING_THREADS or GROUNDING_GPU_MEMORY_FRACTION: {e}") from e
    model = env.get("GROUNDING_MODEL", "KRLabsOrg/lettucedect-v2-mmbert-base")
    return {
        "device": device,
        "dtype": dtype,
        "threads": threads,
        "memory_fraction": fraction if device == "cuda" else None,
        "model": model,
        "revision": revision,
        "model_path": env.get("GROUNDING_MODEL_PATH") or model,
    }


def _probe_config(env):
    url = env.get("GROUNDING_PROBE_SERVICE_URL", "").strip()
    cmd = env.get("GROUNDING_PROBE_GPU_HEALTH_CMD", "").strip()
    if not url or not cmd:
        raise InputError("a cuda run probes the orchestrator's other GPU users: set "
                         "GROUNDING_PROBE_SERVICE_URL and GROUNDING_PROBE_GPU_HEALTH_CMD, "
                         "or pass --skip-probes REASON")
    return ProbeConfig(service_url=url, service_body=env.get("GROUNDING_PROBE_SERVICE_BODY") or None,
                       service_auth=env.get("GROUNDING_PROBE_SERVICE_AUTH") or None, health_cmd=cmd)


def run(argv, *, env, detector_factory, prober_factory, clock, today, wait):
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--real", help="score this labelled real-finding file (real50.json) instead of the full set")
    ap.add_argument("--set-dir", default=str(SET_DIR), help="the grounding-v1 directory (full set)")
    ap.add_argument("--out-dir", default=str(SET_DIR / "results"))
    ap.add_argument("--threshold", type=float, default=DEFAULT_THRESHOLD)
    ap.add_argument("--date", default=today, help="date in the results file name (default: today, UTC)")
    ap.add_argument("--skip-probes", metavar="REASON", help="cuda only: record the probes as not run")
    try:
        args = ap.parse_args(argv)
    except SystemExit as e:
        return 2 if e.code else 0

    try:
        if not 0 < args.threshold <= 1:
            raise InputError(f"--threshold must be in (0, 1], not {args.threshold}")
        if not re.fullmatch(r"\d{4}-\d{2}-\d{2}", args.date):
            raise InputError(f"--date must be YYYY-MM-DD, not {args.date!r}")
        cfg = _config(env)
        set_name = "real50" if args.real else "full"
        if args.real:
            items, inputs = load_real(pathlib.Path(args.real))
        else:
            items, inputs = load_full_set(pathlib.Path(args.set_dir))
        if not items:
            raise InputError("no items to score")
        probe_cfg = None
        if cfg["device"] == "cuda" and not args.skip_probes:
            probe_cfg = _probe_config(env)
    except InputError as e:
        print(f"score: {e}", file=sys.stderr)
        return 2

    kind = DEVICE_KIND[cfg["device"]]
    out = pathlib.Path(args.out_dir) / f"{args.date}-{kind}-{set_name}.json"
    if out.exists():
        print(f"score: {out} exists; every run writes its own file", file=sys.stderr)
        return 1

    prober, baseline, during, stop, thread = None, [], [], threading.Event(), None
    start = time.monotonic()
    if probe_cfg is not None:
        prober = prober_factory(probe_cfg)
        baseline.append(_timed(prober, start))

    t0 = clock()
    detector = detector_factory(cfg)
    load_seconds = clock() - t0

    if prober is not None:
        thread = threading.Thread(target=probe_during, args=(prober, stop, wait, during, start), daemon=True)
        thread.start()
    try:
        scored = score_items(items, detector, args.threshold, clock)
    finally:
        stop.set()
        if thread is not None:
            thread.join()

    info = detector.info() or {}
    if prober is not None:
        probes = summarize_probes(baseline, during, info.get("gpu_memory"))
    elif cfg["device"] == "cuda":
        probes = {"status": "not run", "reason": args.skip_probes}
    else:
        probes = {"status": "not run",
                  "reason": "cpu run: the orchestrator probes apply to the GPU run only"}

    secs = [r["seconds"] for r in scored]
    result = {
        "schema": 1,
        "date": args.date,
        "set": set_name,
        "device": {"kind": kind, "name": info.get("name"), "dtype": cfg["dtype"],
                   "threads": cfg["threads"], "memory_fraction": cfg["memory_fraction"]},
        "model": {"name": cfg["model"], "revision": cfg["revision"], "package": _package_version()},
        "threshold": args.threshold,
        "input": inputs,
        "timing": {
            "model_load_seconds": _round(load_seconds),
            "per_finding_seconds": {"n": len(secs), "p50": _round(percentile(secs, 50)),
                                    "p95": _round(percentile(secs, 95))},
        },
        "marks": summarize_marks(scored, set_name),
        "probes": probes,
        "items": scored,
    }
    try:
        out.parent.mkdir(parents=True, exist_ok=True)
        with open(out, "x", encoding="utf-8") as f:
            f.write(json.dumps(result, indent=2, sort_keys=True) + "\n")
    except OSError as e:
        print(f"score: cannot write {out}: {e}", file=sys.stderr)
        return 1
    m = result["marks"]
    print(f"score: {len(scored)} items, " + ", ".join(f"{k} {v['marked']}/{v['total']}" for k, v in m.items())
          + f" -> {out}")
    return 0


def main(argv=None) -> int:
    return run(
        sys.argv[1:] if argv is None else argv,
        env=dict(os.environ),
        detector_factory=LettuceDetector,
        prober_factory=Prober,
        clock=time.perf_counter,
        today=datetime.datetime.now(datetime.timezone.utc).date().isoformat(),
        wait=lambda stop, interval: stop.wait(interval),
    )


if __name__ == "__main__":
    sys.exit(main())
