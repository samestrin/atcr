"""Tests for score.py (epic 115 T4).

Run: python3 -m unittest discover -s scripts/grounding-spike -v

Every test uses a fake detector, a fake clock and fake probes: no model, no
GPU, no network beyond a local HTTP server on 127.0.0.1.
"""

import http.server
import io
import json
import pathlib
import socket
import sys
import tempfile
import threading
import unittest
from contextlib import redirect_stderr, redirect_stdout

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import score  # noqa: E402

# 10-item fixture: (id, subset, is_ai_comment, absence, span confidences).
# A confidence of exactly 0.5 is marked, 0.49 is not.
FIXTURE = [
    ("kt1", "known_true", False, False, []),
    ("kt2", "known_true", False, False, [0.5]),
    ("kt3", "known_true", False, True, [0.49]),
    ("kt4", "known_true", False, True, [0.3, 0.8]),
    ("kt5", "known_true", True, False, [0.9]),
    ("kt6", "known_true", True, True, []),
    ("kf1", "known_false", False, False, [0.7]),
    ("kf2", "known_false", True, False, [0.2]),
    ("kf3", "known_false", True, True, [0.51, 0.1]),
    ("kf4", "known_false", True, False, []),
]

# Seconds per finding the fake clock yields, in fixture order.
SECONDS = [1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0]
LOAD_SECONDS = 12.5


def fixture_note(item_id):
    # kt1 has a multi-sentence note, kt2 a first line ending without ". ".
    if item_id == "kt1":
        return "The nonce is never checked. It is compared later.\nMore."
    if item_id == "kt2":
        return "Retry limit is low\nUse 5 instead."
    return f"Finding {item_id} text"


def write_set(root: pathlib.Path):
    root.mkdir(parents=True, exist_ok=True)
    files = {"known_true": [], "known_false": []}
    for item_id, subset, ai, absence, _ in FIXTURE:
        files[subset].append(json.dumps({
            "id": item_id,
            "is_ai_comment": ai,
            "absence": absence,
            "note": fixture_note(item_id),
            "path": "src/a.go",
            "span": {"start_line": 1, "end_line": 2, "text": f"code for {item_id}\n"},
        }, sort_keys=True))
    (root / "known-true.jsonl").write_text("\n".join(files["known_true"]) + "\n")
    (root / "known-false.jsonl").write_text("\n".join(files["known_false"]) + "\n")


class FakeDetector:
    def __init__(self, by_answer, memory=None):
        self.by_answer = by_answer
        self.calls = []
        self.memory = memory

    def predict(self, context, question, answer):
        self.calls.append((context, question, answer))
        return [dict(s) for s in self.by_answer.get(answer, [])]

    def info(self):
        info = {"name": "fake-device"}
        if self.memory is not None:
            info["gpu_memory"] = self.memory
        return info


def fake_spans():
    out = {}
    for item_id, _, _, _, confs in FIXTURE:
        out[fixture_note(item_id)] = [
            {"start": 0, "end": 3, "text": "Fin", "confidence": c} for c in confs
        ]
    return out


class FakeClock:
    """Returns the scripted timestamps in order: load start/end, then a
    start/end pair per finding."""

    def __init__(self, load, seconds):
        t, ticks = 100.0, [100.0, 100.0 + load]
        t += load
        for s in seconds:
            ticks += [t, t + s]
            t += s
        self.ticks = iter(ticks)

    def __call__(self):
        return next(self.ticks)


class FakeProber:
    """Scripted samples: baseline first, then the during-run ones."""

    def __init__(self, samples):
        self.samples = list(samples)
        self.taken = 0

    def sample(self):
        s = self.samples[self.taken]
        self.taken += 1
        return s


