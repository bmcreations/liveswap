// The liveswap loader for iOS. Adapted from an app's in-app hot-swap client so that it refers to
// nothing in the app. build.sh compiles it into liveswap_loader.dylib, which is injected with
// DYLD_INSERT_LIBRARIES; the app carries none of this. The one exception is a build for a Revyl
// simulator, which takes no injected library: ios/builder/baseline.sh with LIVESWAP_EMBED_LOADER=1
// links the dylib into that Debug build.

import UIKit
import SwiftUI
import Observation
import MachO

/// Live patching for a Debug build. Long-polls liveswap for patch dylibs, downloads each into
/// Caches and `dlopen`s it; or, with `LIVESWAP_DIR` set, polls that folder (`LiveswapFolder`). A patch carries `@_dynamicReplacement` bodies for
/// functions in the app, which works because the app was built with `-enable-implicit-dynamic`.
///
/// The server is `LIVESWAP_SERVER` in the launch environment, then `LiveswapServer` in
/// UserDefaults, then `defaultServer`. `LIVESWAP_DIR` wins over all three: a physical iPhone cannot
/// reach liveswap on the Mac's loopback, so liveswap writes patches into the app's container instead. The loader exists only when injected
/// or, in a build for a Revyl simulator, linked, so an app built and launched without it never fetches code.
///
/// The host here is an IP address, which ATS does not apply to.
@MainActor
enum Liveswap {

    static let defaultServer = "http://127.0.0.1:18492"

    private static var started = false

    /// `LIVESWAP_SERVER` in the launch environment, then `LiveswapServer` in UserDefaults.
    static var server: String {
        ProcessInfo.processInfo.environment["LIVESWAP_SERVER"]
            ?? UserDefaults.standard.string(forKey: "LiveswapServer") ?? defaultServer
    }

    /// `LIVESWAP_LAUNCH` in the launch environment, then `LiveswapLaunch` in UserDefaults.
    nonisolated static var launchID: String? {
        LiveswapLaunchID.pick(env: ProcessInfo.processInfo.environment["LIVESWAP_LAUNCH"],
                              defaults: UserDefaults.standard.string(forKey: "LiveswapLaunch"))
    }

    static func start() {
        guard !started else { return }
        started = true
        let env = ProcessInfo.processInfo.environment
        let source: Poller.Source
        if let dir = env["LIVESWAP_DIR"], !dir.isEmpty {
            source = .folder(URL(fileURLWithPath: dir, isDirectory: true), launch: launchID)
        } else {
            source = .http(server)
        }
        NSLog("liveswap loader started: polling %@", source.label)
        Task.detached(priority: .utility) { await Poller(source).run() }
    }

    /// Called after a patch loads, on the main actor. A replaced `body` only takes effect when SwiftUI
    /// next evaluates it, and SwiftUI skips a view whose stored properties compare equal to last time.
    /// So each hosting view's AttributeGraph is told that every value in it is out of date, which makes
    /// every `body` run again without touching identity: `@State`, navigation, focus and scroll survive,
    /// and no view has to declare anything. Returns `graph` when that ran on every hosting view, or
    /// `fallback` when a graph or the symbol was not found and only the root views were handed back,
    /// which reaches views holding a closure and no others. A miss logs the controller's class.
    ///
    /// `types` is the types whose code this patch changed (`Poller.changed`). UIKit objects of those
    /// classes are then brought up to date by `UIKitRefresh`, which says what it did in `uikit`,
    /// with `unchanged`, the notice's other types, listed as left alone. A notice without types, from
    /// an older builder, leaves UIKit as before: root views lay out again. `ms` is the time spent here.
    ///
    /// With `tokens` (`LiveswapRedraw`), only those types' views are redrawn: their tokens change, and
    /// SwiftUI runs the bodies that read them again and no others; `redraw` is then `token`. `reads`
    /// counts the reads of `types`' tokens by the time the layout and the commit here finished.
    fileprivate static func refresh(types: [String]?, unchanged: [String], tokens: [String]?) -> (redraw: String, uikit: [String: [String]]?, scrolls: (restored: Int, waiting: Int), ms: Double, reads: (layout: Int, flush: Int)) {
        let t0 = Date()
        var redraw = tokens != nil ? "token" : LiveswapGraph.available ? "graph" : "fallback"
        var windows: [UIWindow] = []
        for scene in UIApplication.shared.connectedScenes.compactMap({ $0 as? UIWindowScene }) {
            windows += scene.windows.filter { !($0 is LiveswapPillView.Window) }
        }
        let held = LiveswapScroll.hold(windows)
        LiveswapTokens.reads = [:]
        var uikit: [String: [String]]?
        if let tokens {
            // Every type here is a SwiftUI view (`fullBecause`), so UIKit has nothing to bring up to date.
            for t in tokens { LiveswapTokens.token(t).change() }
        } else {
            for window in windows { refresh(window.rootViewController, &redraw) }
            if let types {
                var pass = UIKitRefresh(types: types, unchanged: unchanged)
                if !types.isEmpty { pass.run(windows) }
                uikit = pass.report
            }
        }
        // The new bodies run in this layout, which is where SwiftUI may move a scroll view; the held
        // offsets go back before the commit, so the moved frame is never shown. A held scroll view off
        // screen is laid out, and moved, when it comes back; `restore` leaves it waiting for that.
        for window in windows { window.layoutIfNeeded() }
        let afterLayout = LiveswapTokens.count(types ?? [])
        let scrolls = LiveswapScroll.restore(held)
        CATransaction.flush()
        let afterFlush = LiveswapTokens.count(types ?? [])
        return (redraw, uikit, scrolls, (Date().timeIntervalSince(t0) * 10_000).rounded() / 10,
                (afterLayout, afterFlush - afterLayout))
    }

    private static func refresh(_ vc: UIViewController?, _ redraw: inout String) {
        guard let vc else { return }
        // viewIfLoaded, not view: reading view loads one never shown, such as an unvisited tab's,
        // and a view loaded after the patch builds with the new code anyway.
        let view = vc.viewIfLoaded
        view?.setNeedsLayout()
        for child in vc.children { refresh(child, &redraw) }
        refresh(vc.presentedViewController, &redraw)
        if let host = vc as? any LiveswapRefreshable {
            if let view, !LiveswapGraph.invalidate(view) {
                redraw = "fallback"
                NSLog("liveswap: no graph found for %@ (view %@)", String(reflecting: type(of: vc)), String(reflecting: type(of: view)))
            }
            host.liveswapRefresh()
        }
    }

    fileprivate final class Poller: @unchecked Sendable {
        enum Source {
            case http(String)
            /// `LiveswapFolder`: the folder, and `LIVESWAP_LAUNCH`.
            case folder(URL, launch: String?)

            var label: String {
                switch self {
                case .http(let base): return base
                case .folder(let dir, _): return dir.path
                }
            }
        }

        let source: Source
        /// The launch id liveswap set for this process (`Liveswap.launchID`). Over HTTP it goes on each
        /// poll and report, so liveswap can tell this process from another app still polling the same port.
        let launch = Liveswap.launchID
        /// Where downloaded patches go (HTTP only).
        let dir: URL
        /// Each type's digest in the last patch this process loaded (see `changed`). Empty at launch:
        /// the process runs the installed build.
        var loaded: [String: String] = [:]
        /// The types whose views read their redraw token (`LiveswapRedraw.live`).
        var live: Set<String> = []
        /// The pill's area last reported, so the same one isn't sent again.
        private var pillAreaSent: [Int]?

        init(_ source: Source) {
            self.source = source
            dir = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0]
                .appendingPathComponent("liveswap", isDirectory: true)
            if case .http = source {
                try? FileManager.default.removeItem(at: dir)
                try? FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
            }
        }

        func run() async {
            NSLog("liveswap: polling %@", source.label)
            // weakCheck tells the extension this loader looks up a notice's weak names before
            // dlopen, so the builder can leave them unresolved.
            // tokens: this loader has liveswap_token_read, so a patch's view bodies can read a redraw token.
            // uuids: the LC_UUIDs of the app's own images, so the extension can tell whether this is
            // the baseline build its patches are diffed against.
            // pill: this loader draws liveswap's pill, from /next or, on a physical iPhone, from the
            // folder's pill.json. loupe reads it from /status to leave its own off.
            await report(["event": "baseline", "bundle": Bundle.main.bundleIdentifier ?? "", "weakCheck": true, "tokens": true,
                          "uuids": liveswapBundleUUIDs(), "pill": true, "pillStays": true])
            // Start from the server's counter, as the Android client does:
            // /next?after=0 answers the last notice at once, which would put a
            // patch published before this launch over a freshly built app.
            // The folder has no counter; its notices carry the launch id instead.
            guard case .http(let base) = source else { return await runFolder() }
            var seq = await startSeq(base)
            // pill: the seq of the last pill this loader was handed (`LiveswapPill`); 0 asks for the current one.
            var pillSeq = 0
            while true {
                let query = launch.flatMap { $0.addingPercentEncoding(withAllowedCharacters: .urlQueryAllowed) }.map { "&launch=\($0)" } ?? ""
                guard let url = URL(string: base + "/next?after=\(seq)&pill=\(pillSeq)" + query) else { return }
                var req = URLRequest(url: url)
                req.timeoutInterval = 40
                let data: Data, resp: URLResponse
                do { (data, resp) = try await URLSession.shared.data(for: req) } catch {
                    if (error as? URLError)?.code != .timedOut { NSLog("liveswap: poll failed: %@", "\(error)") }
                    try? await Task.sleep(nanoseconds: 1_000_000_000)
                    continue
                }
                let status = (resp as? HTTPURLResponse)?.statusCode ?? 0
                if status == 204 { continue }
                let notice = status == 200 ? (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] : nil
                // The pill comes first. It stays up while a patch lands: liveswap leaves its area out
                // of the screenshots it compares (pillStays). An older liveswap sends pill null with
                // a patch, so the pill is off the screen before it lands.
                let pill = notice.flatMap(LiveswapPill.read)
                if let pill {
                    pillSeq = pill.seq
                    await LiveswapPillView.show(pill.pill)
                    await reportPillArea()
                }
                guard let notice, let next = notice["seq"] as? Int else {
                    if pill != nil { continue }  // only the pill changed
                    NSLog("liveswap: unexpected /next reply %d", status)
                    try? await Task.sleep(nanoseconds: 1_000_000_000)
                    continue
                }
                seq = next
                guard let name = notice["name"] as? String else {
                    // Something other than liveswap's server can answer 200 with the
                    // same seq every time, so this waits as the paths above do.
                    NSLog("liveswap: notice %d has no name; skipping it", next)
                    try? await Task.sleep(nanoseconds: 1_000_000_000)
                    continue
                }
                await apply(name, seq: seq, notice: notice)
            }
        }

