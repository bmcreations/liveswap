"""Tests for watch.py --once across calls, with Gradle, d8 and javap stubbed.

  python3 -m unittest watch_test   (from this directory)
"""
import argparse, contextlib, io, json, os, shutil, tempfile, time, unittest, warnings, zlib
from types import SimpleNamespace

import groupkeys
import warm
import watch


def fake_keys(pairs, history=None):
    """One key per class whose bytes changed, derived from the new bytes, like a moved or edited
    composable body. Only the pairs once() passes in can produce a key."""
    keys = []
    for old, new in pairs:
        o = open(old, "rb").read() if os.path.exists(old) else b""
        n = open(new, "rb").read()
        if o != n:
            keys.append(zlib.crc32(n) & 0x7FFFFFFF)
    return {"keys": keys, "unresolved": [], "refuse": []}


def fake_dex(changed, classes, seq, view):
    specs = []
    for c in changed:
        fn = f"{seq}-{len(specs)}.dex"
        shutil.copy(view(c), os.path.join(watch.OUT, fn))
        specs.append({"name": c[:-6].replace("/", "."), "file": fn})
    return specs


class OnceTest(unittest.TestCase):
    def setUp(self):
        # watch.py reads and writes with bare open(); its unclosed handles are not under test.
        warnings.simplefilter("ignore", ResourceWarning)
        self.repo = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.repo)
        self.classes = os.path.join(self.repo, "classes")
        self.src = os.path.join(self.repo, "compiled")  # what the next "compile" writes
        os.makedirs(os.path.join(self.classes, "demo"))
        os.makedirs(os.path.join(self.src, "demo"))
        gradlew = os.path.join(self.repo, "gradlew")
        open(gradlew, "w").write(f'#!/bin/sh\ncp -R "{self.src}/." "{self.classes}/"\n')
        os.chmod(gradlew, 0o755)
        self.write("demo/MainKt.class", "v1")
        self.write("demo/OtherKt.class", "o1")
        shutil.copytree(self.src, self.classes, dirs_exist_ok=True)  # the installed APK's classes
        watch.REPO = self.repo
        watch.OUT = os.path.join(self.repo, "patches")
        os.makedirs(watch.OUT)
        self.args = argparse.Namespace(module=":app", apk="none/*.apk")
        saved = (groupkeys.changed_keys, watch.dex_changed, dict(os.environ))
        groupkeys.changed_keys, watch.dex_changed = fake_keys, fake_dex
        self.addCleanup(self.restore, saved)

    def restore(self, saved):
        groupkeys.changed_keys, watch.dex_changed = saved[0], saved[1]
        os.environ.clear()
        os.environ.update(saved[2])

    def write(self, c, body):
        open(os.path.join(self.src, c), "w").write(body)

    def once(self, seq, applied=None):
        os.environ["LIVESWAP_SEQ"] = str(seq)
        os.environ.pop("LIVESWAP_LAUNCH", None)
        if applied is None:
            os.environ.pop("LIVESWAP_APPLIED", None)
        else:
            os.environ["LIVESWAP_APPLIED"] = str(applied)
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            watch.once(self.args, self.src, self.classes)
        return json.loads(out.getvalue().strip().splitlines()[-1])

    def test_retry_after_a_lost_apply_sends_its_keys_again(self):
        self.write("demo/MainKt.class", "v2")
        first = self.once(101, applied=100)
        self.assertTrue(first["groupKeys"])
        # The app never acked 101 (a 409, a dropped connection), so the retry, with no new edit,
        # must still recompose the groups 101 changed.
        retry = self.once(102, applied=100)
        self.assertEqual(["demo.MainKt"], [c["name"] for c in retry["classes"]])
        self.assertEqual(first["groupKeys"], retry["groupKeys"])

    def test_keys_of_every_unacked_build_join_the_next(self):
        self.write("demo/MainKt.class", "v2")
        a = self.once(101, applied=100)
        self.write("demo/OtherKt.class", "o2")
        b = self.once(102, applied=100)
        self.assertEqual(set(a["groupKeys"]) | set(fake_keys([("x", os.path.join(self.src, "demo/OtherKt.class"))])["keys"]),
                         set(b["groupKeys"]))

    def test_no_edit_after_an_acked_apply_recomposes_nothing(self):
        self.write("demo/MainKt.class", "v2")
        self.once(101, applied=100)
        self.assertEqual([], self.once(102, applied=101)["groupKeys"])

    def test_without_LIVESWAP_APPLIED_each_build_counts_as_applied(self):
        # A builder run by hand, or by an extension that predates LIVESWAP_APPLIED.
        self.write("demo/MainKt.class", "v2")
        self.once(101)
        self.assertEqual([], self.once(102)["groupKeys"])


