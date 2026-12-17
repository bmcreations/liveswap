package dev.bmcreations.liveswap;

import android.content.Context;
import android.os.Build;
import android.os.Handler;
import android.os.Looper;
import android.util.Log;
import android.view.View;
import android.view.inspector.WindowInspector;
import java.lang.reflect.Method;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Set;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

/**
 * The liveswap runtime that liveswap's JVMTI agent loads into a debuggable app, so /apply reaches an
 * app with no liveswap code in it. A Java port of an in-app Kotlin client (its poller,
 * ClassInjector.kt, Watchdog.kt): the same wire protocol, report fields and recompose, with Compose
 * reached by reflection, because the runtime is built without the app's classpath.
 *
 * The agent loads this dex in a class loader whose parent is the app's, registers the native
 * {@link #redefine} on this class, and calls {@link #start} on the main thread.
 */
public final class Liveswap {
    static final String TAG = "liveswap";
    // Set for the life of the process by the first runtime that starts. A second attach loads a
    // second copy of this class in a new class loader, with its own statics, so the guard has to
    // live somewhere every copy sees.
    static final String RUNNING = "dev.bmcreations.liveswap.server";

    /** The loupe target start was given, or "". Set before the poll thread starts. */
    static volatile String target = "";
    /** The edit pill, for the area a patch report carries (pillRect). */
    private static volatile PillView pillView;
    private static final long RECOMPOSE_CAP_MS = 5000L;
    private static final long QUIET_MS = 100L;

    // What redefine returns when it can't call RedefineClasses; liveswap_agent.c defines
    // the same values.
    static final int REDEFINE_NO_RUNTIME = 1999;
    static final int REDEFINE_BAD_ARGS = 1998;
    static final int REDEFINE_NO_BYTES = 1997;

    private Liveswap() {}

    /**
     * Redefines classes[i] from dexes[i] in one RedefineClasses call and returns its jvmtiError,
     * or one of the REDEFINE_ values. Registered by the agent.
     */
    static native int redefine(Class<?>[] classes, byte[][] dexes);

    /** Lets Http open local:// URLs through an abstract-namespace LocalSocket. */
    static void installLocalOpener() {
        Http.LOCAL = new Http.LocalOpener() {
            @Override
            public Http.Conn open(String name, int readTimeoutMs) throws java.io.IOException {
                final android.net.LocalSocket s = new android.net.LocalSocket();
                try {
                    s.connect(new android.net.LocalSocketAddress(name, android.net.LocalSocketAddress.Namespace.ABSTRACT));
                    s.setSoTimeout(readTimeoutMs);
                } catch (java.io.IOException e) {
                    try {
                        s.close();
                    } catch (java.io.IOException ignored) {
                    }
                    throw e;
                }
                return new Http.Conn() {
                    @Override
                    public java.io.InputStream in() throws java.io.IOException {
                        return s.getInputStream();
                    }

                    @Override
                    public java.io.OutputStream out() throws java.io.IOException {
                        return s.getOutputStream();
                    }

                    @Override
                    public void close() {
                        try {
                            s.close();
                        } catch (java.io.IOException ignored) {
                        }
                    }
                };
            }
        };
    }

    /**
     * Starts the poll and watchdog threads and returns at once: the agent calls this on the main
     * thread. Returns false, starting nothing, when a runtime already polls in this process. target
     * is the loupe target the app was launched on, or "" when the agent was given none; the runtime
     * sends it on /next and in each report.
     */
    public static boolean start(Context context, String server, String target) {
        synchronized (System.getProperties()) {
            String running = System.getProperty(RUNNING);
            if (running != null) {
                Log.i(TAG, "a runtime already polls " + running + "; not starting another");
                return false;
            }
            System.setProperty(RUNNING, server);
        }
        installLocalOpener();
        Liveswap.target = target == null ? "" : target;
        final Context app = context.getApplicationContext() != null ? context.getApplicationContext() : context;
        final String base = server.endsWith("/") ? server.substring(0, server.length() - 1) : server;
        Thread t = new Thread(new Runnable() {
            @Override
            public void run() {
                poll(app, base);
            }
        }, "liveswap");
        t.setDaemon(true);
        t.start();
        return true;
    }

