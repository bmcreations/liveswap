package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The edit pill: the app's loader draws "Claude is making changes…" while an agent holds a loupe
// transaction on the app's target, a check once the change is on screen, and nothing otherwise.
// loupe owns the transaction (POST, DELETE and a long-polled GET on /api/transactions); liveswap
// opens and closes one around /apply and /begin, follows the target's with a watcher, and hands
// the pill to the loader on /next.

// transaction is loupe's record of one agent's edit on a target.
type transaction struct {
	ID        string `json:"id"`
	Target    string `json:"target"`
	Agent     string `json:"agent"`
	Session   string `json:"session"`
	State     string `json:"state"` // open, done, error, expired or cancelled
	Text      string `json:"text"`
	Files     int    `json:"files"`
	Detail    string `json:"detail"`
	Accent    string `json:"accent"` // the agent's cursor colour; loupe #208 and later
	OpenedAt  int64  `json:"openedAt"`
	ExpiresAt int64  `json:"expiresAt"`
	Seq       int64  `json:"seq"`
}

const (
	txPath = "/api/transactions"
	// txWait is the watcher's long poll. loupe caps it at 30 s; a shorter one ends inside any
	// client timeout and lets a stopped watcher notice sooner.
	txWait = 25 * time.Second
	// txRefresh is how often a running /apply renews its lease, well inside loupe's 90 s default.
	txRefresh = 30 * time.Second
	// donePillMs and errorPillMs bound how long a closed transaction's pill stays up. The loader
	// takes a done pill down after about 1.5 s on its own, and an error after 3 s.
	donePillMs  = 4000
	errorPillMs = 4000
	// errorDetailMax is the longest detail an error pill shows after "Edit failed"; a longer one
	// (a compiler message, say) is left to the /apply answer.
	errorDetailMax = 24
)

// errTxOff is what the transaction calls return once loupe has answered 404 on the route.
var errTxOff = errors.New("loupe has no /api/transactions route")

