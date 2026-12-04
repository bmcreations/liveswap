package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var fakePNG = append([]byte("\x89PNG\r\n\x1a\n"), 1, 2, 3)

type fakeLoupe struct {
	mu      sync.Mutex
	headers []http.Header
	paths   []string
	shots   [][]byte      // served in order, the last one repeated
	next    func() []byte // when set, makes every screenshot
	noTree  bool          // /api/ui answers 501, as for a physical iPhone

	installs    [][]byte                    // /api/install bodies
	installQs   []string                    // their queries
	installFail int                         // when set, /api/install answers this status
	inputs      []map[string]any            // /api/input actions, in order
	onLaunch    func(action map[string]any) // the app's side of a launch, run after loupe answers
}

func (f *fakeLoupe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.headers = append(f.headers, r.Header.Clone())
	f.paths = append(f.paths, r.URL.String())
	f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		http.Error(w, "no", 401)
		return
	}
	switch r.URL.Path {
	case "/api/screenshot":
		f.mu.Lock()
		if f.next != nil {
			b := f.next()
			f.mu.Unlock()
			w.Write(b)
			return
		}
		shots := f.shots
		if len(shots) > 1 {
			f.shots = shots[1:]
		}
		f.mu.Unlock()
		if len(shots) > 0 {
			w.Write(shots[0])
			return
		}
		w.Write(fakePNG)
	case "/api/ui":
		if f.noTree {
			http.Error(w, `{"error":"target has no view hierarchy"}`, 501)
			return
		}
		w.Write([]byte(`{"nodes":[{"text":"hi"}]}`))
	case "/api/install":
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.installs = append(f.installs, b)
		f.installQs = append(f.installQs, r.URL.RawQuery)
		fail := f.installFail
		f.mu.Unlock()
		if fail != 0 {
			http.Error(w, `{"error":"INSTALL_FAILED_INSUFFICIENT_STORAGE"}`, fail)
			return
		}
		w.Write([]byte(`{"ok":true,"package":"com.example.app"}`))
	case "/api/input":
		var a map[string]any
		json.NewDecoder(r.Body).Decode(&a)
		f.mu.Lock()
		f.inputs = append(f.inputs, a)
		onLaunch := f.onLaunch
		f.mu.Unlock()
		if a["action"] == "launch" {
			w.Write([]byte(`{"ok":true,"with":[{"name":"liveswap","pid":4321,"attached":true}]}`))
			if onLaunch != nil {
				go onLaunch(a)
			}
			return
		}
		w.Write([]byte(`{"ok":true}`))
	default:
		http.NotFound(w, r)
	}
}

func writeBuilder(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "build.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

type rig struct {
	s     *Server
	ts    *httptest.Server
	loupe *fakeLoupe
}

func newRig(t *testing.T, build string) *rig {
	t.Helper()
	fl := &fakeLoupe{}
	lts := httptest.NewServer(fl)
	t.Cleanup(lts.Close)
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", BuildCmd: build, BuildDir: t.TempDir(), DataDir: t.TempDir(),
		BuildTimeout: 5 * time.Second, ReportTimeout: 600 * time.Millisecond, PollWindow: time.Second, SettleTimeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &rig{s: s, ts: ts, loupe: fl}
}

// app plays the debug app: it polls /next and answers each patch with reply(seq).
func (g *rig) app(t *testing.T, reply func(seq int64) string) (stop func()) {
	done := make(chan struct{})
	cctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var after int64
		for {
			select {
			case <-done:
				return
			default:
			}
			req, _ := http.NewRequestWithContext(cctx, "GET", fmt.Sprintf("%s/next?after=%d", g.ts.URL, after), nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 {
				continue
			}
			var n map[string]any
			json.Unmarshal(b, &n)
			after = int64(n["seq"].(float64))
			if r := reply(after); r != "" {
				http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(r))
			}
		}
	}()
	return func() { close(done); cancel(); wg.Wait() }
}

func post(t *testing.T, g *rig, target string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", g.ts.URL+"/apply?target="+target, nil)
	req.Header.Set("X-Loupe-Agent", "claude")
	req.Header.Set("X-Loupe-Session", "s1")
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("body %q: %v", b, err)
	}
	return resp.StatusCode, out
}

