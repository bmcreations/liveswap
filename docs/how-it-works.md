# How liveswap works

liveswap applies a code patch to a running debug app in one call, waits for the redraw,
and returns a screenshot plus the UI tree. It is a loupe extension with its own binary (`go build` writes
`./liveswap`), imports nothing from loupe, and reaches loupe only over HTTP
(`/api/screenshot`, `/api/ui?interactive=1`).

## One apply

The caller sends `POST /apply` with a loupe target id. liveswap runs the build command, sends the
notice it printed to the app's `/next` long poll, and waits for the app's report. Then it takes
screenshots until the screen is still and reads the UI tree. The before-shot starts with the build
and isn't waited for.

```mermaid
sequenceDiagram
    participant A as Agent
    participant L as liveswap
    participant B as Build command
    participant P as App with the loader or runtime
    participant U as loupe
    P->>L: GET /next, long poll
    A->>L: POST /apply?target=ID
    par before-shot, not waited for
        L->>U: GET /api/screenshot
    and build
        L->>B: sh -c with LIVESWAP_SEQ and LIVESWAP_PATCHES
        B-->>L: patch files in LIVESWAP_PATCHES, notice JSON as the last line
    end
    L-->>P: notice on /next
    P->>L: GET /patches/name
    Note over P: iOS: dlopen, then redraw<br/>Android: RedefineClasses, then recompose
    P->>L: POST /report
    loop until the screen is still or -settle-timeout passes
        L->>U: GET /api/screenshot
    end
    L->>U: GET /api/ui?interactive=1
    L-->>A: 200 with ui, screenshot, settle, changed and timings
```

