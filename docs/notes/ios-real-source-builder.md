# iOS real-source builder

`ios/thunk` builds `liveswap-thunk`, which turns one edited Swift file into patch
source. It knows nothing about any app. `build.sh` builds it with Xcode's toolchain and prints the
binary's path.

```sh
liveswap-thunk MODULE PATH BASELINE CURRENT [PREVIOUS...]   # 0: patch on stdout, 1: no change, 2: refused, 64: usage, 65: CURRENT doesn't parse
```

Each `PREVIOUS` is the file as a patch the app may have loaded was built from it. A member such a
patch replaced is emitted again even when its body is back to the baseline: the stale replacement
stays live until another one replaces it, so without it a reverted edit would return 200 with the
old screen.

It parses both versions with swift-syntax 604. Every function and computed property whose body
changed becomes a `@_dynamicReplacement(for:)` member in an extension of its type, renamed
`__hs_<name>`. A new function or computed property is emitted as-is, so a replaced body can call
it. The patch imports the module with `@_private(sourceFile:)`, so private members and fileprivate
types resolve, and each member sits inside a `#sourceLocation` back to its line, so a compile
error names the real file and line. `override`, `@objc` and similar are dropped from the copy, so
a new `@objc` method that a `#selector` names fails to compile: 422, `not exposed to Objective-C`.
A member under `#if` keeps its condition.

It checks first that the current file parses. swift-syntax recovers from errors, so a dropped
brace can move a body's tokens into the type and read as a change outside a body. When the current
file has syntax errors and the baseline has none, it exits 65 with the parser's
`PATH:LINE: error:` lines, which `watch.py` reports as a compile error, not a refusal.

It refuses, with exit 2 and `PATH:LINE: error: <reason>` on stderr:

- any change outside a member body: a stored property, type, conformance, import, attribute or
  signature. Members are matched by their signature, so a changed one reads as removed.
- a changed initializer. A patch module's initializer has to delegate with `self.init`, and
  inside a replacement that calls the original, so the edited body can't run. Replacing
  a screen's `init` this way failed to compile with `'self.__status' not initialized`:
  the `@State` default isn't applied in another module.
- edits under `#elseif` or `#else`, and to operators, subscripts and property observers
  (`didSet`, `willSet`). `static` members and members of an `extension … where` are patched.
- a new override.

`#Preview` blocks are ignored.

The first line of the output is `// liveswap-thunk types: [...]`, a JSON array of the types the patch's
members extend, as the file names them: `CasesViewController`, `Modal.SheetViewController`, or
`UIView` for an extension of it. A free function adds none. The second is `// liveswap-thunk digests:
{...}`, a SHA-256 per type of its members that differ from the baseline, key and body, without line
numbers. It depends only on the baseline and the current file, so moving a type's lines doesn't
change it, and a type back at its baseline has none. `watch.py` qualifies each name with the app
module and sends the lists as the notice's `types` and `digests`, merging a type edited in several
files into one digest. The loader uses them to refresh UIKit screens (see "[When the screenshot is
taken](uikit-refresh.md)").

`watch.py` drives it. `watch.py --baseline <log>` (run by `flags.sh`) copies every source file
the log's `SwiftFileList`s name into `.build/liveswap/baseline-<sdk>` with each file's module. It
adds the files of each local package target the build used, including a package outside the
project folder. An incremental build skips up-to-date packages, so those lists come from the
build description's `PACKAGE-TARGET` entries. If the description is missing or unreadable or
a list is missing, the log's resolved packages are matched against its active targets, so an unused
package is never watched. The app target's Compile Sources and synchronized folders go to
`target.json`. When a build only relinks a package, the log has no compiler line for the app.
`flags.sh` then keeps the app's flags and the app's baseline entries, and re-snapshots the
sources with `--baseline --reuse-app`. Run it right after the build, since an edit made in between
counts as baseline.

A build then compares each file with its copy and runs `liveswap-thunk` on every changed file in
the app module. A changed package file, a deleted file, a Swift file added to the app target or to
a used package, or a thunk refusal is a refusal. It exits 3 with the `refused` list (see
"[Builder contract](../reference.md#builder-contract)"), which starts the rebuild fallback. If
another changed file fails to compile, the build fails with that error instead and nothing falls
back. The patch covers
every change since the baseline, so a relaunched app catches up in one patch. `watch.py` keeps
the files each published patch covered in `.build/liveswap/patched-<sdk>/<seq>`, and passes
`liveswap-thunk` the copies from the last patch the app reported applied (`LIVESWAP_APPLIED`) and every
later one, since a later one may have loaded with its report lost. It still runs `liveswap-thunk` on a
file once it's back at its baseline. `--baseline` clears those copies.

On an iPhone 18 Pro simulator (iOS 27.2), a production iOS app with local edits (one screen's file
given a private computed property, a get/set property, an `@MainActor` async function, a nested view, a fileprivate view
and a generic type), launched with the loader, real edits to that file went through `/apply`:

- body text and the private property calling a new helper: 200, and the `ui` tree read the new
  strings.
- a second, cumulative patch changing the getter, the nested and fileprivate views' bodies and the
  generic method: 200. The `ui` tree read both patches' strings.
- the async function: loaded, but `loaded [async]` showed only after a third patch changed the
  body's `.task` to `.task(id: 3)`. `.task` had already run, and redrawing the body doesn't run it
  again.
- the initializer, a new stored property, and an appended comment in a file of one of the app's packages: 422
  `buildFailed`, each naming the file (and the line, for the first two).
- the headline and the getter put back to their baseline text: 200, and the `ui` tree read the
  baseline strings while the other edits stayed. The whole file put back: 200 with every baseline
  string, `loaded` included, because the `.task` id changed back. Applying again: 422 `nothing
  changed since the baseline build`.
- relaunched with the loader: the app came up at the baseline and stayed there for 9 s, so it
  didn't load the latest patch itself. One `/apply` brought back every edit.

Five applies, each rewriting the helper's string to its own value: all five strings in the
returned `ui` tree. `buildMs` median 565 ms (`compileMs` 405 to 422, `signMs` 13 to 16),
`totalMs` median 1573 ms. Five earlier applies with the Mac under load (load average 22) had a
median `buildMs` of 911 ms.
