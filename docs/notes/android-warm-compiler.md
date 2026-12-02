# Android warm compiler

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

Measured on a Pixel 7a emulator (`emulator-5554`, API 36) with the [porchlight](https://github.com/bmcreations/porchlight) sample app (one 309-line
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
