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
	g.s.newLaunch()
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
	s.newLaunch()
	s.startPrewarm()
	time.Sleep(50 * time.Millisecond)
	for i := 0; i < 3; i++ { // three launches during the first prewarm: one more run covers them
		time.Sleep(time.Millisecond)
		s.newLaunch()
		s.startPrewarm()
	}
	s.waitPrewarm()
	b, _ := os.ReadFile(marker)
	runs := strings.Fields(string(b))
	if len(runs) != 2 || runs[1] != s.currentLaunch() {
		t.Errorf("prewarms ran for %v, want two, the last for launch %s", runs, s.currentLaunch())
	}
}
