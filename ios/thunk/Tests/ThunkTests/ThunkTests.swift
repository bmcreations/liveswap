import Testing
@testable import Thunk

let base = """
import SwiftUI
import MyApp

struct Screen: View {
    let headline: String
    @State private var status = "idle"

    init(headline: String = "Update") {
        self.headline = headline
    }

    private var subtitle: String { "sub" }

    var label: String {
        get { "a" }
        set { _ = newValue }
    }

    var body: some View {
        Text(headline)
    }

    @MainActor
    private func load() async -> String { "loaded" }

    struct Footer: View {
        var body: some View { Text("footer") }
    }
}

fileprivate struct Badge<T> {
    func describe() -> String { "v1" }
}

#Preview { Screen() }
"""

func thunk(_ current: String) throws(Refusal) -> String? {
    switch try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: base, current: current) {
    case .unchanged: nil
    case .patch(let s, _, _, _): s
    }
}

@Test func unchangedFileHasNoPatch() throws {
    #expect(try thunk(base) == nil)
}

@Test func previewEditsAreIgnored() throws {
    #expect(try thunk(base.replacingOccurrences(of: "#Preview { Screen() }", with: "#Preview { Screen(headline: \"x\") }")) == nil)
}

@Test func bodyEditBecomesReplacement() throws {
    let p = try #require(try thunk(base.replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")")))
    #expect(p.contains("@_private(sourceFile: \"Screen.swift\") import MyApp"))
    #expect(p.contains("import SwiftUI"))
    #expect(p.contains("extension Screen {"))
    #expect(p.contains("@_dynamicReplacement(for: body) var __hs_body: some View {"))
    #expect(p.contains("#sourceLocation(file: \"App/Screen.swift\", line: 19)"))
    #expect(!p.contains("subtitle"), "only changed members are emitted")
}

@Test func eachKindOfMember() throws {
    var s = base
    s = s.replacingOccurrences(of: "{ \"sub\" }", with: "{ \"sub2\" }")
    s = s.replacingOccurrences(of: "get { \"a\" }", with: "get { \"b\" }")
    s = s.replacingOccurrences(of: "{ \"loaded\" }", with: "{ \"loaded2\" }")
    s = s.replacingOccurrences(of: "Text(\"footer\")", with: "Text(\"footer2\")")
    s = s.replacingOccurrences(of: "{ \"v1\" }", with: "{ \"v2\" }")
    let p = try #require(try thunk(s))
    #expect(p.contains("@_dynamicReplacement(for: subtitle) private var __hs_subtitle: String"))
    #expect(p.contains("@_dynamicReplacement(for: label) var __hs_label: String"))
    #expect(p.contains("@_dynamicReplacement(for: load()) @MainActor\n    private func __hs_load() async -> String"))
    #expect(p.contains("extension Screen.Footer {"))
    #expect(p.contains("extension Badge {"))
    #expect(p.contains("@_dynamicReplacement(for: describe()) func __hs_describe()"))
}

@Test func newHelperIsAddedUnrenamed() throws {
    let s = base.replacingOccurrences(of: "Text(headline)", with: "Text(helper())")
        .replacingOccurrences(of: "    struct Footer", with: "    func helper() -> String { \"h\" }\n\n    struct Footer")
    let p = try #require(try thunk(s))
    #expect(p.contains("\nfunc helper() -> String { \"h\" }\n"))
    #expect(!p.contains("__hs_helper"))
}

@Test func overrideAndObjcAreDropped() throws {
    let b = "class C: NSObject {\n    @objc override func f() { a() }\n}\n"
    let r = try makeThunk(module: "M", path: "C.swift", baseline: b, current: b.replacingOccurrences(of: "a()", with: "b()"))
    guard case .patch(let p, _, _, _) = r else { Issue.record("no patch"); return }
    #expect(p.contains("\n@_dynamicReplacement(for: f()) func __hs_f() { b() }\n"))
    #expect(!p.contains("override"))
    #expect(!p.contains("@objc"))
}

