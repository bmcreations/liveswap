package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// javaTool is bin/<name> under JAVA_HOME, or <name> on PATH, or "".
func javaTool(name string) string {
	if home := os.Getenv("JAVA_HOME"); home != "" {
		if p := filepath.Join(home, "bin", name); fileExists(p) {
			return p
		}
	}
	p, _ := exec.LookPath(name)
	return p
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// buildHostPoll compiles the runtime's Http and Poller, which use no android.*,
// with hosttest/HostPoll.java for the host JDK, and returns the class directory.
func buildHostPoll(t *testing.T) (java, classes string) {
	t.Helper()
	javac, java := javaTool("javac"), javaTool("java")
	if javac == "" || java == "" {
		t.Skip("no javac and java: set JAVA_HOME to a JDK to test the Android runtime's poll loop")
	}
	src := filepath.Join("android", "runtime", "src", "dev", "bmcreations", "liveswap")
	classes = t.TempDir()
	cmd := exec.Command(javac, "-d", classes,
		filepath.Join(src, "Http.java"), filepath.Join(src, "Poller.java"), filepath.Join(src, "Pill.java"),
		filepath.Join("android", "runtime", "hosttest", "dev", "bmcreations", "liveswap", "HostPoll.java"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("javac: %v\n%s", err, out)
	}
	return java, classes
}

// startHostPoll runs HostPoll against base until it has sent requests GETs to
// /next, as the app launched on target ("" for none). wait returns its output
// once it exits.
func startHostPoll(t *testing.T, java, classes, base string, requests int, target string) (wait func() string) {
	t.Helper()
	return startHostPollWith(t, java, classes, base, requests, target, nil, &lockedBuf{})
}

// lockedBuf is HostPoll's output, which a test may read while HostPoll runs.
type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitLine waits for the n-th output line (counting from 1) that starts with prefix.
func (b *lockedBuf) waitLine(t *testing.T, prefix string, n int) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		seen := 0
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, prefix) {
				seen++
			}
		}
		if seen >= n {
			return
		}
	}
	t.Fatalf("no line %d starting %q in:\n%s", n, prefix, b.String())
}

func startHostPollWith(t *testing.T, java, classes, base string, requests int, target string, env []string, out *lockedBuf) (wait func() string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	args := []string{"-cp", classes, "dev.bmcreations.liveswap.HostPoll", base, fmt.Sprint(requests), "10"}
	if target != "" {
		args = append(args, target)
	}
	cmd := exec.CommandContext(ctx, java, args...)
	cmd.Stdout, cmd.Stderr = out, out
	if env != nil {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	return func() string {
		defer cancel()
		err := cmd.Wait()
		t.Logf("HostPoll:\n%s", out.String())
		if err != nil {
			t.Fatalf("HostPoll: %v", err)
		}
		return out.String()
	}
}

func applied(out string) []string {
	var seqs []string
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "APPLY" {
			seqs = append(seqs, f[1])
		}
	}
	return seqs
}

// The runtime starts at the server's /seq, so a notice published before it
// started is not applied, and takes the next one, with a report /apply sees.
func TestRuntimePollsTheRealServer(t *testing.T) {
	java, classes := buildHostPoll(t)
	g := newRig(t, "true")
	old := g.s.nextSeq()
	g.s.publish(map[string]any{"seq": float64(old), "classes": []any{map[string]any{"name": "Old", "file": "old.dex"}}})

	wait := startHostPoll(t, java, classes, g.ts.URL, 1, "")
	for i := 0; i < 1000 && !g.s.polling(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !g.s.polling() {
		t.Fatal("the runtime never polled /next")
	}
	seq := g.s.nextSeq()
	reports, done := g.s.expectReport(seq)
	defer done()
	// Over 2 KiB, so the reply is more than one read of the socket.
	var classesList []any
	for i := 0; i < 60; i++ {
		classesList = append(classesList, map[string]any{"name": fmt.Sprintf("com.example.Screen%dKt", i), "file": fmt.Sprintf("%d-%d.dex", seq, i)})
	}
	g.s.publish(map[string]any{"seq": float64(seq), "classes": classesList})
	select {
	case rep := <-reports:
		if rep["ok"] != true {
			t.Errorf("report %v", rep)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no patch report reached the server")
	}
	out := wait()
	if got, want := applied(out), []string{fmt.Sprint(seq)}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("applied %v, want %v (the notice published before start, %d, must not apply)", got, want, old)
	}
	if !strings.Contains(out, fmt.Sprintf("I start: GET /seq = %d;", old)) {
		t.Errorf("the runtime did not start at /seq = %d", old)
	}
	if !strings.Contains(out, "REPORT 204") {
		t.Error("the report POST did not get the server's 204")
	}
}

// step is one request the scripted server expects, and what it answers.
type step struct {
	req   string // "GET /next?after=10"
	code  int
	body  string
	raw   string // when set, written as the whole reply on the bare connection
	check func(body string) error
}

// runScript runs HostPoll, as the app launched on target, against a server that
// expects steps in order and answers 599 to anything else. It returns the
// requests it got, the problems it saw and HostPoll's output.
func runScript(t *testing.T, java, classes string, steps []step, target string) (got, problems []string, out string) {
	t.Helper()
	var mu sync.Mutex
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(bytes.Buffer)
		body.ReadFrom(r.Body)
		req := r.Method + " " + r.URL.RequestURI()
		mu.Lock()
		i := len(got)
		got = append(got, req)
		if r.Proto != "HTTP/1.0" {
			problems = append(problems, fmt.Sprintf("request %d (%s) is %s", i, req, r.Proto))
		}
		mu.Unlock()
		if i >= len(steps) || steps[i].req != req {
			w.WriteHeader(599)
			return
		}
		s := steps[i]
		if s.check != nil {
			if err := s.check(body.String()); err != nil {
				mu.Lock()
				problems = append(problems, err.Error())
				mu.Unlock()
			}
		}
		if s.raw != "" {
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			buf.WriteString(s.raw)
			buf.Flush()
			conn.Close()
			return
		}
		w.WriteHeader(s.code)
		w.Write([]byte(s.body))
	}))
	defer ts.Close()

	nexts := 0
	for _, s := range steps {
		if strings.HasPrefix(s.req, "GET /next") {
			nexts++
		}
	}
	out = startHostPoll(t, java, classes, ts.URL, nexts, target)()
	mu.Lock()
	defer mu.Unlock()
	return got, problems, out
}

