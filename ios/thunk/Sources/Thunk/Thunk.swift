import CryptoKit
import Foundation
import SwiftParser
import SwiftParserDiagnostics
import SwiftSyntax

/// Why a file can't be patched: the edit is outside a body that dynamic replacement can swap.
public struct Refusal: Error, CustomStringConvertible {
    public let line: Int
    public let reason: String
    public var description: String { "line \(line): \(reason)" }
}

/// The first syntax error in `current`, or nil when it parses or `baseline` doesn't parse either.
/// The parser recovers from a missing brace or parenthesis by moving tokens, which can carry a typo
/// inside a body into the skeleton, where it would read as a refused edit. A refusal makes
/// liveswap rebuild the app, and a typo should come back as a compile error instead.
/// A baseline that already has errors (the app compiled, so this parser doesn't know some of its
/// syntax) turns the check off for the file.
public func syntaxError(baseline: String, current: String) -> (line: Int, message: String)? {
    let tree = Parser.parse(source: current)
    guard tree.hasError, !Parser.parse(source: baseline).hasError else { return nil }
    let lines = SourceLocationConverter(fileName: "", tree: tree)
    guard let d = ParseDiagnosticsGenerator.diagnostics(for: tree).first else {
        return (1, "the file doesn't parse")
    }
    return (d.location(converter: lines).line, d.message)
}

public enum ThunkResult: Equatable {
    /// No member differs from the baseline: nothing to patch for this file.
    case unchanged
    /// Swift source for the patch module, and each type its members extend, as the file names it
    /// (`CasesViewController`, `Outer.Inner`, an extension's `UIView`), in order and without
    /// repeats. A free function adds no type.
    ///
    /// `digests` has an entry for each of those types with a member that differs from the baseline:
    /// a hash of those members' signatures and bodies. It depends on the baseline and the current
    /// file only, never on `previous` or line numbers, so the loader can compare it with the one
    /// for the code it has loaded and refresh UIKit objects of a type only when its code changed.
    /// A type listed only because a member is being put back to its baseline text has no entry.
    ///
    /// `redraw` says which of those types the loader can redraw by re-running their views' bodies
    /// alone (`Redraw`).
    case patch(String, types: [String], digests: [String: String], redraw: Redraw)
}

/// Which views a patch's loader has to run again. With `tokens` on in `makeThunk`, a type whose
/// members in the patch are its view `body` and private members only that body reaches (`bodyOnly`)
/// gets a read of its token at the top of that `body`, emitted even when the body itself is
/// unchanged, and is listed in `tokens`, qualified with the module (`Sample.Screens.Row`). The
/// loader can then change that token, and SwiftUI runs the body of every view of that type again and
/// no other. Any other edit (an internal helper, a modifier, a new member, an initializer, a UIKit
/// class) can show up in views of other types, so its type is left out and the loader redraws
/// everything.
/// `untyped` is true when the patch has code outside any type, a free function, which any view can
/// call.
public struct Redraw: Equatable, Sendable {
    public var tokens: [String]
    public var untyped: Bool
    public init(tokens: [String] = [], untyped: Bool = false) {
        self.tokens = tokens
        self.untyped = untyped
    }
}

/// What the patch calls to read a type's token: a function in the liveswap loader, which the app
/// has loaded before any patch. The simulator links a patch with `-undefined dynamic_lookup`, so
/// dyld binds it by name at dlopen.
let tokenReadDecl = #"@_silgen_name("liveswap_token_read") private func __liveswapTokenRead(_ type: UnsafePointer<CChar>)"#

