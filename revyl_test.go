package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTunnelServesOnlyTheAppRoutes(t *testing.T) {
	s, err := NewServer(Config{Token: "tok", BuildCmd: "true", DataDir: t.TempDir(), Revyl: true,
		PollWindow: time.Second, BuildTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer s.tunnel.Close()
	if s.tunnelURL() != "http://"+s.tunnel.Addr().String() || !strings.HasPrefix(s.tunnelURL(), "http://127.0.0.1:") {
		t.Fatalf("tunnelURL %q", s.tunnelURL())
	}
	os.WriteFile(filepath.Join(s.patchesDir, "1-0.dylib"), []byte("patch"), 0o644)
	ts := httptest.NewServer(s.TunnelHandler())
	defer ts.Close()
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/seq", 200},
		{"GET", "/next?after=999999999999&wait=0", 0}, // long poll: any answer but 404
		{"POST", "/report", 204},
		{"GET", "/patches/1-0.dylib", 200},
		{"POST", "/launch-spec", 404},
		{"POST", "/apply", 404},
		{"GET", "/healthz", 404},
		{"POST", "/publish", 404},
		{"GET", "/shots/x.png", 404},
		{"GET", "/", 404},
		{"POST", "/seq", 404}, // a wrong method is a 404 too, not the main mux's 405
		{"DELETE", "/report", 404},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		var body io.Reader
		if c.method == "POST" {
			body = strings.NewReader(`{"event":"x","ok":true}`)
		}
		// A GET carries no body: the server notices a dropped long poll only once it has read it.
		req, _ := http.NewRequestWithContext(ctx, c.method, ts.URL+c.path, body)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		cancel()
		if err != nil {
			if c.want == 0 && ctx.Err() != nil {
				continue // still waiting on /next: served
			}
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
		resp.Body.Close()
		if c.want == 0 {
			if resp.StatusCode == 404 {
				t.Errorf("%s %s = 404", c.method, c.path)
			}
		} else if resp.StatusCode != c.want {
			t.Errorf("%s %s = %d, want %d", c.method, c.path, resp.StatusCode, c.want)
		}
	}
}

func TestNoTunnelWithoutRevyl(t *testing.T) {
	s, err := NewServer(Config{BuildCmd: "true", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if s.tunnel != nil || s.tunnelURL() != "" || s.loupe.tunnel != "" {
		t.Fatalf("tunnel %v %q %q", s.tunnel, s.tunnelURL(), s.loupe.tunnel)
	}
}

func TestRegisterSendsTheTunnelURL(t *testing.T) {
	for _, tunnel := range []string{"http://127.0.0.1:40001", ""} {
		var got map[string]any
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			json.NewDecoder(r.Body).Decode(&got)
		}))
		c := newLoupeClient(ts.URL, "tok")
		c.tunnel = tunnel
		if err := c.register("127.0.0.1:18492", "liveswap"); err != nil {
			t.Fatal(err)
		}
		ts.Close()
		v, ok := got["tunnelUrl"]
		if tunnel == "" && ok {
			t.Errorf("tunnelUrl %v with the listener off", v)
		}
		if tunnel != "" && v != tunnel {
			t.Errorf("tunnelUrl = %v, want %s", v, tunnel)
		}
		if got["url"] != "http://127.0.0.1:18492" {
			t.Errorf("url = %v", got["url"])
		}
	}
}

// TestServeRegistersAndClosesTheTunnel runs serve as main does: the registration carries the
// tunnel listener's URL, the listener answers while serving and is closed after.
func TestServeRegistersAndClosesTheTunnel(t *testing.T) {
	var got map[string]any
	lts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			json.NewDecoder(r.Body).Decode(&got)
		}
	}))
	defer lts.Close()
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", BuildCmd: "true", DataDir: t.TempDir(), Revyl: true})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, s, ln, t.Logf) }()
	tu := s.tunnelURL()
	var resp *http.Response
	for i := 0; i < 50; i++ {
		if resp, err = http.Get(tu + "/seq"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("tunnel /seq: %v %v", resp, err)
	}
	resp.Body.Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got["tunnelUrl"] != tu {
		t.Errorf("registered tunnelUrl %v, want %s", got["tunnelUrl"], tu)
	}
	if _, err := net.DialTimeout("tcp", strings.TrimPrefix(tu, "http://"), time.Second); err == nil {
		t.Error("tunnel listener still open after shutdown")
	}
}

