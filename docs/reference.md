# liveswap reference

Flags, routes, status codes and the builder contract. [how-it-works.md](how-it-works.md) shows
how one apply moves through them, [limits.md](limits.md) lists what hasn't run, and
[notes/](notes/README.md) has the measurements behind each choice.

## Routes and addresses

| Route | Token | Used for |
| --- | --- | --- |
| `GET /seq` | no | The app reads the sequence number before its first `/next` poll |
| `GET /next` | no | The app's long poll; answers each patch's notice. The iOS loader adds `&launch=`, its `LIVESWAP_LAUNCH`; the Android runtime adds `&target=`, the loupe target it was launched on. Both add `&pill=` to get the [edit pill](#the-edit-pill) |
| `GET /patches/<name>` | no | The app downloads the patch files; also lists the directory |
| `POST /report` | no | The app reports a patch, or a start (`baseline` on iOS, `attach` on Android). The iOS loader adds `launch`, the Android runtime `target`. A start report adds `pill`, true when the app draws the [edit pill](#the-edit-pill) |
| `GET /healthz` | no | Health check; returns only `ok` and `polling` |
| `GET /status` | no | Whether a target has a liveswap launch and an app that draws the pill; see [below](#get-statustargetloupe-target-id) |
| `POST /launch-spec` | no | Loupe asks how to launch an app that names the extension in `"with"` |
| `POST /begin` | yes | Show the edit pill before an edit and take the before-shot; see [below](#post-begintargetloupe-target-id) |
| `POST /apply` | yes | Build a patch, publish it and answer with the settled screen; see [below](#post-applytargetloupe-target-id) |
| `POST /publish` | yes | Publish a patch without building |
| `GET /shots/` | yes | The screenshots `/apply` links as `screenshot.url` |

With `-revyl` on (the default), liveswap also listens on `127.0.0.1` at a port picked at start, the
tunnel listener, and registers it with loupe as `tunnelUrl`. A Revyl cloud simulator reaches it
through the `revyl device tunnel` loupe opens. It serves only `GET /seq`, `GET /next`,
`POST /report` and `GET /patches/`, and answers 404 to every other route. A restarted liveswap
picks a new port, so the app has to be launched again.

It replaces an earlier prototype's `server.py` and serves the routes its debug apps already poll, unchanged:
`GET /seq`, `GET /next` (long poll), `GET /patches/<name>`, `POST /report`. `POST /publish` is
the one protocol route that now needs loupe's token (see [Authentication](#authentication)); the polling routes
don't.
Default port 18492. It listens on `127.0.0.1` only (loupe's `docs/extensions.md`, "Security model"),
so how the app reaches it depends on where the app runs:

- Android emulator: `10.0.2.2:18492`, the address the emulator is generally configured to use for
  the host's loopback. The probe run under "[Android: attach the agent](notes/android-attach.md)" reached a second extension
  instance at `10.0.2.2:18493` from a Pixel 7a API 36 emulator.
- iOS simulator: `127.0.0.1:18492`. Observed to reach the host's listeners; not a documented
  guarantee.
- Physical Android device: run `adb reverse tcp:18492 tcp:18492`, then the app polls
  `127.0.0.1:18492`. `adb reverse` is the route this doc uses (`ssh -R` or a relay would also
  work), and the app's poll URL must point at `127.0.0.1` for it. A launch through loupe needs
  neither: it uses the abstract socket under "[Launch through loupe](#launch-through-loupe)",
  which has run on a phone over USB and on a Firebase device (a Firebase device needs loupe #198;
  see [limits.md](limits.md)).

An app whose debug client hard-codes another base URL, such as a VPN address, won't reach a
loopback-only listener until that URL changes. Until then, `-addr` can be set to the app's
hard-coded address, but only if this host currently owns that address; a host can't bind an
address it doesn't have. If it doesn't, the fix is to point the client at `127.0.0.1` and use
`adb reverse`. In that mode the polling routes (`/seq`, `/next`, `/patches/`, `/report`, `/healthz`) are reachable from
that network without a token; only `/apply`, `/publish` and `/shots/` still need it.

Those addresses are for an app that carries its own liveswap client. An app launched through loupe
with `"with":["liveswap"]` needs none of this; see "[Launch through loupe](#launch-through-loupe)".

**One app per instance.** The protocol carries no device identity, so every app that polls the
port gets every patch. Run one extension, with one build command, per app.

**One instance per name.** The extension registers with loupe under `-name`, `liveswap` by
default. Loupe keeps one registration per name, so a second instance with the same name replaces
the first's registration, and each renewal, every 30 s, takes it back. A launch with
`"with":["liveswap"]` then reaches whichever registered last. A second instance needs its own
`-name`, `-addr` and `-data-dir`, and its launches name it in `"with"`. The Android socket that
`adb reverse` maps is named after `-name` too.

## Run

`loupe ext add liveswap` builds and starts liveswap for you, so you rarely run it by hand. When
you do, it runs in one of two modes:

- **Project mode** (no `-build-cmd`): each `/apply` names the app's project directory, and
  liveswap works out the builder, module, source root and SDK paths. See [Project mode](#project-mode).
- **Flag mode** (`-build-cmd` set): liveswap runs your build command for every apply and ignores
  `project`. The rest of this section uses it.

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
| `-build-cmd` | none (project mode) | Flag mode: run with `sh -c` in `-build-dir` on every apply |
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
| `-rebuild-fallback` | true, or false when `LIVESWAP_REBUILD_FALLBACK=0` | Build, install and relaunch the app when the builder refuses an edit; see "[Rebuild fallback](#rebuild-fallback)" |
| `-rebuild-timeout` | 20m | The fallback's full build |
| `-relaunch-timeout` | 2m | Wait for the relaunched app's first report |
| `-ios-device` | true, or false when `LIVESWAP_IOS_DEVICE=0` | Load liveswap into launches on a physical iPhone. Patches, the pill and reports go through a folder in the app's container, by loupe's `/api/app-file`. Off, liveswap declines those launches |
| `-revyl` | true, or false when `LIVESWAP_REVYL=0` | Open the tunnel listener and load liveswap into launches on a Revyl iOS simulator (`revyl-ios`). Off, liveswap opens no second listener and declines those launches |
| `-device-poll` | 250ms | How often to read a phone app's reports file while a report is due |

`JAVA_HOME` and `ANDROID_HOME` from the environment win over what liveswap finds itself. loupe
passes both from the shell that ran `loupe ext add`.

### Project mode

With no `-build-cmd`, `/apply` takes the app's directory from `?project=`, or from the
`X-Loupe-Cwd` header that `loupe ext call` sends when `project` is absent. The directory can be
the repo root: liveswap searches it for the platform of the app launched on the apply's `target`, and matches
that package against each candidate.

| Platform | What liveswap finds | How |
| --- | --- | --- |
| Android | Gradle root, app module, source root, JDK, SDK | A module whose build file applies `com.android.application`, directly or through a version-catalog alias. Several app modules are told apart by `applicationId` or `namespace`. JDK: `JAVA_HOME`, then `java_home -v 21`, then Homebrew's `openjdk@21`, then Android Studio's |
| iOS | Project or workspace, scheme, module, bundle id | Runs `xcodegen generate` when only a `project.yml` exists, then picks the scheme whose bundle id matches the launched app |

The answer's `project` field reports what it found. When the project changes, liveswap stops what
it held for the old one, such as the Android warm compiler.

**First iOS apply.** On iOS the first apply builds the app with liveswap's Swift flags
(`baseline.sh`), installs it and relaunches it, and answers `fallback: "bootstrap"`. It does the
same when the running app isn't liveswap's build: the loader reports the UUIDs of the images it
loaded, and liveswap compares them with the baseline's. The first bootstrap on a Mac also builds
`liveswap-thunk`, which compiles swift-syntax; on porchlight that apply took 119 s, and later
bootstraps about 8 s.

`/seq` is seeded from Unix time, so it is unique per process (iOS loads `Live_<seq>` modules) and
an Android app that reads it at launch skips patches from an earlier run.

## Launch through loupe

A registered extension lets one loupe launch load the iOS loader or the Android agent, so the app
carries no liveswap code, build setting or permission. Loupe takes `with` from v0.5.0. A loupe with
`loupe ext add` puts every extension added that way into each launch that has no `with`, so the
`"with":["liveswap"]` below is only needed on older loupe; `"with": []` (`-with none` on the CLI)
launches without it.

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
| iOS simulator | `env`: `DYLD_INSERT_LIBRARIES`, the loader built for that simulator, `LIVESWAP_SERVER`, the listen address, and `LIVESWAP_LAUNCH` | Launches with them as `SIMCTL_CHILD_*`, the loader joined with the camera shim when one is staged. A running app is relaunched |
| Android | The agent `.so` for the device's ABI, the runtime dex, options `runtime=@dex,server=local://liveswap,target=<loupe target>`, and `reverse: liveswap` | Runs `adb reverse localabstract:liveswap tcp:<port>` on every launch, then attaches the agent once the app is up, unless its `.so` is already in the process's maps |
| Revyl iOS simulator (`revyl-ios`) | `args`: `-LiveswapServer` with the tunnel URL and `-LiveswapLaunch` with the launch id, and `tunnel: true`. Nothing is built: the app links the loader | Tunnels the port of the registered `tunnelUrl` with `revyl device tunnel`, then launches with each arg as a `--launch-arg`. Needs loupe v0.7.0 or later |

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

**Revyl iOS simulator.** A Revyl cloud simulator takes no `DYLD_INSERT_LIBRARIES`, so the app links
the loader instead. `LIVESWAP_EMBED_LOADER=1` makes `baseline.sh` build for arm64, link
`liveswap_loader.dylib` into the app target, copy it into `Frameworks/`, and zip the `.app`; the
project needs no changes. Install the zip it prints through loupe, not another build: it is the
baseline patches are diffed against. The app's deployment target must not pass the Revyl runtime's
iOS, `LIVESWAP_MAX_IOS` (27.0 by default), and `baseline.sh` stops if it does; add
`IPHONEOS_DEPLOYMENT_TARGET=27.0` to the xcodebuild args then. [Limits](limits.md) has what has run
on a Revyl simulator.

```sh
export LIVESWAP_THUNK=$(ios/thunk/build.sh)
LIVESWAP_EMBED_LOADER=1 ios/builder/baseline.sh <checkout> <Module> iphonesimulator \
  -project <X>.xcodeproj -scheme <Scheme>
# install <checkout>/.build/liveswap/<Module>.app.zip with POST /api/install?target=revyl:<session>,
# then launch it through loupe on that target with "with":["liveswap"]
LIVESWAP_PROJECT=<checkout> LIVESWAP_MODULE=<Module> LIVESWAP_SDK=iphonesimulator \
  ./liveswap -build-dir <checkout> -build-cmd 'python3 <src>/ios/builder/watch.py --once -'
```

An edit that needs the app rebuilt answers 409 `needsUpload`: run `baseline.sh` again, upload,
install and launch.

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

This ran on a fresh clone of the [porchlight](https://github.com/bmcreations/porchlight) sample app (one chat screen written in both SwiftUI and Compose, not
included here) against a separate loupe server. Each platform got one launch and
one apply that changes a caption, after a message had been sent:

| Device | Launch | Apply | Result |
| --- | --- | --- | --- |
| An iPhone 18 Pro simulator, iOS | 200, new pid | 200, build 5274 ms (first, cold) | Caption in `/api/ui`, sent message kept |
| An API 36 emulator (`emulator-5554`), APK without `INTERNET` | 200, `attached: true`, reverse set | 200, build 3442 ms | Caption in `/api/ui`, sent message kept |

That run registered the extension from a loop calling `POST /api/extensions`. Self-registration
came after it. Run alone against the same loupe server, the extension showed in `/api/extensions` with
`"launch": true` and was still there 100 s later, past loupe's 90 s expiry, and the Android run
under "[Builder contract](#builder-contract)" launched through it.

## Teardown

On SIGTERM or SIGINT, liveswap deregisters from loupe, stops its builds and the Android warm
compiler, and exits within 10 s. `loupe ext remove liveswap` sends that SIGTERM. A SIGKILL skips
all of it, and these outlive the process:

- **The Android warm compiler.** It runs detached, in its own session, so it outlives the
  extension; its parent pid is 1. It exits after 30 idle minutes. Its pid is in
  `<checkout>/build/liveswap/<module>-warm.pid`, with `:` in a module path written `_`
  (`:feature:chat` is `feature_chat`), and `pgrep -fl Warm.java` lists every one running.
- **The Android socket reverse**, `adb reverse localabstract:liveswap`, which loupe sets on each
  launch. The socket is named after `-name`.
- **The registration.** It renews every 30 s and loupe drops an entry 90 s after its last
  renewal. `DELETE /api/extensions?name=liveswap` (or the `-name` it ran with) removes it at once.
- **The claim** on the device.

The Gradle and Kotlin compile daemons a fallback rebuild starts are shared, user-level daemons.
liveswap leaves them running even on SIGTERM, since other builds reuse them, and they stop when
idle.

```sh
kill <liveswap pid>                                   # or Ctrl-C where it runs
kill $(cat <checkout>/build/liveswap/<module>-warm.pid)
adb -s <serial> reverse --remove localabstract:liveswap
curl -sk -X DELETE "${H[@]}" "https://localhost:18456/api/extensions?name=liveswap"
curl -sk -X DELETE "${H[@]}" "https://localhost:18456/api/claims?target=<target>"
```

The app keeps the loader or agent, and every patch it loaded, until it is relaunched without
`"with":["liveswap"]`.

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

liveswap keeps one launch per target: the app, its platform and a launch id. A launch on one
target replaces that target's launch and leaves every other target's alone, so an app launched on
one simulator keeps getting patches after a launch on another. Each launch's app gets only the
patches applied to its target. A `/next` poll or `/report` that sends a `launch` other than the
current one on any target is from an app left running from an earlier launch: the poll is held for
its 30 s and answers 204, and the report goes to the report log marked `ignored` without answering
any apply. The Android runtime sends the loupe `target` it was launched on instead, and one from a
target with no launch is turned away the same way. Loupe asks for a launch spec even when the agent
is already attached, which starts a new launch, so Android can't be matched on `launch`. An app
that sends neither (an older loader, one started by hand, a runtime launched on a target whose id
loupe wouldn't accept as an option value) is taken for the newest launch's app, and is turned away
while that launch is on a physical iPhone, which never polls over HTTP.
`/healthz` takes none either because it is a health check; it returns only `ok` and `polling`.
`/status` takes none for the same reason; it answers two booleans about one target.
`POST /launch-spec` takes none because loupe calls it without credentials. It builds the loader or
agent for the target it names, at most once per key, and answers file paths, so any local process
can make it build. It answers 204 for an app it has nothing for, such as an iOS `com.apple.*`
system app, an app on a physical iPhone (`ios-device`) when liveswap runs with `-ios-device=false`,
or an app on a Revyl simulator (`revyl-ios`) with `-revyl=false`, and loupe launches that app without it. A declined launch leaves liveswap's record of
the app launched on that target alone.

```sh
curl -X POST "http://127.0.0.1:18492/apply?target=<id>" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  -H "X-Loupe-Agent: claude" -H "X-Loupe-Session: $SESSION"
```

Through loupe's proxy, `/api/ext/liveswap/`, the caller sends only loupe's token. The proxy strips
`Authorization`, so liveswap accepts a second credential: at start it makes one random
`proxySecret` (base64url of 32 bytes), sends it in every registration, and loupe sets it on each
proxied request as `X-Loupe-Proxy-Secret`. liveswap compares it in constant time, never accepts an
empty one, and accepts it wherever it accepts the bearer token. It registers before it starts
serving, so a restarted liveswap never meets loupe holding an old secret. A loupe older than
this contract sends no secret, and proxied calls get 401; call liveswap directly then.

```sh
loupe ext call liveswap apply ...   # from the app's directory; see loupe's README
```

## `POST /apply?target=<loupe target id>`

Send `X-Loupe-Agent` and `X-Loupe-Session`; they are passed to loupe, so the agent's claim stays
its own. The extension has no claim logic. One apply runs at a time.

| Parameter | Meaning |
| --- | --- |
| `target` | Required. The loupe target id from `/api/targets`: `sim:<udid>` for a simulator, the serial for an Android device |
| `project` | Project mode: the app's absolute directory. Ignored in flag mode |
| `fallback` | `0` turns the [rebuild fallback](#rebuild-fallback) and the iOS bootstrap off for this apply |
| `Authorization: Bearer <loupe token>` or `X-Loupe-Proxy-Secret` header | Required; a missing or wrong one gets 401. See [Authentication](#authentication) |
| `X-Loupe-Cwd` header | Project mode: used as `project` when the parameter is absent |
| `X-Loupe-Agent`, `X-Loupe-Session` headers | Passed to loupe, so its calls run under the caller's claim. Without them, a fallback or bootstrap relaunch is refused by the caller's own claim: 502 `launchFailed` with `claimedBy` |

| Status | `code` | Meaning |
| --- | --- | --- |
| 200 | | Applied; `ui` inline, `screenshot.path` and `screenshot.url` (served at `/shots/`, token required), `settle` (`stable`, `shots`, `settleMs`), `changed` |
| 400 | `badRequest` | No `target` |
| 400 | `noProject`, `badProject` | Project mode: no `project` or `X-Loupe-Cwd`, or it isn't an absolute directory |
| 409 | `ambiguousProject` | More than one app module or scheme matches; `candidates` lists them. Pass the one you mean as `project` |
| 409 | `unsupportedPlatform` | The launched app's platform has no builder |
| 409 | `needsBootstrap` | iOS with `fallback=0`: the app isn't liveswap's build, so a patch would replace nothing |
| 409 | `needsUpload` | Revyl iOS: the edit needs the app rebuilt, or the app isn't liveswap's build (`fallback: "bootstrap"`). liveswap can't install there; `error` says how to build and install one |
| 422 | `noAppModule`, `noXcodeProject`, `noAppTarget`, `unsupportedProduct` | Nothing under `project` builds the launched app |
| 422 | `noJdk`, `noAndroidSdk`, `noXcodegen`, `xcodegenFailed`, `xcodebuildFailed` | A tool the build needs is missing or failed; `error` says which and how to fix it |
| 500 | `thunkFailed`, `bootstrapFailed` | iOS: building `liveswap-thunk`, or the first build, failed |
| 409 | `appNotPolling` | No `/next` poll in `-poll-window`; the build was not run |
| 409 | `busy` | Another apply is running |
| 409 | `needsRebuild` | The app reported `ok:false`; `error` and `report` carry its reason |
| 409 | `noLaunch` | The builder refused the edit, or `project` mode needs the app's platform, and no launch through loupe on `target` has named this extension. When other targets have one, `launchedOn` lists them |
| 409 | `rebuildPending` | With the fallback off: the last fallback built the app but didn't finish installing or launching it |
| 422 | `buildFailed` | `output` has the compiler output; nothing was published. With the fallback off, a refused edit lands here too, with `refused` |
| 422 | `rebuildFailed` | The fallback's full build failed; `output` has its output, and the app and the baseline are unchanged |
| 422 | `packageSourceMissing` | The rebuild relaunched the app, but Xcode did not compile a new package source SwiftPM lists. The baseline matches the running app. `discovery.next` says what to check |
| 422 | `packageSourceUnverified` | The rebuild relaunched the app, but the build left no source list for the package, so liveswap can't confirm the new source |
| 502 | `installFailed`, `launchFailed` | Loupe refused the fallback's install or launch |
| 502 | `loupeError` | The patch is on the device, the screenshot or tree read failed |
| 504 | `noReport` | The app sent no report for this seq |
| 504 | `noStartReport` | The relaunched app sent no start report in `-relaunch-timeout` |

### Response fields

A 200 from a hot swap:

| Field | Meaning |
| --- | --- |
| `seq` | The patch's sequence number |
| `ui` | The UI tree from loupe's `/api/ui?interactive=1` |
| `screenshot.path`, `screenshot.url` | The screenshot after the screen settled; `url` is served at `/shots/` and needs the token |
| `settle` | `stable`, `shots`, `settleMs`; with `-settle-trace`, also `timeline` |
| `changed` | Whether the screen differs from the before-shot; absent when either shot didn't decode or the before-shot was late |
| `pillArea` | `{"rect":[x,y,w,h],"screen":[w,h]}`, in the screen's pixels: the area the [edit pill](#the-edit-pill) may cover, left out of `settle` and `changed`. Absent when the app takes the pill down instead |
| `beforeLate` | `true` when the before-shot returned after the patch was published, so it wasn't compared |
| `beforeShot` | `{"from":"begin","ageMs":n}` when the before-shot came from `/begin`: `ageMs` is how long before this response it was taken. An edit that took minutes compares against a screen that may have changed since |
| `buildMs`, `applyMs`, `uiMs`, `compareMs`, `totalMs` | Stage times; `uiMs` is the `/api/ui` read and `compareMs` the before/after pixel check |
| `prewarmWaitMs` | Android: how long the apply waited for a prewarm that was still running |
| `report` | The app's own report; the iOS loader's fields are below |
| `timings` | `downloadMs`, `redefineMs`, `recomposeMs`, ... when the app reports them |
| `build` | The builder's notice |
| `project` | Project mode: the directory, platform and what liveswap detected (Android: `gradleRoot`, `module`, `src`, `javaHome`, `androidHome`; iOS: `container`, `scheme`, `module`, `bundleId`) |
| `autolinkRetry` | iOS: the first attempt's `seq`, `buildMs` and `error`, when the patch was built again with auto-link; see [Keeping idle iOS builds fast](notes/ios-idle-builds.md) |

An iOS `report` also has:

| Field | Meaning |
| --- | --- |
| `refreshMs` | Time the loader spent refreshing the screen |
| `uikit` | What it rebuilt, redrew or reloaded; see [Refreshing UIKit screens](notes/uikit-refresh.md) |
| `scrollsRestored` | Scroll views it put back after SwiftUI moved them in the refresh |
| `scrollsWaiting` | Off-screen scroll views, such as one on another tab, it will put back when they are shown |
| `redraw` | `token`: only the edited views' bodies ran again. `graph`: every body did. `fallback`: the graph wasn't reached. See [Redrawing only the edited views](notes/redraw-tokens.md#redrawing-only-the-edited-views) |
| `fullBecause` | On a `graph` or `fallback` report from a loader with tokens: why |
| `tokenReads` | On a `token` report: the number of token reads |

A 200 from the [rebuild fallback](#rebuild-fallback) has the screenshot and UI tree, plus:

| Field | Meaning |
| --- | --- |
| `fallback` | `"rebuild"`, or `"bootstrap"` for a first iOS apply in project mode |
| `refused` | Each refused edit's `file`, `line` and `reason` |
| `discovery` | When iOS checked a local package's new sources, `reason` and the number of `files` checked. See [Package discovery](#package-discovery-ios) |
| `reason` | The first refusal, as `file:line: reason` |
| `pid` | The new process |
| `rebuild` | `buildMs`, `installMs` and `launchMs` of the full build, install and launch |
| `buildMs` | The patch build that found the refusal |
| `build` | What the full build printed |
| `start` | The new process's start report |
| `state`, `note` | `state` is `"reset"`: navigation, `@State` and `remember` values and scroll positions are gone |

An error carries `code` and the fields its row in the status table names. An unresolved package
check also carries `discovery`, with a next step and the path to a local diagnostic report.

## `POST /begin?target=<loupe target id>`

Call it before editing, with the same token and `X-Loupe-Agent`/`X-Loupe-Session` headers as
`/apply`. It takes the before-shot for the next `/apply` on that target, then opens a loupe
transaction, so the app shows the [edit pill](#the-edit-pill) while you edit. The next `/apply`
closes it. A `/begin` without an `/apply` stays up until loupe's lease runs out (90 s by default)
or another `/begin` replaces it.

| Status | `code` | Meaning |
| --- | --- | --- |
| 200 | | `{"ok":true,"pill":true,"transaction":{...}}`, loupe's transaction |
| 200 | | `{"ok":true,"pill":false,"note":...}`: this loupe has no `/api/transactions`, so no pill. `/apply` works as before |
| 400 | `badRequest` | No `target` |
| 409 and others | `loupeRefused` | loupe refused the transaction; `loupe` is its answer, such as another agent's `claimedBy` |
| 502 | `loupeError` | loupe didn't answer |

`/begin` is optional. An `/apply` without one takes its own before-shot, then opens the
transaction itself, so the pill shows for the build and the settle.

## `GET /status?target=<loupe target id>`

What liveswap knows about one target, for loupe to decide whether its own edit pill would draw
over liveswap's. No token. Always 200:

```json
{"ok": true, "attached": true, "pill": true}
```

| Field | Meaning |
| --- | --- |
| `attached` | The target has a launch through loupe with liveswap |
| `pill` | The app from that launch said in its start report that it draws the [edit pill](#the-edit-pill) |

`pill` is false until the app's loader or runtime sends its start report after a launch, and stays
false for a loader from before the pill, which doesn't say. On a physical iPhone the loader reads
the pill from `pill.json` in its folder, and a loader from before that says false. It is false on
Android before 10 (API 29), where the runtime doesn't draw it. A relaunch through loupe that finds the Android runtime already attached
keeps the running app's answer. A target liveswap has no launch for, or no `target`, answers
`attached` and `pill` false.

## The edit pill

While an agent holds a loupe transaction on the app's target, the app draws a pill at the top of
the screen: a ring spinner and "Claude is making changes…" (the name comes from `X-Loupe-Agent`),
outlined in that agent's cursor colour in loupe's viewer. When the transaction closes, it turns into
a green check and how long the change took to reach the screen, such as "Updated in 0.3 s" (never
less than 0.1 s), and goes after about 1.5 s. A failed apply shows a red "!" and "Edit failed",
with the error `code` when it is short, for 3 s.

On Android, the ring pauses while the runtime waits for Compose to finish drawing. The ring
shares the app window, so its own frames would otherwise keep the window busy. The pill stays
visible. The time on the check measures patch publication to the runtime report. The build
runs before that interval and the screenshot checks run after it.

loupe owns the transaction (`POST`, `DELETE` and a long-polled `GET` on `/api/transactions`, from
loupe's `feat/agent-transactions`). liveswap:

- opens one on `/begin` and on `/apply`, renews it every 30 s while the apply runs, and closes it
  on every way out of `/apply`: `done` once the settle shots are in, `error` with the error's `code`
  otherwise. A rebuild changes the text to "… is rebuilding the app…";
- follows the target's transaction with one long-poll watcher, so a transaction another caller
  opens or closes shows too;
- with the iOS loader or the Android runtime, leaves the pill up from `/begin` until the check or
  the error shows, and leaves the pill's area out of the settle shots and the `changed` compare.
  The loader says `pillStays: true` in its baseline report (the Android runtime in its attach
  report, on API 29 and up) and reports the area with each pill it shows (a
  `pill` report with `rect` and `screen`, in the screen's pixels), and the patch report carries it
  again as `pillRect` and `pillScreen`. `/apply` answers it as `pillArea`. While the area is left
  out, `changed` ignores a pixel that moves by 4 levels or less per channel: on a physical iPhone
  a no-op apply moved about 150k pixels by 1 to 3 levels while the pill was up;
- for a loader that doesn't say `pillStays` (an older loader or Android runtime), holds the pill back
  from the moment a patch is published or a relaunch starts until the settle shots are in, so the
  settle screenshot has no pill in it. The check shows before the `ui` read, which leaves it out
  because the pill isn't an accessibility element.

A loupe without the route answers its `GET` or `POST` with a bare 404. liveswap logs that once and
turns the pill off until it restarts; `/apply` is unchanged. A 404 with loupe's JSON `error` means
loupe doesn't list the target yet, and the watcher tries again.

On the wire, the loader adds `pill=<the last pillSeq it got>` (0 at first) to its `/next` poll.
Every answer to such a poll carries `pill` and `pillSeq`, either inside a notice or alone, without
`seq`, when only the pill changed. `pill` is `null` for none, or
`{"state","text","detail","ttlMs","accent"}` with `state` one of `working`, `done` or `error`.
`accent` is a working pill's `#RRGGBB` cursor colour: the `accent` loupe puts on the transaction,
or, from a loupe without it (before loupe #208), the same hash of the agent's name as loupe's
`web/cursor.js`. A loader
removes a pill when its `ttlMs` runs out. For a loader without `pillStays`, a notice always comes
with `pill: null`, and the loader takes the pill down, waiting for the frame to commit, before it
applies the patch.

The pill isn't an accessibility element. On iOS it is a window above the app's that takes no
touches; on Android it is a child of the focused activity's decor view, which needs API 29 or
later. There it is marked not important for accessibility and not visible to the user: loupe's and
uiautomator's tree dumps ask for views that aren't important, but both skip one that isn't visible.
A Revyl build links the same loader.

Its look is the Lens design: the same dark capsule over light and dark apps. On iOS it springs in
from a little lower and smaller and eases out. On Android a small dark dot springs up where the
pill's middle will be and opens sideways into the capsule, then the icon and text fade in; going, the
text fades, the capsule closes back to the dot and the dot shrinks away. A state change keeps the same capsule: its width moves to
fit the new text, the old text fades out before the new one fades in with its icon, and the outline
fades to the new colour. The check draws on and the capsule pops; an error nudges it up twice. A
patch still takes the pill down at once, with no animation. With Reduce Motion on iOS, or animator
duration scale 0 on Android, the ring stands still, the width snaps and a change is a short
cross-fade on iOS or immediate on Android, where the pill also comes and goes with no dot.

On iOS 26 and later, with Reduce Motion off, the pill comes out of the Dynamic Island instead, like
a drop of black ink: a droplet bulges from the island's lower edge, stretches into a neck that
pinches off, falls to the pill's place and spreads to the pill's width, and the capsule fades in
over it. Going, the capsule fades out over the droplet, which narrows to a drop and rises back into
the island, necking into it as it nears. The droplet and a glass stand-in over the island share one
glass container, so the neck is the glass merging while the two are close; the glass shows only
while the pill comes or goes. Apple doesn't publish
the island's frame, so the loader keeps a table of it per model (14 Pro to 18 Pro Max, and the
Air), measured from UIKit's own record of the sensor housing; a model missing from the table uses
that record when it is shaped like an island. Where the pill has no island to line up with (a notch
or no cutout, iPad, landscape, a window smaller than the screen), the droplet comes out of the top
edge, centred. A turn or resize in the middle of either ends it at once, and a shown pill moves to
the new top centre. Below iOS 26 the pill springs in as above, and with Reduce Motion it fades in
place.

On a phone in hand, a done pill plays the success haptic and an error the error one: iOS's
`UINotificationFeedbackGenerator`, and Android's `CONFIRM` or `REJECT` (`VIRTUAL_KEY` or
`LONG_PRESS` below API 30). At most one a second, none while working, and the system's haptics
setting applies. Simulators, emulators and Revyl devices have none.

Its colours, sizes and font are kept in one block in each loader and its timings in another:
`LiveswapPillView.Look` and `LiveswapPillView.Motion` in `ios/loader/Liveswap.swift`, and the
constants at the top of `PillView.java`.

## Rebuild fallback

Some edits can't go into a running process: on iOS anything outside a function or
computed-property body (see "[iOS real-source builder](notes/ios-real-source-builder.md)"), on Android a changed class initializer.
The builder refuses those (see "[Builder contract](#builder-contract)"). Instead of answering 422, `/apply` then:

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

On a Revyl iOS simulator neither the fallback nor the bootstrap runs, since both end in an
install liveswap can't do there: `/apply` answers 409 `needsUpload` before the full build.

A compile error is never a refusal. The thunk checks that the edited file parses first, so a
dropped brace is answered with the parser's error (exit 65) rather than read as a change outside a
body. On Android the refusal check runs only after the compile succeeds.

The fallback's runs on an iOS simulator and an Android emulator, step by step, are in
[Rebuild fallback runs](notes/rebuild-fallback.md).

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
[API 36 emulator](#launch-through-loupe) above, `emulator-5554`, the porchlight sample app). The iOS side has not run live.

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

### Environment

| Variable | Set by | Meaning |
| --- | --- | --- |
| `LIVESWAP_SEQ` | extension | This patch's sequence number |
| `LIVESWAP_PATCHES` | extension | The directory `/patches/` serves; the builder writes its patch files there |
| `LIVESWAP_APPLIED` | extension | The highest seq the app has reported `ok` for, or `0` before the first |
| `LIVESWAP_LAUNCH` | extension, after its first `/launch-spec` answer | Changes on every answer; a new value means a new app process with no patches |
| `LIVESWAP_REBUILD=1` | extension, for the rebuild fallback | Build the whole app instead of a patch |
| `LIVESWAP_PREWARM=1` | extension, after a launch on Android | Take the launch's baseline and start the warm compiler; see [Android warm compiler](notes/android-warm-compiler.md) |
| `LIVESWAP_PREWARM=toolchain` | extension, when it starts | iOS builder: print the saved toolchain file list and build nothing; see [Keeping idle iOS builds fast](notes/ios-idle-builds.md) |
| `LIVESWAP_AUTOLINK=1` | extension, after a `dlopen(` failure on a patch built with `autolink: false` | iOS: build the patch again with auto-link, and keep auto-link for the rest of the plan |
| `LIVESWAP_AUTOLINK=patch` | extension, after a `missingWeak` refusal | iOS: build the patch again with auto-link for that patch only |
| `LIVESWAP_PROJECT`, `LIVESWAP_MODULE`, `LIVESWAP_SDK`, `LIVESWAP_THUNK` | you, in the extension's environment | iOS builder settings; see [Launch through loupe](#launch-through-loupe) |
| `LIVESWAP_REBUILD_FALLBACK=0` | you, in the extension's environment | Makes `-rebuild-fallback` default to false |

### Exit codes

| Program | Exit | Prints | Result |
| --- | --- | --- | --- |
| Build command | 0 | The notice JSON as the last line of stdout; with `LIVESWAP_REBUILD=1`, `{"install": <path>, "buildMs": ...}` | The extension publishes the patch, or installs the app |
| Build command | 3 | `{"refused": [{"file", "line", "reason"}]}` as the last line; `line` may be missing | A refusal: the rebuild fallback runs, or 422 `buildFailed` with `refused` when it's off |
| Build command | any other non-zero, a timeout, or a last line that isn't JSON | | Build failure: 422 `buildFailed` |
| `liveswap-thunk` | 0 | Patch source on stdout | |
| `liveswap-thunk` | 1 | | No change |
| `liveswap-thunk` | 2 | `PATH:LINE: error: <reason>` on stderr | Refused |
| `liveswap-thunk` | 64 | | Usage error |
| `liveswap-thunk` | 65 | The parser's `PATH:LINE: error:` lines | `CURRENT` doesn't parse; `watch.py` reports a compile error, not a refusal |

### Package discovery (iOS)

For a custom target layout or a package the build log names only through its target graph,
the builder runs `swift package describe` to get the target roots and the files left after
`sources:` and `exclude:`. A target under `Sources/<Target>` with a compiler file list skips
this step. The command has a 10 second timeout and a scratch directory under `.build/liveswap`.

The builder checks membership when a new Swift file appears in a watched folder or
`Package.swift` changes. Only listed files trigger the rebuild. A failed check gives
`buildFailed` with `discovery.reason` set to `swiftPMUnavailable`. Run `swift package describe`
in the package and retry. The builder remembers the failure for 30 seconds unless the
candidate files or manifest change.

After the rebuild the builder compares the `predicted` files with Xcode's compiled lists.
`confirmed` means every one was compiled. `notCompiled` means SwiftPM lists a file Xcode
skipped. Check the active scheme and target. `missingFileList` means the build left no list
to compare. On a mismatch, `files` counts the unconfirmed files.

Unresolved cases write `package-discovery-*.json` (mode 0600) in the data directory. It holds
the schema version, kind, reason, counts, optional cause and next step. It has no source,
paths, module or file names, or compiler output. Liveswap uploads nothing. The `/apply`
response names the report in `discovery.report`. The local `applies.jsonl` log records only
the file name for that field.

### Notice fields

The notice is everything the app's `/next` expects except `seq`. Besides the patch, the builders
put these in it:

| Field | Builder | Meaning |
| --- | --- | --- |
| `warning` | Android | The classes directory is newer than the APK and no copy matching the APK was kept, so edits compiled since the install won't be patched |
| `unconfirmed` | Android | Seqs whose group keys this notice carries again, because `LIVESWAP_APPLIED` hasn't reached them |
| `compiler`, `gradleReason` | Android | `compiler: "gradle"` and why, when the apply went to Gradle instead of the warm compiler |
| `types`, `digests` | iOS | The types the patch's members extend, and a digest per type; the loader refreshes UIKit screens from them |
| `toolchainFiles` | iOS | The files a replay loads; the extension maps them and takes the field out before publishing |
| `autolink`, `autolinkWeak` | iOS | Whether the patch links with auto-link, and up to five weak symbols that kept it on |
| `weak` | iOS | Every weak undefined symbol, which the loader looks up with `dlsym` before `dlopen` |
| `tokens` | iOS | With `--tokens`: the types whose replacement `body` reads the type's token first; see [Redrawing only the edited views](notes/redraw-tokens.md#redrawing-only-the-edited-views) |
| `*Ms` | both | Build stage times (`compileMs`, `dexMs`, `signMs`, ...), copied to `buildTimings` in `applies.jsonl` |

## Builders

- Android: `android/builder/watch.py --once --project <checkout>`. Its
  baseline, cumulative class set and group-key history persist in
  `<checkout>/build/liveswap/<module>.json`. With no state, or on a new launch, the baseline is
  the classes that match the installed APK. The notice carries `warning` when the classes
  directory is newer than the APK and no copy that matches it was kept; "[Builder contract](#builder-contract)" says
  how to clear it.
- iOS: `ios/builder/watch.py --once <identity>` builds the patch for `LIVESWAP_SEQ`. For a
  simulator, set `LIVESWAP_SDK=iphonesimulator` and pass `-` to sign ad hoc; the app must be a
  Debug build for the simulator, with its flags recovered by `flags.sh` from that build's log.
  `flags.sh` also snapshots the sources the build compiled. While that snapshot exists the patch
  comes from the app's own edited files through `liveswap-thunk` (set `LIVESWAP_THUNK` to its path), not
  from `Live.swift`; see "[iOS real-source builder](notes/ios-real-source-builder.md)".

## Build prerequisites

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
  and dexes with `--min-api 26`, the level `InMemoryDexClassLoader` needs. The [probe run](notes/android-attach.md) used
  `android-37.2`.
- Loader: Xcode's iphonesimulator SDK, and `python3` to read `simctl list -j`. With a UDID that
  isn't an iOS simulator in that list, the script stops before compiling and names the UDID.