const okBuild = `echo "compiling"; echo "{\"seq\":99,\"classes\":[{\"name\":\"A\",\"file\":\"$LIVESWAP_SEQ-0.dex\"}],\"compileMs\":5}"`

func waitPolling(t *testing.T, g *rig) {
	t.Helper()
	for i := 0; i < 100 && !g.s.polling(); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !g.s.polling() {
		t.Fatal("app never polled")
	}
}

func TestApplyOK(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"downloadMs":12,"redefineMs":3,"recomposeMs":40}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	seq := int64(out["seq"].(float64))
	if seq != g.s.currentSeq() || seq == 99 {
		t.Fatalf("seq %d (builder's own seq must be replaced)", seq)
	}
	if tm := out["timings"].(map[string]any); tm["recomposeMs"].(float64) != 40 || tm["downloadMs"].(float64) != 12 {
		t.Fatalf("timings %v", tm)
	}
	if _, ok := out["ui"].(map[string]any); !ok {
		t.Fatalf("ui %v", out["ui"])
	}
	shot := out["screenshot"].(map[string]any)
	b, err := os.ReadFile(shot["path"].(string))
	if err != nil || !bytes.Equal(b, fakePNG) || !filepath.IsAbs(shot["path"].(string)) {
		t.Fatalf("screenshot file: %v", err)
	}
	if !strings.Contains(shot["url"].(string), "/shots/") {
		t.Fatalf("url %v", shot["url"])
	}
	for auth, want := range map[string]int{"": 401, "Bearer wrong": 401, "Bearer tok": 200} {
		req, _ := http.NewRequest("GET", shot["url"].(string), nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != want {
			t.Fatalf("shot with %q: %d, want %d", auth, r.StatusCode, want)
		}
	}
	if r, err := http.Get(g.ts.URL + "/shots/"); err != nil || r.StatusCode != 401 {
		t.Fatalf("shots listing without a token: %v %v", r, err)
	}
	if _, ok := out["buildMs"]; !ok {
		t.Fatal("no buildMs")
	}
	if _, ok := out["changed"]; ok {
		t.Fatal("changed reported for screenshots that do not decode")
	}
	// headers and token reach loupe
	g.loupe.mu.Lock()
	defer g.loupe.mu.Unlock()
	// the screen before, the screen after, the tree, and the transaction open this fake loupe
	// has no route for
	if len(g.loupe.headers) != 4 || !strings.HasPrefix(g.loupe.paths[1], "/api/transactions?") {
		t.Fatalf("loupe calls %v", g.loupe.paths)
	}
	for i, h := range g.loupe.headers {
		if h.Get("X-Loupe-Agent") != "claude" || h.Get("X-Loupe-Session") != "s1" {
			t.Fatalf("call %d headers %v", i, h)
		}
	}
	if !strings.Contains(strings.Join(g.loupe.paths, " "), "interactive=1") {
		t.Fatalf("paths %v", g.loupe.paths)
	}
}