More: [`POST /apply`](reference.md#post-applytargetloupe-target-id) and
[Builder contract](reference.md#builder-contract) in the reference,
[When the screenshot is taken](notes/screenshot-timing.md) and
[Where the time went](notes/time-budget.md) in the notes.

While the apply runs, the app shows the edit pill: liveswap opens a loupe transaction once the
before-shot is in, and the app's poll carries the pill alongside the notices. The pill comes down
before the patch is applied and stays down until the settle shots are in, then shows a check. See
[The edit pill](reference.md#the-edit-pill).

## iOS: a patch dylib per apply

The app is a Debug build with two Swift flags, `-enable-implicit-dynamic` and
`-enable-private-imports`, launched with the loader inserted. Each apply compares the app's
sources with a snapshot taken after that build, turns every changed function or computed-property
body into a `@_dynamicReplacement(for:)` member, and links them into a signed dylib. The loader
loads it and makes the edited views draw again.

```mermaid
flowchart TD
    A["baseline.sh: Debug build with -enable-implicit-dynamic and -enable-private-imports"] --> B["flags.sh: patch flags from the build log, snapshot of the compiled sources"]
    B --> C["Launch through loupe with the loader in DYLD_INSERT_LIBRARIES"]
    C --> D["POST /apply: watch.py --once compares each source with its snapshot"]
    D -->|"changed package file, deleted file or added target or package file"| R["exit 3 with refused: rebuild fallback"]
    D --> E["liveswap-thunk on each changed file in the app module"]
    E -->|"exit 2"| R
    E -->|"exit 65"| X["compile error: 422 buildFailed"]
    E -->|"exit 0"| F["Patch source: @_dynamicReplacement members"]
    F --> G["Simulator: replay swift-frontend, then clang, then sign"]
    G --> H["Notice on /next"]
    H --> I["Loader: dlsym the weak symbols, then dlopen the dylib"]
    I --> J["SwiftUI redraw: token, graph or fallback. UIKit: refresh the notice's types"]
    J --> K["POST /report"]
```

More: [iOS simulator: insert the loader](notes/ios-loader-and-flags.md) for the flags and their
size cost, [iOS real-source builder](notes/ios-real-source-builder.md) for the thunk,
[Keeping idle iOS builds fast](notes/ios-idle-builds.md) for the replay, auto-link and weak
symbols, and [SwiftUI redraw](notes/redraw-tokens.md),
[Scroll position after a full invalidation](notes/scroll-restore.md) and
[Refreshing UIKit screens](notes/uikit-refresh.md) for the redraw.

## Revyl iOS: the loader linked into the app

A Revyl cloud simulator takes no inserted library, so the Debug build links the loader and carries
it in `Frameworks/` (`baseline.sh` with `LIVESWAP_EMBED_LOADER=1`). That `.app` is installed through
loupe, and it is also the baseline patches are diffed against. The simulator reaches the Mac only
through a `revyl device tunnel`, so liveswap opens a second listener that serves the app routes and
nothing else, and registers it with loupe as `tunnelUrl`. A launch through loupe gets launch
arguments, not environment: `-LiveswapServer` with the tunnel URL and `-LiveswapLaunch` with the
launch id, which the loader reads from `UserDefaults`. From there each apply runs as on a local
simulator. An edit that needs a rebuild answers 409 `needsUpload`, because liveswap can't install a
build there. [Limits](limits.md) has the timings from a Revyl simulator.

```mermaid
sequenceDiagram
    participant L as liveswap
    participant U as loupe
    participant R as Revyl simulator
    L->>U: POST /api/extensions with tunnelUrl
    U->>L: POST /launch-spec, platform revyl-ios
    L-->>U: args and tunnel: true
    U->>R: revyl device tunnel to the tunnelUrl port
    U->>R: revyl device launch with --launch-arg
    R->>L: GET /next through the tunnel, as on a simulator
```

More: the Revyl row in [Launch through loupe](reference.md#launch-through-loupe).

## Android: warm compiler or Gradle, then RedefineClasses

The app is a debuggable APK. A launch through loupe attaches a JVMTI agent that starts the
liveswap runtime inside the app, and the runtime reaches the extension through an `adb reverse` of
an abstract socket, so the app needs no `INTERNET` permission. Each apply compiles in a warm
Kotlin compiler when it can and in Gradle when it can't. The runtime redefines the changed classes
and runs again only the Compose groups whose keys changed.

```mermaid
flowchart TD
    subgraph launch["Launch through loupe"]
        L1["loupe calls POST /launch-spec"] --> L2["Answer: agent .so for the ABI, runtime dex, reverse: liveswap"]
        L2 --> L3["loupe: adb reverse localabstract:liveswap, then attach the JVMTI agent"]
        L3 --> L4["Runtime polls /next over LocalSocket"]
        L2 --> L5["Prewarm, LIVESWAP_PREWARM=1: Gradle --debug --rerun, then start and check the warm compiler"]
    end
    subgraph build["Each apply: watch.py --once"]
        E["Edited sources"] --> Q{"Java, inline, value class or JvmMultifileClass? File added or deleted? Build file changed? No warm compiler?"}
        Q -->|"yes"| G["Gradle"]
        Q -->|"no"| W["Warm compiler: changed .kt files into the overlay, then D8"]
        W -->|"compile fails or a class API differs"| G
        W --> K{"Class initializer changed?"}
        G --> K
        K -->|"yes"| R["exit 3: rebuild fallback"]
        K -->|"no"| N["groupkeys.py: changed startRestartGroup keys, notice on /next"]
    end
    L4 --> N
    N --> X["Runtime: ClassInjector for new classes, one RedefineClasses for the rest"]
    X --> Y["invalidateGroupsWithKey, or simulateHotReload when there are no keys"]
    Y --> Z["Frame commit with every Recomposer idle, 100 ms with no commit, then POST /report"]
```

More: [Android: attach the agent](notes/android-attach.md) for the agent and runtime,
[Android warm compiler](notes/android-warm-compiler.md) for the routing and its timings, and
[Keeping Compose state on Android](notes/compose-state.md) for the group keys.

## Apply outcomes

The status codes and their fields are in the
[`POST /apply` table](reference.md#post-applytargetloupe-target-id).

```mermaid
flowchart TD
    A["POST /apply"] --> B{"target given?"}
    B -->|"no"| B1["400 badRequest"]
    B -->|"yes"| C{"Another apply running?"}
    C -->|"yes"| C1["409 busy"]
    C -->|"no"| D{"App polled /next within -poll-window?"}
    D -->|"no"| D1["409 appNotPolling, nothing built"]
    D -->|"yes"| E{"Build command"}
    E -->|"failed, timed out or no JSON"| E1["422 buildFailed"]
    E -->|"exit 3 with refused"| F{"Fallback on?"}
    F -->|"no"| F1["422 buildFailed with refused"]
    F -->|"yes"| G{"Launch through loupe recorded on this target?"}
    G -->|"no"| G1["409 noLaunch"]
    G -->|"yes"| H{"Full build with LIVESWAP_REBUILD=1"}
    H -->|"failed"| H1["422 rebuildFailed, device and baseline unchanged"]
    H -->|"built"| I{"Install and launch through loupe"}
    I -->|"refused"| I1["502 installFailed or launchFailed"]
    I -->|"launched"| J{"Start report within -relaunch-timeout?"}
    J -->|"no"| J1["504 noStartReport"]
    J -->|"yes"| J2["200 with fallback: rebuild and state: reset"]
    E -->|"exit 0 with a notice"| K["Notice on /next"]
    K --> L{"App's report for this seq"}
    L -->|"none within -report-timeout"| L1["504 noReport"]
    L -->|"ok: false"| M{"iOS: dlopen error on an autolink: false patch, or missingWeak?"}
    M -->|"yes"| M1["Build again with LIVESWAP_AUTOLINK"]
    M1 -->|"once"| K
    M -->|"no"| M2["409 needsRebuild"]
    L -->|"ok"| N{"Settle screenshots and UI tree from loupe"}
    N -->|"failed"| N1["502 loupeError, patch is on the device"]
    N -->|"read"| N2["200 hot swap"]
```

Not drawn: when a fallback's install or launch failed, the next apply runs the fallback again
before anything else, or answers 409 `rebuildPending` with the fallback off. More:
[Rebuild fallback](reference.md#rebuild-fallback) in the reference and
[Rebuild fallback runs](notes/rebuild-fallback.md) in the notes.
