package dev.bmcreations.liveswap;

import java.io.IOException;
import java.io.UnsupportedEncodingException;
import java.net.URLEncoder;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

/**
 * The poll loop, as the iOS loader runs it. It starts at the server's GET /seq, so patches
 * published before the app launched, or before this attach, are not applied again. Then it
 * long-polls GET /next?after=seq and hands each notice to the applier. A 204 means the 30 s long
 * poll ended with nothing new; it re-reads /seq, and a counter below its own means the server
 * restarted, so it starts over from 0 and takes the restarted server's latest notice. Any other
 * reply, a bad notice or an I/O error waits retryMs and polls again: a server that is down must
 * not end the loop for the life of the process. So does a RuntimeException, such as a port out
 * of range or a seq too big for a long: on the app's poll thread one would reach the app's
 * uncaught handler, which kills the app.
 *
 * With a Pill.Shower set, it also asks for the edit pill (pill= on /next) and hands each pill to
 * the shower before the notice that came with it, if any, goes to the applier.
 *
 * No android.* here, so the host test runs it against the real server.
 */
final class Poller {
    /** Applies one notice; seq is the notice's. */
    interface Applier {
        void apply(String notice, long seq);
    }

    /** What the loop logs; the device logs it to logcat, the host test to stdout. */
    interface Log {
        void i(String msg);

        void w(String msg);
    }

    // Longer than the server's 30 s long poll, so a quiet poll ends with a 204, not a timeout.
    static final int POLL_READ_TIMEOUT_MS = 40000;
    static final int READ_TIMEOUT_MS = 10000;
    private static final Pattern NUMBER = Pattern.compile("\\s*(-?\\d+)(?![.\\deE])");

    final String base;
    /** "&target=<id>" for /next, or "" when the agent passed no target. */
    final String targetQuery;
    final Applier applier;
    final Log log;
    long retryMs = 1000;
    long seq = -1;
    /** Shows the edit pill (Pill), or null for a poll that does not ask for it. */
    Pill.Shower pill;
    /** The seq of the last pill handed to pill; 0 asks for the current one. */
    long pillSeq = 0;

    /**
     * target is the loupe target the app was launched on, or "". The server holds a /next that
     * names another target than its last launch's, so an app left attached on one device takes no
     * patch built for another.
     */
    Poller(String base, String target, Applier applier, Log log) {
        this.base = base.endsWith("/") ? base.substring(0, base.length() - 1) : base;
        this.targetQuery = target == null || target.isEmpty() ? "" : "&target=" + encode(target);
        this.applier = applier;
        this.log = log;
    }

    /** Polls forever. */
    void run() throws InterruptedException {
        poll(Long.MAX_VALUE);
    }

    /** Runs the loop until it has sent requests GETs to /next, for the host test. */
    void poll(long requests) throws InterruptedException {
        while (seq < 0) {
            try {
                seq = readSeq();
                log.i("start: GET /seq = " + seq + "; patches up to it are not applied");
            } catch (IOException | RuntimeException e) {
                log.w("GET /seq: " + e + "; retrying in " + retryMs + " ms");
                Thread.sleep(retryMs);
            }
        }
        for (long sent = 0; sent < requests; sent++) {
            try {
                String pillQuery = pill == null ? "" : "&pill=" + pillSeq;
                Http.Reply r = Http.get(base + "/next?after=" + seq + pillQuery + targetQuery, POLL_READ_TIMEOUT_MS);
                if (r.code == 204) {
                    long cur = readSeq();
                    if (cur < seq) {
                        log.i("server counter " + cur + " is below " + seq + ": it restarted, polling from 0");
                        seq = 0;
                    }
                    continue;
                }
                if (r.code != 200) throw new IOException("GET /next answered " + r.code);
                String notice = r.text();
                if (pill != null) {
                    // The pill comes first. An older liveswap sends a patch notice with pill null, so the
                    // pill is off the screen before its screenshots; one that reads pillStays keeps the
                    // working pill up and leaves its area out of them.
                    Pill.Reply pr = Pill.read(notice);
                    if (pr != null) {
                        pillSeq = pr.seq;
                        pill.show(pr.pill);
                        if (!pr.notice) continue; // only the pill changed
                    }
                }
                long n = seqOf(notice);
                if (n <= seq) throw new IOException("GET /next?after=" + seq + " answered seq " + n);
                seq = n;
                applier.apply(notice, n);
            } catch (IOException | RuntimeException e) {
                log.w("poll: " + e + "; retrying in " + retryMs + " ms");
                Thread.sleep(retryMs);
            }
        }
    }

    long readSeq() throws IOException {
        Http.Reply r = Http.get(base + "/seq", READ_TIMEOUT_MS);
        if (r.code != 200) throw new IOException("GET /seq answered " + r.code);
        return seqOf(r.text());
    }

    /**
     * The top-level "seq" of a JSON object: a notice or a /seq reply. Go writes a map's keys
     * sorted, so "classes" comes first, and a "seq" nested in it must not count. It skips strings
     * and tracks depth rather than parse the whole object, which org.json would do on a device
     * but the host JDK lacks.
     */
    static long seqOf(String json) throws IOException {
        int depth = 0;
        for (int i = 0; i < json.length(); i++) {
            char c = json.charAt(i);
            if (c == '{' || c == '[') {
                depth++;
            } else if (c == '}' || c == ']') {
                depth--;
            } else if (c == '"') {
                int end = i + 1;
                while (end < json.length() && json.charAt(end) != '"') end += json.charAt(end) == '\\' ? 2 : 1;
                if (end >= json.length()) break;
                String key = json.substring(i + 1, end);
                i = end;
                if (depth != 1 || !key.equals("seq")) continue;
                int j = end + 1;
                while (j < json.length() && Character.isWhitespace(json.charAt(j))) j++;
                if (j >= json.length() || json.charAt(j) != ':') continue;
                Matcher m = NUMBER.matcher(json).region(j + 1, json.length());
                if (m.lookingAt()) return Long.parseLong(m.group(1));
                throw new IOException("seq is not an integer in " + clip(json));
            }
        }
        throw new IOException("no top-level seq in " + clip(json));
    }

    private static String clip(String s) {
        return s.length() > 200 ? s.substring(0, 200) + "..." : s;
    }

    private static String encode(String s) {
        try {
            return URLEncoder.encode(s, "UTF-8");
        } catch (UnsupportedEncodingException e) {
            throw new AssertionError(e); // every JVM has UTF-8
        }
    }
}
