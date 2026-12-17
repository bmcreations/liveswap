package dev.bmcreations.liveswap;

import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.Path;
import android.graphics.PathMeasure;
import android.graphics.RectF;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.text.TextUtils;
import android.util.Log;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.HapticFeedbackConstants;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowInsets;
import android.view.WindowManager;
import android.view.animation.AccelerateDecelerateInterpolator;
import android.view.animation.AccelerateInterpolator;
import android.view.animation.DecelerateInterpolator;
import android.view.animation.LinearInterpolator;
import android.view.animation.OvershootInterpolator;
import android.view.animation.PathInterpolator;
import android.view.inspector.WindowInspector;
import android.animation.Keyframe;
import android.animation.ObjectAnimator;
import android.animation.PropertyValuesHolder;
import android.animation.TimeInterpolator;
import android.animation.ValueAnimator;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.TextView;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

/**
 * Draws the edit pill over the app: "Claude is making changes…" beside a ring spinner while an
 * agent edits, a green check and "Updated in 0.3 s" when the change lands, a red "!" and "Edit
 * failed" when it doesn't.
 *
 * The pill is a view on the focused activity's decor view, above the content. It is not clickable,
 * so a touch on it goes on to the app under it, and it hides itself and its children from
 * accessibility and marks them not visible to the user, so loupe's UI tree and TalkBack see the
 * app alone. The app needs no change.
 * It needs API 29 (WindowInspector, frame commit callbacks); below that there is no pill.
 */
final class PillView implements Pill.Shower {
    private static final String TAG = "liveswap";
    /** How long a hide waits for the frame without the pill. */
    private static final long HIDE_CAP_MS = 1000;

    // The pill's look, all in one place so a later design replaces it in one edit: the Lens design,
    // the same dark capsule over light and dark apps.
    private static final int FILL = 0xFF24231F;
    /** The capsule's outline: the agent's cursor colour while working (this when liveswap sends none), then the status colour. */
    private static final int STROKE_WORKING = 0xFF33312B, STROKE_DONE = 0xFF30D158, STROKE_ERROR = 0xFFFF453A;
    private static final int STROKE_PX = 1;
    private static final int TEXT = 0xFFF2F0EB;
    private static final float TEXT_SP = 15;
    private static final int TEXT_WEIGHT = 600;
    /** A soft shadow under the capsule. Android draws it from the elevation. */
    private static final float ELEVATION_DP = 2;
    private static final int SHADOW = Color.argb(64, 0, 0, 0);
    private static final int RING_TRACK = 0xFF33312B, RING_ARC = 0xFF0A84FF;
    /** How much of the ring the arc covers. */
    private static final float RING_ARC_FRACTION = 0.28f;
    private static final float RING_DP = 2;
    private static final long RING_TURN_MS = 800;
    private static final int SUCCESS = 0xFF30D158, FAILURE = 0xFFFF453A;
    /** The check's and the "!"'s stroke. */
    private static final int MARK = Color.WHITE;
    private static final float MARK_DP = 2;
    private static final float ICON_DP = 16;
    private static final float PAD_X_DP = 14, PAD_Y_DP = 8;
    /** Between the icon and the text. */
    private static final float GAP_DP = 8;
    /** Below the status bar or the cutout. */
    private static final float TOP_DP = 6;
    /** The pill never comes closer than this to the window's sides. */
    private static final float MARGIN_DP = 16;