        /// `LiveswapFolder`: looks at pill.json and notice.json every 150 ms and reads each when its
        /// date or size moved, and notice.json also while its patch is still arriving.
        private func runFolder() async {
            guard case .folder(let folder, let launch) = source else { return }
            let notice = folder.appendingPathComponent("notice.json")
            let pillFile = folder.appendingPathComponent("pill.json")
            let patches = folder.appendingPathComponent("patches", isDirectory: true)
            func size(_ path: String) -> Int? {
                ((try? FileManager.default.attributesOfItem(atPath: path))?[.size] as? NSNumber)?.intValue
            }
            func stamp(_ file: URL) -> String {
                let a = try? FileManager.default.attributesOfItem(atPath: file.path)
                return "\((a?[.modificationDate] as? Date)?.timeIntervalSince1970 ?? 0) \(size(file.path) ?? -1)"
            }
            var seq = 0, seen = "", arriving = false
            var pillSeq = 0, pillSeen = ""
            while true {
                // The pill first, as over HTTP.
                let pillNow = stamp(pillFile)
                if pillNow != pillSeen {
                    pillSeen = pillNow
                    if let p = LiveswapFolder.pill(try? Data(contentsOf: pillFile), launch: launch, after: pillSeq) {
                        pillSeq = p.seq
                        await LiveswapPillView.show(p.pill)
                        await reportPillArea()
                    }
                }
                let now = stamp(notice)
                if now != seen || arriving {
                    seen = now
                    switch LiveswapFolder.check(try? Data(contentsOf: notice), launch: launch, after: seq,
                                                size: { size(patches.appendingPathComponent($0).path) }) {
                    case .wait: arriving = false
                    case .arriving: arriving = true
                    case .apply(let n):
                        arriving = false
                        seq = n["seq"] as! Int
                        await apply(n["name"] as! String, seq: seq, notice: n)
                        continue
                    }
                }
                try? await Task.sleep(nanoseconds: 150_000_000)
            }
        }

        /// The names in weak (Mach-O symbols, so each starts with one `_` that `dlsym` leaves off)
        /// that nothing loaded in the app defines. A patch linked without auto-link binds a weak
        /// reference to whatever the app has loaded, and to NULL, with no error, when nothing
        /// defines it. A list that isn't an array of such names is all missing.
        static func missing(weak: Any?) -> [String] {
            guard let weak else { return [] }
            guard let names = weak as? [String] else { return ["(weak is not a list of names)"] }
            return names.filter { name in
                guard name.hasPrefix("_") else { return true }
                return dlsym(rtldDefault, String(name.dropFirst())) == nil
            }
        }

        /// RTLD_DEFAULT from <dlfcn.h>, a cast macro Swift doesn't import: every loaded image.
        static let rtldDefault = UnsafeMutableRawPointer(bitPattern: -2)

        /// The types to refresh: those whose digest differs from the one in the last patch this
        /// process loaded. The patch holds every edit since the baseline build, and its notice's
        /// `types` names every type it extends, so refreshing all of them would build a screen
        /// edited three applies ago again, losing its scroll position and typed text. A type that
        /// went back to the baseline has no digest now and is refreshed back. A notice without
        /// digests, from an older builder, refreshes all its types.
        static func changed(types: [String]?, digests: [String: String]?,
                            loaded: [String: String]) -> (refresh: [String]?, unchanged: [String]) {
            guard let types else { return (nil, []) }
            guard let digests else { return (types, []) }
            let all = types + Set(digests.keys).union(loaded.keys).subtracting(types).sorted()
            let refresh = all.filter { digests[$0] != loaded[$0] }
            return (refresh, types.filter { !refresh.contains($0) })
        }

        // startSeq is the server's counter, retried until the server answers.
        func startSeq(_ base: String) async -> Int {
            while true {
                if let url = URL(string: base + "/seq"),
                   let (data, resp) = try? await URLSession.shared.data(from: url),
                   (resp as? HTTPURLResponse)?.statusCode == 200,
                   let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                   let seq = obj["seq"] as? Int {
                    return seq
                }
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            }
        }

        private func apply(_ name: String, seq: Int, notice: [String: Any]) async {
            let weak = notice["weak"], types = notice["types"] as? [String]
            let digests = notice["digests"] as? [String: String], tokens = notice["tokens"] as? [String]
            let untyped = notice["untyped"] as? Bool ?? false
            let started = Date()
            let missing = Self.missing(weak: weak)
            if !missing.isEmpty {
                let more = missing.count > 1 ? " and \(missing.count - 1) more" : ""
                NSLog("liveswap: %@ refused: weak symbol %@%@ not loaded", name, missing[0], more)
                await report(["event": "patch", "seq": seq, "name": name, "ok": false, "code": "missingWeak",
                              "missing": Array(missing.prefix(5)), "error": "weak symbol \(missing[0])\(more) not loaded"])
                return
            }
            let dest: URL, bytes: Int
            switch source {
            case .http(let base):
                guard let url = URL(string: base + "/patches/" + name),
                      let (data, resp) = try? await URLSession.shared.data(from: url),
                      (resp as? HTTPURLResponse)?.statusCode == 200 else {
                    await report(["event": "patch", "seq": seq, "name": name, "ok": false, "error": "download failed"])
                    return
                }
                dest = dir.appendingPathComponent(name)
                do { try data.write(to: dest) } catch {
                    await report(["event": "patch", "seq": seq, "name": name, "ok": false, "error": "write: \(error)"])
                    return
                }
                bytes = data.count
            case .folder(let folder, _):
                // liveswap wrote the patch, signed for the app's team, before the notice.
                dest = folder.appendingPathComponent("patches", isDirectory: true).appendingPathComponent(name)
                bytes = (notice["bytes"] as? Int) ?? 0
            }
            let downloadMs = Int(Date().timeIntervalSince(started) * 1000)
            let t0 = Date()
            guard dlopen(dest.path, RTLD_NOW | RTLD_GLOBAL) != nil else {
                let err = String(cString: dlerror())
                NSLog("liveswap: %@ refused: %@", name, err)
                await report(["event": "patch", "seq": seq, "name": name, "ok": false, "error": err])
                return
            }
            let loadMs = Int(Date().timeIntervalSince(t0) * 1000)
            if case .folder = source { Self.dropOtherPatches(keeping: dest) }
            let (refresh, unchanged) = Self.changed(types: types, digests: digests, loaded: loaded)
            // Only now: a patch refused above changed nothing in the app.
            loaded = digests ?? [:]
            let full = LiveswapRedraw.fullBecause(refresh: refresh, tokens: tokens, untyped: untyped, live: live)
            let refreshed = await MainActor.run {
                Liveswap.refresh(types: refresh, unchanged: unchanged, tokens: full == nil ? refresh : nil)
            }
            let (redraw, uikit, scrolls, refreshMs) = (refreshed.redraw, refreshed.uikit, refreshed.scrolls, refreshed.ms)
            live = LiveswapRedraw.live(full: full != nil, graph: redraw == "graph", tokens: tokens, live: live)
            let shownMs = Int(Date().timeIntervalSince(started) * 1000)
            NSLog("liveswap: %@ applied, %d bytes, download %dms, dlopen %dms, UIKit %@", name, bytes, downloadMs,
                  loadMs, uikit.map { "\($0)" } ?? "not refreshed")
            var fields: [String: Any] = ["event": "patch", "seq": seq, "name": name, "ok": true, "bytes": bytes,
                                         "downloadMs": downloadMs, "loadMs": loadMs, "shownMs": shownMs,
                                         "refreshMs": refreshMs, "redraw": redraw, "scrollsRestored": scrolls.restored,
                                         "scrollsWaiting": scrolls.waiting]
            if let uikit { fields["uikit"] = uikit }
            if let full { fields["fullBecause"] = full }
            fields["tokenReads"] = ["layout": refreshed.reads.layout, "flush": refreshed.reads.flush]
            if let area = await MainActor.run(body: { LiveswapPillView.area() }) {
                fields["pillRect"] = area.rect
                fields["pillScreen"] = area.screen
            }
            await report(fields)
            // Reads that came after the refresh returned: a body SwiftUI ran later than the commit above.
            if tokens != nil {
                try? await Task.sleep(nanoseconds: 500_000_000)
                let late = await MainActor.run { LiveswapTokens.count(refresh ?? []) } - refreshed.reads.layout - refreshed.reads.flush
                await report(["event": "tokenReads", "seq": seq, "late": late])
            }
        }

        /// Deletes the folder's other patches once `kept` has loaded. Each patch holds every edit since
        /// the baseline, so no older one is needed again, and loupe can't delete files in the container.
        /// A loaded image stays mapped after its file goes.
        private static func dropOtherPatches(keeping kept: URL) {
            let patches = kept.deletingLastPathComponent()
            for f in (try? FileManager.default.contentsOfDirectory(atPath: patches.path)) ?? [] where f != kept.lastPathComponent {
                try? FileManager.default.removeItem(at: patches.appendingPathComponent(f))
            }
        }

        /// Tells liveswap where the pill is when it shows or changes, so the screenshots it compares
        /// while a change lands leave that area out (pillStays).
        private func reportPillArea() async {
            guard let area = await MainActor.run(body: { LiveswapPillView.area() }), area.rect + area.screen != pillAreaSent
            else { return }
            pillAreaSent = area.rect + area.screen
            await report(["event": "pill", "rect": area.rect, "screen": area.screen])
        }

        private func report(_ fields: [String: Any]) async {
            if case .folder(let folder, let launch) = source {
                Self.append(fields, to: folder.appendingPathComponent(LiveswapFolder.reports(launch: launch)))
                return
            }
            guard case .http(let base) = source, let url = URL(string: base + "/report") else { return }
            var req = URLRequest(url: url)
            req.httpMethod = "POST"
            var fields = fields
            if let launch { fields["launch"] = launch }
            req.httpBody = try? JSONSerialization.data(withJSONObject: fields)
            _ = try? await URLSession.shared.data(for: req)
        }

        /// Appends one line. Only this task writes the file, so the lines never interleave.
        private static func append(_ fields: [String: Any], to file: URL) {
            guard let line = LiveswapFolder.line(fields) else { return }
            if !FileManager.default.fileExists(atPath: file.path) {
                FileManager.default.createFile(atPath: file.path, contents: nil)
            }
            guard let h = try? FileHandle(forWritingTo: file) else { return }
            defer { try? h.close() }
            _ = try? h.seekToEnd()
            try? h.write(contentsOf: line)
        }
    }
}

