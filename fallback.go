package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RefusedExit is the exit code a builder uses for an edit a patch can't carry (a new stored
// property, a changed class initializer). Its last stdout line is then {"refused": [...]}.
// Any other failure, a compile error included, exits otherwise and is reported as is.
const RefusedExit = 3

// refusedError is a build the builder stopped because the edit needs the app rebuilt.
type refusedError struct {
	refused []map[string]any // {file, line?, reason}
}

func (e *refusedError) Error() string {
	return "the edit needs the app rebuilt: " + e.reason()
}

// reason is the first refusal as PATH:LINE: REASON, plus how many more there are.
func (e *refusedError) reason() string {
	r := e.refused[0]
	at := fmt.Sprint(r["file"])
	if l, ok := r["line"].(float64); ok {
		at += fmt.Sprintf(":%d", int(l))
	}
	s := at + ": " + fmt.Sprint(r["reason"])
	if n := len(e.refused) - 1; n > 0 {
		s += fmt.Sprintf(" (and %d more)", n)
	}
	return s
}

// refusal reads a builder's refusal: exit RefusedExit and a last stdout line with a non-empty
// "refused" list. Both must hold, so a crash or a usage error that happens to exit 3 is an
// ordinary failure.
func refusal(exitCode int, last string) *refusedError {
	if exitCode != RefusedExit {
		return nil
	}
	var n struct {
		Refused []map[string]any `json:"refused"`
	}
	if json.Unmarshal([]byte(last), &n) != nil || len(n.Refused) == 0 {
		return nil
	}
	for _, r := range n.Refused {
		if _, ok := r["file"].(string); !ok {
			return nil
		}
	}
	return &refusedError{n.Refused}
}

// launchRecord is the last launch loupe asked /launch-spec about: what the fallback installs onto
// and relaunches. It is kept in launch.json so a restarted server still knows it.
type launchRecord struct {
	Target   string `json:"target"`
	Platform string `json:"platform"`
	Package  string `json:"package"`
	UDID     string `json:"udid,omitempty"` // the simulator's or phone's, for an iOS launch
	Team     string `json:"team,omitempty"` // the app's signing team, for a launch on a phone
}

// udid is the simulator the launch ran on: the recorded UDID, or the one a sim:<udid> target names
// (a launch.json from before the field).
func (l launchRecord) udid() string {
	if l.UDID != "" {
		return l.UDID
	}
	if i := strings.LastIndex(l.Target, ":"); i >= 0 && udidRe.MatchString(l.Target[i+1:]) {
		return l.Target[i+1:]
	}
	return ""
}

// savedLaunch is launch.json: the launch record and the launch id /launch-spec handed out for it,
// so a restarted liveswap keeps the builders' state and the loader's flags for that process.
type savedLaunch struct {
	launchRecord
	Launch string `json:"launch,omitempty"`
}

func (s *Server) recordLaunch(req launchSpecRequest) {
	if req.Package == "" {
		return
	}
	l := launchRecord{Target: req.Target, Platform: req.Platform, Package: req.Package, UDID: req.UDID, Team: req.Team}
	s.mu.Lock()
	s.lastLaunch = l
	id := s.launchID
	s.mu.Unlock()
	s.launchChanged(l)
	if s.cfg.DataDir != "" {
		b, _ := json.Marshal(savedLaunch{l, id})
		os.WriteFile(filepath.Join(s.cfg.DataDir, "launch.json"), b, 0o644)
	}
}

func (s *Server) loadLaunch() {
	b, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "launch.json"))
	if err != nil {
		return
	}
	var l savedLaunch
	if json.Unmarshal(b, &l) == nil && l.Package != "" {
		s.lastLaunch = l.launchRecord
		s.launchID = l.Launch
	}
}

// loaderState is loader.json: what the app's loader said in its last baseline report, for the
// launch it came from. A restarted liveswap reads it back only while that launch is still current.
type loaderState struct {
	Launch    string   `json:"launch"`
	WeakCheck bool     `json:"weakCheck"`
	Tokens    bool     `json:"tokens"`
	UUIDs     []string `json:"uuids,omitempty"`
}

func (s *Server) saveLoaderLocked() {
	if s.cfg.DataDir == "" {
		return
	}
	b, _ := json.Marshal(loaderState{s.launchID, s.weakCheck, s.tokens, s.uuids})
	os.WriteFile(filepath.Join(s.cfg.DataDir, "loader.json"), b, 0o644)
}