// txDo sends one request to /api/transactions. A 404 on GET or POST without loupe's JSON error
// means this loupe has no such route: the pill is turned off for the life of this server, with one
// log line. A 404 with one (a target loupe doesn't list yet) is an ordinary error.
func (s *Server) txDo(ctx context.Context, method string, q url.Values, body any, from http.Header) ([]byte, error) {
	if s.txIsOff() {
		return nil, errTxOff
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	c := s.loupe
	req, err := http.NewRequestWithContext(ctx, method, c.base+txPath+"?"+q.Encode(), rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, h := range passHeaders {
		if v := from.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
	// slow has no timeout short enough to cut a long poll; ctx bounds every call.
	resp, err := c.slow.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound && method != http.MethodDelete && !loupeError(b) {
		s.txTurnOff()
		return nil, errTxOff
	}
	if resp.StatusCode/100 != 2 {
		return nil, &statusError{txPath, resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return b, nil
}

// loupeError reports whether b is one of loupe's own JSON errors, such as {"error":"no target
// \"x\""} for a target loupe doesn't list. A loupe without the transaction routes answers 404 from
// its catch-all, with no such body.
func loupeError(b []byte) bool {
	var e struct {
		Error *string `json:"error"`
	}
	return json.Unmarshal(b, &e) == nil && e.Error != nil
}

func (s *Server) txIsOff() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txOff
}

func (s *Server) txTurnOff() {
	s.mu.Lock()
	was := s.txOff
	s.txOff = true
	s.mu.Unlock()
	if !was {
		log.Printf("liveswap: loupe answered 404 on %s, so it has no agent transactions; the edit pill is off until liveswap restarts", txPath)
	}
}

// txOpen opens the caller's transaction on target, or renews its lease and text.
func (s *Server) txOpen(ctx context.Context, target string, from http.Header, text string) (*transaction, error) {
	body := map[string]any{}
	if text != "" {
		body["text"] = text
	}
	b, err := s.txDo(ctx, http.MethodPost, url.Values{"target": {target}}, body, from)
	if err != nil {
		return nil, err
	}
	var t transaction
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s: %v", txPath, err)
	}
	return &t, nil
}

// txClose closes the caller's transaction on target. It returns nil, nil when the caller has none
// open: another agent's POST replaced it, its lease ran out, or it was never opened.
func (s *Server) txClose(ctx context.Context, target string, from http.Header, outcome, detail string) (*transaction, error) {
	q := url.Values{"target": {target}, "outcome": {outcome}}
	if detail != "" {
		q.Set("detail", clipBytes(detail, 120))
	}
	b, err := s.txDo(ctx, http.MethodDelete, q, nil, from)
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t transaction
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s: %v", txPath, err)
	}
	return &t, nil
}

// txGet reads target's transaction. With after >= 0 it long-polls until loupe's seq differs from
// after or txWait runs out.
func (s *Server) txGet(ctx context.Context, target string, after int64) (*transaction, int64, error) {
	q := url.Values{"target": {target}}
	if after >= 0 {
		q.Set("after", strconv.FormatInt(after, 10))
		q.Set("wait", txWait.String())
	}
	b, err := s.txDo(ctx, http.MethodGet, q, nil, http.Header{})
	if err != nil {
		return nil, 0, err
	}
	var env struct {
		Transaction *transaction `json:"transaction"`
		Seq         int64        `json:"seq"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, 0, fmt.Errorf("%s: %v", txPath, err)
	}
	return env.Transaction, env.Seq, nil
}

// clipBytes cuts s to at most n bytes without splitting a UTF-8 character.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

// pillFor is what the loader shows for t: nil for no pill. now is in Unix ms.
func pillFor(t *transaction, now int64) map[string]any {
	if t == nil {
		return nil
	}
	switch t.State {
	case "open":
		ttl := t.ExpiresAt - now
		if ttl <= 0 {
			return nil
		}
		return map[string]any{"id": t.ID, "state": "working", "text": workingText(t), "expiresAt": t.ExpiresAt, "accent": txAccent(t)}
	case "done":
		text := "Updated"
		if t.Detail != "" {
			text = "Updated in " + t.Detail
		}
		return map[string]any{"id": t.ID, "state": "done", "text": text, "ttlMs": donePillMs}
	case "error":
		p := map[string]any{"id": t.ID, "state": "error", "text": "Edit failed", "ttlMs": errorPillMs}
		if d := t.Detail; d != "" && utf8.RuneCountInString(d) <= errorDetailMax {
			p["detail"] = d
		}
		return p
	}
	return nil // expired, cancelled
}

// cursorPalette is loupe's agent cursor colours, in web/cursor.js's PALETTE order. It is the
// fallback for a loupe older than #208, whose transactions don't carry the agent's accent; the
// working pill's outline then still matches the cursor in loupe's viewer.
var cursorPalette = [...]string{"#FFB020", "#8B5CF6", "#EC4899", "#3B82F6"}

// txAccent is the working pill's outline colour: the accent loupe set on the transaction when it
// opened, or agentAccent when loupe sent none or something other than #RRGGBB.
func txAccent(t *transaction) string {
	if isHexColour(t.Accent) {
		return t.Accent
	}
	return agentAccent(t.Agent)
}

func isHexColour(s string) bool {
	if len(s) != 7 || s[0] != '#' {
		return false
	}
	for _, c := range s[1:] {
		if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
			return false
		}
	}
	return true
}

// agentAccent is the cursor colour loupe's viewer gives agent: web/cursor.js agentColor, a hash
// of the name's code points.
func agentAccent(agent string) string {
	var h uint32
	for _, r := range agent {
		h = h*31 + uint32(r)
	}
	return cursorPalette[h%uint32(len(cursorPalette))]
}

// workingText is the open pill's line: the transaction's text, or "<Agent> is making changes…".
func workingText(t *transaction) string {
	if t.Text != "" {
		return t.Text
	}
	if t.Agent == "" {
		return "Making changes…"
	}
	return agentName(t.Agent) + " is making changes…"
}

func samePill(a, b map[string]any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	for _, k := range []string{"id", "state", "text", "detail", "expiresAt"} {
		if fmt.Sprint(a[k]) != fmt.Sprint(b[k]) {
			return false
		}
	}
	return true
}

// setPill records the pill for st's target and wakes its /next when what it sends changes. A
// refreshed lease counts, since the loader takes the pill down when its ttlMs runs out.
func (s *Server) setPill(st *targetLaunch, p map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st.txPill = p
	if p != nil && p["state"] == "working" {
		// The agent has started on the flag: its pill takes the place of "Sending to <Agent>…".
		st.flagPill = nil
	}
	s.showPillLocked(st)
}

// showPillLocked makes st.pill the one pill the loader shows: an open transaction's, else the
// pill of a flag sent since, else the transaction's done or failed pill. Under s.mu.
func (s *Server) showPillLocked(st *targetLaunch) {
	p := st.txPill
	if st.flagPill != nil && (p == nil || p["state"] != "working") {
		p = st.flagPill
	}
	if samePill(st.pill, p) {
		st.pill = p
		return
	}
	st.pill = p
	if !st.pillHeld {
		s.advancePillSeq(st)
	}
}

// holdPill hides st's pill from the moment a change goes to the app (a patch published, a relaunch
// started) until the settle screenshots are taken, so they don't show it. A loader that says
// pillStays keeps its pill up instead, from /begin to done or failed, and reports where it is, so
// settle and the compare leave that area out (pillArea); its pill is never held.
func (s *Server) holdPill(st *targetLaunch, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on && st.pillStays {
		return
	}
	if st.pillHeld == on {
		return
	}
	st.pillHeld = on
	if st.pill != nil {
		s.advancePillSeq(st)
	}
}

// Under Server.mu.
func (s *Server) advancePillSeq(st *targetLaunch) {
	st.pillSeq++
	close(st.changed)
	st.changed = make(chan struct{})
	s.saveLaunchesLocked()
}

// pillLocked is the pill /next sends: none while held. A working pill's ttlMs counts from now,
// to the lease's end. Under Server.mu.
func (t *targetLaunch) pillLocked() map[string]any {
	if t.pillHeld || t.pill == nil {
		return nil
	}
	p := map[string]any{}
	for k, v := range t.pill {
		p[k] = v
	}
	if exp, ok := p["expiresAt"].(int64); ok {
		delete(p, "expiresAt")
		ttl := exp - time.Now().UnixMilli()
		if ttl <= 0 {
			return nil
		}
		p["ttlMs"] = ttl
	}
	return p
}

// watch makes sure a watcher follows target's transaction for st's app, replacing one on another
// target. Each launch has its own watcher, so two apps on two targets each show their own pill,
// and a change to one wakes only its own /next.
func (s *Server) watch(st *targetLaunch, target string) {
	if target == "" || s.loupe == nil || s.loupe.base == "" {
		return
	}
	s.mu.Lock()
	if s.txOff || st.watchTarget == target {
		s.mu.Unlock()
		return
	}
	if st.watchStop != nil {
		st.watchStop()
	}
	ctx, cancel := context.WithCancel(s.stopCtx())
	st.watchTarget, st.watchStop = target, cancel
	st.pill, st.txPill, st.flagPill = nil, nil, nil
	s.advancePillSeq(st)
	s.mu.Unlock()
	go s.runWatch(ctx, st, target)
}

// runWatch long-polls loupe for target's transaction and keeps st.pill in step with it. It starts,
// and starts again after an error, with a GET without after: loupe's seq survives a restart only as
// a value that never goes back, so the first read takes whatever seq loupe has.
func (s *Server) runWatch(ctx context.Context, st *targetLaunch, target string) {
	after := int64(-1)
	flags := false
	for ctx.Err() == nil {
		t, seq, err := s.txGet(ctx, target, after)
		if errors.Is(err, errTxOff) || ctx.Err() != nil {
			return
		}
		if err != nil {
			// A target loupe doesn't list (404 with loupe's error) has no transaction to show;
			// the watcher keeps asking, as the loader keeps polling, until loupe lists it.
			var se *statusError
			if errors.As(err, &se) && se.status == http.StatusNotFound {
				s.setPill(st, nil)
			}
			after = -1
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
			}
			continue
		}
		s.setPill(st, pillFor(t, time.Now().UnixMilli()))
		after = seq
		if !flags {
			// A loupe that lists this target's transaction can say when a flag reaches an agent.
			flags = true
			go s.runFlagWatch(ctx, st, target)
		}
	}
}

// watchTargetFor is the target a loader polling for st is on: the one it names (Android), else
// st's launch's, else the one st's watcher already follows.
func (s *Server) watchTargetFor(st *targetLaunch, target string) string {
	if target != "" {
		return target
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.rec.Target != "" {
		return st.rec.Target
	}
	return st.watchTarget
}

// beginShot is the screen /begin found before it opened a transaction: the before shot of the
// next /apply on that target, which would otherwise show the pill.
type beginShot struct {
	target string
	b      []byte
	at     time.Time
}

// handleBegin opens a transaction on loupe for the caller before it edits, so the app shows the
// pill while the agent works. /apply closes it.
func (s *Server) handleBegin(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	if target == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "code": "badRequest", "error": "target is required"})
		return
	}
	if s.txIsOff() {
		writeJSON(w, 200, map[string]any{"ok": true, "pill": false, "note": "loupe has no " + txPath + " route, so no pill is shown; /apply works without it"})
		return
	}
	// The screen before the edit, taken before the pill can appear on it.
	b, _ := s.loupe.screenshot(target, r.Header)
	s.mu.Lock()
	if s.begun == nil {
		s.begun = map[string]*beginShot{}
	}
	s.begun[target] = &beginShot{target, b, time.Now()}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	t, err := s.txOpen(ctx, target, r.Header, "")
	if errors.Is(err, errTxOff) {
		writeJSON(w, 200, map[string]any{"ok": true, "pill": false, "note": "loupe has no " + txPath + " route, so no pill is shown; /apply works without it"})
		return
	}
	var se *statusError
	if errors.As(err, &se) {
		var body any = se.body
		var m map[string]any
		if json.Unmarshal([]byte(se.body), &m) == nil {
			body = m
		}
		writeJSON(w, se.status, map[string]any{"ok": false, "code": "loupeRefused", "error": "loupe refused the transaction", "loupe": body})
		return
	}
	if err != nil {
		writeJSON(w, 502, map[string]any{"ok": false, "code": "loupeError", "error": err.Error()})
		return
	}
	st := s.targetEntry(target)
	s.watch(st, target)
	s.setPill(st, pillFor(t, time.Now().UnixMilli()))
	writeJSON(w, 200, map[string]any{"ok": true, "pill": true, "transaction": t})
}

// takeBegun returns and forgets /begin's shot of target, or nil.
func (s *Server) takeBegun(target string) *beginShot {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.begun[target]
	delete(s.begun, target)
	if b == nil {
		return nil
	}
	return b
}

// applyTx is one /apply's transaction: opened after the before shot, renewed while the apply
// runs, closed once on whichever path the apply ends.
type applyTx struct {
	s      *Server
	st     *targetLaunch // the launch whose app shows the pill
	target string
	from   http.Header
	opened chan struct{} // closed once the open was sent, or skipped
	stop   chan struct{} // ends the lease renewal
	closed bool
}

// openApplyTx opens (or renews) the caller's transaction once shot has run, so the before shot
// is taken without the pill, and renews it every txRefresh until close. A full build can outlast
// a lease.
func (s *Server) openApplyTx(st *targetLaunch, target string, from http.Header, shot func()) *applyTx {
	tx := &applyTx{s: s, st: st, target: target, from: from.Clone(), opened: make(chan struct{}), stop: make(chan struct{})}
	go func() {
		shot()
		if s.txIsOff() {
			close(tx.opened)
			return
		}
		ctx, cancel := context.WithTimeout(s.stopCtx(), 10*time.Second)
		t, err := s.txOpen(ctx, target, tx.from, "")
		cancel()
		if err == nil {
			s.watch(st, target)
			s.setPill(st, pillFor(t, time.Now().UnixMilli()))
		}
		close(tx.opened)
		if err != nil {
			return
		}
		tick := time.NewTicker(txRefresh)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				ctx, cancel := context.WithTimeout(s.stopCtx(), 10*time.Second)
				s.txOpen(ctx, target, tx.from, "")
				cancel()
			case <-tx.stop:
				return
			}
		}
	}()
	return tx
}

// setText renews the lease with new text, such as the rebuild fallback's.
func (tx *applyTx) setText(text string) {
	if tx == nil {
		return
	}
	<-tx.opened
	ctx, cancel := context.WithTimeout(tx.s.stopCtx(), 10*time.Second)
	defer cancel()
	if t, err := tx.s.txOpen(ctx, tx.target, tx.from, text); err == nil {
		tx.s.setPill(tx.st, pillFor(t, time.Now().UnixMilli()))
	}
}

// close ends the transaction with outcome and detail, once: later calls do nothing. It waits for
// the open, so a slow open cannot land after the close and leave a pill up for a whole lease.
func (tx *applyTx) close(outcome, detail string) {
	if tx == nil || tx.closed {
		return
	}
	tx.closed = true
	close(tx.stop)
	select {
	case <-tx.opened:
	case <-time.After(15 * time.Second):
	}
	ctx, cancel := context.WithTimeout(tx.s.stopCtx(), 10*time.Second)
	defer cancel()
	if t, err := tx.s.txClose(ctx, tx.target, tx.from, outcome, detail); err == nil && t != nil {
		tx.s.setPill(tx.st, pillFor(t, time.Now().UnixMilli()))
	}
}

// doneDetail is the closed transaction's detail for a successful apply: how long the change took
// to reach the screen. iOS reports shownMs; the Android runtime reports once it has applied and
// redrawn, which applyMs (publish to report) covers. A rebuild says how long the whole apply took.
func doneDetail(resp map[string]any, elapsed time.Duration) string {
	if resp["fallback"] != nil {
		return seconds(elapsed.Seconds() * 1000)
	}
	if t, ok := resp["timings"].(map[string]any); ok {
		if ms, ok := t["shownMs"].(float64); ok {
			return seconds(ms)
		}
	}
	if ms, ok := resp["applyMs"].(int64); ok {
		return seconds(float64(ms))
	}
	return ""
}

// seconds writes a duration the way the done pill reads it, "Updated in 0.3 s": tenths of a
// second, and never "0.0 s", since a 49 ms patch did take time.
func seconds(ms float64) string {
	return fmt.Sprintf("%.1f s", max(ms/1000, 0.1))
}

// rebuildText is the pill's line while the fallback rebuilds and relaunches the app.
func rebuildText(from http.Header) string {
	return agentName(from.Get("X-Loupe-Agent")) + " is rebuilding the app…"
}

// agentName is an X-Loupe-Agent value as the pill writes it: "claude" is "Claude".
func agentName(agent string) string {
	if agent == "" {
		return "Liveswap"
	}
	return strings.ToUpper(agent[:1]) + agent[1:]
}

// pillArea is where a target's pill has been, in the screen's pixels: the union of every area its
// loader reported (an "event":"pill" report, or a patch report's pillRect), so a working pill and
// a wider done pill are both covered. The loader reports it portrait, with the screen's size in
// the same pixels, so it scales to a screenshot of any size.
type pillArea struct {
	rect   image.Rectangle
	screen image.Point
}

// add takes one report's rect and screen, [x, y, w, h] and [w, h]. A different screen size (another
// device on the target, or a loader that measures differently) starts the union again.
func (a *pillArea) add(rect, screen any) {
	r, okR := intsOf(rect, 4)
	sc, okS := intsOf(screen, 2)
	if !okR || !okS || r[2] <= 0 || r[3] <= 0 || sc[0] <= 0 || sc[1] <= 0 {
		return
	}
	in := image.Rect(r[0], r[1], r[0]+r[2], r[1]+r[3])
	if p := image.Pt(sc[0], sc[1]); p != a.screen || a.rect.Empty() {
		a.screen, a.rect = p, in
		return
	}
	a.rect = a.rect.Union(in)
}

// in returns the area in a screenshot with bounds b, scaled from the screen's pixels and rounded
// outward. A screenshot turned the other way from the screen gets none: what the loader reports
// is portrait.
func (a pillArea) in(b image.Rectangle) image.Rectangle {
	if a.rect.Empty() || a.screen.X <= 0 || a.screen.Y <= 0 || b.Empty() {
		return image.Rectangle{}
	}
	if (b.Dx() > b.Dy()) != (a.screen.X > a.screen.Y) {
		return image.Rectangle{}
	}
	sx := float64(b.Dx()) / float64(a.screen.X)
	sy := float64(b.Dy()) / float64(a.screen.Y)
	r := image.Rect(
		b.Min.X+int(math.Floor(float64(a.rect.Min.X)*sx)), b.Min.Y+int(math.Floor(float64(a.rect.Min.Y)*sy)),
		b.Min.X+int(math.Ceil(float64(a.rect.Max.X)*sx)), b.Min.Y+int(math.Ceil(float64(a.rect.Max.Y)*sy)))
	return r.Intersect(b)
}

// answer is the area as /apply reports it: [x, y, w, h] in the screen's pixels and that screen's
// size, or nil for none.
func (a pillArea) answer() map[string]any {
	if a.rect.Empty() {
		return nil
	}
	return map[string]any{
		"rect":   []int{a.rect.Min.X, a.rect.Min.Y, a.rect.Dx(), a.rect.Dy()},
		"screen": []int{a.screen.X, a.screen.Y},
	}
}

// intsOf reads a JSON array of n numbers.
func intsOf(v any, n int) ([]int, bool) {
	xs, ok := v.([]any)
	if !ok || len(xs) != n {
		return nil, false
	}
	out := make([]int, n)
	for i, x := range xs {
		f, ok := x.(float64)
		if !ok || f != math.Trunc(f) || math.Abs(f) > 1e6 {
			return nil, false
		}
		out[i] = int(f)
	}
	return out, true
}

// pillMask is st's pill area while its loader keeps the pill up, for settle and the compare.
func (s *Server) pillMask(st *targetLaunch) pillArea {
	if st == nil {
		return pillArea{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !st.pillStays {
		return pillArea{}
	}
	return st.pillArea
}
