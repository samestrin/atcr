"""Tests for build_set.py (epic 115 T1).

Run: python3 -m unittest discover -s scripts/grounding-spike -v

The real-data test (TestCommittedSet) rebuilds benchmarks/grounding-v1/ from
the pinned upstream dataset and compares it byte for byte with the committed
files. It needs the dataset on disk: set GROUNDING_DATASET to the path of
positive_samples.json at the pinned commit (CI downloads it); it skips
otherwise.
"""

import filecmp
import hashlib
import json
import os
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
REPO = HERE.parent.parent
sys.path.insert(0, str(HERE))

import build_set  # noqa: E402

DIFF = """\
diff --git a/src/auth.go b/src/auth.go
index 1111111..2222222 100644
--- a/src/auth.go
+++ b/src/auth.go
@@ -10,4 +10,5 @@ func Login() {
 	token := newToken()
-	if token == nil {
+	retryLimit := 3
+	if validateNonce(token) {
 		return storeToken(token, 30)
 	}
diff --git a/src/big.py b/src/big.py
--- a/src/big.py
+++ b/src/big.py
@@ -1,0 +1,100 @@
""" + "".join(f"+line_{i} = {i}\n" for i in range(1, 101))

RECORDS = [
    {
        "githubPrUrl": "https://github.com/Acme/Widget/pull/7",
        "source_commit": "a" * 40,
        "target_commit": "b" * 40,
        "comments": [
            {   # identifier perturbation, absence claim, AI-retained
                "is_ai_comment": True, "source_model": "GPT-5.2",
                "note": "The result of `validateNonce` is never checked against the stored nonce.\n",
                "path": "src/auth.go", "side": "right", "from_line": 12, "to_line": 12,
                "category": "Security Vulnerability",
            },
            {   # number perturbation, human-authored, not absence
                "is_ai_comment": False, "source_model": "",
                "note": "A retry limit of 3 is too low for flaky networks.",
                "path": "src/auth.go", "side": "right", "from_line": 11, "to_line": 11,
                "category": "Code Defect",
            },
            {   # no identifier or number: no known-false twin
                "is_ai_comment": False, "source_model": "",
                "note": "Typo in the comment above.",
                "path": "src/auth.go", "side": "right", "from_line": 10, "to_line": 10,
                "category": "Maintainability and Readability",
            },
            {   # outside every hunk
                "is_ai_comment": True, "source_model": "GLM-4.7",
                "note": "Unrelated `storeToken` remark.",
                "path": "src/auth.go", "side": "right", "from_line": 99, "to_line": 99,
                "category": "Code Defect",
            },
            {   # file the diff does not change
                "is_ai_comment": True, "source_model": "GLM-4.7",
                "note": "Other file.",
                "path": "src/other.go", "side": "right", "from_line": 1, "to_line": 1,
                "category": "Code Defect",
            },
            {   # long hunk: span is capped at 60 lines
                "is_ai_comment": True, "source_model": "Gemini-3-Pro",
                "note": "`line_50` should be a constant.",
                "path": "src/big.py", "side": "right", "from_line": 50, "to_line": 50,
                "category": "Maintainability and Readability",
            },
        ],
    },
    {   # a record outside standard-v1 is ignored
        "githubPrUrl": "https://github.com/Other/Repo/pull/1",
        "source_commit": "c" * 40,
        "target_commit": "d" * 40,
        "comments": [{
            "is_ai_comment": False, "source_model": "", "note": "x", "path": "a",
            "side": "right", "from_line": 1, "to_line": 1, "category": "Code Defect",
        }],
    },
]


def make_suite(root: pathlib.Path) -> pathlib.Path:
    suite = root / "standard-v1"
    suite.mkdir()
    (suite / "suite.json").write_text(json.dumps({
        "suite": "standard-v1", "suite_version": "1.0.0",
        "cases": [{"id": "acme-widget-pr-7", "diff": "acme-widget-pr-7.diff",
                   "expected_categories": ["correctness"]}],
    }))
    (suite / "acme-widget-pr-7.diff").write_text(DIFF)
    return suite


def read_jsonl(path):
    return [json.loads(line) for line in path.read_text().splitlines()]


