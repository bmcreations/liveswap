package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config is the extension's settings.
type Config struct {
	Addr          string
	LoupeURL      string
	Token         string
	BuildCmd      string
	BuildDir      string
	DataDir       string
	SrcDir        string // holds ios/ and android/, for /launch-spec
	BuildTimeout  time.Duration
	ReportTimeout time.Duration
	PollWindow    time.Duration
	SettleTimeout time.Duration
	SettleQuiet   time.Duration // 0: settle on two equal shots in a row
	SettleTrace   bool          // keep every settle shot's time and shoot to the timeout
	// Name is what this server registers as with loupe, names in a relaunch's "with", and uses
	// for the Android socket; two servers on one loupe need two names. Empty means "liveswap".
	Name            string
	Fallback        bool          // on a refused edit: full build, install and relaunch through loupe
	RebuildTimeout  time.Duration // the fallback's full build
	RelaunchTimeout time.Duration // from the fallback's launch to the new process's start report
	// ProxySecret is handed to loupe at registration; loupe sends it as X-Loupe-Proxy-Secret on
	// each call it passes through /api/ext/<name>/, where the caller's bearer token is removed.
	ProxySecret string
	// IOSDevice answers launches on a physical iPhone ("ios-device") with the loader and the folder
	// transport (device.go) instead of declining them. Off until an apply has worked on a phone.
	IOSDevice  bool
	DevicePoll time.Duration // how often to read a phone's reports file while waiting on one; 0 is 250ms
	// Revyl opens the tunnel listener (TunnelHandler) on a loopback port picked at start, registers
	// it with loupe as tunnelUrl, and answers "revyl-ios" launches with it. Off, those are declined.
	Revyl bool
}

// Server speaks the liveswap protocol the debug apps poll, and runs /apply.
type Server struct {
	cfg        Config
	patchesDir string
	shotsDir   string
	loupe      *loupeClient
	launch     *launchBuilds
	holder     *toolHolder // keeps the iOS toolchain files mapped between builds

	// stop is cancelled when liveswap shuts down: builds running under it are killed.
	stop context.Context
	halt context.CancelFunc

	applyMu sync.Mutex // one apply at a time
	buildMu sync.Mutex // one run of the build command at a time: an apply's, or a launch's prewarm

	prewarmMu    sync.Mutex
	prewarmDone  chan struct{} // open while a prewarm runs; nil when none does
	prewarmAgain bool          // another launch came in during the running prewarm
	prewarmLog   *os.File      // prewarm.jsonl, one row per prewarm

	mu      sync.Mutex
	counter int64 // last seq handed out; seeded from Unix time
	waiters map[int64]chan map[string]any
	// launches holds each target's last launch, its loader's flags, notice, polls and pill
	// (targets.go). recent is the target of the newest launch.
	launches  map[string]*targetLaunch
	recent    string
	launchSeq int64
	reportLog *os.File
	applyLog  *os.File // applies.jsonl, one row per /apply

	proj *project // project mode: what the last /apply's project resolved to; nil before one

	iosMu    sync.Mutex
	iosCache map[string]*iosApp // project dir + bundle id -> the Xcode project and scheme that build it
	thunkMu  sync.Mutex
	thunk    string // liveswap-thunk's path, once built

	tunnel net.Listener // the tunnel listener with -revyl; nil when off

	// The edit pill (pill.go), under mu.
	txOff bool                  // loupe answered 404 on /api/transactions: no pill for this run
	begun map[string]*beginShot // /begin's before shot per target, for the next /apply on it
}

