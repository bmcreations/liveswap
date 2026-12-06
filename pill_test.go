package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTx is loupe's /api/transactions as loupe's thread reads the contract: GET answers
// {"transaction": T|null, "seq": n}; POST and DELETE answer T; a POST from another caller replaces
// the open transaction; every change, including the drop to null after the readable window,
// advances seq, which never goes back.
type fakeTx struct {
	mu      sync.Mutex
	cur     *transaction
	seq     int64
	changed chan struct{}
	ids     int
	refuse  bool // POST answers 409 claimedBy
	// unlisted: loupe doesn't list the target, and answers 404 with its JSON error
	unlisted bool
	window   time.Duration // how long a closed transaction stays readable
	lease    time.Duration
	drop     *time.Timer
	expire   *time.Timer
	calls    []string // "POST claude", "DELETE claude done <detail>", ...
}

func newFakeTx() *fakeTx {
	return &fakeTx{changed: make(chan struct{}), window: 300 * time.Millisecond, lease: 90 * time.Second}
}

func (f *fakeTx) bumpLocked() {
	f.seq = max(f.seq+1, time.Now().UnixMilli())
	if f.cur != nil {
		f.cur.Seq = f.seq
	}
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *fakeTx) snapshot() *transaction {
	if f.cur == nil {
		return nil
	}
	c := *f.cur
	return &c
}

// endLocked closes the current transaction as state and drops it after the readable window.
func (f *fakeTx) endLocked(state, detail string) {
	f.cur.State, f.cur.Detail = state, detail
	f.bumpLocked()
	if f.expire != nil {
		f.expire.Stop()
	}
	ended := f.cur
	f.drop = time.AfterFunc(f.window, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.cur == ended {
			f.cur = nil
			f.bumpLocked()
		}
	})
}

func (f *fakeTx) post(agent, session, text string) (*transaction, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "POST "+agent+" "+text)
	if f.refuse {
		return nil, 409
	}
	now := time.Now().UnixMilli()
	if c := f.cur; c != nil && c.State == "open" && c.Agent == agent && c.Session == session {
		c.ExpiresAt = now + f.lease.Milliseconds()
		if text != "" {
			c.Text = text
		}
	} else {
		if f.drop != nil {
			f.drop.Stop()
		}
		f.ids++
		f.cur = &transaction{ID: fmt.Sprintf("tx%d", f.ids), Target: "avd:x", Agent: agent, Session: session,
			State: "open", Text: text, OpenedAt: now, ExpiresAt: now + f.lease.Milliseconds()}
	}
	f.bumpLocked()
	if f.expire != nil {
		f.expire.Stop()
	}
	open := f.cur
	f.expire = time.AfterFunc(f.lease, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.cur == open && open.State == "open" {
			f.endLocked("expired", "")
		}
	})
	return f.snapshot(), 200
}

func (f *fakeTx) del(agent, session, outcome, detail string) (*transaction, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace("DELETE "+agent+" "+outcome+" "+detail))
	c := f.cur
	if c == nil || c.State != "open" || c.Agent != agent || c.Session != session {
		return nil, 404
	}
	if outcome == "" {
		outcome = "done"
	}
	f.endLocked(outcome, detail)
	return f.snapshot(), 200
}