    private static void poll(final Context context, final String base) {
        Watchdog.start(new Watchdog.Reporter() {
            @Override
            public void report(JSONObject body) {
                Liveswap.report(base, body);
            }
        });
        Poller p = new Poller(base, target, new Poller.Applier() {
            @Override
            public void apply(String notice, long seq) {
                Liveswap.apply(base, context, notice, seq);
            }
        }, new Poller.Log() {
            @Override
            public void i(String msg) {
                Log.i(TAG, msg);
            }

            @Override
            public void w(String msg) {
                Log.w(TAG, msg);
            }
        });
        final PillView view = new PillView();
        pillView = view;
        p.pill = new Pill.Shower() {
            private int[][] sent;

            @Override
            public void show(Pill pill) {
                view.show(pill);
                // pillStays: tell liveswap where the pill is, so it leaves that area out of the
                // screenshots it compares. Sent from this thread, after the draw, once per change.
                int[][] area = view.area();
                if (area == null || sameArea(area, sent)) return;
                sent = area;
                try {
                    report(base, new JSONObject().put("event", "pill")
                            .put("rect", ints(area[0])).put("screen", ints(area[1])));
                } catch (JSONException ignored) {
                }
            }
        };
        try {
            p.poll(0); // reads /seq, so the attach report can carry it
            JSONObject attach = new JSONObject();
            try {
                attach.put("event", "attach").put("ok", true).put("attempt", 1).put("via", "agent")
                        .put("package", context.getPackageName()).put("startSeq", p.seq)
                        // pill: PillView draws on API 29 and up only; loupe reads this from
                        // /status to leave its own pill off.
                        .put("pill", Build.VERSION.SDK_INT >= 29)
                        // pillStays: the pill stays up while a patch lands; liveswap masks it.
                        .put("pillStays", Build.VERSION.SDK_INT >= 29);
            } catch (JSONException ignored) {
            }
            report(base, attach);
            p.run();
        } catch (InterruptedException e) {
            Log.w(TAG, "poll thread interrupted; liveswap stops");
        }
    }

    static void apply(String base, Context context, String text, long seq) {
        long t0 = System.currentTimeMillis();
        JSONObject result = new JSONObject();
        try {
            result.put("event", "patch").put("seq", seq);
            JSONObject notice = new JSONObject(text);
            result.put("publishedAt", notice.optLong("publishedAt"));
            JSONArray specs = notice.optJSONArray("classes");
            if (specs == null) {
                // A notice for another platform, as the iOS loader skips one without a dylib.
                Log.i(TAG, "patch " + seq + ": no classes, skipped");
                return;
            }
            ArrayList<Class<?>> classes = new ArrayList<>();
            ArrayList<byte[]> dexes = new ArrayList<>();
            JSONArray skipped = new JSONArray();
            JSONArray injected = new JSONArray();
            ClassLoader loader = context.getClassLoader();
            for (int i = 0; i < specs.length(); i++) {
                JSONObject s = specs.getJSONObject(i);
                String name = s.getString("name");
                String file = s.getString("file");
                Http.Reply r = Http.get(base + "/patches/" + file, Poller.READ_TIMEOUT_MS);
                if (r.code != 200) throw new IllegalStateException("download failed: " + file + " answered " + r.code);
                Class<?> cls;
                try {
                    cls = Class.forName(name, false, loader);
                } catch (ClassNotFoundException e) {
                    // A class the installed APK does not have: redefine cannot add it, so it
                    // joins the app's class loader.
                    if (ClassInjector.inject(context, name, r.body)) injected.put(name);
                    else skipped.put(name);
                    continue;
                }
                classes.add(cls);
                dexes.add(r.body);
            }
            long t1 = System.currentTimeMillis();
            int code = redefine(classes.toArray(new Class<?>[0]), dexes.toArray(new byte[0][]));
            long t2 = System.currentTimeMillis();
            if (code == 0) {
                JSONArray keyList = notice.optJSONArray("groupKeys");
                int[] keys = new int[keyList == null ? 0 : keyList.length()];
                for (int i = 0; i < keys.length; i++) keys[i] = keyList.getInt(i);
                JSONArray unresolved = notice.optJSONArray("groupKeysUnresolved");
                // Code the builder could not place in a group: it recomposed every group of that
                // class, so state held in those groups was reset too.
                if (unresolved != null) result.put("groupKeysUnresolved", unresolved);
                if (keyList != null && keys.length == 0 && unresolved == null) {
                    // The builder read keys and found no composable code changed (only offsets or
                    // non-UI code moved): recomposing would only throw state away.
                    result.put("recompose", "none");
                } else {
                    Long ms = recompose(context, keys);
                    if (ms != null) {
                        result.put("recomposeMs", ms).put("recompose", keys.length > 0 ? "groups" : "reload");
                        if (keys.length == 0) result.put("stateReset", unresolved != null
                                ? "full recompose: no group key for " + unresolved + "; remember state was reset"
                                : "full recompose: builder sent no group keys; remember state was reset");
                    }
                }
            }
            result.put("ok", code == 0).put("code", code).put("error", code == 0 ? JSONObject.NULL : errorName(code))
                    .put("classes", classes.size()).put("skipped", skipped).put("injected", injected)
                    .put("downloadMs", t1 - t0).put("redefineMs", t2 - t1);
        } catch (Throwable t) {
            try {
                result.put("ok", false).put("error", t.toString());
            } catch (JSONException ignored) {
            }
        }
        try {
            result.put("appliedAt", System.currentTimeMillis());
            int[][] area = pillView == null ? null : pillView.area();
            if (area != null) result.put("pillRect", ints(area[0])).put("pillScreen", ints(area[1]));
        } catch (JSONException ignored) {
        }
        Log.i(TAG, "patch " + seq + ": " + result);
        report(base, result);
    }