func (s *Server) loadLoader() {
	b, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "loader.json"))
	if err != nil {
		return
	}
	var st loaderState
	if json.Unmarshal(b, &st) != nil || st.Launch == "" || st.Launch != s.launchID {
		return
	}
	s.weakCheck, s.tokens, s.uuids = st.WeakCheck, st.Tokens, st.UUIDs
}

// otherTargetMsg is the noLaunch error for an apply to a target the recorded launch wasn't on.
// Building from that record would install the other target's build, such as a simulator app onto
// a phone.
func otherTargetMsg(l launchRecord, target, name string) string {
	return fmt.Sprintf("the last launch through loupe with %q was %s on %s, not on %s; launch the app on %s through loupe "+
		"with liveswap, then apply again (liveswap runs on iOS simulators, physical iPhones and Android only)", name, l.Package, l.Target, target, target)
}

func (s *Server) launchRecorded() (launchRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastLaunch, s.lastLaunch.Package != ""
}

// rebuildPending is set once a fallback's full build has succeeded and cleared once the app it
// built has reported in. While it is set the builder's baseline is the new build but the device
// may still run the old one, so the next apply runs the fallback again instead of a patch.
func (s *Server) rebuildPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending
}

func (s *Server) setRebuildPending(v bool) {
	s.mu.Lock()
	s.pending = v
	s.mu.Unlock()
}

// expectStart registers interest in the next start report: "baseline" from the iOS loader,
// "attach" from the Android runtime. Call it before the launch.
func (s *Server) expectStart() (<-chan map[string]any, func()) {
	ch := make(chan map[string]any, 1)
	s.mu.Lock()
	s.startWaiter = ch
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		if s.startWaiter == ch {
			s.startWaiter = nil
		}
		s.mu.Unlock()
	}
}