@Test func lineNumbersSurviveDroppedAttributes() throws {
    let b = "class C {\n    @objc\n    override\n    func f() {\n        a()\n    }\n}\n"
    let r = try makeThunk(module: "M", path: "C.swift", baseline: b, current: b.replacingOccurrences(of: "a()", with: "b()"))
    guard case .patch(let p, _, _, _) = r else { Issue.record("no patch"); return }
    let lines = p.split(separator: "\n", omittingEmptySubsequences: false)
    let loc = try #require(lines.firstIndex { $0.hasPrefix("#sourceLocation(file") })
    let call = try #require(lines.firstIndex { $0.contains("b()") })
    // #sourceLocation names line 2 (the @objc line); the call is on line 5 of the original.
    #expect(call - loc - 1 == 5 - 2)
}

@Test(arguments: [
    ("stored property", "@State private var status = \"idle\"", "@State private var status = \"busy\""),
    ("new stored property", "    let headline: String\n", "    let headline: String\n    var extra = 0\n"),
    ("signature", "private func load() async -> String", "private func load(x: Int = 0) async -> String"),
    ("new type", "#Preview", "struct New {}\n\n#Preview"),
    ("import", "import SwiftUI", "import SwiftUI\nimport Combine"),
    ("conformance", "struct Screen: View {", "struct Screen: View, Equatable {"),
    ("attribute", "    @MainActor\n", "    @MainActor @discardableResult\n"),
])
func structuralEditsAreRefused(_ c: (String, String, String)) throws {
    #expect(throws: Refusal.self, "\(c.0)") { try thunk(base.replacingOccurrences(of: c.1, with: c.2)) }
}

@Test func removedMemberIsRefused() throws {
    let s = base.replacingOccurrences(of: "    private var subtitle: String { \"sub\" }\n", with: "")
    #expect(throws: Refusal.self) { try thunk(s) }
}

@Test func initEditsAreRefused() throws {
    do {
        _ = try thunk(base.replacingOccurrences(of: "self.headline = headline", with: "self.headline = headline + \"?\""))
        Issue.record("expected a refusal")
    } catch {
        #expect(error.line == 8)
        #expect(error.reason.contains("initializer"))
    }
}

@Test func refusalNamesTheLine() throws {
    do {
        _ = try thunk(base.replacingOccurrences(of: "@State private var status = \"idle\"", with: "@State private var status = \"busy\""))
        Issue.record("expected a refusal")
    } catch {
        #expect(error.line == 6)
    }
}

@Test func ifConfigMembersKeepTheirCondition() throws {
    let b = "struct S {\n    #if DEBUG\n    func f() { a() }\n    #endif\n}\n"
    let r = try makeThunk(module: "M", path: "S.swift", baseline: b, current: b.replacingOccurrences(of: "a()", with: "b()"))
    guard case .patch(let p, _, _, _) = r else { Issue.record("no patch"); return }
    #expect(p.contains("#if DEBUG\nextension S {"))
    #expect(p.contains("}\n#endif"))
}

@Test func elseBranchEditsAreRefused() throws {
    let b = "struct S {\n    #if DEBUG\n    func f() { a() }\n    #else\n    func f() { c() }\n    #endif\n}\n"
    #expect(throws: Refusal.self) {
        try makeThunk(module: "M", path: "S.swift", baseline: b, current: b.replacingOccurrences(of: "c()", with: "d()"))
    }
}

@Test func whitespaceOnlyEditIsUnchanged() throws {
    #expect(try thunk(base.replacingOccurrences(of: "struct Screen: View {", with: "struct Screen: View  {")) == nil)
}

@Test func newOverrideIsRefused() throws {
    let b = "class C: B {\n    func g() {}\n}\n"
    #expect(throws: Refusal.self) {
        try makeThunk(module: "M", path: "C.swift", baseline: b, current: b.replacingOccurrences(of: "    func g() {}", with: "    func g() {}\n    override func f() {}"))
    }
}

@Test func reorderedMembersNeedNoPatch() throws {
    let b = "struct S {\n    func f() { a() }\n    func g() { b() }\n}\n"
    let c = "struct S {\n    func g() { b() }\n    func f() { a() }\n}\n"
    #expect(try makeThunk(module: "M", path: "S.swift", baseline: b, current: c) == .unchanged)
}

