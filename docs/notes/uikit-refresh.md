# Refreshing UIKit screens

**On iOS a UIKit screen shows a patch only once its views are built or drawn again.** A replaced
method runs the next time UIKit calls it, but a screen keeps what `loadView` and `viewDidLoad` built
with the old code. The loader used to call only `setNeedsLayout` on each controller's root view, so
a patch showed right away only for code that runs in that layout. An edit to `viewDidLoad`, to a
subview's `layoutSubviews` or `draw(_:)`, or to visible table cells answered 200 and left the old
screen until the user navigated, rotated or scrolled.

The loader now also refreshes UIKit objects whose class, or a superclass, is a type whose code
this apply changed. The patch holds every edit since the baseline build, so the notice's `types`
names every type edited since then. The loader keeps the notice's `digests` from the last patch
this process loaded, set only once `dlopen` succeeds, and refreshes the types whose digest differs
from that one: a type edited in this apply, a type put back to its baseline (it has no digest now),
and, in a process that hasn't loaded a patch yet, every edited type. The base is what the process
loaded, not what the builder last built, so a patch that never loaded, such as the refused first
attempt of an auto-link retry or one sent while the app wasn't running, doesn't count. A notice
without `digests`, from an older builder, refreshes all its `types`. A view controller is handled
by where its view is:

| The controller's view | What the loader does | Report list |
|---|---|---|
| In a window | Builds it again in place through `loadView` and `viewDidLoad`. The new view takes the old one's index among its siblings, or among a stack view's arranged subviews, its frame and the app's constraints that pinned it, and the controller disappears and appears around the swap | `rebuilt` |
| In a container that is off screen, such as a hidden tab | The same swap with no appearance calls | `rebuiltOffscreen` |
| Out of the view tree, such as lower in a navigation stack | Drops it; it loads with the new code when it shows | `unloaded` |
| Mid push, pop or presentation | One of the above, once the transition ends | `deferred` |
| Not loaded | Nothing; it loads with the new code | |

A controller that answers `@objc func injected()` gets that call instead of the rebuild
(`injected`), as in Swapify, whose `Agent/UIKitRefresh.m` (MIT, `5022a07e`) the rebuild is
translated from, and so does a view of a patched class that answers it. Navigation, tab, split,
page and hosting controllers are never rebuilt; one whose class is refreshed is listed in
`skipped`, so a 200 that rebuilt nothing says why. A child of a rebuilt controller is left out
because its parent's `viewDidLoad` adds it again; a child of a controller that got `injected()`
is refreshed on its own. A view of a patched class lays out and draws again (`redrawn`), and a
table or collection view whose data source or delegate is patched reloads (`reloaded`). `uikit`
holds `types`, the types whose digest differs from the loaded one; `unchanged`, the notice's other
types; and each non-empty list. What a deferred controller got is only in the app's log. A notice
without `types`, from an older builder, leaves UIKit as before.

A class matches when its runtime name, without private contexts and generic arguments, equals a
name in `types`. `String(reflecting:)` names a private class
`Sample.(unknown context at $…).StripeView`, which matches `Sample.StripeView`, and a nested
one `Sample.Modal.SheetViewController`. Only classes whose mangled name holds the app module, or
whose code is in the app bundle, are named at all.

On an iOS 27.2 simulator, a UIKit probe app took one apply per row, each from a fresh launch with
the source back at the baseline. Its main controller and the pushed screen's base class aren't
`final`. The report column is the `/apply` status and the `uikit` lists. Each of the pass's 47
applies, in this table and the delta and `injected()` cases below, was checked against the lists
and screen labels it should give, and all passed.

| Edit | Report | Screen |
|---|---|---|
| A helper called from `viewWillLayoutSubviews` | 200; the controller `rebuilt` | Shown |
| The `viewWillLayoutSubviews` body | 200; `rebuilt` | Shown |
| `viewDidLoad` | 200; `rebuilt` | Shown, its child controller added once; the old view disappeared before the new `viewDidLoad` ran |
| An `@objc` button action | 200; `rebuilt` | The next tap ran it; the label `viewDidLoad` sets went back to its first text |
| A subview's `layoutSubviews` | 200; the view `redrawn`, the controller not rebuilt | Shown |
| A subview's `draw(_:)` | 200; `redrawn` | Shown |
| A private class's `draw(_:)` | 200; `redrawn` | Shown |
| `cellForRowAt`, scrolled to row 10 | 200; `rebuilt` and `reloaded` | Shown, scrolled back to the top |
| A SwiftUI `Text` | 200; `types` names only the SwiftUI view | Shown |
| A new override | 422 | Unchanged |