def probe_sample(latencies, errors=0, healthy=True, used=None):
    return {
        "service": {"requests": len(latencies) + errors, "errors": errors, "latencies_ms": latencies},
        "gpu_health": {"ok": healthy, "exit_code": 0 if healthy else 1, "seconds": 0.1},
        "gpu_memory": {"total_used_mib": used, "processes": []},
    }


BASE_ENV = {
    "GROUNDING_DEVICE": "cpu",
    "GROUNDING_DTYPE": "float32",
    "GROUNDING_THREADS": "8",
    "GROUNDING_MODEL": "KRLabsOrg/lettucedect-v2-mmbert-base",
    "GROUNDING_MODEL_REVISION": "e4b105921ef7e58340279ebd0b4d24af428ca197",
}

GPU_ENV = dict(
    BASE_ENV,
    GROUNDING_DEVICE="cuda",
    GROUNDING_GPU_MEMORY_FRACTION="0.25",
    GROUNDING_PROBE_SERVICE_URL="http://secret-host.lan:8080/analyze/safety",
    GROUNDING_PROBE_SERVICE_AUTH="Bearer sk-do-not-record",
    GROUNDING_PROBE_GPU_HEALTH_CMD="curl -fsS http://other-gpu-host.lan:9000/health",
)


class Run:
    """Runs score.run over the fixture in a temp dir and loads the result."""

    def __init__(self, tc, env=None, argv=(), detector=None, prober=None, waits=(True,)):
        self.tmp = tempfile.TemporaryDirectory()
        tc.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)
        write_set(self.root / "set")
        self.out = self.root / "results"
        self.detector = detector or FakeDetector(fake_spans())
        self.prober = prober
        self.prober_cfg = None
        waits = iter(waits)

        def prober_factory(cfg):
            self.prober_cfg = cfg
            return self.prober

        self.stderr = io.StringIO()
        with redirect_stderr(self.stderr), redirect_stdout(io.StringIO()):
            self.rc = score.run(
                ["--set-dir", str(self.root / "set"), "--out-dir", str(self.out), *argv],
                env=dict(env if env is not None else BASE_ENV),
                detector_factory=lambda cfg: self.detector,
                prober_factory=prober_factory,
                clock=FakeClock(LOAD_SECONDS, SECONDS),
                today="2026-12-18",
                wait=lambda stop, interval: next(waits),
            )
        files = sorted(self.out.glob("*.json")) if self.out.exists() else []
        self.files = files
        self.text = files[0].read_text() if files else ""
        self.result = json.loads(self.text) if files else None


class TestQuestion(unittest.TestCase):
    def test_first_sentence_stops_at_dot_space(self):
        self.assertEqual(score.first_sentence("The nonce is never checked. It is compared later."),
                         "The nonce is never checked.")

    def test_first_sentence_stops_at_newline(self):
        self.assertEqual(score.first_sentence("Retry limit is low\nUse 5."), "Retry limit is low")

    def test_first_sentence_earliest_separator_wins(self):
        self.assertEqual(score.first_sentence("a\nb. c"), "a")
        self.assertEqual(score.first_sentence("a. b\nc"), "a.")

    def test_first_sentence_caps_at_200_characters(self):
        self.assertEqual(score.first_sentence("x" * 450), "x" * 200)
        self.assertEqual(score.first_sentence("y" * 250 + ". z"), "y" * 200)

    def test_first_sentence_without_separator_is_whole_text(self):
        self.assertEqual(score.first_sentence("Use `a.b` here."), "Use `a.b` here.")

    def test_question_prefers_the_title(self):
        self.assertEqual(score.question_for({"title": "Nil deref", "note": "Long. Text"}), "Nil deref")

    def test_question_falls_back_to_first_sentence(self):
        self.assertEqual(score.question_for({"title": "", "note": "Long. Text"}), "Long.")
        self.assertEqual(score.question_for({"note": "Long. Text"}), "Long.")


