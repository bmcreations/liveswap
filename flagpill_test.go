package main

import (
	"strings"
	"testing"
	"time"
)

// flagRig is a rig whose loupe has the flag routes, with avd:x's loader keeping its pill up
// (pillStays) or not, and the flag watcher past its first read. It holds flag 1, sent before the
// launch.
func flagRig(t *testing.T, stays bool) (*rig, *fakeTx, *fakeFlags, int64) {
	t.Helper()
	ff := newFakeFlags()
	ff.put(flagRecord{ID: 1, Target: "avd:x", To: &flagRecipient{Agent: "claude", Session: "s0"}})
	g, ftx, _ := newFlagRig(t, "true", ff)
	st := g.s.targetEntry("avd:x")
	g.s.mu.Lock()
	st.pillStays = stays
	g.s.mu.Unlock()
	have := int64(next(t, g, 0, 0)["pillSeq"].(float64))
	waitFlagPolls(t, ff, 2) // the first read, then the long poll
	return g, ftx, ff, have
}

// waitFlagPolls waits until the flag watcher has sent n GETs, so it has handled what came before.
func waitFlagPolls(t *testing.T, ff *fakeFlags, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ff.mu.Lock()
		got := len(ff.headers)
		ff.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("flag watcher sent fewer than %d GETs", n)
}

// pillNow is the pill /next would send for avd:x now.
func pillNow(g *rig) map[string]any {
	st := g.s.targetEntry("avd:x")
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	return st.pillLocked()
}

func flagPolls(ff *fakeFlags) int {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return len(ff.headers)
}

// A flag to an agent shows nothing while loupe captures its screen, then "Sending to Claude…", which
// the agent's transaction replaces in the same pill. A later revision of the flag shows nothing.
func TestFlagPillSentThenWorking(t *testing.T) {
	g, ftx, ff, have := flagRig(t, true)

	to := &flagRecipient{Agent: "claude", Session: "s1"}
	f := flagRecord{ID: 2, Target: "avd:x", To: to}
	f.Start.Pending = true
	n := flagPolls(ff)
	ff.put(f)
	waitFlagPolls(t, ff, n+1)
	if p := pillNow(g); p != nil {
		t.Fatalf("pill while the flag's screen is captured, or for the flag from before the launch: %v", p)
	}

	f.Start.Pending = false
	ff.put(f)
	p, have := pillUntil(t, g, have, "sent", func(p map[string]any) bool { return p != nil })
	if p["id"] != "flag-2" || p["state"] != "working" || p["text"] != "Sending to Claude…" || p["accent"] != agentAccent("claude") {
		t.Fatalf("sent pill %v", p)
	}
	if ttl := p["ttlMs"].(float64); ttl <= 0 || ttl > flagSentMs {
		t.Fatalf("sent pill ttlMs %v", ttl)
	}

	ftx.post("claude", "s1", "")
	p, have = pillUntil(t, g, have, "working", func(p map[string]any) bool { return p != nil && p["id"] == "tx1" })
	if p["text"] != "Claude is making changes…" {
		t.Fatalf("working pill %v", p)
	}

	ftx.del("claude", "s1", "done", "0.4 s")
	_, have = pillUntil(t, g, have, "done", func(p map[string]any) bool { return p != nil && p["state"] == "done" })

	// The agent reads the flag: loupe revises it, and the pill must not say "Sending" again.
	n = flagPolls(ff)
	ff.put(f)
	waitFlagPolls(t, ff, n+1)
	if p := pillNow(g); p != nil && strings.HasPrefix(p["text"].(string), "Sending") {
		t.Fatalf("a revised flag showed again: %v", p)
	}

	for _, h := range ff.headers {
		if h.Get("X-Loupe-Agent") != "" || h.Get("X-Loupe-Session") != "" {
			t.Fatalf("flag watcher sent agent headers, so loupe would count it as a listener: %v", h)
		}
	}
}

// Interrupts, flags still being reproduced and flags for no agent show nothing.
func TestFlagPillSkips(t *testing.T) {
	g, _, ff, have := flagRig(t, true)
	ff.put(flagRecord{ID: 2, Target: "avd:x", Kind: "interrupt", To: &flagRecipient{Agent: "claude"}})
	ff.put(flagRecord{ID: 3, Target: "avd:x", Watching: true, To: &flagRecipient{Agent: "claude"}})
	ff.put(flagRecord{ID: 4, Target: "avd:x", To: &flagRecipient{}})
	ff.put(flagRecord{ID: 5, Target: "avd:x", For: &flagRecipient{Agent: "codex", Session: "c1"}})
	p, _ := pillUntil(t, g, have, "for codex", func(p map[string]any) bool {
		if p != nil && p["id"] != "flag-5" {
			t.Fatalf("pill for a skipped flag: %v", p)
		}
		return p != nil
	})
	if p["text"] != "Sending to Codex…" {
		t.Fatalf("pill %v", p)
	}
}

// A loader that takes its pill down while a change lands gets no flag pill: its settle and
// compare don't leave the pill's area out.
func TestFlagPillNeedsPillStays(t *testing.T) {
	g, _, ff, _ := flagRig(t, false)
	n := flagPolls(ff)
	ff.put(flagRecord{ID: 2, Target: "avd:x", To: &flagRecipient{Agent: "claude", Session: "s1"}})
	waitFlagPolls(t, ff, n+1)
	if p := pillNow(g); p != nil {
		t.Fatalf("flag pill on a loader without pillStays: %v", p)
	}
}