func NewServer(cfg Config) (*Server, error) {
	s := &Server{
		cfg:        cfg,
		patchesDir: filepath.Join(cfg.DataDir, "patches"),
		shotsDir:   filepath.Join(cfg.DataDir, "shots"),
		counter:    time.Now().Unix(),
		waiters:    map[int64]chan map[string]any{},
		launches:   map[string]*targetLaunch{},
		holder:     newToolHolder(),
	}
	s.stop, s.halt = context.WithCancel(context.Background())
	for _, d := range []string{s.patchesDir, s.shotsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(filepath.Join(cfg.DataDir, "reports.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	s.reportLog = f
	if s.applyLog, err = os.OpenFile(filepath.Join(cfg.DataDir, "applies.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return nil, err
	}
	if s.prewarmLog, err = os.OpenFile(filepath.Join(cfg.DataDir, "prewarm.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
		return nil, err
	}
	s.loupe = newLoupeClient(cfg.LoupeURL, cfg.Token)
	s.loupe.secret = cfg.ProxySecret
	src := cfg.SrcDir
	if src == "" {
		src = defaultSrcDir()
	}
	s.launch = newLaunchBuilds(src, cfg.DataDir)
	if s.cfg.RebuildTimeout <= 0 {
		s.cfg.RebuildTimeout = 20 * time.Minute
	}
	if s.cfg.RelaunchTimeout <= 0 {
		s.cfg.RelaunchTimeout = 2 * time.Minute
	}
	s.mu.Lock()
	s.loadLaunches()
	var phones []*targetLaunch
	iosApp := false
	for _, e := range s.launches {
		if e.rec.Platform == "ios-device" {
			phones = append(phones, e)
		}
		if platformSDK(e.rec.Platform) != "" {
			iosApp = true
		}
	}
	s.mu.Unlock()
	// An iOS app launched before a restart sends no new launch, which is what warms the thunk
	// otherwise, so its first apply after an upgrade would wait minutes for the build.
	if iosApp {
		s.warmIOS()
	}
	if cfg.IOSDevice {
		for _, e := range phones {
			s.startReportPump(e)
		}
	}
	if cfg.Revyl {
		// Loopback only: loupe's `revyl device tunnel` carries the port to the cloud simulator.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("liveswap: opening the Revyl tunnel listener: %w", err)
		}
		s.tunnel = ln
		s.loupe.tunnel = s.tunnelURL()
	}
	return s, nil
}

// tunnelURL is the tunnel listener's address as loupe and the app take it, or "" when it is off.
func (s *Server) tunnelURL() string {
	if s.tunnel == nil {
		return ""
	}
	return "http://" + s.tunnel.Addr().String()
}

// TunnelHandler serves the tunnel listener: only the routes the app's loader calls, with the main
// mux's handlers. loupe runs `revyl device tunnel` to it, so a cloud simulator's app polls it as
// http://127.0.0.1:<port>. Everything else, wrong methods included, is a 404: nothing that builds,
// publishes or shows screenshots is reachable through the tunnel.
func (s *Server) TunnelHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /seq", s.handleSeq)
	mux.HandleFunc("GET /next", s.handleNext)
	mux.HandleFunc("POST /report", s.handleReport)
	mux.Handle("GET /patches/", http.StripPrefix("/patches/", http.FileServer(http.Dir(s.patchesDir))))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A pattern matched on its path but not its method answers 405; the tunnel says 404.
		if _, pattern := mux.Handler(r); pattern == "" {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /seq", s.handleSeq)
	mux.HandleFunc("GET /next", s.handleNext)
	mux.HandleFunc("POST /publish", s.requireToken(s.handlePublish))
	mux.HandleFunc("POST /report", s.handleReport)
	mux.HandleFunc("POST /launch-spec", s.handleLaunchSpec)
	mux.HandleFunc("POST /apply", s.requireToken(s.handleApply))
	mux.HandleFunc("POST /begin", s.requireToken(s.handleBegin))
	mux.HandleFunc("GET /status", s.handleStatus)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "polling": s.polling()})
	})
	mux.Handle("GET /patches/", http.StripPrefix("/patches/", http.FileServer(http.Dir(s.patchesDir))))
	// Screenshots are fetched by the caller of /apply, which already holds the token; the
	// app never requests them. The gate blocks browser pages, other local users and, off
	// loopback, network peers; it does not stop a same-user process. /patches/ above is
	// open because the app has no token.
	shots := http.StripPrefix("/shots/", http.FileServer(http.Dir(s.shotsDir)))
	mux.HandleFunc("GET /shots/", s.requireToken(shots.ServeHTTP))
	return mux
}

// requireToken guards the routes that run the build command, publish a patch or serve
// screenshots. A caller gets through with either credential:
//   - `Authorization: Bearer <token>`, the form loupe's own API takes, compared against the
//     configured token (not the loupe client's copy);
//   - `X-Loupe-Proxy-Secret: <secret>`, which loupe adds to each call it passes through
//     /api/ext/<name>/ after removing the caller's own credentials.
//
// An empty token or secret matches nothing, so with neither configured every call is refused.
// The app's polling routes stay open; the app sends no token.
func (s *Server) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sec := r.Header.Get("X-Loupe-Proxy-Secret"); sec != "" && s.cfg.ProxySecret != "" &&
			subtle.ConstantTimeCompare([]byte(sec), []byte(s.cfg.ProxySecret)) == 1 {
			next(w, r)
			return
		}
		want := s.cfg.Token
		if want == "" && s.cfg.ProxySecret == "" {
			writeJSON(w, 401, map[string]any{"ok": false, "code": "unauthorized", "error": "liveswap has no token configured (-token, LOUPE_TOKEN or ~/Library/Caches/loupe/token), so /apply, /publish and /shots/ are disabled; restart it with one"})
			return
		}
		got := ""
		if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
			got = h[7:]
		}
		if want == "" || got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSON(w, 401, map[string]any{"ok": false, "code": "unauthorized", "error": "missing or wrong credentials: call through loupe (/api/ext/" + s.name() + "/...), or send Authorization: Bearer <loupe token>"})
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(code)
	w.Write(b)
}