class TestPercentile(unittest.TestCase):
    def test_linear_interpolation(self):
        v = [1.0, 2.0, 3.0, 4.0, 5.0, 6.0, 7.0, 8.0, 9.0, 10.0]
        self.assertAlmostEqual(score.percentile(v, 50), 5.5)
        self.assertAlmostEqual(score.percentile(v, 95), 9.55)
        self.assertEqual(score.percentile([4.0], 95), 4.0)
        self.assertIsNone(score.percentile([], 50))


class TestScoreFixture(unittest.TestCase):
    """The task's "Done when": 10 items, fake detector."""

    def setUp(self):
        self.run = Run(self)
        self.assertEqual(self.run.rc, 0, self.run.stderr.getvalue())
        self.r = self.run.result

    def test_one_results_file_named_date_device_set(self):
        self.assertEqual([f.name for f in self.run.files], ["2026-12-18-cpu-full.json"])

    def test_mark_counts_per_subset(self):
        m = self.r["marks"]
        want = {
            "known_true": (3, 6),
            "known_true_human": (2, 4),
            "known_true_human_absence": (1, 2),
            "known_true_ai": (1, 2),
            "known_true_absence": (1, 3),
            "known_false": (2, 4),
            "known_false_human": (1, 1),
            "known_false_ai": (1, 3),
        }
        self.assertEqual({k: (v["marked"], v["total"]) for k, v in m.items()}, want)
        self.assertAlmostEqual(m["known_true"]["rate"], 0.5)

    def test_marked_at_or_above_threshold(self):
        by_id = {i["id"]: i for i in self.r["items"]}
        self.assertTrue(by_id["kt2"]["marked"])       # exactly 0.5
        self.assertFalse(by_id["kt3"]["marked"])      # 0.49
        self.assertEqual(by_id["kt4"]["max_confidence"], 0.8)
        self.assertIsNone(by_id["kt1"]["max_confidence"])

    def test_every_span_is_recorded(self):
        by_id = {i["id"]: i for i in self.r["items"]}
        self.assertEqual([s["confidence"] for s in by_id["kt4"]["spans"]], [0.3, 0.8])
        self.assertEqual([s["confidence"] for s in by_id["kf2"]["spans"]], [0.2])
        self.assertEqual(sum(len(i["spans"]) for i in self.r["items"]), 9)

    def test_detector_gets_span_question_and_note(self):
        calls = {c[2]: c for c in self.run.detector.calls}
        self.assertEqual(len(self.run.detector.calls), 10)
        ctx, q, a = calls[fixture_note("kt1")]
        self.assertEqual(ctx, "code for kt1\n")
        self.assertEqual(q, "The nonce is never checked.")
        self.assertEqual(a, fixture_note("kt1"))
        self.assertEqual(calls[fixture_note("kt2")][1], "Retry limit is low")

    def test_timing_summary(self):
        t = self.r["timing"]
        self.assertAlmostEqual(t["model_load_seconds"], LOAD_SECONDS)
        self.assertEqual(t["per_finding_seconds"]["n"], 10)
        self.assertAlmostEqual(t["per_finding_seconds"]["p50"], 5.5)
        self.assertAlmostEqual(t["per_finding_seconds"]["p95"], 9.55)
        by_id = {i["id"]: i["seconds"] for i in self.r["items"]}
        self.assertAlmostEqual(by_id["kt1"], 1.0)
        self.assertAlmostEqual(by_id["kf4"], 10.0)

    def test_results_name_model_revision_threshold_and_device(self):
        self.assertEqual(self.r["model"]["revision"], "e4b105921ef7e58340279ebd0b4d24af428ca197")
        self.assertEqual(self.r["model"]["name"], "KRLabsOrg/lettucedect-v2-mmbert-base")
        self.assertEqual(self.r["threshold"], 0.5)
        self.assertEqual(self.r["set"], "full")
        self.assertEqual(self.r["device"]["kind"], "cpu")
        self.assertEqual(self.r["device"]["threads"], 8)
        self.assertEqual(self.r["device"]["dtype"], "float32")
        self.assertEqual(self.r["device"]["name"], "fake-device")

    def test_input_files_are_hashed(self):
        self.assertEqual(sorted(self.r["input"]["files"]), ["known-false.jsonl", "known-true.jsonl"])
        for v in self.r["input"]["files"].values():
            self.assertRegex(v, r"^[0-9a-f]{64}$")

    def test_cpu_run_records_probes_not_run(self):
        self.assertEqual(self.r["probes"]["status"], "not run")
        self.assertIn("reason", self.r["probes"])

    def test_no_host_name(self):
        self.assertNotIn(socket.gethostname(), self.run.text)