    // The pill's motion, all in one place too. With animations off (animator duration scale 0),
    // every change snaps and the ring stands still.
    /**
     * Coming in, a small dark dot springs up where the pill's middle will be, opens sideways into the
     * capsule, and the icon and text fade in as it finishes opening. The dot is the capsule at its
     * own height, scaled down, so the corner radius keeps it round.
     */
    private static final long DOT_MS = 220;
    private static final float DOT_SCALE = 0.4f;
    /** After the dot appears: when the capsule starts opening (the width change below), and when the content fades in. */
    private static final long OPEN_DELAY_MS = 120, REVEAL_DELAY_MS = 320;
    /**
     * Going runs it backwards: the content fades out, the capsule closes to the dot, then the dot
     * shrinks and fades away. Each delay counts from the start.
     */
    private static final long CLOSE_DELAY_MS = 60, CLOSE_MS = 220, VANISH_DELAY_MS = 240, VANISH_MS = 140;
    /** The width change between states and the opening; the dot uses the same spring curve. */
    private static final long MORPH_MS = 320;
    private static final TimeInterpolator SPRING = new PathInterpolator(0.34f, 1.3f, 0.64f, 1f);
    /**
     * The old text fades out and up, then after a gap the new one fades in from below. One label,
     * so the two never show at once.
     */
    private static final long TEXT_OUT_MS = 90, TEXT_GAP_MS = 60, TEXT_IN_MS = 140;
    private static final float TEXT_Y_DP = 3;
    /** The new icon springs in with the new text, overshooting by about 8%. */
    private static final long ICON_SWAP_MS = 180;
    private static final float ICON_FROM = 0.6f, ICON_TENSION = 1.5f;
    /** The check draws on, then the capsule pops. */
    private static final long CHECK_DRAW_MS = 200;
    private static final long POP_MS = 240;
    private static final float POP_SCALE = 1.06f;
    /** An error nudges the capsule up twice, with the new icon. */
    private static final long NUDGE_MS = 260;
    private static final float[] NUDGE_Y_DP = {0, -3, 0, -1.5f, 0};
    /** How long a done or an error pill stays before it goes on its own, however long liveswap allows. */
    private static final long DWELL_DONE_MS = 1500, DWELL_FAILED_MS = 3000;
    /** At most one haptic this often. */
    private static final long HAPTIC_GAP_MS = 1000;
    /** Room past the capsule in area(), for its shadow and spring overshoot. */
    private static final float AREA_SLACK_DP = 12;

    private final Handler main = new Handler(Looper.getMainLooper());
    private LinearLayout pill;
    private GradientDrawable background;
    private Ring ring;
    final Pill.Spinner spinner = new Pill.Spinner() {
        @Override void spin(boolean on) { ring.spin(on); }
    };
    private Badge badge;
    private TextView label;
    private int stroke;
    /** Holds the ring and the badge, so the icon fades with the text. */
    private FrameLayout box;
    private ValueAnimator morph, strokeFade, reveal;
    private ObjectAnimator emphasis;
    /** Bumped by every show, so a timer from an earlier pill leaves a later one alone. */
    private int generation;
    /**
     * Bumped by every state change and by a hide, so the second half of an earlier change (the new
     * text and icon) leaves a later one alone.
     */
    private int changes;
    /** What the pill shows or is changing to; null while it is hidden or going. */
    private String shownState, shownLine;
    private long lastHaptic = Long.MIN_VALUE / 2;
    /** The capsule's width once its entrance or change is over. */
    private int targetWidth;
    /** What area() answers: set on the main thread, read on the poll thread. */
    private volatile int[][] area;

