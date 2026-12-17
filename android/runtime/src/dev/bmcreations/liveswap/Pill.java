package dev.bmcreations.liveswap;

import java.io.IOException;
import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * The pill liveswap shows over the app while an agent edits it. The poll loop asks for it with
 * pill= on /next, and every reply then carries "pill" (an object, or null for none) and "pillSeq".
 * The iOS loader reads it the same way (LiveswapPill in Logic.swift).
 *
 * No android.* here, so the host test runs it; the reader below stands in for org.json, which the
 * host JDK lacks.
 */
final class Pill {
    /** Shows a pill, or hides it for null. A hide returns once a frame without the pill is drawn. */
    interface Shower {
        void show(Pill pill);
    }

    // The ring draws into the same window whose frame commits the runtime observes.
    // A delayed label change can request motion even after the wait has started.
    static abstract class Spinner {
        private boolean working, waiting, spinning;

        final void working(boolean on) {
            working = on;
            update();
        }

        final void waiting(boolean on) {
            waiting = on;
            update();
        }

        private void update() {
            boolean run = working && !waiting;
            if (run == spinning) return;
            spinning = run;
            spin(run);
        }

        abstract void spin(boolean on);
    }

    /** "working", "done" or "error". */
    final String state;
    final String text;
    /** What a done or error pill says beside its check or cross, or null. */
    final String detail;
    /** How long the pill may stay up; past it, the pill goes even if no reply clears it. */
    final long ttlMs;
    /** The agent's cursor colour in loupe's viewer as 0xAARRGGBB, for the working outline; 0 if none. */
    final int accent;

    Pill(String state, String text, String detail, long ttlMs, int accent) {
        this.state = state;
        this.text = text;
        this.detail = detail;
        this.ttlMs = ttlMs;
        this.accent = accent;
    }

    /** The line the pill shows: a done pill's detail, an error's text and code, else the text. */
    String line() {
        if (state.equals("done")) return detail != null ? detail : text;
        if (state.equals("error")) return detail != null ? text + " · " + detail : text;
        return text;
    }

    /** A /next reply as the pill sees it. */
    static final class Reply {
        final long seq;
        /** null: no pill. */
        final Pill pill;
        /** The reply carries a notice too (a top-level "seq"). */
        final boolean notice;

        Reply(long seq, Pill pill, boolean notice) {
            this.seq = seq;
            this.pill = pill;
            this.notice = notice;
        }
    }

    /** Reads a /next reply, or returns null when it says nothing about the pill (an older liveswap). */
    static Reply read(String json) throws IOException {
        Object v = new Reader(json).value();
        if (!(v instanceof Map)) return null;
        Map<?, ?> reply = (Map<?, ?>) v;
        Object seq = reply.get("pillSeq");
        if (!(seq instanceof Long)) return null;
        return new Reply((Long) seq, pill(reply.get("pill")), reply.containsKey("seq"));
    }

    /** A pill this loader cannot read clears rather than shows something half made. */
    private static Pill pill(Object o) {
        if (!(o instanceof Map)) return null;
        Map<?, ?> p = (Map<?, ?>) o;
        Object state = p.get("state"), text = p.get("text"), detail = p.get("detail"), ttl = p.get("ttlMs");
        if (!"working".equals(state) && !"done".equals(state) && !"error".equals(state)) return null;
        if (!(text instanceof String) || ((String) text).isEmpty()) return null;
        if (!(ttl instanceof Long) || (Long) ttl <= 0) return null;
        String d = detail instanceof String && !((String) detail).isEmpty() ? (String) detail : null;
        return new Pill((String) state, (String) text, d, (Long) ttl, color(p.get("accent")));
    }

    /** "#RRGGBB" as an opaque 0xAARRGGBB, or 0 for anything else. */
    static int color(Object o) {
        if (!(o instanceof String)) return 0;
        String s = (String) o;
        if (s.length() != 7 || s.charAt(0) != '#') return 0;
        try {
            return 0xFF000000 | Integer.parseInt(s.substring(1), 16);
        } catch (NumberFormatException e) {
            return 0;
        }
    }

    /** JSON to Map, List, String, Long, Double, Boolean and null. */
    private static final class Reader {
        private final String s;
        private int i;

        Reader(String s) {
            this.s = s;
        }

        Object value() throws IOException {
            skip();
            if (i >= s.length()) throw bad("end of input");
            char c = s.charAt(i);
            if (c == '{') return object();
            if (c == '[') return array();
            if (c == '"') return string();
            if (s.startsWith("true", i)) { i += 4; return Boolean.TRUE; }
            if (s.startsWith("false", i)) { i += 5; return Boolean.FALSE; }
            if (s.startsWith("null", i)) { i += 4; return null; }
            return number();
        }

        private Map<String, Object> object() throws IOException {
            Map<String, Object> m = new LinkedHashMap<>();
            i++;
            skip();
            if (peek() == '}') { i++; return m; }
            while (true) {
                skip();
                if (peek() != '"') throw bad("a key");
                String k = string();
                skip();
                if (peek() != ':') throw bad("':'");
                i++;
                m.put(k, value());
                skip();
                char c = peek();
                i++;
                if (c == '}') return m;
                if (c != ',') throw bad("',' or '}'");
            }
        }

        private List<Object> array() throws IOException {
            List<Object> a = new ArrayList<>();
            i++;
            skip();
            if (peek() == ']') { i++; return a; }
            while (true) {
                a.add(value());
                skip();
                char c = peek();
                i++;
                if (c == ']') return a;
                if (c != ',') throw bad("',' or ']'");
            }
        }

        private String string() throws IOException {
            StringBuilder b = new StringBuilder();
            i++;
            while (i < s.length()) {
                char c = s.charAt(i++);
                if (c == '"') return b.toString();
                if (c != '\\') { b.append(c); continue; }
                if (i >= s.length()) break;
                char e = s.charAt(i++);
                switch (e) {
                    case 'n': b.append('\n'); break;
                    case 't': b.append('\t'); break;
                    case 'r': b.append('\r'); break;
                    case 'b': b.append('\b'); break;
                    case 'f': b.append('\f'); break;
                    case 'u':
                        if (i + 4 > s.length()) throw bad("four hex digits");
                        try {
                            b.append((char) Integer.parseInt(s.substring(i, i + 4), 16));
                        } catch (NumberFormatException x) {
                            throw bad("four hex digits");
                        }
                        i += 4;
                        break;
                    default: b.append(e); // " \ /
                }
            }
            throw bad("a closing quote");
        }

        private Object number() throws IOException {
            int start = i;
            while (i < s.length() && "+-0123456789.eE".indexOf(s.charAt(i)) >= 0) i++;
            String n = s.substring(start, i);
            if (n.isEmpty()) throw bad("a value");
            try {
                if (n.indexOf('.') < 0 && n.indexOf('e') < 0 && n.indexOf('E') < 0) return Long.parseLong(n);
                return Double.parseDouble(n);
            } catch (NumberFormatException x) {
                throw bad("a number");
            }
        }

        private char peek() throws IOException {
            if (i >= s.length()) throw bad("more input");
            return s.charAt(i);
        }

        private void skip() {
            while (i < s.length() && Character.isWhitespace(s.charAt(i))) i++;
        }

        private IOException bad(String want) {
            return new IOException("bad JSON at " + i + ": want " + want);
        }
    }
}