    /**
     * Recomposes on the main thread through Compose's HotReloader. With group keys (the
     * startRestartGroup keys the builder read from the patched classes) it calls
     * HotReloaderKt.invalidateGroupsWithKey(int) for each: those groups run again with the new
     * code and keep their remembered values. Without keys it falls back to
     * HotReloaderKt.simulateHotReload(Object), which disposes the composition and composes again,
     * so only rememberSaveable state survives. Returns ms until a frame was committed with no
     * recomposer holding pending work, so the screen a caller reads next carries the patch, or
     * null when the app has no Compose runtime.
     */
    private static Long recompose(final Context context, final int[] keys) {
        final Method reload;
        try {
            Class<?> hot = Class.forName("androidx.compose.runtime.HotReloaderKt", true, context.getClassLoader());
            reload = keys.length > 0 ? hot.getMethod("invalidateGroupsWithKey", int.class)
                    : hot.getMethod("simulateHotReload", Object.class);
        } catch (Throwable t) {
            Log.i(TAG, "no Compose HotReloader (" + t + "); not recomposing");
            return null;
        }
        long t0 = System.currentTimeMillis();
        final CountDownLatch latch = new CountDownLatch(1);
        final PillView view = pillView;
        final Handler main = new Handler(Looper.getMainLooper());
        main.post(new Runnable() {
            @Override
            public void run() {
                try {
                    if (keys.length > 0) for (int k : keys) reload.invoke(null, k);
                    else reload.invoke(null, context);
                } catch (Throwable t) {
                    Log.e(TAG, "hot reload failed", t);
                }
                if (view != null) view.spinner.waiting(true);
                awaitCommit(context, main, latch);
            }
        });
        try {
            latch.await(RECOMPOSE_CAP_MS, TimeUnit.MILLISECONDS);
        } catch (InterruptedException ignored) {
            Thread.currentThread().interrupt();
        } finally {
            // Stop callbacks from rearming after timeout or interruption. Both changes
            // to spinner state run on the same queue, even if the UI thread was busy.
            latch.countDown();
            if (view != null) main.post(new Runnable() {
                @Override public void run() { view.spinner.waiting(false); }
            });
        }
        return System.currentTimeMillis() - t0;
    }

    /**
     * On the main thread: waits for a frame commit drawn with every recomposer idle, which
     * carries the reload, then for the window to stop drawing (QUIET_MS with no commit), so
     * animations the reload restarted have finished.
     */
    private static void awaitCommit(final Context context, final Handler main, final CountDownLatch latch) {
        if (latch.getCount() == 0) return;
        if (Build.VERSION.SDK_INT < 29) {
            latch.countDown();
            return;
        }
        final List<View> views = new ArrayList<>();
        for (View v : WindowInspector.getGlobalWindowViews()) if (v.isShown()) views.add(v);
        if (views.isEmpty()) {
            latch.countDown();
            return;
        }
        final boolean idle = recomposersIdle(context);
        final boolean[] fired = { false };
        final Runnable onCommit = new Runnable() {
            @Override
            public void run() {
                main.post(new Runnable() {
                    @Override
                    public void run() {
                        if (fired[0]) return;
                        fired[0] = true;
                        // Idle when the frame was drawn means it carries the reload; otherwise
                        // wait for the next one.
                        if (idle && recomposersIdle(context)) awaitQuiet(main, latch, views);
                        else awaitCommit(context, main, latch);
                    }
                });
            }
        };
        // A commit callback fires only for a frame that is drawn, so ask for one.
        for (View v : views) {
            v.getViewTreeObserver().registerFrameCommitCallback(onCommit);
            v.invalidate();
        }
    }

