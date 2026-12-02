package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain runs main() itself when a test starts this binary with LIVESWAP_TEST_MAIN=1, with
// the arguments in LIVESWAP_TEST_ARGS split on \x1f.
func TestMain(m *testing.M) {
	if os.Getenv("LIVESWAP_TEST_MAIN") == "1" {
		os.Args = append([]string{"liveswap"}, strings.Split(os.Getenv("LIVESWAP_TEST_ARGS"), "\x1f")...)
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type loupeCall struct {
	Method, URI, Auth string
	Body              map[string]any
}

// extLoupe is loupe's /api/extensions, recording each call.
type extLoupe struct {
	mu    sync.Mutex
	calls []loupeCall
}

func (l *extLoupe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := loupeCall{Method: r.Method, URI: r.URL.RequestURI(), Auth: r.Header.Get("Authorization")}
	b, _ := io.ReadAll(r.Body)
	json.Unmarshal(b, &c.Body)
	l.mu.Lock()
	l.calls = append(l.calls, c)
	l.mu.Unlock()
	w.Write([]byte(`{"ok":true}`))
}

func (l *extLoupe) snapshot() []loupeCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]loupeCall(nil), l.calls...)
}

func TestSIGTERMDeregisters(t *testing.T) {
	el := &extLoupe{}
	lts := httptest.NewServer(el)
	defer lts.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^$")
	cmd.Env = append(os.Environ(), "LIVESWAP_TEST_MAIN=1", "LOUPE_TOKEN=tok", "LIVESWAP_TEST_ARGS="+strings.Join([]string{
		"-addr", "127.0.0.1:0", "-loupe", lts.URL, "-data-dir", t.TempDir(), "-src", t.TempDir()}, "\x1f"))
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer cmd.Process.Kill()

	// Registered before serving: the first call is the registration, and its url answers.
	var reg loupeCall
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if cs := el.snapshot(); len(cs) > 0 {
			reg = cs[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no registration; output:\n%s", out.String())
		}
	}
	if reg.Method != "POST" || reg.URI != "/api/extensions" || reg.Auth != "Bearer tok" || reg.Body["name"] != "liveswap" || reg.Body["launch"] != true {
		t.Fatalf("registration %+v", reg)
	}
	if sec, _ := reg.Body["proxySecret"].(string); !regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`).MatchString(sec) {
		t.Fatalf("proxySecret %q: want 32 bytes, base64url, no padding", sec)
	}
	resp, err := http.Get(reg.Body["url"].(string) + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	start := time.Now()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit: %v; output:\n%s", err, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("still running 10 s after SIGTERM; output:\n%s", out.String())
	}
	t.Logf("exited %s after SIGTERM", time.Since(start).Round(time.Millisecond))
	cs := el.snapshot()
	last := cs[len(cs)-1]
	if last.Method != "DELETE" || last.URI != "/api/extensions?name=liveswap" || last.Auth != "Bearer tok" {
		t.Fatalf("calls %+v: want the last to be the DELETE", cs)
	}
}

// serve renews the registration until it stops, and never after the DELETE.
func TestServeStopsRenewingBeforeDeregistering(t *testing.T) {
	old := registerEvery
	registerEvery = 5 * time.Millisecond
	t.Cleanup(func() { registerEvery = old })
	el := &extLoupe{}
	lts := httptest.NewServer(el)
	defer lts.Close()
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", ProxySecret: "s3cr3t-s3cr3t-s3cr3t-s3cr3t-s3cr3t", DataDir: t.TempDir(), SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, s, ln, t.Logf) }()
	for el.posts() < 3 {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // ten renewal periods
	cs := el.snapshot()
	if last := cs[len(cs)-1]; last.Method != "DELETE" {
		t.Fatalf("a call after the DELETE: %+v", last)
	}
	if cs[0].Body["proxySecret"] != "s3cr3t-s3cr3t-s3cr3t-s3cr3t-s3cr3t" {
		t.Fatalf("registration %+v", cs[0])
	}
}

func (l *extLoupe) posts() int {
	n := 0
	for _, c := range l.snapshot() {
		if c.Method == "POST" {
			n++
		}
	}
	return n
}

func TestServeWithoutLoupe(t *testing.T) {
	s, err := NewServer(Config{LoupeURL: "http://127.0.0.1:1", Token: "tok", DataDir: t.TempDir(), SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var logged []string
	logf := func(f string, a ...any) {
		mu.Lock()
		logged = append(logged, fmt.Sprintf(f, a...))
		mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, s, ln, logf) }()
	var resp *http.Response
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if resp, err = http.Get("http://" + ln.Addr().String() + "/healthz"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("healthz %d", resp.StatusCode)
	}
	cancel()
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logged) == 0 || !strings.Contains(logged[0], "registering with loupe") || !strings.Contains(logged[0], "serving anyway") {
		t.Fatalf("log %q", logged)
	}
}
