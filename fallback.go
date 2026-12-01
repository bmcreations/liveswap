package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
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
}

func (s *Server) recordLaunch(req launchSpecRequest) {
	if req.Package == "" {
		return
	}
	l := launchRecord{req.Target, req.Platform, req.Package}
	s.mu.Lock()
	s.lastLaunch = l
	s.mu.Unlock()
	if s.cfg.DataDir != "" {
		b, _ := json.Marshal(l)
		os.WriteFile(filepath.Join(s.cfg.DataDir, "launch.json"), b, 0o644)
	}
}

func (s *Server) loadLaunch() {
	b, err := os.ReadFile(filepath.Join(s.cfg.DataDir, "launch.json"))
	if err != nil {
		return
	}
	var l launchRecord
	if json.Unmarshal(b, &l) == nil && l.Package != "" {
		s.lastLaunch = l
	}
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
	m := map[string]any{"fallback": "rebuild"}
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
	ctx := context.Background()
	timings := map[string]any{}
	m["rebuild"] = timings

	waitStart := time.Now()
	s.buildMu.Lock()
	if w := time.Since(waitStart).Milliseconds(); w > 0 {
		timings["waitMs"] = w
	}
	t := time.Now()
	br, err := s.execBuild(ctx, s.cfg.RebuildTimeout, "LIVESWAP_REBUILD=1")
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
	m["note"] = "the edit needed the app rebuilt, so liveswap built, installed and relaunched it: in-memory state " +
		"(navigation, @State and remember values, scroll positions) started over. Later edits hot-swap against this build."
	return 200, m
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
