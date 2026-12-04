package main

import (
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHolderMapsTheListAndDropsWhatLeavesIt(t *testing.T) {
	dir := t.TempDir()
	a, b, empty := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "empty")
	os.WriteFile(a, []byte(strings.Repeat("a", 20000)), 0o644)
	os.WriteFile(b, []byte("b"), 0o644)
	os.WriteFile(empty, nil, 0o644)
	h := newToolHolder()
	h.logf = t.Logf
	h.hold([]string{a, b, empty, filepath.Join(dir, "missing"), dir})
	if n := h.count(); n != 2 {
		t.Fatalf("holding %d files; want a and b only", n)
	}
	h.hold([]string{b})
	if n := h.count(); n != 1 {
		t.Fatalf("holding %d files after a left the list; want 1", n)
	}
}

// The builder's toolchainFiles go to the holder, not to the app or the /apply response.
func TestToolchainFilesStayOutOfTheNotice(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "swift-frontend")
	os.WriteFile(tool, []byte("binary"), 0o755)
	g := newRig(t, writeBuilder(t, fmt.Sprintf(`echo "{\"name\":\"live-$LIVESWAP_SEQ.dylib\",\"toolchainFiles\":[\"%s\"]}"`, tool)))
	var mu sync.Mutex
	var seen []string
	stop := g.app(t, func(seq int64) string {
		mu.Lock()
		defer mu.Unlock()
		g.s.mu.Lock()
		b, _ := json.Marshal(g.s.newestLocked().latest)
		g.s.mu.Unlock()
		seen = append(seen, string(b))
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if _, ok := out["build"].(map[string]any)["toolchainFiles"]; ok {
		t.Fatalf("toolchainFiles in the response: %v", out["build"])
	}
	mu.Lock()
	for _, n := range seen {
		if strings.Contains(n, "toolchainFiles") {
			t.Fatalf("the app got toolchainFiles: %s", n)
		}
	}
	mu.Unlock()
	for i := 0; i < 100 && g.s.holder.count() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if g.s.holder.count() != 1 {
		t.Fatalf("holder has %d files; want the builder's one", g.s.holder.count())
	}
}

// A builder that answers LIVESWAP_PREWARM=toolchain with its list fills the holder at start-up,
// before any apply.
func TestHoldToolchainAtStartUp(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "ld")
	os.WriteFile(tool, []byte("binary"), 0o755)
	g := newRig(t, writeBuilder(t, fmt.Sprintf(`[ "$LIVESWAP_PREWARM" = toolchain ] || exit 3
echo "{\"toolchainFiles\":[\"%s\"]}"`, tool)))
	g.s.holdToolchain()
	for i := 0; i < 100 && g.s.holder.count() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if g.s.holder.count() != 1 {
		t.Fatalf("holder has %d files after start-up; want 1", g.s.holder.count())
	}
}

const autolinkBuild = `if [ -n "$LIVESWAP_AUTOLINK" ]; then al=true; else al=${FIRST_AUTOLINK:-false}; fi
echo "$LIVESWAP_SEQ $LIVESWAP_AUTOLINK $LIVESWAP_WEAKCHECK" >> "$LOG"
echo "{\"name\":\"live-$LIVESWAP_SEQ.dylib\",\"autolink\":$al}"`

func autolinkRig(t *testing.T, first string) (*rig, string) {
	log := filepath.Join(t.TempDir(), "builds")
	t.Setenv("LOG", log)
	t.Setenv("FIRST_AUTOLINK", first)
	return newRig(t, writeBuilder(t, autolinkBuild)), log
}

func refuseFirst() func(seq int64) string {
	return refuseFirstWith(`"error":"dlopen(/x/live.dylib, 0x000A): symbol not found in flat namespace '_$s5MapKit3MapVMn'"`)
}

// refuseFirstWith refuses the first patch with the report fields in refusal.
func refuseFirstWith(refusal string) func(seq int64) string {
	var mu sync.Mutex
	n := 0
	return func(seq int64) string {
		mu.Lock()
		defer mu.Unlock()
		n++
		if n == 1 {
			return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":false,%s}`, seq, refusal)
		}
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
	}
}