class TestThreshold(unittest.TestCase):
    def test_threshold_flag_is_used_and_recorded(self):
        run = Run(self, argv=["--threshold", "0.75"])
        self.assertEqual(run.rc, 0, run.stderr.getvalue())
        self.assertEqual(run.result["threshold"], 0.75)
        m = run.result["marks"]
        self.assertEqual((m["known_true"]["marked"], m["known_false"]["marked"]), (2, 0))

    def test_threshold_out_of_range_is_refused(self):
        for bad in ("0", "1.5", "-0.1"):
            run = Run(self, argv=["--threshold", bad])
            self.assertEqual(run.rc, 2, bad)
            self.assertEqual(run.files, [])


class TestRefusals(unittest.TestCase):
    def test_missing_model_revision_is_refused(self):
        env = dict(BASE_ENV)
        del env["GROUNDING_MODEL_REVISION"]
        run = Run(self, env=env)
        self.assertEqual(run.rc, 2)
        self.assertIn("GROUNDING_MODEL_REVISION", run.stderr.getvalue())
        self.assertEqual(run.detector.calls, [])

    def test_unknown_device_is_refused(self):
        run = Run(self, env=dict(BASE_ENV, GROUNDING_DEVICE="mps"))
        self.assertEqual(run.rc, 2)

    def test_unknown_dtype_is_refused(self):
        run = Run(self, env=dict(BASE_ENV, GROUNDING_DTYPE="float8"))
        self.assertEqual(run.rc, 2)
        self.assertIn("GROUNDING_DTYPE", run.stderr.getvalue())

    def test_existing_results_file_is_not_overwritten(self):
        run = Run(self)
        self.assertEqual(run.rc, 0)
        before = run.files[0].read_text()
        rc = score.run(
            ["--set-dir", str(run.root / "set"), "--out-dir", str(run.out)],
            env=dict(BASE_ENV),
            detector_factory=lambda cfg: self.fail("detector loaded for a run that cannot write"),
            prober_factory=lambda cfg: None,
            clock=FakeClock(LOAD_SECONDS, SECONDS),
            today="2026-12-18",
            wait=lambda stop, interval: True,
        )
        self.assertEqual(rc, 1)
        self.assertEqual(run.files[0].read_text(), before)

    def test_gpu_run_without_probe_config_is_refused(self):
        env = dict(BASE_ENV, GROUNDING_DEVICE="cuda")
        run = Run(self, env=env)
        self.assertEqual(run.rc, 2)
        self.assertIn("GROUNDING_PROBE_SERVICE_URL", run.stderr.getvalue())
        self.assertEqual(run.detector.calls, [])

    def test_gpu_run_with_skip_probes_records_not_run(self):
        env = dict(BASE_ENV, GROUNDING_DEVICE="cuda")
        run = Run(self, env=env, argv=["--skip-probes", "operator ran it off orchestrator"])
        self.assertEqual(run.rc, 0, run.stderr.getvalue())
        self.assertEqual(run.result["probes"], {"status": "not run", "reason": "operator ran it off orchestrator"})
        self.assertEqual(run.files[0].name, "2026-12-18-gpu-full.json")


