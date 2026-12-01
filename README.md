# liveswap

A [loupe](https://github.com/bmcreations/loupe) extension that swaps code edits into a running
debug app on an iOS simulator (SwiftUI, UIKit) or Android emulator (Kotlin, Java, Compose) without
a relaunch, and answers with a screenshot and the UI tree of the result.

You edit the app's source and call `POST /apply`. liveswap runs the platform's builder, which
compiles what changed since the installed build, publishes the patch, waits for the app to report
it loaded and for the screen to settle, then reads a screenshot and the UI tree through loupe. When
loupe launches the app with `"with":["liveswap"]`, it loads liveswap's loader (iOS) or agent
(Android) from outside, so the app carries no liveswap code, build setting or permission.

Some edits can't be patched into a running process, such as a new `@State` property or a changed
top-level `val`. For those, liveswap builds the whole app, installs it and relaunches it through
loupe, and the answer carries `"fallback": "rebuild"`. The relaunch starts the app's state over.
A compile error is still answered with the compiler's output and no rebuild.

## Requirements

- macOS, with loupe v0.5.0 or later running (`https://localhost:18456` by default, its token in
  `~/Library/Caches/loupe/token`).
- Go 1.26 to build the extension, and Python 3 for the builders (standard library only).
- iOS: Xcode with the iOS simulator SDK. The first `ios/thunk/build.sh` fetches swift-syntax
  through SwiftPM.
- Android: a JDK 21 at `JAVA_HOME`, in the shell that runs Gradle and in the one that starts the
  extension. An Android SDK with a platform, build-tools and the NDK; "Build prerequisites" in
  [docs/liveswap.md](docs/liveswap.md) has where each is looked up. The app must be debuggable.

## Quickstart

Both platforms call loupe with its token, from a second shell:

```sh
TOKEN=$(cat ~/Library/Caches/loupe/token)
H=(-H "Authorization: Bearer $TOKEN" -H "X-Loupe-Agent: me" -H "X-Loupe-Session: liveswap-1")
curl -sk "${H[@]}" https://localhost:18456/api/targets   # the simulator's sim:<udid>, or the emulator's serial
```

`-k` skips checking loupe's local certificate. Claim the device before installing or launching,
so another agent can't drive it meanwhile.

### iOS simulator

In the liveswap checkout, build the extension and `liveswap-thunk`, build the app's Debug baseline
with the patch flags, and start the extension:

```sh
go build
export LIVESWAP_THUNK=$(ios/thunk/build.sh)
ios/builder/baseline.sh ~/src/MyApp MyApp iphonesimulator -project MyApp.xcodeproj -scheme MyApp
LIVESWAP_MODULE=MyApp LIVESWAP_SDK=iphonesimulator \
  ./liveswap -build-dir ~/src/MyApp -build-cmd "python3 $PWD/ios/builder/watch.py --once -"
```

`LIVESWAP_MODULE` is the app target's Swift module name, and `-` signs each patch ad hoc. In the
loupe shell, install the `.app` that `baseline.sh` printed, launch it with the loader, then edit a
view and apply:

```sh
T=sim:<udid>
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/claims?target=$T"
ditto -c -k --keepParent \
  ~/src/MyApp/.build/liveswap/dd-iphonesimulator/Build/Products/Debug-iphonesimulator/MyApp.app /tmp/MyApp.zip
curl -sk -X POST "${H[@]}" --data-binary @/tmp/MyApp.zip "https://localhost:18456/api/install?target=$T"
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/input?target=$T" \
  -d '{"action":"launch","package":"com.example.app","with":["liveswap"]}'
# edit a SwiftUI body or a UIKit method in ~/src/MyApp, then:
curl -s -X POST "${H[@]}" "http://127.0.0.1:18492/apply?target=$T"
```

### Android emulator

In the liveswap checkout, with `JAVA_HOME` set, build the extension and the debug APK, and start
the extension with the Android builder. `--src` is the module's source root:

```sh
export JAVA_HOME=$(brew --prefix openjdk@21)/libexec/openjdk.jdk/Contents/Home   # or any JDK 21 home
go build
(cd ~/src/MyApp && ./gradlew assembleDebug)
./liveswap -build-dir ~/src/MyApp \
  -build-cmd "python3 $PWD/android/builder/watch.py --once --module app --src app/src/main/java"
```

In the loupe shell, install the APK as it is, launch the app with the agent, then edit a
composable and apply:

```sh
T=emulator-5554
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/claims?target=$T"
curl -sk -X POST "${H[@]}" --data-binary @$HOME/src/MyApp/app/build/outputs/apk/debug/app-debug.apk \
  "https://localhost:18456/api/install?target=$T"
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/input?target=$T" \
  -d '{"action":"launch","package":"com.example.app","with":["liveswap"]}'
# edit a composable in ~/src/MyApp, then:
curl -s -X POST "${H[@]}" "http://127.0.0.1:18492/apply?target=$T"
```

The launch starts a prewarm in the background that brings up the warm compiler, running Gradle
once when no warm compiler serves the current classes. An apply that arrives during the prewarm
waits for it.

A 200 from `/apply` carries the UI tree in `ui`, the screenshot at `screenshot.url` (same token),
the builder's notice in `build`, the app's report in `report`, and the time each stage took.
"Teardown" in [docs/liveswap.md](docs/liveswap.md) lists what to stop afterwards: the Android warm
compiler and socket reverse outlive the extension.

## How it works

**iOS.** `baseline.sh` builds the app with `-enable-implicit-dynamic` and
`-enable-private-imports`, so every function body can be replaced and a patch can reach private
members, and snapshots the sources it compiled. On each apply, `liveswap-thunk` compares each
edited Swift file with that snapshot and turns every changed function or computed-property body
into a `@_dynamicReplacement`. The builder compiles those as a new module with the flags recovered
from the build log, links a dylib and signs it. The loader, inserted at launch through
`DYLD_INSERT_LIBRARIES`, downloads the dylib and `dlopen`s it. It then marks each SwiftUI hosting
view's AttributeGraph out of date, so every `body` runs again in place and `@State` stays, and
rebuilds or redraws the UIKit controllers and views whose types the patch changed.

**Android.** Loupe attaches a JVMTI agent to the app's process. The agent loads liveswap's runtime,
which polls the extension over an `adb reverse` local socket, so the app needs no `INTERNET`
permission. On each apply the builder compiles the changed Kotlin files in a warm compiler, a JVM
per module that keeps the Kotlin compiler and D8 loaded. Java edits, API changes and build-file
changes go through Gradle. The runtime redefines the changed classes with `RedefineClasses`, adds
new ones to the app's class loader, and recomposes only the Compose groups whose code changed, so
`remember` state outside them survives.

## Speed

Measured on 2026-11-30 on an M5 Pro Mac mini, liveswap before its first public commit, through a stock loupe build,
with a small SwiftUI and Compose demo app. Each total includes loupe's screenshot and UI-compare
steps.

| Apply | Total |
| --- | --- |
| iOS, first apply, cold compiler | 7.2 s |
| iOS, the next apply | 2.1 s |
| Android, warm compiler | 2.3 s: compile 662 ms, dex 319 ms, redefine 52 ms, recompose 178 ms |

## Limits

- Simulators and emulators only. The Android routes haven't run on a physical device, and there is
  no route to a physical iPhone yet.
- iOS patches replace function and computed-property bodies. The builder refuses a change to a
  stored property, type, signature, conformance or initializer, or to a file in a Swift package.
- On Android the builder refuses a change to a class initializer, such as a top-level or companion
  `val`. An edit inside the composable that owns a `remember` resets that state.
- A refused edit costs the app's incremental build, an install and a relaunch, 4.8 to 6.6 s end to
  end on the two test apps in docs/liveswap.md, and navigation, `@State` and `remember` values
  start over. The fallback needs one launch through loupe with `"with"` first, so liveswap knows
  the package. `-rebuild-fallback=false`, or `?fallback=0` on one apply, answers 422 with the
  refusal instead. A patch the Android app itself rejects (409 `needsRebuild`) doesn't fall back.
- The SwiftUI redraw uses AttributeGraph internals, not API. When their layout doesn't match, the
  loader falls back to handing the hosting controllers their root view, and `report.redraw` says
  `"fallback"`.
- A rebuilt UIKit controller loses what lived only on its old view, such as a table's scroll
  position.
- A relaunch drops the loaded patches. The next apply carries every change since the baseline; on
  Android, only when the builder kept the classes that match the installed APK, and otherwise the
  apply says so in `build.warning`.
- One app per extension. A second extension on the same loupe needs its own `-name`, `-addr` and
  `-data-dir`, and its launches name it in `"with"`.
- Multi-module Android projects haven't been tried.

[docs/liveswap.md](docs/liveswap.md) has the API, the builders, the measurements behind each design
choice, and what has and hasn't run.

## License

Apache 2.0; see [LICENSE](LICENSE).