class TestHunks(unittest.TestCase):
    def test_parse_new_side_ranges(self):
        files = build_set.parse_diff(DIFF)
        self.assertEqual(sorted(files), ["src/auth.go", "src/big.py"])
        (h,) = files["src/auth.go"]
        self.assertEqual((h.new_start, h.new_end), (10, 14))

    def test_span_inside_hunk(self):
        files = build_set.parse_diff(DIFF)
        span = build_set.code_span(files, "src/auth.go", 12)
        self.assertIsNotNone(span)
        self.assertIn("validateNonce(token)", span.text)
        self.assertIn("-\tif token == nil {", span.text)  # removed lines stay
        self.assertEqual((span.start_line, span.end_line), (10, 14))

    def test_span_outside_hunk_or_file(self):
        files = build_set.parse_diff(DIFF)
        self.assertIsNone(build_set.code_span(files, "src/auth.go", 99))
        self.assertIsNone(build_set.code_span(files, "src/other.go", 1))

    def test_span_capped_at_60_lines_around_line(self):
        files = build_set.parse_diff(DIFF)
        span = build_set.code_span(files, "src/big.py", 50)
        lines = span.text.splitlines()
        self.assertEqual(len(lines), build_set.MAX_SPAN_LINES)
        self.assertIn("+line_50 = 50", lines)
        self.assertLessEqual(span.start_line, 50)
        self.assertGreaterEqual(span.end_line, 50)
        # clamped at the hunk edge rather than shrunk
        edge = build_set.code_span(files, "src/big.py", 1)
        self.assertEqual(len(edge.text.splitlines()), build_set.MAX_SPAN_LINES)
        self.assertEqual(edge.start_line, 1)


class TestAbsence(unittest.TestCase):
    ABSENT = [
        "The error returned by Close is never checked.",
        "Missing null check before dereferencing `cfg`.",
        "This function does not check whether the slice is empty.",
        "There is no error handling for the HTTP call.",
        "The input is not validated before use.",
        "The handler lacks a timeout.",
        "The lock is released without checking the return value.",
        "`ctx` isn't cancelled on the error path.",
        "The cache entry is never cleared after logout.",
        "Fails to handle the case where the list is empty.",
        # real standard-v1 notes the first marker list missed
        "Potential security issue: Nonce is not being cleared after validation.",
        "Remove async keyword as this method doesn't perform any asynchronous operations.",
    ]
    PRESENT = [
        "Consider renaming `tmp` to something descriptive.",
        "This loop is O(n^2); a map lookup would be O(n).",
        "The nonce is generated once at construction, so it can be replayed.",
        "Use `string` instead of `String`.",
        "Typo: 'recieve' should be 'receive'.",
        "This duplicates the logic in validateAuthState.",
        "Not sure this is thread-safe under concurrent writes.",
    ]

    def test_tags_absence_claims(self):
        for note in self.ABSENT:
            with self.subTest(note=note):
                self.assertTrue(build_set.absence_markers(note), note)

    def test_leaves_other_claims_untagged(self):
        for note in self.PRESENT:
            with self.subTest(note=note):
                self.assertEqual(build_set.absence_markers(note), [], note)

    # Real standard-v1 notes the first marker list got wrong (PR #1100 review):
    # curly apostrophes missed, and conditionals, style notes and fenced
    # suggestion code tagged.
    REAL = json.loads((HERE / "testdata" / "absence_notes.json").read_text(encoding="utf-8"))

    def test_real_absence_notes_tagged(self):
        for item in self.REAL["absence"]:
            with self.subTest(id=item["id"]):
                self.assertTrue(build_set.absence_markers(item["note"]), item["note"])

    def test_real_non_absence_notes_untagged(self):
        for item in self.REAL["not_absence"]:
            with self.subTest(id=item["id"]):
                self.assertEqual(build_set.absence_markers(item["note"]), [], item["note"])

    def test_fenced_code_is_ignored(self):
        note = "Formatting only.\n\n```python\nlog('value is missing')\n```"
        self.assertEqual(build_set.absence_markers(note), [])
        self.assertTrue(build_set.absence_markers(note + "\nThe value is never checked."))