// The poll loop retries a failed /seq, re-reads /seq after a 204, skips a
// reply it cannot use, and polls from 0 when the counter went back, which is
// a restarted server.
func TestRuntimePollerRecovers(t *testing.T) {
	java, classes := buildHostPoll(t)
	report := func(seq string) func(string) error {
		return func(b string) error {
			if !strings.Contains(b, `"seq":`+seq+",") || !strings.Contains(b, `"event":"patch"`) {
				return fmt.Errorf("report %s is not for seq %s", b, seq)
			}
			return nil
		}
	}
	steps := []step{
		{req: "GET /seq", code: 500, body: "down"},
		// A seq too big for a long: Long.parseLong throws, which is no IOException.
		{req: "GET /seq", code: 200, body: `{"seq":99999999999999999999}`},
		{req: "GET /seq", code: 200, body: `{"seq":10}`},
		{req: "GET /next?after=10", code: 204},
		{req: "GET /seq", code: 200, body: `{"seq":10}`},
		{req: "GET /next?after=10", code: 200, body: `not json`},
		{req: "GET /next?after=10", code: 200, body: `{"classes":[],"seq":99999999999999999999}`},
		// A chunked reply, which an HTTP/1.0 request must not get.
		{req: "GET /next?after=10", raw: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n9\r\n{\"seq\":11}\r\n0\r\n\r\n"},
		// Not newer than the runtime's seq.
		{req: "GET /next?after=10", code: 200, body: `{"classes":[],"seq":10}`},
		// A nested "seq" before the top-level one, and a body that ends at EOF with no Content-Length.
		{req: "GET /next?after=10", raw: "HTTP/1.0 200 OK\r\nContent-Type: application/json\r\n\r\n" + `{"classes":[{"file":"a.dex","name":"A","seq":999}],"seq":11}`},
		{req: "POST /report", code: 204, check: report("11")},
		{req: "GET /next?after=11", code: 204},
		{req: "GET /seq", code: 200, body: `{"seq":3}`},
		{req: "GET /next?after=0", code: 200, body: `{"classes":[],"seq":3}`},
		{req: "POST /report", code: 204, check: report("3")},
	}
	got, problems, out := runScript(t, java, classes, steps, "")
	var want []string
	for _, s := range steps {
		want = append(want, s.req)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range problems {
		t.Error(p)
	}
	if a := applied(out); strings.Join(a, ",") != "11,3" {
		t.Errorf("applied %v, want [11 3]", a)
	}
	for _, w := range []string{
		"W GET /seq: java.io.IOException: GET /seq answered 500",
		`W GET /seq: java.lang.NumberFormatException: For input string: "99999999999999999999"`,
		"W poll: java.io.IOException: no top-level seq in not json",
		`W poll: java.lang.NumberFormatException: For input string: "99999999999999999999"`,
		"W poll: java.io.IOException: unexpected Transfer-Encoding chunked",
		"W poll: java.io.IOException: GET /next?after=10 answered seq 10",
		"I server counter 3 is below 11: it restarted, polling from 0",
		"DONE seq=3",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q", w)
		}
	}
}

// An app launched with a target sends it, URL-encoded, on /next and in its
// reports, so the server can turn away an app attached on another device.
func TestRuntimeSendsItsTarget(t *testing.T) {
	java, classes := buildHostPoll(t)
	const target = "avd:Pixel_7a_API_36"
	steps := []step{
		{req: "GET /seq", code: 200, body: `{"seq":10}`},
		{req: "GET /next?after=10&target=avd%3APixel_7a_API_36", code: 200, body: `{"classes":[],"seq":11}`},
		{req: "POST /report", code: 204, check: func(b string) error {
			if !strings.Contains(b, `"target":"`+target+`"`) {
				return fmt.Errorf("report %s lacks target %s", b, target)
			}
			return nil
		}},
	}
	got, problems, out := runScript(t, java, classes, steps, target)
	var want []string
	for _, s := range steps {
		want = append(want, s.req)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range problems {
		t.Error(p)
	}
	if a := applied(out); strings.Join(a, ",") != "11" {
		t.Errorf("applied %v, want [11]", a)
	}
}

// A port out of range, which attach.sh's server check lets through, makes
// InetSocketAddress throw IllegalArgumentException. On a device the poll
// thread dying of it would reach the app's uncaught handler, so the loop has
// to log it and retry like any failed /seq.
func TestRuntimePollerSurvivesABadPort(t *testing.T) {
	java, classes := buildHostPoll(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, java, "-cp", classes, "dev.bmcreations.liveswap.HostPoll", "http://127.0.0.1:99999", "1", "10")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var lines []string
	retries := 0
	sc := bufio.NewScanner(stdout)
	for retries < 3 && sc.Scan() {
		l := sc.Text()
		lines = append(lines, l)
		if strings.HasPrefix(l, "W GET /seq: ") && strings.Contains(l, "port out of range") {
			retries++
		}
	}
	cmd.Process.Kill()
	err = cmd.Wait()
	if retries < 3 {
		t.Fatalf("HostPoll ended (%v) after %d retries of a bad port, want it still retrying; output:\n%s", err, retries, strings.Join(lines, "\n"))
	}
}

// build.sh compiles the runtime against android.jar and dexes it, when an SDK
// with a platform and build-tools is installed.
func TestRuntimeBuilds(t *testing.T) {
	out := t.TempDir()
	b, err := exec.Command(filepath.Join("android", "runtime", "build.sh"), out).CombinedOutput()
	if err != nil {
		if bytes.Contains(b, []byte("build.sh: no SDK")) || bytes.Contains(b, []byte("build.sh: no javac")) {
			t.Skipf("%s", b)
		}
		t.Fatalf("build.sh: %v\n%s", err, b)
	}
	dex, err := os.ReadFile(filepath.Join(out, "liveswap_runtime.dex"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(dex, []byte("dex\n")) {
		t.Fatalf("not a dex file: % x", dex[:min(8, len(dex))])
	}
	// The agent loads this class and registers this native on it.
	for _, s := range []string{"Ldev/bmcreations/liveswap/Liveswap;", "redefine", "start"} {
		if !bytes.Contains(dex, []byte(s)) {
			t.Errorf("the dex has no %q", s)
		}
	}
}

// The runtime asks for the edit pill and is handed each one, and a patch's pill null reaches it
// before the patch does, so the pill is off the screen when the patch lands.
func TestRuntimeShowsThePill(t *testing.T) {
	java, classes := buildHostPoll(t)
	g, ftx := newTxRig(t, "true")
	out := &lockedBuf{}
	wait := startHostPollWith(t, java, classes, g.ts.URL, 6, "avd:x", []string{"LIVESWAP_HOSTPOLL_PILL=1"}, out)
	out.waitLine(t, "PILL none", 1)

	ftx.post("claude", "s1", "")
	out.waitLine(t, "PILL working ", 1) // its ttlMs is a 90 s lease less what has passed, so not fixed

	// /apply holds the pill from publish until settle.
	g.s.holdPill(g.s.newest(), true)
	seq := g.s.nextSeq()
	g.s.publish(map[string]any{"seq": float64(seq), "classes": []any{map[string]any{"name": "A", "file": "a.dex"}}})
	out.waitLine(t, "APPLY", 1)
	g.s.holdPill(g.s.newest(), false)
	out.waitLine(t, "PILL working", 2)

	ftx.del("claude", "s1", "done", "0.4 s")
	out.waitLine(t, "PILL done 4000 Updated in 0.4 s", 1)
	out.waitLine(t, "PILL none", 3) // dropped 5 s after the close (300 ms in the fake)
	got := wait()

	var last string
	for _, l := range strings.Split(got, "\n") {
		if strings.HasPrefix(l, "APPLY") {
			if last != "PILL none" {
				t.Fatalf("the patch reached the app after %q, not after the pill was hidden", last)
			}
			break
		}
		if strings.HasPrefix(l, "PILL") {
			last = l
		}
	}
	if !strings.Contains(got, "Claude is making changes…") {
		t.Errorf("working pill text lost on the way: %s", got)
	}
}

func TestRuntimeSpinnerStopsWhileWaitingForQuiet(t *testing.T) {
	java, classes := buildHostPoll(t)
	cmd := exec.Command(java, "-cp", classes, "dev.bmcreations.liveswap.HostPoll", "spinner")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("spinner: %v\n%s", err, out)
	}
}