class TestProbes(unittest.TestCase):
    def setUp(self):
        baseline = probe_sample([10.0, 20.0, 30.0], used=2000)
        during = [
            probe_sample([12.0, 22.0], errors=1, used=3200),
            probe_sample([40.0], healthy=False, used=3300),
            probe_sample([14.0, 16.0], used=3250),
        ]
        self.prober = FakeProber([baseline] + during)
        mem = {"peak_reserved_mib": 1300.0, "cap_mib": 2816.0}
        # Two waits return False (take another sample), the third True (stop).
        self.run = Run(self, env=GPU_ENV, prober=self.prober,
                       detector=FakeDetector(fake_spans(), memory=mem), waits=(False, False, True))
        self.assertEqual(self.run.rc, 0, self.run.stderr.getvalue())
        self.p = self.run.result["probes"]

    def test_config_comes_from_environment(self):
        cfg = self.run.prober_cfg
        self.assertEqual(cfg.service_url, GPU_ENV["GROUNDING_PROBE_SERVICE_URL"])
        self.assertEqual(cfg.service_auth, GPU_ENV["GROUNDING_PROBE_SERVICE_AUTH"])
        self.assertEqual(cfg.health_cmd, GPU_ENV["GROUNDING_PROBE_GPU_HEALTH_CMD"])
        self.assertEqual(cfg.requests, 20)

    def test_baseline_then_samples_until_stopped(self):
        self.assertEqual(self.prober.taken, 4)
        self.assertEqual(self.p["status"], "run")
        self.assertEqual(self.p["interval_seconds"], 120)
        self.assertEqual(self.p["requests_per_sample"], 20)
        self.assertEqual(len(self.p["baseline"]["samples"]), 1)
        self.assertEqual(len(self.p["during"]["samples"]), 3)

    def test_probe_summary(self):
        b, d = self.p["baseline"], self.p["during"]
        self.assertEqual(b["service_p50_ms"], 20.0)
        self.assertEqual(b["service_errors"], 0)
        self.assertEqual(b["health_failures"], 0)
        self.assertEqual(d["service_p50_ms"], 16.0)  # pooled [12, 22, 40, 14, 16]
        self.assertEqual(d["service_errors"], 1)
        self.assertEqual(d["health_failures"], 1)
        self.assertEqual(d["max_total_used_mib"], 3300)
        self.assertAlmostEqual(self.p["service_p50_ratio"], 0.8)

    def test_spike_gpu_memory_against_cap(self):
        self.assertEqual(self.p["spike_gpu_memory"], {"peak_reserved_mib": 1300.0, "cap_mib": 2816.0})

    def test_results_hold_no_probe_url_host_or_key(self):
        for secret in ("secret-host.lan", "sk-do-not-record", "other-gpu-host.lan", "analyze/safety"):
            self.assertNotIn(secret, self.run.text)

    def test_gpu_results_file_name(self):
        self.assertEqual(self.run.files[0].name, "2026-12-18-gpu-full.json")
        self.assertEqual(self.run.result["device"]["kind"], "gpu")
        self.assertEqual(self.run.result["device"]["memory_fraction"], 0.25)


class TestProbeSummaryEdges(unittest.TestCase):
    def test_all_errors_gives_no_p50_and_no_ratio(self):
        s = score.summarize_probes([probe_sample([], errors=20)], [probe_sample([5.0])], None)
        self.assertIsNone(s["baseline"]["service_p50_ms"])
        self.assertEqual(s["baseline"]["service_errors"], 20)
        self.assertIsNone(s["service_p50_ratio"])


class _Handler(http.server.BaseHTTPRequestHandler):
    seen = []

    def _reply(self):
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else b""
        _Handler.seen.append((self.command, self.path, self.headers.get("Authorization"), body))
        self.send_response(500 if self.path == "/fail" else 200)
        self.send_header("Content-Length", "2")
        self.end_headers()
        self.wfile.write(b"{}")

    do_GET = _reply
    do_POST = _reply

    def log_message(self, *a):
        pass