// The iOS builder's list of patched types and their digests reach the app in the notice, and the
// loader's UIKit refresh report comes back in the /apply response, so a 200 with an unchanged
// screen says why: the types it refreshed, those it left alone as unchanged, and the containers and
// hosting controllers it skipped.
func TestPatchedTypesReachTheAppAndItsRefreshReportComesBack(t *testing.T) {
	g := newRig(t, writeBuilder(t, `echo "{\"name\":\"live-$LIVESWAP_SEQ.dylib\",`+
		`\"types\":[\"Sample.CasesViewController\",\"Sample.Greeting\",\"Sample.Tabs\"],`+
		`\"digests\":{\"Sample.Greeting\":\"9f2c41d07a5be318\",\"Sample.Tabs\":\"03b1\"}}"`))
	var mu sync.Mutex
	var notice map[string]any
	stop := g.app(t, func(seq int64) string {
		g.s.mu.Lock()
		b, _ := json.Marshal(g.s.newestLocked().latest)
		g.s.mu.Unlock()
		mu.Lock()
		json.Unmarshal(b, &notice)
		mu.Unlock()
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"refreshMs":4.2,`+
			`"uikit":{"types":["Sample.Greeting","Sample.Tabs"],"unchanged":["Sample.CasesViewController"],`+
			`"rebuilt":["Sample.Greeting"],"deferred":["Sample.DetailViewController"],`+
			`"skipped":["Sample.Tabs"]}}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	mu.Lock()
	types, digests := fmt.Sprint(notice["types"]), fmt.Sprint(notice["digests"])
	mu.Unlock()
	if types != "[Sample.CasesViewController Sample.Greeting Sample.Tabs]" {
		t.Fatalf("notice types %s; want the builder's list", types)
	}
	if digests != "map[Sample.Greeting:9f2c41d07a5be318 Sample.Tabs:03b1]" {
		t.Fatalf("notice digests %s; want the builder's", digests)
	}
	report, _ := out["report"].(map[string]any)
	uikit, _ := report["uikit"].(map[string]any)
	if fmt.Sprint(uikit["rebuilt"]) != "[Sample.Greeting]" ||
		fmt.Sprint(uikit["deferred"]) != "[Sample.DetailViewController]" ||
		fmt.Sprint(uikit["unchanged"]) != "[Sample.CasesViewController]" ||
		fmt.Sprint(uikit["skipped"]) != "[Sample.Tabs]" || report["refreshMs"] != 4.2 {
		t.Fatalf("report %v; want the app's uikit lists and refreshMs", report)
	}
}

func TestTargetWithoutATreeIsStillOK(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	g.loupe.noTree = true
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "ios:x")
	if code != 200 || out["ok"] != true {
		t.Fatalf("%d %v", code, out)
	}
	if _, ok := out["ui"]; ok {
		t.Fatalf("ui %v", out["ui"])
	}
	if _, ok := out["screenshot"]; !ok {
		t.Fatal("no screenshot")
	}
}

func TestAppNotPollingSkipsBuild(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	g := newRig(t, writeBuilder(t, "touch "+marker+"; "+okBuild))
	code, out := post(t, g, "avd:x")
	if code != 409 || out["code"] != "appNotPolling" {
		t.Fatalf("%d %v", code, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("build ran")
	}
}

func TestBuildFailed(t *testing.T) {
	g := newRig(t, writeBuilder(t, `echo "e: Foo.kt:3 unresolved" >&2; exit 1`))
	stop := g.app(t, func(int64) string { t.Error("published"); return "" })
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 422 || out["code"] != "buildFailed" || !strings.Contains(out["output"].(string), "unresolved") {
		t.Fatalf("%d %v", code, out)
	}
	if g.s.newest().latest["seq"].(float64) != 0 {
		t.Fatal("something was published")
	}
}

func TestBuildWithoutNotice(t *testing.T) {
	g := newRig(t, writeBuilder(t, `echo nope`))
	stop := g.app(t, func(int64) string { return "" })
	defer stop()
	waitPolling(t, g)
	if code, out := post(t, g, "avd:x"); code != 422 {
		t.Fatalf("%d %v", code, out)
	}
}

func TestNeedsRebuild(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":false,"error":"UNSUPPORTED_REDEFINITION_SCHEMA_CHANGED"}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 409 || out["code"] != "needsRebuild" || !strings.Contains(out["error"].(string), "SCHEMA") {
		t.Fatalf("%d %v", code, out)
	}
	g.loupe.mu.Lock()
	defer g.loupe.mu.Unlock()
	if strings.Contains(strings.Join(g.loupe.paths, " "), "/api/ui") {
		t.Fatalf("read back after a failed patch: %v", g.loupe.paths)
	}
}

// The screen is taken before the build as well, so an apply that loaded and redrew with the old
// body still showing says so.
func TestApplyReportsWhetherTheScreenChanged(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before color.Gray
		want   bool
	}{{"changed", color.Gray{0}, true}, {"unchanged", color.Gray{200}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRig(t, writeBuilder(t, okBuild))
			drawn := solidPNG(t, color.Gray{200})
			g.loupe.shots = [][]byte{solidPNG(t, tc.before), drawn, drawn}
			stop := g.app(t, func(seq int64) string {
				return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
			})
			defer stop()
			waitPolling(t, g)
			code, out := post(t, g, "avd:x")
			if code != 200 || out["changed"] != tc.want {
				t.Fatalf("%d changed=%v; want %v", code, out["changed"], tc.want)
			}
		})
	}
}