/// Builds the patch source for one file of `module`. `baseline` is the file as the running app was
/// built from it, `current` the file now. A member whose body changed becomes a
/// `@_dynamicReplacement`; a new function or computed property is added as a plain member that the
/// replacements can call. Every other difference is refused, because the running app's layout and
/// signatures can't change without a rebuild.
///
/// `path` is the file as compiler errors should name it; each emitted member starts with a
/// `#sourceLocation` back to its line there.
///
/// `previous` is the file as each patch the app may have loaded was built from it. A member one of
/// them replaced is emitted again even when its body is back to the baseline, because the stale
/// replacement stays live until another one replaces it.
///
/// `tokens` turns on the token reads described at `Redraw`; without it `redraw` is empty and the
/// patch has no reads.
public func makeThunk(module: String, path: String, baseline: String, current: String,
                      previous: [String] = [], tokens: Bool = false) throws(Refusal) -> ThunkResult {
    let old = Scan(source: baseline)
    let new = Scan(source: current)
    var replacedBefore = Set<String>()
    let oldBodies = Dictionary(old.members.map { ($0.key, $0.bodyText) }, uniquingKeysWith: { a, _ in a })
    for p in previous {
        for m in Scan(source: p).members where oldBodies[m.key].map({ $0 != m.bodyText }) == true {
            replacedBefore.insert(m.key)
        }
    }

    let common = min(old.skeleton.count, new.skeleton.count)
    let diff = (0..<common).first { old.skeleton[$0].text != new.skeleton[$0].text }
        ?? (old.skeleton.count == new.skeleton.count ? nil : common)
    if let i = diff {
        let line = i < new.skeleton.count ? new.skeleton[i].line : (new.skeleton.last?.line ?? 1)
        throw Refusal(line: line, reason: "changed outside a function or computed-property body (a stored property, type, signature, import or attribute); rebuild the app")
    }

    let oldByKey = Dictionary(old.members.map { ($0.key, $0) }, uniquingKeysWith: { a, _ in a })
    let newKeys = Set(new.members.map(\.key))
    if let gone = old.members.first(where: { !newKeys.contains($0.key) }) {
        throw Refusal(line: gone.line, reason: "`\(gone.signature)` was removed or its signature changed (baseline line \(gone.line)); rebuild the app")
    }

    var groups: [(group: Group, text: [String])] = []
    // Per type, each member that differs from the baseline, whatever #if or where clause it's under.
    var edits: [String: [String]] = [:]
    // Each member the patch has, and whether it replaces one in the app (or is added).
    var emitted: [(member: Member, replaces: Bool)] = []
    for m in new.members {
        let edited = oldByKey[m.key].map { $0.bodyText != m.bodyText } ?? true
        if edited && !m.group.context.isEmpty {
            edits[m.group.context, default: []].append(m.key + "\u{0}" + m.bodyText)
        }
        if oldByKey[m.key] != nil {
            if !edited && !replacedBefore.contains(m.key) { continue }
            guard m.replacementTarget != nil else {
                throw Refusal(line: m.line, reason: "`\(m.signature)` can't be replaced: \(m.whyNotReplaceable ?? "unsupported"); rebuild the app")
            }
            emitted.append((m, true))
        } else {
            guard m.canAdd else {
                throw Refusal(line: m.line, reason: "`\(m.signature)` is new and only new functions and computed properties can be added; rebuild the app")
            }
            emitted.append((m, false))
        }
    }
    // A type is tokened when every member the patch has for it replaces either its view body or a
    // private member that only that body can reach (`bodyOnly`). Its body then carries the read, so
    // it is emitted even when only such a member changed.
    var tokened = Set<String>()
    if tokens {
        var forced: [Member] = []
        for (context, ms) in Dictionary(grouping: emitted, by: \.member.group.context) where !context.isEmpty {
            guard ms.allSatisfy(\.replaces),
                  let body = new.members.first(where: { $0.group.context == context && $0.isViewBody }) else { continue }
            let helpers = ms.map(\.member).filter { !$0.isViewBody }
            if !helpers.isEmpty {
                let reach = bodyOnly(context, in: new)
                guard helpers.allSatisfy({ $0.name.map(reach.contains) == true }) else { continue }
            }
            tokened.insert(context)
            if !ms.contains(where: { $0.member.isViewBody }) { forced.append(body) }
        }
        emitted += forced.map { ($0, true) }
    }
    func qualified(_ context: String) -> String {
        context.hasPrefix(module + ".") ? context : module + "." + context
    }
    for (m, replaces) in emitted {
        let text: String
        if replaces, let target = m.replacementTarget {
            let read = tokened.contains(m.group.context) ? "let _ = __liveswapTokenRead(\(literal(qualified(m.group.context))));" : nil
            text = "@_dynamicReplacement(for: \(target)) " + m.render(replacing: true, read: read)
        } else {
            text = m.render(replacing: false)
        }
        let block = "#sourceLocation(file: \(literal(path)), line: \(m.line))\n\(text)\n#sourceLocation()"
        if let i = groups.firstIndex(where: { $0.group == m.group }) {
            groups[i].text.append(block)
        } else {
            groups.append((m.group, [block]))
        }
    }
    if groups.isEmpty { return .unchanged }

    let file = path.split(separator: "/").last.map(String.init) ?? path
    var out = ["// Generated by liveswap-thunk from \(path). Do not edit.",
               "@_private(sourceFile: \(literal(file))) import \(module)"]
    out += new.imports.filter { $0 != "import \(module)" }
    if !tokened.isEmpty { out.append(tokenReadDecl) }
    for (group, blocks) in groups {
        out.append("")
        for c in group.conditions { out.append("#if \(c)") }
        if group.context.isEmpty {
            out += blocks
        } else {
            out.append("extension \(group.context)\(group.whereClause.map { " " + $0 } ?? "") {")
            out += blocks
            out.append("}")
        }
        for _ in group.conditions { out.append("#endif") }
    }
    var types: [String] = []
    for (group, _) in groups where !group.context.isEmpty && !types.contains(group.context) {
        types.append(group.context)
    }
    let redraw = Redraw(tokens: types.filter(tokened.contains).map(qualified),
                        untyped: emitted.contains { $0.member.group.context.isEmpty })
    return .patch(out.joined(separator: "\n") + "\n", types: types, digests: edits.mapValues(digest), redraw: redraw)
}

