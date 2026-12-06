package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	phoneUDID   = "00008140-001A45020C81401C"
	phoneTarget = "ios:" + phoneUDID
	phoneTeam   = "2X56L589EV"
)

func TestNewReports(t *testing.T) {
	for _, c := range []struct {
		buf      string
		off      int
		want     []string
		wantNext int
	}{
		{"", 0, nil, 0},
		{`{"a":1}`, 0, nil, 0}, // still being written
		{"{\"a\":1}\n{\"b\"", 0, []string{`{"a":1}`}, 8},
		{"{\"a\":1}\n{\"b\":2}\n", 8, []string{`{"b":2}`}, 16},
		{"{\"a\":1}\n\n{\"b\":2}\n", 0, []string{`{"a":1}`, `{"b":2}`}, 17},
		{"{\"c\":3}\n", 16, []string{`{"c":3}`}, 8}, // started over
	} {
		lines, next := newReports([]byte(c.buf), c.off)
		var got []string
		for _, l := range lines {
			got = append(got, string(l))
		}
		if strings.Join(got, "|") != strings.Join(c.want, "|") || next != c.wantNext {
			t.Errorf("newReports(%q, %d) = %q, %d; want %q, %d", c.buf, c.off, got, next, c.want, c.wantNext)
		}
	}
}

func TestParseCodesign(t *testing.T) {
	out := `Executable=/x/Porchlight.app/Porchlight
Identifier=run.handset.porchlight
Authority=Apple Development: Brandon McAnsh (ABCDE12345)
Authority=Apple Worldwide Developer Relations Certification Authority
Authority=Apple Root CA
TeamIdentifier=2X56L589EV
`
	a, team := parseCodesign(out)
	if a != "Apple Development: Brandon McAnsh (ABCDE12345)" || team != phoneTeam {
		t.Fatalf("%q %q", a, team)
	}
	if a, _ := parseCodesign("Signature=adhoc\nTeamIdentifier=not set\n"); a != "" {
		t.Fatalf("ad hoc signature named authority %q", a)
	}
}

func TestPickIdentity(t *testing.T) {
	const name = "Apple Development: Brandon McAnsh (ABCDE12345)"
	h1, h2 := strings.Repeat("A", 40), strings.Repeat("B", 40)
	line := func(n int, h, nm string) string { return fmt.Sprintf("  %d) %s \"%s\"\n", n, h, nm) }
	other := line(1, strings.Repeat("C", 40), "Apple Distribution: Someone (ZZZZZZZZZZ)")
	if got, err := pickIdentity(other+line(2, h1, name)+line(3, h1, name)+"     3 valid identities found\n", name); err != nil || got != h1 {
		t.Errorf("same identity listed twice: %q %v", got, err)
	}
	if _, err := pickIdentity(line(1, h1, name)+line(2, h2, name), name); err == nil || !strings.Contains(err.Error(), "two signing identities") {
		t.Errorf("two identities of one name: %v", err)
	}
	if _, err := pickIdentity(other, name); err == nil || !strings.Contains(err.Error(), "no valid signing identity") {
		t.Errorf("missing identity: %v", err)
	}
}

// phoneLoupe adds loupe's /api/app-file route to fakeLoupe, backed by a map of the app's container.
type phoneLoupe struct {
	*fakeLoupe
	fmu    sync.Mutex
	files  map[string][]byte
	writes []string // PUT paths, in order
	tx     *fakeTx  // serves /api/transactions when set; set it before the first launch
}

