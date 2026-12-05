package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"testing"
	"time"
)

// dotPNG is a 40×80 gray picture, 100 everywhere but a 2×2 dot of v at (x, y): a screen whose
// spinner or content moved.
func dotPNG(t *testing.T, x, y int, v uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 40, 80))
	for i := range img.Pix {
		img.Pix[i] = 100
	}
	for dy := 0; dy < 2; dy++ {
		for dx := 0; dx < 2; dx++ {
			img.SetGray(x+dx, y+dy, color.Gray{v})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// staysRig is a rig whose target's loader keeps the pill up and reported its area: the top
// 20 px of a 400×800 screen, 100..300 across, which is the top 2 px, 10..30 across, of dotPNG.
func staysRig(t *testing.T) *rig {
	g := newRig(t, "true")
	g.s.cfg.SettleTimeout = 2 * time.Second
	st := g.s.targetEntry("t")
	g.s.ingestReport(st, map[string]any{"event": "baseline", "pill": true, "pillStays": true})
	g.s.ingestReport(st, map[string]any{"event": "pill", "rect": []any{100.0, 0.0, 200.0, 20.0}, "screen": []any{400.0, 800.0}})
	return g
}

func TestSettleLeavesTheStayingPillOut(t *testing.T) {
	for _, quiet := range []time.Duration{0, 40 * time.Millisecond} {
		g := staysRig(t)
		g.s.cfg.SettleQuiet = quiet
		// The spinner turns in the pill's area on every shot; nothing else moves.
		n := 0
		g.loupe.next = func() []byte {
			time.Sleep(5 * time.Millisecond)
			n++
			return dotPNG(t, 12+n%10, 0, uint8(n*20))
		}
		sh := g.s.settle("t", http.Header{})
		if sh.err != nil || !sh.stable || sh.ms > 1000 {
			t.Fatalf("quiet %v: settle = stable %v shots %d ms %d err %v; want stable at once", quiet, sh.stable, sh.shots, sh.ms, sh.err)
		}
	}
}

func TestSettleStillSeesMotionOutsideThePill(t *testing.T) {
	g := staysRig(t)
	g.s.cfg.SettleTimeout = 60 * time.Millisecond
	n := 0
	g.loupe.next = func() []byte { n++; return dotPNG(t, 20, 40, uint8(n)) }
	if sh := g.s.settle("t", http.Header{}); sh.stable {
		t.Fatalf("settle = stable after %d shots; motion below the pill should keep it unstable", sh.shots)
	}
}

func TestPixelsChangedLeavesThePillOut(t *testing.T) {
	g := staysRig(t)
	mask := g.s.pillMask(g.s.targetEntry("t"))
	plain := dotPNG(t, 0, 79-1, 100) // the dot matches the background
	if c, ok := pixelsChanged(plain, dotPNG(t, 15, 0, 0), mask); !ok || c {
		t.Fatalf("a pill drawn in its area: changed %v ok %v; want unchanged", c, ok)
	}
	if c, ok := pixelsChanged(plain, dotPNG(t, 15, 30, 0), mask); !ok || !c {
		t.Fatalf("a change below the pill: changed %v ok %v; want changed", c, ok)
	}
	if c, _ := pixelsChanged(plain, dotPNG(t, 15, 0, 0), pillArea{}); !c {
		t.Fatal("with no area, a change at the top should count")
	}
}

// On a physical iPhone the after shot, taken with the pill's window up, differs from the before
// shot by 1 to 3 levels in about 150k pixels on a no-op apply. That noise is not a change.
func TestPixelsChangedIgnoresNoiseWhileThePillIsUp(t *testing.T) {
	g := staysRig(t)
	mask := g.s.pillMask(g.s.targetEntry("t"))
	plain := dotPNG(t, 0, 79-1, 100)
	if c, ok := pixelsChanged(plain, dotPNG(t, 15, 40, 100+pillNoise), mask); !ok || c {
		t.Fatalf("a %d-level shift below the pill: changed %v ok %v; want unchanged", pillNoise, c, ok)
	}
	if c, ok := pixelsChanged(plain, dotPNG(t, 15, 40, 100-pillNoise-1), mask); !ok || !c {
		t.Fatalf("a %d-level shift below the pill: changed %v ok %v; want changed", pillNoise+1, c, ok)
	}
	if c, _ := pixelsChanged(plain, dotPNG(t, 15, 40, 101), pillArea{}); !c {
		t.Fatal("with no pill up, a 1-level shift should still count")
	}
}

func TestPillStaysIsNeverHeld(t *testing.T) {
	g := staysRig(t)
	st := g.s.targetEntry("t")
	g.s.holdPill(st, true)
	if st.pillHeld {
		t.Fatal("a pillStays loader's pill was held")
	}
	// A loader that doesn't say pillStays is held as before, and gets no mask.
	g.s.ingestReport(st, map[string]any{"event": "baseline", "pill": true})
	g.s.holdPill(st, true)
	if !st.pillHeld || !g.s.pillMask(st).rect.Empty() {
		t.Fatalf("older loader: held %v mask %v; want held and no mask", st.pillHeld, g.s.pillMask(st).rect)
	}
}

func TestPillAreaUnionsAndScales(t *testing.T) {
	var a pillArea
	a.add([]any{10.0, 0.0, 100.0, 50.0}, []any{1000.0, 2000.0})
	a.add([]any{5.0, 0.0, 50.0, 60.0}, []any{1000.0, 2000.0})
	if want := image.Rect(5, 0, 110, 60); a.rect != want {
		t.Fatalf("union = %v, want %v", a.rect, want)
	}
	// Half size, rounded outward.
	if got, want := a.in(image.Rect(0, 0, 500, 1000)), image.Rect(2, 0, 55, 30); got != want {
		t.Fatalf("scaled = %v, want %v", got, want)
	}
	if got := a.in(image.Rect(0, 0, 1000, 500)); !got.Empty() {
		t.Fatalf("a landscape shot got %v; want none", got)
	}
	// Bad reports change nothing; another screen size starts again.
	a.add([]any{1.0, 2.0}, []any{1000.0, 2000.0})
	a.add([]any{0.0, 0.0, 0.0, 10.0}, []any{1000.0, 2000.0})
	a.add([]any{0.5, 0.0, 10.0, 10.0}, []any{1000.0, 2000.0})
	if a.rect != image.Rect(5, 0, 110, 60) {
		t.Fatalf("a bad report changed the area to %v", a.rect)
	}
	a.add([]any{1.0, 2.0, 3.0, 4.0}, []any{300.0, 600.0})
	if a.rect != image.Rect(1, 2, 4, 6) || a.screen != image.Pt(300, 600) {
		t.Fatalf("new screen: %v %v", a.rect, a.screen)
	}
}

func TestSamePixelsExceptAcrossKinds(t *testing.T) {
	n := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	r := image.NewRGBA(image.Rect(0, 0, 4, 3))
	for i := range n.Pix {
		n.Pix[i], r.Pix[i] = 255, 255
	}
	r.Set(1, 1, color.RGBA{0, 0, 0, 255})
	skip := image.Rect(1, 1, 2, 2)
	if !samePixelsExcept(n, r, skip) || !samePixelsExcept(r, r, skip) {
		t.Fatal("a difference inside skip should not count")
	}
	n2 := image.NewNRGBA(n.Bounds())
	copy(n2.Pix, n.Pix)
	n2.Set(1, 1, color.NRGBA{0, 0, 0, 255})
	n2.Set(3, 1, color.NRGBA{0, 0, 0, 255})
	if samePixelsExcept(n, n2, skip) || samePixelsExcept(r, n2, skip) {
		t.Fatal("a difference beside skip on the same row should count")
	}
}

// The patch report carries the area too, so it is known before the first settle shot.
func TestPatchReportCarriesThePillArea(t *testing.T) {
	g := newRig(t, "true")
	st := g.s.targetEntry("t")
	g.s.ingestReport(st, map[string]any{"event": "baseline", "pill": true, "pillStays": true})
	g.s.ingestReport(st, map[string]any{"event": "patch", "seq": 1.0, "ok": true,
		"pillRect": []any{0.0, 0.0, 10.0, 10.0}, "pillScreen": []any{100.0, 200.0}})
	if a := g.s.pillMask(st).answer(); a == nil {
		t.Fatal("the patch report's pillRect was not taken")
	}
}