With a second screen pushed, a patch to `viewDidLoad` of the controller under it `unloaded` that
view: the pushed screen stayed, and going back showed the edit. Patching the pushed screen's base
class rebuilt it through the subclass; it stayed pushed and kept the text typed into its field, a
stored property. A presented sheet stayed up whether the sheet's controller, `rebuilt` with the
edit, or the presenter was patched. A loaded tab that was hidden was `rebuiltOffscreen` and showed
the edit when opened; a tab never opened stayed unloaded and showed it on first open. Three applies
in a row to one `viewDidLoad` showed each edit, with one child controller each time. Patching only
a child controller rebuilt it alone, without its parent's `viewDidLoad` running again. A patch to
only a free function, a struct's method or an extension of `UIView` refreshed nothing.

The delta cases ran on a controller A that builds a text field and a scroll view in `viewDidLoad`,
with a child controller B in a stack view. In the rows that say A kept its text, text was typed
into A before the apply; in those that say it kept its offset, A was scrolled too.

| Applies | Report of the last | Screen |
|---|---|---|
| Edit A, then B with A still edited | 200; B `rebuilt`, A `unchanged` | A kept its text and scroll offset |
| Edit A, then only SwiftUI | 200; `types` the SwiftUI view, A `unchanged` | Nothing rebuilt; A kept its text and offset |
| Edit A, then B plus a new override (422), then B alone | 200; B `rebuilt`, A `unchanged` | B's edit shown; A kept its text |
| Edit A with no app running (504 `noReport`), relaunch, edit B | 200; `types` A and B, A `rebuilt` | Both edits shown; A's `viewDidLoad` built B again |
| Edit A with the app stopped until the apply timed out (504), resume, edit B | 200; B `rebuilt`, A `unchanged` | A showed its edit once resumed, and kept its text through B's apply |
| Edit A, then B using GameKit's `GKErrorDomain`, which the app doesn't link | 200 through `autolinkRetry`; B `rebuilt`, A `unchanged` | Same as without the retry |
| Edit A, relaunch, then only SwiftUI | 200; `types` the SwiftUI view and A, A `rebuilt` | A's baseline until that apply, then its edit |
| Edit A, then put A back to its baseline text | 200; A `rebuilt` | A's baseline, its field empty again |
| Edit A, then add three lines above A in its file | 200; `types` empty, A `unchanged` | A kept its text and offset |

Before each apply the scroll had settled: two reads of A's offset half a second apart agreed. Where
A kept its offset, the read after the apply gave the same value.

The probe's `injected()` controller and view answer it in the baseline, since a patch can't add an
`@objc` method. An edit to the controller listed it in `injected`: the label showed the edit,
`viewDidLoad` didn't run again, and text typed into a field it builds in `viewDidLoad` stayed. An
edit to the view listed it in `injected` and `redrawn`. Editing the controller and its child
controller in one apply called `injected()` on the controller and rebuilt the child in its place in
the controller's stack view. Patching only the app's tab bar controller subclass, or its
`UIHostingController` subclass, answered 200 with the class in `skipped` and nothing rebuilt.
`refreshMs` ran from 2.7 to 61 ms over the pass, with other builds running on the Mac, so it isn't
a measurement.

A rebuild keeps the controller object, so its stored properties, its place in the stack and a
presented screen stay. It loses what lives on the old view: the table's scroll position went back
to the top, and a field built in `viewDidLoad` came back empty. Text typed into a field survives a
rebuild only when the controller stores the field.

Limits:

- A relaunched app runs the baseline code until its next apply, which then refreshes every type the
  patch edits. The loader starts from `/seq` and doesn't load the last patch at launch.
- A loaded controller the loader can't reach at apply time, such as one the app holds outside every
  window, keeps its old view, and later applies leave it alone unless its type changes again.
- A view of a patched class is redrawn, not built again, so an edit to its `init`, or to code its
  owner runs only when building it, shows when the owner's view next loads.
- A free function or a struct's method refreshes nothing; it shows when its caller next runs.
- An extension of a system class is named `Sample.UIView`, which matches no class, and a class
  outside the app bundle is never matched, so no edit rebuilds UIKit's own controllers.
- A rebuild removes every child controller whose view is under the old view, and only the new
  `viewDidLoad` adds children back. A child added anywhere else, such as in `init` or on demand by a
  custom container, is gone after the rebuild, so the screen loses content instead of keeping old
  content.
- An app subclass of a navigation, tab, split, page or hosting controller isn't refreshed; the
  report names it in `skipped`, and its edit shows when that code next runs.
- `deferred` hasn't been run with this loader, and a controller shown through
  `UIViewControllerRepresentable` hasn't been run on a device.
