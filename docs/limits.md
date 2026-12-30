# Limits

## What gets patched

- A physical iPhone needs a loupe with the app-file routes
  (`PUT`/`GET /api/app-file`). Patches and reports go through files in the app's container, and
  each loupe call to the phone takes 0.15 to 0.5 s.
- Android on a physical device has run through a loupe launch on one phone, a Seeker
  (Android 16, USB), with the porchlight sample app: a warm patch that changed the "Today" text took
  2.9 s end to end, a Gradle one 6.5 s, and a refused edit fell back to a rebuild, install and
  relaunch in 6.0 s. It has also run on one Firebase Pixel 10 (API 36, which loupe reaches as
  adb over TCP on `localhost:<port>`), with porchlight's clean build: a Gradle patch that changed
  the "Today" text took 9.1 s end to end, 2.2 s of it downloading the patch's 3 classes, and a refused edit
  fell back to a rebuild, install and relaunch in 49.9 s, 39.5 s of it the install. On a
  Firebase device SELinux denies the app `connectto` on the socket `adb reverse` sets up
  (`tcontext=u:r:shell:s0`), so this needs a loupe with
  [loupe #198](https://github.com/bmcreations/loupe/pull/198), which relays the socket from
  inside the app's uid (`run-as`) instead, and the Firebase reservation must be held by that
  loupe. Before #198 the apply answered `noReport` after 20 s.
- A Revyl cloud iOS simulator has run through a loupe launch on one device, an iPhone 18 Pro Max
  (iOS 27.0), with porchlight's `LIVESWAP_EMBED_LOADER=1` build installed through loupe. Five
  patches that changed the "Today" text each showed in loupe's `/api/ui` 0.8 to 4.2 s after the
  source file was written (median 1.6 s; the 4.2 s one was the first, with a cold compile). That
  is as fine as the measure goes: each `/api/ui` call to the device took about 0.8 s. The `/apply`
  answers took 3.0 to 6.6 s, since each also waits for the screen to settle and reads it back.
  This needs loupe v0.7.0 or later, for its launch args and tunnel. An edit that needs a rebuild
  answers 409 `needsUpload` instead of falling back, since liveswap doesn't reinstall the app there.
- iOS patches replace function and computed-property bodies. The builder refuses a change to a
  stored property, type, signature, conformance or initializer, to a Swift file added to the app
  target, or to a file added, edited or deleted in a local Swift package. The builder doesn't edit
  the Xcode project. A file that isn't a target member is ignored, and a call to it fails with a
  hint to add it to the target.
- On Android the builder refuses a change to a class initializer, such as a top-level or companion
  `val`. An edit inside the composable that owns a `remember` resets that state.
- A refused edit falls back to the app's incremental build, an install and a relaunch: 4 to 7 s on
  the test apps, and navigation, `@State` and `remember` values start over. `?fallback=0` on one
  apply, or `-rebuild-fallback=false`, answers 422 with the refusal instead.
- The SwiftUI redraw uses AttributeGraph internals, not API. When their layout doesn't match, the
  loader hands the hosting controllers their root view instead, and `report.redraw` says
  `"fallback"`.
- A rebuilt UIKit controller loses what lived only on its old view, such as a table's scroll
  position.
- One app per extension. A second liveswap on the same loupe needs its own `-name`, `-addr` and
  `-data-dir`.

## Not yet done

- The edit pill has run on one iOS simulator and one Android emulator, against loupe's
  `feat/agent-transactions` (`/api/transactions`); against an older loupe there is no pill.
- No pill on Android below API 29, where the runtime has no public way to find the activity's
  window.
- On a physical iPhone the pill comes through the run folder: liveswap writes `pill.json` through
  loupe's `/api/app-file`, so each change reaches the phone one write later (0.15 to 0.5 s), and a
  working pill's lease refresh is a write too. A loader from before this says `pill:false`, and
  loupe keeps drawing its own pill over it.
- The pill staying up through a hot swap has run on one physical iPhone (iOS 27.2.1) and one
  Android emulator (Pixel 7a, API 36), where both were recorded, and on one simulator (iPhone 18
  Pro), where only the `/apply` answers were checked. It hasn't run on a physical Android phone.
  A rebuild or bootstrap relaunches the app, so the pill goes with the old process and comes back
  in the new one; that path has run once on the iOS simulator and answered with `pillArea`, but
  nobody watched the pill through it.
- While the pill stays up, `changed` ignores pixels that move by 4 levels or less, so an edit that
  only shifts a colour that little reads as unchanged.
- On a Revyl simulator the pill hasn't been tried.
- The island emerge (iOS 26+) has run only on simulators: 17, 17 Pro, 17e, Air, 18 Pro and an
  iPad Pro 11-inch (M5). Its island table was measured on simulators, so a real island
  that differs, or Display Zoom, would show as a seam.
- The pill's haptics haven't been felt on an Android phone. Its Reduce Motion and
  animator-scale-0 paths haven't run on a device.
- `/begin`'s before-shot is kept until the next `/apply` on that target. After a long edit, the
  screen may have changed for another reason, so `changed` can be noisy; `beforeShot.ageMs` says
  how old the shot was.
- liveswap keeps a launch, and a pill, per target, but two devices at once have run only in
  tests. Two targets that run the same project share its builder and baseline: on iOS an apply to
  one can bootstrap a new baseline, and the next apply to the other then bootstraps again. An app
  whose loader sends no launch id or target is taken for the newest launch's app. Applies alternating
  between two different projects re-resolve the project each time, and on Android stop the other
  project's warm compiler. One apply runs at a time across all targets, and `POST /publish` goes
  to the newest launch's app.

- A relaunch drops the patches the old process had. On iOS the next apply carries them all again,
  since each patch is built against the baseline. On Android it does too when the builder has the
  classes that match the installed APK (see "[Android warm compiler](notes/android-warm-compiler.md)"). It doesn't have them when
  Gradle compiled into the classes directory after the install and before the first launch through
  loupe; then the notice's `warning` says so. "[Builder contract](reference.md#builder-contract)" says how to clear it.
- An app that loupe launched without liveswap (`-with none`, `"with": []`, or a launch outside
  loupe) still needs `attach.sh`, and again after
  each relaunch. The rebuild fallback can't relaunch such an app: with no launch recorded, a
  refused edit answers 409 `noLaunch`, and so does one on a target with no launch.
- The rebuild fallback has run on one simulator, one emulator, one Android phone (the Seeker
  above) and one Firebase Pixel 10, with incremental builds of the two test apps in "[Rebuild fallback](notes/rebuild-fallback.md)". A patch the Android app rejects (409 `needsRebuild`) doesn't
  fall back. The Android builder doesn't refuse a class's first initializer, such as a file's first
  top-level `val`, so that edit goes out as a patch and doesn't fall back either; what the app does
  with that patch hasn't been run.
- The Android warm compiler covers Kotlin sources under one module's `--src`. A Java source change
  there goes through Gradle. Its source check doesn't look outside `--src`, so an edit to another
  module doesn't send the apply to Gradle; multi-module projects haven't been tried.
- The warm compiler is replaced only when a settings or build script, `gradle.properties`,
  `local.properties` or `gradle/libs.versions.toml` changes (root and module). A change in
  `buildSrc` or a convention plugin leaves it compiling with the old arguments until it idles out.
- The Android runtime opens one connection per class file. Over the local socket a launch through
  loupe sets up (`adb reverse localabstract:liveswap`), downloading all 19 classes of a notice
  took 30 to 60 ms on an emulator and 113 ms on the Seeker over USB. Over `10.0.2.2`, which the `attach.sh` examples use, each connection took about
  500 ms in the [attach probe run](notes/android-attach.md); one connection for a notice's files would pay that once.
- The iOS toolchain holder and `-ignore_auto_link` have run with one app (the [porchlight](https://github.com/bmcreations/porchlight) sample app) on one
  simulator. An app with an older deployment target, whose objects ask for Swift's static
  compatibility libraries, hasn't been tried; if its patch fails to load, the auto-link retry
  should catch it. A missing weak symbol costs one extra build, and a strong one costs auto-link for
  the rest of the plan.
- On iOS, an `/apply` without `/begin` rarely gets `changed`: the simulator screenshot takes longer
  than a warm build, so the before-shot is late on almost every apply. `/begin` takes it first.
- On a physical iPhone, an app that was killed still reads as polling, because its reports file
  outlives it. An apply then waits for a report and ends in 504 `noReport`.

- The Revyl build links the loader, so launching it through loupe on a local simulator, where loupe
  also inserts one, would load two copies. The loader's guard against that hasn't run with two
  copies loaded.

The UIKit refresh has its own limits, at the end of [Refreshing UIKit screens](notes/uikit-refresh.md).