func TestNoReport(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(int64) string { return "" })
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 504 || out["code"] != "noReport" {
		t.Fatalf("%d %v", code, out)
	}
}

func TestReportForAnotherSeqIsIgnored(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string { return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq-1) })
	defer stop()
	waitPolling(t, g)
	if code, _ := post(t, g, "avd:x"); code != 504 {
		t.Fatalf("%d", code)
	}
}

func TestSeqSeededFromTimeAndNextLongPoll(t *testing.T) {
	g := newRig(t, "true")
	resp, _ := http.Get(g.ts.URL + "/seq")
	var s map[string]int64
	json.NewDecoder(resp.Body).Decode(&s)
	if d := time.Now().Unix() - s["seq"]; d < 0 || d > 5 {
		t.Fatalf("seq %d", s["seq"])
	}
	if code := publish(g, "Bearer tok", fmt.Sprintf(`{"seq":%d,"name":"x"}`, s["seq"]+1)); code != 204 {
		t.Fatalf("publish %d", code)
	}
	resp, _ = http.Get(fmt.Sprintf("%s/next?after=%d", g.ts.URL, s["seq"]))
	var n map[string]any
	json.NewDecoder(resp.Body).Decode(&n)
	if resp.StatusCode != 200 || n["name"] != "x" || n["publishedAt"] == nil {
		t.Fatalf("%d %v", resp.StatusCode, n)
	}
}

func TestLoupeFailureKeepsPatchInfo(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	g.s.loupe.token = "wrong"
	stop := g.app(t, func(seq int64) string { return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq) })
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 502 || out["code"] != "loupeError" || out["report"] == nil {
		t.Fatalf("%d %v", code, out)
	}
}

