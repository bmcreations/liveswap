"""Tests for the loader's UIKit-free logic, ios/loader/Logic.swift.

The loader itself runs only inside a simulator app, so these compile Logic.swift for the Mac with a
small driver (DRIVER), send it cases as JSON lines and check its answers.
"""
import json, os, shutil, subprocess, tempfile, unittest

HERE = os.path.dirname(os.path.abspath(__file__))
LOGIC = os.path.join(HERE, "..", "loader", "Logic.swift")

# Reads one JSON case per line from stdin and prints one JSON answer per line.
DRIVER = r'''
import Foundation

class Hosting { let _base = "graph host"; let rootView = "root" }
class NavigationHosting: Hosting { let extra = 1 }
class Deeper: NavigationHosting {}
struct Holder { let view: Deeper }

let subjects: [String: Any] = [
    "Hosting": Hosting(), "NavigationHosting": NavigationHosting(), "Deeper": Deeper(),
    "Holder": Holder(view: Deeper()),
]

func answer(_ c: [String: Any]) -> Any {
    switch c["op"] as! String {
    case "field":
        let subject = subjects[c["subject"] as! String]!
        let value = LiveswapMirror.field(c["path"] as! [String], of: subject)
        return value.map { "\($0)" } ?? NSNull()
    case "hold":
        func n(_ k: String) -> CGFloat { CGFloat((c[k] as! NSNumber).doubleValue) }
        let r = LiveswapScrollHold.offset(
            saved: CGPoint(x: n("sx"), y: n("sy")), savedContent: CGSize(width: n("scw"), height: n("sch")), current: CGPoint(x: n("cx"), y: n("cy")),
            moving: c["moving"] as! Bool, contentSize: CGSize(width: n("cw"), height: n("ch")),
            viewSize: CGSize(width: n("vw"), height: n("vh")),
            insets: (top: n("top"), left: 0, bottom: n("bottom"), right: 0))
        return r.map { [Double($0.x), Double($0.y)] } ?? NSNull()
    case "merge":
        let pending = c["pending"] as! [String: Double], new = c["new"] as! [String: Double]
        return LiveswapScrollHold.merge(pending: pending, new: new)
    case "nudge":
        func n(_ k: String) -> CGFloat { CGFloat((c[k] as! NSNumber).doubleValue) }
        let r = LiveswapScrollHold.nudge(offset: n("y"), moving: c["moving"] as! Bool, contentHeight: n("ch"),
                                         viewHeight: n("vh"), insetTop: n("top"), insetBottom: n("bottom"))
        return r.map { Double($0) } ?? NSNull()
    case "redraw":
        let live = Set(c["live"] as! [String])
        return LiveswapRedraw.fullBecause(refresh: c["refresh"] as? [String], tokens: c["tokens"] as? [String],
                                          untyped: c["untyped"] as! Bool, live: live) ?? NSNull()
    case "live":
        return LiveswapRedraw.live(full: c["full"] as! Bool, graph: c["graph"] as! Bool, tokens: c["tokens"] as? [String],
                                   live: Set(c["live"] as! [String])).sorted()
    case "folder":
        // data: notice.json's text, or null for no file; sizes: patch name -> bytes on disk.
        let data = (c["data"] as? String).map { Data($0.utf8) }
        let sizes = c["sizes"] as? [String: Int] ?? [:]
        switch LiveswapFolder.check(data, launch: c["launch"] as? String, after: c["after"] as! Int, size: { sizes[$0] }) {
        case .wait: return "wait"
        case .arriving: return "arriving"
        case .apply(let n): return "apply \(n["seq"]!)"
        }
    case "line":
        return String(decoding: LiveswapFolder.line(c["fields"] as! [String: Any])!, as: UTF8.self)
    case "reports":
        return LiveswapFolder.reports(launch: c["launch"] as? String)
    case "pill":
        // reply: a /next reply; answers [seq, state, line, ttlMs], [seq] for no pill, or null.
        guard let r = LiveswapPill.read(c["reply"] as! [String: Any]) else { return NSNull() }
        guard let p = r.pill else { return [r.seq] }
        return [r.seq, p.state.rawValue, p.line, p.ttlMs] as [Any]
    case "folderPill":
        // data: pill.json's text, or null for no file; answers like "pill", null to leave the pill.
        let data = (c["data"] as? String).map { Data($0.utf8) }
        guard let r = LiveswapFolder.pill(data, launch: c["launch"] as? String, after: c["after"] as! Int) else { return NSNull() }
        guard let p = r.pill else { return [r.seq] }
        return [r.seq, p.state.rawValue, p.line, p.ttlMs] as [Any]
    case "launchID":
        return LiveswapLaunchID.pick(env: c["env"] as? String, defaults: c["defaults"] as? String) ?? NSNull()
    case "descendant":
        let subject = subjects[c["subject"] as! String]!
        return Mirror(reflecting: subject).descendant(c["name"] as! String).map { "\($0)" } ?? NSNull()
    default:
        return "unknown op"
    }
}

while let line = readLine() {
    let c = try! JSONSerialization.jsonObject(with: Data(line.utf8)) as! [String: Any]
    let out = try! JSONSerialization.data(withJSONObject: ["a": answer(c)])
    print(String(decoding: out, as: UTF8.self))
}
'''