/// SwiftUI's private AttributeGraph, reached from a `_UIHostingView`. Nothing here is API: the path
/// `_base.viewGraph.viewGraph` comes from `Mirror` on iOS 27.0, and `ViewGraph` keeps its graph in a
/// field `Mirror` does not show, so it is found by scanning the object's first words for a CF object
/// whose type is `AGGraph`. Every step that misses returns false, and `refresh` falls back.
enum LiveswapGraph {
    private typealias TypeIDFn = @convention(c) () -> UInt
    private typealias GraphFn = @convention(c) (UnsafeRawPointer) -> Void

    private static let symbols: (typeID: UInt, invalidateAll: GraphFn)? = {
        let rtld = UnsafeMutableRawPointer(bitPattern: -2) // RTLD_DEFAULT
        guard let t = dlsym(rtld, "AGGraphGetTypeID"), let i = dlsym(rtld, "AGGraphInvalidateAllValues") else {
            NSLog("liveswap: AttributeGraph symbols not found; patched views redraw only through their root")
            return nil
        }
        return (unsafeBitCast(t, to: TypeIDFn.self)(), unsafeBitCast(i, to: GraphFn.self))
    }()

    static var available: Bool { symbols != nil }

    @MainActor static func invalidate(_ view: UIView) -> Bool {
        guard let symbols,
              let graph = LiveswapMirror.field(["_base", "viewGraph", "viewGraph"], of: view),
              type(of: graph) is AnyClass else { return false }
        let found = graphs(in: graph as AnyObject, typeID: symbols.typeID)
        for g in found { symbols.invalidateAll(g) }
        return !found.isEmpty
    }

    private static func graphs(in object: AnyObject, typeID: UInt) -> [UnsafeRawPointer] {
        let base = Unmanaged.passUnretained(object).toOpaque()
        var out: [UnsafeRawPointer] = []
        for offset in stride(from: 16, to: 160, by: 8) {
            let word = base.load(fromByteOffset: offset, as: UInt.self)
            guard word > 0x1_0000_0000, word & 7 == 0,
                  let p = UnsafeRawPointer(bitPattern: word), malloc_size(p) > 0 else { continue }
            // A Swift-native object has no CF type; asking it for one is an unrecognised selector.
            guard Unmanaged<AnyObject>.fromOpaque(p).takeUnretainedValue() is NSObject else { continue }
            if CFGetTypeID(Unmanaged<CFTypeRef>.fromOpaque(p).takeUnretainedValue()) == typeID { out.append(p) }
        }
        return out
    }
}

/// Brings UIKit objects of a patch's types up to date. UIKit evaluates nothing again: a screen is
/// what `loadView` and `viewDidLoad` built, with the code of that moment. So each view controller
/// whose class or a superclass is a patched type is handled by where its view is:
///
/// - On screen: the view is built again in place, through the controller's own `loadView` and
///   `viewDidLoad`. The new view takes the old one's place among its siblings, its frame and the
///   app's constraints that pinned it, and the controller disappears and appears around the swap.
/// - Loaded, inside a container that is off screen (a hidden tab): the same swap, with no
///   appearance calls.
/// - Loaded and out of the view tree (lower in a navigation stack): the view is dropped, and UIKit
///   loads it with the new code when it shows it again.
/// - In a push, pop or presentation: handled once the transition ends.
/// - Not loaded: left alone, as it loads with the new code.
/// - Answering `@objc func injected()`: that is called instead.
///
/// The controller object stays, so its properties, its place in the stack and the app's data are
/// kept; what its `viewDidLoad` makes is made again. Navigation, tab, split and page controllers
/// own their children's views and are never rebuilt, nor are hosting controllers, which SwiftUI
/// redraws by itself: a patched one is listed in `skipped`. A controller inside a rebuilt one is
/// left out: its parent's `viewDidLoad` adds it again. Views of patched classes get `injected()`
/// if they answer it, then lay out and draw again, and table and collection views whose data
/// source or delegate is patched reload.
///
/// A class is patched when its runtime name, without private contexts and generic arguments,
/// equals a name in the list: `Sample.(unknown context at $1f0).Secret` is `Sample.Secret`,
/// `Sample.Box<Swift.Int>` is `Sample.Box`. The builder qualifies names with the app
/// module, so an extension of a system class (`Sample.UIView`) matches nothing.
///
/// rebuild, pins, releaseChildren and the order of the passes are translated from Swapify's
/// Agent/UIKitRefresh.m (github.com/tornikegomareli/swapify, 5022a07e), under its licence:
///
///     MIT License
///
///     Copyright (c) 2026 Tornike Gomareli
///
///     Permission is hereby granted, free of charge, to any person obtaining a copy
///     of this software and associated documentation files (the "Software"), to deal
///     in the Software without restriction, including without limitation the rights
///     to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
///     copies of the Software, and to permit persons to whom the Software is
///     furnished to do so, subject to the following conditions:
///
///     The above copyright notice and this permission notice shall be included in all
///     copies or substantial portions of the Software.
///
///     THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
///     IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
///     FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
///     AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
///     LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
///     OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
///     SOFTWARE.
@MainActor
struct UIKitRefresh {
    private let given: [String]
    private let unchanged: [String]
    private let types: Set<String>
    /// Each listed module as a mangled name spells it: `6Sample`.
    private let modules: [String]
    private var memo: [ObjectIdentifier: Bool] = [:]
    /// Report list → class names, one per object handled.
    private var done: [String: [String]] = [:]

    init(types: [String], unchanged: [String] = []) {
        given = types
        self.unchanged = unchanged
        self.types = Set(types.map(Self.plain))
        modules = Set(self.types.compactMap { $0.split(separator: ".").first }).map { "\($0.utf8.count)\($0)" }
    }

    /// Whether `cls` can be one of the app's classes: its runtime name holds a listed module, or
    /// its code is in the app bundle (a class the app renames with `@objc(Name)`). Naming a class
    /// with `String(reflecting:)` took 113 ms for the 62 classes on a probe screen, nearly all of
    /// them UIKit's and SwiftUI's, so a class that fails this is never named.
    private func mayBeApp(_ cls: AnyClass) -> Bool {
        let objc = String(cString: class_getName(cls))
        if modules.contains(where: { objc.contains($0) }) { return true }
        guard let image = class_getImageName(cls) else { return false }
        return String(cString: image).hasPrefix(Bundle.main.bundlePath)
    }

    /// The report: `types`, the types refreshed; `unchanged`, the notice's types whose code this
    /// patch didn't change, when there are any; then each non-empty list (rebuilt, rebuiltOffscreen,
    /// unloaded, deferred, injected, skipped, redrawn, reloaded) with a name repeated N times written
    /// once as `Name ×N`.
    var report: [String: [String]] {
        var out = ["types": given]
        if !unchanged.isEmpty { out["unchanged"] = unchanged }
        for (list, names) in done {
            var order: [String] = [], count: [String: Int] = [:]
            for n in names {
                if count[n] == nil { order.append(n) }
                count[n, default: 0] += 1
            }
            out[list] = order.map { count[$0]! > 1 ? "\($0) ×\(count[$0]!)" : $0 }
        }
        return out
    }

    /// A runtime or source type name without private contexts and generic arguments.
    static func plain(_ name: String) -> String {
        var depth = 0, out = "", prev: Character = " "
        for ch in name {
            if ch == "<" { depth += 1 } else if ch == ">" && prev != "-" { depth = max(0, depth - 1) } else if depth == 0 { out.append(ch) }
            prev = ch
        }
        return out.split(separator: ".").filter { !$0.hasPrefix("(") }.joined(separator: ".")
    }

    mutating func patched(_ cls: AnyClass) -> Bool {
        let id = ObjectIdentifier(cls)
        if let hit = memo[id] { return hit }
        var hit = mayBeApp(cls) && types.contains(Self.plain(String(reflecting: cls)))
        if !hit, let sup = class_getSuperclass(cls) { hit = patched(sup) }
        memo[id] = hit
        return hit
    }

    static func name(_ object: AnyObject) -> String { plain(String(reflecting: type(of: object))) }

    private mutating func note(_ list: String, _ name: String) { done[list, default: []].append(name) }

    mutating func run(_ windows: [UIWindow]) {
        var controllers: [UIViewController] = []
        for window in windows { Self.collect(window.rootViewController, &controllers) }
        var targets: [UIViewController] = []
        for vc in controllers where patched(type(of: vc)) {
            if Self.isContainer(vc) || vc is any LiveswapRefreshable {
                note("skipped", Self.name(vc))
            } else {
                targets.append(vc)
            }
        }
        // Decided before any rebuild: rebuilding a parent detaches its children, so a check made
        // after it would find no parent and rebuild the detached child too. A parent that answers
        // injected() isn't rebuilt, so its children are refreshed on their own.
        let rebuilt = targets.filter { !Self.answersInjected($0) }
        let top = targets.filter { vc in
            var parent = vc.parent
            while let p = parent {
                if rebuilt.contains(where: { $0 === p }) { return false }
                parent = p.parent
            }
            return true
        }
        for vc in top {
            let name = Self.name(vc)
            if Self.callInjected(vc) {
                note("injected", name)
            } else if !vc.isViewLoaded {
                continue
            } else if let coordinator = vc.transitionCoordinator {
                // Mid push, pop or presentation the view is between places.
                note("deferred", name)
                coordinator.animate(alongsideTransition: nil) { _ in
                    MainActor.assumeIsolated {
                        NSLog("liveswap: %@ %@ after its transition", name, Self.settle(vc))
                    }
                }
            } else {
                note(Self.settle(vc), name)
            }
        }
        for window in windows { walk(window) }
    }

    /// Views of patched classes lay out and draw again; patched data sources reload.
    private mutating func walk(_ view: UIView) {
        if patched(type(of: view)) {
            if Self.callInjected(view) { note("injected", Self.name(view)) }
            view.setNeedsLayout()
            view.setNeedsDisplay()
            note("redrawn", Self.name(view))
        }
        let sources: [AnyObject?]
        if let table = view as? UITableView {
            sources = [table.dataSource, table.delegate]
        } else if let collection = view as? UICollectionView {
            sources = [collection.dataSource, collection.delegate]
        } else {
            sources = []
        }
        if let source = sources.compactMap({ $0 }).first(where: { patched(type(of: $0)) }) {
            (view as? UITableView)?.reloadData()
            (view as? UICollectionView)?.reloadData()
            note("reloaded", "\(Self.name(view)) of \(Self.name(source))")
        }
        for sub in view.subviews { walk(sub) }
    }