func solidPNG(t *testing.T, c color.Gray) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 4, 4))
	for i := range img.Pix {
		img.Pix[i] = c.Y
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestSettleShootsUntilTwoMatch(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.SettleTimeout = 2 * time.Second
	blank, drawn := solidPNG(t, color.Gray{0}), solidPNG(t, color.Gray{200})
	g.loupe.shots = [][]byte{blank, drawn, drawn}
	sh := g.s.settle("t", http.Header{})
	if sh.err != nil || !sh.stable || sh.shots != 3 || !bytes.Equal(sh.b, drawn) {
		t.Fatalf("settle = stable %v shots %d err %v; want the drawn frame after 3 shots", sh.stable, sh.shots, sh.err)
	}
}

func TestSettleGivesUpAtTheTimeout(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.SettleTimeout = 50 * time.Millisecond
	n := 0
	g.loupe.next = func() []byte { n++; return solidPNG(t, color.Gray{uint8(n)}) }
	sh := g.s.settle("t", http.Header{})
	if sh.stable || sh.shots < 2 || sh.err != nil {
		t.Fatalf("settle = stable %v shots %d err %v; want unstable", sh.stable, sh.shots, sh.err)
	}
}

func publish(g *rig, auth, body string) int {
	req, _ := http.NewRequest("POST", g.ts.URL+"/publish", strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func applyWith(g *rig, auth string) (int, map[string]any) {
	req, _ := http.NewRequest("POST", g.ts.URL+"/apply?target=t", nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestApplyAndPublishRequireTheToken(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	for _, auth := range []string{"", "Bearer wrong", "Bearer ", "tok", "Basic tok"} {
		code, out := applyWith(g, auth)
		if code != 401 || out["error"] == nil {
			t.Errorf("apply with %q: %d %v", auth, code, out)
		}
		if code := publish(g, auth, `{"seq":5}`); code != 401 {
			t.Errorf("publish with %q: %d", auth, code)
		}
	}
	g.s.mu.Lock()
	seq := g.s.newestLocked().latest["seq"]
	g.s.mu.Unlock()
	if seq != float64(0) {
		t.Errorf("a rejected request changed the latest notice: seq %v", seq)
	}
	if code := publish(g, "bearer tok", `{"seq":5}`); code != 204 {
		t.Errorf("publish with the right token: %d", code)
	}
}

func TestApplyWithTheTokenRuns(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string { return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq) })
	defer stop()
	waitPolling(t, g)
	if code, out := applyWith(g, "Bearer tok"); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
}

func TestEmptyConfiguredTokenFailsClosed(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.Token = ""
	for _, auth := range []string{"", "Bearer ", "Bearer x"} {
		code, out := applyWith(g, auth)
		if code != 401 || !strings.Contains(fmt.Sprint(out["error"]), "no token configured") {
			t.Errorf("apply with %q: %d %v", auth, code, out)
		}
		if code := publish(g, auth, `{"seq":5}`); code != 401 {
			t.Errorf("publish with %q: %d", auth, code)
		}
	}
}

func TestAppRoutesNeedNoToken(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.Token = "" // even with nothing configured the app's routes answer
	if err := os.WriteFile(filepath.Join(g.s.patchesDir, "p.dex"), []byte("dex"), 0o644); err != nil {
		t.Fatal(err)
	}
	get := func(path string) int {
		resp, err := http.Get(g.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get("/seq"); c != 200 {
		t.Errorf("/seq %d", c)
	}
	if c := get("/patches/p.dex"); c != 200 {
		t.Errorf("/patches %d", c)
	}
	if c := get("/healthz"); c != 200 {
		t.Errorf("/healthz %d", c)
	}
	resp, err := http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(`{"event":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		t.Errorf("/report %d", resp.StatusCode)
	}
	// /next with a notice already published answers at once, without a token.
	g.s.publish(map[string]any{"seq": float64(7), "name": "x"})
	if c := get("/next?after=0"); c != 200 {
		t.Errorf("/next %d", c)
	}
}

// readApplies returns the rows in the rig's applies.jsonl.
func readApplies(t *testing.T, g *rig) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.s.cfg.DataDir, "applies.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var row map[string]any
		if err := json.Unmarshal([]byte(l), &row); err != nil {
			t.Fatalf("row %q: %v", l, err)
		}
		rows = append(rows, row)
	}
	return rows
}

func TestEachApplyLeavesATraceRowWithItsStages(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"downloadMs":12,"recomposeMs":40}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "avd:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	for _, k := range []string{"uiMs", "compareMs", "totalMs"} {
		if _, ok := out[k].(float64); !ok {
			t.Fatalf("response has no %s: %v", k, out)
		}
	}
	rows := readApplies(t, g)
	if len(rows) != 1 {
		t.Fatalf("rows %v", rows)
	}
	r := rows[0]
	if r["status"].(float64) != 200 || r["target"] != "avd:x" || r["seq"] != out["seq"] || r["totalMs"] != out["totalMs"] {
		t.Fatalf("row %v", r)
	}
	if bt := r["buildTimings"].(map[string]any); bt["compileMs"].(float64) != 5 || len(bt) != 1 {
		t.Fatalf("buildTimings %v (only the build's numeric *Ms fields)", bt)
	}
	if tm := r["timings"].(map[string]any); tm["recomposeMs"].(float64) != 40 {
		t.Fatalf("timings %v", tm)
	}
	if _, ok := r["settle"].(map[string]any); !ok {
		t.Fatalf("settle %v", r["settle"])
	}
	for _, k := range []string{"ui", "report", "build", "output", "screenshot"} {
		if _, ok := r[k]; ok {
			t.Fatalf("row carries %s", k)
		}
	}
}

func TestAFailedApplyLeavesATraceRow(t *testing.T) {
	g := newRig(t, writeBuilder(t, `echo "e: Foo.kt:3 unresolved" >&2; exit 1`))
	stop := g.app(t, func(int64) string { return "" })
	defer stop()
	waitPolling(t, g)
	if code, out := post(t, g, "avd:x"); code != 422 {
		t.Fatalf("%d %v", code, out)
	}
	rows := readApplies(t, g)
	if len(rows) != 1 || rows[0]["status"].(float64) != 422 || rows[0]["code"] != "buildFailed" {
		t.Fatalf("rows %v", rows)
	}
	if _, ok := rows[0]["buildMs"].(float64); !ok {
		t.Fatalf("row %v", rows[0])
	}
}

func TestSettleQuietWaitsOutAPause(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.SettleTimeout = 2 * time.Second
	g.s.cfg.SettleQuiet = 60 * time.Millisecond
	a, b, c := solidPNG(t, color.Gray{0}), solidPNG(t, color.Gray{100}), solidPNG(t, color.Gray{200})
	// A pause shorter than the window (a, a) must not settle; the final frame c must.
	frames := [][]byte{a, a, b, c}
	i := 0
	g.loupe.next = func() []byte {
		time.Sleep(10 * time.Millisecond)
		if i < len(frames) {
			i++
			return frames[i-1]
		}
		return c
	}
	sh := g.s.settle("t", http.Header{})
	if sh.err != nil || !sh.stable || !bytes.Equal(sh.b, c) || sh.ms < 60 {
		t.Fatalf("settle = stable %v shots %d ms %d err %v; want the final frame after a 60ms quiet", sh.stable, sh.shots, sh.ms, sh.err)
	}
}

func TestSettleTraceKeepsShootingAndRecords(t *testing.T) {
	g := newRig(t, "true")
	g.s.cfg.SettleTimeout = 80 * time.Millisecond
	g.s.cfg.SettleTrace = true
	drawn := solidPNG(t, color.Gray{200})
	g.loupe.next = func() []byte { time.Sleep(5 * time.Millisecond); return drawn }
	sh := g.s.settle("t", http.Header{})
	if !sh.stable || sh.ms < 80 || len(sh.timeline) != sh.shots || sh.timeline[0][1] != 1 || sh.timeline[1][1] != 0 {
		t.Fatalf("settle = stable %v ms %d shots %d timeline %v", sh.stable, sh.ms, sh.shots, sh.timeline)
	}
}

func TestSamePixelsAcrossKinds(t *testing.T) {
	n := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	r := image.NewRGBA(image.Rect(0, 0, 3, 2))
	for i := range n.Pix {
		n.Pix[i], r.Pix[i] = 255, 255
	}
	if !samePixels(n, r) || !samePixels(n, n) {
		t.Fatal("opaque white NRGBA and RGBA should match")
	}
	r2 := image.NewRGBA(image.Rect(0, 0, 3, 2))
	copy(r2.Pix, r.Pix)
	r2.Pix[5] = 0
	if samePixels(r, r2) || samePixels(n, r2) {
		t.Fatal("a changed pixel should not match")
	}
}

// Each build learns the last seq the app reported applied, so the builder can keep the group
// keys of a patch the app never confirmed (a refused redefine, a lost report) in the next one.
func TestBuildsSeeTheLastAppliedSeq(t *testing.T) {
	seen := filepath.Join(t.TempDir(), "seen")
	g := newRig(t, writeBuilder(t, `echo "$LIVESWAP_SEQ ${LIVESWAP_APPLIED-unset}" >> `+seen+"\n"+okBuild))
	var mu sync.Mutex
	answer := "ok"
	stop := g.app(t, func(seq int64) string {
		mu.Lock()
		defer mu.Unlock()
		switch answer {
		case "ok":
			return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
		case "refused":
			return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":false,"error":"UNSUPPORTED_REDEFINITION_SCHEMA_CHANGED"}`, seq)
		}
		return ""
	})
	defer stop()
	waitPolling(t, g)
	set := func(a string) { mu.Lock(); answer = a; mu.Unlock() }
	apply := func(want int) int64 {
		t.Helper()
		code, out := post(t, g, "avd:x")
		if code != want {
			t.Fatalf("want %d, got %d %v", want, code, out)
		}
		return int64(out["seq"].(float64))
	}
	s1 := apply(200)
	set("refused")
	s2 := apply(409)
	set("silent")
	s3 := apply(504)
	// The app applied s3 after all; its report lands once the apply has given up on it.
	resp, err := http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, s3)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	set("ok")
	s4 := apply(200)
	got, _ := os.ReadFile(seen)
	want := fmt.Sprintf("%d 0\n%d %d\n%d %d\n%d %d\n", s1, s2, s1, s3, s1, s4, s3)
	if string(got) != want {
		t.Fatalf("builds saw (seq applied):\n%swant:\n%s", got, want)
	}
}

// An app still polling from an earlier launch, here one left running on a simulator, must not take
// the current launch's patch or answer its apply with its own report.
func TestAnotherLaunchNeitherTakesThePatchNorAnswersTheApply(t *testing.T) {
	g := newRig(t, "true")
	g.s.mu.Lock()
	g.s.newestLocked().id = "new"
	g.s.mu.Unlock()
	seq := g.s.nextSeq()
	if code := publish(g, "Bearer tok", fmt.Sprintf(`{"seq":%d,"name":"x"}`, seq)); code != 204 {
		t.Fatalf("publish %d", code)
	}
	next := func(launch string) int {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/next?after=%d&launch=%s", g.ts.URL, seq-1, launch), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0 // held past the timeout
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := next("old"); code != 0 {
		t.Fatalf("launch old: /next answered %d; want it held", code)
	}
	if code := next("new"); code != 200 {
		t.Fatalf("launch new: /next answered %d; want 200", code)
	}
	report := func(launch string) {
		resp, err := http.Post(g.ts.URL+"/report", "application/json",
			strings.NewReader(fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"launch":%q}`, seq, launch)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	applied := func() int64 { g.s.mu.Lock(); defer g.s.mu.Unlock(); return g.s.newestLocked().applied }
	report("old")
	if applied() == seq {
		t.Fatal("a report from launch old counted as applied")
	}
	report("new")
	if applied() != seq {
		t.Fatal("a report from the current launch did not count")
	}
}

// An Android app left attached on another device, here an emulator after a launch on a phone,
// must not take the phone's patch or answer its apply. The runtime has no launch id (an agent
// loupe already attached is not attached again), so it sends its loupe target instead.
func TestAnotherAndroidTargetNeitherTakesThePatchNorAnswersTheApply(t *testing.T) {
	g := newRig(t, "true")
	g.s.mu.Lock()
	e := g.s.entryLocked("SM02G4061915766")
	e.id, e.rec = "new", launchRecord{Target: "SM02G4061915766", Platform: "android", Package: "com.x"}
	g.s.recent = e.target
	g.s.mu.Unlock()
	seq := g.s.nextSeq()
	if code := publish(g, "Bearer tok", fmt.Sprintf(`{"seq":%d,"name":"x"}`, seq)); code != 204 {
		t.Fatalf("publish %d", code)
	}
	next := func(target string) int {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/next?after=%d&target=%s", g.ts.URL, seq-1, url.QueryEscape(target)), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0 // held past the timeout
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := next("emulator-5554"); code != 0 {
		t.Fatalf("emulator: /next answered %d; want it held", code)
	}
	if code := next("SM02G4061915766"); code != 200 {
		t.Fatalf("phone: /next answered %d; want 200", code)
	}
	report := func(target string) {
		resp, err := http.Post(g.ts.URL+"/report", "application/json",
			strings.NewReader(fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"target":%q}`, seq, target)))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	applied := func() int64 { g.s.mu.Lock(); defer g.s.mu.Unlock(); return g.s.newestLocked().applied }
	report("emulator-5554")
	if applied() == seq {
		t.Fatal("a report from the emulator counted as applied")
	}
	report("SM02G4061915766")
	if applied() != seq {
		t.Fatal("a report from the launched phone did not count")
	}
}

func TestStaleLoader(t *testing.T) {
	for _, tc := range []struct {
		current, platform, lastTarget, launch, target string
		stale                                         bool
	}{
		{"new", "ios-simulator", "", "new", "", false},
		{"new", "ios-simulator", "", "old", "", true},
		{"new", "ios-simulator", "", "", "", false}, // an older loader or an app started by hand
		{"", "android", "", "old", "", false},       // no launch-spec answered yet
		{"new", "ios-device", "", "", "", true},     // a phone never polls over HTTP
		{"new", "ios-device", "", "new", "", false},
		{"new", "android", "SM02", "", "SM02", false},
		{"new", "android", "SM02", "", "emulator-5554", true},
		{"new", "android", "SM02", "", "", false},                     // attach.sh, or a runtime from before target=
		{"new", "ios-device", "ios:PHONE", "", "emulator-5554", true}, // an Android app while the last launch is a phone
		{"new", "android", "", "", "emulator-5554", false},            // no target recorded
	} {
		s := &Server{}
		if tc.current != "" {
			s.launched(tc.lastTarget, tc.current, launchRecord{Platform: tc.platform, Target: tc.lastTarget, Package: "com.x"})
		}
		if got := s.staleLoader(tc.launch, tc.target) != ""; got != tc.stale {
			t.Errorf("%+v: stale %v", tc, got)
		}
	}
}