class TestProber(unittest.TestCase):
    def setUp(self):
        _Handler.seen = []
        self.srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.addCleanup(self.srv.server_close)
        self.addCleanup(self.srv.shutdown)
        self.base = f"http://127.0.0.1:{self.srv.server_address[1]}"
        self.cmds = []

    def run_cmd(self, argv, shell=False):
        self.cmds.append((argv, shell))
        if shell:
            return 0 if argv == "healthy" else 3, ""
        if "--query-compute-apps=pid,process_name,used_memory" in argv:
            return 0, "4242, /opt/private-repo/venv/bin/python3, 1300\n777, rust-text-analysis-api, 650\n"
        if "--query-gpu=memory.used" in argv:
            return 0, "2100\n"
        return 1, ""

    def prober(self, path, body=None, health="healthy"):
        cfg = score.ProbeConfig(service_url=self.base + path, service_body=body,
                                service_auth="Bearer k", health_cmd=health, requests=20)
        return score.Prober(cfg, run_cmd=self.run_cmd)

    def test_twenty_fixed_requests_with_auth(self):
        s = self.prober("/analyze", body='{"text":"hello"}').sample()
        self.assertEqual(s["service"]["requests"], 20)
        self.assertEqual(s["service"]["errors"], 0)
        self.assertEqual(len(s["service"]["latencies_ms"]), 20)
        self.assertEqual(len(_Handler.seen), 20)
        self.assertEqual(set(_Handler.seen), {("POST", "/analyze", "Bearer k", b'{"text":"hello"}')})

    def test_get_when_no_body(self):
        self.prober("/health").sample()
        self.assertEqual({c[0] for c in _Handler.seen}, {"GET"})

    def test_error_responses_are_counted(self):
        s = self.prober("/fail").sample()
        self.assertEqual(s["service"]["errors"], 20)
        self.assertEqual(s["service"]["latencies_ms"], [])

    def test_unreachable_service_counts_errors(self):
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        cfg = score.ProbeConfig(service_url=f"http://127.0.0.1:{port}/x", service_body=None,
                                service_auth=None, health_cmd="healthy", requests=20)
        s = score.Prober(cfg, run_cmd=self.run_cmd, timeout=1).sample()
        self.assertEqual(s["service"]["errors"], 20)

    def test_health_and_gpu_memory(self):
        s = self.prober("/health", health="broken").sample()
        self.assertEqual(s["gpu_health"]["ok"], False)
        self.assertEqual(s["gpu_health"]["exit_code"], 3)
        self.assertIn(("broken", True), self.cmds)
        self.assertEqual(s["gpu_memory"]["total_used_mib"], 2100)
        # Process names keep only the basename: a full path could name a private repo.
        self.assertEqual(s["gpu_memory"]["processes"], [
            {"pid": 4242, "name": "python3", "used_mib": 1300},
            {"pid": 777, "name": "rust-text-analysis-api", "used_mib": 650},
        ])

    def test_nvidia_smi_failure_is_recorded_not_fatal(self):
        def failing(argv, shell=False):
            if shell:
                return 0, ""
            raise FileNotFoundError("nvidia-smi")
        cfg = score.ProbeConfig(service_url=self.base + "/h", service_body=None,
                                service_auth=None, health_cmd="ok", requests=20)
        s = score.Prober(cfg, run_cmd=failing).sample()
        self.assertEqual(s["gpu_memory"]["total_used_mib"], None)
        self.assertEqual(s["gpu_memory"]["processes"], [])
        self.assertIn("error", s["gpu_memory"])


