package dev.bmcreations.liveswap;

import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.nio.charset.StandardCharsets;

/**
 * A minimal HTTP/1.0 client over a plain socket. HttpURLConnection on Android obeys the app's
 * network security config, which blocks cleartext HTTP for an app targeting API 28 or later
 * unless the app opts in, and the runtime has to work in an app that never heard of liveswap.
 * A socket is not subject to that check. HTTP/1.0 keeps replies unchunked, and the server closes
 * the connection after each one.
 *
 * Two URL forms. http://host:port/path is a TCP socket and needs the app's INTERNET permission.
 * local://name/path is an abstract Unix socket, which loupe points at the extension with
 * `adb reverse localabstract:name tcp:port`; it needs no permission, so an unmodified debug build
 * works. Opening one needs android.net.LocalSocket, which Liveswap installs as LOCAL.
 *
 * No android.* here, so the host test runs it against the real server.
 */
final class Http {
    static final int CONNECT_TIMEOUT_MS = 5000;

    /** A reply: its status code and body. */
    static final class Reply {
        final int code;
        final byte[] body;

        Reply(int code, byte[] body) {
            this.code = code;
            this.body = body;
        }

        String text() {
            return new String(body, StandardCharsets.UTF_8);
        }
    }

    /** A connected stream pair. */
    interface Conn {
        InputStream in() throws IOException;

        OutputStream out() throws IOException;

        void close();
    }

    /** Opens an abstract Unix socket by name. Set by Liveswap on a device; null on the host. */
    interface LocalOpener {
        Conn open(String name, int readTimeoutMs) throws IOException;
    }

    static volatile LocalOpener LOCAL;

    private Http() {}

    static Reply get(String url, int readTimeoutMs) throws IOException {
        return request("GET", url, null, readTimeoutMs);
    }

    static Reply post(String url, byte[] body, int readTimeoutMs) throws IOException {
        return request("POST", url, body, readTimeoutMs);
    }

    /** Sends one request to an http:// or local:// URL and reads the whole reply. */
    static Reply request(String method, String url, byte[] body, int readTimeoutMs) throws IOException {
        boolean local = url.startsWith("local://");
        if (!local && !url.startsWith("http://")) throw new IOException("not an http:// or local:// URL: " + url);
        String rest = url.substring(local ? "local://".length() : "http://".length());
        int slash = rest.indexOf('/');
        String hostPort = slash < 0 ? rest : rest.substring(0, slash);
        String target = slash < 0 ? "/" : rest.substring(slash);
        if (hostPort.isEmpty()) throw new IOException("no host or socket name in " + url);

        Conn c = local ? openLocal(hostPort, readTimeoutMs) : openTcp(hostPort, url, readTimeoutMs);
        try {
            StringBuilder head = new StringBuilder();
            head.append(method).append(' ').append(target).append(" HTTP/1.0\r\n");
            head.append("Host: ").append(local ? "localhost" : hostPort).append("\r\n");
            if (body != null) {
                head.append("Content-Type: application/json\r\n");
                head.append("Content-Length: ").append(body.length).append("\r\n");
            }
            head.append("\r\n");
            OutputStream out = c.out();
            out.write(head.toString().getBytes(StandardCharsets.UTF_8));
            if (body != null) out.write(body);
            out.flush();
            return read(c.in());
        } finally {
            c.close();
        }
    }

    private static Conn openLocal(String name, int readTimeoutMs) throws IOException {
        LocalOpener o = LOCAL;
        if (o == null) throw new IOException("local:// needs a LocalSocket opener, and none is installed");
        return o.open(name, readTimeoutMs);
    }

    private static Conn openTcp(String hostPort, String url, int readTimeoutMs) throws IOException {
        String host = hostPort;
        int port = 80;
        int colon = hostPort.lastIndexOf(':');
        if (colon >= 0 && hostPort.indexOf(']') < colon) {
            host = hostPort.substring(0, colon);
            try {
                port = Integer.parseInt(hostPort.substring(colon + 1));
            } catch (NumberFormatException e) {
                throw new IOException("bad port in " + url);
            }
        }
        if (host.startsWith("[") && host.endsWith("]")) host = host.substring(1, host.length() - 1);
        final Socket s = new Socket();
        try {
            s.connect(new InetSocketAddress(host, port), CONNECT_TIMEOUT_MS);
            s.setSoTimeout(readTimeoutMs);
        } catch (IOException e) {
            try {
                s.close();
            } catch (IOException ignored) {
            }
            throw e;
        }
        return new Conn() {
            public InputStream in() throws IOException {
                return s.getInputStream();
            }

            public OutputStream out() throws IOException {
                return s.getOutputStream();
            }

            public void close() {
                try {
                    s.close();
                } catch (IOException ignored) {
                }
            }
        };
    }

    /** Reads a status line, headers and a body, which ends at Content-Length or at EOF. */
    static Reply read(InputStream in) throws IOException {
        String status = line(in);
        if (status == null) throw new IOException("connection closed before a status line");
        String[] parts = status.split(" ", 3);
        if (parts.length < 2 || !parts[0].startsWith("HTTP/")) throw new IOException("bad status line: " + status);
        int code;
        try {
            code = Integer.parseInt(parts[1]);
        } catch (NumberFormatException e) {
            throw new IOException("bad status line: " + status);
        }
        long length = -1;
        for (String h; (h = line(in)) != null && !h.isEmpty();) {
            int colon = h.indexOf(':');
            if (colon < 0) continue;
            String name = h.substring(0, colon).trim();
            String value = h.substring(colon + 1).trim();
            if (name.equalsIgnoreCase("Content-Length")) {
                try {
                    length = Long.parseLong(value);
                } catch (NumberFormatException e) {
                    throw new IOException("bad Content-Length: " + value);
                }
            } else if (name.equalsIgnoreCase("Transfer-Encoding") && !value.equalsIgnoreCase("identity")) {
                throw new IOException("unexpected Transfer-Encoding " + value + " on an HTTP/1.0 request");
            }
        }
        ByteArrayOutputStream buf = new ByteArrayOutputStream(length > 0 && length < (1 << 24) ? (int) length : 1024);
        byte[] chunk = new byte[8192];
        long left = length;
        while (left != 0) {
            int n = in.read(chunk, 0, left < 0 ? chunk.length : (int) Math.min(chunk.length, left));
            if (n < 0) {
                if (length >= 0) throw new IOException("body ended at " + buf.size() + " of " + length + " bytes");
                break;
            }
            buf.write(chunk, 0, n);
            if (left > 0) left -= n;
        }
        return new Reply(code, buf.toByteArray());
    }

    /** Reads one CRLF- or LF-terminated header line, or null at EOF before any byte. */
    private static String line(InputStream in) throws IOException {
        ByteArrayOutputStream b = new ByteArrayOutputStream();
        for (int c; (c = in.read()) != -1;) {
            if (c == '\n') {
                byte[] bytes = b.toByteArray();
                int n = bytes.length > 0 && bytes[bytes.length - 1] == '\r' ? bytes.length - 1 : bytes.length;
                return new String(bytes, 0, n, StandardCharsets.ISO_8859_1);
            }
            b.write(c);
            if (b.size() > 16384) throw new IOException("header line over 16 KiB");
        }
        return b.size() == 0 ? null : b.toString("ISO-8859-1");
    }
}