class TestPerturb(unittest.TestCase):
    SPAN = "+\tif validateNonce(token) {\n \t\treturn storeToken(token, 30)\n+\tretryLimit := 3\n"
    POOL = ["fetchUserProfile", "storeToken", "validateNonce", "parse_header"]

    def rng(self, key="k"):
        return build_set.item_rng(115, key)

    def test_identifier_replaced_by_one_absent_from_span(self):
        note = "The result of `validateNonce` is never checked."
        p = build_set.perturb(note, self.SPAN, self.POOL, self.rng())
        self.assertEqual(p.kind, "identifier")
        self.assertEqual(p.original, "validateNonce")
        self.assertIn(p.replacement, ("fetchUserProfile", "parse_header"))
        self.assertIsNone(build_set.check_perturbation(note, p.text, self.SPAN))

    def test_number_changed_when_no_identifier(self):
        note = "A limit of 3 is too low."
        p = build_set.perturb(note, self.SPAN, self.POOL, self.rng())
        self.assertEqual(p.kind, "number")
        self.assertEqual(p.original, "3")
        self.assertNotIn(p.replacement, ("3", "30"))
        self.assertIsNone(build_set.check_perturbation(note, p.text, self.SPAN))

    def test_only_one_occurrence_replaced(self):
        note = "`storeToken` is called before storeToken returns."
        p = build_set.perturb(note, self.SPAN, self.POOL, self.rng())
        self.assertEqual(p.text.count("storeToken"), 1)
        self.assertIsNone(build_set.check_perturbation(note, p.text, self.SPAN))

    def test_no_candidate_gives_no_twin(self):
        for note in ("Typo in the comment above.", "Consider `retry` here.", "Use 7 workers."):
            with self.subTest(note=note):
                self.assertIsNone(build_set.perturb(note, self.SPAN, self.POOL, self.rng()))

    def test_no_twin_when_pool_has_nothing_absent(self):
        note = "`validateNonce` is wrong."
        self.assertIsNone(build_set.perturb(note, self.SPAN, ["storeToken"], self.rng()))

    def test_deterministic_for_seed_and_key(self):
        note = "`validateNonce` and `storeToken` disagree."
        a = build_set.perturb(note, self.SPAN, self.POOL, build_set.item_rng(1, "x"))
        b = build_set.perturb(note, self.SPAN, self.POOL, build_set.item_rng(1, "x"))
        self.assertEqual(a, b)


class TestCheckPerturbation(unittest.TestCase):
    SPAN = "+\tif validateNonce(token) {\n"

    def test_accepts_one_absent_token(self):
        self.assertIsNone(build_set.check_perturbation(
            "`validateNonce` fails.", "`checkOther` fails.", self.SPAN))

    def test_rejects_identical(self):
        self.assertIsNotNone(build_set.check_perturbation("a b", "a b", self.SPAN))

    def test_rejects_two_tokens_changed(self):
        self.assertIsNotNone(build_set.check_perturbation(
            "`validateNonce` fails here.", "`checkOther` passes here.", self.SPAN))

    def test_rejects_replacement_present_in_span(self):
        self.assertIsNotNone(build_set.check_perturbation(
            "`checkOther` fails.", "`token` fails.", self.SPAN))

    def test_rejects_token_split(self):
        # replacing one token with text that tokenizes as two is not one token
        self.assertIsNotNone(build_set.check_perturbation(
            "`validateNonce` fails.", "`check other` fails.", self.SPAN))

    def test_rejects_non_token_edit(self):
        self.assertIsNotNone(build_set.check_perturbation(
            "`validateNonce` fails.", "`checkOther` fails!", self.SPAN))