/// The names of `context`'s private members that only its view body can reach: a `private` function
/// or computed property (not an initializer, which runs in the parent's body) whose name appears only
/// in that body and in other members of this set. A name anywhere else in the file (outside any member,
/// in another type, in an initializer, in a non-private member) drops it, and then whatever only it
/// reached, until nothing changes. Names are matched as identifiers, so a member of another type with
/// the same name also drops it: such a patch takes the full refresh.
func bodyOnly(_ context: String, in scan: Scan) -> Set<String> {
    var reach = Set(scan.members.compactMap { m in
        m.group.context == context && m.isPrivate && !m.isViewBody ? m.name : nil
    })
    while true {
        var used = Set(scan.skeleton.map(\.text)).intersection(reach)
        for m in scan.members {
            let inside = m.group.context == context && (m.isViewBody || m.isPrivate && m.name.map(reach.contains) == true)
            if !inside { used.formUnion(m.identifiers().filter(reach.contains)) }
        }
        if used.isEmpty { return reach }
        reach.subtract(used)
    }
}

/// A stable hash of a type's edited members, in any order: SHA-256, the first 8 bytes in hex.
/// Swift's `Hasher` is seeded per process, so two builds would never agree.
func digest(_ members: [String]) -> String {
    SHA256.hash(data: Data(members.sorted().joined(separator: "\u{1}").utf8)).prefix(8)
        .map { String(format: "%02x", $0) }.joined()
}

func literal(_ s: String) -> String {
    "\"" + s.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"") + "\""
}

/// Where a member is emitted: the type it extends and the `#if` conditions around it.
struct Group: Equatable {
    var context: String
    var whereClause: String?
    var conditions: [String]
}

struct Token {
    let text: String
    let line: Int
}