@Test func revertedMemberIsReplacedAgain() throws {
    let edited = base.replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")")
    let both = edited.replacingOccurrences(of: "\"v1\"", with: "\"v2\"")
    // The last patch replaced body and describe; now only describe stays edited.
    let reverted = base.replacingOccurrences(of: "\"v1\"", with: "\"v2\"")
    guard case .patch(let p, _, _, _) = try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: base,
                                             current: reverted, previous: [both]) else {
        Issue.record("expected a patch"); return
    }
    #expect(p.contains("@_dynamicReplacement(for: body) var __hs_body: some View {\n        Text(headline)\n"))
    #expect(p.contains("__hs_describe"))
    #expect(try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: base, current: base,
                          previous: [edited]) != .unchanged, "a file back at its baseline still undoes the last patch")
    #expect(try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: base, current: base,
                          previous: [base]) == .unchanged)
}

let screens = """
import UIKit

func footer() -> String { "f0" }

class Cases: UIViewController {
    override func viewDidLoad() { c0() }
    func helper() -> String { "h0" }
    #if DEBUG
    func debugOnly() { d0() }
    #endif
}

enum Screens {
    final class Detail: UIViewController {
        override func viewDidLoad() { n0() }
    }
}

private final class Secret: UIView {
    override func draw(_ rect: CGRect) { s0() }
}

extension UIView {
    func pin() { p0() }
}

struct Copy {
    func title() -> String { "t0" }
}
"""

func types(_ edits: String...) throws -> [String] {
    var current = screens
    for e in edits { current = current.replacingOccurrences(of: e, with: e.replacingOccurrences(of: "0", with: "1")) }
    guard case .patch(_, let types, _, _) = try makeThunk(module: "Sample", path: "Screens.swift", baseline: screens,
                                                    current: current) else { return [] }
    return types
}

@Test func patchNamesEachTypeItExtendsOnce() throws {
    #expect(try types("c0()", "h0", "d0()", "n0()", "s0()", "p0()", "t0", "f0") == ["Cases", "Screens.Detail", "Secret", "UIView", "Copy"])
    // Two members of one type, one under #if: the type is named once.
    #expect(try types("c0()", "d0()") == ["Cases"])
}

@Test func freeFunctionPatchNamesNoType() throws {
    #expect(try types("f0") == [])
    // A struct is named; the loader finds no object of it to refresh.
    #expect(try types("t0") == ["Copy"])
}

func edit(_ source: String, _ edits: [String]) -> String {
    var s = source
    for e in edits { s = s.replacingOccurrences(of: e, with: e.replacingOccurrences(of: "0", with: "1")) }
    return s
}

func digests(_ current: String, previous: [String] = []) throws -> [String: String] {
    guard case .patch(_, _, let d, _) = try makeThunk(module: "Sample", path: "Screens.swift", baseline: screens,
                                                   current: current, previous: previous) else { return [:] }
    return d
}

// The loader refreshes a type when its digest differs from the one for the code it has loaded, so a
// digest must change exactly when that type's patched code does.
@Test func digestChangesOnlyWithTheTypesOwnMembers() throws {
    let a = try digests(edit(screens, ["c0()"]))
    let ab = try digests(edit(screens, ["c0()", "n0()"]))
    #expect(a.keys.sorted() == ["Cases"])
    #expect(ab.keys.sorted() == ["Cases", "Screens.Detail"])
    #expect(ab["Cases"] == a["Cases"], "editing Detail leaves Cases' digest alone")
    #expect(try digests(edit(screens, ["c0()", "h0"]))["Cases"] != a["Cases"])
    // A member under #if is part of its type's one digest.
    #expect(try digests(edit(screens, ["c0()", "d0()"]))["Cases"] != a["Cases"])
    // A free function has no type to refresh.
    #expect(try digests(edit(screens, ["f0"])) == [:])
}

@Test func digestIgnoresLinesAndPreviousPatches() throws {
    let a = try digests(edit(screens, ["c0()"]))
    // An edit above Cases that only moves it down: a longer footer body and a comment.
    let moved = edit(screens, ["c0()"]).replacingOccurrences(of: "func footer() -> String { \"f0\" }",
                                                            with: "// footer\nfunc footer() -> String {\n    \"f1\"\n}\n")
    #expect(try digests(moved)["Cases"] == a["Cases"])
    // The auto-link retry builds again after the first attempt was kept as a previous patch.
    let current = edit(screens, ["c0()", "n0()"])
    #expect(try digests(current, previous: [current]) == digests(current))
    #expect(try digests(current, previous: [edit(screens, ["h0", "s0()"])]) == digests(current))
}

