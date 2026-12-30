package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fallbackBuilder plays a builder that refuses every edit until a rebuild has run, then builds
// patches. calls.log gets one line per run: "rebuild" or "patch". Files in dir steer it:
// failrebuild makes the full build fail like xcodebuild would.
func fallbackBuilder(t *testing.T, dir string) string {
	t.Helper()
	return writeBuilder(t, fmt.Sprintf(`D=%q
if [ "$LIVESWAP_REBUILD" = 1 ]; then
  echo rebuild >> "$D/calls.log"
  if [ -f "$D/failrebuild" ]; then echo "A.swift:9: error: cannot find type 'Gone' in scope" >&2; exit 1; fi
  printf zipbytes > "$D/app.zip"
  touch "$D/rebuilt"
  echo "{\"app\":\"$D/App.app\",\"install\":\"$D/app.zip\",\"buildMs\":7,\"zipMs\":1}"
  exit 0
fi
echo patch >> "$D/calls.log"
if [ -f "$D/rebuilt" ]; then
  echo "{\"seq\":1,\"classes\":[],\"compileMs\":5}"
  exit 0
fi
echo "A.swift:3: error: new stored property 'count'; rebuild the app" >&2
echo '{"refused":[{"file":"A.swift","line":3,"reason":"new stored property '"'"'count'"'"'; rebuild the app"}]}'
exit 3
`, dir))
}

func calls(t *testing.T, dir string) []string {
	b, _ := os.ReadFile(filepath.Join(dir, "calls.log"))
	return strings.Fields(string(b))
}

// fallbackRig is a rig with the fallback on, a launch to repeat and an app that, when loupe
// launches it, sends its start report (event) and polls again, as a new process does.
func fallbackRig(t *testing.T, dir, platform, event string) *rig {
	t.Helper()
	g := newRig(t, fallbackBuilder(t, dir))
	g.s.cfg.Fallback = true
	g.s.cfg.RelaunchTimeout = 2 * time.Second
	target := "sim:A"
	if platform == "android" {
		target = "avd:P"
	}
	g.s.recordLaunch(launchSpecRequest{Target: target, Platform: platform, Package: "com.example.app"})
	g.loupe.onLaunch = func(map[string]any) {
		http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(`{"event":"`+event+`","ok":true}`))
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", g.ts.URL+"/next?after=999999999999", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	return g
}

func patchOK(seq int64) string {
	return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
}

func TestRefusedEditRebuildsInstallsAndRelaunches(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	defer g.app(t, patchOK)()
	waitPolling(t, g)

	code, out := post(t, g, "sim:A")
	if code != 200 || out["ok"] != true || out["fallback"] != "rebuild" {
		t.Fatalf("%d %v", code, out)
	}
	if out["reason"] != "A.swift:3: new stored property 'count'; rebuild the app" {
		t.Errorf("reason = %v", out["reason"])
	}
	if rs, _ := out["refused"].([]any); len(rs) != 1 {
		t.Errorf("refused = %v", out["refused"])
	}
	if out["state"] != "reset" || !strings.Contains(fmt.Sprint(out["note"]), "started over") {
		t.Errorf("the answer must say state was reset: state %v note %v", out["state"], out["note"])
	}
	if out["pid"] != float64(4321) {
		t.Errorf("pid = %v", out["pid"])
	}
	rb, _ := out["rebuild"].(map[string]any)
	for _, k := range []string{"buildMs", "installMs", "launchMs"} {
		if _, ok := rb[k].(float64); !ok {
			t.Errorf("rebuild.%s missing: %v", k, rb)
		}
	}
	if out["screenshot"] == nil || out["ui"] == nil {
		t.Errorf("want the relaunched screen and tree: %v", out)
	}
	g.loupe.mu.Lock()
	installs, qs, inputs := g.loupe.installs, g.loupe.installQs, g.loupe.inputs
	g.loupe.mu.Unlock()
	if len(installs) != 1 || string(installs[0]) != "zipbytes" || strings.Contains(qs[0], "allowTest") {
		t.Errorf("installs %q %v", installs, qs)
	}
	// A simulator launch with "with" always starts a new process: no terminate.
	if len(inputs) != 1 || inputs[0]["action"] != "launch" || inputs[0]["package"] != "com.example.app" ||
		fmt.Sprint(inputs[0]["with"]) != "[liveswap]" {
		t.Errorf("inputs %v", inputs)
	}
	if g.s.rebuildPending() {
		t.Error("still pending after the app reported")
	}

	// The next edit is a patch against the new build.
	code, out = post(t, g, "sim:A")
	if code != 200 || out["fallback"] != nil {
		t.Fatalf("second apply: %d %v", code, out)
	}
	if got := calls(t, dir); strings.Join(got, " ") != "patch rebuild patch" {
		t.Errorf("builder runs %v", got)
	}
	if len(g.loupe.installs) != 1 {
		t.Error("a patch must not install")
	}
}

