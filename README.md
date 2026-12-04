# liveswap

A [loupe](https://github.com/bmcreations/loupe) extension that swaps code edits into a running
debug app on an iOS simulator or iPhone (SwiftUI, UIKit) or an Android emulator or phone (Kotlin,
Java, Compose) without a relaunch, and answers with a screenshot and the UI tree of the result.

You edit the app's source and call `POST /apply` with the project's directory. liveswap compiles
what changed since the installed build, hands the patch to the app, waits for the screen to settle,
and reads it back through loupe. The app carries no liveswap code, build setting or permission:
loupe loads liveswap's loader (iOS) or agent (Android) into it at launch. The one exception is a
Revyl cloud simulator, which can't load a library at launch, so the build liveswap makes for Revyl
links the loader. Your project and the local simulator and iPhone builds stay untouched.

```mermaid
flowchart LR
    you["You or an agent<br/>edit source"] -->|"POST /apply?project=dir"| ls["liveswap<br/>127.0.0.1:18492"]
    ls -->|"compile changed code"| b["builder<br/>(Swift thunk / warm Kotlin compiler)"]
    b -->|patch| ls
    app["app on simulator,<br/>emulator or Android phone"] -->|"polls for patches"| ls
    ls -->|"screenshot + UI tree"| loupe["loupe"]
    loupe -->|"launch with loader / agent"| app
    ls -->|answer| you
```

A physical iPhone doesn't poll: liveswap passes patches and reports through files in the app's
container, using loupe's `/api/app-file`. [docs/reference.md](docs/reference.md) covers how the
app reaches liveswap on each kind of device, and [docs/limits.md](docs/limits.md) lists what has
run on which.

An edit that can't be patched into a running process, such as a new `@State` property or a
changed top-level `val`, falls back to a full build, install and relaunch, and the answer says
`"fallback": "rebuild"`.

## Install

liveswap runs as a loupe extension. With loupe installed (setup is in
[loupe's Quick start](https://github.com/bmcreations/loupe#quick-start)):

```sh
loupe ext add liveswap
```

loupe fetches liveswap, builds it, starts it with itself, and from then on loads it into every app
it launches. `loupe ext remove liveswap` undoes that. To launch one app without it, pass
`"with": []` on the launch, or `-with none` on the CLI.

Building liveswap needs Go 1.26 and Python 3. Each platform also needs:

- **iOS:** Xcode with the simulator SDK. `xcodegen` too, if the app has only a `project.yml`.
- **Android:** a JDK 21 and an Android SDK with build-tools and the NDK. The app must be debuggable.

[Build prerequisites](docs/reference.md#build-prerequisites) lists where each is looked up.

## Try it on porchlight

[porchlight](https://github.com/bmcreations/porchlight) is a small app with a SwiftUI version and a
Compose version, which is what liveswap was measured on. These steps call loupe's HTTP API with
curl; an agent can make the same calls through loupe's MCP tools.

```sh
git clone https://github.com/bmcreations/porchlight && cd porchlight
P=$PWD
TOKEN=$(cat ~/Library/Caches/loupe/token)
H=(-H "Authorization: Bearer $TOKEN" -H "X-Loupe-Agent: me" -H "X-Loupe-Session: try-liveswap")
curl -sk "${H[@]}" https://localhost:18456/api/targets   # pick a target id
T=<target id>                                            # sim:<udid>, or the emulator's serial
curl -sk "${H[@]}" -X POST "https://localhost:18456/api/claims?target=$T"
```

Pass the same `X-Loupe-Agent` and `X-Loupe-Session` headers to `/apply`. When an edit falls back to
a rebuild, liveswap relaunches the app under them, and without them your own claim refuses it.

### Android emulator

```sh
cd $P/compose && ./gradlew assembleDebug      # needs ANDROID_HOME set
curl -sk "${H[@]}" -X POST --data-binary @app/build/outputs/apk/debug/app-debug.apk \
  "https://localhost:18456/api/install?target=$T"
curl -sk "${H[@]}" -X POST -d '{"action":"launch","package":"run.handset.porchlight"}' \
  "https://localhost:18456/api/input?target=$T"
```

Change `"Today"` in `compose/app/src/main/java/run/handset/porchlight/MainActivity.kt`, then:

```sh
curl -s "${H[@]}" -X POST "http://127.0.0.1:18492/apply?target=$T&project=$P"
```

The first apply starts the warm compiler and took 7.7 s on an M5 Pro; later applies took about 2 s.

### iOS simulator

```sh
cd $P/swiftui && xcodegen
xcodebuild -project Porchlight.xcodeproj -scheme Porchlight -sdk iphonesimulator \
  -destination 'generic/platform=iOS Simulator' -derivedDataPath build build
ditto -c -k --keepParent build/Build/Products/Debug-iphonesimulator/Porchlight.app Porchlight.zip
curl -sk "${H[@]}" -X POST --data-binary @Porchlight.zip "https://localhost:18456/api/install?target=$T"
curl -sk "${H[@]}" -X POST -d '{"action":"launch","package":"run.handset.porchlight"}' \
  "https://localhost:18456/api/input?target=$T"
```

Change `Text("Today")` in `swiftui/Porchlight/PorchlightApp.swift`, then apply as above.

The first iOS apply rebuilds the app with liveswap's Swift flags, reinstalls and relaunches it, and
answers `"fallback": "bootstrap"`. On a fresh Mac it also builds liveswap's Swift tooling, which
compiles swift-syntax: that first apply took about 2 minutes. Later applies hot-swap in 3 to 8 s.

A 200 answer carries the UI tree in `ui`, a screenshot at `screenshot.url`, and the time each stage
took. Release the claim when you're done:
`curl -sk "${H[@]}" -X DELETE "https://localhost:18456/api/claims?target=$T"`.

## Docs

- [docs/agents.md](docs/agents.md): calling `/apply` from an agent, and what to do with each answer.
- [docs/how-it-works.md](docs/how-it-works.md): the iOS and Android pipelines, with diagrams.
- [docs/reference.md](docs/reference.md): flags, routes, response fields, status codes, the builder
  contract.
- [docs/limits.md](docs/limits.md): which edits are patched, which rebuild, and what hasn't run.
- [docs/notes/](docs/notes/README.md): the measurements behind each design choice.

## License

Apache 2.0; see [LICENSE](LICENSE).