/// A function, initializer or computed property with a body.
struct Member {
    let decl: DeclSyntax
    let group: Group
    let key: String
    let signature: String
    let bodyText: String
    let line: Int
    /// The name for `@_dynamicReplacement(for:)`, or nil when the member can't be replaced.
    let replacementTarget: String?
    let whyNotReplaceable: String?
    let canAdd: Bool
    /// Tokens to rename in a replacement, by position: the name, or an initializer's first label.
    let renames: [AbsolutePosition: String]
    /// An instance `var body: some View` with only a getter: a view's body.
    var isViewBody = false
    /// The getter's opening brace, where a token read goes (`render(replacing:read:)`).
    var getterOpen: AbsolutePosition?
    /// A function's or computed property's name, nil for an initializer.
    var name: String?
    /// `private` or `fileprivate` (not `private(set)`), so only this file can use the member.
    var isPrivate: Bool {
        modifiers(of: decl).contains { ["private", "fileprivate"].contains($0.name.text) && $0.detail == nil }
            && !decl.is(InitializerDeclSyntax.self)
    }

    /// The identifiers in the member's source, its own name left out.
    func identifiers() -> [String] {
        decl.tokens(viewMode: .sourceAccurate).compactMap { t in
            guard case .identifier(let s) = t.tokenKind, renames[t.positionAfterSkippingLeadingTrivia] == nil else { return nil }
            return s
        }
    }

    /// The member's source from its first token, with what can't appear in a replacement dropped
    /// (`override`, `@objc` and similar) and, for a replacement, its name changed. Dropped tokens keep
    /// their trivia, so line breaks stay where they were and `#sourceLocation` lines still match.
    /// `read` goes right after the getter's opening brace, on the same line.
    func render(replacing: Bool, read: String? = nil) -> String {
        var drops: [Range<AbsolutePosition>] = []
        for attr in attributes(of: decl) {
            if case .attribute(let a) = attr, droppedAttributes.contains(a.attributeName.trimmedDescription) {
                drops.append(a.position..<a.endPosition)
            }
        }
        for mod in modifiers(of: decl) where droppedModifiers.contains(mod.name.text) {
            drops.append(mod.position..<mod.endPosition)
        }
        var out = ""
        var first = true
        let tokens = Array(decl.tokens(viewMode: .sourceAccurate))
        for (i, t) in tokens.enumerated() {
            let lead = first ? "" : t.leadingTrivia.description
            let trail = i == tokens.count - 1 ? "" : t.trailingTrivia.description
            first = false
            if drops.contains(where: { $0.contains(t.positionAfterSkippingLeadingTrivia) }) {
                out += lead.filter(\.isNewline)
                continue
            }
            var text = replacing ? (renames[t.positionAfterSkippingLeadingTrivia] ?? t.text) : t.text
            if let read, t.positionAfterSkippingLeadingTrivia == getterOpen { text += " " + read }
            out += lead + text + trail
        }
        return out
    }
}

let droppedModifiers: Set<String> = ["override", "dynamic", "required", "optional"]
let droppedAttributes: Set<String> = ["objc", "nonobjc", "IBAction", "IBOutlet", "IBSegueAction", "_dynamicReplacement"]

func attributes(of decl: DeclSyntax) -> AttributeListSyntax {
    decl.as(FunctionDeclSyntax.self)?.attributes ?? decl.as(InitializerDeclSyntax.self)?.attributes
        ?? decl.as(VariableDeclSyntax.self)?.attributes ?? []
}

func modifiers(of decl: DeclSyntax) -> DeclModifierListSyntax {
    decl.as(FunctionDeclSyntax.self)?.modifiers ?? decl.as(InitializerDeclSyntax.self)?.modifiers
        ?? decl.as(VariableDeclSyntax.self)?.modifiers ?? []
}

/// One parsed file: its members with bodies, and everything else as a token skeleton.
struct Scan {
    var members: [Member] = []
    var skeleton: [Token] = []
    var imports: [String] = []
    private let lines: SourceLocationConverter