@Test func revertedTypeIsPatchedWithoutADigest() throws {
    // The last patch replaced Cases.viewDidLoad; it is now back at the baseline.
    let current = edit(screens, ["n0()"])
    guard case .patch(let p, let types, let d, _) = try makeThunk(module: "Sample", path: "Screens.swift", baseline: screens,
                                                               current: current, previous: [edit(screens, ["c0()"])]) else {
        Issue.record("expected a patch"); return
    }
    #expect(p.contains("__hs_viewDidLoad() { c0() }"))
    #expect(types == ["Cases", "Screens.Detail"])
    #expect(d.keys.sorted() == ["Screens.Detail"], "Cases' code is its baseline again, which the loader sees as no entry")
}

@Test func everyPreviousPatchIsUndone() throws {
    // Two patches the app may have loaded, each replacing a different member, both now reverted.
    guard case .patch(let p, _, let d, _) = try makeThunk(module: "Sample", path: "Screens.swift", baseline: screens,
                                                       current: edit(screens, ["t0"]),
                                                       previous: [edit(screens, ["c0()"]), edit(screens, ["n0()"])]) else {
        Issue.record("expected a patch"); return
    }
    #expect(p.contains("__hs_viewDidLoad() { c0() }") && p.contains("__hs_viewDidLoad() { n0() }"))
    #expect(d.keys.sorted() == ["Copy"])
}

@Test func addedMemberCountsAsAnEdit() throws {
    let added = screens.replacingOccurrences(of: "    func helper() -> String { \"h0\" }",
                                             with: "    func helper() -> String { \"h0\" }\n    func extra() -> Int { 1 }")
    #expect(try digests(added).keys.sorted() == ["Cases"])
}

// A typo is a compile error, not a refusal: liveswap rebuilds the app on a refusal.
@Test func droppedBraceIsASyntaxErrorNotARefusal() throws {
    let typo = base.replacingOccurrences(of: "        Text(headline)\n    }", with: "        Text(headline)\n")
    let e = try #require(syntaxError(baseline: base, current: typo))
    #expect(e.line > 1)
    #expect(e.message.contains("}"))
}

@Test func droppedParenIsASyntaxError() {
    let typo = base.replacingOccurrences(of: "Text(headline)", with: "Text(headline")
    #expect(syntaxError(baseline: base, current: typo) != nil)
}

@Test func misspelledNameParsesAndIsLeftToTheCompiler() throws {
    let typo = base.replacingOccurrences(of: "Text(headline)", with: "Txet(headlin)")
    #expect(syntaxError(baseline: base, current: typo) == nil)
    guard case .patch = try makeThunk(module: "MyApp", path: "Screen.swift", baseline: base, current: typo) else {
        Issue.record("a misspelled name in a body is a patch")
        return
    }
}

@Test func newStoredPropertyParsesAndIsRefused() {
    let edit = base.replacingOccurrences(of: "    @State private var status = \"idle\"",
                                         with: "    @State private var status = \"idle\"\n    @State private var count = 0")
    #expect(syntaxError(baseline: base, current: edit) == nil)
    #expect(throws: Refusal.self) { try makeThunk(module: "MyApp", path: "Screen.swift", baseline: base, current: edit) }
}

@Test func baselineThatDoesNotParseTurnsTheCheckOff() {
    let broken = base + "\nfunc ( {"
    #expect(syntaxError(baseline: broken, current: broken + "\n") == nil)
}

// Redraw tokens: a type whose only member in the patch is its view body gets a read of its token.

func redraw(_ current: String, tokens: Bool = true) throws -> (String, Redraw) {
    guard case .patch(let p, _, _, let r) = try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: base,
                                                          current: current, tokens: tokens) else {
        Issue.record("no patch"); return ("", Redraw())
    }
    return (p, r)
}

@Test func bodyOnlyEditReadsItsToken() throws {
    let (p, r) = try redraw(base.replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")"))
    #expect(r == Redraw(tokens: ["MyApp.Screen"], untyped: false))
    // On the getter's line, so the #sourceLocation lines below it still match.
    #expect(p.contains("var __hs_body: some View { let _ = __liveswapTokenRead(\"MyApp.Screen\");\n        Text(headline + \"!\")\n"))
    #expect(p.contains(#"@_silgen_name("liveswap_token_read") private func __liveswapTokenRead(_ type: UnsafePointer<CChar>)"#))
}

