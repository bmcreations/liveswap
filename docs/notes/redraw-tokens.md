# SwiftUI redraw

**On iOS a patched view redraws only if something tells SwiftUI to evaluate it again.** The first
iOS apply returned 200, `stable: true`, with the old screen: handing the hosting controllers their
root view again skips views whose stored properties compare equal, and that screen has none.
Bumping the root's identity fixed that and reset every `@State`, navigation path and scroll position
below the root on each apply, so it was dropped. A per-view opt-in (an `@ObservedObject` inside a
`DynamicProperty`, InjectionIII's shape) worked and put an annotation on every view a patch might
touch, so that was dropped too.

The app now marks every value in each hosting view's AttributeGraph out of date, with
`AGGraphInvalidateAllValues`, so every `body` runs again in place and no view declares anything.
None of it is API. The graph is reached through `Mirror` as `_UIHostingView._base.viewGraph.viewGraph`
and then by scanning that object's first words for a CF object whose type ID is `AGGraphGetTypeID()`,
because `Mirror` does not show the field; that layout is iOS 27.0's and may move with any SDK.
`_base` is looked up through the superclass mirrors as well: a `NavigationStack`'s root is hosted in
a subclass of `_UIHostingView`, whose own mirror lacks the field. Without that, a test app with a
`NavigationStack` inside a `TabView` reported `"fallback"` on every apply although its other hosting
views shared the same graph, so the edit showed anyway. When a step misses, the app hands the hosting
controllers their root view as before, logs the controller's class, and its report says
`redraw: "fallback"` instead of `"graph"`, which `/apply` returns under `report`.

On the [production app](screenshot-timing.md) in the simulator, with the annotation inert, a zero-input body patch to that
screen read
`changed: true` (`settleMs` 1907); the same patch without the graph call left the old screen. A
row patch on the chat list kept its scroll offset, and one applied inside an open chat kept the
pushed screen, the composer's typed draft and the raised keyboard. Invalidating everything costs
time: `settleMs` was 1.9s against 0.95s for the opt-in on the same screen, and a heavier screen
will cost more.

On a 3,084-line test dashboard the refresh took about 110 ms per apply. Most of that is SwiftUI
recomputing every attribute and drawing the text again, not the bodies: in a Time Profiler capture of
five applies, the app's body code was 4% of the refresh's main-thread samples and layout and
rendering under `_UIHostingView` 76%. Finding the changed views' body attributes from outside the
graph didn't work. `AGSubgraphApply` visits only attributes with subgraph flags, and body attributes
have none. `AGGraphDescription` does list them, under types such as
`DynamicBody<ViewBodyAccessor<ActivityRowView>, MainThreadFlags>`, but describing that dashboard's
60,181-node graph took 88 to 704 ms per call on a busy machine, more than the whole refresh. And
calling `AGGraphInvalidateValue` with the node ids that description gives didn't run those bodies
again: none of six edits showed. So the patch now carries the dependency instead (next section).

## Redrawing only the edited views

**When a patch changes only what a view's `body` shows, only that view's bodies run again.** While
the app's last baseline report said `tokens: true`, which a loader with `liveswap_token_read` sends,
the builder runs the thunk with `--tokens`. A type qualifies when every member the patch replaces is
its `body` or a `private` function or computed property that only that `body` reaches: a name used
anywhere else in the file, including an initializer, which runs in the parent's `body`, rules the
member out. For each such type the thunk emits the replacement `body`, even when only a helper
changed, with `let _ = liveswap_token_read("<Module>.<Type>")` as its first line, and lists the type
in the notice's `tokens`. That call reads an Observation-tracked value kept per type, so every
instance's `body` now depends on it. The read is left out of the type's digest.

The loader takes the token path when every type whose code changed is in `tokens` and its views have
read their token. It changes those types' tokens, lays the windows out, and SwiftUI runs only the
bodies that read them; the scroll-view hold and the commit are the same as for a full refresh, and
the report says `redraw: "token"`. Everything else takes the full refresh, and `fullBecause` says
why:

| `fullBecause` | When |
|---|---|
| `<Type> has not read its token yet` | The type's first patch in this process: the `body` running is the one from before the read was added. A full refresh that reaches every hosting view (`graph`) makes it read it. |
| `<Type> has no token` | A type that isn't a view, a view whose patch changes a member other than its own `body`-only code (an `init`, a shared helper, a stored property), a `ViewModifier`, a UIKit controller |
| `code outside a type changed` | A free function or a global changed |
| `no type's code changed` | The patch changes nothing the notice can name |
| `the notice has no tokens`, `the notice names no types` | A builder without `--tokens`, or an older notice |

`tokenReads` counts the token reads made during the layout (`layout`) and during the commit
(`flush`); a `tokenReads` event sent 0.5 s later counts any read after that (`late`). On the
dashboard every token apply's reads came during the layout and none later, and with the edited views
on screen the count matched the full refresh's: 25 `ActivityRowView` rows, 132 `InventoryCell`s.

On that dashboard in an iPhone 18 Pro simulator (iOS 27.0), each edit was applied one to three
times to warm up, then five times, each starting at a 1-minute load under 4. Medians, against the
same loader and builder without tokens:

| Edit | Full refresh | Token path | Shown |
|---|---|---|---|
| A string in `ActivityRowView`, its own file (25 rows) | 110 ms | 12 ms | 5/5 |
| A grid cell's border color, `InventoryCell` (132 cells) | 104 ms | 11 ms | 5/5, by border pixel |
| The same edit with the grid scrolled off screen | 105 ms | 9 ms | 5/5 after scrolling back |
| A string in a `private` section builder of `DashboardScreen` | 109 ms | 19 ms | 5/5 |
| Adding and removing a `Text` with modifiers in that builder | 121 ms | 65 ms | 5/5 |
| A string on a small screen, with the dashboard loaded in another tab | 70 ms | 3 ms | 5/5 |

The time from the apply call to the report moved by up to 95 ms between two runs whose builders
were identical, so the refresh is the reliable comparison. The section-builder edits compile slower
with tokens, 509 against 477 ms and 526 against 436 ms, because the patch also carries
`DashboardScreen`'s `body`; for the `Text` edit that costs more than the 56 ms the refresh saves.
Each type's first apply in a process still takes the full refresh, 174 to 203 ms on this dashboard.

Each kept the dashboard's scroll position to within 3 px per apply and its `@State` (a pinned count,
a flagged row), and on a smaller chat screen token applies kept the composer's typed draft. Edits to
a `Format` helper enum and to a `ViewModifier`'s `body` took the full refresh (`has no token`) and
showed; so did a patch that changed a tokened view and one of them together.

The cost is in the patch, not the app. The app binary is the same with or without tokens; the loader
is 26 KB larger. The thunk takes the same 45 ms with `--tokens`. A patch that changes only a helper
now carries its type's `body` too: the section-builder patch went from 244 to 289 lines of source.