// buildLines is one "seq LIVESWAP_AUTOLINK LIVESWAP_WEAKCHECK" line per build.
func buildLines(t *testing.T, log string) []string {
	b, _ := os.ReadFile(log)
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// A patch linked without auto-link that the app refuses at dlopen is built once more with
// LIVESWAP_AUTOLINK=1, and that one is the apply's result.
func TestRefusedLoadIsRelinkedWithAutolink(t *testing.T) {
	g, log := autolinkRig(t, "false")
	stop := g.app(t, refuseFirst())
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	retry, _ := out["autolinkRetry"].(map[string]any)
	if retry == nil || !strings.Contains(fmt.Sprint(retry["error"]), "symbol not found") {
		t.Fatalf("autolinkRetry = %v", out["autolinkRetry"])
	}
	if out["build"].(map[string]any)["autolink"] != true || out["seq"] == retry["seq"] {
		t.Fatalf("the result is not the relinked build: build %v seq %v, retry %v", out["build"], out["seq"], retry)
	}
	lines := buildLines(t, log)
	if len(lines) != 2 || len(strings.Fields(lines[0])) != 1 || strings.Fields(lines[1])[1] != "1" {
		t.Fatalf("builds: %q; want one plain, then one with LIVESWAP_AUTOLINK=1", lines)
	}
}

// A patch the app refuses before dlopen because one of its weak symbols isn't loaded is built
// once more with auto-link for that patch only (LIVESWAP_AUTOLINK=patch), not for the plan.
func TestMissingWeakIsRelinkedForThePatch(t *testing.T) {
	g, log := autolinkRig(t, "false")
	stop := g.app(t, refuseFirstWith(`"code":"missingWeak","missing":["_GKErrorDomain"],"error":"weak symbol _GKErrorDomain not loaded"`))
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 200 || out["autolinkRetry"] == nil || out["build"].(map[string]any)["autolink"] != true {
		t.Fatalf("%d %v", code, out)
	}
	lines := buildLines(t, log)
	if len(lines) != 2 || strings.Fields(lines[1])[1] != "patch" {
		t.Fatalf("builds: %q; want one plain, then one with LIVESWAP_AUTOLINK=patch", lines)
	}
}

// Builds get LIVESWAP_WEAKCHECK=1 only while the app's last baseline said its loader checks weak
// symbols; a relaunch onto an older loader turns it off.
func TestBaselineSetsWeakCheck(t *testing.T) {
	g, log := autolinkRig(t, "false")
	stop := g.app(t, func(seq int64) string { return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq) })
	defer stop()
	waitPolling(t, g)
	baseline := func(body string) {
		resp, err := http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	for _, step := range []struct{ baseline, want string }{
		{"", ""},
		{`{"event":"baseline","bundle":"x","weakCheck":true}`, "1"},
		{`{"event":"baseline","bundle":"x"}`, ""},
	} {
		if step.baseline != "" {
			baseline(step.baseline)
		}
		if code, out := post(t, g, "sim:x"); code != 200 {
			t.Fatalf("%d %v", code, out)
		}
		lines := buildLines(t, log)
		if f := strings.Fields(lines[len(lines)-1]); (len(f) == 2) != (step.want != "") || (len(f) == 2 && f[1] != step.want) {
			t.Fatalf("after baseline %q the build line is %q; want LIVESWAP_WEAKCHECK=%q", step.baseline, lines[len(lines)-1], step.want)
		}
	}
}

// Builds get LIVESWAP_TOKENS=1 only while the app's last baseline said its loader reads redraw
// tokens; a relaunch onto an older loader turns it off.
func TestBaselineSetsTokens(t *testing.T) {
	log := filepath.Join(t.TempDir(), "builds")
	t.Setenv("LOG", log)
	g := newRig(t, writeBuilder(t, `echo "$LIVESWAP_SEQ tokens=$LIVESWAP_TOKENS" >> "$LOG"
echo "{\"name\":\"live-$LIVESWAP_SEQ.dylib\"}"`))
	stop := g.app(t, func(seq int64) string { return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq) })
	defer stop()
	waitPolling(t, g)
	for _, step := range []struct{ baseline, want string }{
		{"", "tokens="},
		{`{"event":"baseline","bundle":"x","weakCheck":true,"tokens":true}`, "tokens=1"},
		{`{"event":"baseline","bundle":"x","weakCheck":true}`, "tokens="},
	} {
		if step.baseline != "" {
			resp, err := http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(step.baseline))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		}
		if code, out := post(t, g, "sim:x"); code != 200 {
			t.Fatalf("%d %v", code, out)
		}
		lines := buildLines(t, log)
		if f := strings.Fields(lines[len(lines)-1]); f[len(f)-1] != step.want {
			t.Fatalf("after baseline %q the build line is %q; want %s", step.baseline, lines[len(lines)-1], step.want)
		}
	}
}

// A refusal of a patch that already used auto-link, or of one that never said, is not retried.
func TestRefusedLoadWithAutolinkIsNotRetried(t *testing.T) {
	g, log := autolinkRig(t, "true")
	stop := g.app(t, refuseFirst())
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 409 || out["code"] != "needsRebuild" || out["autolinkRetry"] != nil {
		t.Fatalf("%d %v", code, out)
	}
	if b, _ := os.ReadFile(log); strings.Count(string(b), "\n") != 1 {
		t.Fatalf("builds: %q; want one", b)
	}
}

// A before-shot that comes back after the patch was published may already show it, so the
// response leaves changed out rather than report a false "unchanged".
func TestLateBeforeShotIsNotCompared(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	drawn := solidPNG(t, color.Gray{200})
	calls := 0
	g.loupe.next = func() []byte {
		calls++
		if calls == 1 {
			time.Sleep(300 * time.Millisecond)
		}
		return drawn
	}
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	code, out := post(t, g, "sim:x")
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if _, ok := out["changed"]; ok || out["beforeLate"] != true {
		t.Fatalf("changed=%v beforeLate=%v; want changed left out", out["changed"], out["beforeLate"])
	}
}