func TestAndroidFallbackStopsTheAppBeforeLaunching(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "android", "attach")
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "avd:P")
	if code != 200 || out["fallback"] != "rebuild" {
		t.Fatalf("%d %v", code, out)
	}
	g.loupe.mu.Lock()
	defer g.loupe.mu.Unlock()
	if len(g.loupe.installQs) != 1 || !strings.Contains(g.loupe.installQs[0], "allowTest=1") {
		t.Errorf("install queries %v", g.loupe.installQs)
	}
	// Loupe leaves a running Android app alone on a launch, so it is stopped first.
	if len(g.loupe.inputs) != 2 || g.loupe.inputs[0]["action"] != "terminate" || g.loupe.inputs[1]["action"] != "launch" {
		t.Errorf("inputs %v", g.loupe.inputs)
	}
}

func TestPackageDiscoveryDiagnostic(t *testing.T) {
	for _, reason := range []string{"swiftPMUnavailable", "notCompiled", "missingFileList", "confirmed"} {
		t.Run(reason, func(t *testing.T) {
			g := fallbackRig(t, t.TempDir(), "ios-simulator", "baseline")
			notice := fmt.Sprintf(`"discovery":{"reason":%q,"files":1,"raw":"/private/App.swift","cause":"timeout","predicted":2}`, reason)
			if reason == "swiftPMUnavailable" {
				g.s.cfg.BuildCmd = writeBuilder(t, "echo 'private compiler output' >&2\necho '{"+notice+"}'\nexit 1")
			} else {
				app := filepath.Join(t.TempDir(), "app.zip")
				if err := os.WriteFile(app, []byte("zipbytes"), 0600); err != nil {
					t.Fatal(err)
				}
				g.s.cfg.BuildCmd = writeBuilder(t, fmt.Sprintf(`if [ "$LIVESWAP_REBUILD" = 1 ]; then
  echo '{"install":%q,%s}'
  exit 0
fi
echo '{"refused":[{"file":"private.swift","reason":"added in package Core"}]}'
exit 3`, app, notice))
			}
			defer g.app(t, patchOK)()
			waitPolling(t, g)
			code, out := post(t, g, "sim:A")
			d, _ := out["discovery"].(map[string]any)
			if d["reason"] != reason || d["raw"] != nil || d["files"] != float64(1) {
				t.Fatalf("%d %v", code, out)
			}
			row := readApplies(t, g)[0]
			if row["discovery"].(map[string]any)["reason"] != reason {
				t.Fatal(row)
			}
			if reason == "confirmed" {
				if code != 200 || d["report"] != nil {
					t.Fatal(out)
				}
				return
			}
			if code != 422 || d["next"] == nil {
				t.Fatal(out)
			}
			if reason == "swiftPMUnavailable" && d["cause"] != "timeout" || d["predicted"] != float64(2) {
				t.Fatal(d)
			}
			if reason != "swiftPMUnavailable" && (out["state"] != "reset" || g.s.rebuildPendingOn(g.s.targetEntry("sim:A"))) {
				t.Fatalf("the new baseline must match the relaunched app: %v", out)
			}
			name, _ := d["report"].(string)
			if got := row["discovery"].(map[string]any)["report"]; got != filepath.Base(name) {
				t.Fatalf("trace report = %v, want basename only", got)
			}
			b, err := os.ReadFile(name)
			if err != nil || !json.Valid(b) || !strings.Contains(string(b), reason) ||
				strings.Contains(string(b), "private") || strings.Contains(string(b), name) {
				t.Fatalf("%v %s", err, b)
			}
			if fi, _ := os.Stat(name); fi.Mode().Perm() != 0600 {
				t.Fatal(fi.Mode())
			}
		})
	}
}

