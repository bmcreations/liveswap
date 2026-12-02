# Rebuild fallback runs

What the fallback does is under [Rebuild fallback](../reference.md#rebuild-fallback) in the reference.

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
