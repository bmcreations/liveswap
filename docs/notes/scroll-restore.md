# Scroll position after a full invalidation

**A full invalidation can move a scrolled SwiftUI `ScrollView` by itself.** On a test dashboard with
17,138 pt of content, the first invalidation in a process made while the view was scrolled past a
point between 2,246 and 3,024 pt set its offset 349 pt back (1,042 px on screen), every time, even
after an earlier apply at the top. No content moved: SwiftUI set the offset during its own update. A
system dark-mode toggle with no liveswap in the process did the same on that screen, and later
invalidations held position to within 1 pt. So
before the refresh the loader notes the offset and content size of each idle scroll view inside a
hosting view, lays the windows out once the new bodies have run, and puts back any offset that moved
before the frame is committed. The report counts these as `scrollsRestored`. A scroll view being
dragged or still decelerating is left alone, and so is one owned by a UIKit controller, since
`UIKitRefresh` may rebuild it. A move equal to the change in content size is also left alone: that
is how a bottom-anchored list keeps its last row in view when a patch adds a row. A patch meant to
move a scroll view on the apply itself, such as a new initial `scrollPosition`, would be put back;
that case was not tried.

A scroll view that is off screen during the refresh, such as one on a tab that isn't selected, moves
later. On the same dashboard, with the chat tab showing during the apply, its offset was unchanged
after the refresh's layout, and SwiftUI moved it 348 pt when the dashboard tab was shown again. The
loader keeps the note for such a scroll view, counts it in `scrollsWaiting`, and puts it back after
the first layout that finds it in a window again; further applies while it is hidden keep the first
offset. Whether one frame at the moved offset reaches the screen before that was not checked.

**After seven or more hidden applies, SwiftUI's record of that offset was stale.** With 7, 15 or 30
applies made while the dashboard tab was hidden, the dashboard came back drawn where it was left, but
the accessibility frames of everything on it were 1,024 to 1,036 px (about 345 pt) lower, in two runs
at each count. UIKit's `contentOffset` was the noted one at every check for a second after the tab
was shown. A slow drag moved the content from where it was drawn, not from where the frames said,
and the frames were right from then on. So SwiftUI's own scroll position, which the accessibility
frames come from, stayed stale until a scroll event, and anything that finds an element by its frame
(a tap by element, VoiceOver, a UI test) hit the wrong place until the user scrolled. One hidden
apply didn't do this: SwiftUI moved the offset when the tab came back, and the loader's put-back was
the scroll event.

When a held scroll view is shown again already at its noted offset, the loader now moves it 1 pt
toward the inside of its range and straight back. With that, the frames matched what was drawn after
1, 7, 15 and 30 hidden applies, two runs each; after 30, a 150 px drag moved the frames and the drawn
rows by the same 120 px.

**Each full refresh of that dashboard moves its content up by under 1 px, hidden or not.** Against
where setup left it, the heading came back 3 px higher after one hidden apply, 9 after seven, 15
after fifteen and 21 after thirty. Thirty applies with the dashboard on screen moved it 24 px, 150 s
on the chat tab with no applies moved it 0 px, and 14 dark/light switches with no applies moved it
18 px. At seven applies the content height went from 16,996 to 16,993 pt with the offset unchanged:
the content above the visible rows got shorter. The loader leaves this alone, since a system
appearance change does the same.