class TestBuild(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.tmp.name)
        self.suite = make_suite(self.root)

    def tearDown(self):
        self.tmp.cleanup()

    def build(self, name, records=RECORDS, seed=115):
        out = self.root / name
        build_set.build(records, self.suite, out, seed, dataset_sha256="0" * 64)
        return out

    def test_rebuild_is_byte_identical(self):
        a, b = self.build("a"), self.build("b")
        cmp = filecmp.dircmp(a, b)
        self.assertEqual(sorted(os.listdir(a)), sorted(os.listdir(b)))
        self.assertEqual(cmp.diff_files, [])
        _, mismatch, errors = filecmp.cmpfiles(a, b, os.listdir(a), shallow=False)
        self.assertEqual((mismatch, errors), ([], []))

    def test_input_order_does_not_matter(self):
        a = self.build("a")
        shuffled = [dict(RECORDS[0], comments=list(reversed(RECORDS[0]["comments"])))] + RECORDS[1:]
        b = self.build("b", records=list(reversed(shuffled)))
        for name in os.listdir(a):
            self.assertEqual((a / name).read_bytes(), (b / name).read_bytes(), name)

    def test_known_true_items(self):
        out = self.build("o")
        items = read_jsonl(out / "known-true.jsonl")
        self.assertEqual(len(items), 4)  # out-of-hunk, other-file and foreign record dropped
        by_line = {(i["path"], i["from_line"]): i for i in items}
        nonce = by_line[("src/auth.go", 12)]
        self.assertTrue(nonce["absence"])
        self.assertEqual(nonce["is_ai_comment"], True)
        self.assertEqual(nonce["source_model"], "GPT-5.2")
        self.assertEqual(nonce["case_id"], "acme-widget-pr-7")
        self.assertFalse(nonce["note"].endswith("\n"))
        self.assertIn("validateNonce", nonce["span"]["text"])
        self.assertFalse(by_line[("src/auth.go", 11)]["absence"])
        self.assertEqual(len({i["id"] for i in items}), 4)

    def test_known_false_items_differ_in_one_absent_token(self):
        out = self.build("o")
        true = {i["id"]: i for i in read_jsonl(out / "known-true.jsonl")}
        false = read_jsonl(out / "known-false.jsonl")
        self.assertEqual(len(false), 3)  # the typo comment has no twin
        for f in false:
            src = true[f["source_id"]]
            self.assertEqual(f["span"], src["span"])
            self.assertEqual(f["is_ai_comment"], src["is_ai_comment"])
            self.assertEqual(f["source_model"], src["source_model"])
            self.assertIsNone(build_set.check_perturbation(src["note"], f["note"], src["span"]["text"]))

    def test_manifest_counts_match_files(self):
        out = self.build("o")
        m = json.loads((out / "manifest.json").read_text())
        true = read_jsonl(out / "known-true.jsonl")
        false = read_jsonl(out / "known-false.jsonl")
        self.assertEqual(m["seed"], 115)
        self.assertEqual(m["upstream"]["commit"], build_set.UPSTREAM_COMMIT)
        c = m["counts"]
        self.assertEqual(c["known_true"]["total"], len(true))
        self.assertEqual(c["known_true"]["ai_retained"], sum(i["is_ai_comment"] for i in true))
        self.assertEqual(c["known_true"]["human_authored"], sum(not i["is_ai_comment"] for i in true))
        self.assertEqual(c["known_true"]["human_authored"], 2)
        self.assertEqual(c["absence"]["total"], 1)
        self.assertEqual(c["absence"]["ai_retained"], 1)
        self.assertEqual(c["absence"]["human_authored"], 0)
        self.assertEqual(c["known_false"]["total"], len(false))
        self.assertEqual(c["known_false"]["human_authored"], 1)
        self.assertEqual(c["known_false"]["by_kind"], {"identifier": 2, "number": 1})
        self.assertEqual(c["excluded"], {"outside_hunk": 1, "file_not_in_diff": 1, "no_known_false_twin": 1})
        self.assertEqual(m["upstream_comments_in_suite"], 6)
        per_item = {i["id"]: i for i in m["items"]}
        self.assertEqual(len(per_item), len(true) + len(false))
        for i in true + false:
            self.assertEqual(per_item[i["id"]]["is_ai_comment"], i["is_ai_comment"])
            self.assertEqual(per_item[i["id"]]["source_model"], i["source_model"])
        self.assertEqual(c["known_true"]["by_source_model"],
                         {"": 2, "GPT-5.2": 1, "Gemini-3-Pro": 1})

    def test_seed_changes_choices_not_counts(self):
        a = json.loads((self.build("a", seed=1) / "manifest.json").read_text())
        b = json.loads((self.build("b", seed=2) / "manifest.json").read_text())
        self.assertEqual(a["counts"], b["counts"])
        self.assertEqual(b["seed"], 2)

    def test_refuses_malformed_hunk_header(self):
        (self.suite / "acme-widget-pr-7.diff").write_text(DIFF.replace("@@ -10,4 +10,5 @@", "@@ -10 +x @@"))
        with self.assertRaisesRegex(build_set.BuildError, "malformed hunk header"):
            self.build("x")

    def test_refuses_two_records_with_one_case_id(self):
        twin = dict(RECORDS[0], githubPrUrl="https://github.com/acme/widget/pull/7")
        with self.assertRaisesRegex(build_set.BuildError, "derive case id"):
            self.build("x", records=RECORDS + [twin])

    def test_refuses_left_side_comment(self):
        left = dict(RECORDS[0]["comments"][0], side="left")
        rec = dict(RECORDS[0], comments=RECORDS[0]["comments"] + [left])
        with self.assertRaisesRegex(build_set.BuildError, "side 'left'"):
            self.build("x", records=[rec])

    def test_refuses_duplicate_comment(self):
        rec = dict(RECORDS[0], comments=RECORDS[0]["comments"] + [RECORDS[0]["comments"][0]])
        with self.assertRaisesRegex(build_set.BuildError, "share an id"):
            self.build("x", records=[rec])

    def test_refuses_record_missing_from_dataset(self):
        with self.assertRaises(build_set.BuildError):
            build_set.build(RECORDS[1:], self.suite, self.root / "x", 115, dataset_sha256="0" * 64)


