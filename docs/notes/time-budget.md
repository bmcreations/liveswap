# Where the time went

Every `/apply` past the `target` and `busy` checks, failed or not, appends one row to
`applies.jsonl` in `-data-dir`: `status`, `code`, `seq`, the [stages above](../reference.md#response-fields), `settle`, `changed`,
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