@unittest.skipUnless(shutil.which("xcrun"), "needs Xcode")
class LogicTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.tmp = tempfile.mkdtemp()
        main = os.path.join(cls.tmp, "main.swift")
        with open(main, "w") as f:
            f.write(DRIVER)
        cls.bin = os.path.join(cls.tmp, "logic")
        env = {k: v for k, v in os.environ.items() if k != "TOOLCHAINS"}
        r = subprocess.run(["xcrun", "swiftc", "-Onone", LOGIC, main, "-o", cls.bin],
                           capture_output=True, text=True, env=env)
        if r.returncode != 0:
            raise AssertionError("swiftc failed:\n" + r.stderr)

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.tmp, ignore_errors=True)

    def ask(self, *cases):
        r = subprocess.run([self.bin], input="".join(json.dumps(c) + "\n" for c in cases),
                           capture_output=True, text=True, check=True)
        return [json.loads(line)["a"] for line in r.stdout.splitlines()]

    def field(self, subject, *path):
        return self.ask({"op": "field", "subject": subject, "path": list(path)})[0]

    def test_field_on_the_class_itself(self):
        self.assertEqual(self.field("Hosting", "_base"), "graph host")

    def test_field_in_a_superclass(self):
        # A NavigationStack's hosting view is a subclass of _UIHostingView: _base is the superclass's.
        self.assertEqual(self.field("NavigationHosting", "_base"), "graph host")
        self.assertEqual(self.field("Deeper", "_base"), "graph host")

    def test_mirror_descendant_misses_a_superclass_field(self):
        # Why the loader has its own lookup: this miss made every NavigationStack report "fallback".
        a = self.ask({"op": "descendant", "subject": "NavigationHosting", "name": "_base"})[0]
        self.assertIsNone(a)

    def test_path(self):
        self.assertEqual(self.field("Holder", "view", "_base"), "graph host")

    def test_missing_field(self):
        self.assertIsNone(self.field("Deeper", "viewGraph"))
        self.assertIsNone(self.field("Holder", "view", "nothing", "_base"))

    # A 402 x 874 pt scroll view under a 62 pt bar and over a 34 pt inset, with 17,138 pt of content,
    # as on the test dashboard.
    def hold(self, **kw):
        c = dict(op="hold", sx=0, sy=8053, cx=0, cy=7704.3, moving=False, scw=None, sch=None, cw=402, ch=17138, vw=402, vh=874,
                 top=62, bottom=34)
        c.update(kw)
        c["scw"] = c["cw"] if c["scw"] is None else c["scw"]
        c["sch"] = c["ch"] if c["sch"] is None else c["sch"]
        return self.ask(c)[0]

    def test_hold_puts_a_moved_offset_back(self):
        self.assertEqual(self.hold(), [0, 8053])

    def test_hold_leaves_a_moving_scroll_view(self):
        self.assertIsNone(self.hold(moving=True))

    def test_hold_leaves_an_unmoved_scroll_view(self):
        self.assertIsNone(self.hold(cy=8053))
        self.assertIsNone(self.hold(cy=8053.3))

    def test_hold_clamps_to_shorter_content(self):
        # 5,000 pt of content: the furthest offset is 5000 - 874 + 34.
        self.assertEqual(self.hold(ch=5000, cy=100), [0, 4160])

    def test_hold_clamps_to_the_top_inset(self):
        self.assertEqual(self.hold(sy=-300, cy=0), [0, -62])

    def test_hold_content_shorter_than_the_view(self):
        self.assertEqual(self.hold(ch=300, cy=50), [0, -62])

    def test_hold_keeps_a_bottom_anchored_move(self):
        # A bottom-anchored chat list that grew by a 44 pt row moved down by the row: SwiftUI's own move.
        self.assertIsNone(self.hold(sy=900, sch=1500, cy=944, ch=1544))
        # And one that shrank.
        self.assertIsNone(self.hold(sy=900, sch=1500, cy=856, ch=1456))

    def test_hold_puts_back_a_move_the_content_does_not_explain(self):
        # The dashboard jump with a 20 pt row inserted above: back to the saved offset.
        self.assertEqual(self.hold(sch=17118), [0, 8053])
        # Content 1 pt taller and no move: nothing to do.
        self.assertIsNone(self.hold(sch=17137, cy=8053))

    def test_hold_x(self):
        self.assertEqual(self.hold(sx=900, cx=0, cy=8053, cw=1200), [798, 8053])

    def merge(self, pending, new):
        return self.ask({"op": "merge", "pending": pending, "new": new})[0]

    def test_merge_keeps_the_first_offset_of_a_waiting_hold(self):
        # The dashboard tab was off screen for two refreshes and SwiftUI moved it in between:
        # the hold from the first refresh wins.
        self.assertEqual(self.merge({"dash": 7918.3}, {"dash": 8963.0}), {"dash": 7918.3})

    def test_merge_adds_new_holds(self):
        self.assertEqual(self.merge({"dash": 7918.3}, {"chat": 0, "dash": 7918.3}),
                         {"dash": 7918.3, "chat": 0})
        self.assertEqual(self.merge({}, {"chat": 120}), {"chat": 120})

    # A dashboard-sized scroll view: offsets run from -62 (top) to 16996 - 874 + 34 = 16156 (bottom).
    def nudge(self, **kw):
        c = dict(op="nudge", y=7918.3, moving=False, ch=16996, vh=874, top=62, bottom=34)
        c.update(kw)
        return self.ask(c)[0]

    def test_nudge_down_in_the_middle(self):
        # Where the stale accessibility frames were found: down 1 pt and back.
        self.assertEqual(self.nudge(), 1)

    def test_nudge_down_at_the_top(self):
        # Up from the top would pull a refresh control.
        self.assertEqual(self.nudge(y=-62), 1)

    def test_nudge_up_at_the_bottom(self):
        # Down from the bottom would overshoot.
        self.assertEqual(self.nudge(y=16156), -1)
        self.assertEqual(self.nudge(y=16155.5), -1)

    def test_nudge_leaves_a_moving_scroll_view(self):
        self.assertIsNone(self.nudge(moving=True))

    def test_nudge_leaves_content_that_does_not_scroll(self):
        # 300 pt of content in an 874 pt view: the bottom, 300 - 874 + 34 = -540, is above the top.
        self.assertIsNone(self.nudge(y=-62, ch=300))
        # 874 - 62 - 34 = 778 pt of content: the range is the single point -62.
        self.assertIsNone(self.nudge(y=-62, ch=778))

    # Types as the notice names them: a view with a token, one without, and a UIKit controller.
    def redraw(self, **kw):
        c = dict(op="redraw", refresh=["App.Row"], tokens=["App.Row", "App.Screen"], untyped=False, live=["App.Row"])
        c.update(kw)
        return self.ask(c)[0]

    def test_redraw_token_path(self):
        self.assertIsNone(self.redraw())
        self.assertIsNone(self.redraw(refresh=["App.Row", "App.Screen"], live=["App.Row", "App.Screen"]))

    def test_redraw_full_for_a_type_without_a_token(self):
        # A helper, a modifier, a UIKit controller: the builder lists no token for them.
        self.assertEqual(self.redraw(refresh=["App.Row", "App.Counter"]), "App.Counter has no token")

    def test_redraw_full_for_a_token_not_read_yet(self):
        # The first patch of a type in this process: the running body is the app's, with no read.
        self.assertEqual(self.redraw(live=[]), "App.Row has not read its token yet")

    def test_redraw_full_for_code_outside_a_type(self):
        self.assertEqual(self.redraw(untyped=True), "code outside a type changed")

    def test_redraw_full_for_an_older_builder(self):
        self.assertEqual(self.redraw(tokens=None), "the notice has no tokens")
        self.assertEqual(self.redraw(refresh=None), "the notice names no types")

    def test_redraw_full_when_no_type_changed(self):
        self.assertEqual(self.redraw(refresh=[]), "no type's code changed")

    def live(self, **kw):
        c = dict(op="live", full=True, graph=True, tokens=["App.Row", "App.Screen"], live=[])
        c.update(kw)
        return self.ask(c)[0]

    def test_live_after_a_full_refresh(self):
        self.assertEqual(self.live(), ["App.Row", "App.Screen"])

    def test_live_after_a_fallback_refresh(self):
        # Root views only: a body behind another hosting view may not have run the read.
        self.assertEqual(self.live(graph=False, live=["App.Row"]), ["App.Row"])
        self.assertEqual(self.live(graph=False), [])

    def test_live_drops_a_type_the_patch_no_longer_lists(self):
        self.assertEqual(self.live(full=False, tokens=["App.Row"], live=["App.Row", "App.Screen"]), ["App.Row"])
        self.assertEqual(self.live(full=False, tokens=None, live=["App.Row"]), [])

    def folder(self, notice, launch="L2", after=0, sizes=None):
        data = notice if notice is None or isinstance(notice, str) else json.dumps(notice)
        return self.ask(dict(op="folder", data=data, launch=launch, after=after,
                             sizes={"Live_3.dylib": 100} if sizes is None else sizes))[0]

    NOTICE = {"seq": 3, "name": "Live_3.dylib", "launch": "L2", "bytes": 100}

    def test_folder_applies_a_whole_patch(self):
        self.assertEqual(self.folder(self.NOTICE), "apply 3")

    def test_folder_skips_an_earlier_launchs_notice(self):
        # Files outlive the process: the notice from the last launch is still there at start.
        self.assertEqual(self.folder(dict(self.NOTICE, launch="L1")), "wait")
        self.assertEqual(self.folder({k: v for k, v in self.NOTICE.items() if k != "launch"}), "wait")

    def test_folder_without_a_launch_takes_any(self):
        self.assertEqual(self.folder(dict(self.NOTICE, launch="L1"), launch=None), "apply 3")

    def test_folder_skips_an_applied_notice(self):
        self.assertEqual(self.folder(self.NOTICE, after=3), "wait")

    def test_folder_waits_for_the_patch_to_arrive(self):
        self.assertEqual(self.folder(self.NOTICE, sizes={}), "arriving")
        self.assertEqual(self.folder(self.NOTICE, sizes={"Live_3.dylib": 40}), "arriving")

    def test_folder_waits_on_a_half_written_notice(self):
        self.assertEqual(self.folder(None), "wait")
        self.assertEqual(self.folder('{"seq": 3, "na'), "wait")

    def test_folder_refuses_a_name_outside_patches(self):
        for name in ("../loader.dylib", "a/b", "..", ""):
            self.assertEqual(self.folder(dict(self.NOTICE, name=name), sizes={name: 100}), "wait", name)

    def test_folder_report_lines_and_file(self):
        self.assertEqual(self.ask(dict(op="line", fields={"seq": 3, "event": "patch"}))[0],
                         '{"event":"patch","seq":3}\n')
        self.assertEqual(self.ask(dict(op="reports", launch="L2"))[0], "reports-L2.jsonl")
        self.assertEqual(self.ask(dict(op="reports", launch=None))[0], "reports.jsonl")
        self.assertEqual(self.ask(dict(op="reports", launch="../x"))[0], "reports.jsonl")


    def pill(self, reply):
        return self.ask(dict(op="pill", reply=reply))[0]

    def test_pill_working(self):
        self.assertEqual(self.pill({"pillSeq": 7, "pill": {"state": "working", "text": "Claude is making changes…", "ttlMs": 90000}}),
                         [7, "working", "Claude is making changes…", 90000])

    def test_pill_done(self):
        self.assertEqual(self.pill({"pillSeq": 8, "pill": {"state": "done", "text": "Updated in 0.4 s", "ttlMs": 4000}}),
                         [8, "done", "Updated in 0.4 s", 4000])
        # An older liveswap put the time in detail; the loader shows that alone.
        self.assertEqual(self.pill({"pillSeq": 8, "pill": {"state": "done", "text": "Changes applied", "detail": "on screen in 0.4 s", "ttlMs": 4000}}),
                         [8, "done", "on screen in 0.4 s", 4000])

    def test_pill_error_names_the_code(self):
        self.assertEqual(self.pill({"pillSeq": 9, "pill": {"state": "error", "text": "Edit failed", "detail": "buildFailed", "ttlMs": 4000}}),
                         [9, "error", "Edit failed · buildFailed", 4000])

    def test_pill_cleared(self):
        # A patch notice carries pill null with its seq and name.
        self.assertEqual(self.pill({"pillSeq": 10, "pill": None, "seq": 4, "name": "Live_4.dylib"}), [10])
        # A pill this loader cannot read clears rather than shows something half made.
        for bad in ({"state": "sleeping", "text": "x", "ttlMs": 1}, {"state": "working", "text": "", "ttlMs": 1},
                    {"state": "working", "text": "x", "ttlMs": 0}, {"state": "working", "text": "x"}):
            self.assertEqual(self.pill({"pillSeq": 11, "pill": bad}), [11], bad)

    def test_pill_absent_from_an_older_liveswap(self):
        self.assertIsNone(self.pill({"seq": 4, "name": "Live_4.dylib"}))

    def folder_pill(self, data, launch="L1", after=0):
        if data is not None and not isinstance(data, str):
            data = json.dumps(data)
        return self.ask(dict(op="folderPill", data=data, launch=launch, after=after))[0]

    PILL_FILE = {"launch": "L1", "pillSeq": 1733300000000,
                 "pill": {"state": "working", "text": "Claude is making changes…", "ttlMs": 90000, "accent": "#ff8800"}}

    def test_folder_pill_shows_this_launchs_pill(self):
        self.assertEqual(self.folder_pill(self.PILL_FILE), [1733300000000, "working", "Claude is making changes…", 90000])
        self.assertEqual(self.folder_pill(dict(self.PILL_FILE, pill=None)), [1733300000000])
        # Started by hand, with no launch id: any launch's pill.
        self.assertEqual(self.folder_pill(self.PILL_FILE, launch=None)[0], 1733300000000)

    def test_folder_pill_leaves_the_pill_alone(self):
        # No file, a file half written, another launch's, or a pill no newer than the one shown.
        self.assertIsNone(self.folder_pill(None))
        self.assertIsNone(self.folder_pill('{"launch": "L1", "pillSeq": 17'))
        self.assertIsNone(self.folder_pill(self.PILL_FILE, launch="L0"))
        self.assertIsNone(self.folder_pill(dict(self.PILL_FILE, launch=None)))
        self.assertIsNone(self.folder_pill(self.PILL_FILE, after=1733300000000))
        self.assertIsNone(self.folder_pill(self.PILL_FILE, after=1733300000001))
        self.assertIsNone(self.folder_pill({"launch": "L1", "pill": None}))

    def launch_id(self, env, defaults):
        return self.ask(dict(op="launchID", env=env, defaults=defaults))[0]

    def test_launch_id_from_the_environment_first(self):
        self.assertEqual(self.launch_id("L1", "L2"), "L1")

    def test_launch_id_from_a_launch_argument(self):
        # A Revyl simulator's launch takes -LiveswapLaunch <id>, which lands in UserDefaults.
        self.assertEqual(self.launch_id(None, "L2"), "L2")
        self.assertEqual(self.launch_id("", "L2"), "L2")

    def test_launch_id_unset(self):
        self.assertIsNone(self.launch_id(None, None))
        self.assertIsNone(self.launch_id("", ""))


if __name__ == "__main__":
    unittest.main()
