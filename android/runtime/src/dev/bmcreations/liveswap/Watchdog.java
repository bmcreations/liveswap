package dev.bmcreations.liveswap;

import android.os.Handler;
import android.os.Looper;
import android.os.SystemClock;
import android.util.Log;
import java.util.Map;
import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

/**
 * Main-thread watchdog. A background thread posts a ping to the main looper every second; when
 * the previous ping has not run for STALL_MS it logs the main thread's stack and every other
 * thread's and hands the same text to the reporter. It dumps again every REDUMP_MS while the
 * stall lasts, so a stack that moves can be told from one that does not. A port of Watchdog.kt.
 */
final class Watchdog {
    interface Reporter {
        void report(JSONObject body);
    }

    private static final long STALL_MS = 3000L;
    private static final long REDUMP_MS = 4000L;
    private static final int MAX_REPORT_CHARS = 60000;

    private static volatile boolean started;
    private static volatile long lastRun = SystemClock.uptimeMillis();
    private static volatile boolean pingPending;

    private Watchdog() {}

    static synchronized void start(final Reporter reporter) {
        if (started) return;
        started = true;
        final Looper main = Looper.getMainLooper();
        final Handler handler = new Handler(main);
        final Runnable ping = new Runnable() {
            @Override
            public void run() {
                lastRun = SystemClock.uptimeMillis();
                pingPending = false;
            }
        };
        Thread t = new Thread(new Runnable() {
            @Override
            public void run() {
                long lastDump = 0;
                while (true) {
                    long now = SystemClock.uptimeMillis();
                    if (!pingPending) {
                        pingPending = true;
                        handler.post(ping);
                    }
                    long stalledMs = now - lastRun;
                    if (stalledMs >= STALL_MS && now - lastDump >= REDUMP_MS) {
                        lastDump = now;
                        dump(main.getThread(), stalledMs, reporter);
                    }
                    try {
                        Thread.sleep(1000);
                    } catch (InterruptedException e) {
                        return;
                    }
                }
            }
        }, "liveswap-watchdog");
        t.setDaemon(true);
        t.start();
    }

    private static void dump(Thread mainThread, long stalledMs, Reporter reporter) {
        StringBuilder mainStack = new StringBuilder();
        JSONArray mainLines = new JSONArray();
        for (StackTraceElement e : mainThread.getStackTrace()) {
            if (mainStack.length() > 0) mainStack.append('\n');
            mainStack.append("    at ").append(e);
            mainLines.put("    at " + e);
        }
        Log.w(Liveswap.TAG, "main thread stalled " + stalledMs + "ms, state=" + mainThread.getState() + "\n" + mainStack);
        StringBuilder others = new StringBuilder();
        for (Map.Entry<Thread, StackTraceElement[]> en : Thread.getAllStackTraces().entrySet()) {
            Thread t = en.getKey();
            if (t == mainThread) continue;
            others.append('"').append(t.getName()).append("\" ").append(t.getState()).append('\n');
            for (StackTraceElement e : en.getValue()) others.append("    at ").append(e).append('\n');
        }
        String all = others.toString();
        for (int i = 0; i < all.length(); i += 3500) {
            Log.w(Liveswap.TAG, "threads at stall:\n" + all.substring(i, Math.min(all.length(), i + 3500)));
        }
        JSONObject body = new JSONObject();
        try {
            body.put("event", "stall").put("stalledMs", stalledMs).put("mainState", mainThread.getState().toString())
                    .put("main", mainLines).put("others", all.length() > MAX_REPORT_CHARS ? all.substring(0, MAX_REPORT_CHARS) : all)
                    .put("at", System.currentTimeMillis());
        } catch (JSONException ignored) {
        }
        reporter.report(body);
    }
}