    private static func collect(_ vc: UIViewController?, _ out: inout [UIViewController]) {
        guard let vc, !out.contains(where: { $0 === vc }) else { return }
        out.append(vc)
        for child in vc.children { collect(child, &out) }
        collect(vc.presentedViewController, &out)
    }

    private static func isContainer(_ vc: UIViewController) -> Bool {
        vc is UINavigationController || vc is UITabBarController || vc is UISplitViewController
            || vc is UIPageViewController
    }

    private static func answersInjected(_ object: NSObject) -> Bool {
        object.responds(to: Selector(("injected")))
    }

    private static func callInjected(_ object: NSObject) -> Bool {
        guard answersInjected(object) else { return false }
        object.perform(Selector(("injected")))
        return true
    }

    /// Brings one loaded controller's view up to date. Returns the report list it goes in.
    private static func settle(_ vc: UIViewController) -> String {
        guard let view = vc.viewIfLoaded else { return "notLoaded" }
        if view.window != nil, rebuild(vc, appear: true) { return "rebuilt" }
        if view.superview != nil, rebuild(vc, appear: false) { return "rebuiltOffscreen" }
        releaseChildren(vc)
        vc.view = nil
        return "unloaded"
    }

    /// Builds `vc`'s view again in the old one's place. False when the old view has no superview.
    private static func rebuild(_ vc: UIViewController, appear: Bool) -> Bool {
        guard let old = vc.viewIfLoaded, let parent = old.superview else { return false }
        let index = parent.subviews.firstIndex(of: old) ?? parent.subviews.count
        // Constraints outside the view that pin it, and its own size constraints.
        var pinned: [NSLayoutConstraint] = []
        var ancestor: UIView? = parent
        while let a = ancestor {
            pinned += a.constraints.filter { pins($0, old) }
            ancestor = a.superview
        }
        pinned += old.constraints.filter { $0.secondItem == nil && pins($0, old) }
        if appear {
            vc.beginAppearanceTransition(false, animated: false)
            vc.endAppearanceTransition()
        }
        releaseChildren(vc)
        let (frame, mask, autoresizing) = (old.frame, old.autoresizingMask, old.translatesAutoresizingMaskIntoConstraints)
        let stack = parent as? UIStackView
        let arranged = stack?.arrangedSubviews.firstIndex(of: old)
        vc.view = nil
        vc.loadViewIfNeeded()
        let fresh: UIView = vc.view
        fresh.translatesAutoresizingMaskIntoConstraints = autoresizing
        fresh.autoresizingMask = mask
        fresh.frame = frame
        // A stack lays out only its arranged subviews, so the fresh view takes the old one's place
        // in that list; inserted as a plain subview, it would sit unplaced under its neighbours.
        if let stack, let arranged {
            stack.insertArrangedSubview(fresh, at: arranged)
            stack.removeArrangedSubview(old)
        } else {
            parent.insertSubview(fresh, at: min(index, parent.subviews.count))
        }
        old.removeFromSuperview()
        // Activating a constraint between items with no common ancestor raises an exception Swift
        // can't catch, so a copy whose other item is outside the fresh view's tree is left out.
        var root = fresh
        while let up = root.superview { root = up }
        for c in pinned {
            guard let first = c.firstItem === old ? fresh : c.firstItem else { continue }
            let second = c.secondItem === old ? fresh : c.secondItem
            guard inTree(first, root), second.map({ inTree($0, root) }) ?? true else { continue }
            let copy = NSLayoutConstraint(item: first, attribute: c.firstAttribute, relatedBy: c.relation,
                                          toItem: second, attribute: c.secondAttribute,
                                          multiplier: c.multiplier, constant: c.constant)
            copy.priority = c.priority
            copy.identifier = c.identifier
            copy.isActive = true
        }
        if appear { vc.beginAppearanceTransition(true, animated: false) }
        fresh.layoutIfNeeded()
        if appear { vc.endAppearanceTransition() }
        return true
    }

    /// A constraint the app made that pins `view`. UIKit makes its own for autoresizing masks,
    /// a container's layout (`UIView-Encapsulated-Layout-…`) and a stack's arranged subviews
    /// (`UISV-…`); those come back by themselves, and a copy would fight the stack's new ones.
    private static func pins(_ c: NSLayoutConstraint, _ view: UIView) -> Bool {
        guard object_getClass(c) == NSLayoutConstraint.self else { return false }
        if let id = c.identifier,
           id.hasPrefix("UIView-Encapsulated-Layout") || id.hasPrefix("_UI") || id.hasPrefix("UISV-") {
            return false
        }
        for item in [c.firstItem, c.secondItem] {
            if let guide = item as? UILayoutGuide, guide.owningView === view { return false }
        }
        return c.firstItem === view || c.secondItem === view
    }

    private static func inTree(_ item: AnyObject, _ root: UIView) -> Bool {
        let view = (item as? UIView) ?? (item as? UILayoutGuide)?.owningView
        return view?.isDescendant(of: root) ?? false
    }

    /// Child controllers whose views leave with `vc`'s view. Its `viewDidLoad` adds them again.
    private static func releaseChildren(_ vc: UIViewController) {
        guard let view = vc.viewIfLoaded else { return }
        for child in vc.children where child.viewIfLoaded?.isDescendant(of: view) == true {
            child.willMove(toParent: nil)
            child.removeFromParent()
        }
    }
}

/// Scroll views inside hosting controllers, held at their offsets across a refresh. The rule is
/// `LiveswapScrollHold.offset`. A held scroll view that is off screen during the refresh, such as an
/// unselected tab's, keeps its offset until it is shown again, and SwiftUI moves it then: it waits in
/// `waiting` until a run-loop observer finds it back in a window, before that frame is committed. If
/// it is still at its held offset then, it is nudged (`nudge`) so SwiftUI reads that offset again.
@MainActor enum LiveswapScroll {
    struct Held { weak var view: UIScrollView?; let offset: CGPoint; let content: CGSize }

    private static var waiting: [ObjectIdentifier: Held] = [:]
    private static var observer: CFRunLoopObserver?

    /// Every idle scroll view in a hosting controller's view, with its offset, and the ones still
    /// waiting from an earlier refresh, which keep the offset they had then. The view of a UIKit
    /// controller inside it is not entered: `UIKitRefresh` may rebuild that controller, which then
    /// places its own scroll views.
    static func hold(_ windows: [UIWindow]) -> [Held] {
        var held: [ObjectIdentifier: Held] = [:]
        func collect(_ view: UIView, root: UIView) {
            if view !== root, let owner = view.next as? UIViewController, !(owner is any LiveswapRefreshable) { return }
            if let scroll = view as? UIScrollView, held[ObjectIdentifier(scroll)] == nil,
               !(scroll.isTracking || scroll.isDragging || scroll.isDecelerating) {
                held[ObjectIdentifier(scroll)] = Held(view: scroll, offset: scroll.contentOffset, content: scroll.contentSize)
            }
            for sub in view.subviews { collect(sub, root: root) }
        }
        func visit(_ vc: UIViewController?) {
            guard let vc else { return }
            if vc is any LiveswapRefreshable, let view = vc.viewIfLoaded { collect(view, root: view) }
            for child in vc.children { visit(child) }
            visit(vc.presentedViewController)
        }
        for window in windows { visit(window.rootViewController) }
        let merged = LiveswapScrollHold.merge(pending: waiting.filter { $0.value.view != nil }, new: held)
        waiting = [:]
        return Array(merged.values)
    }

    /// Puts each held scroll view that is in a window back where it was, and leaves the others
    /// waiting to be shown. Returns how many moved and how many wait.
    static func restore(_ held: [Held]) -> (restored: Int, waiting: Int) {
        var moved = 0
        for h in held {
            guard let scroll = h.view else { continue }
            if scroll.window == nil {
                waiting[ObjectIdentifier(scroll)] = h
            } else if put(h, scroll, when: "in the refresh") {
                moved += 1
            }
        }
        watch()
        return (moved, waiting.count)
    }

    private static func put(_ h: Held, _ scroll: UIScrollView, when: String) -> Bool {
        let inset = scroll.adjustedContentInset
        guard let target = LiveswapScrollHold.offset(
            saved: h.offset, savedContent: h.content, current: scroll.contentOffset,
            moving: scroll.isTracking || scroll.isDragging || scroll.isDecelerating,
            contentSize: scroll.contentSize, viewSize: scroll.bounds.size,
            insets: (inset.top, inset.left, inset.bottom, inset.right)) else { return false }
        NSLog("liveswap: %@ moved to y %.1f %@; put back at %.1f",
              String(reflecting: type(of: scroll)), scroll.contentOffset.y, when, target.y)
        scroll.setContentOffset(target, animated: false)
        return true
    }

    /// Moves a scroll view that was shown again at its held offset by `LiveswapScrollHold.nudge` and
    /// straight back, so SwiftUI hears a scroll and reads the offset again. Without it, after several
    /// applies while the view was hidden, its accessibility frames stayed about 345 pt off until the
    /// user scrolled. When `put` moves the offset instead, that move is the scroll SwiftUI hears.
    private static func nudge(_ scroll: UIScrollView) {
        let inset = scroll.adjustedContentInset, at = scroll.contentOffset
        guard let d = LiveswapScrollHold.nudge(
            offset: at.y, moving: scroll.isTracking || scroll.isDragging || scroll.isDecelerating,
            contentHeight: scroll.contentSize.height, viewHeight: scroll.bounds.height,
            insetTop: inset.top, insetBottom: inset.bottom) else { return }
        scroll.setContentOffset(CGPoint(x: at.x, y: at.y + d), animated: false)
        scroll.setContentOffset(at, animated: false)
        NSLog("liveswap: %@ shown again at y %.1f; nudged %+.0f pt and back",
              String(reflecting: type(of: scroll)), at.y, d)
    }

    /// Runs `shown` before every commit while scroll views wait, and stops when none do. The order is
    /// ahead of UIKit's own before-commit work (1,999,000) and Core Animation's commit (2,000,000).
    private static func watch() {
        waiting = waiting.filter { $0.value.view != nil }
        if waiting.isEmpty, let o = observer {
            CFRunLoopObserverInvalidate(o)
            observer = nil
        } else if !waiting.isEmpty, observer == nil {
            let o = CFRunLoopObserverCreateWithHandler(nil, CFRunLoopActivity.beforeWaiting.rawValue, true, 1_998_000) { _, _ in
                MainActor.assumeIsolated { LiveswapScroll.shown() }
            }
            CFRunLoopAddObserver(CFRunLoopGetMain(), o, .commonModes)
            observer = o
        }
    }

