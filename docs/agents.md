# Using liveswap from an agent

This page is for an agent that edits an app's source and wants to see the result on a device.
It assumes liveswap is installed (`loupe ext add liveswap`) and the app was launched through loupe,
which loads liveswap into it by default.

## The call

After each edit, one call:

```
POST http://127.0.0.1:18492/apply?target=<loupe target id>&project=<absolute app directory>
Authorization: Bearer <loupe token>
X-Loupe-Agent: <your agent name>
X-Loupe-Session: <your session id>
```

- `target` is the id you claimed in loupe: `sim:<udid>` or the emulator's serial.
- `project` is the app's directory, absolute. The repo root works; liveswap finds the Gradle module
  or Xcode scheme that builds the launched app. `loupe ext call` sends your working directory as
  `X-Loupe-Cwd` instead, and an explicit `project` wins over it.
- The token is in `~/Library/Caches/loupe/token`. Through loupe's proxy (`/api/ext/liveswap/apply`)
  loupe authenticates for you.
- Send the same `X-Loupe-Agent` and `X-Loupe-Session` you use for loupe. A rebuild or bootstrap
  relaunches the app through loupe under those headers; without them your own claim refuses it.

One apply runs at a time. Wait for the answer before the next edit's apply.

Before you start editing, you can call `POST /begin?target=<id>` with the same token and headers.
The app then shows "Claude is making changes…" at the top of the screen while you edit, and the
next apply turns it into a check. `/begin` also takes the before-shot then, so `changed` compares
against the screen from before your edit. If you call `/begin` and then don't apply, the pill
stays up for loupe's lease, 90 s by default. See
[`POST /begin`](reference.md#post-begintargetloupe-target-id).

Each target keeps its own launch, so you can apply to apps on two devices in turn; one apply still
runs at a time across them. `GET /status?target=<id>` (no token) answers whether a target has a
launch with liveswap (`attached`) and whether its app draws the pill (`pill`); see
[`GET /status`](reference.md#get-statustargetloupe-target-id).

## Reading the answer

A 200 means the change is on screen. It carries:

| Field | Use it for |
| --- | --- |
| `ui` | The UI tree after the change. Check your edit here before taking a screenshot |
| `screenshot.url` | The screen after the change, when you need to judge how it looks |
| `fallback` | Absent for a hot swap. `"rebuild"` or `"bootstrap"` means the app relaunched: navigation and in-memory state started over, so navigate back before checking |
| `project` | What liveswap detected. Check it when the wrong module or scheme was built |
| `build.warning` | Something the next apply may get wrong; read it |

The first apply on iOS is a bootstrap: liveswap rebuilds and relaunches the app with its Swift
flags. On a fresh Mac it also builds its Swift tooling, about 2 minutes. Use a client timeout of
at least 5 minutes for the first apply.

## When it isn't 200

Every error has `code` and `error`; `error` says what to fix.

| `code` | What to do |
| --- | --- |
| `buildFailed` | Your edit doesn't compile. Fix it from `output` and apply again |
| `noProject`, `badProject` | Pass `project` as an absolute directory |
| `ambiguousProject` | Pass one of `candidates` as `project` |
| `noAppModule`, `noXcodeProject`, `noAppTarget`, `unsupportedProduct` | `project` doesn't build the launched app. Point it at the right directory, or check the app you launched |
| `noJdk`, `noAndroidSdk`, `noXcodegen`, `xcodegenFailed`, `xcodebuildFailed` | The machine is missing a tool, or the app's build is broken. Tell the user what `error` says; don't retry |
| `noLaunch` | Launch the app through loupe on this `target` once, then apply again. `launchedOn` lists the targets that have a launch |
| `appNotPolling` | The app isn't running liveswap's loader or agent. Relaunch it through loupe without `-with none` |
| `busy` | Another apply is running. Wait for it |
| `needsUpload` | Revyl iOS: the app needs a new build installed, which liveswap can't do. Tell the user what `error` says |
| `needsRebuild` | The app rejected the patch. Rebuild and reinstall it, then apply again |
| `launchFailed` with `claimedBy` | You didn't send `X-Loupe-Agent`/`X-Loupe-Session`, or someone else holds the device |
| `rebuildFailed`, `bootstrapFailed`, `thunkFailed` | The full build failed; `output` has the log. The app is unchanged |
| `noReport`, `noStartReport`, `loupeError` | The device or loupe didn't answer in time. Apply once more; if it repeats, tell the user |
| `unauthorized` | Read the token again from `~/Library/Caches/loupe/token` |

[reference.md](reference.md#post-applytargetloupe-target-id) has every status and field.

## What can't be hot-swapped

Changes to stored properties, types, signatures and initializers (iOS), or class initializers such
as a top-level `val` (Android), rebuild instead. That still works, it just relaunches the app and
takes a few seconds. [limits.md](limits.md) has the full list.
