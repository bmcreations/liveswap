# liveswap

liveswap applies a code patch to a running debug app in one call, waits for the redraw,
and returns a screenshot plus the UI tree. It is a loupe extension with its own binary (`go build` writes
`./liveswap`), imports nothing from loupe, and reaches loupe only over HTTP
(`/api/screenshot`, `/api/ui?interactive=1`).

It replaces an earlier prototype's `server.py` and serves the routes its debug apps already poll, unchanged:
`GET /seq`, `GET /next` (long poll), `GET /patches/<name>`, `POST /report`. `POST /publish` is
the one protocol route that now needs loupe's token (see Authentication); the polling routes
don't.
Default port 18492. It listens on `127.0.0.1` only (loupe's `docs/extensions.md`, "Security model"),
so how the app reaches it depends on where the app runs:

- Android emulator: `10.0.2.2:18492`, the address the emulator is generally configured to use for
  the host's loopback. The probe run under "Android: attach the agent" reached a second extension
  instance at `10.0.2.2:18493` from a Pixel 7a API 36 emulator.
- iOS simulator: `127.0.0.1:18492`. Observed to reach the host's listeners; not a documented
  guarantee.
- Physical Android device: run `adb reverse tcp:18492 tcp:18492`, then the app polls
  `127.0.0.1:18492`. `adb reverse` is the route this doc uses (`ssh -R` or a relay would also
  work), and the app's poll URL must point at `127.0.0.1` for it.

An app whose debug client hard-codes another base URL, such as a VPN address, won't reach a
loopback-only listener until that URL changes. Until then, `-addr` can be set to the app's
hard-coded address, but only if this host currently owns that address; a host can't bind an
address it doesn't have. If it doesn't, the fix is to point the client at `127.0.0.1` and use
`adb reverse`. In that mode the polling routes (`/seq`, `/next`, `/patches/`, `/report`, `/healthz`) are reachable from
that network without a token; only `/apply`, `/publish` and `/shots/` still need it.

Those addresses are for an app that carries its own liveswap client. An app launched through loupe
with `"with":["liveswap"]` needs none of this; see "Launch through loupe".

**One app per instance.** The protocol carries no device identity, so every app that polls the
port gets every patch. Run one extension, with one build command, per app.

**One instance per name.** The extension registers with loupe under `-name`, `liveswap` by
default. Loupe keeps one registration per name, so a second instance with the same name replaces
the first's registration, and each renewal, every 30 s, takes it back. A launch with
`"with":["liveswap"]` then reaches whichever registered last. A second instance needs its own
`-name`, `-addr` and `-data-dir`, and its launches name it in `"with"`. The Android socket that
`adb reverse` maps is named after `-name` too.

## Run

`<src>` below is this liveswap checkout: `go build` runs there, and `ios/` and `android/` are in
it. `<checkout>` is the app's.

```sh
go build
./liveswap -addr 127.0.0.1:18492 -build-dir /path/to/app \
  -build-cmd 'python3 <src>/android/builder/watch.py --once --project /path/to/app --module :feature:chat --src feature/chat/src/main'
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `-addr` | `127.0.0.1:18492` | Listen address. Keep it on loopback |
| `-build-cmd` | required | Run with `sh -c` in `-build-dir` |
| `-build-dir` | `.` | The app repo |
| `-loupe` | `https://localhost:18456` | Loupe base URL; certificates are not verified |
| `-token` | `LOUPE_TOKEN`, then `~/Library/Caches/loupe/token` | Loupe's token; also the token `POST /apply`, `POST /publish` and `GET /shots/` require |
| `-data-dir` | `~/Library/Caches/loupe/liveswap` | Patches, screenshots, and the loaders and agents built for `/launch-spec` |
| `-src` | the source directory the binary was built from | Holds `ios/` and `android/`, which `/launch-spec` builds from |
| `-build-timeout` | 180s | A cold Gradle daemon takes 20s or more |
| `-report-timeout` | 20s | Wait for the app's `patch` report |
| `-poll-window` | 5s | An app with no `/next` poll this recent is "not polling" |
| `-settle-timeout` | 2.5s | After the report, screenshot until the screen is still or this passes; 0 takes one shot |
| `-settle-quiet` | 100ms | Still means no shot has changed for this long. A shot that takes longer than the window (simctl, adb) settles on two equal shots in a row, as before; fast shots (simcap) wait the window out. 0 settles on any two equal shots |
| `-settle-trace` | false | Bench only: shoot to `-settle-timeout` and record each shot's time and whether it changed, as `settle.timeline` |
| `-name` | `liveswap` | The name it registers with loupe, that a launch puts in `"with"`, and the Android socket's name |
| `-rebuild-fallback` | true, or false when `LIVESWAP_REBUILD_FALLBACK=0` | Build, install and relaunch the app when the builder refuses an edit; see "Rebuild fallback" |
| `-rebuild-timeout` | 20m | The fallback's full build |
| `-relaunch-timeout` | 2m | Wait for the relaunched app's first report |

`/seq` is seeded from Unix time, so it is unique per process (iOS loads `Live_<seq>` modules) and
an Android app that reads it at launch skips patches from an earlier run.

## Launch through loupe

A registered extension lets one loupe launch load the iOS loader or the Android agent, so the app
carries no liveswap code, build setting or permission. Loupe takes `with` from v0.5.0.

Every loupe call needs its token, and an agent names itself with `X-Loupe-Agent` and
`X-Loupe-Session` (loupe's `docs/agent-api.md`). `-k` skips checking loupe's local certificate, as
liveswap itself does. Claim the device before you install or launch, so another agent's input
can't land on it meanwhile, and take its target id from `/api/targets`: `sim:<udid>` for a
simulator, the serial for an Android device.

```sh
TOKEN=$(cat ~/Library/Caches/loupe/token)
H=(-H "Authorization: Bearer $TOKEN" -H "X-Loupe-Agent: me" -H "X-Loupe-Session: liveswap-1")
curl -sk "${H[@]}" https://localhost:18456/api/targets
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/claims?target=<target>"
curl -sk -X POST "${H[@]}" "https://localhost:18456/api/input?target=<target>" \
  -d '{"action":"launch","package":"<package or bundle id>","with":["liveswap"]}'
```

The extension registers itself with `"launch": true` at start and every 30 s, inside loupe's 90 s
expiry. On a launch that names it, loupe calls its `POST /launch-spec` with the target and acts on
the answer:

| Target | The extension answers | Loupe |
| --- | --- | --- |
| iOS simulator | `env`: `DYLD_INSERT_LIBRARIES`, the loader built for that simulator, and `LIVESWAP_SERVER`, the listen address | Launches with them as `SIMCTL_CHILD_*`, the loader joined with the camera shim when one is staged. A running app is relaunched |
| Android | The agent `.so` for the device's ABI, the runtime dex, options `runtime=@dex,server=local://liveswap`, and `reverse: liveswap` | Runs `adb reverse localabstract:liveswap tcp:<port>` on every launch, then attaches the agent once the app is up, unless its `.so` is already in the process's maps |

On Android the runtime reaches the extension over that abstract socket with `LocalSocket`, so the
app needs no `INTERNET` permission. In an app without it, a TCP socket to the reverse failed with
EPERM and the local socket connected. The app must still be debuggable; loupe answers 400 for one
that isn't. Loupe's side, with its error codes, is in loupe's `docs/agent-api.md` and
`docs/extensions.md`.

Each platform needs one Debug build installed first, and the extension runs with that platform's
builder. Start the extension before the launch, since loupe asks it for the launch spec. The
commands below use `TOKEN` and `H` from the block above.

**iOS simulator.** `ios/thunk/build.sh` builds `liveswap-thunk` and prints its path; the first
build compiles swift-syntax and takes about 2 minutes. `ios/builder/baseline.sh <checkout> <module>
<sdk> <xcodebuild args>` builds the app's Debug configuration with the Swift flags on the
`xcodebuild` line, runs `flags.sh`, and prints the `.app` path. Loupe installs a zipped `.app`:

```sh
cd <src>
export LIVESWAP_THUNK=$(ios/thunk/build.sh)
ios/builder/baseline.sh <checkout> <Module> iphonesimulator -project <X>.xcodeproj -scheme <Scheme>
ditto -c -k --keepParent \
  <checkout>/.build/liveswap/dd-iphonesimulator/Build/Products/Debug-iphonesimulator/<Module>.app /tmp/<Module>.zip
curl -sk -X POST "${H[@]}" --data-binary @/tmp/<Module>.zip \
  "https://localhost:18456/api/install?target=sim:<udid>"
LIVESWAP_PROJECT=<checkout> LIVESWAP_MODULE=<Module> LIVESWAP_SDK=iphonesimulator \
  ./liveswap -build-dir <checkout> -build-cmd 'python3 <src>/ios/builder/watch.py --once -'
```

The iOS builder takes its settings from the extension's environment:

- `LIVESWAP_PROJECT`: the app's checkout; the builder keeps its state in its `.build/liveswap`.
  It defaults to the working directory, which is `-build-dir`.
- `LIVESWAP_MODULE`: the app target's Swift module name, the `<Module>` given to `baseline.sh`.
  Required.
- `LIVESWAP_SDK`: `iphonesimulator` for a simulator. The default is `iphoneos`.
- `LIVESWAP_THUNK`: the path `ios/thunk/build.sh` printed.

The argument after `--once` is the codesign identity for each patch, and `-` signs it ad hoc.

**Android.** Gradle and the extension each need a JDK: set `JAVA_HOME` to a JDK 21 home in the
shell that runs Gradle and in the one that starts the extension. On a launch the extension builds
the agent, which needs the JDK's `jvmti.h`, and the runtime with its `javac`, and the builder runs
the JDK's `javap`. JDK 21 is the version these runs used. Loupe installs the debug APK as it is:

```sh
export JAVA_HOME=<a JDK 21 home>
(cd <checkout> && ./gradlew assembleDebug)
curl -sk -X POST "${H[@]}" --data-binary @<checkout>/app/build/outputs/apk/debug/app-debug.apk \
  "https://localhost:18456/api/install?target=<serial>"
cd <src>
./liveswap -build-dir <checkout> \
  -build-cmd 'python3 <src>/android/builder/watch.py --once --module app --src app/src/main/java'
```

`--project` defaults to the working directory, which is `-build-dir`.

This ran on a fresh clone of a sample app (one chat screen written in both SwiftUI and Compose, not
included here) against a separate loupe server. Each platform got one launch and
one apply that changes a caption, after a message had been sent:

| Device | Launch | Apply | Result |
| --- | --- | --- | --- |
| An iPhone 18 Pro simulator, iOS | 200, new pid | 200, build 5274 ms (first, cold) | Caption in `/api/ui`, sent message kept |
| An API 36 emulator (`emulator-5554`), APK without `INTERNET` | 200, `attached: true`, reverse set | 200, build 3442 ms | Caption in `/api/ui`, sent message kept |

That run registered the extension from a loop calling `POST /api/extensions`. Self-registration
came after it. Run alone against the same loupe server, the extension showed in `/api/extensions` with
`"launch": true` and was still there 100 s later, past loupe's 90 s expiry, and the Android run
under "Builder contract" launched through it.

## Teardown

Four things outlive the extension's process:

- **The Android warm compiler.** It runs detached, in its own session, so it outlives the
  extension; its parent pid is 1. It exits after 30 idle minutes. Its pid is in
  `<checkout>/build/liveswap/<module>-warm.pid`, with `:` in a module path written `_`
  (`:feature:chat` is `feature_chat`), and `pgrep -fl Warm.java` lists every one running.
- **The Android socket reverse**, `adb reverse localabstract:liveswap`, which loupe sets on each
  launch. The socket is named after `-name`.
- **The registration.** The extension doesn't deregister. It renews every 30 s and loupe drops an
  entry 90 s after its last renewal, so it stays in `/api/extensions` for 60 to 90 s after the
  extension stops. `DELETE /api/extensions?name=liveswap` (or the `-name` it ran with) removes it
  at once.
- **The claim** on the device.

```sh
kill <liveswap pid>                                   # or Ctrl-C where it runs
kill $(cat <checkout>/build/liveswap/<module>-warm.pid)
adb -s <serial> reverse --remove localabstract:liveswap
curl -sk -X DELETE "${H[@]}" "https://localhost:18456/api/extensions?name=liveswap"
curl -sk -X DELETE "${H[@]}" "https://localhost:18456/api/claims?target=<target>"
```

The app keeps the loader or agent, and every patch it loaded, until it is relaunched without
`"with":["liveswap"]`.

## Keeping Compose state on Android

The runtime used to recompose with `HotReloaderKt.simulateHotReload`, which disposes the
composition. Only `rememberSaveable` state survived, so a sent message in the sample app, held in a
plain `remember`, was gone after the first apply.

Now `android/builder/groupkeys.py` reads the `startRestartGroup` keys out of each changed class
with `javap`, comparing it to the baseline or the last patched copy, and the runtime calls
`HotReloaderKt.invalidateGroupsWithKey` for those keys only. Those groups run again with the new
code and keep their remembered values. With no keys the runtime falls back to
`simulateHotReload`. A change to a class initializer (a top-level or companion `val`, an object's
fields) is refused with exit 3, because that code runs only when the class loads; see "Rebuild
fallback". Only a class that already had an initializer is checked: a file's first top-level
`val` adds one, and the builder lets it through as a patch, with no fallback. `RedefineClasses`
can't add a method, so the app is likely to reject it with 409 `needsRebuild`, but that case
hasn't been run.

On that API 36 emulator five demo edits and six edge cases kept the sent message. An edit inside
the composable that owns the `remember` still resets it, since that group is the one that runs
again.

## Builder contract

The build command runs with `LIVESWAP_SEQ` (this patch's sequence number) and `LIVESWAP_PATCHES`
(the directory the extension serves `/patches/` from). It writes its patch files there and prints
the notice JSON as the last line of stdout: everything the app's `/next` expects except `seq`.
A non-zero exit, a timeout or a last line that is not JSON is a build failure.

An edit the builder can't patch is refused with exit 3 and a last line of
`{"refused": [{"file", "line", "reason"}]}`, where `line` may be missing. Only that pair counts as a
refusal; any other failure, a compile error included, is answered 422 as before. With
`LIVESWAP_REBUILD=1` the command builds the whole app instead of a patch and prints
`{"install": <path>, "buildMs": ...}` last: a zipped `.app` on iOS (`watch.py` runs `baseline.sh`
again with the arguments its last run recorded in `.build/liveswap/baseline-<sdk>.args`), the
debug APK on Android (`<module>:assembleDebug`). A failed build leaves the baseline alone:
`baseline.sh` replaces its snapshot only after `xcodebuild` succeeds, and the Android builder takes
the new APK's classes as its baseline when the relaunch brings a new `LIVESWAP_LAUNCH`.

After the extension has answered a `/launch-spec`, builds also get `LIVESWAP_LAUNCH`, which changes
on every answer. A new value means a new app process that runs the installed build with no patches,
so the builder drops what it saved about earlier patches. The Android builder then takes the
classes that match the installed APK as its baseline: the classes directory when nothing has
compiled into it since the APK was built, or else the copy of it the builder kept the last time it
did match that APK (`<module>-classes-apk`). With neither, it takes the classes directory as it is,
and every apply in that launch carries a `warning` that edits compiled since the install won't be
patched.

The check compares the newest class file's mtime with the APK's, and runs only when the builder
takes a new baseline: on a new `LIVESWAP_LAUNCH`, or when it has no saved state. So neither a
reinstall alone nor `assembleDebug` alone clears the warning: after a compile that rewrote the same
bytes, Gradle finds the APK up to date and leaves its mtime alone. Make the APK newer than the
classes (run `assembleDebug`; if it is up to date, delete the APK under `build/outputs/apk/debug`
and run it again), install it, and launch through loupe again.

The iOS builder forgets the last patch's sources. Without a launch through loupe
`LIVESWAP_LAUNCH` is unset and state is kept.

Before this, the Android builder kept diffing against the previous process's patches. With the
state of an earlier caption edit saved, a clean APK reinstalled and launched, and the same edit
made again, the apply answered 200 and the caption didn't show. With `LIVESWAP_LAUNCH` the same
steps showed it, and a second edit in that launch showed with the first still in place (the
API 36 emulator above, `emulator-5554`, the sample app). The iOS side has not run live.

Builds also get `LIVESWAP_APPLIED`: the highest seq the app has reported `ok` for, or `0` before
the first. The extension records it when the report arrives, so a report that lands after its
`/apply` answered 504 still counts. The Android builder moves its baseline on with every build, so
a build the app never loaded (a refused redefine answered 409, a lost report, a dropped connection)
leaves no diff behind, and a retry with no new edit used to send the classes with no group keys:
the app answered `recompose: none` and the edit never showed. The builder now keeps each build's
group keys until `LIVESWAP_APPLIED` reaches its seq and adds them to every notice until then; the
notice's `unconfirmed` lists the seqs it added. Re-sent keys recompose groups that already show
the change, which costs a recompose and keeps their state. Run by hand, without the variable,
every build counts as applied. `android/builder/watch_test.py` covers this with Gradle, d8 and
javap stubbed; it has not run on a device.

## Authentication

`POST /apply` runs the build command and publishes the patch into a running app; `POST /publish`
publishes a patch without building. Both, and `GET /shots/`, require `Authorization: Bearer <loupe token>`, the same form loupe's API takes. The token is
the one liveswap loaded at startup (see `-token`). A missing or wrong token gets 401 with
`{"error": ...}`. If liveswap has no token at all, all three answer 401 for every
request, including one with an empty bearer.

`GET /shots/` takes the same token. The app never requests screenshots; the caller of `/apply`
does, through `screenshot.url`, and it already sends the token. The gate keeps screenshots from
browser pages, other local users and, when `-addr` is bound off loopback, network peers. It does
not stop a process running as the same user, which can read the token file or the shot files
directly. `/patches/` lists its directory too and stays open because the app has no token.

`/seq`, `/next`, `/patches/` and `/report` take no token: the app polls them and sends none.
`/healthz` takes none either because it is a health check; it returns only `ok` and `polling`.
`POST /launch-spec` takes none because loupe calls it without credentials. It builds the loader or
agent for the target it names, at most once per key, and answers file paths, so any local process
can make it build.

```sh
curl -X POST "http://127.0.0.1:18492/apply?target=<id>" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  -H "X-Loupe-Agent: claude" -H "X-Loupe-Session: $SESSION"
```

Call liveswap directly. It registers with loupe, so `/api/ext/liveswap/` reaches it, but the proxy
strips `Authorization` before forwarding, so `/apply` routed through it always gets 401.

## `POST /apply?target=<loupe target id>`

Send `X-Loupe-Agent` and `X-Loupe-Session`; they are passed to loupe, so the agent's claim stays
its own. The extension has no claim logic. One apply runs at a time.

| Status | `code` | Meaning |
| --- | --- | --- |
| 200 | | Applied; `ui` inline, `screenshot.path` and `screenshot.url` (served at `/shots/`, token required), `settle` (`stable`, `shots`, `settleMs`), `changed` |
| 400 | `badRequest` | No `target` |
| 409 | `appNotPolling` | No `/next` poll in `-poll-window`; the build was not run |
| 409 | `busy` | Another apply is running |
| 409 | `needsRebuild` | The app reported `ok:false`; `error` and `report` carry its reason |
| 409 | `noLaunch` | The builder refused the edit and no launch through loupe has named this extension, so there is no package to relaunch |
| 409 | `rebuildPending` | With the fallback off: the last fallback built the app but didn't finish installing or launching it |
| 422 | `buildFailed` | `output` has the compiler output; nothing was published. With the fallback off, a refused edit lands here too, with `refused` |
| 422 | `rebuildFailed` | The fallback's full build failed; `output` has its output, and the app and the baseline are unchanged |
| 502 | `installFailed`, `launchFailed` | Loupe refused the fallback's install or launch |
| 502 | `loupeError` | The patch is on the device, the screenshot or tree read failed |
| 504 | `noReport` | The app sent no report for this seq |
| 504 | `noStartReport` | The relaunched app sent no start report in `-relaunch-timeout` |

A 200 carries `seq`, `buildMs`, `applyMs`, `uiMs` (the `/api/ui` read), `compareMs` (the
before/after pixel check), `totalMs`, `report` (the app's own fields), `timings` (`downloadMs`,
`redefineMs`, `recomposeMs`, ... when the app reports them) and `build` (the notice). An iOS
`report` also has `refreshMs`, the time the loader spent refreshing the screen, `uikit`, what it
rebuilt, redrew or reloaded (see "When the screenshot is taken"), `scrollsRestored`, how many
scroll views it put back after SwiftUI moved them in the refresh, and `scrollsWaiting`, how many
off-screen scroll views, such as one on another tab, it will put back when they are shown, and
`redraw`: `token` when only the edited views' bodies ran again, `graph` when every body did, and
`fallback` when the graph wasn't reached. A `graph` or `fallback` report on a loader with tokens
says why in `fullBecause`, and a `token` report counts the token reads in `tokenReads` (see "Redrawing
only the edited views"). It carries
`beforeLate: true` when the before-shot wasn't compared, and `autolinkRetry` (the first attempt's
`seq`, `buildMs` and `error`) when an iOS patch was built a second time with auto-link; see
"Keeping idle iOS builds fast".

## Rebuild fallback

Some edits can't go into a running process: on iOS anything outside a function or
computed-property body (see "iOS real-source builder"), on Android a changed class initializer.
The builder refuses those (see "Builder contract"). Instead of answering 422, `/apply` then:

1. runs the build command with `LIVESWAP_REBUILD=1`, which builds the whole app from the current
   source, so this edit and any earlier ones are in it;
2. installs the result through loupe's `POST /api/install`;
3. on Android, terminates the app, because a launch with `with` leaves a running Android app
   alone;
4. launches it through `POST /api/input` with `{"action":"launch","package":…,"with":[<name>]}`,
   the package taken from the last `/launch-spec` loupe sent;
5. waits for the new process's start report (iOS `baseline`, Android `attach`) and a `/next` poll
   after it, then takes the screenshot and the UI tree as for a patch.

The answer is 200 with `"fallback": "rebuild"`, `refused` (each `file`, `line` and `reason`),
`reason` (the first as `file:line: reason`), `pid` (the new process), `rebuild` (`buildMs`,
`installMs`, `launchMs`), `build` (what the full build printed), `start` (the new process's start
report), `state: "reset"` and a `note`.
`buildMs` is the patch build that found the refusal. The relaunch starts the app over: navigation,
`@State` and `remember` values and scroll positions are gone. The new build is the baseline, so
the next edit is a hot swap against it.

The install and launch forward the apply's `X-Loupe-Agent` and `X-Loupe-Session`, so they run
under the caller's claim. The fallback runs to the end even if the caller disconnects: once the
full build has replaced the builder's baseline, stopping would leave the device on the old build.
If the install or launch fails, the next apply runs the fallback again before anything else; with
the fallback off it answers 409 `rebuildPending`. A compile error in the full build answers 422 `rebuildFailed` and
leaves the device and the baseline as they were.

`-rebuild-fallback=false` turns it off for the process, and `/apply?…&fallback=0` for one apply;
both answer 422 `buildFailed` with `refused`, as before.

A compile error is never a refusal. The thunk checks that the edited file parses first, so a
dropped brace is answered with the parser's error (exit 65) rather than read as a change outside a
body. On Android the refusal check runs only after the compile succeeds.

Run on 2026-11-30 through a stock loupe, with liveswap before its first public commit.
iOS: an iPhone 17 simulator (iOS 27.2) and a heavy SwiftUI dashboard app (not included here). Android: the `Pixel_7a_API_36` emulator
and a one-screen Compose app (AGP 9.5.3, Kotlin 2.4.21). Each step was one `/apply`:

| Step | iOS | Android |
| --- | --- | --- |
| Edit a body | 200 hot swap, pid unchanged | 200 hot swap, pid unchanged |
| Refused edit: a new `@State` used in the body; a changed top-level `val` | 200 `fallback`, `SmallScreen.swift:4`, pid 50417 → 54438, build 2,902 ms, install 280 ms, launch 2,258 ms, total 6,588 ms, new text on screen | 200 `fallback`, `MainActivity.kt:21`, pid 8011 → 8317, build 2,133 ms, install 221 ms, launch 1,198 ms, total 4,820 ms, new text on screen |
| Edit a body again | 200 hot swap against the new build, pid unchanged | 200 hot swap, pid unchanged |
| A misspelled identifier; a dropped brace | 422 `buildFailed` with swiftc's error, and with the thunk's syntax error; no rebuild, pid unchanged | 422 `buildFailed` with kotlinc's errors; no rebuild, pid unchanged |
| `fallback=0`, a new stored property; a changed `val` | 422 `buildFailed` with `refused`, pid unchanged | 422 `buildFailed` with `refused`, pid and APK unchanged |

The builds are incremental: Xcode and Gradle had built the same app minutes before, and
`xcodebuild` took 2,781 ms of the iOS build. On a larger app the build step takes what its
incremental build takes. Also on iOS: a refused edit with a type error elsewhere in the file
answered 422 `rebuildFailed` with swiftc's error, the pid and the baseline snapshot unchanged, and
the next body edit hot-swapped against the old baseline. On Android a new companion object `val` and then a
change to it each fell back (pids 8317 → 8620 → 8913).

## Where the time went

Every `/apply` past the `target` and `busy` checks, failed or not, appends one row to
`applies.jsonl` in `-data-dir`: `status`, `code`, `seq`, the stages above, `settle`, `changed`,
`timings`, and `buildTimings`, the notice's numeric `*Ms` fields (`compileMs`, `dexMs`, `signMs`,
whatever the builder prints). The tree, the compiler output and the report body stay out.

A benchmark harness, not included here, drove sets of applies and read min, median and max per
stage from these rows. Before each apply it ran a command that changed the patched source, so each
build compiled a real change. Without one, every apply rebuilds the same source, which an
incremental builder can skip.

`changed` says whether the screen after the apply differs from one taken while the build ran, and is
absent when either shot did not decode. A 200 with `changed: false` means the patch loaded and the
app redrew with the same pixels: the patched code is not on screen, or does not run until something
calls it. The status bar counts, so a clock that ticks during the apply reads as a change.

The before-shot starts with the build and isn't waited for. One that returns after the patch was
published may already show it, so it isn't compared: `changed` is absent and the response says
`beforeLate: true`. A simulator screenshot through loupe took about 400 ms on an iPhone 18 Pro
simulator, longer than a warm iOS build, which is where this shows up. Before this check, three of
four 200–330 ms iOS builds read `changed: false` although the bubble had changed colour in the
recording.

## Builders

- Android: `android/builder/watch.py --once --project <checkout>`. Its
  baseline, cumulative class set and group-key history persist in
  `<checkout>/build/liveswap/<module>.json`. With no state, or on a new launch, the baseline is
  the classes that match the installed APK. The notice carries `warning` when the classes
  directory is newer than the APK and no copy that matches it was kept; "Builder contract" says
  how to clear it.
- iOS: `ios/builder/watch.py --once <identity>` builds the patch for `LIVESWAP_SEQ`. For a
  simulator, set `LIVESWAP_SDK=iphonesimulator` and pass `-` to sign ad hoc; the app must be a
  Debug build for the simulator, with its flags recovered by `flags.sh` from that build's log.
  `flags.sh` also snapshots the sources the build compiled. While that snapshot exists the patch
  comes from the app's own edited files through `liveswap-thunk` (set `LIVESWAP_THUNK` to its path), not
  from `Live.swift`; see "iOS real-source builder".

## Android warm compiler

On Android, `watch.py --once` compiles in a warm compiler whenever it can, and runs Gradle when it
can't. The warm compiler is a JVM per module (`builder/warm/Warm.java`) that keeps the Kotlin compiler
and D8 loaded and listens on a 0600 unix socket next to the builder state, or in the temp directory
when that path is longer than a unix socket path allows (104 bytes on macOS). It compiles only the
`.kt` files whose contents changed since Gradle last ran, into
`build/liveswap/<module>-overlay`, never into Gradle's classes directory. D8 targets the debug
APK's `minSdkVersion`, read with `aapt2 dump badging` once per APK build, or API 29 when there's no
APK or no `aapt2`.

How it starts:

1. When loupe launches the app with `"with":["liveswap"]`, the extension answers `/launch-spec` and
   then runs the builder in the background with `LIVESWAP_PREWARM=1`. The prewarm takes the new
   launch's baseline first, so an edit saved after the launch is never mistaken for installed code.
   If a checked warm compiler already serves the current classes, it stops there. Otherwise it runs
   the module's compile task with `--debug --rerun`: right after an install the task is up to date,
   and an up-to-date task logs no compiler arguments. The module's compiler arguments and compiler
   classpath come from that log's `Kotlin compiler args` and `Kotlin compiler classpath` lines, so
   the plugin options, JVM target and friend paths are Gradle's own. If a source changed during that
   Gradle run, the prewarm runs it again and restarts the warm compiler from the second run.

   An apply that arrives during a prewarm waits for it (`prewarmWaitMs` in the response), and a
   launch during a prewarm runs another one after it. A failed prewarm is only logged; each prewarm
   adds a row to `prewarm.jsonl` in the data directory. Without a launch through loupe there is no
   prewarm, and the first apply runs Gradle with `--debug` itself.
2. The warm compiler starts detached, in its own session with its output sent to
   `<module>-warm.log`, so it outlives the build's process group when the extension kills a
   timed-out build. It exits after 30 idle minutes.
3. It compiles the files that Gradle run compiled and compares each class byte for byte with Gradle's
   output. It compiles copies of those sources and compares against a copy of the classes, both
   taken when it starts, so an edit saved during the check can't fail it. If a source changed while
   Gradle ran, a failed check restarts the warm compiler on the next Gradle run instead of leaving
   it unused. Source hashes are taken before Gradle runs, so an edit saved during the run is
   compiled by the next apply. Applies use it only after that check writes `ok` to
   `<module>-warm.verify`. It then runs up to 20 throwaway rounds of compile and D8 on the same
   files, each only after 1.5 s with no request, so the JIT warm-up happens between applies. An
   apply that arrives mid-round waits for that round; the longest wait seen was 191 ms.

An apply goes to Gradle (`compiler: "gradle"` and `gradleReason` in the notice) when:

- an edited file is Java, or contains `inline`, a `value class`, or `@file:JvmMultifileClass`, since other files
  compile those into themselves;
- a compiled class's API differs from the previous one: its header, non-private members, inner
  classes or `@kotlin.Metadata`;
- a `.kt` or `.java` file was added or deleted, or a build file (`settings.gradle*`, `build.gradle*`,
  `gradle.properties`, `local.properties`, `gradle/libs.versions.toml`) changed;
- the compile fails, or no warm compiler answers.

A Gradle run wipes the overlay and records new source hashes, so later warm compiles start from
that run's output.

Measured on a Pixel 7a emulator (`emulator-5554`, API 36) with the sample app (one 309-line
`MainActivity.kt`), launched with `"with":["liveswap"]`. The prewarm was ready 4.9–5.6 s after the
launch: Gradle 1.6–2.3 s, then the check 3.2–3.3 s. Edit to screen runs from saving the file and
calling `/apply` to the first frame of a loupe recording that shows the edit.

| Apply | `buildMs` | Edit to screen |
|---|---|---|
| First after a fresh install, 20 s after the prewarm was ready | 567 | 644 ms |
| First after a fresh install, 0–3 s after the prewarm was ready | 1505–1600 | not recorded |
| Five more edits | 401–571 | 489–647 ms |

Every apply used the warm compiler and its edit showed. An apply within a few seconds of the
prewarm pays for the JIT, since its warm-up rounds haven't run yet. An edit saved 0.3 s after
loupe's launch call returned, while the prewarm's Gradle ran, is the slow case: its apply waited
7.4 s for the prewarm, which ran Gradle twice, and took 8.9 s in all, where an apply that ran
Gradle itself took about 5.5 s before the prewarm existed. `/apply` returns 600–750 ms after the screen changes, mostly because it waits
for the UI to settle and reads the UI tree to check the edit (410 and 223 ms in one apply).

In a warm build, the Kotlin compiler takes 260–400 ms, D8 60–80 ms, the class comparison 30–50 ms
and Python start-up about 40–70 ms. Run back to back on this file, the compiler levels off at
250–300 ms after about 20 rounds. By its `-Xdump-perf` report, about two thirds of that is
analysis and FIR-to-IR conversion, and the Compose plugin is on the stack in 15–17% of the compiler's CPU samples.

Across launches with no rebuild, each first apply showed every edit since the install: after a plain
relaunch, after an edit saved while the app was stopped, and after a prewarm whose Gradle run had
compiled edits into the classes directory. With the kept copy deleted, the apply after the next
relaunch carried the `warning`.

## iOS real-source builder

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
files into one digest. The loader uses them to refresh UIKit screens (see "When the screenshot is
taken").

`watch.py` drives it. `watch.py --baseline <log>` (run by `flags.sh`) copies every source file the
log's `SwiftFileList`s name, plus every `.swift` under a top-level directory with a
`Package.swift`, into `.build/liveswap/baseline-<sdk>` with each file's module. Package files are
taken from the tree, not the log, because an incremental build skips up-to-date packages. Run it
right after the build, since an edit made in between counts as baseline. A build then compares
each file with its copy and runs `liveswap-thunk` on every changed file in the app module. A changed package
file, a deleted file, or a thunk refusal is a refusal: exit 3 with the `refused` list (see
"Builder contract"), which starts the rebuild fallback. If another changed file fails to compile,
the build fails with that error instead and nothing falls back. The patch covers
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

### Keeping idle iOS builds fast

A simulator build replays the two jobs the driver planned once, saved under
`.build/liveswap/plan-<sdk>`: `swift-frontend`, then `clang` to link. On an iPhone 18 Pro simulator
with the sample app, a build made within 10 s of the previous one took about 255 ms: 8 ms in
`liveswap-thunk`, 101 ms compiling, 131 ms linking, 13 ms signing. After 20 s or more with no build it took
730–800 ms, the same from 20 s to 160 s. The compile then took about 470 ms of wall time for 190 ms
of CPU, with about 6,400 page faults and no disk reads: `swift-frontend` mapping its own files back
in after something in macOS dropped them. What drops them isn't known.

Two changes take that time back:

- **The extension keeps the toolchain mapped.** A build that makes a plan saves, in
  `toolchain.json` beside it, the files a replay loads: each job's tool and `ld`, their `@rpath`
  libraries, and every file in the plan's module map. For the sample app that is 175 files, 460 MB. The
  notice carries the list as `toolchainFiles`; the extension takes it out before publishing and maps
  each file read-only and shared, reading every page once. When the extension starts it runs the
  builder with `LIVESWAP_PREWARM=toolchain`, which prints the saved list and builds nothing, so the
  first build after a restart finds the files mapped too. The pages are the file cache's, so they
  count in the extension's RSS without being memory of its own.
- **A simulator replay links with `-Xlinker -ignore_auto_link`.** The patch object asks for 62
  libraries through `LC_LINKER_OPTION`, and loading them was 114 ms of a 137 ms link; without them
  the link took 23 ms. The link already passes `-undefined dynamic_lookup`, so the app resolves the
  patch's symbols from the images it has loaded. A patch that needs a library the app never loaded
  fails at `dlopen`, and the loader reports `ok: false` with the `dlerror` text. When the notice
  said `autolink: false` and that error starts with `dlopen(`, the extension builds the patch once
  more with `LIVESWAP_AUTOLINK=1`. The builder then writes `autolink` in the plan directory and links
  with auto-link for the rest of that plan. Device builds and builds through the driver keep
  auto-link.

  A weak reference doesn't fail: dyld binds it to NULL, and the patch crashes when it reads it.
  The sample app built with `import GameKit` and no use of it has no GameKit load command, and a patch
  showing `GKErrorDomain` (declared `weak_import`) crashed at address 0. So before linking, the
  builder reads the patch object's weak undefined symbols, leaving out Swift's
  `__swift_FORCE_LOAD_$_*` markers and `__availability_version_check`, which every object carries.
  It lists every other one, uncut, in the notice's `weak`. The loader looks each name up with
  `dlsym` before `dlopen`. When one isn't loaded it refuses the patch with code `missingWeak`, and
  the extension builds that patch again with `LIVESWAP_AUTOLINK=patch`: auto-link for that patch
  only, since loading it loads the library for the patches after it. A list that isn't an array of
  names is refused the same way.

  The builder leaves weak symbols to the loader only while the app's last baseline report said
  `weakCheck: true`, which a loader built before the check doesn't send. For such an app, a patch
  with a weak symbol keeps auto-link, and the notice says `autolink: true` with up to five names in
  `autolinkWeak`. An object the builder can't read keeps auto-link either way. Weak symbols aren't
  rare: a symbol from an API newer than the deployment target is weak, and in the sample app the
  function that shows `Text("Today")` references SwiftUI's `ForEach` `create(_:content:)` weakly.
  A patch carries that reference whenever it touches the function, including a patch that undoes
  the previous edit to it. In the run below, 3 of 8 edits did.

With a Python process standing in for the holder, four applies 30 s apart, timed from the `/apply`
call to the first changed frame in a loupe recording:

| | `buildMs` | `/apply` to screen |
| --- | --- | --- |
| Neither change | 730–800, run without the app | not recorded |
| `-ignore_auto_link` only | 321–757 | 349–797 |
| Holder only | 326–439 | 371–496 |
| Both | 200–329 | 246–382 |

With the extension holding the files itself, it mapped 175 files, 460 MB, in 226 ms when it
started. After the app had sat 15 minutes with no build, the first build took 285 ms. That run
came before the weak-reference rule, and its first patch carried no weak reference.

After a 30 s idle, eight edits 30 s apart all returned 200 and every text edit showed. Screen times
run from the `/apply` call to the first changed frame in the recording:

| Edits | Link | `buildMs` | `/apply` to screen |
| --- | --- | --- | --- |
| Before the loader checked weak symbols: 3 that touched the `Today` function | auto-link, for the weak `ForEach` reference | 378–449 | 416–494 |
| Before: the other 5 | `-ignore_auto_link` | 192–273 | 246–311 |
| With the loader's check: all 8, the same edits | `-ignore_auto_link`, 3 with `weak` sent | 214–267 | 265–313 |

In the first run only the first and slowest build carried `changed` (true); in the second, none
did. Every other apply had `beforeLate: true`.

The auto-link checks ran on the GameKit build above, with the loader's check. Each run started from
a fresh launch, and no `autolink` marker existed until the strong reference wrote one:

| Patch | Result |
| --- | --- |
| Text edit | `autolink: false`, shown |
| Edit to the `Today` function | `autolink: false`, `weak` sent with the `ForEach` symbol, shown |
| `GKErrorDomain` (weak), GameKit not loaded | refused with `missingWeak` (`weak symbol _GKErrorDomain not loaded`), rebuilt with auto-link for that patch, GameKit loaded, shown, no marker |
| Text edit after it | `autolink: false`, shown |
| A second `GKErrorDomain` edit | `autolink: false`, `weak` sent, the check passed, shown |
| `GKLocalPlayer.self` (strong), GameKit not loaded | refused at `dlopen` (`symbol not found in flat namespace '_OBJC_CLASS_$_GKLocalPlayer'`), rebuilt with auto-link and shown; later builds in that plan kept auto-link |

## Launching an app with the agent or loader

Without them, an app has to carry its own hot-swap client. The agent and the loader
below go in from outside the app instead, so the app needs no liveswap code: the loader at launch on
an iOS simulator, the agent into the running process on Android. A launch through loupe
runs these steps for you (see "Launch through loupe"); this section is what happens underneath, and
the manual route.

### Android: attach the agent

`android/agent` builds `libliveswap.so`, one JVMTI agent for any app, with
no app-named JNI symbols. `android/attach.sh` attaches it to a running
debuggable app and has it start the liveswap runtime inside the app. From then on the app polls the
extension the way an app with the in-app client does, so `/apply` reaches it:

```sh
go build
./liveswap -build-dir /path/to/app -build-cmd 'python3 <src>/android/builder/watch.py --once ...'
ANDROID_SERIAL=emulator-5554 android/attach.sh com.example.probe http://10.0.2.2:18492
```

`attach.sh` builds the agent for the device's ABI and the runtime dex (`runtime/build.sh`), pushes
both, copies them into the app's `code_cache` with `rm -f` first (see "One class from a dex file"
for why), and runs `cmd activity attach-agent <package>
'<code_cache>/libliveswap.so=runtime=<code_cache>/liveswap_runtime.dex,server=<url>'`.
It refuses a package name or a server that isn't `http://<host>[:port]`, because both land inside
the device shell's quotes. The runtime lives in the app's process, so attach again after each
launch.

The app has to be:

- Debuggable: `run-as` refuses an app that isn't.
- Running, with its first screen up. The agent gets the `Application` from
  `ActivityThread.currentApplication()`; when that is null it logs `ActivityThread.currentApplication()
  is null; attach once the app is up` and stops. `attach.sh` stops first when `pidof` finds no
  process.
- Holding `android.permission.INTERNET`, but only for an `http://` server. With
  `server=local://<name>` and `adb reverse localabstract:<name> tcp:<port>` the runtime uses
  `LocalSocket` and needs no permission; `attach.sh` accepts that form too.

The app needs no cleartext opt-in. The runtime sends HTTP/1.0 over a `java.net.Socket`, which
Android's cleartext policy doesn't cover; `HttpURLConnection` refuses cleartext for an app that
targets API 28 or later and hasn't opted in. The probe app targets API 36, has no
`usesCleartextTraffic` or network security config, and reached the extension.

What the attach does in the app:

1. The agent reads the dex and loads it in an `InMemoryDexClassLoader` whose parent is the app's
   class loader, registers the native `Liveswap.redefine`, and calls
   `Liveswap.start(application, server)` on the main thread. It keeps its JVMTI environment for the
   runtime's redefines instead of disposing it.
2. `start` begins the poll and watchdog threads and returns. The poll thread reads `GET /seq` and
   starts from it, as the iOS loader does, then posts an `attach` report with `startSeq`.
3. For each notice from `/next` it downloads each class's dex, adds the classes the app hasn't
   loaded to the app's own class loader (`ClassInjector`), redefines the rest in one
   `RedefineClasses` call, recomposes through Compose's `HotReloaderKt.simulateHotReload`, and posts
   the `patch` report with the in-app client's fields. An app without that class logs
   `no Compose HotReloader` and reports without `recomposeMs`.
4. A 204 makes it read `/seq` again, and a counter below its own means the extension restarted, so
   it starts over from 0. Any other failure waits a second and polls again.

The runtime (`android/runtime/src/dev/bmcreations/liveswap`) is a port of an in-app Kotlin
client (its poller, `ClassInjector.kt` and `Watchdog.kt`), with the same report fields. It differs
in four places:

- Java, not Kotlin. Built against `android.jar`, the dex loads into any debuggable app; the Kotlin
  files need the app's `kotlin-stdlib` and Compose on the compile classpath. The runtime reaches
  Compose by reflection instead.
- It starts at `/seq`. The in-app client starts at 0, so a relaunched app applies the latest notice
  again.
- A plain socket, not `HttpURLConnection`, for the cleartext reason above.
- A child class loader, not the app's own. The first design had the agent load the runtime "as a
  dex into the app's class loader". A child resolves the app's classes through its parent, keeps the
  runtime's classes out of the app's loader, and a second attach doesn't append the dex to it. Classes
  a patch adds still go into the app's own loader, where the app's code resolves them.

A second attach in the same process starts nothing. The runtime logs `a runtime already polls
<server>; not starting another` and the agent logs `Liveswap.start returned false`. The guard is a
system property: `attach.sh` copies a new agent file each time, so the second attach loads a new
library and a new copy of the runtime class, each with its own statics.

The guard doesn't see the in-app client, which sets no such property. Attached to an app that
embeds it, the runtime starts a second poller beside it, and each notice would reach the
app twice. That case hasn't been tried; attach only to an app without the in-app client.

On a Pixel 7a API 36 emulator (`emulator-5554`, Android 16), an earlier build of the agent and
runtime ran against a small Compose app, `com.example.probe`: debuggable, targetSdk 36, `INTERNET`, and
none of the 13182 classes in its APK's dex came from a hot-swap client or from loupe. A second extension instance ran
on `127.0.0.1:18493` with the app's copy of `watch.py --once` as its build command, and `attach.sh`
pointed the runtime at `http://10.0.2.2:18493`.

- The attach logged `start: GET /seq = 1795578484`.
- Three `/apply` calls each changed the app's text. Each returned 200 with `report.ok: true` and
  `changed: true`, and the UI tree read the new text: `probe v1` to `v2` (seq 1795578485); `v2` to
  `v3` (seq 1795578486) after a second attach in the same process; and after a relaunch, `v1` to
  `v4` (seq 1795578487). The extension's `reports.jsonl` held one `patch` report for each seq.
- No replay: just before the relaunch, `/next?after=0` returned the seq 1795578486 notice. After
  the relaunch and attach, the runtime logged `start: GET /seq = 1795578486` and no
  `RedefineClasses` line, the UI tree read the APK's `probe v1`, and `/healthz` read
  `polling: true`.
- `redefineMs` was 1 and `recomposeMs` 117 to 132 on all three. `/apply` took 3587 to 3966 ms end
  to end, 1902 to 2282 ms of it the build.
- `downloadMs` was 1009 to 1013 ms, for two class files each time. The delay is per connection. Of
  21 timed connections from this emulator to `10.0.2.2`, 20 took 499 to 523 ms: 9 Java sockets in
  `app_process`, timed to the first byte, and 12 from the shell, timed end to end. The two shell
  connections that carried two requests each took 513 and 520 ms, no longer than one. A connect
  alone took 7 to 14 ms, and the same HTTP/1.0 request from the host answered in under 10 ms. The
  runtime opens a connection per class file, so it pays the delay once per file; one connection
  for all of a notice's files would pay it once.

The notes below on `rm -f`, logcat and CheckJNI apply to both routes.

#### One class from a dex file

With `class=` and `dex=` instead of `runtime=` and `server=`, the agent replaces one already-loaded
class with the class in a dex file, logs the `jvmtiError`, and stops. Nothing polls the extension,
so `/apply` can't reach the app this way. Passing both pairs is refused: the agent logs that they
are separate modes and does nothing.

```sh
JAVA_HOME=<a JDK home> android/agent/build.sh arm64-v8a   # or x86_64
```

The app must be debuggable, which a debug build is: `run-as` refuses an app that isn't. It must
also be running, since `attach-agent` attaches to the live process. Push the agent and a dex
holding only the patched class, copy both into the app's `code_cache`, then attach:

```sh
adb push android/agent/build/arm64-v8a/libliveswap.so /data/local/tmp/
adb push liveswap_patch.dex /data/local/tmp/
adb shell "run-as com.example.app rm -f /data/data/com.example.app/code_cache/libliveswap.so"
adb shell "run-as com.example.app cp /data/local/tmp/libliveswap.so /data/local/tmp/liveswap_patch.dex /data/data/com.example.app/code_cache/"
adb shell "cmd activity attach-agent com.example.app '/data/data/com.example.app/code_cache/libliveswap.so=class=Lcom/example/app/MainActivity;,dex=/data/data/com.example.app/code_cache/liveswap_patch.dex'"
```

Keep the single quotes around the agent argument. Without them the device shell ends the command
at the `;` in the class signature. They sit inside the host's double quotes, so the host shell
still expands `$`: write a nested or lambda class such as `Lcom/foo/ScreenKt$Screen$1;` as
`Lcom/foo/ScreenKt\$Screen\$1;`, or zsh and bash pass `Lcom/foo/ScreenKt;` and the agent
redefines the outer class. The options after the agent path are comma separated: `class=`
is the JNI signature and `dex=` is a path the app can read. With neither, the agent adds
`can_redefine_classes`, logs that it has nothing to redefine, and stops. With only one of them, it
logs which one is missing and redefines nothing. An option it doesn't know, such as a misspelled
`dexpath=`, is logged by name and otherwise ignored, so with `class=` and `dex=` both set the
redefine still runs.

Keep the `rm -f` when you run the block again for the next patch. Once an app has attached the
agent, a `cp` onto the same file rewrites the library the app has loaded. On the emulator below,
the next attach crashed the app with `SIGSEGV` at `0x5130`, from the first call in
`Agent_OnAttach`. That address is what the agent's `getpid` slot in `.got.plt` holds on disk, so
the app read the file's unresolved slot instead of the address the linker had written there. After
`rm -f`, `cp` makes a new file and the next attach redefined the class. A second attach that
doesn't copy the agent again also works.

`adb logcat -s liveswap` shows the result, and `jvmtiError=0` on the `RedefineClasses` line
means the class was replaced. Every failure inside the agent is logged at error level under that
tag. A failure to load the agent, such as a wrong path, never reaches it: the app logs
`Agent attach failed (result=1) : Unable to dlopen ...` under its own tag and `ActivityThread`
logs `Attaching agent with ... failed`, so `logcat -s liveswap` shows nothing. Logcat is the only place either
shows: `cmd activity attach-agent` exits 0 whatever happens, because it hands the attach to the
app over a oneway binder call.

The agent returns `JNI_OK` from `Agent_OnAttach` even when it fails. A non-zero result makes ART
throw an `IOException`, and `ActivityThread.handleAttachAgent` tries the attach again with a null
class loader (AOSP `android-16.0.0_r1`). That second try runs the agent again: on the emulator
below, an earlier agent returned -1 for a missing `dex=` file, and `Agent_OnAttach` ran
and logged the failure twice. The current agent logs it once. A missing agent path is retried the
same way and logs `Unable to dlopen` twice. A one-class attach disposes its JVMTI environment when
it is done; one that starts the runtime keeps it.

On a Pixel 7a API 36 emulator (`emulator-5554`, Android 16), a production Android app, with
its in-app hot-swap client's provider and manifest entry removed, took a one-line
`MainActivity.onNewIntent` patch this way. The agent logged `RedefineClasses(1) Lcom/example/app/MainActivity; bytes=27968
jvmtiError=0`, and the patched line logged on the next relaunch. A relaunch before the attach
logged nothing, and the pid stayed the same throughout.
That run used an earlier agent. The agent has changed since: it now returns `JNI_OK`
when it fails, names a missing or unknown option, and frees what it takes, including its JVMTI
environment. A later agent has run on the same emulator against a small debuggable
app: it logged `RedefineClasses(1) Ldev/loupe/hsprobe/Greeter; bytes=732
jvmtiError=0`, and the patched method's output logged on the app's next `onResume`, after the
agent had disposed its JVMTI environment. The missing-file and
`rm -f` results above come from that run. Neither version has been tried on a physical device.

Debuggable apps run with CheckJNI, so a JNI misuse in the agent aborts the app instead of returning
an error. The first attach did, from a `FindClass` call with a malformed class name; the agent now
finds the class by walking the loaded classes only.

### iOS simulator: insert the loader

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
patch flags from it (see Builders). The run also passed `-clonedSourcePackagesDirPath` with an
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
The runs under "Launch through loupe" went this way on both platforms.

On an iPhone 18 Pro simulator (iOS 27.2), the production iOS app, with local edits removing its
in-app hot-swap client, the call that started it and the project's `OTHER_SWIFT_FLAGS` line, took
a title patch on one screen through `/apply`. It returned 200 with `report.redraw: "graph"` and
`changed: true`, and the `ui` tree read the patched title. `nm` found no symbol of the in-app
hot-swap client in the app binary or its `.debug.dylib`. That is one run on one screen.
The AttributeGraph lookup described below as iOS 27.0's layout also worked on 27.2. That run used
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

### Build prerequisites

- Agent: the NDK at `$ANDROID_NDK_HOME` when that is set; otherwise an NDK under
  `$ANDROID_HOME/ndk`, then `$ANDROID_SDK_ROOT/ndk`, then `~/Library/Android/sdk/ndk` (Android
  Studio's default on macOS). The script uses the first of these SDKs that has a version
  directory, and the newest version in it; with none, it stops and names the places it looked. `JAVA_HOME` must point at a JDK,
  because `jvmti.h` comes from the JDK and the NDK doesn't ship it. With `JAVA_HOME` unset the
  script asks `/usr/libexec/java_home`, which finds nothing on a Mac with no registered JDK; the
  script then stops and says to set `JAVA_HOME`. A Homebrew JDK works:
  `JAVA_HOME=$(brew --prefix openjdk@21)/libexec/openjdk.jdk/Contents/Home` built both ABIs with
  NDK 29.0.14206865. Only arm64-v8a has run on a device.
- Runtime: an SDK with a `platforms/android-*/android.jar` and a `build-tools/*/d8`, looked for in
  the same three SDKs; the script uses the first with both, and the newest of each. `javac`
  comes from `JAVA_HOME`, then `PATH`. It compiles with `-source 8 -target 8` against `android.jar`
  and dexes with `--min-api 26`, the level `InMemoryDexClassLoader` needs. The probe run used
  `android-37.2`.
- Loader: Xcode's iphonesimulator SDK, and `python3` to read `simctl list -j`. With a UDID that
  isn't an iOS simulator in that list, the script stops before compiling and names the UDID.

### Not yet done

- A relaunch drops the patches the old process had. On iOS the next apply carries them all again,
  since each patch is built against the baseline. On Android it does too when the builder has the
  classes that match the installed APK (see "Android warm compiler"). It doesn't have them when
  Gradle compiled into the classes directory after the install and before the first launch through
  loupe; then the notice's `warning` says so. "Builder contract" says how to clear it.
- An app that loupe didn't launch with `"with":["liveswap"]` still needs `attach.sh`, and again after
  each relaunch. The rebuild fallback can't relaunch such an app: with no launch recorded, a
  refused edit answers 409 `noLaunch`.
- The rebuild fallback has run on one simulator and one emulator, with incremental builds of the
  two test apps in "Rebuild fallback". A patch the Android app rejects (409 `needsRebuild`) doesn't
  fall back. The Android builder doesn't refuse a class's first initializer, such as a file's first
  top-level `val`, so that edit goes out as a patch and doesn't fall back either; what the app does
  with that patch hasn't been run.
- The Android routes have run on emulators only, not on a physical device.
- The Android warm compiler covers Kotlin sources under one module's `--src`. A Java source change
  there goes through Gradle. Its source check doesn't look outside `--src`, so an edit to another
  module doesn't send the apply to Gradle; multi-module projects haven't been tried.
- The warm compiler is replaced only when a settings or build script, `gradle.properties`,
  `local.properties` or `gradle/libs.versions.toml` changes (root and module). A change in
  `buildSrc` or a convention plugin leaves it compiling with the old arguments until it idles out.
- The Android runtime opens one connection per class file. Over the local socket a launch through
  loupe sets up (`adb reverse localabstract:liveswap`), downloading all 19 classes of a notice
  took 30 to 60 ms. Over `10.0.2.2`, which the `attach.sh` examples use, each connection took about
  500 ms in the probe run above; one connection for a notice's files would pay that once.
- The iOS toolchain holder and `-ignore_auto_link` have run with one app (the sample app) on one
  simulator. An app with an older deployment target, whose objects ask for Swift's static
  compatibility libraries, hasn't been tried; if its patch fails to load, the auto-link retry
  should catch it. A missing weak symbol costs one extra build, and a strong one costs auto-link for
  the rest of the plan.
- On iOS, `changed` is effectively gone: the simulator screenshot takes longer than a warm build,
  so the before-shot is late on almost every apply.
- Physical iPhones: no route is proven. One candidate is `devicectl device process launch
  --environment-variables` with a loader signed by the app's team, falling back to linking the
  loader through `OTHER_LDFLAGS` on Debug only.

## When the screenshot is taken

The Android app, with the in-app client or the runtime, reports a patch only after it has drawn
it: it waits for a frame commit with every `Recomposer` idle, then for 100ms with no commit, so
crossfades and Haze's blur have finished (`recomposeMs` in `timings`). The extension then takes screenshots until two in a row have the same
pixels and reads `/api/ui` after that. Two identical shots alone would not be enough, since the
blank screen left by disposing the composition is also stable.

On an API 36 emulator, 10 applies with `-settle-timeout 0` (one shot straight after the report)
all showed the patched divider and none was blank. Six with the default each matched on the second
shot, `settleMs` 536-586, with `recomposeMs` 640-760.

The iOS app reports once the patch's dylib is loaded and its views invalidated, which takes
13-14ms; SwiftUI draws on the next frame. On the production iOS app in a simulator (iOS 27.0, one
static screen patched), 5 applies each matched on the second shot, `settleMs` 961-1050, most of it two
`simctl io screenshot` calls. `buildMs` was 835-866 and each apply took 1.9-2.0s end to end. The
fourth repeated the third's text and read `changed: false`; the other four read `true`.

With simcap's `shot` (5-15ms a shot), two equal shots in a row can land inside one frame or in a
dropped frame mid-animation. On an iPhone 18 Pro simulator (iOS 27.0), 12 traced applies of a
text edit and 12 of a patch adding a 0.5s spring were each shot for 2.5s after the report, and
each rule was scored on those timelines, which sampled every ~21ms. Two equal shots settled
before the screen stopped in 1 of 12 text applies and 4 of 12 spring applies. The longest still
stretch inside the spring was 46ms, so a window much under 100ms can settle inside it once shots
come every ~5ms, as they do without the trace. Windows of 100ms and up caught the final picture,
apart from one apply where the status bar clock turned over after the spring ended. Live with `-settle-quiet 100ms`, n=12 each: text
edit `settleMs` 108 and `totalMs` 644 (median), spring `settleMs` 732 (min 724, against a spring
whose last change came at 625-654ms) and `totalMs` 1339, most of it the spring itself; all
stable, and the last settled shot of each set matched a later shot below the status bar.
A patch whose motion pauses for longer than the window (a delayed animation) still settles early.

**On iOS a patched view redraws only if something tells SwiftUI to evaluate it again.** The first
iOS apply returned 200, `stable: true`, with the old screen: handing the hosting controllers their
root view again skips views whose stored properties compare equal, and that screen has none.
Bumping the root's identity fixed that and reset every `@State`, navigation path and scroll position
below the root on each apply, so it was dropped. A per-view opt-in (an `@ObservedObject` inside a
`DynamicProperty`, InjectionIII's shape) worked and put an annotation on every view a patch might
touch, so that was dropped too.

The app now marks every value in each hosting view's AttributeGraph out of date, with
`AGGraphInvalidateAllValues`, so every `body` runs again in place and no view declares anything.
None of it is API. The graph is reached through `Mirror` as `_UIHostingView._base.viewGraph.viewGraph`
and then by scanning that object's first words for a CF object whose type ID is `AGGraphGetTypeID()`,
because `Mirror` does not show the field; that layout is iOS 27.0's and may move with any SDK.
`_base` is looked up through the superclass mirrors as well: a `NavigationStack`'s root is hosted in
a subclass of `_UIHostingView`, whose own mirror lacks the field. Without that, a test app with a
`NavigationStack` inside a `TabView` reported `"fallback"` on every apply although its other hosting
views shared the same graph, so the edit showed anyway. When a step misses, the app hands the hosting
controllers their root view as before, logs the controller's class, and its report says
`redraw: "fallback"` instead of `"graph"`, which `/apply` returns under `report`.

On the production app in the simulator, with the annotation inert, a zero-input body patch to that
screen read
`changed: true` (`settleMs` 1907); the same patch without the graph call left the old screen. A
row patch on the chat list kept its scroll offset, and one applied inside an open chat kept the
pushed screen, the composer's typed draft and the raised keyboard. Invalidating everything costs
time: `settleMs` was 1.9s against 0.95s for the opt-in on the same screen, and a heavier screen
will cost more.

On a 3,084-line test dashboard the refresh took about 110 ms per apply. Most of that is SwiftUI
recomputing every attribute and drawing the text again, not the bodies: in a Time Profiler capture of
five applies, the app's body code was 4% of the refresh's main-thread samples and layout and
rendering under `_UIHostingView` 76%. Finding the changed views' body attributes from outside the
graph didn't work. `AGSubgraphApply` visits only attributes with subgraph flags, and body attributes
have none. `AGGraphDescription` does list them, under types such as
`DynamicBody<ViewBodyAccessor<ActivityRowView>, MainThreadFlags>`, but describing that dashboard's
60,181-node graph took 88 to 704 ms per call on a busy machine, more than the whole refresh. And
calling `AGGraphInvalidateValue` with the node ids that description gives didn't run those bodies
again: none of six edits showed. So the patch now carries the dependency instead (next section).

### Redrawing only the edited views

**When a patch changes only what a view's `body` shows, only that view's bodies run again.** While
the app's last baseline report said `tokens: true`, which a loader with `liveswap_token_read` sends,
the builder runs the thunk with `--tokens`. A type qualifies when every member the patch replaces is
its `body` or a `private` function or computed property that only that `body` reaches: a name used
anywhere else in the file, including an initializer, which runs in the parent's `body`, rules the
member out. For each such type the thunk emits the replacement `body`, even when only a helper
changed, with `let _ = liveswap_token_read("<Module>.<Type>")` as its first line, and lists the type
in the notice's `tokens`. That call reads an Observation-tracked value kept per type, so every
instance's `body` now depends on it. The read is left out of the type's digest.

The loader takes the token path when every type whose code changed is in `tokens` and its views have
read their token. It changes those types' tokens, lays the windows out, and SwiftUI runs only the
bodies that read them; the scroll-view hold and the commit are the same as for a full refresh, and
the report says `redraw: "token"`. Everything else takes the full refresh, and `fullBecause` says
why:

| `fullBecause` | When |
|---|---|
| `<Type> has not read its token yet` | The type's first patch in this process: the `body` running is the one from before the read was added. A full refresh that reaches every hosting view (`graph`) makes it read it. |
| `<Type> has no token` | A type that isn't a view, a view whose patch changes a member other than its own `body`-only code (an `init`, a shared helper, a stored property), a `ViewModifier`, a UIKit controller |
| `code outside a type changed` | A free function or a global changed |
| `no type's code changed` | The patch changes nothing the notice can name |
| `the notice has no tokens`, `the notice names no types` | A builder without `--tokens`, or an older notice |

`tokenReads` counts the token reads made during the layout (`layout`) and during the commit
(`flush`); a `tokenReads` event sent 0.5 s later counts any read after that (`late`). On the
dashboard every token apply's reads came during the layout and none later, and with the edited views
on screen the count matched the full refresh's: 25 `ActivityRowView` rows, 132 `InventoryCell`s.

On that dashboard in an iPhone 18 Pro simulator (iOS 27.0), each edit was applied one to three
times to warm up, then five times, each starting at a 1-minute load under 4. Medians, against the
same loader and builder without tokens:

| Edit | Full refresh | Token path | Shown |
|---|---|---|---|
| A string in `ActivityRowView`, its own file (25 rows) | 110 ms | 12 ms | 5/5 |
| A grid cell's border color, `InventoryCell` (132 cells) | 104 ms | 11 ms | 5/5, by border pixel |
| The same edit with the grid scrolled off screen | 105 ms | 9 ms | 5/5 after scrolling back |
| A string in a `private` section builder of `DashboardScreen` | 109 ms | 19 ms | 5/5 |
| Adding and removing a `Text` with modifiers in that builder | 121 ms | 65 ms | 5/5 |
| A string on a small screen, with the dashboard loaded in another tab | 70 ms | 3 ms | 5/5 |

The time from the apply call to the report moved by up to 95 ms between two runs whose builders
were identical, so the refresh is the reliable comparison. The section-builder edits compile slower
with tokens, 509 against 477 ms and 526 against 436 ms, because the patch also carries
`DashboardScreen`'s `body`; for the `Text` edit that costs more than the 56 ms the refresh saves.
Each type's first apply in a process still takes the full refresh, 174 to 203 ms on this dashboard.

Each kept the dashboard's scroll position to within 3 px per apply and its `@State` (a pinned count,
a flagged row), and on a smaller chat screen token applies kept the composer's typed draft. Edits to
a `Format` helper enum and to a `ViewModifier`'s `body` took the full refresh (`has no token`) and
showed; so did a patch that changed a tokened view and one of them together.

The cost is in the patch, not the app. The app binary is the same with or without tokens; the loader
is 26 KB larger. The thunk takes the same 45 ms with `--tokens`. A patch that changes only a helper
now carries its type's `body` too: the section-builder patch went from 244 to 289 lines of source.

**A full invalidation can move a scrolled SwiftUI `ScrollView` by itself.** On a test dashboard with
17,138 pt of content, the first invalidation in a process made while the view was scrolled past a
point between 2,246 and 3,024 pt set its offset 349 pt back (1,042 px on screen), every time, even
after an earlier apply at the top. No content moved: SwiftUI set the offset during its own update. A
system dark-mode toggle with no liveswap in the process did the same on that screen, and later
invalidations held position to within 1 pt. So
before the refresh the loader notes the offset and content size of each idle scroll view inside a
hosting view, lays the windows out once the new bodies have run, and puts back any offset that moved
before the frame is committed. The report counts these as `scrollsRestored`. A scroll view being
dragged or still decelerating is left alone, and so is one owned by a UIKit controller, since
`UIKitRefresh` may rebuild it. A move equal to the change in content size is also left alone: that
is how a bottom-anchored list keeps its last row in view when a patch adds a row. A patch meant to
move a scroll view on the apply itself, such as a new initial `scrollPosition`, would be put back;
that case was not tried.

A scroll view that is off screen during the refresh, such as one on a tab that isn't selected, moves
later. On the same dashboard, with the chat tab showing during the apply, its offset was unchanged
after the refresh's layout, and SwiftUI moved it 348 pt when the dashboard tab was shown again. The
loader keeps the note for such a scroll view, counts it in `scrollsWaiting`, and puts it back after
the first layout that finds it in a window again; further applies while it is hidden keep the first
offset. Whether one frame at the moved offset reaches the screen before that was not checked.

**After seven or more hidden applies, SwiftUI's record of that offset was stale.** With 7, 15 or 30
applies made while the dashboard tab was hidden, the dashboard came back drawn where it was left, but
the accessibility frames of everything on it were 1,024 to 1,036 px (about 345 pt) lower, in two runs
at each count. UIKit's `contentOffset` was the noted one at every check for a second after the tab
was shown. A slow drag moved the content from where it was drawn, not from where the frames said,
and the frames were right from then on. So SwiftUI's own scroll position, which the accessibility
frames come from, stayed stale until a scroll event, and anything that finds an element by its frame
(a tap by element, VoiceOver, a UI test) hit the wrong place until the user scrolled. One hidden
apply didn't do this: SwiftUI moved the offset when the tab came back, and the loader's put-back was
the scroll event.

When a held scroll view is shown again already at its noted offset, the loader now moves it 1 pt
toward the inside of its range and straight back. With that, the frames matched what was drawn after
1, 7, 15 and 30 hidden applies, two runs each; after 30, a 150 px drag moved the frames and the drawn
rows by the same 120 px.

**Each full refresh of that dashboard moves its content up by under 1 px, hidden or not.** Against
where setup left it, the heading came back 3 px higher after one hidden apply, 9 after seven, 15
after fifteen and 21 after thirty. Thirty applies with the dashboard on screen moved it 24 px, 150 s
on the chat tab with no applies moved it 0 px, and 14 dark/light switches with no applies moved it
18 px. At seven applies the content height went from 16,996 to 16,993 pt with the offset unchanged:
the content above the visible rows got shorter. The loader leaves this alone, since a system
appearance change does the same.

**On iOS a UIKit screen shows a patch only once its views are built or drawn again.** A replaced
method runs the next time UIKit calls it, but a screen keeps what `loadView` and `viewDidLoad` built
with the old code. The loader used to call only `setNeedsLayout` on each controller's root view, so
a patch showed right away only for code that runs in that layout. An edit to `viewDidLoad`, to a
subview's `layoutSubviews` or `draw(_:)`, or to visible table cells answered 200 and left the old
screen until the user navigated, rotated or scrolled.

The loader now also refreshes UIKit objects whose class, or a superclass, is a type whose code
this apply changed. The patch holds every edit since the baseline build, so the notice's `types`
names every type edited since then. The loader keeps the notice's `digests` from the last patch
this process loaded, set only once `dlopen` succeeds, and refreshes the types whose digest differs
from that one: a type edited in this apply, a type put back to its baseline (it has no digest now),
and, in a process that hasn't loaded a patch yet, every edited type. The base is what the process
loaded, not what the builder last built, so a patch that never loaded, such as the refused first
attempt of an auto-link retry or one sent while the app wasn't running, doesn't count. A notice
without `digests`, from an older builder, refreshes all its `types`. A view controller is handled
by where its view is:

| The controller's view | What the loader does | Report list |
|---|---|---|
| In a window | Builds it again in place through `loadView` and `viewDidLoad`. The new view takes the old one's index among its siblings, or among a stack view's arranged subviews, its frame and the app's constraints that pinned it, and the controller disappears and appears around the swap | `rebuilt` |
| In a container that is off screen, such as a hidden tab | The same swap with no appearance calls | `rebuiltOffscreen` |
| Out of the view tree, such as lower in a navigation stack | Drops it; it loads with the new code when it shows | `unloaded` |
| Mid push, pop or presentation | One of the above, once the transition ends | `deferred` |
| Not loaded | Nothing; it loads with the new code | |

A controller that answers `@objc func injected()` gets that call instead of the rebuild
(`injected`), as in Swapify, whose `Agent/UIKitRefresh.m` (MIT, `5022a07e`) the rebuild is
translated from, and so does a view of a patched class that answers it. Navigation, tab, split,
page and hosting controllers are never rebuilt; one whose class is refreshed is listed in
`skipped`, so a 200 that rebuilt nothing says why. A child of a rebuilt controller is left out
because its parent's `viewDidLoad` adds it again; a child of a controller that got `injected()`
is refreshed on its own. A view of a patched class lays out and draws again (`redrawn`), and a
table or collection view whose data source or delegate is patched reloads (`reloaded`). `uikit`
holds `types`, the types whose digest differs from the loaded one; `unchanged`, the notice's other
types; and each non-empty list. What a deferred controller got is only in the app's log. A notice
without `types`, from an older builder, leaves UIKit as before.

A class matches when its runtime name, without private contexts and generic arguments, equals a
name in `types`. `String(reflecting:)` names a private class
`Sample.(unknown context at $…).StripeView`, which matches `Sample.StripeView`, and a nested
one `Sample.Modal.SheetViewController`. Only classes whose mangled name holds the app module, or
whose code is in the app bundle, are named at all.

On an iOS 27.2 simulator, a UIKit probe app took one apply per row, each from a fresh launch with
the source back at the baseline. Its main controller and the pushed screen's base class aren't
`final`. The report column is the `/apply` status and the `uikit` lists. Each of the pass's 47
applies, in this table and the delta and `injected()` cases below, was checked against the lists
and screen labels it should give, and all passed.

| Edit | Report | Screen |
|---|---|---|
| A helper called from `viewWillLayoutSubviews` | 200; the controller `rebuilt` | Shown |
| The `viewWillLayoutSubviews` body | 200; `rebuilt` | Shown |
| `viewDidLoad` | 200; `rebuilt` | Shown, its child controller added once; the old view disappeared before the new `viewDidLoad` ran |
| An `@objc` button action | 200; `rebuilt` | The next tap ran it; the label `viewDidLoad` sets went back to its first text |
| A subview's `layoutSubviews` | 200; the view `redrawn`, the controller not rebuilt | Shown |
| A subview's `draw(_:)` | 200; `redrawn` | Shown |
| A private class's `draw(_:)` | 200; `redrawn` | Shown |
| `cellForRowAt`, scrolled to row 10 | 200; `rebuilt` and `reloaded` | Shown, scrolled back to the top |
| A SwiftUI `Text` | 200; `types` names only the SwiftUI view | Shown |
| A new override | 422 | Unchanged |

With a second screen pushed, a patch to `viewDidLoad` of the controller under it `unloaded` that
view: the pushed screen stayed, and going back showed the edit. Patching the pushed screen's base
class rebuilt it through the subclass; it stayed pushed and kept the text typed into its field, a
stored property. A presented sheet stayed up whether the sheet's controller, `rebuilt` with the
edit, or the presenter was patched. A loaded tab that was hidden was `rebuiltOffscreen` and showed
the edit when opened; a tab never opened stayed unloaded and showed it on first open. Three applies
in a row to one `viewDidLoad` showed each edit, with one child controller each time. Patching only
a child controller rebuilt it alone, without its parent's `viewDidLoad` running again. A patch to
only a free function, a struct's method or an extension of `UIView` refreshed nothing.

The delta cases ran on a controller A that builds a text field and a scroll view in `viewDidLoad`,
with a child controller B in a stack view. In the rows that say A kept its text, text was typed
into A before the apply; in those that say it kept its offset, A was scrolled too.

| Applies | Report of the last | Screen |
|---|---|---|
| Edit A, then B with A still edited | 200; B `rebuilt`, A `unchanged` | A kept its text and scroll offset |
| Edit A, then only SwiftUI | 200; `types` the SwiftUI view, A `unchanged` | Nothing rebuilt; A kept its text and offset |
| Edit A, then B plus a new override (422), then B alone | 200; B `rebuilt`, A `unchanged` | B's edit shown; A kept its text |
| Edit A with no app running (504 `noReport`), relaunch, edit B | 200; `types` A and B, A `rebuilt` | Both edits shown; A's `viewDidLoad` built B again |
| Edit A with the app stopped until the apply timed out (504), resume, edit B | 200; B `rebuilt`, A `unchanged` | A showed its edit once resumed, and kept its text through B's apply |
| Edit A, then B using GameKit's `GKErrorDomain`, which the app doesn't link | 200 through `autolinkRetry`; B `rebuilt`, A `unchanged` | Same as without the retry |
| Edit A, relaunch, then only SwiftUI | 200; `types` the SwiftUI view and A, A `rebuilt` | A's baseline until that apply, then its edit |
| Edit A, then put A back to its baseline text | 200; A `rebuilt` | A's baseline, its field empty again |
| Edit A, then add three lines above A in its file | 200; `types` empty, A `unchanged` | A kept its text and offset |

Before each apply the scroll had settled: two reads of A's offset half a second apart agreed. Where
A kept its offset, the read after the apply gave the same value.

The probe's `injected()` controller and view answer it in the baseline, since a patch can't add an
`@objc` method. An edit to the controller listed it in `injected`: the label showed the edit,
`viewDidLoad` didn't run again, and text typed into a field it builds in `viewDidLoad` stayed. An
edit to the view listed it in `injected` and `redrawn`. Editing the controller and its child
controller in one apply called `injected()` on the controller and rebuilt the child in its place in
the controller's stack view. Patching only the app's tab bar controller subclass, or its
`UIHostingController` subclass, answered 200 with the class in `skipped` and nothing rebuilt.
`refreshMs` ran from 2.7 to 61 ms over the pass, with other builds running on the Mac, so it isn't
a measurement.

A rebuild keeps the controller object, so its stored properties, its place in the stack and a
presented screen stay. It loses what lives on the old view: the table's scroll position went back
to the top, and a field built in `viewDidLoad` came back empty. Text typed into a field survives a
rebuild only when the controller stores the field.

Limits:

- A relaunched app runs the baseline code until its next apply, which then refreshes every type the
  patch edits. The loader starts from `/seq` and doesn't load the last patch at launch.
- A loaded controller the loader can't reach at apply time, such as one the app holds outside every
  window, keeps its old view, and later applies leave it alone unless its type changes again.
- A view of a patched class is redrawn, not built again, so an edit to its `init`, or to code its
  owner runs only when building it, shows when the owner's view next loads.
- A free function or a struct's method refreshes nothing; it shows when its caller next runs.
- An extension of a system class is named `Sample.UIView`, which matches no class, and a class
  outside the app bundle is never matched, so no edit rebuilds UIKit's own controllers.
- A rebuild removes every child controller whose view is under the old view, and only the new
  `viewDidLoad` adds children back. A child added anywhere else, such as in `init` or on demand by a
  custom container, is gone after the rebuild, so the screen loses content instead of keeping old
  content.
- An app subclass of a navigation, tab, split, page or hosting controller isn't refreshed; the
  report names it in `skipped`, and its edit shows when that code next runs.
- `deferred` hasn't been run with this loader, and a controller shown through
  `UIViewControllerRepresentable` hasn't been run on a device.
