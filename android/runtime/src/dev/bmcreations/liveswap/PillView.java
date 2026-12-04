package dev.bmcreations.liveswap;

import android.content.Context;
import android.graphics.Color;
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
import android.view.inspector.WindowInspector;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.ProgressBar;
import android.widget.TextView;
import java.util.List;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;

/**
 * Draws the edit pill over the app: "Claude is making changes…" with a spinner while an agent
 * edits, a check and how fast the change reached the screen when it lands, a cross when it fails.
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

    // The pill's look, all in one place so a later design replaces it in one edit. This one is a
    // placeholder: a neutral dark pill, white text, a system green for the check.
    private static final int BACKGROUND = Color.argb(240, 28, 28, 30);
    private static final int TEXT = Color.WHITE;
    private static final int SUCCESS = Color.rgb(52, 199, 89);
    private static final int FAILURE = Color.WHITE;
    private static final String FONT = "sans-serif-medium";
    private static final float TEXT_SP = 14;
    private static final float ICON_SP = 15;
    private static final float SPINNER_DP = 16;
    private static final float RADIUS_DP = 18;
    private static final float PAD_START_DP = 14, PAD_END_DP = 16, PAD_VERTICAL_DP = 8;
    /** Between the spinner or icon and the text. */
    private static final float GAP_DP = 8;
    /** Below the status bar or the cutout. */
    private static final float TOP_DP = 6;
    private static final float ELEVATION_DP = 6;
    private static final long FADE_IN_MS = 200, FADE_OUT_MS = 250;
    /** How long a done pill stays before it goes on its own, however long liveswap allows. */
    private static final long DONE_MS = 1500;

    private final Handler main = new Handler(Looper.getMainLooper());
    private LinearLayout pill;
    private ProgressBar spinner;
    private TextView icon;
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
        boolean working = p.state.equals("working");
        spinner.setVisibility(working ? View.VISIBLE : View.GONE);
        icon.setVisibility(working ? View.GONE : View.VISIBLE);
        icon.setText(p.state.equals("done") ? "✓" : "✕");
        icon.setTextColor(p.state.equals("done") ? SUCCESS : FAILURE);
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
        }, p.state.equals("done") ? Math.min(p.ttlMs, DONE_MS) : p.ttlMs);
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
        pill.setPadding(dp(c, PAD_START_DP), dp(c, PAD_VERTICAL_DP), dp(c, PAD_END_DP), dp(c, PAD_VERTICAL_DP));
        GradientDrawable bg = new GradientDrawable();
        bg.setColor(BACKGROUND);
        bg.setCornerRadius(dp(c, RADIUS_DP));
        pill.setBackground(bg);
        pill.setElevation(dp(c, ELEVATION_DP));
        pill.setClickable(false);
        pill.setFocusable(false);
        pill.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);

        spinner = new ProgressBar(c);
        spinner.setIndeterminateTintList(android.content.res.ColorStateList.valueOf(TEXT));
        int s = dp(c, SPINNER_DP);
        pill.addView(spinner, new LinearLayout.LayoutParams(s, s));

        icon = new TextView(c);
        icon.setTextSize(TypedValue.COMPLEX_UNIT_SP, ICON_SP);
        icon.setTypeface(Typeface.DEFAULT_BOLD);
        pill.addView(icon);

        label = new TextView(c);
        label.setTextColor(TEXT);
        label.setTextSize(TypedValue.COMPLEX_UNIT_SP, TEXT_SP);
        label.setTypeface(Typeface.create(FONT, Typeface.NORMAL));
        label.setSingleLine(true);
        label.setEllipsize(TextUtils.TruncateAt.END);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(c, GAP_DP);
        pill.addView(label, lp);
        for (View v : new View[] {pill, spinner, icon, label}) v.setAccessibilityDelegate(UNSEEN);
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
