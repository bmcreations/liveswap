import json, os, shutil, subprocess, sys, tempfile, unittest

import refusal

HERE = os.path.dirname(os.path.abspath(__file__))


class FromThunkTest(unittest.TestCase):
    def test_each_located_line_is_a_refusal(self):
        stderr = ("App/Cases.swift:12: error: stored property 'count' added; rebuild the app\n"
                  "App/Cases.swift:30: error: signature of 'load()' changed; rebuild the app\n")
        self.assertEqual(refusal.from_thunk(stderr, "App/Cases.swift"), [
            {"file": "App/Cases.swift", "line": 12, "reason": "stored property 'count' added; rebuild the app"},
            {"file": "App/Cases.swift", "line": 30, "reason": "signature of 'load()' changed; rebuild the app"},
        ])

    def test_unlocated_text_names_the_file(self):
        self.assertEqual(refusal.from_thunk("something odd\n", "App/A.swift"),
                         [{"file": "App/A.swift", "reason": "something odd"}])


class BuildErrorsTest(unittest.TestCase):
    def test_compiler_errors_come_once_in_order(self):
        log = ("CompileSwift normal arm64 /a/App/Cases.swift\n"
               "/a/App/Cases.swift:5:33: error: cannot convert value of type 'String' to specified type 'Int'\n"
               "    |                                 `- error: cannot convert value\n"
               "/a/App/Cases.swift:5:33: error: cannot convert value of type 'String' to specified type 'Int'\n"
               "** BUILD FAILED **\n")
        self.assertEqual(refusal.build_errors(log),
                         ["/a/App/Cases.swift:5:33: error: cannot convert value of type 'String' to specified type 'Int'"])

    def test_a_log_without_errors_gives_nothing(self):
        self.assertEqual(refusal.build_errors("** BUILD FAILED **\n"), [])


class NoticeTest(unittest.TestCase):
    def test_refusals_alone_print_the_notice(self):
        r = [{"file": "A.swift", "line": 3, "reason": "new type"}]
        self.assertEqual(json.loads(refusal.notice([], r)), {"refused": r})

    def test_another_error_means_no_rebuild(self):
        self.assertIsNone(refusal.notice(["B.swift:4: error: expected '}'"], [{"file": "A.swift", "reason": "x"}]))

    def test_nothing_refused_means_no_notice(self):
        self.assertIsNone(refusal.notice([], []))

    def test_text(self):
        self.assertEqual(refusal.text({"file": "A.swift", "line": 3, "reason": "r"}), "A.swift:3: error: r")
        self.assertEqual(refusal.text({"file": "A.swift", "reason": "r"}), "A.swift: error: r")


# A stand-in for liveswap-thunk: exits with the code in THUNK_EXIT_<basename>, and on 2 or 65 writes
# the error line the real one writes.
FAKE_THUNK = """#!/usr/bin/env python3
import os, sys
rel = sys.argv[2]
code = int(os.environ.get("THUNK_EXIT_" + os.path.basename(rel).replace(".", "_"), "0"))
if code == 2:
    sys.stderr.write(rel + ":7: error: stored property 'n' added; rebuild the app\\n")
elif code == 65:
    sys.stderr.write(rel + ":9: error: expected '}' to end function\\n")
elif code == 0:
    print("// liveswap-thunk types: []")
sys.exit(code)
"""