class TestCLI(unittest.TestCase):
    def test_refuses_dataset_that_does_not_match_pin(self):
        with tempfile.TemporaryDirectory() as d:
            ds = pathlib.Path(d) / "ps.json"
            ds.write_text(json.dumps(RECORDS))
            r = subprocess.run(
                [sys.executable, str(HERE / "build_set.py"), "--dataset", str(ds),
                 "--suite-dir", str(make_suite(pathlib.Path(d))), "--out", str(pathlib.Path(d) / "out")],
                capture_output=True, text=True)
            self.assertNotEqual(r.returncode, 0)
            self.assertIn("sha256", r.stderr)
            self.assertFalse((pathlib.Path(d) / "out").exists())

    def test_builds_with_explicit_sha(self):
        with tempfile.TemporaryDirectory() as d:
            ds = pathlib.Path(d) / "ps.json"
            ds.write_text(json.dumps(RECORDS))
            sha = hashlib.sha256(ds.read_bytes()).hexdigest()
            r = subprocess.run(
                [sys.executable, str(HERE / "build_set.py"), "--dataset", str(ds), "--dataset-sha256", sha,
                 "--suite-dir", str(make_suite(pathlib.Path(d))), "--out", str(pathlib.Path(d) / "out")],
                capture_output=True, text=True)
            self.assertEqual(r.returncode, 0, r.stderr)
            m = json.loads((pathlib.Path(d) / "out" / "manifest.json").read_text())
            self.assertEqual(m["upstream"]["dataset_sha256"], sha)


@unittest.skipUnless(os.environ.get("GROUNDING_DATASET"), "GROUNDING_DATASET not set")
class TestCommittedSet(unittest.TestCase):
    def test_committed_set_rebuilds_byte_identically(self):
        committed = REPO / "benchmarks" / "grounding-v1"
        with tempfile.TemporaryDirectory() as d:
            out = pathlib.Path(d) / "out"
            r = subprocess.run(
                [sys.executable, str(HERE / "build_set.py"), "--dataset", os.environ["GROUNDING_DATASET"],
                 "--suite-dir", str(REPO / "benchmarks" / "standard-v1"), "--out", str(out)],
                capture_output=True, text=True)
            self.assertEqual(r.returncode, 0, r.stderr)
            for name in build_set.OUTPUT_FILES:
                self.assertEqual((out / name).read_bytes(), (committed / name).read_bytes(), name)


if __name__ == "__main__":
    unittest.main()