func revylSpec(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req, _ := http.NewRequest("POST", "/launch-spec", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.handleLaunchSpec(w, req)
	return w
}

func TestRevylLaunchSpecAnswersArgsAndRecordsTheLaunch(t *testing.T) {
	s, err := NewServer(Config{BuildCmd: "true", DataDir: t.TempDir(), SrcDir: t.TempDir(), Revyl: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.tunnel.Close()
	w := revylSpec(t, s, `{"target":"revyl:S1","platform":"revyl-ios","package":"com.example.app","iosVersion":"27.0"}`)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var ans struct {
		Args   []string `json:"args"`
		Tunnel bool     `json:"tunnel"`
		Env    any      `json:"env"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil {
		t.Fatal(err)
	}
	want := []string{"-LiveswapServer", s.tunnelURL(), "-LiveswapLaunch", s.currentLaunch()}
	if strings.Join(ans.Args, " ") != strings.Join(want, " ") || !ans.Tunnel || ans.Env != nil || s.currentLaunch() == "" {
		t.Fatalf("answer %s, want args %q", w.Body, want)
	}
	if l, ok := s.launchRecorded(); !ok || l != (launchRecord{Target: "revyl:S1", Platform: "revyl-ios", Package: "com.example.app"}) {
		t.Errorf("launch = %+v %v", l, ok)
	}
	// Nothing was built: SrcDir has no scripts.
	if ents, _ := os.ReadDir(filepath.Join(s.cfg.DataDir, "launch")); len(ents) != 0 {
		t.Errorf("built %v", ents)
	}
}

func TestRevylLaunchSpecDeclines(t *testing.T) {
	on, err := NewServer(Config{BuildCmd: "true", DataDir: t.TempDir(), Revyl: true})
	if err != nil {
		t.Fatal(err)
	}
	defer on.tunnel.Close()
	off, err := NewServer(Config{BuildCmd: "true", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		s    *Server
		pkg  string
		why  string
	}{
		{"no tunnel listener", off, "com.example.app", "-revyl=false"},
		{"Apple's app", on, "com.apple.Preferences", "Apple's own app"},
	} {
		w := revylSpec(t, c.s, `{"target":"revyl:S1","platform":"revyl-ios","package":"`+c.pkg+`","iosVersion":"27.0"}`)
		if w.Code != 204 || !strings.Contains(w.Header().Get("X-Liveswap-Declined"), c.why) {
			t.Errorf("%s: %d %q", c.name, w.Code, w.Header().Get("X-Liveswap-Declined"))
		}
		if _, ok := c.s.launchRecorded(); ok {
			t.Errorf("%s: recorded a declined launch", c.name)
		}
	}
	if w := revylSpec(t, on, `{"platform":"tvos"}`); w.Code != 204 {
		t.Errorf("unknown platform: %d", w.Code)
	}
}

func TestStaleLoaderOnRevyl(t *testing.T) {
	for _, tc := range []struct {
		launch string
		stale  bool
	}{{"new", false}, {"old", true}, {"", false}} {
		s := &Server{}
		s.launched("", "new", launchRecord{Platform: "revyl-ios", Package: "com.x"})
		if got := s.staleLoader(tc.launch, "") != ""; got != tc.stale {
			t.Errorf("launch %q: stale %v", tc.launch, got)
		}
	}
}

func TestRevylRefusesTheRebuild(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	g.s.recordLaunch(launchSpecRequest{Target: "revyl:S1", Platform: "revyl-ios", Package: "com.example.app"})
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "revyl:S1")
	if code != 409 || out["code"] != "needsUpload" || !strings.Contains(out["error"].(string), "/api/install?target=revyl:") {
		t.Fatalf("%d %v", code, out)
	}
	if got := calls(t, dir); strings.Join(got, " ") != "patch" || len(g.loupe.installs) != 0 || len(g.loupe.inputs) != 0 {
		t.Errorf("builder runs %v, installs %d, inputs %v", got, len(g.loupe.installs), g.loupe.inputs)
	}
}

func TestRevylRefusesTheBootstrap(t *testing.T) {
	src, dir, stub := t.TempDir(), t.TempDir(), t.TempDir()
	mkfile(t, filepath.Join(src, "ios", "builder", "watch.py"), stubWatch)
	container := filepath.Join(dir, "ios", "Porchlight.xcodeproj")
	mkfile(t, filepath.Join(container, "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\n")
	fakeXcode(t, []string{"Porchlight"}, map[string][]map[string]any{
		"Porchlight": {target("Porchlight", "com.example.porchlight", appType, nil)},
	}, false)
	t.Setenv("STUB_DIR", stub)
	t.Setenv("STUB_MACHO", mkfile(t, filepath.Join(stub, "Porchlight"), string(machO(hostCPU(), [16]byte{0xb0, 0x07}))))

	g := newProjectRig(t, src)
	g.s.relaunch()
	g.s.recordLaunch(launchSpecRequest{Target: "revyl:S1", Platform: "revyl-ios", Package: "com.example.porchlight"})
	report(g, `{"event":"baseline","ok":true,"uuids":["00000000-0000-0000-0000-000000000001"]}`)
	stop := g.app(t, patchOK)
	defer stop()
	waitPolling(t, g)
	code, out := applyTo(t, g, "target=revyl:S1&project="+url.QueryEscape(dir), nil)
	if code != 409 || out["code"] != "needsUpload" || out["fallback"] != "bootstrap" || out["reason"] == nil {
		t.Fatalf("%d %v", code, out)
	}
	for _, l := range logLines(t, filepath.Join(stub, "calls.log")) {
		if l != "prewarm" && l != "" {
			t.Errorf("built %q", l)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".build", "liveswap", "baseline-iphonesimulator.args")); err == nil {
		t.Error("wrote the baseline args")
	}
	if len(g.loupe.installs) != 0 || len(g.loupe.inputs) != 0 {
		t.Errorf("installs %d, inputs %v", len(g.loupe.installs), g.loupe.inputs)
	}
}

// An app built by hand with LIVESWAP_EMBED_LOADER=1 baseline.sh and installed hot-swaps in project
// mode: what that run leaves in .build/liveswap passes the bootstrap check.
func TestRevylHotSwapsTheUploadedBuild(t *testing.T) {
	src, dir, stub := t.TempDir(), t.TempDir(), t.TempDir()
	mkfile(t, filepath.Join(src, "ios", "builder", "watch.py"), stubWatch)
	container := filepath.Join(dir, "ios", "Porchlight.xcodeproj")
	mkfile(t, filepath.Join(container, "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\n")
	fakeXcode(t, []string{"Porchlight"}, map[string][]map[string]any{
		"Porchlight": {target("Porchlight", "com.example.porchlight", appType, nil)},
	}, false)
	t.Setenv("STUB_DIR", stub)
	// baseline.sh's output: its arguments as given (a relative project, a build setting), the
	// snapshot, the flags and the app with the loader in Frameworks/.
	base := filepath.Join(dir, ".build", "liveswap")
	mkfile(t, filepath.Join(base, "baseline-iphonesimulator.args"),
		`["-project","ios/Porchlight.xcodeproj","-scheme","Porchlight","IPHONEOS_DEPLOYMENT_TARGET=27.0"]`)
	mkdir(t, filepath.Join(base, "baseline-iphonesimulator"))
	mkfile(t, filepath.Join(base, "flags-iphonesimulator.txt"), "-Onone\n")
	app := filepath.Join(base, "dd-iphonesimulator", "Build", "Products", "Debug-iphonesimulator", "Porchlight.app")
	exe, dylib := [16]byte{0xe1}, [16]byte{0xd1}
	mkfile(t, filepath.Join(app, "Porchlight"), string(machO(hostCPU(), exe)))
	mkfile(t, filepath.Join(app, "Porchlight.debug.dylib"), string(machO(hostCPU(), dylib)))
	mkfile(t, filepath.Join(app, "Frameworks", "liveswap_loader.dylib"), "loader")

	g := newProjectRig(t, src)
	g.s.relaunch()
	g.s.recordLaunch(launchSpecRequest{Target: "revyl:S1", Platform: "revyl-ios", Package: "com.example.porchlight"})
	report(g, `{"event":"baseline","ok":true,"uuids":["`+uuidString(exe)+`","`+uuidString(dylib)+`"]}`)
	stop := g.app(t, patchOK)
	defer stop()
	waitPolling(t, g)
	code, out := applyTo(t, g, "target=revyl:S1&project="+url.QueryEscape(dir), nil)
	if code != 200 || out["fallback"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	var builds []string
	for _, l := range logLines(t, filepath.Join(stub, "calls.log")) {
		if l != "prewarm" && l != "" {
			builds = append(builds, l)
		}
	}
	if strings.Join(builds, ",") != "patch" {
		t.Fatalf("builds %q", builds)
	}
	if len(g.loupe.installs) != 0 {
		t.Errorf("installs %d", len(g.loupe.installs))
	}
}
