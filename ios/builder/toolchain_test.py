import json, os, pathlib, shutil, struct, subprocess, sys, tempfile, unittest

import toolchain

HERE = os.path.dirname(os.path.abspath(__file__))


def lc_str(cmd, s):
    """A load command holding one string at offset 12, as LC_RPATH does."""
    body = s.encode() + b"\0"
    size = (12 + len(body) + 7) // 8 * 8
    return struct.pack("<III", cmd, size, 12) + body.ljust(size - 12, b"\0")


def dylib(name):
    body = name.encode() + b"\0"
    size = (24 + len(body) + 7) // 8 * 8
    return struct.pack("<IIIIII", toolchain.LC_LOAD_DYLIB, size, 24, 2, 0x10000, 0x10000) + body.ljust(size - 24, b"\0")


def macho(cmds):
    data = b"".join(cmds)
    return struct.pack("<IiiIIIII", 0xFEEDFACF, toolchain.CPU_ARM64, 0, 6, len(cmds), len(data), 0, 0) + data


def fat(thin):
    """A fat file with an x86_64 slice of junk and the arm64 slice at 4096."""
    head = struct.pack(">II", 0xCAFEBABE, 2)
    head += struct.pack(">iiIII", 0x01000007, 3, 4096 + len(thin), 4, 12)
    head += struct.pack(">iiIII", toolchain.CPU_ARM64, 0, 4096, len(thin), 12)
    return head.ljust(4096, b"\0") + thin


class MachOTest(unittest.TestCase):
    def setUp(self):
        self.d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.d)

    def write(self, rel, b, mode=0o644):
        p = os.path.join(self.d, rel)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        pathlib.Path(p).write_bytes(b)
        os.chmod(p, mode)
        return os.path.realpath(p)

    def test_libraries_follow_rpath_and_loader_path(self):
        lib_b = self.write("lib/libB.dylib", macho([dylib("@loader_path/libC.dylib"), dylib("/nonexistent/libZ.dylib")]))
        lib_c = self.write("lib/libC.dylib", macho([]))
        tool = self.write("bin/tool", fat(macho([lc_str(toolchain.LC_RPATH, "@loader_path/../lib"),
                                                 dylib("@rpath/libB.dylib"), dylib("@rpath/libMissing.dylib"),
                                                 dylib("/usr/lib/libSystem.B.dylib")])), 0o755)
        self.assertEqual(toolchain.rpaths(tool), ["@loader_path/../lib"])
        self.assertEqual(sorted(toolchain.libraries(tool)), sorted([tool, lib_b, lib_c]))

    def test_not_macho(self):
        self.assertEqual(toolchain.load_commands(self.write("x", b"#!/bin/sh\n")), [])
        self.assertEqual(toolchain.load_commands(self.write("empty", b"")), [])
        # A fat file with no arm64 slice.
        self.assertEqual(toolchain.load_commands(self.write("f", struct.pack(">II", 0xCAFEBABE, 1) +
                                                            struct.pack(">iiIII", 0x01000007, 3, 4096, 8, 12))), [])

    def test_toolchain_files(self):
        frontend = self.write("bin/swift-frontend", macho([dylib("@loader_path/../lib/libF.dylib")]), 0o755)
        lib_f = self.write("lib/libF.dylib", macho([]))
        clang = self.write("bin/clang", macho([]), 0o755)
        ld = self.write("bin/ld", macho([]), 0o755)
        swiftmodule = self.write("m/Foundation.swiftmodule", b"x")
        pcm = self.write("m/Darwin.pcm", b"x")
        modulemap = self.write("m/module.modulemap", b"x")
        modules = [{"modulePath": swiftmodule}, {"modulePath": swiftmodule, "clangModulePath": pcm,
                                                 "clangModuleMapPath": modulemap},
                   {"modulePath": os.path.join(self.d, "m/gone.swiftmodule")}, "junk"]
        files = toolchain.toolchain_files([[frontend, "-frontend"], [clang, "-o", "x"], []], modules)
        self.assertEqual(files, [frontend, lib_f, clang, ld, swiftmodule, pcm, modulemap])

    @unittest.skipUnless(shutil.which("xcrun"), "needs Xcode")
    def test_real_swift_frontend_loads_its_compiler_libraries(self):
        r = subprocess.run(["xcrun", "-f", "swift-frontend"], capture_output=True, text=True)
        if r.returncode:
            self.skipTest("no swift-frontend")
        libs = toolchain.libraries(r.stdout.strip())
        # Without its libraries the holder would keep only the 10 MB executable mapped.
        self.assertTrue(any(os.path.basename(p).startswith("lib_Compiler") for p in libs), libs)