    init(source: String) {
        let tree = Parser.parse(source: source)
        lines = SourceLocationConverter(fileName: "", tree: tree)
        var spans: [Range<AbsolutePosition>] = []
        for item in tree.statements {
            if let imp = item.item.as(ImportDeclSyntax.self) {
                imports.append(imp.trimmedDescription)
            }
            if let m = item.item.as(MacroExpansionExprSyntax.self), m.macroName.text == "Preview" {
                spans.append(m.position..<m.endPosition)
            } else if let d = item.item.as(DeclSyntax.self) {
                walk(d, group: Group(context: "", whereClause: nil, conditions: []), replaceable: true, spans: &spans)
            }
        }
        // The skeleton is every token outside a member and outside #Preview: a difference in it is a
        // change that dynamic replacement can't apply. Members are matched by their signature instead,
        // so a new one can be added and a changed signature shows up as a removed member.
        for t in tree.tokens(viewMode: .sourceAccurate) {
            let p = t.positionAfterSkippingLeadingTrivia
            if t.tokenKind == .endOfFile || spans.contains(where: { $0.contains(p) }) { continue }
            skeleton.append(Token(text: t.text, line: line(p)))
        }
    }

    func line(_ p: AbsolutePosition) -> Int { lines.location(for: p).line }

    mutating func walk(_ d: DeclSyntax, group: Group, replaceable: Bool, spans: inout [Range<AbsolutePosition>]) {
        func nested(_ name: String, _ members: MemberBlockSyntax) {
            let ctx = group.context.isEmpty ? name : group.context + "." + name
            for m in members.members {
                walk(m.decl, group: Group(context: ctx, whereClause: nil, conditions: group.conditions), replaceable: replaceable, spans: &spans)
            }
        }
        if let s = d.as(StructDeclSyntax.self) { nested(s.name.text, s.memberBlock); return }
        if let s = d.as(EnumDeclSyntax.self) { nested(s.name.text, s.memberBlock); return }
        if let s = d.as(ClassDeclSyntax.self) { nested(s.name.text, s.memberBlock); return }
        if let s = d.as(ActorDeclSyntax.self) { nested(s.name.text, s.memberBlock); return }
        if let e = d.as(ExtensionDeclSyntax.self) {
            let ctx = e.extendedType.trimmedDescription
            for m in e.memberBlock.members {
                walk(m.decl, group: Group(context: ctx, whereClause: e.genericWhereClause?.trimmedDescription, conditions: group.conditions),
                     replaceable: replaceable, spans: &spans)
            }
            return
        }
        if let m = d.as(MacroExpansionDeclSyntax.self), m.macroName.text == "Preview" {
            spans.append(m.position..<m.endPosition)
            return
        }
        if let ic = d.as(IfConfigDeclSyntax.self) {
            for clause in ic.clauses {
                guard case .decls(let decls)? = clause.elements else { continue }
                // Only an #if clause's condition is known on its own; members under #elseif and #else
                // stay in the skeleton, so any edit there is refused.
                let isIf = clause.poundKeyword.tokenKind == .poundIf
                var g = group
                if isIf, let c = clause.condition { g.conditions.append(c.trimmedDescription) }
                for m in decls { walk(m.decl, group: g, replaceable: replaceable && isIf, spans: &spans) }
            }
            return
        }
        guard replaceable, let m = member(d, group: group) else { return }
        spans.append(d.position..<d.endPosition)
        members.append(m.member)
    }