def refusing_keys(pairs, history=None):
    """fake_keys, but a class whose new bytes start with "clinit" has a changed initializer."""
    r = dict(fake_keys(pairs), refuseAt=[])
    for old, new in pairs:
        if open(new).read().startswith("clinit"):
            cls = os.path.basename(new)[:-6]
            r["refuse"].append(cls + ".<clinit>")
            r["refuseAt"].append({"class": cls, "source": "Main.kt", "line": 7})
    return r


class RefusedTest(unittest.TestCase):
    """An initializer edit exits 3 with its location, saves nothing, and stays refused until a
    rebuild; LIVESWAP_REBUILD=1 assembles the APK instead."""

    def setUp(self):
        warnings.simplefilter("ignore", ResourceWarning)
        self.repo = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.repo)
        self.classes = os.path.join(self.repo, "classes")
        self.src = os.path.join(self.repo, "app/src/main")
        self.compiled = os.path.join(self.repo, "compiled")
        for d in (os.path.join(self.classes, "demo"), os.path.join(self.compiled, "demo"),
                  os.path.join(self.src, "kotlin/demo")):
            os.makedirs(d)
        open(os.path.join(self.src, "kotlin/demo/Main.kt"), "w").write("val accent = Color(0xFF00FF00)\n")
        open(os.path.join(self.compiled, "demo/MainKt.class"), "w").write("v1")
        shutil.copytree(self.compiled, self.classes, dirs_exist_ok=True)
        # The installed APK: newer than the classes it was built from, older than the next compile.
        apk = os.path.join(self.repo, "app/build/outputs/apk/debug/app-debug.apk")
        os.makedirs(os.path.dirname(apk))
        open(apk, "w").close()
        t = time.time()
        os.utime(os.path.join(self.classes, "demo/MainKt.class"), (t - 20, t - 20))
        os.utime(apk, (t - 10, t - 10))
        self.gradlew(f'cp -R "{self.compiled}/." "{self.classes}/"')
        watch.REPO = self.repo
        watch.OUT = os.path.join(self.repo, "patches")
        os.makedirs(watch.OUT)
        self.args = argparse.Namespace(module=":app", apk="app/build/outputs/apk/debug/*.apk")
        saved = (groupkeys.changed_keys, watch.dex_changed, dict(os.environ))
        groupkeys.changed_keys, watch.dex_changed = refusing_keys, fake_dex

        def restore():
            groupkeys.changed_keys, watch.dex_changed = saved[0], saved[1]
            os.environ.clear()
            os.environ.update(saved[2])
        self.addCleanup(restore)

    def gradlew(self, body):
        p = os.path.join(self.repo, "gradlew")
        open(p, "w").write("#!/bin/sh\n" + body + "\n")
        os.chmod(p, 0o755)

    def once(self, seq):
        """(exit code or None, last stdout line as JSON, stderr)."""
        os.environ["LIVESWAP_SEQ"] = str(seq)
        os.environ.pop("LIVESWAP_LAUNCH", None)
        out, err, code = io.StringIO(), io.StringIO(), None
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            try:
                watch.once(self.args, self.src, self.classes)
            except SystemExit as e:
                code = e.code
        return code, json.loads(out.getvalue().strip().splitlines()[-1]), err.getvalue()

    def test_initializer_edit_exits_3_with_its_location(self):
        open(os.path.join(self.compiled, "demo/MainKt.class"), "w").write("clinit v2")
        code, notice, err = self.once(101)
        self.assertEqual(code, watch.REFUSED_EXIT)
        [r] = notice["refused"]
        self.assertEqual((r["file"], r["line"]), ("app/src/main/kotlin/demo/Main.kt", 7))
        self.assertIn("class initializer of MainKt changed", r["reason"])
        self.assertIn("app/src/main/kotlin/demo/Main.kt:7: error: class initializer", err)
        # Nothing saved: the next build compares against the same baseline and refuses again.
        self.assertEqual(self.once(102)[0], watch.REFUSED_EXIT)

    def test_body_edit_still_builds(self):
        open(os.path.join(self.compiled, "demo/MainKt.class"), "w").write("v2")
        code, notice, _ = self.once(101)
        self.assertIsNone(code)
        self.assertEqual(["demo.MainKt"], [c["name"] for c in notice["classes"]])

    def rebuild(self):
        out, code = io.StringIO(), None
        with contextlib.redirect_stdout(out):
            try:
                watch.rebuild(self.args)
            except SystemExit as e:
                code = e.code
        return code, out.getvalue()

    def test_rebuild_names_the_newest_apk(self):
        apk = os.path.join(self.repo, "app/build/outputs/apk/debug/app-debug.apk")
        self.gradlew(f'[ "$1" = ":app:assembleDebug" ] || exit 9\nmkdir -p "{os.path.dirname(apk)}"\necho apk > "{apk}"')
        code, out = self.rebuild()
        self.assertIsNone(code)
        got = json.loads(out.strip().splitlines()[-1])
        self.assertEqual((got["apk"], got["install"]), (apk, apk))

    def test_failed_rebuild_reports_gradle_output(self):
        self.gradlew('echo "e: Main.kt:3:5 Unresolved reference: Colr" >&2\nexit 1')
        code, out = self.rebuild()
        self.assertIn("assembleDebug failed", code)
        self.assertIn("Unresolved reference: Colr", code)
        self.assertEqual(out, "")


class NewBaselineTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        watch.REPO = self.d
        self.classes = os.path.join(self.d, "classes")
        os.makedirs(self.classes)
        self.cls = os.path.join(self.classes, "A.class")
        self.apk = os.path.join(self.d, "app-debug.apk")
        self.state = os.path.join(self.d, "state")
        os.makedirs(self.state)
        self.wp = warm.Paths(self.state, "app", self.d, self.d)
        self.snap = os.path.join(self.state, "app-classes")
        self.args = SimpleNamespace(apk="app-debug.apk")
        self.write(b"v1", -10)
        open(self.apk, "w").close()

    def write(self, body, age):
        open(self.cls, "wb").write(body)
        t = time.time() + age
        os.utime(self.cls, (t, t))

    def baseline(self, launch="L1"):
        """(baseline hashes, warning)."""
        return watch.new_baseline(self.args, self.classes, self.wp, self.snap, watch.class_hashes(self.classes), launch)

    def snapped(self):
        return open(os.path.join(self.snap, "A.class"), "rb").read()

    def test_classes_older_than_the_apk_need_no_warning(self):
        self.assertIsNone(self.baseline()[1])
        self.assertEqual(self.snapped(), b"v1")

    def test_the_same_bytes_rewritten_after_the_install_need_no_warning(self):
        self.assertIsNone(self.baseline()[1])
        self.write(b"v1", 10)  # a forced recompile: same bytes, newer than the APK
        self.assertIsNone(self.baseline()[1])

    def test_classes_compiled_after_the_install_keep_the_apks_baseline(self):
        v1 = self.baseline()[0]
        self.write(b"v2", 10)  # Gradle compiled an edit the running APK lacks
        before, warning = self.baseline("L2")
        self.assertIsNone(warning)
        self.assertEqual(before, v1)
        self.assertEqual(self.snapped(), b"v1")

    def test_a_record_with_no_kept_copy_still_trusts_the_same_bytes(self):
        self.assertIsNone(self.baseline()[1])
        shutil.rmtree(self.snap + "-apk")  # state from before the copy was kept
        self.write(b"v1", 10)
        self.assertIsNone(self.baseline("L2")[1])
        self.write(b"v2", 20)
        self.assertIn("newer than the debug APK", self.baseline("L3")[1])

    def test_newer_classes_with_no_record_warn(self):
        self.write(b"v1", 10)
        self.assertIn("newer than the debug APK", self.baseline()[1])

    def test_the_warning_clears_only_once_the_apk_is_newer(self):
        # A compile that rewrote the same bytes after the install, with no record of the APK: an
        # up-to-date assembleDebug leaves the APK as it was, so the next launch still warns.
        self.write(b"v1", 10)
        warning = self.baseline("L1")[1]
        self.assertNotIn("reinstall", warning)
        self.assertIn("delete the APK", warning)
        self.assertIn("launch the app through loupe again", warning)
        self.assertIsNotNone(self.baseline("L2")[1])
        # Deleting the APK makes Gradle package it again, after the classes.
        t = time.time() + 20
        os.utime(self.apk, (t, t))
        self.assertIsNone(self.baseline("L3")[1])
        self.assertIsNone(watch.launch_warning(self.snap, "L3"))

    def test_every_apply_under_the_launch_gets_its_warning(self):
        self.write(b"v1", 10)
        w = self.baseline("L1")[1]
        self.assertEqual(watch.launch_warning(self.snap, "L1"), w)
        self.assertIsNone(watch.launch_warning(self.snap, "L2"))
        self.write(b"v1", -20)
        self.baseline("L2")
        self.assertIsNone(watch.launch_warning(self.snap, "L2"))


class PrewarmTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        watch.REPO = self.d
        self.src = os.path.join(self.d, "app", "src")
        os.makedirs(self.src)
        self.kt = os.path.join(self.src, "A.kt")
        open(self.kt, "w").write("v1")
        self.classes = os.path.join(self.d, "classes")
        os.makedirs(self.classes)
        self.args = SimpleNamespace(module=":app", apk="app-debug.apk")
        self.runs = []
        self.addCleanup(setattr, watch, "gradle_compile", watch.gradle_compile)
        os.environ["LIVESWAP_LAUNCH"] = "L1"
        self.addCleanup(os.environ.pop, "LIVESWAP_LAUNCH")

    def prewarm(self, edit_during_first_run):
        def gradle_compile(args, src, classes, mdir, wp, rerun=False, restart=False):
            pre = warm.src_hashes(src)
            self.runs.append(restart)
            if edit_during_first_run and len(self.runs) == 1:
                open(self.kt, "w").write("v2")
            json.dump({"src": pre, "classes": ""}, open(wp.src_state, "w"))
        watch.gradle_compile = gradle_compile
        with contextlib.redirect_stdout(io.StringIO()) as out:
            watch.prewarm(self.args, self.src, self.classes)
        return json.loads(out.getvalue().splitlines()[-1])

    def test_an_edit_saved_during_gradle_compiles_again_and_restarts_the_daemon(self):
        r = self.prewarm(True)
        self.assertEqual(self.runs, [False, True])
        self.assertEqual(r["gradleRuns"], 2)

    def test_no_edit_runs_gradle_once(self):
        r = self.prewarm(False)
        self.assertEqual(self.runs, [False])
        self.assertNotIn("gradleRuns", r)

class ApkMinApiTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)
        watch.REPO = self.d
        self.apk = os.path.join(self.d, "app-debug.apk")
        open(self.apk, "w").close()
        self.runs = os.path.join(self.d, "runs")
        self.badging = os.path.join(self.d, "badging")
        aapt2 = os.path.join(self.d, "aapt2")
        open(aapt2, "w").write(f"#!/bin/sh\necho run >> {self.runs}\ncat {self.badging}\n")
        os.chmod(aapt2, 0o755)
        self.addCleanup(setattr, watch, "AAPT2", watch.AAPT2)
        watch.AAPT2 = aapt2
        self.args = SimpleNamespace(apk="*.apk")
        self.cache = os.path.join(self.d, "app-min-api.json")

    def say(self, *lines):
        open(self.badging, "w").write("\n".join(["package: name='a' compileSdkVersion='37'", *lines]) + "\n")

    def aapt2_runs(self):
        return len(open(self.runs).readlines()) if os.path.exists(self.runs) else 0

    def test_reads_min_sdk_not_target_sdk(self):
        self.say("minSdkVersion:'24'", "targetSdkVersion:'37'")
        self.assertEqual(watch.apk_min_api(self.args, self.cache), 24)
        self.say("targetSdkVersion:'37'")
        os.utime(self.apk, (time.time() + 5, time.time() + 5))
        self.assertIsNone(watch.apk_min_api(self.args, self.cache))

    def test_reads_each_apk_build_once(self):
        self.say("minSdkVersion:'26'")
        self.assertEqual(watch.apk_min_api(self.args, self.cache), 26)
        self.assertEqual(watch.apk_min_api(self.args, self.cache), 26)
        self.assertEqual(self.aapt2_runs(), 1)
        self.say("minSdkVersion:'28'")
        os.utime(self.apk, (time.time() + 5, time.time() + 5))
        self.assertEqual(watch.apk_min_api(self.args, self.cache), 28)
        self.assertEqual(self.aapt2_runs(), 2)

    def test_no_apk_reads_nothing(self):
        os.remove(self.apk)
        self.assertIsNone(watch.apk_min_api(self.args, self.cache))
        self.assertEqual(self.aapt2_runs(), 0)


if __name__ == "__main__":
    unittest.main()