@Test func tokensOffLeavesTheBodyAlone() throws {
    let (p, r) = try redraw(base.replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")"), tokens: false)
    #expect(r == Redraw(tokens: [], untyped: false))
    #expect(p == (try thunk(base.replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")"))))
}

@Test func internalHelperEditHasNoToken() throws {
    // An internal computed property can be shown by a view in another file that calls it.
    let (p, r) = try redraw(base.replacingOccurrences(of: "get { \"a\" }", with: "get { \"b\" }"))
    #expect(r.tokens.isEmpty)
    #expect(!p.contains("__liveswapTokenRead"))
}

@Test func bodyAndInternalHelperEditHasNoToken() throws {
    let c = base.replacingOccurrences(of: "get { \"a\" }", with: "get { \"b\" }")
        .replacingOccurrences(of: "Text(headline)", with: "Text(headline + \"!\")")
    let (p, r) = try redraw(c)
    #expect(r.tokens.isEmpty)
    #expect(!p.contains("__liveswapTokenRead"))
}

@Test func nestedViewBodyIsQualified() throws {
    let (p, r) = try redraw(base.replacingOccurrences(of: "Text(\"footer\")", with: "Text(\"foot\")"))
    #expect(r.tokens == ["MyApp.Screen.Footer"])
    #expect(p.contains("{ let _ = __liveswapTokenRead(\"MyApp.Screen.Footer\"); Text(\"foot\") }"))
}

@Test func freeFunctionIsUntyped() throws {
    let b = "import SwiftUI\n\nfunc greet() -> String { \"hi\" }\n\nstruct V: View {\n    var body: some View { Text(greet()) }\n}\n"
    guard case .patch(_, _, _, let r) = try makeThunk(module: "M", path: "V.swift", baseline: b,
                                                      current: b.replacingOccurrences(of: "\"hi\"", with: "\"yo\""), tokens: true) else {
        Issue.record("no patch"); return
    }
    #expect(r == Redraw(tokens: [], untyped: true))
}

@Test func getAccessorBodyAndModifierBody() throws {
    let b = """
    import SwiftUI

    struct V: View {
        var body: some View {
            get { Text("a") }
        }
    }

    struct Bold: ViewModifier {
        func body(content: Content) -> some View { content.bold() }
    }
    """
    let c = b.replacingOccurrences(of: "Text(\"a\")", with: "Text(\"b\")").replacingOccurrences(of: "content.bold()", with: "content.italic()")
    guard case .patch(let p, _, _, let r) = try makeThunk(module: "M", path: "V.swift", baseline: b, current: c, tokens: true) else {
        Issue.record("no patch"); return
    }
    // A ViewModifier's body is a function of the content it's given: it isn't tokened.
    #expect(r == Redraw(tokens: ["M.V"], untyped: false))
    #expect(p.contains("get { let _ = __liveswapTokenRead(\"M.V\"); Text(\"b\") }"))
    #expect(!p.contains("__liveswapTokenRead(\"M.Bold\")"))
}

@Test func nonViewTypeIsNotTokened() throws {
    // Badge has no body; its method changed.
    let (_, r) = try redraw(base.replacingOccurrences(of: "\"v1\"", with: "\"v2\""))
    #expect(r == Redraw())
}

@Test func addedMemberIsNotTokened() throws {
    let cur = base.replacingOccurrences(of: "    var body: some View {\n        Text(headline)",
                                        with: "    var extra: Int { 1 }\n\n    var body: some View {\n        Text(headline + \"\\(extra)\")")
    let (p, r) = try redraw(cur)
    #expect(r.tokens.isEmpty)
    #expect(!p.contains("__liveswapTokenRead"))
}

@Test func modifierInAnExtensionIsNotTokened() throws {
    let b = base + "\nextension View {\n    func card() -> some View { padding(4) }\n}\n"
    guard case .patch(_, _, _, let r) = try makeThunk(module: "MyApp", path: "App/Screen.swift", baseline: b,
                                                      current: b.replacingOccurrences(of: "padding(4)", with: "padding(8)"), tokens: true) else {
        Issue.record("no patch"); return
    }
    #expect(r == Redraw())
}

// A private member only the view's body can reach: the body is emitted with the read.