func TestACompileErrorIsNotARefusal(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	g.s.cfg.BuildCmd = writeBuilder(t, fmt.Sprintf(`echo patch >> %q/calls.log
echo "A.swift:3: error: cannot find 'cuont' in scope" >&2
exit 1`, dir))
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "sim:A")
	if code != 422 || out["code"] != "buildFailed" || out["fallback"] != nil || out["refused"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	if !strings.Contains(fmt.Sprint(out["output"]), "cannot find 'cuont'") {
		t.Errorf("output %v", out["output"])
	}
	if got := calls(t, dir); len(got) != 1 {
		t.Errorf("builder runs %v, want the one patch build", got)
	}
	if len(g.loupe.installs) != 0 || len(g.loupe.inputs) != 0 {
		t.Errorf("a compile error installed or launched: %v %v", g.loupe.installQs, g.loupe.inputs)
	}
}

func TestRefusalNeedsTheExitCodeAndTheList(t *testing.T) {
	one := `{"refused":[{"file":"A.swift","line":3,"reason":"new stored property"}]}`
	for _, c := range []struct {
		exit int
		last string
		want string
	}{
		{3, one, "A.swift:3: new stored property"},
		{3, `{"refused":[{"file":"A.kt","reason":"class initializer changed"},{"file":"B.kt","reason":"x"}]}`, "A.kt: class initializer changed (and 1 more)"},
		{1, one, ""},              // a failure that printed a refusal line is still a failure
		{2, one, ""},              // argparse's usage error
		{3, "", ""},               // exit 3 with no line
		{3, "Killed: 9", ""},      // nor a non-JSON one
		{3, `{"refused":[]}`, ""}, // nothing refused
		{3, `{"refused":[{"line":3,"reason":"x"}]}`, ""}, // no file
	} {
		re := refusal(c.exit, c.last)
		got := ""
		if re != nil {
			got = re.reason()
		}
		if got != c.want {
			t.Errorf("refusal(%d, %q) = %q, want %q", c.exit, c.last, got, c.want)
		}
	}
}

func TestExecBuildReturnsARefusal(t *testing.T) {
	s := &Server{cfg: Config{BuildDir: t.TempDir(), BuildTimeout: 5 * time.Second}}
	run := func(cmd string) error {
		s.cfg.BuildCmd = cmd
		_, err := s.runBuild(context.Background(), nil, 1)
		return err
	}
	var re *refusedError
	if err := run(`echo '{"refused":[{"file":"A.swift","reason":"x"}]}'; exit 3`); !errors.As(err, &re) {
		t.Errorf("exit 3 with a refused list: %v, want a refusal", err)
	}
	if err := run(`echo oops >&2; exit 3`); err == nil || errors.As(err, &re) {
		t.Errorf("exit 3 with no list: %v, want a plain failure", err)
	}
}

func TestFallbackOffAnswersTheRefusal(t *testing.T) {
	for _, c := range []struct {
		name, target string
		on           bool
	}{
		{"per apply", "sim:A&fallback=0", true},
		{"flag off", "sim:A", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			g := fallbackRig(t, dir, "ios-simulator", "baseline")
			g.s.cfg.Fallback = c.on
			defer g.app(t, patchOK)()
			waitPolling(t, g)
			code, out := post(t, g, c.target)
			if code != 422 || out["code"] != "buildFailed" || out["fallback"] != nil {
				t.Fatalf("%d %v", code, out)
			}
			if rs, _ := out["refused"].([]any); len(rs) != 1 {
				t.Errorf("refused = %v", out["refused"])
			}
			if len(g.loupe.installs) != 0 || strings.Contains(strings.Join(calls(t, dir), " "), "rebuild") {
				t.Errorf("rebuilt with the fallback off: %v", calls(t, dir))
			}
		})
	}
}