func (s *Server) currentSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.counter
}

// handleSeq answers the counter, not the latest notice's seq: the iOS loader
// names modules Live_<seq> and needs them unique per process, and the Android
// loader uses it to skip patches published before it launched.
func (s *Server) handleSeq(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"seq": s.currentSeq()})
}

func noticeSeq(n map[string]any) int64 {
	f, _ := n["seq"].(float64)
	return int64(f)
}

// handleNext answers the first notice past after, holding up to 30 s for one. A loader that draws
// the edit pill sends pill=<the pillSeq it last got> (0 at first). Every answer to it carries
// "pill" (an object, or null for none) and "pillSeq": merged into a new notice, or alone with no
// "seq" when only the pill changed. The loader takes the pill first. For a loader that doesn't say
// pillStays a patch always comes with a null pill (holdPill), so the pill is gone before the patch
// is applied and reported; one that says it keeps the pill up and reports its area.
func (s *Server) handleNext(w http.ResponseWriter, r *http.Request) {
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	launch, target := r.URL.Query().Get("launch"), r.URL.Query().Get("target")
	pillParam := r.URL.Query().Get("pill")
	wantPill := pillParam != ""
	havePill, _ := strconv.ParseInt(pillParam, 10, 64)
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	st, why := s.loaderEntry(launch, target)
	if why != "" {
		// Held for the whole long poll, so the app polls again in 30 s rather than at once, and
		// left out of polling(): it is not an app any apply is for.
		select {
		case <-deadline.C:
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
		return
	}
	s.mu.Lock()
	st.inflight++
	st.lastPoll = time.Now()
	st.pollStarted = st.lastPoll
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		st.inflight--
		st.lastPoll = time.Now()
		s.mu.Unlock()
	}()
	if wantPill {
		s.watch(st, s.watchTargetFor(st, target))
	}
	for {
		s.mu.Lock()
		n, ch := st.latest, st.changed
		pill, pillSeq := st.pillLocked(), st.pillSeq
		s.mu.Unlock()
		newNotice := noticeSeq(n) > after
		newPill := wantPill && pillSeq != havePill
		if newNotice || newPill {
			// A relaunch on this target since the poll began makes it an earlier process: it gets
			// nothing, as a stale loader doesn't.
			if cur, why := s.loaderEntry(launch, target); why != "" || cur != st {
				select {
				case <-deadline.C:
					w.WriteHeader(204)
				case <-r.Context().Done():
				}
				return
			}
			if !wantPill {
				writeJSON(w, 200, n)
				return
			}
			out := map[string]any{"pill": pill, "pillSeq": pillSeq}
			if newNotice {
				for k, v := range n {
					out[k] = v
				}
			}
			writeJSON(w, 200, out)
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			w.WriteHeader(204)
			return
		case <-r.Context().Done():
			return
		}
	}
}

// polling reports whether an app on any target is waiting on /next, or was a moment ago.
func (s *Server) polling() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.launches {
		if s.pollingLocked(e) {
			return true
		}
	}
	return false
}

// pollingOn reports whether st's app is waiting on /next, or was a moment ago. The app's long poll
// ends every 30s and restarts at once, so the gap between two polls is short.
func (s *Server) pollingOn(st *targetLaunch) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pollingLocked(st)
}

func (s *Server) pollingLocked(st *targetLaunch) bool {
	return st.inflight > 0 || (!st.lastPoll.IsZero() && time.Since(st.lastPoll) < s.cfg.PollWindow)
}

// publish hands rec to the newest launch's app.
func (s *Server) publish(rec map[string]any) {
	s.mu.Lock()
	st := s.newestLocked()
	s.mu.Unlock()
	s.publishTo(st, rec)
}

// publishTo makes rec the notice st's app gets from /next.
func (s *Server) publishTo(st *targetLaunch, rec map[string]any) {
	rec["publishedAt"] = time.Now().UnixMilli()
	s.mu.Lock()
	if seq := noticeSeq(rec); seq > s.counter {
		s.counter = seq
	}
	st.latest = rec
	close(st.changed)
	st.changed = make(chan struct{})
	s.mu.Unlock()
}

