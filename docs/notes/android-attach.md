# Android: attach the agent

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
both, copies them into the app's `code_cache` with `rm -f` first (see "[One class from a dex file](#one-class-from-a-dex-file)"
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

## One class from a dex file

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