    /// Lays out the windows of waiting scroll views that are back on screen, which is where SwiftUI
    /// moves them if the tab switch has not already, and puts them back before the commit.
    private static func shown() {
        let back = waiting.filter { $0.value.view?.window != nil }
        if !back.isEmpty {
            for window in Set(back.values.compactMap { $0.view?.window }) { window.layoutIfNeeded() }
            for (id, h) in back {
                waiting[id] = nil
                if let scroll = h.view, !put(h, scroll, when: "when shown again") { nudge(scroll) }
            }
        }
        watch()
    }
}

@MainActor protocol LiveswapRefreshable { func liveswapRefresh() }

/// A type's redraw token (`LiveswapRedraw`): a value the type's patched view bodies read, so that
/// changing it has SwiftUI run those bodies again and no others.
final class LiveswapToken: Observable {
    private let registrar = ObservationRegistrar()
    private var value = 0
    func read() { registrar.access(self, keyPath: \.value) }
    func change() { registrar.withMutation(of: self, keyPath: \.value) { value &+= 1 } }
}

@MainActor enum LiveswapTokens {
    private static var tokens: [String: LiveswapToken] = [:]
    /// Reads of each type's token since the last refresh started.
    static var reads: [String: Int] = [:]

    static func token(_ type: String) -> LiveswapToken {
        if let t = tokens[type] { return t }
        let t = LiveswapToken()
        tokens[type] = t
        return t
    }

    static func count(_ types: [String]) -> Int { types.reduce(0) { $0 + (reads[$1] ?? 0) } }
}

/// What a patched view body calls first (liveswap-thunk's token read): reads its type's token, which
/// SwiftUI records as something that body depends on.
@_silgen_name("liveswap_token_read")
public func liveswapTokenRead(_ type: UnsafePointer<CChar>) {
    guard Thread.isMainThread else { return }
    let name = String(cString: type)
    MainActor.assumeIsolated {
        LiveswapTokens.reads[name, default: 0] += 1
        LiveswapTokens.token(name).read()
    }
}

extension UIHostingController: LiveswapRefreshable {
    func liveswapRefresh() { rootView = rootView }
}

/// Reached from the constructor in entry.c, which runs before main(). Nothing starts until
/// UIApplication has finished launching, so the app's own launch is not slowed or reordered.
@_cdecl("liveswap_loader_entry")
public func liveswap_loader_entry() {
    NSLog("liveswap loader loaded, waiting for launch to finish")
    // loupe confirms the load from this file, so it is written now rather than after launch.
    if let dir = ProcessInfo.processInfo.environment["LIVESWAP_DIR"], !dir.isEmpty {
        let folder = URL(fileURLWithPath: dir, isDirectory: true)
        try? FileManager.default.createDirectory(at: folder.appendingPathComponent("patches"), withIntermediateDirectories: true)
        try? Data("\(getpid())".utf8).write(to: folder.appendingPathComponent("loaded"), options: .atomic)
    }
    NotificationCenter.default.addObserver(forName: UIApplication.didFinishLaunchingNotification,
                                           object: nil, queue: .main) { _ in
        MainActor.assumeIsolated { Liveswap.start() }
    }
}

/// The LC_UUIDs of the images this process loaded from the app's bundle: its executable, and
/// `<name>.debug.dylib` when Xcode split the Debug build (ENABLE_DEBUG_DYLIB), plus any embedded
/// frameworks. Uppercase, as `UUID.uuidString` prints them.
func liveswapBundleUUIDs() -> [String] {
    let raw = Bundle.main.bundlePath + "/"
    let resolved = URL(fileURLWithPath: Bundle.main.bundlePath).resolvingSymlinksInPath().path + "/"
    var out: [String] = []
    for i in 0..<_dyld_image_count() {
        guard let name = _dyld_get_image_name(i), let header = _dyld_get_image_header(i) else { continue }
        let path = String(cString: name)
        guard path.hasPrefix(raw) || path.hasPrefix(resolved) else { continue }
        var cmd = UnsafeRawPointer(header).advanced(by: MemoryLayout<mach_header_64>.size)
        for _ in 0..<header.pointee.ncmds {
            let lc = cmd.loadUnaligned(as: load_command.self)
            if lc.cmd == UInt32(LC_UUID) {
                out.append(UUID(uuid: cmd.loadUnaligned(as: uuid_command.self).uuid).uuidString)
                break
            }
            cmd = cmd.advanced(by: Int(lc.cmdsize))
        }
    }
    return out
}

/// Draws `LiveswapPill` over the app: "Claude is making changes…" beside a ring spinner while an
/// agent edits, a green check and "Updated in 0.3 s" when the change lands, a red "!" and "Edit
/// failed" when it doesn't.
///
/// The pill has its own window above the app's: clear and the size of the scene, with the capsule
/// centred under the status bar or the island. The window never becomes key, answers no touches
/// (`hitTest` is nil, so a tap on the pill reaches the app under it), and hides itself from
/// accessibility, so loupe's UI tree and VoiceOver see the app alone. It has no root view
/// controller, so the app keeps the status bar. `Liveswap.refresh` leaves it out of the windows it
/// redraws.
///
/// On iOS 26 and later, with Reduce Motion off, the pill splits off the Dynamic Island like a drop
/// of black ink, a Liquid Glass droplet, and goes back into it, see `emerge`. Where there is no island to line up
/// with, the droplet comes out of the top edge instead.
@MainActor enum LiveswapPillView {
    final class Window: UIWindow {
        override func hitTest(_ point: CGPoint, with event: UIEvent?) -> UIView? { nil }
        override var canBecomeKey: Bool { false }
        private var laidOut = CGSize.zero
        /// `geometry` resizes the window when its scene turns or is resized, so the capsule
        /// moves back to the top centre, and glass laid out for the old size goes.
        override func layoutSubviews() {
            super.layoutSubviews()
            if bounds.size != laidOut {
                // The first layout comes after the first emerge has staged its glass; only a later
                // size is a turn or resize.
                if laidOut != .zero { LiveswapPillView.dropGlass(self) }
                laidOut = bounds.size
            }
            LiveswapPillView.center(self)
        }
    }

    /// The pill's look, all in one place so a later design replaces it in one edit: the Lens design,
    /// the same dark capsule over light and dark apps.
    enum Look {
        static let fill = UIColor(rgb: 0x24231F)
        /// The capsule's outline: the agent's cursor colour while working (this when liveswap sends
        /// none), then the status colour.
        static let strokeWorking = UIColor(rgb: 0x33312B)
        static let strokeDone = UIColor(rgb: 0x30D158)
        static let strokeError = UIColor(rgb: 0xFF453A)
        static let strokePixels: CGFloat = 1
        static let text = UIColor(rgb: 0xF2F0EB)
        static let font = UIFont.systemFont(ofSize: 15, weight: .semibold)
        static let shadowColor = UIColor.black
        static let shadowOpacity: Float = 0.25
        static let shadowY: CGFloat = 1
        static let shadowBlur: CGFloat = 3
        static let ringTrack = UIColor(rgb: 0x33312B)
        static let ringArc = UIColor(rgb: 0x0A84FF)
        /// How much of the ring the arc covers.
        static let ringArcFraction: CGFloat = 0.28
        static let ringWidth: CGFloat = 2
        static let ringTurn: CFTimeInterval = 0.8
        static let success = UIColor(rgb: 0x30D158)
        static let failure = UIColor(rgb: 0xFF453A)
        /// The check's and the "!"'s stroke.
        static let mark = UIColor.white
        static let markWidth: CGFloat = 2
        static let icon: CGFloat = 16
        static let padX: CGFloat = 14
        static let padY: CGFloat = 8
        /// Between the icon and the text.
        static let gap: CGFloat = 8
        /// Below the status bar or the island.
        static let top: CGFloat = 6
        /// The pill never comes closer than this to the screen's sides.
        static let margin: CGFloat = 16
        /// The droplet and the stand-in over the island, black like the island so the two read as
        /// one while merged. The capsule takes over from the droplet at rest.
        static let glassTint = UIColor.black
        /// How close the droplet and the stand-in come before their glass joins. Less than the
        /// gap between the island and the resting pill (about 17 pt), so they part before it stops.
        static let glassSpacing: CGFloat = 30
        /// The droplet while it travels: a little narrower and taller than the pill's height, a drop.
        static let dropWidth: CGFloat = 0.9
        static let dropHeight: CGFloat = 1.1
    }

    /// The pill's motion, all in one place too. With Reduce Motion on, a state change is a short
    /// cross-fade instead, the width snaps, and the ring stands still.
    enum Motion {
        /// A spring in from a little lower and smaller.
        static let appear: TimeInterval = 0.28
        static let appearY: CGFloat = 8
        static let appearScale: CGFloat = 0.92
        /// An ease-in out to a little lower and smaller.
        static let disappear: TimeInterval = 0.16
        static let disappearY: CGFloat = 4
        static let disappearScale: CGFloat = 0.96
        /// The width change between states, a spring; the appear uses the same damping.
        static let morph: TimeInterval = 0.32
        static let damping: CGFloat = 0.82
        /// The old text fades out and up, then after a gap the new one fades in from below. One
        /// label, so the two never show at once.
        static let textOut: TimeInterval = 0.09
        static let textGap: TimeInterval = 0.06
        static let textIn: TimeInterval = 0.14
        static let textY: CGFloat = 3
        /// The new icon springs in with the new text, overshooting by about 8%.
        static let iconSwap: TimeInterval = 0.18
        static let iconFrom: CGFloat = 0.6
        static let iconDamping: CGFloat = 0.63
        /// The check draws on, then the capsule pops.
        static let checkDraw: CFTimeInterval = 0.2
        static let pop: CFTimeInterval = 0.24
        static let popScale: CGFloat = 1.06
        /// An error nudges the capsule up twice, with the new icon.
        static let nudge: CFTimeInterval = 0.26
        static let nudgeY: [CGFloat] = [0, -3, 0, -1.5, 0]
        static let crossFade: TimeInterval = 0.12
        /// How long a done or an error pill stays before it goes on its own, however long liveswap allows.
        static let dwellDoneMs = 1500
        static let dwellFailedMs = 3000
        /// At most one haptic this often.
        static let hapticGap: CFTimeInterval = 1
        /// Glass fades in over about this long after it is shown, so it is shown where it can't be
        /// seen (under the island, above the top edge, behind the capsule) and only moves after.
        static let warm: TimeInterval = 0.3
        /// Out of the island like a drop of ink: a small droplet pulls down out of the island's lower
        /// edge while the glass under the island draws up, so the neck between them stretches and
        /// pinches off; then the droplet spreads sideways to the pill's width.
        static let pull: TimeInterval = 0.42
        static let pullBounce: CGFloat = 0.18
        /// The spread starts before the pull has quite settled, so the two read as one motion.
        static let spreadDelay: TimeInterval = 0.28
        static let spread: TimeInterval = 0.42
        /// Low, since the droplet is still blank while it spreads and an overshoot reads as a
        /// black bar wobbling.
        static let spreadBounce: CGFloat = 0.12
        /// The capsule fades in as the droplet reaches about 90% of the pill's width (about 0.5 s
        /// with `spreadBounce` 0.12), so the text lands with the shape. Earlier, the full-width
        /// capsule shows around a narrower droplet; later, a blank bar shows before the text.
        static let emergeFadeDelay: TimeInterval = 0.46
        static let emergeFade: TimeInterval = 0.15
        static let emerge: TimeInterval = spreadDelay + spread
        /// Back in, the same steps reversed: the capsule hands over to the droplet, which narrows to
        /// a drop and rises into the island, the neck forming as it nears. The droplet holds the
        /// capsule's shape until the capsule has faded, so it never shows inside it.
        static let absorbFade: TimeInterval = 0.1
        static let narrow: TimeInterval = 0.22
        static let riseDelay: TimeInterval = absorbFade + 0.12
        static let rise: TimeInterval = 0.4
    }

