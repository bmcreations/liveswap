package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// newest is the newest launch's entry. For tests.
func (s *Server) newest() *targetLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestLocked()
}

// relaunch starts a new launch on the newest launch's target, as loupe relaunching the same app
// does. For tests.
func (s *Server) relaunch() *targetLaunch {
	s.mu.Lock()
	t := s.recent
	s.mu.Unlock()
	return s.newLaunch(t)
}

// launched records a launch with id on target, as /launch-spec does. For tests.
func (s *Server) launched(target, id string, rec launchRecord) *targetLaunch {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entryLocked(target)
	e.id, e.rec = id, rec
	s.recent = target
	return e
}

// appOn plays the app of one launch: it polls /next with its launch id and answers each patch.
// got receives every notice it is handed.
func appOn(t *testing.T, g *rig, launch string, got chan<- map[string]any) {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var after int64
		for ctx.Err() == nil {
			req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/next?after=%d&launch=%s", g.ts.URL, after, launch), nil)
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
			got <- n
			report(g, fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"launch":%q}`, after, launch))
		}
	}()
	t.Cleanup(func() { cancel(); wg.Wait() })
}

// builtFor says which launch the builder ran for: it echoes LIVESWAP_LAUNCH into the notice.
const builtForBuild = `echo "{\"seq\":1,\"classes\":[{\"name\":\"A\",\"file\":\"$LIVESWAP_SEQ-0.dex\"}],\"compileMs\":5,\"builtFor\":\"$LIVESWAP_LAUNCH\"}"`

func launchOn(g *rig, target, pkg string) string {
	st := g.s.newLaunch(target)
	g.s.recordLaunch(launchSpecRequest{Target: target, Platform: "ios-simulator", Package: pkg, UDID: target})
	return g.s.launchID(st)
}

func status(t *testing.T, g *rig, target string) (int, map[string]any) {
	t.Helper()
	resp, err := http.Get(g.ts.URL + "/status?target=" + url.QueryEscape(target))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func noNotice(t *testing.T, who string, ch <-chan map[string]any) {
	t.Helper()
	select {
	case n := <-ch:
		t.Fatalf("%s was handed a notice it was not built for: %v", who, n)
	case <-time.After(100 * time.Millisecond):
	}
}

// Seen 2026-12-04: a launch of one app on one simulator broke an apply to another app on another
// simulator, as liveswap kept one launch for all targets. Each target now keeps its own.
func TestEachTargetAppliesToItsOwnLaunch(t *testing.T) {
	g := newRig(t, writeBuilder(t, builtForBuild))
	idA := launchOn(g, "sim:A", "com.example.a")
	idB := launchOn(g, "sim:B", "com.example.b")
	gotA, gotB := make(chan map[string]any, 8), make(chan map[string]any, 8)
	appOn(t, g, idA, gotA)
	appOn(t, g, idB, gotB)
	waitPolling(t, g)

	for _, tc := range []struct {
		target, id    string
		got, other    chan map[string]any
		name, another string
	}{
		{"sim:A", idA, gotA, gotB, "A", "B"},
		{"sim:B", idB, gotB, gotA, "B", "A"},
		{"sim:A", idA, gotA, gotB, "A", "B"}, // A's launch outlived the apply to B
	} {
		code, out := post(t, g, tc.target)
		if code != 200 || out["ok"] != true {
			t.Fatalf("apply to %s: %d %v", tc.target, code, out)
		}
		select {
		case n := <-tc.got:
			if n["builtFor"] != tc.id {
				t.Fatalf("apply to %s built for launch %v, want %s", tc.target, n["builtFor"], tc.id)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("app %s got no notice", tc.name)
		}
		noNotice(t, "app "+tc.another, tc.other)
	}
	if r := g.s.record(g.s.targetEntry("sim:A")); r.Package != "com.example.a" {
		t.Fatalf("sim:A's record became %+v", r)
	}

	// No app runs on sim:C. (noLaunch, with launchedOn, is project mode's; see
	// TestApplyToAnotherTargetThanTheLaunchIsRefused.)
	code, out := post(t, g, "sim:C")
	if code != 409 || out["code"] != "appNotPolling" {
		t.Fatalf("apply to a target with no launch: %d %v", code, out)
	}
	noNotice(t, "app A", gotA)
	noNotice(t, "app B", gotB)
}

// A relaunch on one target leaves another target's launch, and what its app reported, alone.
func TestALaunchLeavesOtherTargetsAlone(t *testing.T) {
	g := newRig(t, writeBuilder(t, builtForBuild))
	idA := launchOn(g, "sim:A", "com.example.a")
	report(g, fmt.Sprintf(`{"event":"baseline","ok":true,"weakCheck":true,"uuids":["UA"],"pill":true,"launch":%q}`, idA))
	launchOn(g, "sim:B", "com.example.b")
	launchOn(g, "sim:B", "com.example.b")
	a := g.s.targetEntry("sim:A")
	g.s.mu.Lock()
	id, weak, uuids := a.id, a.weakCheck, slices.Clone(a.uuids)
	g.s.mu.Unlock()
	if id != idA || !weak || !slices.Equal(uuids, []string{"UA"}) {
		t.Fatalf("sim:A after launches on sim:B: launch %s weakCheck %v uuids %v", id, weak, uuids)
	}

	// Both launches survive a restart, each with its own record.
	s2, err := NewServer(Config{DataDir: g.s.cfg.DataDir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.launchedTargets(); !slices.Equal(got, []string{"sim:A", "sim:B"}) {
		t.Fatalf("after a restart: launches on %v", got)
	}
	if r := s2.record(s2.targetEntry("sim:A")); r.Package != "com.example.a" || s2.launchID(s2.targetEntry("sim:A")) != idA {
		t.Fatalf("after a restart: sim:A has %+v", r)
	}
	if attached, pill := s2.targetStatus("sim:A"); !attached || !pill {
		t.Fatalf("after a restart: sim:A attached %v pill %v", attached, pill)
	}
}

func TestStatus(t *testing.T) {
	g := newRig(t, writeBuilder(t, builtForBuild))
	want := func(target string, attached, pill bool, flagPill ...bool) {
		t.Helper()
		flag := len(flagPill) > 0 && flagPill[0]
		code, out := status(t, g, target)
		if code != 200 || out["ok"] != true || out["attached"] != attached || out["pill"] != pill ||
			out["flagPill"] != flag || len(out) != 4 {
			t.Fatalf("/status?target=%s: %d %v, want attached %v pill %v flagPill %v", target, code, out, attached, pill, flag)
		}
	}
	want("", false, false)
	want("sim:A", false, false)

	idA := launchOn(g, "sim:A", "com.example.a")
	want("sim:A", true, false) // its loader has not reported yet
	report(g, fmt.Sprintf(`{"event":"baseline","ok":true,"pill":true,"launch":%q}`, idA))
	want("sim:A", true, true)
	want("sim:B", false, false)

	// A loader that keeps its pill up also gets the flag pill, so /status says so.
	idC := launchOn(g, "sim:C", "com.example.c")
	report(g, fmt.Sprintf(`{"event":"baseline","ok":true,"pill":true,"pillStays":true,"launch":%q}`, idC))
	want("sim:C", true, true, true)

	// A loader from before the pill says nothing about it.
	idB := launchOn(g, "sim:B", "com.example.b")
	report(g, fmt.Sprintf(`{"event":"baseline","ok":true,"launch":%q}`, idB))
	want("sim:B", true, false)
	want("sim:A", true, true)

	// A relaunch on A: the new process has not said yet.
	launchOn(g, "sim:A", "com.example.a")
	want("sim:A", true, false)

	// Android reports on attach, with its target rather than a launch id.
	g.s.newLaunch("avd:P")
	g.s.recordLaunch(launchSpecRequest{Target: "avd:P", Platform: "android", Package: "com.example.p"})
	report(g, `{"event":"attach","ok":true,"pill":true,"target":"avd:P"}`)
	want("avd:P", true, true)
	// loupe found the runtime still attached: the process, and its pill, are the same.
	g.s.newLaunch("avd:P")
	g.s.recordLaunch(launchSpecRequest{Target: "avd:P", Platform: "android", Package: "com.example.p"})
	want("avd:P", true, true)

	// A physical iPhone's loader reads a folder and draws no pill.
	idP := g.s.launchID(g.s.newLaunch("ios:PHONE"))
	g.s.recordLaunch(launchSpecRequest{Target: "ios:PHONE", Platform: "ios-device", Package: "com.example.a"})
	report(g, fmt.Sprintf(`{"event":"baseline","ok":true,"pill":false,"launch":%q}`, idP))
	want("ios:PHONE", true, false)
}

// A liveswap from before launches.json kept one launch in launch.json and its loader's flags in
// loader.json.
func TestLegacyLaunchFilesLoad(t *testing.T) {
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "launch.json"), `{"target":"sim:A","platform":"ios-simulator","package":"com.example.a","launch":"L1"}`)
	mkfile(t, filepath.Join(dir, "loader.json"), `{"launch":"L1","weakCheck":true,"tokens":true,"uuids":["U1"]}`)
	s, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	st := s.targetEntry("sim:A")
	if r := s.record(st); r.Package != "com.example.a" || s.launchID(st) != "L1" || !s.loaderChecksWeak() || !slices.Equal(s.newest().uuids, []string{"U1"}) {
		t.Fatalf("record %+v launch %s", r, s.launchID(st))
	}
}

// The incident's path: project mode, two apps launched through /launch-spec on two targets. Each
// apply resolves the app launched on its own target, and the second launch leaves the first's
// launch id and loader report alone.
func TestEachTargetResolvesItsOwnApp(t *testing.T) {
	g := newProjectRig(t, t.TempDir())
	t.Setenv("JAVA_HOME", t.TempDir())
	t.Setenv("ANDROID_HOME", t.TempDir())
	root := t.TempDir()
	mkfile(t, filepath.Join(root, "settings.gradle.kts"), `include(":a", ":b")`+"\n")
	mkfile(t, filepath.Join(root, "gradlew"), "#!/bin/sh\n")
	for _, m := range []string{"a", "b"} {
		mkfile(t, filepath.Join(root, m, "build.gradle.kts"), strings.ReplaceAll(appModuleKts, "com.example.app", "com.example."+m))
		mkdir(t, filepath.Join(root, m, "src", "main", "kotlin"))
	}
	so, dex := mkfile(t, filepath.Join(t.TempDir(), "libliveswap.so"), ""), mkfile(t, filepath.Join(t.TempDir(), "liveswap_runtime.dex"), "")
	g.s.launch.mu.Lock()
	g.s.launch.done["agent/arm64-v8a"], g.s.launch.done["runtime"] = so, dex
	g.s.launch.mu.Unlock()
	launch := func(target, pkg string) {
		t.Helper()
		body := fmt.Sprintf(`{"target":%q,"platform":"android","package":%q,"abi":"arm64-v8a"}`, target, pkg)
		resp, err := http.Post(g.ts.URL+"/launch-spec", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("launch-spec %s: %d", target, resp.StatusCode)
		}
		g.s.waitPrewarm()
	}
	resolves := func(target, module string) {
		t.Helper()
		code, out := applyTo(t, g, "target="+target+"&project="+url.QueryEscape(root), nil)
		p, _ := out["project"].(map[string]any)
		// No app polls, so the apply stops after resolving the project and before building.
		if code != 409 || out["code"] != "appNotPolling" || p["module"] != module {
			t.Fatalf("apply to %s: %d %v, want module %s", target, code, out, module)
		}
	}

	launch("avd:A", "com.example.a")
	idA := g.s.launchID(g.s.targetEntry("avd:A"))
	report(g, `{"event":"attach","ok":true,"pill":true,"target":"avd:A"}`)
	launch("avd:B", "com.example.b")

	if id := g.s.launchID(g.s.targetEntry("avd:A")); id != idA {
		t.Fatalf("the launch on avd:B changed avd:A's launch id from %s to %s", idA, id)
	}
	if attached, pill := g.s.targetStatus("avd:A"); !attached || !pill {
		t.Fatalf("after the launch on avd:B, avd:A attached %v pill %v", attached, pill)
	}
	if attached, pill := g.s.targetStatus("avd:B"); !attached || pill {
		t.Fatalf("avd:B before its attach report: attached %v pill %v", attached, pill)
	}
	resolves("avd:A", ":a")
	resolves("avd:B", ":b")
	resolves("avd:A", ":a")

	code, out := applyTo(t, g, "target=avd:C&project="+url.QueryEscape(root), nil)
	if code != 409 || out["code"] != "noLaunch" || fmt.Sprint(out["launchedOn"]) != "[avd:A avd:B]" {
		t.Fatalf("apply to a target with no launch: %d %v", code, out)
	}
}

func TestRelaunchOnTheSameTargetGetsANewID(t *testing.T) {
	s := &Server{}
	a := s.newLaunch("sim:A").id
	b := s.newLaunch("sim:A").id
	if a == "" || a == b {
		t.Fatalf("relaunch id %q then %q; a repeated id lets the previous process keep this launch's patches", a, b)
	}
	if c := s.newLaunch("sim:B").id; c == a || c == b {
		t.Fatalf("sim:B launch id %q collides with another target", c)
	}
}

// A restarted liveswap still draws the flag pill for an app whose loader said pillStays: the app
// sends no new baseline after the restart, so the flag is lost unless launches.json keeps it.
func TestPillStaysSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.newLaunch("sim:A")
	s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.a"})
	s.mu.Lock()
	st := s.launches["sim:A"]
	s.mu.Unlock()
	s.ingestReport(st, map[string]any{"event": "baseline", "pill": true, "pillStays": true})
	if !s.drawsFlagPill("sim:A") {
		t.Fatal("before the restart the flag pill is off for a pillStays loader")
	}

	s2, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !s2.drawsFlagPill("sim:A") {
		t.Fatal("after a restart the flag pill is off for an app whose loader said pillStays; the app's own pill shows the flag instead")
	}
}

func TestPillSeqStaysAheadAfterRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s.newLaunch("sim:A")
	s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.a"})
	s.mu.Lock()
	e := s.launches["sim:A"]
	e.pillSeq = time.Now().UnixMilli() + 10_000
	sent := e.pillSeq
	s.saveLaunchesLocked()
	s.mu.Unlock()

	s2, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	s2.mu.Lock()
	e2 := s2.launches["sim:A"]
	s2.advancePillSeq(e2)
	got := e2.pillSeq
	s2.mu.Unlock()
	if got <= sent {
		t.Fatalf("after restart the next pillSeq is %d, at or below the last one sent %d; the loader drops a pillSeq that does not move forward", got, sent)
	}
}
