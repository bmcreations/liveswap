package dev.bmcreations.liveswap;

import android.content.Context;
import android.graphics.Canvas;
import android.graphics.Color;
import android.graphics.Paint;
import android.graphics.Path;
import android.graphics.RectF;
import android.graphics.Typeface;
import android.graphics.drawable.GradientDrawable;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.text.TextUtils;
import android.util.Log;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.view.WindowInsets;
import android.view.WindowManager;
import android.view.animation.LinearInterpolator;
import android.view.inspector.WindowInspector;
import android.animation.ObjectAnimator;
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
    private static final long FADE_IN_MS = 200, FADE_OUT_MS = 250;
    /** How long a done or an error pill stays before it goes on its own, however long liveswap allows. */
    private static final long DONE_MS = 1500, FAILED_MS = 3000;

    private final Handler main = new Handler(Looper.getMainLooper());
    private LinearLayout pill;
    private GradientDrawable background;
    private Ring ring;
    private Badge badge;
    private TextView label;
    /** Bumped by every show, so a timer from an earlier pill leaves a later one alone. */
    private int generation;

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
        if (pill == null || pill.getParent() == null) {
            done.countDown();
            return;
        }
        View root = ((View) pill.getParent());
        pill.animate().cancel();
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
        label.setText(p.line());
        boolean working = p.state.equals("working"), ok = p.state.equals("done");
        background.setStroke(STROKE_PX, working ? (p.accent != 0 ? p.accent : STROKE_WORKING) : ok ? STROKE_DONE : STROKE_ERROR);
        ring.setVisibility(working ? View.VISIBLE : View.GONE);
        ring.spin(working);
        badge.setVisibility(working ? View.GONE : View.VISIBLE);
        badge.set(ok);
        if (pill.getParent() != decor) {
            if (pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
            FrameLayout.LayoutParams lp = new FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                    Gravity.TOP | Gravity.CENTER_HORIZONTAL);
            lp.topMargin = top(decor) + dp(decor.getContext(), TOP_DP);
            pill.setAlpha(0f);
            decor.addView(pill, lp);
            pill.animate().alpha(1f).setDuration(FADE_IN_MS).start();
        }
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                if (shown != generation || pill == null || pill.getParent() == null) return;
                pill.animate().alpha(0f).setDuration(FADE_OUT_MS).withEndAction(new Runnable() {
                    @Override
                    public void run() {
                        if (shown == generation && pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
                    }
                }).start();
            }
        }, working ? p.ttlMs : Math.min(p.ttlMs, ok ? DONE_MS : FAILED_MS));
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
        // The content is clipped to the capsule, so text never spills past the edge.
        pill.setClipToOutline(true);
        pill.setClickable(false);
        pill.setFocusable(false);
        pill.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);

        int icon = dp(c, ICON_DP);
        FrameLayout box = new FrameLayout(c);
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
                turn = ObjectAnimator.ofFloat(this, View.ROTATION, 0f, 360f);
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
        private boolean ok = true;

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
            invalidate();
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
            canvas.drawPath(path, mark);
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
