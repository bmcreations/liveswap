# iOS simulator: insert the loader

Build the Debug baseline with the two Swift flags on the `xcodebuild` line, so the project file
needs no liveswap setting. `-enable-implicit-dynamic` is what lets a patch's `@_dynamicReplacement`
bodies replace the app's functions.

```sh
xcodebuild build -project App.xcodeproj -scheme App -configuration Debug -sdk iphonesimulator \
  -destination 'platform=iOS Simulator,id=<udid>' -derivedDataPath .build/ds \
  OTHER_SWIFT_FLAGS='$(inherited) -Xfrontend -enable-implicit-dynamic -Xfrontend -enable-private-imports'
```

A setting on the command line applies to every target. On a production iOS app,
`-showBuildSettings -alltargets` showed no
target losing a flag it had, but the two flags also reached targets that never had them: the app
extensions, the test targets and, in the build log, the SwiftPM packages (the app's own, plus
Kingfisher and SwiftProtobuf). Every dependency is compiled dynamic-replaceable. On that app,
Debug for the simulator, two clean builds per variant, sizes of its `.debug.dylib`:

| Flags | Size | vs none |
|---|---|---|
| none | 216.5 MB | |
| the two Swift flags on the app target only (project setting) | 219.9 MB | +1.6% |
| `-Xlinker -interposable`, no Swift flags | 222.8 MB | +2.9% |
| app target flags and `-interposable` | 227.2 MB | +4.9% |
| the two Swift flags on the command line, every target | 232.9 MB | +7.6% |

The `.app` grew from 742.7 MB to 794.3 MB with the command-line flags. Build time didn't separate
the variants: clean builds ran 82 to 115 s and touching one file cost 24 to 29 s, and the spread
between rounds of one variant was wider than between variants. The logs confirmed each flag
landed: `-enable-implicit-dynamic` on 199 compile lines from the command line, 5 from the project
setting, and `-interposable` only on the link lines it was given. A patch replaces only the app's
own members, so the project setting should be enough at less than a quarter of the size cost. The
live runs below used the command-line flags, so that's untested. Keep the build log, since the iOS builder's `flags.sh` reads the
patch flags from it (see [Builders](../reference.md#builders)). The run also passed `-clonedSourcePackagesDirPath` with an
existing `SourcePackages` directory to skip re-cloning.

Build the loader for that simulator, then launch the app with it inserted:

```sh
ios/loader/build.sh <udid>   # writes ios/loader/.build/liveswap_loader.dylib
SIMCTL_CHILD_DYLD_INSERT_LIBRARIES=$PWD/ios/loader/.build/liveswap_loader.dylib \
  xcrun simctl launch --terminate-running-process <udid> com.example.app
```

`build.sh` reads the simulator's iOS version from `simctl list`, compiles `Liveswap.swift` and
`entry.c` for `<arch>-apple-ios<version>-simulator`, and signs the dylib ad hoc. `entry.c` is a
constructor that runs when dyld loads the dylib. The Swift side waits for
`UIApplication.didFinishLaunchingNotification`, then polls `http://127.0.0.1:18492`. `simctl`
passes each `SIMCTL_CHILD_` variable to the app without the prefix. In
`xcrun simctl spawn <udid> log stream` the loader logs `liveswap loader loaded, waiting for launch to
finish`, then `liveswap loader started: polling http://127.0.0.1:18492`. It also reads
`LIVESWAP_SERVER` from its environment, then `LiveswapServer` from UserDefaults. A launch through
loupe sets `LIVESWAP_SERVER`; `LiveswapServer` hasn't been tried.

Loupe's own launch does this step when it names the extension, from loupe v0.5.0. With
`"with":["liveswap"]` it runs `simctl launch --terminate-running-process <udid> <bundle>` with the
extension's `env` as `SIMCTL_CHILD_*` variables, the loader's `DYLD_INSERT_LIBRARIES` joined with
its camera shim's when one is staged (`internal/target/ios/launchwith.go` in bmcreations/loupe).
The runs under "[Launch through loupe](../reference.md#launch-through-loupe)" went this way on both platforms.

On an iPhone 18 Pro simulator (iOS 27.2), the production iOS app, with local edits removing its
in-app hot-swap client, the call that started it and the project's `OTHER_SWIFT_FLAGS` line, took
a title patch on one screen through `/apply`. It returned 200 with `report.redraw: "graph"` and
`changed: true`, and the `ui` tree read the patched title. `nm` found no symbol of the in-app
hot-swap client in the app binary or its `.debug.dylib`. That is one run on one screen.
The AttributeGraph lookup described [below](redraw-tokens.md) as iOS 27.0's layout also worked on 27.2. That run used
an earlier loader. The loader has changed since: it reads `/seq` before its first poll and
waits a second after a failed, unexpected or nameless reply.

A later loader has run on the same simulator against a small SwiftUI app, compiled with `swiftc`
and the two flags above. `nm` found no symbol of a hot-swap client in it. A
patch replacing one function's string went through `/apply` and returned 200 with `changed: true`
and `report.ok: true`, and the `ui` tree read the patched text. The app was then relaunched while
that patch was still the latest notice. `/next?after=0` returned the patch just before the
relaunch. The loader read `/seq`, which returned the patch's seq, long-polled `/next?after=` that
seq, and downloaded nothing. The app showed its original text.

`POST /publish` with only a `seq` gives the loader one nameless 200, so for the nameless wait a
proxy in front of the extension answered every `/next` with `{"seq":N}` for 8 seconds. The loader
logged `notice N has no name; skipping it` for each of 9 nameless 200s, 2 from the extension and 7
from the proxy, and sent its next `/next` 1011 to 1088 ms after each. After a 204 the next `/next`
went out 3 to 4 ms later. The waits after a failed or unexpected reply have not run.

In the production-app run, its `Info-Debug.plist` still had `NSAllowsArbitraryLoads` and
`NSLocalNetworkUsageDescription`. The probe app's `Info.plist` had neither, and its loader still
reached `http://127.0.0.1:18492`, so on this simulator the loader needed neither key.
