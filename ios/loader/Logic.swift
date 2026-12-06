// The loader's logic that needs neither UIKit nor a simulator. It is a file of its own so that
// ios/builder/loader_test.py can compile it for the Mac and test it; build.sh compiles it into
// liveswap_loader.dylib with Liveswap.swift.

import Foundation
import CoreGraphics

/// This process's launch id, which liveswap compares with the launch it last answered.
enum LiveswapLaunchID {
    /// `LIVESWAP_LAUNCH` in the launch environment (a local simulator or an iPhone), then
    /// `LiveswapLaunch` in UserDefaults, which the launch argument `-LiveswapLaunch <id>` sets (a
    /// Revyl simulator, whose launch takes arguments but no environment). Empty counts as unset.
    static func pick(env: String?, defaults: String?) -> String? {
        if let env, !env.isEmpty { return env }
        if let defaults, !defaults.isEmpty { return defaults }
        return nil
    }
}

/// Stored properties read through `Mirror`, a superclass's included.
enum LiveswapMirror {
    /// The value of the stored property `name` in `subject`'s class, or else in the nearest
    /// superclass that has one. `Mirror.descendant` looks only at the most derived class's own
    /// properties, so it does not find `_base` on a subclass of `_UIHostingView`, such as the
    /// hosting view of a `NavigationStack`'s root.
    static func field(_ name: String, of subject: Any) -> Any? {
        var mirror: Mirror? = Mirror(reflecting: subject)
        while let m = mirror {
            if let child = m.children.first(where: { $0.label == name }) { return child.value }
            mirror = m.superclassMirror
        }
        return nil
    }

    /// `field` along a path of names, such as `_base`, `viewGraph`, `viewGraph`.
    static func field(_ path: [String], of subject: Any) -> Any? {
        var value = subject
        for name in path {
            guard let next = field(name, of: value) else { return nil }
            value = next
        }
        return value
    }
}

/// Where a scroll view goes back to after a refresh. A full invalidation can make SwiftUI move a
/// scrolled `ScrollView` by itself: on a test dashboard the first invalidation past a certain depth
/// set the offset 349 pt back, though no content moved, and a system appearance change did the same
/// without liveswap. So the loader notes each idle scroll view's offset and content size before the
/// refresh and puts the offset back after the layout that follows, unless the move is one SwiftUI
/// makes on purpose: a bottom-anchored list that grew by a row moves down by that row.
enum LiveswapScrollHold {
    /// The offset to set on a scroll view that had offset `saved` and content size `savedContent`
    /// before the refresh and has `current` and `contentSize` after it, or nil to leave it alone:
    /// it is being moved by a finger or its momentum (`moving`), it is already where it was, or it
    /// moved by exactly as much as its content grew or shrank, which keeps its distance to the
    /// content's bottom edge. `saved` is clamped to the range the new content allows, so a scroll
    /// view whose content got shorter ends at its bottom edge.
    static func offset(saved: CGPoint, savedContent: CGSize, current: CGPoint, moving: Bool, contentSize: CGSize,
                       viewSize: CGSize, insets: (top: CGFloat, left: CGFloat, bottom: CGFloat, right: CGFloat)) -> CGPoint? {
        guard !moving else { return nil }
        let followsContent = abs((current.x - saved.x) - (contentSize.width - savedContent.width)) < 0.5
            && abs((current.y - saved.y) - (contentSize.height - savedContent.height)) < 0.5
        if followsContent, current != saved { return nil }
        func clamp(_ v: CGFloat, _ low: CGFloat, _ high: CGFloat) -> CGFloat { min(max(v, low), max(low, high)) }
        let target = CGPoint(x: clamp(saved.x, -insets.left, contentSize.width - viewSize.width + insets.right),
                             y: clamp(saved.y, -insets.top, contentSize.height - viewSize.height + insets.bottom))
        if abs(target.x - current.x) < 0.5, abs(target.y - current.y) < 0.5 { return nil }
        return target
    }

    /// The holds for a refresh, given the ones still waiting from earlier refreshes (`pending`: scroll
    /// views that were off screen, such as an unselected tab's) and the ones this refresh took (`new`).
    /// A waiting hold keeps its first offset: by now SwiftUI may have moved that scroll view, and the
    /// new hold would keep it at the moved offset.
    static func merge<Key: Hashable, Value>(pending: [Key: Value], new: [Key: Value]) -> [Key: Value] {
        pending.merging(new) { first, _ in first }
    }