    func member(_ d: DeclSyntax, group: Group) -> (member: Member, bodySpan: Range<AbsolutePosition>)? {
        let start = d.positionAfterSkippingLeadingTrivia
        // The member's source before its body with whitespace and comments collapsed: the key that
        // matches it to its baseline, and how a refusal names it.
        func sig(_ upTo: AbsolutePosition, extra: String = "") -> String {
            var out = ""
            for t in d.tokens(viewMode: .sourceAccurate) where t.positionAfterSkippingLeadingTrivia < upTo {
                if !out.isEmpty, !t.leadingTrivia.isEmpty || out.last == " " { out += " " }
                out += t.text
                if !t.trailingTrivia.isEmpty { out += " " }
            }
            return out.trimmingCharacters(in: .whitespaces).replacingOccurrences(of: "  ", with: " ") + extra
        }
        func make(signature: String, body: Syntax, target: String?, why: String?, canAdd: Bool,
                  renames: [AbsolutePosition: String]) -> (Member, Range<AbsolutePosition>) {
            let key = ([group.context, group.whereClause ?? ""] + group.conditions + [signature]).joined(separator: "\u{1}")
            return (Member(decl: d, group: group, key: key, signature: signature, bodyText: body.trimmedDescription,
                           line: line(start), replacementTarget: target, whyNotReplaceable: why, canAdd: canAdd, renames: renames),
                    body.position..<body.endPosition)
        }

        if let f = d.as(FunctionDeclSyntax.self), let body = f.body {
            let s = sig(body.position)
            guard case .identifier(let name) = f.name.tokenKind else {
                // Operators stay whole in the skeleton; the caller then refuses any edit to them.
                return nil
            }
            let labels = f.signature.parameterClause.parameters.map { $0.firstName.text + ":" }.joined()
            let isOverride = f.modifiers.contains { $0.name.text == "override" }
            var made = make(signature: s, body: Syntax(body), target: "\(name)(\(labels))", why: nil, canAdd: !isOverride,
                            renames: [f.name.positionAfterSkippingLeadingTrivia: "__hs_" + name])
            made.0.name = name
            return made
        }
        if let i = d.as(InitializerDeclSyntax.self), let body = i.body {
            // A patch module's initializer has to delegate with self.init: it can't set the type's
            // stored properties, and their default values (an @State's, say) aren't applied there.
            // Inside a replacement self.init calls the original, so a changed body can't be kept.
            return make(signature: sig(body.position), body: Syntax(body), target: nil,
                        why: "an initializer's body can't be replaced from a patch, since Swift makes an initializer outside the type's module delegate to self.init",
                        canAdd: false, renames: [:])
        }
        if let v = d.as(VariableDeclSyntax.self), v.bindings.count == 1, let b = v.bindings.first,
           let id = b.pattern.as(IdentifierPatternSyntax.self), b.typeAnnotation != nil, let acc = b.accessorBlock,
           !v.modifiers.contains(where: { $0.name.text == "lazy" }) {
            var kinds = "get"
            switch acc.accessors {
            case .getter: break
            case .accessors(let list):
                let names = list.map(\.accessorSpecifier.text)
                // willSet/didSet mean a stored property; _read/_modify and others are left alone.
                guard names.allSatisfy({ ["get", "set"].contains($0) }) else { return nil }
                kinds = names.sorted().joined(separator: ",")
            }
            let s = sig(acc.position, extra: " {\(kinds)}")
            let name = id.identifier.text
            var made = make(signature: s, body: Syntax(acc), target: name, why: nil, canAdd: true,
                            renames: [id.identifier.positionAfterSkippingLeadingTrivia: "__hs_" + name])
            made.0.name = name
            let type = b.typeAnnotation?.type.trimmedDescription
            if name == "body", kinds == "get", type == "some View" || type == "some SwiftUI.View",
               !v.modifiers.contains(where: { ["static", "class"].contains($0.name.text) }) {
                made.0.isViewBody = true
                switch acc.accessors {
                case .getter: made.0.getterOpen = acc.leftBrace.positionAfterSkippingLeadingTrivia
                case .accessors(let list): made.0.getterOpen = list.first?.body?.leftBrace.positionAfterSkippingLeadingTrivia
                }
            }
            return made
        }
        return nil
    }
}