    /// Where the Dynamic Island is. Apple publishes no frame for it, so this is a table per model in
    /// native pixels, phone upright, each read on that model's simulator from UIKit's own record of
    /// the sensor housing (`UIScreen._exclusionArea`). Native pixels, so the rect holds under
    /// Display Zoom too. The island only counts on a phone, upright, with the app full screen;
    /// anywhere else the droplet comes out of the top edge.
    @MainActor enum Island {
        static let pixels: [String: CGRect] = [
            // 14 Pro, 15, 15 Pro, 16: 393 x 852 pt
            "iPhone15,2": CGRect(x: 402, y: 34, width: 375, height: 110),
            "iPhone15,4": CGRect(x: 402, y: 34, width: 375, height: 110),
            "iPhone16,1": CGRect(x: 402, y: 34, width: 375, height: 110),
            "iPhone17,3": CGRect(x: 402, y: 34, width: 375, height: 110),
            // 14 Pro Max, 15 Plus, 15 Pro Max, 16 Plus: 430 x 932 pt
            "iPhone15,3": CGRect(x: 457, y: 34, width: 376, height: 110),
            "iPhone15,5": CGRect(x: 457, y: 34, width: 376, height: 110),
            "iPhone16,2": CGRect(x: 457, y: 34, width: 376, height: 110),
            "iPhone17,4": CGRect(x: 457, y: 34, width: 376, height: 110),
            // 16 Pro, 17 Pro, 17: 402 x 874 pt. Not quite centred: 415 left of it, 416 right.
            "iPhone17,1": CGRect(x: 415, y: 42, width: 375, height: 110),
            "iPhone18,1": CGRect(x: 415, y: 42, width: 375, height: 110),
            "iPhone18,3": CGRect(x: 415, y: 42, width: 375, height: 110),
            // 16 Pro Max, 17 Pro Max: 440 x 956 pt
            "iPhone17,2": CGRect(x: 472, y: 42, width: 376, height: 110),
            "iPhone18,2": CGRect(x: 472, y: 42, width: 376, height: 110),
            // Air: 420 x 912 pt
            "iPhone18,4": CGRect(x: 442, y: 60, width: 376, height: 110),
            // 18 Pro and 18 Pro Max, the smaller island: 402 x 874 and 440 x 956 pt
            "iPhone19,2": CGRect(x: 461, y: 42, width: 284, height: 110),
            "iPhone19,3": CGRect(x: 518, y: 42, width: 284, height: 110),
        ]

        /// The island in `window`'s coordinates, or nil when the pill has no island to line up with.
        static func rect(in window: UIWindow) -> CGRect? {
            guard let scene = window.windowScene,
                  scene.traitCollection.userInterfaceIdiom == .phone,
                  scene.effectiveGeometry.interfaceOrientation == .portrait,
                  window.bounds.size == scene.screen.bounds.size else { return nil }
            let screen = scene.screen
            guard let px = pixels[model] else { return exclusion(screen) }
            let s = screen.nativeScale
            return CGRect(x: px.minX / s, y: px.minY / s, width: px.width / s, height: px.height / s)
        }

        /// For a model the table doesn't have yet: UIKit's private record of the housing, when it
        /// is there and shaped like an island (below the top edge, centred, wider than tall). A
        /// notch or a punch hole isn't, so those phones get the top edge.
        private static func exclusion(_ screen: UIScreen) -> CGRect? {
            let key = "_exclusionArea"
            guard screen.responds(to: NSSelectorFromString(key)),
                  let shape = screen.value(forKey: key) as? NSObject,
                  shape.responds(to: NSSelectorFromString("rect")),
                  let r = shape.value(forKey: "rect") as? CGRect,
                  r.minY > 0, r.width > r.height, abs(r.midX - screen.bounds.midX) < 2 else { return nil }
            return r
        }

        /// The hardware model, "iPhone18,1"; the simulated one on a simulator.
        static let model: String = {
            #if targetEnvironment(simulator)
            if let m = ProcessInfo.processInfo.environment["SIMULATOR_MODEL_IDENTIFIER"] { return m }
            #endif
            var u = utsname()
            uname(&u)
            return withUnsafeBytes(of: &u.machine) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
        }()
    }

    private static var window: Window?
    /// A window without a root view controller isn't resized when its scene turns or resizes, so
    /// the pill follows the scene's geometry itself.
    private static var geometry: NSKeyValueObservation?
    private static let capsule = UIView()
    private static let clip = UIView()
    private static let label = UILabel()
    private static let ring = Ring()
    private static let badge = Badge()
    /// The glass the pill comes and goes by: a stand-in over the island and the droplet, in one
    /// container so the two merge while they touch. Shown only while the pill comes or goes.
    private static let glass = UIVisualEffectView(effect: nil)
    private static let anchor = UIVisualEffectView(effect: nil)
    private static let drop = UIVisualEffectView(effect: nil)
    /// Bumped by every emerge, reabsorb and hide, so an earlier one's end leaves a later one's glass alone.
    private static var glassRun = 0
    /// Bumped by every `show`, so a timer from an earlier pill leaves a later one alone.
    private static var generation = 0
    /// Bumped by every state change and by a hide, so the second half of an earlier change (the new
    /// text and icon) leaves a later one alone.
    private static var changes = 0
    /// What the pill shows or is changing to; nil while it is hidden or going.
    private static var shownState: LiveswapPill.State?
    private static var shownLine: String?
    private static var lastHaptic = -CFTimeInterval.infinity