func TestAFailedRebuildAnswersItsErrorAndKeepsPatching(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	os.WriteFile(filepath.Join(dir, "failrebuild"), nil, 0o644)
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "sim:A")
	if code != 422 || out["code"] != "rebuildFailed" || out["fallback"] != "rebuild" {
		t.Fatalf("%d %v", code, out)
	}
	if !strings.Contains(fmt.Sprint(out["output"]), "cannot find type 'Gone'") || out["reason"] == nil {
		t.Errorf("want the full build's output and the refusal: %v", out)
	}
	if len(g.loupe.installs) != 0 || len(g.loupe.inputs) != 0 || g.s.rebuildPending() {
		t.Errorf("a failed rebuild must leave the device and the baseline alone")
	}
	// The baseline the builder diffs against is still the one on the device, so the next apply
	// is a patch build, not a rebuild.
	post(t, g, "sim:A")
	if got := strings.Join(calls(t, dir), " "); !strings.HasPrefix(got, "patch rebuild patch") {
		t.Errorf("builder runs %q", got)
	}
}

func TestAFailedInstallIsFinishedByTheNextApply(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	g.loupe.installFail = 422
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "sim:A")
	if code != 502 || out["code"] != "installFailed" || !g.s.rebuildPending() {
		t.Fatalf("%d %v pending %v", code, out, g.s.rebuildPending())
	}
	// With the fallback off a patch can't go out: the builder's baseline is a build the device lacks.
	if code, out := post(t, g, "sim:A&fallback=0"); code != 409 || out["code"] != "rebuildPending" {
		t.Errorf("fallback off while pending: %d %v", code, out)
	}
	g.loupe.mu.Lock()
	g.loupe.installFail = 0
	g.loupe.mu.Unlock()
	code, out = post(t, g, "sim:A")
	if code != 200 || out["fallback"] != "rebuild" || out["reason"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	if got := strings.Join(calls(t, dir), " "); got != "patch rebuild rebuild" {
		t.Errorf("builder runs %q, want the pending apply to go straight to a rebuild", got)
	}
	if g.s.rebuildPending() {
		t.Error("still pending")
	}
}

func TestNoStartReportKeepsTheRebuildPending(t *testing.T) {
	dir := t.TempDir()
	g := fallbackRig(t, dir, "ios-simulator", "baseline")
	g.s.cfg.RelaunchTimeout = 300 * time.Millisecond
	g.loupe.onLaunch = nil
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "sim:A")
	if code != 504 || out["code"] != "noStartReport" || !g.s.rebuildPending() {
		t.Fatalf("%d %v", code, out)
	}
}

func TestNoLaunchToRepeat(t *testing.T) {
	dir := t.TempDir()
	g := newRig(t, fallbackBuilder(t, dir))
	g.s.cfg.Fallback = true
	defer g.app(t, patchOK)()
	waitPolling(t, g)
	code, out := post(t, g, "sim:A")
	if code != 409 || out["code"] != "noLaunch" || out["reason"] == nil {
		t.Fatalf("%d %v", code, out)
	}
	if len(calls(t, dir)) != 1 || len(g.loupe.installs) != 0 {
		t.Errorf("rebuilt with no launch to repeat: %v", calls(t, dir))
	}
}

func TestLaunchSpecRecordsTheLaunchAndNamesTheSocket(t *testing.T) {
	src, data := t.TempDir(), t.TempDir()
	for script, body := range map[string]string{
		"android/agent/build.sh":   `mkdir -p "$2" && touch "$2/libliveswap.so"`,
		"android/runtime/build.sh": `mkdir -p "$1" && touch "$1/liveswap_runtime.dex"`,
	} {
		p := filepath.Join(src, script)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755)
	}
	cfg := Config{Name: "liveswap-fb", BuildCmd: `echo '{}'`, BuildDir: t.TempDir(), DataDir: data, SrcDir: src, BuildTimeout: 5 * time.Second}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", "/launch-spec", strings.NewReader(`{"target":"avd:P","platform":"android","package":"com.x","abi":"x86_64"}`))
	w := httptest.NewRecorder()
	s.handleLaunchSpec(w, req)
	s.waitPrewarm()
	var ans struct {
		Agent struct {
			Options map[string]string `json:"options"`
		} `json:"agent"`
		Reverse string `json:"reverse"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &ans); err != nil || ans.Reverse != "liveswap-fb" || ans.Agent.Options["server"] != "local://liveswap-fb" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// A restarted server still knows what to relaunch.
	s2, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := s2.launchRecorded(); !ok || l != (launchRecord{Target: "avd:P", Platform: "android", Package: "com.x"}) {
		t.Errorf("launch after restart = %+v %v", l, ok)
	}
}