    private static void awaitQuiet(final Handler main, final CountDownLatch latch, final List<View> views) {
        if (latch.getCount() == 0) return;
        final boolean[] drew = { false };
        final Runnable onCommit = new Runnable() {
            @Override
            public void run() {
                drew[0] = true;
            }
        };
        for (View v : views) v.getViewTreeObserver().registerFrameCommitCallback(onCommit);
        main.postDelayed(new Runnable() {
            @Override
            public void run() {
                for (View v : views) v.getViewTreeObserver().unregisterFrameCommitCallback(onCommit);
                if (drew[0]) awaitQuiet(main, latch, views);
                else latch.countDown();
            }
        }, QUIET_MS);
    }

    /**
     * Whether no running recomposer holds pending work: Recomposer.runningRecomposers.value, by
     * reflection. Methods resolve on the public interfaces (StateFlow, RecomposerInfo), because
     * the objects' own classes are not public. True when the app has no Compose runtime.
     */
    private static boolean recomposersIdle(Context context) {
        ClassLoader loader = context.getClassLoader();
        try {
            Class<?> recomposer = Class.forName("androidx.compose.runtime.Recomposer", false, loader);
            Object companion = recomposer.getField("Companion").get(null);
            Object flow = companion.getClass().getMethod("getRunningRecomposers").invoke(companion);
            Method value = Class.forName("kotlinx.coroutines.flow.StateFlow", false, loader).getMethod("getValue");
            Method pending = Class.forName("androidx.compose.runtime.RecomposerInfo", false, loader).getMethod("getHasPendingWork");
            for (Object info : (Set<?>) value.invoke(flow)) {
                if (Boolean.TRUE.equals(pending.invoke(info))) return false;
            }
            return true;
        } catch (Throwable t) {
            return true;
        }
    }

    static String errorName(int code) {
        switch (code) {
            case 0: return "OK";
            case 60: return "INVALID_CLASS_FORMAT";
            case 61: return "CIRCULAR_CLASSDEF";
            case 62: return "FAILS_VERIFICATION";
            case 63: return "UNSUPPORTED_REDEFINITION_METHOD_ADDED";
            case 64: return "UNSUPPORTED_REDEFINITION_SCHEMA_CHANGED";
            case 65: return "INVALID_TYPESTATE";
            case 66: return "UNSUPPORTED_REDEFINITION_HIERARCHY_CHANGED";
            case 67: return "UNSUPPORTED_REDEFINITION_METHOD_DELETED";
            case 68: return "UNSUPPORTED_VERSION";
            case 69: return "NAMES_DONT_MATCH";
            case 70: return "UNSUPPORTED_REDEFINITION_CLASS_MODIFIERS_CHANGED";
            case 71: return "UNSUPPORTED_REDEFINITION_METHOD_MODIFIERS_CHANGED";
            case 98: return "NOT_AVAILABLE";
            case 99: return "MUST_POSSESS_CAPABILITY";
            case 111: return "ACCESS_DENIED";
            case REDEFINE_NO_RUNTIME: return "AGENT_NO_RUNTIME";
            case REDEFINE_BAD_ARGS: return "AGENT_BAD_ARGS";
            case REDEFINE_NO_BYTES: return "AGENT_NO_BYTES";
            default: return "JVMTI_" + code;
        }
    }

    private static boolean sameArea(int[][] a, int[][] b) {
        return b != null && java.util.Arrays.equals(a[0], b[0]) && java.util.Arrays.equals(a[1], b[1]);
    }

    private static JSONArray ints(int[] v) {
        JSONArray a = new JSONArray();
        for (int x : v) a.put(x);
        return a;
    }

    static void report(String base, JSONObject body) {
        try {
            if (!target.isEmpty()) body.put("target", target);
            Http.post(base + "/report", body.toString().getBytes(StandardCharsets.UTF_8), Poller.READ_TIMEOUT_MS);
        } catch (Throwable ignored) {
        }
    }
}