    /** From the poll thread. A hide blocks until a frame without the pill is drawn. */
    @Override
    public void show(final Pill p) {
        if (Build.VERSION.SDK_INT < 29) return;
        final CountDownLatch done = new CountDownLatch(1);
        main.post(new Runnable() {
            @Override
            public void run() {
                try {
                    if (p == null) hide(done);
                    else {
                        draw(p);
                        done.countDown();
                    }
                } catch (RuntimeException e) {
                    Log.w(TAG, "pill: " + e);
                    done.countDown();
                }
            }
        });
        try {
            done.await(HIDE_CAP_MS, TimeUnit.MILLISECONDS);
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    private void hide(final CountDownLatch done) {
        generation++;
        changes++;
        shownState = null;
        shownLine = null;
        area = null;
        if (pill == null || pill.getParent() == null) {
            done.countDown();
            return;
        }
        View root = ((View) pill.getParent());
        settle();
        ((ViewGroup) root).removeView(pill);
        // A commit callback fires only for a frame that is drawn, so ask for one.
        root.getViewTreeObserver().registerFrameCommitCallback(new Runnable() {
            @Override
            public void run() {
                done.countDown();
            }
        });
        root.invalidate();
    }

    private void draw(Pill p) {
        final int shown = ++generation;
        FrameLayout decor = decor();
        if (decor == null) return;
        if (pill == null) make(decor.getContext());
        boolean still = !ValueAnimator.areAnimatorsEnabled();
        String line = p.line();
        String from = pill.getParent() == decor ? shownState : null;
        boolean changed = from == null || !from.equals(p.state) || !line.equals(shownLine);
        shownState = p.state;
        shownLine = line;
        if (from == null) appear(decor, p, line, still);
        else if (changed) change(p, line, still);
        area = measureArea(decor);
        if (!p.state.equals(from) && !p.state.equals("working")) buzz(p.state.equals("done"));
        boolean working = p.state.equals("working"), ok = p.state.equals("done");
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                if (shown == generation && shownState != null) disappear(shown);
            }
        }, working ? p.ttlMs : Math.min(p.ttlMs, ok ? DWELL_DONE_MS : DWELL_FAILED_MS));
    }

    private void appear(FrameLayout decor, Pill p, String line, boolean still) {
        changes++;
        settle();
        if (pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
        Context c = decor.getContext();
        setStroke(p, false);
        setContent(decor, p, line, still);
        int full = width(decor, line);
        targetWidth = full;
        FrameLayout.LayoutParams lp = new FrameLayout.LayoutParams(
                full, ViewGroup.LayoutParams.WRAP_CONTENT, Gravity.TOP | Gravity.CENTER_HORIZONTAL);
        lp.topMargin = top(decor) + dp(c, TOP_DP);
        if (still) {
            decor.addView(pill, lp);
            return;
        }
        pill.measure(View.MeasureSpec.makeMeasureSpec(full, View.MeasureSpec.EXACTLY),
                View.MeasureSpec.makeMeasureSpec(0, View.MeasureSpec.UNSPECIFIED));
        lp.width = pill.getMeasuredHeight();
        decor.addView(pill, lp);
        box.setAlpha(0f);
        label.setAlpha(0f);
        pill.setAlpha(0f);
        pill.setScaleX(DOT_SCALE);
        pill.setScaleY(DOT_SCALE);
        pill.animate().alpha(1f).scaleX(1f).scaleY(1f)
                .setStartDelay(0).setDuration(DOT_MS).setInterpolator(SPRING).start();
        resize(lp, full, OPEN_DELAY_MS, MORPH_MS, SPRING);
        fadeContent(1f, REVEAL_DELAY_MS, TEXT_IN_MS);
        // An older liveswap takes the working pill down for a patch, so the check often arrives this way.
        land(p, REVEAL_DELAY_MS, OPEN_DELAY_MS + MORPH_MS);
    }

    private void disappear(final int shown) {
        spinner.working(false);
        shownState = null;
        shownLine = null;
        area = null;
        // So the second half of a change, or a pop, doesn't play on a going pill.
        changes++;
        final Runnable gone = new Runnable() {
            @Override
            public void run() {
                if (shown == generation && pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
            }
        };
        if (!ValueAnimator.areAnimatorsEnabled()) {
            gone.run();
            return;
        }
        if (emphasis != null) emphasis.cancel();
        fadeContent(0f, 0, TEXT_OUT_MS);
        resize((FrameLayout.LayoutParams) pill.getLayoutParams(), pill.getHeight(), CLOSE_DELAY_MS, CLOSE_MS,
                new AccelerateDecelerateInterpolator());
        pill.animate().alpha(0f).scaleX(DOT_SCALE).scaleY(DOT_SCALE)
                .setStartDelay(VANISH_DELAY_MS).setDuration(VANISH_MS).setInterpolator(new AccelerateInterpolator())
                .withEndAction(gone).start();
    }

    /** Moves the capsule's width to {@code to} over {@code ms}, starting {@code delay} ms from now. */
    private void resize(final FrameLayout.LayoutParams lp, int to, long delay, long ms, TimeInterpolator curve) {
        if (morph != null) morph.cancel();
        morph = ValueAnimator.ofInt(lp.width > 0 ? lp.width : pill.getWidth(), to);
        morph.setStartDelay(delay);
        morph.setDuration(ms);
        morph.setInterpolator(curve);
        morph.addUpdateListener(new ValueAnimator.AnimatorUpdateListener() {
            @Override
            public void onAnimationUpdate(ValueAnimator a) {
                lp.width = (Integer) a.getAnimatedValue();
                pill.setLayoutParams(lp);
            }
        });
        morph.start();
    }

    /** Fades the icon and the text together to {@code to}, starting {@code delay} ms from now. */
    private void fadeContent(float to, long delay, long ms) {
        if (reveal != null) reveal.cancel();
        reveal = ValueAnimator.ofFloat(box.getAlpha(), to);
        reveal.setStartDelay(delay);
        reveal.setDuration(ms);
        reveal.setInterpolator(to > 0 ? new DecelerateInterpolator() : new AccelerateInterpolator());
        reveal.addUpdateListener(new ValueAnimator.AnimatorUpdateListener() {
            @Override
            public void onAnimationUpdate(ValueAnimator a) {
                float alpha = (Float) a.getAnimatedValue();
                box.setAlpha(alpha);
                label.setAlpha(alpha);
            }
        });
        reveal.start();
    }

    /**
     * Changes a showing pill in place: the width moves to the new content's while the old text goes,
     * then the new text and icon come in, then a done pill pops or an error nudges.
     */
    private void change(final Pill p, final String line, boolean still) {
        final int change = ++changes;
        final FrameLayout decor = (FrameLayout) pill.getParent();
        final FrameLayout.LayoutParams lp = (FrameLayout.LayoutParams) pill.getLayoutParams();
        int to = width(decor, line);
        targetWidth = to;
        if (morph != null) morph.cancel();
        // A change during the entrance takes over from the content's fade-in.
        if (reveal != null) reveal.cancel();
        if (still) {
            box.setAlpha(1f);
            setStroke(p, false);
            setContent(decor, p, line, true);
            lp.width = to;
            pill.setLayoutParams(lp);
            return;
        }
        setStroke(p, true);
        resize(lp, to, 0, MORPH_MS, SPRING);
        final Context c = pill.getContext();
        label.animate().alpha(0f).translationY(-dp(c, TEXT_Y_DP))
                .setDuration(TEXT_OUT_MS).setInterpolator(new AccelerateInterpolator()).start();
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                if (change != changes) return;
                boolean working = p.state.equals("working"), ok = p.state.equals("done");
                boolean iconChanged = working != (ring.getVisibility() == View.VISIBLE) || (!working && badge.ok != ok);
                setContent(decor, p, line, false);
                label.setAlpha(0f);
                label.setTranslationY(dp(c, TEXT_Y_DP));
                label.animate().alpha(1f).translationY(0f)
                        .setDuration(TEXT_IN_MS).setInterpolator(new DecelerateInterpolator()).start();
                // Shown already, unless the change came during the entrance.
                box.animate().alpha(1f).setDuration(TEXT_IN_MS).setInterpolator(new DecelerateInterpolator()).start();
                if (!iconChanged) return;
                View icon = working ? ring : badge;
                icon.setScaleX(ICON_FROM);
                icon.setScaleY(ICON_FROM);
                icon.animate().scaleX(1f).scaleY(1f)
                        .setDuration(ICON_SWAP_MS).setInterpolator(new OvershootInterpolator(ICON_TENSION)).start();
                land(p, 0, 0);
            }
        }, TEXT_OUT_MS + TEXT_GAP_MS);
    }

    /**
     * A done pill's check draws on once the icon shows ({@code shown} ms from now), and the capsule
     * pops once both the check and the capsule's own move ({@code settled} ms from now) are over; an
     * error nudges once the icon shows and the capsule has settled.
     */
    private void land(Pill p, long shown, long settled) {
        if (p.state.equals("working")) return;
        final boolean ok = p.state.equals("done");
        final int change = changes;
        final Context c = pill.getContext();
        if (ok && shown == 0) badge.drawOn();
        else if (ok) {
            main.postDelayed(new Runnable() {
                @Override
                public void run() {
                    if (change == changes) badge.drawOn();
                }
            }, shown);
        }
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                if (change != changes) return;
                if (ok) {
                    emphasise(POP_MS, PropertyValuesHolder.ofKeyframe(View.SCALE_X, pop()),
                            PropertyValuesHolder.ofKeyframe(View.SCALE_Y, pop()));
                    return;
                }
                Keyframe[] k = new Keyframe[NUDGE_Y_DP.length];
                for (int i = 0; i < k.length; i++) k[i] = Keyframe.ofFloat(i / (k.length - 1f), dp(c, NUDGE_Y_DP[i]));
                emphasise(NUDGE_MS, PropertyValuesHolder.ofKeyframe(View.TRANSLATION_Y, k));
            }
        }, ok ? Math.max(settled, shown + CHECK_DRAW_MS) : Math.max(settled, shown));
    }

    private static Keyframe[] pop() {
        return new Keyframe[] {Keyframe.ofFloat(0f, 1f), Keyframe.ofFloat(0.4f, POP_SCALE), Keyframe.ofFloat(1f, 1f)};
    }

    /** A pop or a nudge: it moves the capsule's drawing only, never the layout. */
    private void emphasise(long ms, PropertyValuesHolder... values) {
        if (emphasis != null) emphasis.cancel();
        emphasis = ObjectAnimator.ofPropertyValuesHolder(pill, values);
        emphasis.setDuration(ms);
        emphasis.start();
    }

    /** Stops every animation and puts the pill back at rest. */
    private void settle() {
        spinner.working(false);
        for (View v : new View[] {pill, box, label, ring, badge}) {
            v.animate().cancel();
            v.setAlpha(1f);
            v.setScaleX(1f);
            v.setScaleY(1f);
            v.setTranslationY(0f);
        }
        for (android.animation.Animator a : new android.animation.Animator[] {morph, strokeFade, emphasis, reveal}) {
            if (a != null) a.cancel();
        }
        badge.stopDrawing();
    }

    /** The text and the icon, with no animation of their own. */
    private void setContent(View decor, Pill p, String line, boolean still) {
        label.animate().cancel();
        label.setText(line);
        label.setAlpha(1f);
        label.setTranslationY(0f);
        LinearLayout.LayoutParams lp = (LinearLayout.LayoutParams) label.getLayoutParams();
        lp.width = width(decor, line) - fixed(decor.getContext());
        label.setLayoutParams(lp);
        boolean working = p.state.equals("working");
        for (View v : new View[] {ring, badge}) {
            v.animate().cancel();
            v.setScaleX(1f);
            v.setScaleY(1f);
        }
        ring.setVisibility(working ? View.VISIBLE : View.GONE);
        spinner.working(working && !still);
        badge.setVisibility(working ? View.GONE : View.VISIBLE);
        if (!working) badge.set(p.state.equals("done"));
    }

    private void setStroke(Pill p, boolean animated) {
        int to = p.state.equals("working") ? (p.accent != 0 ? p.accent : STROKE_WORKING)
                : p.state.equals("done") ? STROKE_DONE : STROKE_ERROR;
        if (strokeFade != null) strokeFade.cancel();
        if (!animated || to == stroke) {
            stroke = to;
            background.setStroke(STROKE_PX, to);
            return;
        }
        strokeFade = ValueAnimator.ofArgb(stroke, to);
        strokeFade.setDuration(MORPH_MS);
        strokeFade.addUpdateListener(new ValueAnimator.AnimatorUpdateListener() {
            @Override
            public void onAnimationUpdate(ValueAnimator a) {
                stroke = (Integer) a.getAnimatedValue();
                background.setStroke(STROKE_PX, stroke);
            }
        });
        strokeFade.start();
    }

    /** The capsule's padding, icon and gap: everything but the text. */
    private static int fixed(Context c) {
        return 2 * dp(c, PAD_X_DP) + dp(c, ICON_DP) + dp(c, GAP_DP);
    }

    /** The capsule's width for {@code line}, up to the window's width less the margins. */
    private int width(View decor, String line) {
        Context c = decor.getContext();
        int frame = decor.getWidth() > 0 ? decor.getWidth() : c.getResources().getDisplayMetrics().widthPixels;
        int text = (int) Math.ceil(label.getPaint().measureText(line));
        return Math.min(fixed(c) + text, frame - 2 * dp(c, MARGIN_DP));
    }

    /** CONFIRM or REJECT (API 30), else VIRTUAL_KEY or LONG_PRESS, at most one a second. An emulator has none. */
    private void buzz(boolean ok) {
        long now = SystemClock.uptimeMillis();
        if (now - lastHaptic < HAPTIC_GAP_MS) return;
        lastHaptic = now;
        int kind = Build.VERSION.SDK_INT >= 30
                ? (ok ? HapticFeedbackConstants.CONFIRM : HapticFeedbackConstants.REJECT)
                : (ok ? HapticFeedbackConstants.VIRTUAL_KEY : HapticFeedbackConstants.LONG_PRESS);
        pill.performHapticFeedback(kind);
    }

    /**
     * Everything the pill can cover while it is up, in the screen's pixels: {x, y, w, h} and the
     * screen's {w, h}, or null while it is hidden. It runs from the screen's top edge, so the status
     * bar behind the pill is in it, down past the capsule's shadow, and across the capsule at its
     * done pop's scale. liveswap leaves it out of the screenshots it compares while a change lands
     * (pillStays). From any thread.
     */
    int[][] area() {
        return area;
    }

    private int[][] measureArea(FrameLayout decor) {
        if (pill == null || pill.getParent() != decor || targetWidth <= 0 || decor.getDisplay() == null) return null;
        Context c = decor.getContext();
        int height = pill.getMeasuredHeight();
        if (height <= 0) {
            pill.measure(View.MeasureSpec.makeMeasureSpec(targetWidth, View.MeasureSpec.EXACTLY),
                    View.MeasureSpec.makeMeasureSpec(0, View.MeasureSpec.UNSPECIFIED));
            height = pill.getMeasuredHeight();
        }
        android.graphics.Point screen = new android.graphics.Point();
        decor.getDisplay().getRealSize(screen);
        int[] at = new int[2];
        decor.getLocationOnScreen(at);
        int frame = decor.getWidth() > 0 ? decor.getWidth() : screen.x - at[0];
        int slack = dp(c, AREA_SLACK_DP);
        int half = (int) Math.ceil(targetWidth * POP_SCALE / 2) + slack;
        int center = at[0] + frame / 2;
        int top = at[1] + ((FrameLayout.LayoutParams) pill.getLayoutParams()).topMargin;
        int bottom = top + (int) Math.ceil(height * POP_SCALE) + slack;
        int left = Math.max(0, center - half), right = Math.min(screen.x, center + half);
        bottom = Math.min(screen.y, bottom);
        if (right <= left || bottom <= 0) return null;
        return new int[][] {{left, 0, right - left, bottom}, {screen.x, screen.y}};
    }

    /** The decor view of the activity window that has focus, else the last one shown. */
    private static FrameLayout decor() {
        List<View> roots = WindowInspector.getGlobalWindowViews();
        FrameLayout last = null;
        for (View v : roots) {
            if (!v.isShown() || !(v instanceof FrameLayout)) continue;
            ViewGroup.LayoutParams lp = v.getLayoutParams();
            if (!(lp instanceof WindowManager.LayoutParams)) continue;
            if (((WindowManager.LayoutParams) lp).type != WindowManager.LayoutParams.TYPE_BASE_APPLICATION) continue;
            if (v.hasWindowFocus()) return (FrameLayout) v;
            last = (FrameLayout) v;
        }
        return last;
    }

    /** The status bar's or the cutout's height, whichever is taller. */
    private static int top(View decor) {
        WindowInsets in = decor.getRootWindowInsets();
        if (in == null) return 0;
        if (Build.VERSION.SDK_INT >= 30) {
            return in.getInsets(WindowInsets.Type.statusBars() | WindowInsets.Type.displayCutout()).top;
        }
        return in.getSystemWindowInsetTop();
    }

    private void make(Context c) {
        pill = new LinearLayout(c);
        pill.setOrientation(LinearLayout.HORIZONTAL);
        pill.setGravity(Gravity.CENTER_VERTICAL);
        pill.setPadding(dp(c, PAD_X_DP), dp(c, PAD_Y_DP), dp(c, PAD_X_DP), dp(c, PAD_Y_DP));
        background = new GradientDrawable();
        background.setColor(FILL);
        background.setCornerRadius(10_000); // a capsule at any height
        pill.setBackground(background);
        pill.setElevation(dp(c, ELEVATION_DP));
        pill.setOutlineAmbientShadowColor(SHADOW);
        pill.setOutlineSpotShadowColor(SHADOW);
        // The content is clipped to the capsule, so text never spills past the edge while the width moves.
        pill.setClipToOutline(true);
        pill.setClickable(false);
        pill.setFocusable(false);
        pill.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);

        int icon = dp(c, ICON_DP);
        box = new FrameLayout(c);
        ring = new Ring(c);
        badge = new Badge(c);
        box.addView(ring, new FrameLayout.LayoutParams(icon, icon));
        box.addView(badge, new FrameLayout.LayoutParams(icon, icon));
        pill.addView(box, new LinearLayout.LayoutParams(icon, icon));

        label = new TextView(c);
        label.setTextColor(TEXT);
        label.setTextSize(TypedValue.COMPLEX_UNIT_SP, TEXT_SP);
        label.setTypeface(Typeface.create(Typeface.DEFAULT, TEXT_WEIGHT, false));
        label.setIncludeFontPadding(false);
        label.setSingleLine(true);
        label.setEllipsize(TextUtils.TruncateAt.END);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(c, GAP_DP);
        pill.addView(label, lp);
        for (View v : new View[] {pill, box, ring, badge, label}) v.setAccessibilityDelegate(UNSEEN);
    }

    /** The working pill's spinner: a track ring with a short arc going round it. */
    private static final class Ring extends View {
        private final Paint paint = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final RectF oval = new RectF();
        private ObjectAnimator turn;

        Ring(Context c) {
            super(c);
            paint.setStyle(Paint.Style.STROKE);
            paint.setStrokeWidth(dp(c, RING_DP));
            paint.setStrokeCap(Paint.Cap.ROUND);
        }

        void spin(boolean on) {
            if (on && turn == null) {
                // Resume at the same angle after waiting for the app to settle.
                float angle = getRotation() % 360f;
                turn = ObjectAnimator.ofFloat(this, View.ROTATION, angle, angle + 360f);
                turn.setDuration(RING_TURN_MS);
                turn.setRepeatCount(ValueAnimator.INFINITE);
                turn.setInterpolator(new LinearInterpolator());
                turn.start();
            } else if (!on && turn != null) {
                turn.cancel();
                turn = null;
            }
        }

        @Override
        protected void onDraw(Canvas canvas) {
            float h = paint.getStrokeWidth() / 2;
            oval.set(h, h, getWidth() - h, getHeight() - h);
            paint.setColor(RING_TRACK);
            canvas.drawOval(oval, paint);
            paint.setColor(RING_ARC);
            canvas.drawArc(oval, -90, 360 * RING_ARC_FRACTION, false, paint);
        }
    }

    /** The done or error pill's icon: a filled circle with a white check or "!". */
    private static final class Badge extends View {
        private final Paint disc = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Paint mark = new Paint(Paint.ANTI_ALIAS_FLAG);
        private final Path path = new Path();
        private final Path part = new Path();
        private final PathMeasure measure = new PathMeasure();
        private boolean ok = true;
        /** How much of the mark is drawn, while it draws on. */
        private float drawn = 1f;
        private ValueAnimator drawing;

        Badge(Context c) {
            super(c);
            mark.setColor(MARK);
            mark.setStyle(Paint.Style.STROKE);
            mark.setStrokeWidth(dp(c, MARK_DP));
            mark.setStrokeCap(Paint.Cap.ROUND);
            mark.setStrokeJoin(Paint.Join.ROUND);
        }

        void set(boolean ok) {
            this.ok = ok;
            stopDrawing();
            invalidate();
        }

        /** Draws the mark on from nothing. */
        void drawOn() {
            stopDrawing();
            drawing = ValueAnimator.ofFloat(0f, 1f);
            drawing.setDuration(CHECK_DRAW_MS);
            drawing.setInterpolator(new DecelerateInterpolator());
            drawing.addUpdateListener(new ValueAnimator.AnimatorUpdateListener() {
                @Override
                public void onAnimationUpdate(ValueAnimator a) {
                    drawn = (Float) a.getAnimatedValue();
                    invalidate();
                }
            });
            drawing.start();
        }

        void stopDrawing() {
            if (drawing != null) drawing.cancel();
            drawing = null;
            drawn = 1f;
        }

        @Override
        protected void onDraw(Canvas canvas) {
            float w = getWidth(), s = w / 16f;
            disc.setColor(ok ? SUCCESS : FAILURE);
            canvas.drawCircle(w / 2, getHeight() / 2f, w / 2, disc);
            // Drawn on a 16-point grid, scaled to the icon.
            path.reset();
            if (ok) {
                path.moveTo(4.6f * s, 8.3f * s);
                path.lineTo(7f * s, 10.6f * s);
                path.lineTo(11.4f * s, 5.6f * s);
            } else {
                path.moveTo(8f * s, 4.4f * s);
                path.lineTo(8f * s, 8.8f * s);
                path.moveTo(8f * s, 11.5f * s);
                path.lineTo(8f * s, 11.6f * s);
            }
            if (drawn >= 1f) {
                canvas.drawPath(path, mark);
                return;
            }
            measure.setPath(path, false);
            part.reset();
            measure.getSegment(0, measure.getLength() * drawn, part, true);
            canvas.drawPath(part, mark);
        }
    }

    // UNSEEN marks the pill's nodes not visible to the user. Not-important alone isn't enough: a
    // tree dump that asks for not-important views, as uiautomator's and loupe's do, still gets
    // them, and both skip a node that isn't visible to the user, with everything under it.
    private static final View.AccessibilityDelegate UNSEEN = new View.AccessibilityDelegate() {
        @Override
        public void onInitializeAccessibilityNodeInfo(View host, android.view.accessibility.AccessibilityNodeInfo info) {
            super.onInitializeAccessibilityNodeInfo(host, info);
            info.setVisibleToUser(false);
        }
    };

    private static int dp(Context c, float dp) {
        return Math.round(TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, dp, c.getResources().getDisplayMetrics()));
    }
}