    /// How far to move a scroll view, and straight back, when it is shown again at the offset it was
    /// held at, or nil to leave it alone. After applies made while it was hidden, SwiftUI's own record
    /// of the offset can be stale although UIKit's offset and the drawn content are right; only a
    /// scroll event brings it back, and until then the accessibility frames, and taps aimed by them,
    /// are off by the stale amount. The move goes 1 pt toward the inside of the range `offset` may
    /// take: down from the top, where moving up would pull a refresh control, and up from the bottom,
    /// where moving down would overshoot. A scroll view under a finger or its momentum is left alone,
    /// and so is one whose content does not scroll.
    static func nudge(offset: CGFloat, moving: Bool, contentHeight: CGFloat, viewHeight: CGFloat,
                      insetTop: CGFloat, insetBottom: CGFloat) -> CGFloat? {
        guard !moving else { return nil }
        let low = -insetTop, high = contentHeight - viewHeight + insetBottom
        if offset + 1 <= high { return 1 }
        if offset - 1 >= low { return -1 }
        return nil
    }
}

/// How a patch's views are redrawn. The builder can put a read of a per-type token at the top of a
/// view's replacement `body` (`liveswap_token_read`); the notice's `tokens` names the types whose
/// edits that `body` alone shows. When every changed type is one of them, the loader changes those
/// tokens and SwiftUI runs only their views' bodies again. Otherwise every value in every hosting
/// view's graph is marked out of date, as before (`full`).
enum LiveswapRedraw {
    /// Why this patch needs the full refresh, or nil for the token path. `refresh` is the types whose
    /// code changed (`Poller.changed`), `tokens` and `untyped` come from the notice (`untyped`: code
    /// outside any type changed), and `live` is the types whose views have read their token since a
    /// full refresh (`live(...)`). Nothing changed (`refresh` empty) also goes full, so a patch is
    /// never shown by nothing.
    static func fullBecause(refresh: [String]?, tokens: [String]?, untyped: Bool, live: Set<String>) -> String? {
        guard let refresh else { return "the notice names no types" }
        guard let tokens else { return "the notice has no tokens" }
        if untyped { return "code outside a type changed" }
        if refresh.isEmpty { return "no type's code changed" }
        let have = Set(tokens)
        if let t = refresh.first(where: { !have.contains($0) }) { return "\(t) has no token" }
        if let t = refresh.first(where: { !live.contains($0) }) { return "\(t) has not read its token yet" }
        return nil
    }

    /// The types whose views read their token after a refresh. A view only reads it once its body
    /// has run with the patch that put the read there, so a type joins after a full refresh that
    /// reached every hosting view (`graph`); a full refresh that fell back to the root views
    /// (`fallback`) adds none. A type leaves when a patch no longer lists it.
    static func live(full: Bool, graph: Bool, tokens: [String]?, live: Set<String>) -> Set<String> {
        let have = Set(tokens ?? [])
        return full && graph ? have : live.intersection(have)
    }
}

/// The folder transport, for an app liveswap cannot reach over HTTP (a physical iPhone). liveswap
/// writes into `LIVESWAP_DIR` in the app's container through loupe, and the loader polls it:
///
/// - `patches/<name>`: a patch dylib, written first.
/// - `notice.json`: the notice `/next` would answer, written last, with `bytes`, the patch's size,
///   and `launch`, the `LIVESWAP_LAUNCH` this process was started with.
/// - `pill.json`: the pill a /next reply would carry, as `pill` and `pillSeq`, with `launch`.
///   liveswap writes it whenever `pillSeq` moves, and first when a transaction starts.
/// - `reports-<launch>.jsonl`: the loader's reports, one JSON object per line, appended. liveswap
///   reads it from the offset it reached last time and keeps whole lines only.
/// - `loaded`: the loader's pid, written as soon as it is loaded, for loupe to confirm.
///
/// Files outlive the process and loupe deletes nothing, so a notice from an earlier launch is still
/// there when the app starts: the launch id, not a server counter, is what keeps it out.
enum LiveswapFolder {
    enum Verdict {
        /// Nothing to apply: no file, a file being written, a notice from another launch, or one
        /// already applied.
        case wait
        /// A notice for this launch whose patch has not all arrived: look again even if the notice
        /// file does not change.
        case arriving
        case apply([String: Any])
    }

