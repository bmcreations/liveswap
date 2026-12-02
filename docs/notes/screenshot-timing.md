# When the screenshot is taken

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