    /// Shows `pill`, or hides the pill when it is nil. An older liveswap sends a nil with a patch
    /// notice: the pill goes at once, with no animation, and the frame without it is committed
    /// before this returns, so the screenshots liveswap takes after the patch never show it. A
    /// liveswap that knows pillStays leaves the pill up and leaves `area()` out of its screenshots.
    static func show(_ pill: LiveswapPill?) {
        generation += 1
        guard let pill else {
            hideNow()
            return
        }
        guard let window = window ?? make() else { return }
        let still = UIAccessibility.isReduceMotionEnabled
        let from = shownState
        let changed = from != pill.state || shownLine != pill.line
        shownState = pill.state
        shownLine = pill.line
        if from == nil {
            changes += 1
            setStroke(pill, animated: false)
            setContent(pill, still: still)
            place(window, width: width(of: pill.line))
            if #available(iOS 26, *), !still {
                emerge(window)
                land(pill.state, settled: Motion.warm + Motion.emerge)
            } else {
                appear(window, still: still)
                // A patch takes the working pill down at once, so the check usually arrives this way.
                if !still { land(pill.state, settled: Motion.appear) }
            }
        } else if changed {
            change(to: pill, still: still)
        }
        if from != pill.state {
            switch pill.state {
            case .working: break
            case .done: buzz(.success)
            case .error: buzz(.error)
            }
        }
        let shown = generation
        let ttl = switch pill.state {
        case .working: pill.ttlMs
        case .done: min(pill.ttlMs, Motion.dwellDoneMs)
        case .error: min(pill.ttlMs, Motion.dwellFailedMs)
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + .milliseconds(ttl)) {
            guard shown == generation, shownState != nil else { return }
            disappear(shown)
        }
    }

    private static func hideNow() {
        changes += 1
        shownState = nil
        shownLine = nil
        glassRun += 1
        guard let window, !window.isHidden else { return }
        for l in [capsule.layer, label.layer, ring.layer, badge.layer, badge.mark, drop.layer, anchor.layer] {
            l.removeAllAnimations()
        }
        glass.isHidden = true
        window.isHidden = true
        CATransaction.flush()
    }

    /// The pill comes out of the island like a drop of ink: a droplet the pill's height starts
    /// inside the island's lower edge, merged with the stand-in there, and pulls down to the pill's
    /// place while the stand-in draws up inside the island, so the glass between them necks and
    /// pinches off. The droplet then spreads to the pill's width and the capsule fades in over it.
    /// Without an island, the stand-in sits just above the top edge and the droplet comes out of that.
    /// The stand-in is staged at `path.tight`, inside the island, the same as `reabsorb` does. Staged
    /// at the island's full rect, its glass faded in during `Motion.warm` as a square-cornered box
    /// around the island.
    @available(iOS 26, *)
    private static func emerge(_ window: Window) {
        glassRun += 1
        let run = glassRun
        capsule.layer.removeAllAnimations()
        capsule.transform = .identity
        capsule.alpha = 0
        let from = source(in: window)
        let to = capsule.frame
        let path = inkPath(from: from, to: to)
        UIView.performWithoutAnimation { stage(window, anchor: path.tight, drop: path.seed) }
        window.isHidden = false
        DispatchQueue.main.asyncAfter(deadline: .now() + Motion.warm) {
            guard run == glassRun else { return }
            let c = glass.contentView
            UIView.animate(springDuration: Motion.pull, bounce: Motion.pullBounce) {
                drop.frame = c.convert(path.drop, from: window)
                anchor.frame = c.convert(path.tight, from: window)
            }
            UIView.animate(springDuration: Motion.spread, bounce: Motion.spreadBounce, initialSpringVelocity: 0,
                           delay: Motion.spreadDelay, options: [.beginFromCurrentState]) {
                drop.frame = c.convert(to, from: window)
            } completion: { _ in
                if run == glassRun { glass.isHidden = true }
            }
            UIView.animate(withDuration: Motion.emergeFade, delay: Motion.emergeFadeDelay, options: [.curveEaseOut]) {
                capsule.alpha = 1
            }
        }
    }

    /// The pill goes back in: the capsule hands over to the droplet in its place, which narrows to
    /// a drop and rises into the island (or the top edge), necking into the stand-in as it nears.
    @available(iOS 26, *)
    private static func reabsorb(_ window: Window, completion: @escaping (Bool) -> Void) {
        glassRun += 1
        let run = glassRun
        let from = CGRect(x: capsule.center.x - capsule.bounds.width / 2, y: capsule.center.y - capsule.bounds.height / 2,
                          width: capsule.bounds.width, height: capsule.bounds.height)
        let to = source(in: window)
        let path = inkPath(from: to, to: from)
        UIView.performWithoutAnimation { stage(window, anchor: path.tight, drop: from) }
        DispatchQueue.main.asyncAfter(deadline: .now() + Motion.warm) {
            guard run == glassRun else { return }
            let c = glass.contentView
            UIView.animate(withDuration: Motion.absorbFade, delay: 0, options: [.curveEaseIn, .beginFromCurrentState]) {
                capsule.alpha = 0
            }
            UIView.animate(springDuration: Motion.narrow, bounce: 0, initialSpringVelocity: 0,
                           delay: Motion.absorbFade, options: [.beginFromCurrentState]) {
                drop.frame = c.convert(path.drop, from: window)
            }
            UIView.animate(springDuration: Motion.rise, bounce: 0, initialSpringVelocity: 0,
                           delay: Motion.riseDelay, options: [.beginFromCurrentState]) {
                drop.frame = c.convert(path.seed, from: window)
                anchor.frame = c.convert(to, from: window)
            } completion: { finished in
                if run == glassRun { glass.isHidden = true }
                completion(finished)
            }
        }
    }

    /// The frames an ink drop passes through between `source` (the island or the top-edge
    /// stand-in) and the pill at `pill`, all in the window's coordinates: `seed`, the droplet
    /// hidden inside the source's lower edge; `tight`, the stand-in drawn up inside the source,
    /// far enough from the droplet at rest for the neck to pinch off; `drop`, the droplet at the
    /// pill's place before it spreads.
    private static func inkPath(from source: CGRect, to pill: CGRect) -> (seed: CGRect, tight: CGRect, drop: CGRect) {
        let w = pill.height * Look.dropWidth, h = pill.height * Look.dropHeight
        let seedSide = min(pill.height, source.height)
        let seed = CGRect(x: source.midX - seedSide / 2, y: source.maxY - seedSide, width: seedSide, height: seedSide)
        let tight = CGRect(x: source.midX - source.width * 0.3, y: source.minY,
                           width: source.width * 0.6, height: source.height * 0.5)
        let drop = CGRect(x: pill.midX - w / 2, y: pill.midY - h / 2, width: w, height: h)
        return (seed, tight, drop)
    }

    /// Ends a coming or going at once when the window turns or resizes mid-way, since its glass
    /// lines up with the old size: the glass goes, and the pill is left shown or gone.
    static func dropGlass(_ window: Window) {
        guard window === self.window, !glass.isHidden else { return }
        glassRun += 1
        for l in [capsule.layer, drop.layer, anchor.layer] { l.removeAllAnimations() }
        glass.isHidden = true
        if shownState != nil {
            capsule.alpha = 1
        } else {
            capsule.alpha = 0
            window.isHidden = true
        }
    }

    /// Puts the glass over the window, reaching above its top edge for a stand-in there, with the
    /// stand-in at `anchor` and the droplet at `drop`, both in the window's coordinates.
    private static func stage(_ window: Window, anchor a: CGRect, drop d: CGRect) {
        glass.frame = window.bounds.inset(by: UIEdgeInsets(top: -2 * height, left: 0, bottom: 0, right: 0))
        anchor.frame = glass.contentView.convert(a, from: window)
        drop.frame = glass.contentView.convert(d, from: window)
        glass.isHidden = false
    }

    /// What the droplet comes out of and goes back into: the island when the pill lines up with
    /// one, else a capsule just above the window's top edge, centred. Glass draws its rim and
    /// shadow up to about 10 pt past its frame, so the capsule sits 12 pt higher to keep them off screen.
    private static func source(in window: Window) -> CGRect {
        if let island = Island.rect(in: window) { return island }
        let w = 3 * height
        return CGRect(x: ((window.bounds.width - w) / 2).rounded(), y: -height - 12, width: w, height: height)
    }

    private static func appear(_ window: Window, still: Bool) {
        capsule.layer.removeAllAnimations()
        capsule.alpha = 0
        capsule.transform = still ? .identity
            : CGAffineTransform(translationX: 0, y: Motion.appearY).scaledBy(x: Motion.appearScale, y: Motion.appearScale)
        window.isHidden = false
        if still {
            UIView.animate(withDuration: Motion.crossFade) { capsule.alpha = 1 }
        } else {
            UIView.animate(withDuration: Motion.appear, delay: 0, usingSpringWithDamping: Motion.damping,
                           initialSpringVelocity: 0, options: []) {
                capsule.alpha = 1
                capsule.transform = .identity
            }
        }
    }

    private static func disappear(_ shown: Int) {
        shownState = nil
        shownLine = nil
        let done: (Bool) -> Void = { _ in if shown == generation { window?.isHidden = true } }
        if #available(iOS 26, *), !UIAccessibility.isReduceMotionEnabled, let window {
            reabsorb(window, completion: done)
        } else if UIAccessibility.isReduceMotionEnabled {
            UIView.animate(withDuration: Motion.crossFade, animations: { capsule.alpha = 0 }, completion: done)
        } else {
            UIView.animate(withDuration: Motion.disappear, delay: 0, options: [.curveEaseIn, .beginFromCurrentState],
                           animations: {
                capsule.alpha = 0
                capsule.transform = CGAffineTransform(translationX: 0, y: Motion.disappearY)
                    .scaledBy(x: Motion.disappearScale, y: Motion.disappearScale)
            }, completion: done)
        }
    }

    /// Changes a showing pill in place: the width moves to the new content's while the old text
    /// goes, then the new text and icon come in, then a done pill pops or an error nudges.
    private static func change(to pill: LiveswapPill, still: Bool) {
        changes += 1
        let change = changes
        let width = width(of: pill.line)
        setStroke(pill, animated: !still)
        if still {
            UIView.transition(with: capsule, duration: Motion.crossFade, options: [.transitionCrossDissolve]) {
                resize(width)
                setContent(pill, still: true)
            }
            return
        }
        UIView.animate(withDuration: Motion.morph, delay: 0, usingSpringWithDamping: Motion.damping,
                       initialSpringVelocity: 0, options: [.beginFromCurrentState]) { resize(width) }
        UIView.animate(withDuration: Motion.textOut, delay: 0, options: [.curveEaseIn, .beginFromCurrentState]) {
            label.alpha = 0
            label.transform = CGAffineTransform(translationX: 0, y: -Motion.textY)
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + Motion.textOut + Motion.textGap) {
            guard change == changes else { return }
            let iconChanged = (pill.state == .working) == ring.isHidden || badge.kind != kind(pill.state)
            UIView.performWithoutAnimation {
                setContent(pill, still: false)
                label.alpha = 0
                label.transform = CGAffineTransform(translationX: 0, y: Motion.textY)
            }
            UIView.animate(withDuration: Motion.textIn, delay: 0, options: [.curveEaseOut]) {
                label.alpha = 1
                label.transform = .identity
            }
            guard iconChanged else { return }
            let icon: UIView = pill.state == .working ? ring : badge
            icon.transform = CGAffineTransform(scaleX: Motion.iconFrom, y: Motion.iconFrom)
            UIView.animate(withDuration: Motion.iconSwap, delay: 0, usingSpringWithDamping: Motion.iconDamping,
                           initialSpringVelocity: 0, options: []) { icon.transform = .identity }
            land(pill.state, settled: 0)
        }
    }

    /// A done pill's check draws on and the capsule pops once both the check and the capsule's own
    /// move (`settled` from now) are over; an error nudges once the capsule has settled.
    private static func land(_ state: LiveswapPill.State, settled: TimeInterval) {
        let change = changes
        let emphasis: () -> Void
        switch state {
        case .working: return
        case .done:
            badge.drawOn()
            emphasis = { emphasise("transform.scale", [1, Motion.popScale, 1], [0, 0.4, 1], Motion.pop) }
        case .error:
            emphasis = { emphasise("transform.translation.y", Motion.nudgeY, [0, 0.25, 0.5, 0.75, 1], Motion.nudge) }
        }
        let delay = state == .done ? max(settled, Motion.checkDraw) : settled
        DispatchQueue.main.asyncAfter(deadline: .now() + delay) {
            if change == changes { emphasis() }
        }
    }

    /// A pop or a nudge: it moves the capsule's layer only, never the layout.
    private static func emphasise(_ keyPath: String, _ values: [CGFloat], _ times: [NSNumber], _ duration: CFTimeInterval) {
        let a = CAKeyframeAnimation(keyPath: keyPath)
        a.values = values
        a.keyTimes = times
        a.duration = duration
        a.timingFunction = CAMediaTimingFunction(name: .easeInEaseOut)
        capsule.layer.add(a, forKey: "emphasis")
    }

    private static func kind(_ state: LiveswapPill.State) -> Badge.Kind? {
        switch state {
        case .working: nil
        case .done: .check
        case .error: .bang
        }
    }

    /// The text and the icon, with no animation of their own.
    private static func setContent(_ pill: LiveswapPill, still: Bool) {
        label.text = pill.line
        label.alpha = 1
        label.transform = .identity
        layoutLabel()
        ring.transform = .identity
        badge.transform = .identity
        if let kind = kind(pill.state) {
            ring.stop()
            ring.isHidden = true
            badge.set(kind)
            badge.isHidden = false
        } else {
            badge.isHidden = true
            ring.isHidden = false
            if still { ring.stop() } else { ring.spin() }
        }
    }

    private static func setStroke(_ pill: LiveswapPill, animated: Bool) {
        let color = switch pill.state {
        case .working: pill.accent.map { UIColor(rgb: $0) } ?? Look.strokeWorking
        case .done: Look.strokeDone
        case .error: Look.strokeError
        }
        let to = color.cgColor
        if animated, let from = capsule.layer.presentation()?.borderColor ?? capsule.layer.borderColor {
            let a = CABasicAnimation(keyPath: "borderColor")
            a.fromValue = from
            a.toValue = to
            a.duration = Motion.morph
            capsule.layer.add(a, forKey: "stroke")
        }
        capsule.layer.borderColor = to
    }

    /// A UINotificationFeedbackGenerator haptic, at most one a second. A simulator has none.
    private static func buzz(_ type: UINotificationFeedbackGenerator.FeedbackType) {
        #if !targetEnvironment(simulator)
        let now = CACurrentMediaTime()
        guard now - lastHaptic >= Motion.hapticGap else { return }
        lastHaptic = now
        UINotificationFeedbackGenerator().notificationOccurred(type)
        #endif
    }

    private static func scene() -> UIWindowScene? {
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        return scenes.first { $0.activationState == .foregroundActive } ?? scenes.first
    }

    private static func make() -> Window? {
        guard let scene = scene() else { return nil }
        let window = Window(windowScene: scene)
        window.windowLevel = .statusBar
        window.isUserInteractionEnabled = false
        window.accessibilityElementsHidden = true
        window.backgroundColor = .clear

        capsule.backgroundColor = Look.fill
        capsule.layer.borderWidth = Look.strokePixels / scene.traitCollection.displayScale
        capsule.layer.shadowColor = Look.shadowColor.cgColor
        capsule.layer.shadowOpacity = Look.shadowOpacity
        capsule.layer.shadowOffset = CGSize(width: 0, height: Look.shadowY)
        capsule.layer.shadowRadius = Look.shadowBlur / 2
        // The capsule's content is clipped to it, so text never spills past the edge while the width
        // moves; the capsule itself isn't, or the clip would cut its shadow off.
        clip.clipsToBounds = true
        label.font = Look.font
        label.textColor = Look.text
        label.lineBreakMode = .byTruncatingTail
        label.contentMode = .left
        if #available(iOS 26, *) {
            let container = UIGlassContainerEffect()
            container.spacing = Look.glassSpacing
            glass.effect = container
            for v in [anchor, drop] {
                let effect = UIGlassEffect(style: .regular)
                effect.tintColor = Look.glassTint
                v.effect = effect
                v.cornerConfiguration = .capsule()
                glass.contentView.addSubview(v)
            }
            glass.isHidden = true
            window.addSubview(glass)
        }
        window.addSubview(capsule)
        capsule.addSubview(clip)
        for v in [ring, badge, label] as [UIView] { clip.addSubview(v) }
        window.isHidden = true
        LiveswapPillView.window = window
        geometry = scene.observe(\.effectiveGeometry) { scene, _ in
            DispatchQueue.main.async {
                guard let window = LiveswapPillView.window, window.windowScene === scene else { return }
                window.frame = scene.coordinateSpace.bounds
            }
        }
        return window
    }

    /// Everything the pill can cover while it is up, in the screen's pixels, portrait: from the top
    /// edge down past the resting capsule's shadow, and across the capsule and the island the droplet
    /// comes out of, with room for the droplet's spring. `screen` is the screen's size in the same
    /// pixels, so liveswap can scale the rect to its screenshot. Nil while the pill is hidden.
    static func area() -> (rect: [Int], screen: [Int])? {
        guard let window, !window.isHidden, shownState != nil, let screen = window.windowScene?.screen else { return nil }
        // The capsule's resting frame: its transform is mid-animation now and then.
        let c = CGRect(x: capsule.center.x - capsule.bounds.width / 2, y: capsule.center.y - capsule.bounds.height / 2,
                       width: capsule.bounds.width, height: capsule.bounds.height)
        let s = source(in: window)
        let slack: CGFloat = 12  // glass draws its rim and shadow up to about 10 pt past its frame
        let left = min(c.minX, s.minX) - slack, right = max(c.maxX, s.maxX) + slack
        let bottom = c.maxY + Look.shadowY + Look.shadowBlur + slack
        let r = window.convert(CGRect(x: left, y: 0, width: right - left, height: bottom),
                               to: screen.fixedCoordinateSpace)
        let fixed = screen.fixedCoordinateSpace.bounds
        let scale = screen.nativeBounds.width / fixed.width
        let px = r.intersection(fixed)
        guard !px.isNull else { return nil }
        let rect = [Int((px.minX * scale).rounded(.down)), Int((px.minY * scale).rounded(.down)),
                    Int((px.width * scale).rounded(.up)), Int((px.height * scale).rounded(.up))]
        return (rect, [Int(screen.nativeBounds.width), Int(screen.nativeBounds.height)])
    }

    /// The capsule's height: the text's line or the icon, whichever is taller, and the padding.
    static var height: CGFloat { ceil(max(Look.font.lineHeight, Look.icon)) + 2 * Look.padY }

    /// The capsule's width for `line`, up to the screen's width less the margins.
    private static func width(of line: String) -> CGFloat {
        let screen = window?.windowScene?.coordinateSpace.bounds.width ?? 390
        let text = (line as NSString).size(withAttributes: [.font: Look.font]).width
        return min(ceil(2 * Look.padX + Look.icon + Look.gap + text), screen - 2 * Look.margin)
    }

    /// Sizes the window to the scene and puts the capsule, `width` wide, at the top centre.
    private static func place(_ window: Window, width: CGFloat) {
        guard let scene = window.windowScene else { return }
        window.frame = scene.coordinateSpace.bounds
        capsule.bounds = CGRect(x: 0, y: 0, width: width, height: height)
        resize(width)
        center(window)
    }

    /// Centres the capsule just under the status bar or the island.
    static func center(_ window: Window) {
        guard window === self.window, let scene = window.windowScene else { return }
        let top = scene.windows.first { $0 !== window && !$0.isHidden }?.safeAreaInsets.top ?? 20
        capsule.center = CGPoint(x: (window.bounds.width / 2).rounded(), y: top + Look.top + height / 2)
    }

    /// Sets the capsule's width, keeping its centre, and lays its frame and icon out for it. The
    /// label is laid out on its own, when its text changes, so a moving width never stretches it.
    private static func resize(_ width: CGFloat) {
        capsule.bounds.size.width = width
        let b = capsule.bounds
        capsule.layer.cornerRadius = b.height / 2
        clip.frame = b
        clip.layer.cornerRadius = b.height / 2
        let icon = CGRect(x: Look.padX, y: (b.height - Look.icon) / 2, width: Look.icon, height: Look.icon)
        ring.bounds = CGRect(origin: .zero, size: icon.size)
        ring.center = CGPoint(x: icon.midX, y: icon.midY)
        badge.bounds = ring.bounds
        badge.center = ring.center
    }

    private static func layoutLabel() {
        let x = Look.padX + Look.icon + Look.gap
        let width = max(0, width(of: label.text ?? "") - x - Look.padX)
        label.bounds = CGRect(x: 0, y: 0, width: width, height: height)
        label.center = CGPoint(x: x + width / 2, y: height / 2)
    }

    /// The working pill's spinner: a track ring with a short arc going round it.
    final class Ring: UIView {
        private let track = CAShapeLayer()
        private let arc = CAShapeLayer()

        override init(frame: CGRect) {
            super.init(frame: frame)
            for (l, c) in [(track, Look.ringTrack), (arc, Look.ringArc)] {
                l.fillColor = nil
                l.strokeColor = c.cgColor
                l.lineWidth = Look.ringWidth
                l.lineCap = .round
                layer.addSublayer(l)
            }
            arc.strokeEnd = Look.ringArcFraction
        }
        required init?(coder: NSCoder) { nil }

        override func layoutSubviews() {
            super.layoutSubviews()
            let path = UIBezierPath(ovalIn: bounds.insetBy(dx: Look.ringWidth / 2, dy: Look.ringWidth / 2)).cgPath
            for l in [track, arc] { l.frame = bounds; l.path = path }
        }

        func spin() {
            guard arc.animation(forKey: "spin") == nil else { return }
            let a = CABasicAnimation(keyPath: "transform.rotation.z")
            a.fromValue = 0
            a.toValue = 2 * CGFloat.pi
            a.duration = Look.ringTurn
            a.repeatCount = .infinity
            arc.add(a, forKey: "spin")
        }

        func stop() { arc.removeAnimation(forKey: "spin") }
    }

    /// The done or error pill's icon: a filled circle with a white check or "!".
    final class Badge: UIView {
        enum Kind { case check, bang }
        private let disc = CAShapeLayer()
        let mark = CAShapeLayer()
        private(set) var kind: Kind?

        override init(frame: CGRect) {
            super.init(frame: frame)
            mark.fillColor = nil
            mark.strokeColor = Look.mark.cgColor
            mark.lineWidth = Look.markWidth
            mark.lineCap = .round
            mark.lineJoin = .round
            layer.addSublayer(disc)
            layer.addSublayer(mark)
        }
        required init?(coder: NSCoder) { nil }

        /// Draws the mark on from nothing.
        func drawOn() {
            let a = CABasicAnimation(keyPath: "strokeEnd")
            a.fromValue = 0
            a.toValue = 1
            a.duration = Motion.checkDraw
            a.timingFunction = CAMediaTimingFunction(name: .easeOut)
            mark.add(a, forKey: "draw")
        }

        func set(_ kind: Kind) {
            self.kind = kind
            disc.fillColor = (kind == .check ? Look.success : Look.failure).cgColor
            setNeedsLayout()
        }

        override func layoutSubviews() {
            super.layoutSubviews()
            disc.frame = bounds
            mark.frame = bounds
            disc.path = UIBezierPath(ovalIn: bounds).cgPath
            // Drawn on a 16-point grid, scaled to the icon.
            let s = bounds.width / 16
            let p = UIBezierPath()
            switch kind ?? .check {
            case .check:
                p.move(to: CGPoint(x: 4.6 * s, y: 8.3 * s))
                p.addLine(to: CGPoint(x: 7 * s, y: 10.6 * s))
                p.addLine(to: CGPoint(x: 11.4 * s, y: 5.6 * s))
            case .bang:
                p.move(to: CGPoint(x: 8 * s, y: 4.4 * s))
                p.addLine(to: CGPoint(x: 8 * s, y: 8.8 * s))
                p.move(to: CGPoint(x: 8 * s, y: 11.5 * s))
                p.addLine(to: CGPoint(x: 8 * s, y: 11.6 * s))
            }
            mark.path = p.cgPath
        }
    }
}

private extension UIColor {
    convenience init(rgb: UInt32) {
        self.init(red: CGFloat((rgb >> 16) & 0xFF) / 255, green: CGFloat((rgb >> 8) & 0xFF) / 255,
                  blue: CGFloat(rgb & 0xFF) / 255, alpha: 1)
    }
}