func (p *phoneLoupe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == txPath && p.tx != nil && r.Header.Get("Authorization") == "Bearer tok" {
		p.tx.ServeHTTP(w, r)
		return
	}
	if r.URL.Path != "/api/app-file" {
		p.fakeLoupe.ServeHTTP(w, r)
		return
	}
	q := r.URL.Query()
	if r.Header.Get("Authorization") != "Bearer tok" || q.Get("target") != phoneTarget || q.Get("package") != "com.x" {
		http.Error(w, "no", 400)
		return
	}
	path := q.Get("path")
	p.fmu.Lock()
	defer p.fmu.Unlock()
	switch r.Method {
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		p.files[path] = b
		p.writes = append(p.writes, path)
	case http.MethodGet:
		b, ok := p.files[path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	default:
		http.Error(w, "method", 405)
	}
}

func (p *phoneLoupe) file(path string) ([]byte, bool) {
	p.fmu.Lock()
	defer p.fmu.Unlock()
	b, ok := p.files[path]
	return append([]byte(nil), b...), ok
}

func (p *phoneLoupe) appendFile(path, s string) {
	p.fmu.Lock()
	defer p.fmu.Unlock()
	p.files[path] = append(p.files[path], s...)
}

// newPhoneRig is a liveswap started with -ios-device whose loader build script writes a stand-in
// dylib, talking to a loupe with a phone attached.
func newPhoneRig(t *testing.T, build string) (*rig, *phoneLoupe) {
	t.Helper()
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "ios", "loader"), 0o755)
	if err := os.WriteFile(filepath.Join(src, "ios", "loader", "build.sh"),
		[]byte("#!/bin/sh\n[ \"$1\" = iphoneos ] || exit 3\nmkdir -p \"$2\" && echo dylib > \"$2/liveswap_loader.dylib\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pl := &phoneLoupe{fakeLoupe: &fakeLoupe{}, files: map[string][]byte{}}
	lts := httptest.NewServer(pl)
	t.Cleanup(lts.Close)
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", BuildCmd: build, BuildDir: t.TempDir(), DataDir: t.TempDir(),
		SrcDir: src, IOSDevice: true, DevicePoll: 10 * time.Millisecond, Addr: "127.0.0.1:1",
		BuildTimeout: 5 * time.Second, ReportTimeout: 2 * time.Second, PollWindow: time.Second, SettleTimeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	// The report pumps and the transaction watcher end with the server.
	stop, cancel := context.WithCancel(context.Background())
	s.stop = stop
	t.Cleanup(cancel)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &rig{s: s, ts: ts, loupe: pl.fakeLoupe}, pl
}

func launchSpec(t *testing.T, g *rig, body string) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	g.s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(body)))
	var out map[string]any
	json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func phoneLaunchBody(udid, team string) string {
	return fmt.Sprintf(`{"target":"ios:%s","platform":"ios-device","package":"com.x","udid":%q,"team":%q}`, udid, udid, team)
}

func TestLaunchSpecForAPhone(t *testing.T) {
	g, _ := newPhoneRig(t, "true")
	for _, body := range []string{
		phoneLaunchBody("../../etc", phoneTeam),
		phoneLaunchBody("61AF58F2-0000-0000-0000-000000000000", phoneTeam), // a simulator's
		phoneLaunchBody(phoneUDID, ""),
		phoneLaunchBody(phoneUDID, "team; rm -rf"),
	} {
		if code, _ := launchSpec(t, g, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if _, ok := g.s.launchRecorded(); ok {
		t.Fatal("a refused launch was recorded")
	}
	code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam))
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	env := out["env"].(map[string]any)
	if env["LIVESWAP_LAUNCH"] != g.s.currentLaunch() || g.s.currentLaunch() == "" {
		t.Errorf("LIVESWAP_LAUNCH %v, launch %q", env["LIVESWAP_LAUNCH"], g.s.currentLaunch())
	}
	if env["DYLD_INSERT_LIBRARIES"] != "@home/Library/liveswap/loader.dylib" || env["LIVESWAP_DIR"] != "@home/Library/liveswap" {
		t.Errorf("env %v", env)
	}
	if _, ok := env["LIVESWAP_SERVER"]; ok {
		t.Error("a phone was handed liveswap's loopback address")
	}
	files := out["files"].([]any)
	f := files[0].(map[string]any)
	if len(files) != 1 || f["dst"] != "Library/liveswap/loader.dylib" || !strings.HasSuffix(f["src"].(string), "iphoneos/liveswap_loader.dylib") {
		t.Errorf("files %v", files)
	}
	if out["marker"] != "Library/liveswap/loaded" {
		t.Errorf("marker %v", out["marker"])
	}
	if l, _ := g.s.launchRecorded(); l.Team != phoneTeam || l.Platform != "ios-device" || l.Target != phoneTarget {
		t.Errorf("launch record %+v", l)
	}
}