def obj(symbols):
    """A Mach-O object whose symbol table holds symbols, [(name, n_type, n_desc)]."""
    strtab = b"\0"
    nlist = b""
    for name, typ, desc in symbols:
        nlist += struct.pack("<IBBHQ", len(strtab), typ, 0, desc, 0)
        strtab += name.encode() + b"\0"
    symoff = 32 + 24
    symtab = struct.pack("<IIIIII", toolchain.LC_SYMTAB, 24, symoff, len(symbols), symoff + len(nlist), len(strtab))
    return macho([symtab]) + nlist + strtab


UNDEF, WEAK = toolchain.N_UNDF | toolchain.N_EXT, toolchain.N_WEAK_REF
SWIFT_WEAK = [("__swift_FORCE_LOAD_$_swiftUIKit", UNDEF, WEAK), ("__availability_version_check", UNDEF, WEAK)]


class LinkFlagsTest(unittest.TestCase):
    def setUp(self):
        d = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, d)
        self.marker = os.path.join(d, "autolink")
        self.obj = os.path.join(d, "live.o")

    def write_obj(self, symbols):
        pathlib.Path(self.obj).write_bytes(obj(symbols))

    def flags(self, relink="", weak_check=True, tool="/x/usr/bin/clang", sim=True):
        return toolchain.link_flags(tool, sim, self.marker, relink, self.obj, weak_check)

    def test_simulator_link_skips_autolink(self):
        self.write_obj([*SWIFT_WEAK, ("_$s7SwiftUI4TextVMn", UNDEF, 0)])
        self.assertEqual(self.flags(), (["-Xlinker", "-ignore_auto_link"], False, []))

    def test_weak_import_is_left_for_the_app_to_check(self):
        # A weak symbol from a library the app hasn't loaded binds to NULL with no dlopen error,
        # so the notice lists it and the loader looks it up first.
        self.write_obj([*SWIFT_WEAK, ("_GKErrorDomain", UNDEF, WEAK),
                        ("_weak_but_defined", 0x0F, WEAK), ("_stab", 0x24, WEAK)])
        self.assertEqual(self.flags(), (["-Xlinker", "-ignore_auto_link"], False, ["_GKErrorDomain"]))
        self.assertFalse(os.path.exists(self.marker))

    def test_weak_import_keeps_autolink_when_the_app_does_not_check(self):
        self.write_obj([*SWIFT_WEAK, ("_GKErrorDomain", UNDEF, WEAK)])
        self.assertEqual(self.flags(weak_check=False), ([], True, ["_GKErrorDomain"]))
        self.assertFalse(os.path.exists(self.marker))
        self.write_obj(SWIFT_WEAK)
        self.assertEqual(self.flags(weak_check=False)[1], False)

    def test_unreadable_object_keeps_autolink(self):
        self.assertEqual(self.flags(), ([], True, []))
        pathlib.Path(self.obj).write_bytes(macho([]))  # no symbol table
        self.assertEqual(self.flags(), ([], True, []))
        pathlib.Path(self.obj).write_bytes(obj([("_x", UNDEF, WEAK)])[:-4])  # cut short
        self.assertIsNone(toolchain.weak_refs(self.obj))

    def test_only_the_simulator_link(self):
        self.assertEqual(self.flags(tool="/x/usr/bin/swift-frontend"), ([], None, []))
        self.assertEqual(self.flags(relink="1", sim=False), ([], None, []))
        self.assertFalse(os.path.exists(self.marker))

    def test_relink_keeps_autolink_for_the_plan(self):
        self.write_obj(SWIFT_WEAK)
        self.assertEqual(self.flags(relink="1"), ([], True, []))
        self.assertEqual(self.flags(), ([], True, []))
        os.remove(self.marker)  # a new plan starts from an empty plan dir
        self.assertEqual(self.flags()[1], False)

    def test_weak_relink_is_for_the_patch_only(self):
        # The relinked patch loads the library itself, so later patches find its symbols, and
        # an auto-linked patch sends no weak list: the app would refuse a legitimately absent one.
        self.write_obj([*SWIFT_WEAK, ("_GKErrorDomain", UNDEF, WEAK)])
        self.assertEqual(self.flags(relink="patch"), ([], True, []))
        self.assertFalse(os.path.exists(self.marker))
        self.assertEqual(self.flags()[1], False)

    @unittest.skipUnless(shutil.which("xcrun"), "needs Xcode")
    def test_real_object(self):
        src = os.path.join(os.path.dirname(self.obj), "w.c")
        pathlib.Path(src).write_text("extern int w __attribute__((weak_import)); extern int s;\n"
                                     "int f(void) { return w + s; }\n")
        r = subprocess.run(["xcrun", "clang", "-c", "-arch", "arm64", src, "-o", self.obj], capture_output=True, text=True)
        if r.returncode:
            self.skipTest(r.stderr)
        self.assertEqual(toolchain.weak_refs(self.obj), ["_w"])