class WatchExitTest(unittest.TestCase):
    """watch.py --once stops before compiling; its exit code and last line say whether to rebuild."""

    def setUp(self):
        self.repo = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.repo)
        base = os.path.join(self.repo, ".build/liveswap/baseline-iphonesimulator")
        self.modules = {"App/A.swift": "App", "App/B.swift": "App", "Pkg/Sources/P.swift": "Pkg"}
        for rel in self.modules:
            for root in (self.repo, os.path.join(base, "src")):
                os.makedirs(os.path.dirname(os.path.join(root, rel)), exist_ok=True)
                with open(os.path.join(root, rel), "w") as f:
                    f.write("struct S {}\n")
        with open(os.path.join(base, "modules.json"), "w") as f:
            json.dump(self.modules, f)
        self.thunk = os.path.join(self.repo, "thunk")
        with open(self.thunk, "w") as f:
            f.write(FAKE_THUNK)
        os.chmod(self.thunk, 0o755)

    def edit(self, rel):
        with open(os.path.join(self.repo, rel), "a") as f:
            f.write("// edited\n")

    def run_watch(self, **thunk_exits):
        env = dict(os.environ, LIVESWAP_PROJECT=self.repo, LIVESWAP_MODULE="App", LIVESWAP_SDK="iphonesimulator",
                   LIVESWAP_THUNK=self.thunk, LIVESWAP_SEQ="1",
                   LIVESWAP_PATCHES=os.path.join(self.repo, "serve"))
        env.pop("LIVESWAP_REBUILD", None)
        for name, code in thunk_exits.items():
            env["THUNK_EXIT_" + name] = str(code)
        return subprocess.run([sys.executable, os.path.join(HERE, "watch.py"), "--once", "-"],
                              capture_output=True, text=True, env=env, cwd=self.repo)

    def last_line(self, r):
        return r.stdout.strip().splitlines()[-1] if r.stdout.strip() else ""

    def test_thunk_refusal_exits_3_with_the_location(self):
        self.edit("App/A.swift")
        r = self.run_watch(A_swift=2)
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertEqual(json.loads(self.last_line(r)), {"refused": [
            {"file": "App/A.swift", "line": 7, "reason": "stored property 'n' added; rebuild the app"}]})
        self.assertIn("App/A.swift:7: error: stored property", r.stderr)

    def test_syntax_error_is_an_ordinary_failure(self):
        self.edit("App/A.swift")
        r = self.run_watch(A_swift=65)
        self.assertEqual(r.returncode, 1)
        self.assertNotIn("refused", r.stdout)
        self.assertIn("App/A.swift:9: error: expected '}'", r.stderr)

    def test_a_typo_beside_a_refusal_is_not_rebuilt(self):
        self.edit("App/A.swift")
        self.edit("App/B.swift")
        r = self.run_watch(A_swift=2, B_swift=65)
        self.assertEqual(r.returncode, 1)
        self.assertNotIn("refused", r.stdout)
        # Both are reported, so the refusal is not a surprise once the typo is fixed.
        self.assertIn("App/A.swift:7", r.stderr)
        self.assertIn("App/B.swift:9", r.stderr)

    def test_package_edit_is_refused(self):
        self.edit("Pkg/Sources/P.swift")
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        [got] = json.loads(self.last_line(r))["refused"]
        self.assertEqual(got["file"], "Pkg/Sources/P.swift")
        self.assertIn("in package Pkg", got["reason"])

    def test_deleted_file_is_refused(self):
        os.remove(os.path.join(self.repo, "App/B.swift"))
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertEqual(json.loads(self.last_line(r))["refused"][0]["file"], "App/B.swift")

    def test_nothing_changed_is_an_ordinary_failure(self):
        r = self.run_watch()
        self.assertEqual(r.returncode, 1)
        self.assertNotIn("refused", r.stdout)

    def test_rebuild_without_recorded_arguments_fails_plainly(self):
        env = dict(os.environ, LIVESWAP_PROJECT=self.repo, LIVESWAP_MODULE="App", LIVESWAP_SDK="iphonesimulator",
                   LIVESWAP_REBUILD="1")
        r = subprocess.run([sys.executable, os.path.join(HERE, "watch.py"), "--once", "-"],
                           capture_output=True, text=True, env=env, cwd=self.repo)
        self.assertEqual(r.returncode, 1)
        self.assertIn("run baseline.sh once by hand", r.stderr)


if __name__ == "__main__":
    unittest.main()
