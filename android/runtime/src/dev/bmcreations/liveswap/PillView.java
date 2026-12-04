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
 * accessibility, so loupe's UI tree and TalkBack see the app alone. The app needs no change.
 * It needs API 29 (WindowInspector, frame commit callbacks); below that there is no pill.
 */
final class PillView implements Pill.Shower {
    private static final String TAG = "liveswap";
    /** How long a hide waits for the frame without the pill. */
    private static final long HIDE_CAP_MS = 1000;
    private static final int PURPLE = Color.rgb(107, 69, 242);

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
        if (pill.getParent() != decor) {
            if (pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
            FrameLayout.LayoutParams lp = new FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                    Gravity.TOP | Gravity.CENTER_HORIZONTAL);
            lp.topMargin = top(decor) + dp(decor.getContext(), 6);
            pill.setAlpha(0f);
            decor.addView(pill, lp);
            pill.animate().alpha(1f).setDuration(200).start();
        }
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                if (shown != generation || pill == null || pill.getParent() == null) return;
                pill.animate().alpha(0f).setDuration(250).withEndAction(new Runnable() {
                    @Override
                    public void run() {
                        if (shown == generation && pill.getParent() != null) ((ViewGroup) pill.getParent()).removeView(pill);
                    }
                }).start();
            }
        }, p.ttlMs);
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
        pill.setPadding(dp(c, 14), dp(c, 8), dp(c, 16), dp(c, 8));
        GradientDrawable bg = new GradientDrawable();
        bg.setColor(PURPLE);
        bg.setCornerRadius(dp(c, 18));
        pill.setBackground(bg);
        pill.setElevation(dp(c, 6));
        pill.setClickable(false);
        pill.setFocusable(false);
        pill.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO_HIDE_DESCENDANTS);

        spinner = new ProgressBar(c);
        spinner.setIndeterminateTintList(android.content.res.ColorStateList.valueOf(Color.WHITE));
        int s = dp(c, 16);
        pill.addView(spinner, new LinearLayout.LayoutParams(s, s));

        icon = new TextView(c);
        icon.setTextColor(Color.WHITE);
        icon.setTextSize(TypedValue.COMPLEX_UNIT_SP, 15);
        icon.setTypeface(Typeface.DEFAULT_BOLD);
        pill.addView(icon);

        label = new TextView(c);
        label.setTextColor(Color.WHITE);
        label.setTextSize(TypedValue.COMPLEX_UNIT_SP, 14);
        label.setTypeface(Typeface.create("sans-serif-medium", Typeface.NORMAL));
        label.setSingleLine(true);
        label.setEllipsize(TextUtils.TruncateAt.END);
        LinearLayout.LayoutParams lp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        lp.leftMargin = dp(c, 8);
        pill.addView(label, lp);
    }

    private static int dp(Context c, float dp) {
        return Math.round(TypedValue.applyDimension(TypedValue.COMPLEX_UNIT_DIP, dp, c.getResources().getDisplayMetrics()));
    }
}