class PrewarmTest(unittest.TestCase):
    """LIVESWAP_PREWARM=toolchain prints the saved plan's files and builds nothing."""

    def setUp(self):
        self.repo = tempfile.mkdtemp()
        self.addCleanup(shutil.rmtree, self.repo)
        self.plan = os.path.join(self.repo, ".build/liveswap/plan-iphonesimulator")
        os.makedirs(self.plan)

    def put(self, name, v):
        pathlib.Path(self.plan, name).write_text(json.dumps(v))

    def run_builder(self):
        env = {**os.environ, "LIVESWAP_PROJECT": self.repo, "LIVESWAP_MODULE": "App",
               "LIVESWAP_SDK": "iphonesimulator", "LIVESWAP_PREWARM": "toolchain"}
        env.pop("LIVESWAP_SEQ", None)
        r = subprocess.run([sys.executable, os.path.join(HERE, "watch.py"), "--once", "-"],
                           capture_output=True, text=True, env=env, cwd=self.repo)
        self.assertEqual(r.returncode, 0, r.stderr)
        return json.loads(r.stdout.strip().splitlines()[-1])

    def test_saved_list(self):
        self.put("toolchain.json", ["/a", "/b"])
        self.assertEqual(self.run_builder(), {"toolchainFiles": ["/a", "/b"]})

    def test_plan_without_a_list_is_listed_from_its_jobs(self):
        tool = os.path.join(self.repo, "clang")
        pathlib.Path(tool).write_bytes(macho([]))
        self.put("jobs.json", {"key": "k", "jobs": [[tool, "-o", "x"]], "mtimes": [0]})
        self.put("modules.json", [])
        self.assertEqual(self.run_builder(), {"toolchainFiles": [os.path.realpath(tool)]})
        self.assertTrue(os.path.exists(os.path.join(self.plan, "toolchain.json")))

    def test_no_plan(self):
        shutil.rmtree(self.plan)
        self.assertEqual(self.run_builder(), {"toolchainFiles": []})


if __name__ == "__main__":
    unittest.main()