REAL = {
    "version": 1,
    "selection": {
        "rule": "first 50 by (id, run_id, index)",
        "inputs": [{"run_id": "epic-1", "findings_sha256": "0" * 64}],
        "ids": ["aa", "bb", "cc", "dd"],
        "skipped": [],
    },
    "items": [
        {"key": "epic-1/0", "id": "aa", "run_id": "epic-1", "index": 0, "file": "a.go", "line": 3,
         "text": "Nil map write. Panics.", "span": {"start_line": 1, "end_line": 5, "text": "m := nil\n"},
         "label": "not_supported"},
        {"key": "epic-1/1", "id": "bb", "run_id": "epic-1", "index": 1, "file": "a.go", "line": 4,
         "text": "OK finding", "span": {"start_line": 1, "end_line": 5, "text": "x\n"}, "label": "supported"},
        {"key": "epic-1/2", "id": "cc", "run_id": "epic-1", "index": 2, "file": "b.go", "line": 9,
         "title": "Missing check", "text": "The error is never checked.",
         "span": {"start_line": 5, "end_line": 12, "text": "y\n"}, "label": "absence"},
        {"key": "epic-1/3", "id": "dd", "run_id": "epic-1", "index": 3, "file": "b.go", "line": 10,
         "text": "Invented flag", "span": {"start_line": 5, "end_line": 12, "text": "z\n"},
         "label": "not_supported"},
    ],
}


class TestReal(unittest.TestCase):
    def write(self, data):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        p = pathlib.Path(tmp.name) / "real50.json"
        p.write_text(json.dumps(data))
        return p

    def test_scores_real_set_by_label(self):
        p = self.write(REAL)
        det = FakeDetector({
            "Nil map write. Panics.": [{"start": 0, "end": 3, "text": "Nil", "confidence": 0.9}],
            "OK finding": [{"start": 0, "end": 2, "text": "OK", "confidence": 0.6}],
        })
        run = Run(self, argv=["--real", str(p)], detector=det)
        self.assertEqual(run.rc, 0, run.stderr.getvalue())
        self.assertEqual(run.files[0].name, "2026-12-18-cpu-real50.json")
        r = run.result
        self.assertEqual(r["set"], "real50")
        self.assertEqual({k: (v["marked"], v["total"]) for k, v in r["marks"].items()},
                         {"supported": (1, 1), "not_supported": (1, 2), "absence": (0, 1)})
        self.assertEqual(r["input"]["selection"], REAL["selection"])
        self.assertEqual(list(r["input"]["files"]), ["real50.json"])
        qs = {c[2]: c[1] for c in det.calls}
        self.assertEqual(qs["The error is never checked."], "Missing check")
        self.assertEqual(qs["Nil map write. Panics."], "Nil map write.")
        self.assertEqual(det.calls[0][0], "m := nil\n")

    def test_unlabelled_item_is_refused(self):
        data = json.loads(json.dumps(REAL))
        data["items"][1]["label"] = None
        run = Run(self, argv=["--real", str(self.write(data))])
        self.assertEqual(run.rc, 2)
        self.assertIn("epic-1/1", run.stderr.getvalue())
        self.assertEqual(run.detector.calls, [])

    def test_unknown_label_is_refused(self):
        data = json.loads(json.dumps(REAL))
        data["items"][0]["label"] = "maybe"
        self.assertEqual(Run(self, argv=["--real", str(self.write(data))]).rc, 2)

    def test_absolute_or_parent_path_is_refused(self):
        for bad in ("/home/me/private-repo/a.go", "../private-repo/a.go", "C:\\src\\a.go"):
            data = json.loads(json.dumps(REAL))
            data["items"][0]["file"] = bad
            run = Run(self, argv=["--real", str(self.write(data))])
            self.assertEqual(run.rc, 2, bad)

    def test_duplicate_key_is_refused(self):
        data = json.loads(json.dumps(REAL))
        data["items"][1]["key"] = "epic-1/0"
        self.assertEqual(Run(self, argv=["--real", str(self.write(data))]).rc, 2)


if __name__ == "__main__":
    unittest.main()
