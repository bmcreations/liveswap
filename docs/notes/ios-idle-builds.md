# Keeping idle iOS builds fast

A simulator build replays the two jobs the driver planned once, saved under
`.build/liveswap/plan-<sdk>`: `swift-frontend`, then `clang` to link. On an iPhone 18 Pro simulator
with the [porchlight](https://github.com/bmcreations/porchlight) sample app, a build made within 10 s of the previous one took about 255 ms: 8 ms in
`liveswap-thunk`, 101 ms compiling, 131 ms linking, 13 ms signing. After 20 s or more with no build it took
730–800 ms, the same from 20 s to 160 s. The compile then took about 470 ms of wall time for 190 ms
of CPU, with about 6,400 page faults and no disk reads: `swift-frontend` mapping its own files back
in after something in macOS dropped them. What drops them isn't known.

Two changes take that time back:

- **The extension keeps the toolchain mapped.** A build that makes a plan saves, in
  `toolchain.json` beside it, the files a replay loads: each job's tool and `ld`, their `@rpath`
  libraries, and every file in the plan's module map. For the porchlight sample app that is 175 files, 460 MB. The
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
  The porchlight sample app built with `import GameKit` and no use of it has no GameKit load command, and a patch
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
  rare: a symbol from an API newer than the deployment target is weak, and in the porchlight sample app the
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