    /// What to do with notice.json's contents `data` after applying `seq`. `size` gives a patch
    /// file's size, or nil when it is missing. `launch` nil (the env var unset, as when started by
    /// hand) accepts any launch.
    static func check(_ data: Data?, launch: String?, after seq: Int, size: (String) -> Int?) -> Verdict {
        guard let data, let notice = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              let next = notice["seq"] as? Int, next > seq,
              let name = notice["name"] as? String, safe(name) else { return .wait }
        if let launch, notice["launch"] as? String != launch { return .wait }
        guard let have = size(name) else { return .arriving }
        if let bytes = notice["bytes"] as? Int, have != bytes { return .arriving }
        return .apply(notice)
    }

    /// What pill.json's contents `data` say to show, or nil to leave the pill as it is: no file, a
    /// file being written, a pill from another launch, or one no newer than `seq`, the pillSeq
    /// shown last. A pill's ttlMs counts from when liveswap wrote the file, so it ends up to one
    /// write's time later on the phone.
    static func pill(_ data: Data?, launch: String?, after seq: Int) -> (seq: Int, pill: LiveswapPill?)? {
        guard let data, let file = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return nil }
        if let launch, file["launch"] as? String != launch { return nil }
        guard let read = LiveswapPill.read(file), read.seq > seq else { return nil }
        return read
    }

    /// A patch name is a file in `patches/`, never a path out of it.
    static func safe(_ name: String) -> Bool {
        !name.isEmpty && !name.contains("/") && name != "." && name != ".."
    }

    /// The reports file for a launch.
    static func reports(launch: String?) -> String {
        guard let launch, safe(launch) else { return "reports.jsonl" }
        return "reports-\(launch).jsonl"
    }

    /// One report as a line of the reports file.
    static func line(_ fields: [String: Any]) -> Data? {
        guard var data = try? JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys]) else { return nil }
        data.append(0x0A)
        return data
    }
}

/// The pill liveswap shows over the app while an agent edits it. A loader asks for it with `pill=`
/// on /next, and every reply then carries `pill` (an object, or null for none) and `pillSeq`.
struct LiveswapPill: Sendable, Equatable {
    enum State: String, Sendable { case working, done, error }

    let state: State
    let text: String
    /// What an error pill adds after its text: "buildFailed". liveswap puts a done pill's time in its
    /// text ("Updated in 0.3 s"); one from before that sent it here.
    let detail: String?
    /// How long the pill may stay up. Past it, the pill goes even if no reply clears it.
    let ttlMs: Int
    /// The agent's cursor colour in loupe's viewer as 0xRRGGBB, for the working outline.
    var accent: UInt32? = nil

    /// Reads a /next reply. nil: the reply says nothing about the pill (a liveswap from before it).
    /// Otherwise the pill's seq, to send back as `pill=`, and the pill to show, nil for none.
    static func read(_ reply: [String: Any]) -> (seq: Int, pill: LiveswapPill?)? {
        guard let seq = reply["pillSeq"] as? Int else { return nil }
        guard let p = reply["pill"] as? [String: Any],
              let state = (p["state"] as? String).flatMap(State.init(rawValue:)),
              let text = p["text"] as? String, !text.isEmpty,
              let ttl = p["ttlMs"] as? Int, ttl > 0 else { return (seq, nil) }
        let detail = (p["detail"] as? String).flatMap { $0.isEmpty ? nil : $0 }
        return (seq, LiveswapPill(state: state, text: text, detail: detail, ttlMs: ttl,
                                  accent: (p["accent"] as? String).flatMap(rgb)))
    }

    /// "#RRGGBB" as 0xRRGGBB, or nil for anything else.
    static func rgb(_ s: String) -> UInt32? {
        guard s.count == 7, s.first == "#" else { return nil }
        return UInt32(s.dropFirst(), radix: 16)
    }

    /// The line the pill shows: an error's text and code ("Edit failed · buildFailed"), a done
    /// pill's detail if it has one, else the text.
    var line: String {
        switch state {
        case .working: return text
        case .done: return detail ?? text
        case .error: return detail.map { "\(text) · \($0)" } ?? text
        }
    }
}