// waitPollSince waits up to d for a /next that started after t: the relaunched app is listening,
// so a patch published next is not missed. It gives up quietly; the next apply checks polling.
func (s *Server) waitPollSince(t time.Time, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		s.mu.Lock()
		ok := s.pollStarted.After(t)
		s.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rebuild is the fallback for an edit the builder refused: it runs the build command with
// LIVESWAP_REBUILD=1 (a full baseline build), installs what it names through loupe and launches
// the app again with this extension, then waits for the new process to report. The relaunch
// starts the app over, so in-memory state is gone.
//
// It runs detached from the request: once the full build has replaced the builder's baseline,
// stopping halfway would leave the device on the old build. On success it returns 200 and the
// fields the answer adds; otherwise the answer's status and body.
func (s *Server) rebuild(target string, from http.Header, why *refusedError) (int, map[string]any) {
	return s.fullBuild(target, from, why, "rebuild")
}

// fullBuild is rebuild's body; kind is what the answer's "fallback" says: "rebuild" for a refused
// edit, "bootstrap" for an iOS app liveswap had not built yet (see bootstrap).
func (s *Server) fullBuild(target string, from http.Header, why *refusedError, kind string) (int, map[string]any) {
	m := map[string]any{"fallback": kind}
	if why != nil {
		m["refused"] = why.refused
		m["reason"] = why.reason()
	}
	fail := func(code int, kind, err string, extra map[string]any) (int, map[string]any) {
		m["ok"], m["code"], m["error"] = false, kind, err
		for k, v := range extra {
			m[k] = v
		}
		return code, m
	}
	l, ok := s.launchRecorded()
	if !ok {
		return fail(409, "noLaunch", fmt.Sprintf("the edit needs the app rebuilt and liveswap has no launch to repeat; "+
			"launch the app through loupe with \"with\":[%q] once, or rebuild, install and launch it by hand", s.name()), nil)
	}
	if l.Target != "" && target != l.Target {
		return fail(409, "noLaunch", otherTargetMsg(l, target, s.name()), map[string]any{"launchedOn": l.Target})
	}
	if l.Platform == "revyl-ios" {
		// Refused before the build: a full build would replace the baseline the installed app matches.
		return fail(409, "needsUpload", "the edit needs the app rebuilt; "+s.revylUploadMsg(), nil)
	}
	sp, ok := s.currentSpec()
	if !ok {
		return fail(409, "noProject", errNoSpec.Error(), nil)
	}
	ctx := s.stopCtx()
	timings := map[string]any{}
	m["rebuild"] = timings

	waitStart := time.Now()
	s.buildMu.Lock()
	if w := time.Since(waitStart).Milliseconds(); w > 0 {
		timings["waitMs"] = w
	}
	t := time.Now()
	br, err := s.execBuild(ctx, sp, s.cfg.RebuildTimeout, "LIVESWAP_REBUILD=1")
	s.buildMu.Unlock()
	timings["buildMs"] = time.Since(t).Milliseconds()
	if err != nil {
		// The builders leave their baseline alone until the full build succeeds, so hot swaps
		// still diff against the build on the device.
		return fail(422, "rebuildFailed", err.Error(), map[string]any{"output": br.output})
	}
	m["build"] = br.notice
	file, _ := br.notice["install"].(string)
	if file == "" {
		return fail(422, "rebuildFailed", "the rebuild printed no install path", map[string]any{"output": br.output})
	}
	s.setRebuildPending(true)

	// The relaunched app polls /next at once; it shows no pill until the apply has its screenshot.
	s.holdPill(true)
	t = time.Now()
	err = s.loupe.install(ctx, target, l.Platform, file, from)
	timings["installMs"] = time.Since(t).Milliseconds()
	if err != nil {
		return fail(502, "installFailed", err.Error(), nil)
	}

	t = time.Now()
	if l.Platform == "android" {
		// A launch with "with" leaves a running Android app as it is, and the install may not have
		// stopped it; this launch must start the new APK.
		if _, err := s.loupe.input(ctx, target, map[string]any{"action": "terminate", "package": l.Package}, from); err != nil {
			return fail(502, "launchFailed", err.Error(), nil)
		}
	}
	starts, done := s.expectStart()
	defer done()
	lr, err := s.loupe.input(ctx, target, map[string]any{"action": "launch", "package": l.Package, "with": []string{s.name()}}, from)
	if err != nil {
		return fail(502, "launchFailed", err.Error(), nil)
	}
	if pid := launchPid(lr, s.name()); pid != 0 {
		m["pid"] = pid
	}
	select {
	case rep := <-starts:
		timings["launchMs"] = time.Since(t).Milliseconds()
		m["start"] = rep
		// Both loaders report before their first /next, so a poll after the report is the new process.
		at := time.Now()
		if ms, ok := rep["receivedAt"].(int64); ok {
			at = time.UnixMilli(ms)
		}
		s.waitPollSince(at, 5*time.Second)
	case <-time.After(s.cfg.RelaunchTimeout):
		return fail(504, "noStartReport", fmt.Sprintf("the relaunched app sent no start report in %s; is it the debug build, launched with %q?",
			s.cfg.RelaunchTimeout, s.name()), nil)
	}
	s.setRebuildPending(false)
	m["ok"] = true
	m["state"] = "reset"
	if kind == "bootstrap" {
		m["note"] = "liveswap had no build of this app to patch against, so this apply built it with liveswap's flags " +
			"(ios/builder/baseline.sh), installed it and relaunched it. The build includes your edit; in-memory state " +
			"(navigation, @State values, scroll positions) started over. Later edits hot-swap against this build."
	} else {
		m["note"] = "the edit needed the app rebuilt, so liveswap built, installed and relaunched it: in-memory state " +
			"(navigation, @State and remember values, scroll positions) started over. Later edits hot-swap against this build."
	}
	return 200, m
}

// revylUploadMsg says why liveswap can't build, install and relaunch an app on a Revyl simulator,
// and what to do instead: the app there is a build someone installed through loupe, and liveswap
// doesn't install one itself.
func (s *Server) revylUploadMsg() string {
	return fmt.Sprintf("on a Revyl simulator that means installing a new build, which liveswap doesn't do. "+
		"Build the app with LIVESWAP_EMBED_LOADER=1 ios/builder/baseline.sh <checkout> <module> iphonesimulator <xcodebuild args>, "+
		"install the .app.zip it prints through loupe (POST /api/install?target=revyl:<session>), launch it through loupe with \"with\":[%q], then apply again", s.name())
}

// launchPid is the app's pid from a launch answer: top-level, or this extension's "with" entry.
func launchPid(lr map[string]any, name string) int64 {
	if p, ok := lr["pid"].(float64); ok {
		return int64(p)
	}
	ws, _ := lr["with"].([]any)
	for _, w := range ws {
		if e, ok := w.(map[string]any); ok && e["name"] == name {
			if p, ok := e["pid"].(float64); ok {
				return int64(p)
			}
		}
	}
	return 0
}

func (s *Server) name() string {
	if s.cfg.Name == "" {
		return "liveswap"
	}
	return s.cfg.Name
}