// With -ios-device=false a phone launch goes ahead without liveswap.
func TestLaunchSpecDeclinesAPhoneWithoutTheFlag(t *testing.T) {
	s := &Server{cfg: Config{Addr: "127.0.0.1:1"}, launch: newLaunchBuilds(t.TempDir(), t.TempDir())}
	w := httptest.NewRecorder()
	s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(phoneLaunchBody(phoneUDID, phoneTeam))))
	if w.Code != http.StatusNoContent || !strings.Contains(w.Header().Get("X-Liveswap-Declined"), "-ios-device") {
		t.Fatalf("%d %q", w.Code, w.Header().Get("X-Liveswap-Declined"))
	}
}

func TestPushPatchWritesThePatchBeforeTheNotice(t *testing.T) {
	g, pl := newPhoneRig(t, "true")
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	st := g.s.newest()
	if err := os.WriteFile(filepath.Join(g.s.patchesDir, "p-3.dylib"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := g.s.pushPatch(t.Context(), st, map[string]any{"seq": float64(3), "name": "p-3.dylib"}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	pl.fmu.Lock()
	writes := strings.Join(pl.writes, " ")
	pl.fmu.Unlock()
	if writes != "Library/liveswap/patches/p-3.dylib Library/liveswap/notice.json" {
		t.Fatalf("writes %s", writes)
	}
	b, _ := pl.file("Library/liveswap/notice.json")
	var n map[string]any
	json.Unmarshal(b, &n)
	if n["bytes"] != float64(5) || n["launch"] != g.s.currentLaunch() || n["seq"] != float64(3) || n["name"] != "p-3.dylib" {
		t.Fatalf("notice %s", b)
	}
	for _, name := range []string{"", "../x", "a/b", ".."} {
		if err := g.s.pushPatch(t.Context(), st, map[string]any{"name": name}, http.Header{}); err == nil {
			t.Errorf("name %q pushed", name)
		}
	}
}

// The phone end to end: the pump reads the loader's baseline, which counts as polling, then an
// /apply writes the patch and notice, and the loader's report, written in two halves, answers it.
func TestApplyOnAPhone(t *testing.T) {
	g, pl := newPhoneRig(t, writeBuilder(t,
		`printf 'patch' > "$LIVESWAP_PATCHES/p-$LIVESWAP_SEQ.dylib"; echo "{\"name\":\"p-$LIVESWAP_SEQ.dylib\"}"`))
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	reports := reportsPath(g.s.currentLaunch())
	if g.s.polling() {
		t.Fatal("polling before the loader started")
	}
	pl.appendFile(reports, `{"event":"baseline","uuids":["U1"]}`+"\n")
	waitPolling(t, g)

	stop := make(chan struct{})
	defer close(stop)
	go func() { // the loader
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			b, ok := pl.file("Library/liveswap/notice.json")
			if !ok {
				continue
			}
			var n map[string]any
			json.Unmarshal(b, &n)
			patch, _ := pl.file("Library/liveswap/patches/" + n["name"].(string))
			if !bytes.Equal(patch, []byte("patch")) || n["bytes"] != float64(5) {
				continue
			}
			line := fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"dlopenMs":7}`, int64(n["seq"].(float64)))
			pl.appendFile(reports, line[:10])
			time.Sleep(30 * time.Millisecond)
			pl.appendFile(reports, line[10:]+"\n")
			return
		}
	}()
	code, out := post(t, g, phoneTarget)
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if seq := int64(out["seq"].(float64)); seq != g.s.currentSeq() {
		t.Fatalf("seq %d", seq)
	}
}

// A write loupe refuses fails the apply with 502 instead of waiting out the report timeout.
func TestApplyOnAPhoneReportsAFailedWrite(t *testing.T) {
	g, pl := newPhoneRig(t, writeBuilder(t,
		`printf 'patch' > "$LIVESWAP_PATCHES/p-$LIVESWAP_SEQ.dylib"; echo "{\"name\":\"p-$LIVESWAP_SEQ.dylib\"}"`))
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	pl.appendFile(reportsPath(g.s.currentLaunch()), `{"event":"baseline"}`+"\n")
	waitPolling(t, g)
	// The app went away: loupe no longer finds its container.
	g.s.mu.Lock()
	g.s.newestLocked().rec.Package = "com.gone"
	g.s.mu.Unlock()
	start := time.Now()
	code, out := post(t, g, phoneTarget)
	if code != 502 || out["code"] != "deviceWriteFailed" || time.Since(start) > time.Second {
		t.Fatalf("%d %v after %s", code, out, time.Since(start))
	}
}

func TestWriteBaselineArgsSignsAPhoneBuild(t *testing.T) {
	dir := t.TempDir()
	p := &project{Dir: dir, ios: &iosApp{Container: filepath.Join(dir, "App.xcodeproj"), Scheme: "App", SDK: "iphoneos"}}
	f := filepath.Join(baselineDir(p), "baseline-iphoneos.args")
	mkfile(t, f, `["-project","App.xcodeproj","-scheme","App"]`)
	if err := writeBaselineArgs(p, "2X56L589EV"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(f)
	var args []string
	if err := json.Unmarshal(b, &args); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DEVELOPMENT_TEAM=2X56L589EV", "CODE_SIGNING_ALLOWED=YES", "-scheme"} {
		if !slices.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
}

// pillFile reads pill.json from the phone, or nil when there is none.
func pillFile(t *testing.T, pl *phoneLoupe) map[string]any {
	t.Helper()
	b, ok := pl.file("Library/liveswap/pill.json")
	if !ok {
		return nil
	}
	var f map[string]any
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("pill.json %s: %v", b, err)
	}
	return f
}

// waitPillFile waits for pill.json to satisfy ok.
func waitPillFile(t *testing.T, pl *phoneLoupe, ok func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f := pillFile(t, pl)
		if f != nil && ok(f) {
			return f
		}
		if time.Now().After(deadline) {
			t.Fatalf("pill.json %v", f)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A phone reads its pill from pill.json, which liveswap writes as the pill changes: nothing until
// the launch has a pill, then each change with the launch and a pillSeq that only goes up.
func TestPillOnAPhone(t *testing.T) {
	g, pl := newPhoneRig(t, "true")
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	st := g.s.newest()
	launch := g.s.currentLaunch()
	g.s.setPill(st, nil)
	time.Sleep(50 * time.Millisecond)
	if f := pillFile(t, pl); f != nil {
		t.Fatalf("no pill yet, but pill.json %v", f)
	}

	g.s.setPill(st, map[string]any{"id": "tx1", "state": "working", "text": "Claude is making changes…",
		"expiresAt": time.Now().Add(time.Minute).UnixMilli(), "accent": "#ff8800"})
	f := waitPillFile(t, pl, func(f map[string]any) bool { return f["pill"] != nil })
	p := f["pill"].(map[string]any)
	if f["launch"] != launch || p["state"] != "working" || p["accent"] != "#ff8800" || p["expiresAt"] != nil {
		t.Fatalf("pill.json %v", f)
	}
	if ttl, _ := p["ttlMs"].(float64); ttl <= 50_000 || ttl > 60_000 {
		t.Fatalf("ttlMs %v", p["ttlMs"])
	}
	first := f["pillSeq"].(float64)

	g.s.setPill(st, nil)
	f = waitPillFile(t, pl, func(f map[string]any) bool { return f["pill"] == nil })
	if f["pillSeq"].(float64) <= first || f["launch"] != launch {
		t.Fatalf("cleared pill.json %v", f)
	}
}

// A phone launch follows its target's transaction from the start: a phone never polls /next, so
// pill.json has to appear with no /begin and no apply.
func TestPhoneLaunchWatchesItsTransaction(t *testing.T) {
	g, pl := newPhoneRig(t, "true")
	pl.tx = newFakeTx()
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	launch := g.s.currentLaunch()
	pl.tx.post("claude", "s", "")
	f := waitPillFile(t, pl, func(f map[string]any) bool { return f["pill"] != nil })
	if p := f["pill"].(map[string]any); f["launch"] != launch || p["state"] != "working" {
		t.Fatalf("pill.json %v", f)
	}
}

// After liveswap restarts, the restored phone launch watches its transaction again, and its first
// pill.json carries a pillSeq above the last one the app saw, which the loader would otherwise drop.
func TestPhonePillAfterRestart(t *testing.T) {
	g, pl := newPhoneRig(t, "true")
	pl.tx = newFakeTx()
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	launch := g.s.currentLaunch()
	pl.tx.post("claude", "s", "")
	before := waitPillFile(t, pl, func(f map[string]any) bool { return f["pill"] != nil })["pillSeq"].(float64)
	g.s.mu.Lock()
	for _, e := range g.s.launches {
		e.pumpStop()
		e.watchStop()
	}
	g.s.mu.Unlock()

	time.Sleep(5 * time.Millisecond) // the clock that seeds pillSeq moves past the old run's bumps
	s2, err := NewServer(g.s.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s2.mu.Lock()
		for _, e := range s2.launches {
			if e.pumpStop != nil {
				e.pumpStop()
			}
			if e.watchStop != nil {
				e.watchStop()
			}
		}
		s2.mu.Unlock()
	})
	// The transaction is still open: the new watcher reads it and writes it with a higher seq.
	f := waitPillFile(t, pl, func(f map[string]any) bool { return f["pillSeq"].(float64) > before && f["pill"] != nil })
	if f["launch"] != launch {
		t.Fatalf("after restart pill.json %v, last pillSeq before %v", f, before)
	}
}

// With a pill on the phone, an apply's cleared pill is written before the patch and its notice.
func TestPushPatchClearsThePillFirst(t *testing.T) {
	g, pl := newPhoneRig(t, "true")
	if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	st := g.s.newest()
	g.s.setPill(st, map[string]any{"id": "tx1", "state": "working", "text": "Claude is making changes…",
		"expiresAt": time.Now().Add(time.Minute).UnixMilli()})
	waitPillFile(t, pl, func(f map[string]any) bool { return f["pill"] != nil })
	if err := os.WriteFile(filepath.Join(g.s.patchesDir, "p-3.dylib"), []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The pump writes the held pill on its own as well; stop it so the order below is pushPatch's.
	g.s.mu.Lock()
	st.pumpStop()
	g.s.mu.Unlock()
	pl.fmu.Lock()
	pl.writes = nil
	pl.fmu.Unlock()
	g.s.holdPill(st, true)
	if err := g.s.pushPatch(t.Context(), st, map[string]any{"seq": float64(3), "name": "p-3.dylib"}, http.Header{}); err != nil {
		t.Fatal(err)
	}
	pl.fmu.Lock()
	writes := strings.Join(pl.writes, " ")
	pl.fmu.Unlock()
	if writes != "Library/liveswap/pill.json Library/liveswap/patches/p-3.dylib Library/liveswap/notice.json" {
		t.Fatalf("writes %s", writes)
	}
	if f := pillFile(t, pl); f["pill"] != nil {
		t.Fatalf("pill.json %v", f)
	}
}

// /status says the app draws its own pill on a phone when its loader said so, and leaves the pill
// to loupe for a loader from before the phone's pill.
func TestStatusPillOnAPhone(t *testing.T) {
	for _, tc := range []struct {
		baseline string
		pill     bool
	}{{`{"event":"baseline","pill":true}`, true}, {`{"event":"baseline","pill":false}`, false}, {`{"event":"baseline"}`, false}} {
		g, pl := newPhoneRig(t, "true")
		if code, out := launchSpec(t, g, phoneLaunchBody(phoneUDID, phoneTeam)); code != 200 {
			t.Fatalf("%d %v", code, out)
		}
		pl.appendFile(reportsPath(g.s.currentLaunch()), tc.baseline+"\n")
		waitPolling(t, g)
		if attached, pill := g.s.targetStatus(phoneTarget); !attached || pill != tc.pill {
			t.Errorf("%s: attached %v pill %v", tc.baseline, attached, pill)
		}
	}
}
