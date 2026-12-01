// liveswap-thunk [--tokens] MODULE PATH BASELINE CURRENT [PREVIOUS...]
//
// Each PREVIOUS is the file as a patch the app may have loaded was built from it, so a member such
// a patch replaced is replaced again after it's reverted to the baseline.
//
// Prints the patch source for one edited file on stdout. Its first line is a comment naming the
// types the patch extends as a JSON array, `// liveswap-thunk types: ["Cases","Screens.Detail"]`, and its
// second the digest of each type's edited members as a JSON object,
// `// liveswap-thunk digests: {"Cases":"9f2c41d07a5be318"}`, and its third which types the loader can
// redraw by their views' bodies alone (Thunk.Redraw), `// liveswap-thunk redraw: {"tokens":["Sample.Row"],"untyped":false}`;
// with --tokens their bodies read those tokens, and without it the list is empty. Exit 0 with a patch, 1 when nothing in the
// file differs from the baseline (no output), 2 when the edit can't be hot-swapped (the reason on
// stderr as `PATH:LINE: error: ...`), 65 when CURRENT has a syntax error (the same form), 64 on bad
// arguments.
import Foundation
import Thunk

var args = CommandLine.arguments.dropFirst()
let tokens = args.first == "--tokens"
if tokens { args = args.dropFirst() }
guard args.count >= 4 else {
    FileHandle.standardError.write(Data("usage: liveswap-thunk [--tokens] MODULE PATH BASELINE CURRENT [PREVIOUS...]\n".utf8))
    exit(64)
}
let a = Array(args)
let (module, path) = (a[0], a[1])
func read(_ p: String) -> String {
    guard let s = try? String(contentsOfFile: p, encoding: .utf8) else {
        FileHandle.standardError.write(Data("liveswap-thunk: can't read \(p)\n".utf8))
        exit(64)
    }
    return s
}
func json(_ value: Any) -> String {
    (try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])).flatMap { String(data: $0, encoding: .utf8) } ?? "null"
}
let (baseline, current) = (read(a[2]), read(a[3]))
// Checked first: a refusal makes liveswap rebuild the app, and a typo is a compile error.
if let e = syntaxError(baseline: baseline, current: current) {
    FileHandle.standardError.write(Data("\(path):\(e.line): error: \(e.message)\n".utf8))
    exit(65)
}
do {
    switch try makeThunk(module: module, path: path, baseline: baseline, current: current,
                           previous: a[4...].map(read), tokens: tokens) {
    case .unchanged:
        exit(1)
    case .patch(let src, let types, let digests, let redraw):
        let r: [String: Any] = ["tokens": redraw.tokens, "untyped": redraw.untyped]
        FileHandle.standardOutput.write(Data("// liveswap-thunk types: \(json(types))\n// liveswap-thunk digests: \(json(digests))\n// liveswap-thunk redraw: \(json(r))\n".utf8))
        FileHandle.standardOutput.write(Data(src.utf8))
    }
} catch {
    FileHandle.standardError.write(Data("\(path):\(error.line): error: \(error.reason)\n".utf8))
    exit(2)
}
