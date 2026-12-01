import os, tempfile, time, unittest

import warm


class SplitArgsTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.classes = os.path.join(self.d, "classes")
        self.lib = os.path.join(self.d, "lib.jar")
        self.src = os.path.join(self.d, "A.kt")
        self.java = os.path.join(self.d, "B.java")
        os.makedirs(self.classes)
        for f in (self.lib, self.src, self.java):
            open(f, "w").close()

    def line(self, *extra):
        return " ".join(["-verbose", "-d", self.classes, "-classpath", self.lib, "-jvm-target", "11", *extra,
                         self.src, self.java])

    def test_drops_d_verbose_and_sources_and_adds_own_classes(self):
        args, sources = warm.split_args(self.line(), self.classes, "/nonexistent")
        self.assertEqual(sources, [self.src])
        self.assertNotIn("-d", args)
        self.assertNotIn("-verbose", args)
        self.assertEqual(args[args.index("-classpath") + 1], self.classes + ":" + self.lib)
        self.assertIn("-Xfriend-paths=" + self.classes, args)

    def test_extends_existing_friend_paths(self):
        args, _ = warm.split_args(self.line("-Xfriend-paths=" + self.d), self.classes, "/nonexistent")
        self.assertIn("-Xfriend-paths=" + self.d + "," + self.classes, args)

    def test_refuses_a_path_that_does_not_exist(self):
        # A path with a space comes back from the log split in two, and neither half exists.
        self.assertIsNone(warm.split_args(self.line("-Xplugin=/no such/plugin.jar"), self.classes, "/x"))

    def test_refuses_another_output_dir(self):
        self.assertIsNone(warm.split_args(self.line().replace(self.classes, self.d, 1), self.classes, "/x"))


class UnsafeTest(unittest.TestCase):
    def check(self, text):
        f = tempfile.NamedTemporaryFile("w", suffix=".kt", delete=False)
        f.write(text)
        f.close()
        return warm.unsafe([f.name])

    def test_flags_inline_value_class_and_multifile(self):
        self.assertIsNotNone(self.check("inline fun f() = 1"))
        self.assertIsNotNone(self.check("@JvmInline value class V(val x: Int)"))
        self.assertIsNotNone(self.check('@file:JvmMultifileClass\npackage p'))

    def test_flags_java(self):
        f = tempfile.NamedTemporaryFile("w", suffix=".java", delete=False)
        f.write("class J {}")
        f.close()
        self.assertIn("Java", warm.unsafe([f.name]))

    def test_passes_plain_code(self):
        self.assertIsNone(self.check('fun f() = "inlined"'))



class NeedsArgsTest(unittest.TestCase):
    """Applies that land while the daemon checks itself must not replace it: a restart on every
    apply kept the warm path off for good."""

    def setUp(self):
        d = tempfile.mkdtemp()
        self.p = warm.Paths(d, "app", d, d)
        open(self.p.key, "w").write(warm.build_files_hash(self.p) + "\n")
        self.saved = warm.alive, warm.starting

    def tearDown(self):
        warm.alive, warm.starting = self.saved

    def test_keeps_a_daemon_still_checking(self):
        warm.alive, warm.starting = (lambda p: True), (lambda p: True)
        self.assertFalse(warm.needs_args(self.p))

    def test_keeps_a_daemon_not_yet_listening(self):
        warm.alive, warm.starting = (lambda p: False), (lambda p: True)
        self.assertFalse(warm.needs_args(self.p))

    def test_restarts_a_dead_daemon(self):
        warm.alive, warm.starting = (lambda p: False), (lambda p: False)
        self.assertTrue(warm.needs_args(self.p))

    def test_ignores_an_old_pid_file(self):
        # A pid file left by a daemon that idled out can name a live, unrelated process.
        open(self.p.pid, "w").write(str(os.getpid()))
        self.assertTrue(warm.starting(self.p))
        old = time.time() - warm.STARTUP_S - 1
        os.utime(self.p.pid, (old, old))
        self.assertFalse(warm.starting(self.p))

    def test_hashes_java_sources(self):
        d = tempfile.mkdtemp()
        open(os.path.join(d, "J.java"), "w").write("class J {}")
        self.assertEqual([os.path.basename(f) for f in warm.src_hashes(d)], ["J.java"])


if __name__ == "__main__":
    unittest.main()