let feed = """
import SwiftUI

struct Feed: View {
    let rows: [String]
    @State private var seen = Feed.seed()

    init(rows: [String]) {
        self.rows = rows
    }

    var body: some View {
        VStack { header; list }
    }

    private var header: some View { Text("Feed") }

    private var list: some View {
        ForEach(rows, id: \\.self) { row($0) }
    }

    private func row(_ s: String) -> some View { Text(s) }

    private static func seed() -> Int { 1 }

    var count: Int { rows.count }
}
"""

func feedRedraw(_ current: String, baseline: String = feed, previous: [String] = [], tokens: Bool = true) throws -> (String, Redraw, [String: String]) {
    guard case .patch(let p, _, let d, let r) = try makeThunk(module: "App", path: "Feed.swift", baseline: baseline,
                                                              current: current, previous: previous, tokens: tokens) else {
        Issue.record("no patch"); return ("", Redraw(), [:])
    }
    return (p, r, d)
}

@Test func privateHelperOnlyTheBodyReachesIsTokened() throws {
    // row is reached through list, and list through body.
    let c = feed.replacingOccurrences(of: "{ Text(s) }", with: "{ Text(s).bold() }")
    let (p, r, d) = try feedRedraw(c)
    #expect(r == Redraw(tokens: ["App.Feed"], untyped: false))
    #expect(p.contains("@_dynamicReplacement(for: row(_:))"))
    #expect(p.contains("@_dynamicReplacement(for: body) var __hs_body: some View { let _ = __liveswapTokenRead(\"App.Feed\");"))
    // The read is not part of what the digest hashes, and the unchanged body adds nothing to it.
    let (_, _, off) = try feedRedraw(c, tokens: false)
    #expect(d == off)
}

@Test func helperAnInitializerUsesIsNotTokened() throws {
    let b = feed.replacingOccurrences(of: "self.rows = rows\n", with: "self.rows = rows\n        _ = header\n")
    let (p, r, _) = try feedRedraw(b.replacingOccurrences(of: "Text(\"Feed\")", with: "Text(\"News\")"), baseline: b)
    #expect(r.tokens.isEmpty)
    #expect(!p.contains("__liveswapTokenRead"))
}

@Test func helperAStoredPropertyUsesIsNotTokened() throws {
    let (_, r, _) = try feedRedraw(feed.replacingOccurrences(of: "Int { 1 }", with: "Int { 2 }"))
    #expect(r.tokens.isEmpty)
}

@Test func helperANestedTypeUsesIsNotTokened() throws {
    let b = feed.replacingOccurrences(of: "    var count: Int { rows.count }\n",
                                      with: "    var count: Int { rows.count }\n\n    struct Cell: View {\n        let f: Feed\n        var body: some View { f.header }\n    }\n")
    let (_, r, _) = try feedRedraw(b.replacingOccurrences(of: "Text(\"Feed\")", with: "Text(\"News\")"), baseline: b)
    #expect(r.tokens.isEmpty)
}

@Test func helperReachedThroughAnInternalMemberIsNotTokened() throws {
    // count is internal and uses list, so list and then row are reachable from outside the body.
    let b = feed.replacingOccurrences(of: "var count: Int { rows.count }", with: "var count: Int { _ = list; return rows.count }")
    let (_, r, _) = try feedRedraw(b.replacingOccurrences(of: "{ Text(s) }", with: "{ Text(s).bold() }"), baseline: b)
    #expect(r.tokens.isEmpty)
}

@Test func internalHelperOfAViewIsNotTokened() throws {
    let (_, r, _) = try feedRedraw(feed.replacingOccurrences(of: "{ rows.count }", with: "{ rows.count + 1 }"))
    #expect(r.tokens.isEmpty)
}

@Test func helperBackAtTheBaselineIsStillTokened() throws {
    // The edit undone: the helper goes back to the baseline's code and the views must redraw again.
    let edited = feed.replacingOccurrences(of: "{ Text(s) }", with: "{ Text(s).bold() }")
    let (p, r, d) = try feedRedraw(feed, previous: [edited])
    #expect(r == Redraw(tokens: ["App.Feed"], untyped: false))
    #expect(p.contains("@_dynamicReplacement(for: row(_:))"))
    #expect(p.contains("__liveswapTokenRead(\"App.Feed\")"))
    #expect(d.isEmpty)
}
