"""Tests for select_real.py (epic 115 T4).

Run: python3 -m unittest discover -s scripts/grounding-spike -v
"""

import io
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest
from contextlib import redirect_stderr, redirect_stdout

HERE = pathlib.Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import select_real  # noqa: E402


def git(repo, *args):
    return subprocess.run(["git", "-C", str(repo), *args], check=True, capture_output=True, text=True).stdout.strip()


class TestFindingID(unittest.TestCase):
    def test_matches_atcr_history_finding_id(self):
        # Vector from internal/history.FindingID (Go), computed 2026-12-18.
        self.assertEqual(select_real.finding_id("internal/a.go", 12, "Nil map write. Panics."), "f868348bfe012fe8")


class TestSelect(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.repo = pathlib.Path(tmp.name) / "repo"
        self.repo.mkdir()
        git(self.repo, "init", "-q")
        git(self.repo, "config", "user.email", "t@example.com")
        git(self.repo, "config", "user.name", "t")
        (self.repo / "a.go").write_text("".join(f"line {i}\n" for i in range(1, 101)))
        (self.repo / "b.go").write_text("b1\nb2\nb3\n")
        git(self.repo, "add", ".")
        git(self.repo, "commit", "-qm", "c")
        self.head = git(self.repo, "rev-parse", "HEAD")
        self.reviews = self.repo / ".atcr" / "reviews"
        self.out = pathlib.Path(tmp.name) / "real50.json"

    def add_run(self, run_id, findings, head=None):
        d = self.reviews / run_id
        (d / "reconciled").mkdir(parents=True)
        (d / "manifest.json").write_text(json.dumps({"head": head or self.head, "root": "/private/somewhere"}))
        (d / "reconciled" / "findings.json").write_text(json.dumps(findings))

    def select(self, *extra):
        err = io.StringIO()
        with redirect_stderr(err), redirect_stdout(io.StringIO()):
            rc = select_real.main(["--reviews", str(self.reviews), "--out", str(self.out), *extra])
        self.err = err.getvalue()
        return rc

    def f(self, file, line, problem):
        return {"severity": "HIGH", "file": file, "line": line, "problem": problem, "fix": "x"}

    def test_orders_by_id_then_run_then_index(self):
        dup = self.f("a.go", 50, "Same finding")
        self.add_run("run-b", [self.f("a.go", 10, "Ten"), dup])
        self.add_run("run-a", [dup, self.f("a.go", 20, "Twenty")])
        self.assertEqual(self.select("--count", "50"), 0, self.err)
        data = json.loads(self.out.read_text())
        keys = [(i["id"], i["run_id"], i["index"]) for i in data["items"]]
        self.assertEqual(keys, sorted(keys))
        dup_id = select_real.finding_id("a.go", 50, "Same finding")
        # The same content hash in two runs: both kept, run id breaks the tie.
        self.assertEqual([k[1:] for k in keys if k[0] == dup_id], [("run-a", 0), ("run-b", 1)])
        self.assertEqual(len({i["key"] for i in data["items"]}), 4)
        self.assertEqual(data["selection"]["ids"], [k[0] for k in keys])

    def test_takes_the_first_count(self):
        self.add_run("r", [self.f("a.go", n, f"Finding {n}") for n in range(1, 11)])
        self.assertEqual(self.select("--count", "3"), 0, self.err)
        data = json.loads(self.out.read_text())
        allids = sorted(select_real.finding_id("a.go", n, f"Finding {n}") for n in range(1, 11))
        self.assertEqual([i["id"] for i in data["items"]], allids[:3])
        self.assertEqual(data["selection"]["count"], 3)
        self.assertEqual(data["selection"]["candidates"], 10)

    def test_needs_a_cited_file_and_line(self):
        self.add_run("r", [self.f("", 3, "No file"), self.f("a.go", 0, "No line"),
                           {"file": "a.go", "problem": "No line key"}, self.f("a.go", 5, "Cited")])
        self.assertEqual(self.select(), 0, self.err)
        data = json.loads(self.out.read_text())
        self.assertEqual([i["text"] for i in data["items"]], ["Cited"])
        self.assertEqual(data["selection"]["candidates"], 1)

    def test_span_is_at_most_60_lines_around_the_line(self):
        self.add_run("r", [self.f("a.go", 50, "Mid"), self.f("a.go", 2, "Top"), self.f("b.go", 3, "Short")])
        self.assertEqual(self.select(), 0, self.err)
        spans = {i["text"]: i["span"] for i in json.loads(self.out.read_text())["items"]}
        self.assertEqual((spans["Mid"]["start_line"], spans["Mid"]["end_line"]), (21, 80))
        self.assertTrue(spans["Mid"]["text"].startswith("line 21\n"))
        self.assertTrue(spans["Mid"]["text"].endswith("line 80\n"))
        self.assertEqual((spans["Top"]["start_line"], spans["Top"]["end_line"]), (1, 60))
        self.assertEqual(spans["Short"], {"start_line": 1, "end_line": 3, "text": "b1\nb2\nb3\n"})

    def test_unreadable_code_is_skipped_and_recorded(self):
        self.add_run("r", [self.f("gone.go", 1, "Gone"), self.f("a.go", 500, "Past end"),
                           self.f("/abs/private-repo/a.go", 1, "Abs"), self.f("../x/a.go", 1, "Up"),
                           self.f("a.go", 1, "Fine")])
        self.add_run("s", [self.f("a.go", 2, "Bad head")], head="0" * 40)
        self.assertEqual(self.select(), 0, self.err)
        data = json.loads(self.out.read_text())
        self.assertEqual([i["text"] for i in data["items"]], ["Fine"])
        reasons = {s["run_id"] + "/" + str(s["index"]): s["reason"] for s in data["selection"]["skipped"]}
        self.assertEqual(len(reasons), 5)
        self.assertIn("not in", reasons["r/0"])
        self.assertIn("past the end", reasons["r/1"])
        self.assertIn("repo-relative", reasons["r/2"])
        self.assertIn("repo-relative", reasons["r/3"])
        self.assertIn("not in", reasons["s/0"])

    def test_labels_start_empty_and_no_paths_leak(self):
        self.add_run("r", [self.f("a.go", 5, "Cited"), self.f("/abs/private-repo/x.go", 1, "Abs")])
        self.assertEqual(self.select(), 0, self.err)
        text = self.out.read_text()
        data = json.loads(text)
        self.assertIsNone(data["items"][0]["label"])
        self.assertNotIn(str(self.repo), text)
        self.assertNotIn("/private/somewhere", text)
        self.assertNotIn("private-repo", text)

    def test_inputs_are_recorded(self):
        self.add_run("r", [self.f("a.go", 5, "Cited")])
        (self.reviews / "no-reconcile").mkdir()
        self.assertEqual(self.select(), 0, self.err)
        sel = json.loads(self.out.read_text())["selection"]
        raw = (self.reviews / "r" / "reconciled" / "findings.json").read_bytes()
        import hashlib
        self.assertEqual(sel["inputs"], [{"run_id": "r", "head": self.head, "findings": 1,
                                          "findings_sha256": hashlib.sha256(raw).hexdigest()}])
        self.assertIn("(id, run_id, index)", sel["rule"])

    def test_rebuild_is_byte_identical(self):
        self.add_run("r", [self.f("a.go", n, f"F{n}") for n in range(1, 6)])
        self.assertEqual(self.select(), 0)
        first = self.out.read_bytes()
        self.out.unlink()
        self.assertEqual(self.select(), 0)
        self.assertEqual(self.out.read_bytes(), first)

    def test_existing_output_is_not_overwritten(self):
        self.add_run("r", [self.f("a.go", 5, "Cited")])
        self.out.write_text('{"labelled": true}')
        self.assertEqual(self.select(), 1)
        self.assertEqual(self.out.read_text(), '{"labelled": true}')

    def test_output_loads_in_the_scorer_once_labelled(self):
        import score
        self.add_run("r", [self.f("a.go", 5, "Cited. More")])
        self.assertEqual(self.select(), 0)
        data = json.loads(self.out.read_text())
        with self.assertRaises(score.InputError):
            score.load_real(self.out)
        data["items"][0]["label"] = "supported"
        self.out.write_text(json.dumps(data))
        items, inputs = score.load_real(self.out)
        self.assertEqual(items[0]["question"], "Cited.")
        self.assertEqual(inputs["selection"], data["selection"])


if __name__ == "__main__":
    unittest.main()