func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rec := map[string]any{}
	if json.Unmarshal(raw, &rec) != nil || noticeSeq(rec) == 0 {
		writeJSON(w, 400, map[string]any{"ok": false, "code": "badNotice", "error": "body must be a JSON object with a seq"})
		return
	}
	s.publish(rec)
	w.WriteHeader(204)
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rec := map[string]any{}
	if json.Unmarshal(raw, &rec) != nil {
		rec = map[string]any{"raw": string(raw)}
	}
	launch, _ := rec["launch"].(string)
	target, _ := rec["target"].(string)
	st, why := s.loaderEntry(launch, target)
	if why != "" {
		// Kept in the log, but no apply waits on it.
		rec["receivedAt"] = time.Now().UnixMilli()
		rec["ignored"] = why
		line, _ := json.Marshal(rec)
		s.mu.Lock()
		s.reportLog.Write(append(line, '\n'))
		s.mu.Unlock()
		w.WriteHeader(204)
		return
	}
	s.ingestReport(st, rec)
	w.WriteHeader(204)
}

// ingestReport takes one report from st's app: a POST to /report, or a line of the reports file on
// a phone (startReportPump).
func (s *Server) ingestReport(st *targetLaunch, rec map[string]any) {
	rec["receivedAt"] = time.Now().UnixMilli()
	line, _ := json.Marshal(rec)
	s.mu.Lock()
	s.reportLog.Write(append(line, '\n'))
	ev, _ := rec["event"].(string)
	if ev == "baseline" {
		// A loader built before the weak check doesn't say weakCheck, so a relaunch onto it
		// turns the check off again.
		st.weakCheck = rec["weakCheck"] == true
		st.tokens = rec["tokens"] == true
		st.uuids = nil
		if us, ok := rec["uuids"].([]any); ok {
			for _, u := range us {
				if u, ok := u.(string); ok {
					st.uuids = append(st.uuids, u)
				}
			}
		}
	}
	if ev == "baseline" || ev == "attach" {
		// pill: this loader draws liveswap's in-app pill. A loader from before it says nothing.
		st.inAppPill = rec["pill"] == true
		// pillStays: this loader keeps the pill up while a change lands (holdPill).
		st.pillStays = rec["pillStays"] == true
		st.flagsFrom = st.id
		s.saveLaunchesLocked()
	}
	// A process's first report: the iOS loader's baseline, the Android runtime's attach.
	if (ev == "baseline" || ev == "attach") && st.startWaiter != nil {
		select {
		case st.startWaiter <- rec:
		default:
		}
	}
	if ev == "pill" {
		st.pillArea.add(rec["rect"], rec["screen"])
	}
	if ev == "patch" {
		if rec["pillRect"] != nil {
			st.pillArea.add(rec["pillRect"], rec["pillScreen"])
		}
		seq := noticeSeq(rec)
		// Recorded here, not in /apply, so a report that lands after its apply gave up still counts.
		if ok, _ := rec["ok"].(bool); ok && seq > st.applied {
			st.applied = seq
		}
		if ch, ok := s.waiters[seq]; ok {
			select {
			case ch <- rec:
			default:
			}
		}
	}
	s.mu.Unlock()
}

// expectReport registers interest in the patch report for seq. Call it before
// publishing, so a fast app cannot report first.
func (s *Server) expectReport(seq int64) (<-chan map[string]any, func()) {
	ch := make(chan map[string]any, 1)
	s.mu.Lock()
	s.waiters[seq] = ch
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.waiters, seq)
		s.mu.Unlock()
	}
}

// loaderChecksWeak, loaderReadsTokens and appliedSeq are what the newest launch's loader said.
func (s *Server) loaderChecksWeak() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestLocked().weakCheck
}

func (s *Server) loaderReadsTokens() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestLocked().tokens
}

func (s *Server) appliedSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newestLocked().applied
}

func (s *Server) nextSeq() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.counter++
	return s.counter
}

// close stops what this server started: running builds (their process groups are killed), the
// Android warm compiler of the project it resolved, and the mapped toolchain files.
func (s *Server) close() {
	if s.halt != nil {
		s.halt()
	}
	if p := s.currentProject(); p != nil {
		s.releaseProject(p)
	} else if s.holder != nil {
		s.holder.hold(nil)
	}
}

// stopCtx is done once the server shuts down. A Server built by hand (tests) never stops.
func (s *Server) stopCtx() context.Context {
	if s.stop == nil {
		return context.Background()
	}
	return s.stop
}

// handleStatus answers GET /status?target=<loupe target id> with {"ok":true,"attached":bool,
// "pill":bool,"flagPill":bool}. attached: liveswap has a launch for target. pill: the app's loader
// there draws liveswap's in-app pill, so a host showing its own agent pill on that screen can leave
// it off. flagPill: that pill also says "Sending to <Agent>…" for a flag, so the host can leave its own
// flag notice off too; a liveswap from before the flag pill leaves it out. A target liveswap
// doesn't know answers all false. loupe reads it through its /api/ext proxy.
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	attached, pill := s.targetStatus(target)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "attached": attached, "pill": pill,
		"flagPill": pill && s.drawsFlagPill(target)})
}