func (f *fakeTx) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	unlisted := f.unlisted
	f.mu.Unlock()
	if unlisted {
		writeJSON(w, 404, map[string]any{"error": fmt.Sprintf("no target %q", q.Get("target"))})
		return
	}
	agent, session := r.Header.Get("X-Loupe-Agent"), r.Header.Get("X-Loupe-Session")
	switch r.Method {
	case "POST":
		var body struct {
			Text string `json:"text"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		t, code := f.post(agent, session, body.Text)
		if code != 200 {
			http.Error(w, `{"error":"target is claimed","claimedBy":{"agent":"codex"}}`, code)
			return
		}
		writeJSON(w, 200, t)
	case "DELETE":
		t, code := f.del(agent, session, q.Get("outcome"), q.Get("detail"))
		if code != 200 {
			http.Error(w, `{"error":"no open transaction"}`, code)
			return
		}
		writeJSON(w, 200, t)
	case "GET":
		f.mu.Lock()
		if a := q.Get("after"); a != "" {
			after, _ := strconv.ParseInt(a, 10, 64)
			wait, _ := time.ParseDuration(q.Get("wait"))
			if wait <= 0 || wait > 30*time.Second {
				wait = 30 * time.Second
			}
			if after == f.seq {
				ch := f.changed
				f.mu.Unlock()
				select {
				case <-ch:
				case <-time.After(wait):
				case <-r.Context().Done():
					return
				}
				f.mu.Lock()
			}
		}
		out := map[string]any{"transaction": f.snapshot(), "seq": f.seq}
		f.mu.Unlock()
		writeJSON(w, 200, out)
	}
}

func (f *fakeTx) state() (*transaction, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot(), append([]string(nil), f.calls...)
}

// newTxRig is newRig with a loupe that has the transaction routes.
func newTxRig(t *testing.T, build string) (*rig, *fakeTx) {
	g, ftx, _ := newFlagRig(t, build, nil)
	return g, ftx
}

// newFlagRig is newTxRig whose loupe answers /api/flags from ff; nil answers 404, as a loupe
// without the route does.
func newFlagRig(t *testing.T, build string, ff *fakeFlags) (*rig, *fakeTx, *fakeFlags) {
	t.Helper()
	fl, ftx := &fakeLoupe{}, newFakeTx()
	lts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == flagsPath {
			if ff == nil {
				http.NotFound(w, r)
				return
			}
			ff.ServeHTTP(w, r)
			return
		}
		if r.URL.Path != txPath {
			fl.ServeHTTP(w, r)
			return
		}
		fl.mu.Lock()
		fl.paths = append(fl.paths, r.Method+" "+r.URL.String())
		fl.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", 401)
			return
		}
		ftx.ServeHTTP(w, r)
	}))
	t.Cleanup(lts.Close)
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", BuildCmd: build, BuildDir: t.TempDir(), DataDir: t.TempDir(),
		BuildTimeout: 5 * time.Second, ReportTimeout: 600 * time.Millisecond, PollWindow: time.Second, SettleTimeout: 0})
	if err != nil {
		t.Fatal(err)
	}
	// The watcher's long poll ends with the server.
	stop, cancel := context.WithCancel(context.Background())
	s.stop = stop
	t.Cleanup(cancel)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &rig{s: s, ts: ts, loupe: fl}, ftx, ff
}

// fakeFlags is loupe's flag list for one target: GET with after and waitMs long-polls for a
// flag revised after it, as loupe's flagStore.wait does.
type fakeFlags struct {
	mu      sync.Mutex
	rev     uint64
	flags   []flagRecord
	changed chan struct{}
	headers []http.Header // each GET's headers
}

func newFakeFlags() *fakeFlags { return &fakeFlags{changed: make(chan struct{})} }

// put stores f (by id) with a new revision and wakes the waiters.
func (ff *fakeFlags) put(f flagRecord) {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.rev++
	f.Rev = ff.rev
	for i := range ff.flags {
		if ff.flags[i].ID == f.ID {
			ff.flags[i] = f
			close(ff.changed)
			ff.changed = make(chan struct{})
			return
		}
	}
	ff.flags = append(ff.flags, f)
	close(ff.changed)
	ff.changed = make(chan struct{})
}

func (ff *fakeFlags) since(after uint64) []flagRecord {
	out := []flagRecord{}
	for _, f := range ff.flags {
		if f.Rev > after {
			out = append(out, f)
		}
	}
	return out
}

func (ff *fakeFlags) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	after, _ := strconv.ParseUint(q.Get("after"), 10, 64)
	ff.mu.Lock()
	ff.headers = append(ff.headers, r.Header.Clone())
	for q.Get("waitMs") != "" && len(ff.since(after)) == 0 {
		ch := ff.changed
		ff.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
			return
		}
		ff.mu.Lock()
	}
	out := map[string]any{"rev": ff.rev, "flags": ff.since(after)}
	ff.mu.Unlock()
	writeJSON(w, 200, out)
}

// next is one /next poll from a loader that takes the pill, with the answer's fields.
func next(t *testing.T, g *rig, after, pill int64) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/next?after=%d&pill=%d&target=avd:x", g.ts.URL, after, pill), nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/next: %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["pillSeq"]; !ok {
		t.Fatalf("/next answer without pillSeq: %v", m)
	}
	return m
}

// pillUntil polls /next until the pill matches ok, and returns the last pillSeq.
func pillUntil(t *testing.T, g *rig, have int64, what string, ok func(p map[string]any) bool) (map[string]any, int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		m := next(t, g, 0, have)
		have = int64(m["pillSeq"].(float64))
		p, _ := m["pill"].(map[string]any)
		if ok(p) {
			return p, have
		}
	}
	t.Fatalf("no pill %s", what)
	return nil, 0
}

func beginReq(t *testing.T, g *rig, target string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", g.ts.URL+"/begin?target="+target, nil)
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-Loupe-Agent", "claude")
	req.Header.Set("X-Loupe-Session", "s1")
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

// The watcher follows loupe's transaction for the loader's target: another agent's open, a
// replacement by a new caller, a close with its detail, and the drop to null.
func TestPillWatcherFollowsLoupe(t *testing.T) {
	g, ftx := newTxRig(t, "true")
	m := next(t, g, 0, 0)
	if m["pill"] != nil {
		t.Fatalf("pill before any transaction: %v", m)
	}
	have := int64(m["pillSeq"].(float64))

	ftx.post("codex", "c1", "")
	p, have := pillUntil(t, g, have, "working", func(p map[string]any) bool { return p != nil })
	if p["state"] != "working" || p["text"] != "Codex is making changes…" || p["id"] != "tx1" {
		t.Fatalf("working pill %v", p)
	}
	if ttl := p["ttlMs"].(float64); ttl <= 0 || ttl > 90000 {
		t.Fatalf("ttlMs %v", ttl)
	}

	// A second caller's POST replaces the transaction: a new id is a change.
	ftx.post("claude", "s2", "Renaming the button")
	p, have = pillUntil(t, g, have, "replaced", func(p map[string]any) bool { return p != nil && p["id"] == "tx2" })
	if p["state"] != "working" || p["text"] != "Renaming the button" {
		t.Fatalf("replaced pill %v", p)
	}

	ftx.del("claude", "s2", "done", "0.4 s")
	p, have = pillUntil(t, g, have, "done", func(p map[string]any) bool { return p != nil && p["state"] == "done" })
	if p["text"] != "Updated in 0.4 s" || p["detail"] != nil || p["ttlMs"].(float64) <= 0 {
		t.Fatalf("done pill %v", p)
	}
	pillUntil(t, g, have, "gone", func(p map[string]any) bool { return p == nil })
}

// An expired lease takes the pill down.
func TestPillExpiredLease(t *testing.T) {
	g, ftx := newTxRig(t, "true")
	ftx.mu.Lock()
	ftx.lease = 400 * time.Millisecond
	ftx.mu.Unlock()
	have := int64(next(t, g, 0, 0)["pillSeq"].(float64))
	ftx.post("codex", "c1", "")
	_, have = pillUntil(t, g, have, "working", func(p map[string]any) bool { return p != nil })
	pillUntil(t, g, have, "gone after expiry", func(p map[string]any) bool { return p == nil })
}

// A loupe without the route answers 404: liveswap logs it once, stops calling the route, answers
// /begin without a pill, and /apply still works.
func TestPillOffWithoutLoupeRoute(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	g := newRig(t, writeBuilder(t, okBuild))
	for i := 0; i < 2; i++ {
		code, out := beginReq(t, g, "avd:x")
		if code != 200 || out["pill"] != false {
			t.Fatalf("begin %d: %d %v", i, code, out)
		}
	}
	stop := g.app(t, func(seq int64) string {
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"downloadMs":1,"redefineMs":1,"recomposeMs":1}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	if code, out := post(t, g, "avd:x"); code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	if m := next(t, g, 0, 0); m["pill"] != nil {
		t.Fatalf("pill with no route: %v", m)
	}
	g.loupe.mu.Lock()
	calls := 0
	for _, p := range g.loupe.paths {
		if strings.HasPrefix(p, txPath) {
			calls++
		}
	}
	g.loupe.mu.Unlock()
	if calls != 1 {
		t.Fatalf("%d calls to %s after its 404, want 1", calls, txPath)
	}
	if n := strings.Count(logs.String(), "edit pill is off"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, logs.String())
	}
}

// /begin takes the screen before it opens the transaction, forwards the caller's identity, and
// the next /apply uses that screen as its before shot, then closes the transaction as done.
// The patch notice carries no pill, so the settle screenshots are taken with the pill down.
func TestBeginThenApply(t *testing.T) {
	g, ftx := newTxRig(t, writeBuilder(t, okBuild))
	code, out := beginReq(t, g, "avd:x")
	if code != 200 || out["pill"] != true {
		t.Fatalf("begin: %d %v", code, out)
	}
	tr := out["transaction"].(map[string]any)
	if tr["agent"] != "claude" || tr["session"] != "s1" || tr["state"] != "open" {
		t.Fatalf("transaction %v", tr)
	}
	g.loupe.mu.Lock()
	paths := strings.Join(g.loupe.paths, " ")
	g.loupe.mu.Unlock()
	if !strings.HasPrefix(paths, "/api/screenshot?target=avd%3Ax POST /api/transactions") {
		t.Fatalf("begin's loupe calls %s, want the screenshot before the open", paths)
	}

	// The app: a loader that takes the pill, and records what came with each patch.
	var mu sync.Mutex
	var withPatch []any
	var pills []map[string]any
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		var after, have int64
		for ctx.Err() == nil {
			req, _ := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/next?after=%d&pill=%d&target=avd:x", g.ts.URL, after, have), nil)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			var m map[string]any
			json.NewDecoder(resp.Body).Decode(&m)
			resp.Body.Close()
			if m == nil {
				continue
			}
			ps, ok := m["pillSeq"].(float64)
			if !ok {
				t.Errorf("/next answer without pillSeq: %v", m)
				return
			}
			have = int64(ps)
			p, _ := m["pill"].(map[string]any)
			mu.Lock()
			pills = append(pills, p)
			mu.Unlock()
			if s, ok := m["seq"].(float64); ok {
				after = int64(s)
				mu.Lock()
				pill, ok := m["pill"]
				if !ok {
					pill = "no pill key"
				}
				withPatch = append(withPatch, pill)
				mu.Unlock()
				http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(fmt.Sprintf(
					`{"event":"patch","seq":%d,"ok":true,"downloadMs":1,"redefineMs":1,"recomposeMs":1}`, after)))
			}
		}
	}()
	defer func() { cancel(); <-done }()
	waitPolling(t, g)

	code, out = post(t, g, "avd:x")
	if code != 200 {
		t.Fatalf("apply: %d %v", code, out)
	}
	if bs, _ := out["beforeShot"].(map[string]any); bs["from"] != "begin" {
		t.Fatalf("beforeShot %v", out["beforeShot"])
	}
	cur, calls := ftx.state()
	if cur == nil || cur.ID != "tx1" || cur.State != "done" || !strings.HasSuffix(cur.Detail, " s") {
		t.Fatalf("transaction after apply %+v (calls %v)", cur, calls)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(withPatch) != 1 || withPatch[0] != nil {
		t.Fatalf("pill sent with the patch: %v", withPatch)
	}
	sawWorking, sawDone := false, false
	for _, p := range pills {
		sawWorking = sawWorking || p != nil && p["state"] == "working"
		sawDone = sawDone || p != nil && p["state"] == "done"
	}
	if !sawWorking {
		t.Fatalf("the app never saw the working pill: %v", pills)
	}
	_ = sawDone // the done pill can arrive after the reply; TestPillWatcherFollowsLoupe covers it
}

// Another agent's claim on the target refuses /begin with loupe's answer.
func TestBeginRefused(t *testing.T) {
	g, ftx := newTxRig(t, "true")
	ftx.mu.Lock()
	ftx.refuse = true
	ftx.mu.Unlock()
	code, out := beginReq(t, g, "avd:x")
	if code != 409 || out["code"] != "loupeRefused" || !strings.Contains(fmt.Sprint(out["loupe"]), "claimedBy") {
		t.Fatalf("%d %v", code, out)
	}
}

// A failed build closes the apply's transaction as an error with the reason.
func TestApplyBuildFailedClosesTransaction(t *testing.T) {
	g, ftx := newTxRig(t, writeBuilder(t, `echo "e: Foo.kt:3 unresolved" >&2; exit 1`))
	stop := g.app(t, func(int64) string { return "" })
	defer stop()
	waitPolling(t, g)
	if code, out := post(t, g, "avd:x"); code != 422 {
		t.Fatalf("%d %v", code, out)
	}
	cur, calls := ftx.state()
	if cur == nil || cur.State != "error" || cur.Detail != "buildFailed" {
		t.Fatalf("transaction %+v, calls %v", cur, calls)
	}
}

// When another caller's POST replaces the apply's transaction, the apply's DELETE gets 404, which
// is not an error: the apply answers 200 and leaves the other transaction open.
func TestApplyTransactionReplaced(t *testing.T) {
	g, ftx := newTxRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, func(seq int64) string {
		ftx.post("codex", "c1", "")
		return fmt.Sprintf(`{"event":"patch","seq":%d,"ok":true,"downloadMs":1,"redefineMs":1,"recomposeMs":1}`, seq)
	})
	defer stop()
	waitPolling(t, g)
	if code, out := post(t, g, "avd:x"); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	cur, calls := ftx.state()
	if cur == nil || cur.Agent != "codex" || cur.State != "open" {
		t.Fatalf("transaction %+v, calls %v", cur, calls)
	}
	if !strings.Contains(strings.Join(calls, "|"), "DELETE claude done") {
		t.Fatalf("the apply never closed its transaction: %v", calls)
	}
}

// An apply refused before it opens its own transaction closes the one /begin opened.
func TestApplyRefusedClosesBegin(t *testing.T) {
	g, ftx := newTxRig(t, writeBuilder(t, okBuild))
	if code, out := beginReq(t, g, "avd:x"); code != 200 {
		t.Fatalf("begin: %d %v", code, out)
	}
	if code, out := post(t, g, "avd:x"); code != 409 || out["code"] != "appNotPolling" {
		t.Fatalf("%d %v", code, out)
	}
	cur, calls := ftx.state()
	if cur == nil || cur.State != "error" || cur.Detail != "appNotPolling" {
		t.Fatalf("transaction %+v, calls %v", cur, calls)
	}
}

// A 404 with loupe's JSON error is a target loupe doesn't list yet, not a loupe without the
// route: /begin answers it, the pill stays on, and the watcher picks the target up once listed.
func TestPillTargetNotListed(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	g, ftx := newTxRig(t, "true")
	ftx.mu.Lock()
	ftx.unlisted = true
	ftx.mu.Unlock()
	code, out := beginReq(t, g, "avd:x")
	if code != 404 || out["code"] != "loupeRefused" || !strings.Contains(fmt.Sprint(out["loupe"]), "no target") {
		t.Fatalf("begin: %d %v", code, out)
	}
	m := next(t, g, 0, 0)
	if m["pill"] != nil {
		t.Fatalf("pill for an unlisted target: %v", m)
	}
	ftx.mu.Lock()
	ftx.unlisted = false
	ftx.mu.Unlock()
	ftx.post("codex", "c1", "")
	pillUntil(t, g, int64(m["pillSeq"].(float64)), "once listed", func(p map[string]any) bool { return p != nil && p["state"] == "working" })
	if g.s.txIsOff() || strings.Contains(logs.String(), "edit pill is off") {
		t.Fatalf("pill turned off for an unlisted target: %s", logs.String())
	}
}

// The done pill's detail is tenths of a second, and a patch faster than that still reads as 0.1 s.
func TestDoneDetail(t *testing.T) {
	cases := []struct {
		resp map[string]any
		want string
	}{
		{map[string]any{"timings": map[string]any{"shownMs": 49.0}}, "0.1 s"},
		{map[string]any{"timings": map[string]any{"shownMs": 310.0}}, "0.3 s"},
		{map[string]any{"timings": map[string]any{"shownMs": 1440.0}}, "1.4 s"},
		{map[string]any{"applyMs": int64(210)}, "0.2 s"},
		{map[string]any{"fallback": "rebuild"}, "3.0 s"},
		{map[string]any{}, ""},
	}
	for _, c := range cases {
		if got := doneDetail(c.resp, 3*time.Second); got != c.want {
			t.Errorf("doneDetail(%v) = %q, want %q", c.resp, got, c.want)
		}
	}
}

// The pill's copy: "Updated in <detail>" when done, "Edit failed" with a short code when not.
func TestPillCopy(t *testing.T) {
	cases := []struct {
		state, detail string
		want          map[string]any
	}{
		{"done", "0.3 s", map[string]any{"text": "Updated in 0.3 s"}},
		{"done", "", map[string]any{"text": "Updated"}},
		{"error", "buildFailed", map[string]any{"text": "Edit failed", "detail": "buildFailed"}},
		{"error", "", map[string]any{"text": "Edit failed"}},
		{"error", "error: cannot find 'Foo' in scope", map[string]any{"text": "Edit failed"}},
	}
	for _, c := range cases {
		p := pillFor(&transaction{ID: "tx", State: c.state, Detail: c.detail}, 0)
		if p["text"] != c.want["text"] || p["detail"] != c.want["detail"] {
			t.Errorf("pillFor(%s, %q) = %v, want %v", c.state, c.detail, p, c.want)
		}
	}
}

// The working pill's accent is the one loupe set on the transaction; a loupe older than #208 sends
// none, and liveswap falls back to web/cursor.js's hash.
func TestTxAccent(t *testing.T) {
	cases := []struct{ agent, accent, want string }{
		{"claude", "#3B82F6", "#3B82F6"},
		{"claude", "#3b82f6", "#3b82f6"},
		{"claude", "", "#EC4899"},
		{"claude", "blue", "#EC4899"},
		{"claude", "#3B82F", "#EC4899"},
		{"claude", "#3B82FG", "#EC4899"},
	}
	for _, c := range cases {
		p := pillFor(&transaction{ID: "tx", State: "open", Agent: c.agent, Accent: c.accent, ExpiresAt: 10}, 0)
		if p["accent"] != c.want {
			t.Errorf("accent %q from agent %q: pill accent %v, want %s", c.accent, c.agent, p["accent"], c.want)
		}
	}
}

// The fallback is the agent's cursor colour in loupe's viewer (web/cursor.js).
func TestAgentAccent(t *testing.T) {
	for agent, want := range map[string]string{"claude": "#EC4899", "codex": "#3B82F6", "gemini": "#8B5CF6", "": "#FFB020"} {
		if got := agentAccent(agent); got != want {
			t.Errorf("agentAccent(%q) = %s, want %s", agent, got, want)
		}
	}
	p := pillFor(&transaction{ID: "tx", State: "open", Agent: "claude", ExpiresAt: 10}, 0)
	if p["accent"] != "#EC4899" {
		t.Errorf("working pill %v", p)
	}
}
