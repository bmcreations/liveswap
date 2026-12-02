# Notes

Measurements and design history, one topic per file. Flags, routes and status codes are in
[reference.md](../reference.md).

- [android-attach.md](android-attach.md): the JVMTI agent and runtime, attaching by hand, and
  one-class mode from a dex file.
- [android-warm-compiler.md](android-warm-compiler.md): how the warm Kotlin compiler starts, when an
  apply goes to Gradle instead, and its timings.
- [compose-state.md](compose-state.md): how an Android apply keeps `remember` state, and the edit
  that still resets it.
- [ios-idle-builds.md](ios-idle-builds.md): why an iOS build after an idle gap was slower, the
  toolchain mapping, `-ignore_auto_link` and the weak-symbol check.
- [ios-loader-and-flags.md](ios-loader-and-flags.md): the two Swift flags and their size cost, and
  inserting the loader into a simulator app.
- [ios-real-source-builder.md](ios-real-source-builder.md): `liveswap-thunk`, what it patches and
  refuses, and how `watch.py` drives it.
- [rebuild-fallback.md](rebuild-fallback.md): the rebuild fallback on one iOS simulator and one
  Android emulator, step by step.
- [redraw-tokens.md](redraw-tokens.md): how a patched SwiftUI view is made to draw again, from
  invalidating the whole AttributeGraph to running only the edited views' bodies.
- [screenshot-timing.md](screenshot-timing.md): when each platform reports a patch, and when the
  extension counts the screen as settled.
- [scroll-restore.md](scroll-restore.md): how a full invalidation moves a scrolled `ScrollView`, and
  how the loader puts it back.
- [time-budget.md](time-budget.md): the `applies.jsonl` row each apply writes, and what `changed`
  and `beforeLate` mean.
- [uikit-refresh.md](uikit-refresh.md): how the loader rebuilds, redraws or reloads the UIKit
  screens a patch touches, and what it doesn't reach.

## Launching an app with the agent or loader

Without them, an app has to carry its own hot-swap client. The agent and the loader
below go in from outside the app instead, so the app needs no liveswap code: the loader at launch on
an iOS simulator, the agent into the running process on Android. A launch through loupe
runs these steps for you (see "[Launch through loupe](../reference.md#launch-through-loupe)"); this section is what happens underneath, and
the manual route.

- [Android: attach the agent](android-attach.md)
- [iOS simulator: insert the loader](ios-loader-and-flags.md)
