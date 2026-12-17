package dev.bmcreations.liveswap;

import java.nio.charset.StandardCharsets;

/**
 * Runs the runtime's Poller and Http on the host JDK, for runtime_host_test.go.
 *   HostPoll <base> <requests> <retryMs> [<target>]
 * Polls until it has sent <requests> GETs to /next, prints "APPLY <seq> <notice>" for each
 * notice it is handed and POSTs a patch report for it to /report, as Liveswap.apply does, with
 * the target when one is given, as Liveswap.report does. With LIVESWAP_HOSTPOLL_PILL=1 it asks
 * for the edit pill and prints "PILL <state> <ttlMs> <line>", or "PILL none", for each it is handed.
 */
public final class HostPoll {
    public static void main(String[] args) throws Exception {
        if ("spinner".equals(args[0])) {
            checkSpinner();
            return;
        }
        final String base = args[0];
        final String target = args.length > 3 ? args[3] : "";
        Poller p = new Poller(base, target, new Poller.Applier() {
            @Override
            public void apply(String notice, long seq) {
                System.out.println("APPLY " + seq + " " + (notice.length() > 120 ? notice.substring(0, 120) + "... (" + notice.length() + " chars)" : notice));
                String report = "{\"event\":\"patch\",\"seq\":" + seq + ",\"ok\":true,\"bytes\":" + notice.length()
                        + (target.isEmpty() ? "" : ",\"target\":\"" + target + "\"") + "}";
                try {
                    Http.Reply r = Http.post(base + "/report", report.getBytes(StandardCharsets.UTF_8), Poller.READ_TIMEOUT_MS);
                    System.out.println("REPORT " + r.code);
                } catch (Exception e) {
                    System.out.println("REPORT failed " + e);
                }
            }
        }, new Poller.Log() {
            @Override
            public void i(String msg) {
                System.out.println("I " + msg);
            }

            @Override
            public void w(String msg) {
                System.out.println("W " + msg);
            }
        });
        if ("1".equals(System.getenv("LIVESWAP_HOSTPOLL_PILL"))) {
            p.pill = new Pill.Shower() {
                @Override
                public void show(Pill pill) {
                    System.out.println(pill == null ? "PILL none" : "PILL " + pill.state + " " + pill.ttlMs + " " + pill.line());
                }
            };
        }
        p.retryMs = Long.parseLong(args[2]);
        p.poll(Long.parseLong(args[1]));
        System.out.println("DONE seq=" + p.seq);
    }

    // A spinning ring commits a frame even when the app itself is idle.
    private static void checkSpinner() {
        final StringBuilder changes = new StringBuilder();
        Pill.Spinner ring = new Pill.Spinner() {
            @Override void spin(boolean on) { changes.append(on ? "+" : "-"); }
        };
        ring.working(true);
        ring.waiting(true);
        ring.working(true); // a delayed working label arrives during the wait
        if (!changes.toString().equals("+-")) throw new AssertionError("still drawing: " + changes);
        ring.waiting(false);
        ring.waiting(true);
        ring.working(false); // hidden before the wait ends
        ring.waiting(false);
        if (!changes.toString().equals("+-+-")) throw new AssertionError("hidden ring: " + changes);
        ring.waiting(true);
        ring.working(true); // first shown during the wait
        if (!changes.toString().equals("+-+-")) throw new AssertionError("started early: " + changes);
        ring.waiting(false);
        if (!changes.toString().equals("+-+-+")) throw new AssertionError("never resumed: " + changes);
    }
}
