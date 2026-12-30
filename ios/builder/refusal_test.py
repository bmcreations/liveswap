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
        self.repo = os.path.realpath(tempfile.mkdtemp())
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

    def run_watch(self, *args, **thunk_exits):
        env = dict(os.environ, LIVESWAP_PROJECT=self.repo, LIVESWAP_MODULE="App", LIVESWAP_SDK="iphonesimulator",
                   LIVESWAP_THUNK=self.thunk, LIVESWAP_SEQ="1",
                   LIVESWAP_PATCHES=os.path.join(self.repo, "serve"))
        env.pop("LIVESWAP_REBUILD", None)
        env["PATH"] = self.repo + os.pathsep + env["PATH"]
        for name, code in thunk_exits.items():
            env["THUNK_EXIT_" + name] = str(code)
        return subprocess.run([sys.executable, os.path.join(HERE, "watch.py"), *(args or ("--once", "-"))],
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

    def project(self, sources=(), synced=False):
        path = os.path.join(self.repo, "App.xcodeproj")
        os.makedirs(path, exist_ok=True)
        objects = {
            "app": {"isa": "PBXNativeTarget", "name": "App", "buildPhases": ["sources"],
                    "fileSystemSynchronizedGroups": ["folder"] if synced else []},
            "sources": {"isa": "PBXSourcesBuildPhase", "files": list(sources)},
            "folder": {"isa": "PBXFileSystemSynchronizedRootGroup" if synced else "PBXGroup",
                       "path": "App", "children": ["file"]},
            "file": {"isa": "PBXFileReference", "path": "New.swift"},
            "new": {"isa": "PBXBuildFile", "fileRef": "file"},
            "tests": {"isa": "PBXNativeTarget", "name": "Tests", "buildPhases": ["testSources"]},
            "testSources": {"isa": "PBXSourcesBuildPhase", "files": ["new"]},
        }
        with open(os.path.join(path, "project.pbxproj"), "w") as f:
            json.dump({"objects": objects}, f)
        # The fixture is already JSON. No Apple tools needed.
        self.tool("plutil", 'cat "$5"')

    def tool(self, name, script):
        path = os.path.join(self.repo, name)
        with open(path, "w") as f:
            f.write("#!/bin/sh\n" + script + "\n")
        os.chmod(path, 0o755)

    def test_new_source_and_its_caller_need_a_rebuild(self):
        self.project(["new"])
        self.edit("App/New.swift")
        self.edit("App/A.swift")
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        [got] = json.loads(self.last_line(r))["refused"]
        self.assertEqual(got["file"], "App/New.swift")
        self.assertIn("added", got["reason"])

    def test_synchronized_folder_uses_snapshot_until_the_project_changes(self):
        self.project(synced=True)
        self.edit("App/Excluded.swift")
        extra = os.path.join(self.repo, ".build/Generated.swift")
        with open(os.path.join(self.repo, "App.SwiftFileList"), "w") as f:
            f.write(f"{self.repo}/App/A.swift\n{self.repo}/App/B.swift\n{extra}\n")
        with open(os.path.join(self.repo, "build.log"), "w") as f:
            f.write("SwiftDriver App normal arm64 (in target 'App' from project 'App')\n"
                    f"    cd {self.repo}\n    swiftc -module-name App -Onone @App.SwiftFileList\n")
        r = self.run_watch("--baseline", "build.log")
        self.assertEqual(r.returncode, 0, r.stderr)
        with open(os.path.join(self.repo, ".build/liveswap/baseline-iphonesimulator/target.json")) as f:
            info = json.load(f)
        self.assertEqual(info["excluded"], ["App/Excluded.swift"])
        self.assertEqual(info["extra"], [extra])
        self.tool("plutil", "touch parsed-again; exit 1")
        for _ in range(2):
            self.assertIn("nothing changed since the baseline build", self.run_watch().stderr)
        self.assertFalse(os.path.exists(os.path.join(self.repo, "parsed-again")))
        for name in ("build", ".build", "DerivedData", "Pods"):
            os.makedirs(os.path.join(self.repo, "App", name))
            self.edit("App/" + name + "/Generated.swift")
        os.symlink(os.path.join(self.repo, "Pkg"), os.path.join(self.repo, "App", "Link"))
        self.edit("App/New.swift")
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        [got] = json.loads(self.last_line(r))["refused"]
        self.assertEqual(got["file"], "App/New.swift")

    def test_unlisted_file_is_not_an_addition_until_it_joins_the_target(self):
        self.project()
        self.edit("App/New.swift")
        for _ in range(2):
            r = self.run_watch()
            self.assertEqual(r.returncode, 1)
            self.assertIn("nothing changed since the baseline build", r.stderr)
        self.project(["new"])
        self.assertEqual(self.run_watch().returncode, refusal.EXIT)

    def test_syntax_error_beside_a_new_source_wins(self):
        self.project(["new"])
        self.edit("App/New.swift")
        self.edit("App/A.swift")
        r = self.run_watch(A_swift=65)
        self.assertEqual(r.returncode, 1)
        self.assertNotIn("refused", r.stdout)
        self.assertIn("expected '}'", r.stderr)
        self.assertIn("App/New.swift", r.stderr)

    def test_type_error_with_the_new_source_in_scope_wins(self):
        self.project(["new"])
        self.edit("App/New.swift")
        self.edit("App/A.swift")
        self.edit(".build/liveswap/flags-iphonesimulator.txt")
        self.tool("xcrun", 'echo "$@" >&2; echo "error: type mismatch" >&2; exit 1')
        r = self.run_watch()
        self.assertEqual(r.returncode, 1)
        self.assertNotIn("refused", r.stdout)
        self.assertIn("error: type mismatch", r.stderr)
        self.assertIn("-typecheck", r.stderr)
        self.assertIn("App/A.swift", r.stderr)
        self.assertIn("App/New.swift", r.stderr)
        self.assertNotIn("Pkg/Sources/P.swift", r.stderr)

    def package_snapshot(self, root, source="Sources/Core/Value.swift"):
        def write(rel, body):
            path = os.path.join(self.repo, rel)
            os.makedirs(os.path.dirname(path), exist_ok=True)
            with open(path, "w") as f:
                f.write(body)

        src = root + "/" + source
        write(root + "/Package.swift", "")
        write(src, "public let value = 1\n")
        write("App.SwiftFileList", self.repo + "/App/A.swift\n")
        # Xcode skipped Core. Its file list still belongs to this build's dependency graph.
        commands = {}
        for i, rel in enumerate([src, "Pods/P.swift", ".build/checkouts/P.swift",
                                 "DerivedData/P.swift", "SourcePackages/checkouts/P.swift"]):
            if i:
                write(rel, "")
            path = os.path.join(self.repo, str(i), "Core.SwiftFileList")
            write(path, os.path.join(self.repo, rel) + "\n")
            commands["target-PACKAGE-TARGET:" + str(i)] = {"tool": "auxiliary-file", "outputs": [path]}
        write("build/manifest.json", json.dumps({"commands": commands}))
        write("build.log", f"Build description path: {self.repo}/build\n"
              "    swiftc -module-name App -Onone @App.SwiftFileList\n")
        write("Unused/Package.swift", "")
        write("Unused/Sources/U.swift", "")
        r = self.run_watch("--baseline", "build.log")
        self.assertEqual(r.returncode, 0, r.stderr)
        return src

    def describe(self, *sources, path="Features/Store"):
        data = {"targets": [{"name": "Core", "path": path, "sources": list(sources)},
                            {"name": "Unused", "path": "Other", "sources": ["Other.swift"]}]}
        self.tool("xcrun", 'case "$*" in *"--scratch-path $LIVESWAP_PROJECT/.build/liveswap/"*) ;; '
                  '*) exit 1 ;; esac\n' + "echo '" + json.dumps(data) + "'")

    def custom_layout(self):
        self.describe("Views/Value.swift")
        self.package_snapshot("Packages/Core", "Features/Store/Views/Value.swift")
        folder = "Packages/Core/Features/Store/Logic"
        os.makedirs(os.path.join(self.repo, folder))
        self.edit(folder + "/New.swift")
        return folder + "/New.swift"

    def test_custom_package_root_and_rebuild_feedback(self):
        new = self.custom_layout()
        self.describe("Views/Value.swift", "Logic/New.swift")
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertEqual(json.loads(self.last_line(r))["refused"][0]["file"], new)
        # Xcode did not compile the predicted addition. Report this once and stop rebuilding.
        r = self.run_watch("--baseline", "build.log")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("notCompiled", r.stdout)
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.edit(new)
        self.assertIn("nothing changed", self.run_watch().stderr)

    def test_exclusion_is_cached_until_the_manifest_changes(self):
        new = self.custom_layout()
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.tool("xcrun", "touch \"$LIVESWAP_PROJECT/called\"; exit 1")
        self.edit(new)
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.assertFalse(os.path.exists(os.path.join(self.repo, "called")))
        self.describe("Views/Value.swift", "Logic/New.swift")
        self.edit("Packages/Core/Package.swift")
        self.assertEqual(self.run_watch().returncode, refusal.EXIT)

    def test_graph_only_custom_package_keeps_watching_the_active_target(self):
        new = self.custom_layout()
        self.describe("Views/Value.swift", "Logic/New.swift")
        self.assertEqual(self.run_watch().returncode, refusal.EXIT)
        os.remove(os.path.join(self.repo, "0/Core.SwiftFileList"))
        with open(os.path.join(self.repo, "build.log"), "a") as f:
            f.write(f"  Core: {self.repo}/Packages/Core\n    Target 'Core' in project 'Core'\n"
                    "    Target 'CoreProduct' in project 'Core'\n")
        self.assertIn("missingFileList", self.run_watch("--baseline", "build.log").stdout)
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.edit(new)
        self.assertIn("in package Core", self.run_watch().stderr)

    def test_unavailable_swiftpm_reports_and_retries_without_a_rebuild_loop(self):
        new = self.custom_layout()
        self.tool("xcrun", "echo 'private compiler output' >&2; exit 1")
        r = self.run_watch()
        self.assertEqual(r.returncode, 1)
        self.assertIn("SwiftPM", r.stderr)
        self.assertNotIn("private compiler output", r.stderr + r.stdout)
        self.assertEqual(json.loads(self.last_line(r))["discovery"],
                         {"reason": "swiftPMUnavailable", "files": 1, "cause": "commandFailed"})
        self.tool("xcrun", 'touch "$LIVESWAP_PROJECT/called"; exit 1')
        self.assertIn("SwiftPM", self.run_watch().stderr)
        self.assertFalse(os.path.exists(os.path.join(self.repo, "called")))
        self.describe("Views/Value.swift", "Logic/New.swift")
        self.edit("Packages/Core/Package.swift")
        self.assertEqual(self.run_watch().returncode, refusal.EXIT)
        with open(os.path.join(self.repo, "0/Core.SwiftFileList"), "a") as f:
            f.write(os.path.join(self.repo, new) + "\n")
        r = self.run_watch("--baseline", "build.log")
        self.assertNotIn("notCompiled", r.stdout)
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.edit(new)
        self.assertIn("in package Core", self.run_watch().stderr)

    def test_incremental_package_snapshot(self):
        src = self.package_snapshot("Packages/Core")
        self.edit(src)
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertEqual(json.loads(self.last_line(r))["refused"][0]["file"], src)
        os.remove(os.path.join(self.repo, src))
        self.assertIn("deleted", self.run_watch().stderr)

    def test_package_only_relink_refreshes_the_snapshot_but_keeps_flags(self):
        src = self.package_snapshot("Packages/Core")
        self.edit(src)
        self.edit(".build/liveswap/flags-iphonesimulator.txt")
        with open(os.path.join(self.repo, "build.log"), "w") as f:
            f.write(f"Build description path: {self.repo}/build\n")
        env = dict(os.environ, LIVESWAP_PROJECT=self.repo, LIVESWAP_MODULE="App", LIVESWAP_SDK="iphonesimulator")
        subprocess.run([os.path.join(HERE, "flags.sh"), "build.log"], cwd=self.repo, env=env,
                       check=True, capture_output=True)
        self.assertIn("nothing changed since the baseline build", self.run_watch().stderr)

    def test_resolved_package_and_target_when_manifest_or_list_is_unavailable(self):
        src = self.package_snapshot("Packages/Core")
        self.describe("Value.swift", path="Sources/Core")
        with open(os.path.join(self.repo, "build.log"), "a") as f:
            f.write(f"Resolved source packages:\n  Core: {self.repo}/Packages/Core\n"
                    f"  Unused: {self.repo}/Unused\n\n    Target 'Core' in project 'Core'\n")
        os.remove(os.path.join(self.repo, "0/Core.SwiftFileList"))
        manifest = os.path.join(self.repo, "build/manifest.json")
        for case in ("missing list", "corrupt manifest", "missing manifest"):
            with self.subTest(case=case):
                if case == "corrupt manifest":
                    self.edit("build/manifest.json")
                if case == "missing manifest":
                    os.remove(manifest)
                r = self.run_watch("--baseline", "build.log")
                self.assertEqual(r.returncode, 0, r.stderr)
                self.edit("Unused/Sources/U.swift")
                self.assertIn("nothing changed", self.run_watch().stderr)
                self.edit(src)
                self.assertIn("in package Core", self.run_watch().stderr)

    def test_package_compiler_line_with_parse_as_library(self):
        src = self.package_snapshot("Packages/Core")
        with open(os.path.join(self.repo, "build.log"), "w") as f:
            f.write("swiftc -parse-as-library -module-name Core -Onone @0/Core.SwiftFileList\n"
                    "swiftc -module-name App -Onone @App.SwiftFileList\n")
        self.assertEqual(self.run_watch("--baseline", "build.log").returncode, 0)
        self.edit(src)
        self.assertIn("in package Core", self.run_watch().stderr)

    def test_only_the_built_package_target_is_watched(self):
        self.package_snapshot("Packages/Core")
        os.makedirs(os.path.join(self.repo, "Packages/Core/Tests"))
        for rel in ("Packages/Core/Tests/Test.swift", "Unused/Sources/U.swift", "Pods/P.swift",
                    ".build/checkouts/P.swift", "DerivedData/P.swift", "SourcePackages/checkouts/P.swift"):
            self.edit(rel)
        self.assertIn("nothing changed since the baseline build", self.run_watch().stderr)
        self.describe("Value.swift", path="Sources/Core")
        self.edit("Packages/Core/Sources/Core/Ignored.swift")
        self.assertIn("nothing changed", self.run_watch().stderr)
        self.describe("Value.swift", "New.swift", path="Sources/Core")
        self.edit("Packages/Core/Sources/Core/New.swift")
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertIn("New.swift", r.stderr)

    def test_package_outside_the_project(self):
        sibling = tempfile.mkdtemp(dir=os.path.dirname(self.repo))
        self.addCleanup(shutil.rmtree, sibling)
        src = self.package_snapshot(os.path.relpath(sibling, self.repo))
        self.edit(src)
        r = self.run_watch()
        self.assertEqual(r.returncode, refusal.EXIT, r.stderr)
        self.assertIn(src, r.stderr)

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
