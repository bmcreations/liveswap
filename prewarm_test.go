package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// prewarmBuilder appends each prewarm's launch id to marker after a pause, and
// fails a patch build when no prewarm has finished, so an apply that raced the
// prewarm shows up as a 422.
func prewarmBuilder(t *testing.T, marker string) string {
	return writeBuilder(t, fmt.Sprintf(`
if [ -n "$LIVESWAP_PREWARM" ]; then
  [ -z "$LIVESWAP_SEQ" ] || { echo "prewarm got LIVESWAP_SEQ" >&2; exit 1; }
  sleep 0.4
  echo "$LIVESWAP_LAUNCH" >> %[1]q
  echo '{"prewarm":"ready"}'
  exit 0
fi
[ -s %[1]q ] || { echo "no prewarm finished" >&2; exit 1; }
`+okBuild+"\n", marker))
}

func TestApplyWaitsForThePrewarm(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "prewarmed")
	g := newRig(t, prewarmBuilder(t, marker))
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	g.s.relaunch()
	g.s.startPrewarm()
	code, out := post(t, g, "emulator-5554")
	if code != 200 {
		t.Fatalf("apply during prewarm: %d %v", code, out)
	}
	if w, _ := out["prewarmWaitMs"].(float64); w < 100 {
		t.Errorf("prewarmWaitMs = %v, want the apply to have waited for the prewarm", out["prewarmWaitMs"])
	}
	g.s.waitPrewarm()
	b, err := os.ReadFile(filepath.Join(g.s.cfg.DataDir, "prewarm.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(b, &row); err != nil {
		t.Fatalf("prewarm.jsonl %q: %v", b, err)
	}
	if r, _ := row["result"].(map[string]any); r["prewarm"] != "ready" || row["launch"] != g.s.currentLaunch() {
		t.Errorf("prewarm row %v, want result ready for launch %s", row, g.s.currentLaunch())
	}
}

func TestALaunchDuringAPrewarmGetsItsOwn(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "prewarmed")
	s, err := NewServer(Config{BuildCmd: prewarmBuilder(t, marker), BuildDir: t.TempDir(), DataDir: t.TempDir(), BuildTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	s.relaunch()
	s.startPrewarm()
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 3; i++ { // three launches during the first prewarm: one more run covers them
		time.Sleep(time.Millisecond)
		s.relaunch()
		s.startPrewarm()
	}
	s.waitPrewarm()
	b, _ := os.ReadFile(marker)
	runs := strings.Fields(string(b))
	if len(runs) != 2 || runs[1] != s.currentLaunch() {
		t.Errorf("prewarms ran for %v, want two, the last for launch %s", runs, s.currentLaunch())
	}
}

// A restarted liveswap warms liveswap-thunk for an iOS app it launched before the restart, so the
// first apply after an upgrade doesn't wait minutes for the thunk to build. That app sends no new
// launch, which is what warms it otherwise.
func TestRestartWarmsTheThunkForASavedIOSLaunch(t *testing.T) {
	thunk := mkfile(t, filepath.Join(t.TempDir(), "liveswap-thunk"), "")
	t.Setenv("LIVESWAP_THUNK", thunk)
	for _, tc := range []struct {
		platform string
		warm     bool
	}{{"ios-simulator", true}, {"android", false}} {
		dir := t.TempDir()
		s, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		s.newLaunch("t")
		s.recordLaunch(launchSpecRequest{Target: "t", Platform: tc.platform, Package: "com.example.a"})

		s2, err := NewServer(Config{DataDir: dir, SrcDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		// A warm runs in the background: wait for it, or give it time to show up when none should.
		wait := 300 * time.Millisecond
		if tc.warm {
			wait = 2 * time.Second
		}
		got := ""
		for deadline := time.Now().Add(wait); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			s2.thunkMu.Lock()
			got = s2.thunk
			s2.thunkMu.Unlock()
			if got != "" {
				break
			}
		}
		if tc.warm && got != thunk {
			t.Errorf("%s: after a restart the thunk is %q, not warmed; the first apply builds it", tc.platform, got)
		}
		if !tc.warm && got != "" {
			t.Errorf("%s: a restart warmed the iOS thunk for an Android launch", tc.platform)
		}
	}
}
