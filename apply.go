package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type buildResult struct {
	notice map[string]any
	output string // stderr, and stdout without the notice line
}

// runBuild spawns the project's build command and reads the notice from the
// last line of its stdout.
func (s *Server) runBuild(ctx context.Context, st *targetLaunch, seq int64, env ...string) (*buildResult, error) {
	sp, ok := s.currentSpec(st)
	if !ok {
		return &buildResult{}, errNoSpec
	}
	env = append([]string{"LIVESWAP_SEQ=" + strconv.FormatInt(seq, 10)}, env...)
	// A patch for a phone is signed as the app is, or it doesn't load.
	if p := s.currentProject(); p != nil && p.ios != nil && p.ios.sdk() == "iphoneos" {
		id, err := s.deviceIdentity(p, s.record(st).Team)
		if err != nil {
			return &buildResult{}, fmt.Errorf("signing the patch for the phone: %w", err)
		}
		env = append(env, "LIVESWAP_IDENTITY="+id)
	}
	return s.execBuild(ctx, sp, st, s.cfg.BuildTimeout, env...)
}

// execBuild runs sp's command with env added and reads the JSON object
// on the last line of its stdout. A build that refuses the edit (RefusedExit and a
// "refused" list) returns a *refusedError. st is the launch the build is for; its app's loader
// decides LIVESWAP_LAUNCH, LIVESWAP_APPLIED and the loader flags. The caller holds buildMu.
func (s *Server) execBuild(ctx context.Context, sp buildSpec, st *targetLaunch, timeout time.Duration, env ...string) (*buildResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Stopping liveswap kills the build's process group, as a timeout does.
	defer context.AfterFunc(s.stopCtx(), cancel)()
	cmd := exec.CommandContext(ctx, "sh", "-c", sp.Cmd)
	cmd.Dir = sp.Dir
	// LIVESWAP_APPLIED is the last seq the app confirmed: a builder keeps what later builds changed
	// in its next patch, since the app may never have loaded them.
	s.mu.Lock()
	if st == nil {
		st = s.newestLocked()
	}
	id, applied, weak, tokens := st.id, st.applied, st.weakCheck, st.tokens
	s.mu.Unlock()
	cmd.Env = append(append(append(os.Environ(), sp.Env...), env...), "LIVESWAP_PATCHES="+s.patchesDir,
		"LIVESWAP_APPLIED="+strconv.FormatInt(applied, 10))
	if id != "" {
		cmd.Env = append(cmd.Env, "LIVESWAP_LAUNCH="+id)
	}
	// The app's loader looks up a patch's weak symbols before dlopen (its baseline said
	// weakCheck), so the builder can leave them for it.
	if weak {
		cmd.Env = append(cmd.Env, "LIVESWAP_WEAKCHECK=1")
	}
	// The app's loader has liveswap_token_read (its baseline said tokens), so a patch's view bodies
	// can read a redraw token and the loader redraws only the views whose code changed.
	if tokens {
		cmd.Env = append(cmd.Env, "LIVESWAP_TOKENS=1")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	last := ""
	if len(lines) > 0 {
		last = strings.TrimSpace(lines[len(lines)-1])
		lines = lines[:len(lines)-1]
	}
	out := tail(strings.TrimSpace(strings.Join(lines, "\n")+"\n"+stderr.String()), 4000)
	if ctx.Err() == context.DeadlineExceeded {
		return &buildResult{output: out}, fmt.Errorf("build timed out after %s", timeout)
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if re := refusal(ee.ExitCode(), last); re != nil {
				return &buildResult{output: out}, re
			}
		}
		var failure map[string]any
		_ = json.Unmarshal([]byte(last), &failure)
		return &buildResult{notice: failure, output: out}, fmt.Errorf("build failed: %v", err)
	}
	n := map[string]any{}
	if json.Unmarshal([]byte(last), &n) != nil {
		return &buildResult{output: out}, fmt.Errorf("build printed no notice JSON on its last stdout line")
	}
	delete(n, "seq")
	// The iOS builder names the toolchain files when it makes a plan, or when asked at start-up.
	// They stay out of the notice the app gets; the holder maps them off the build's path.
	if files, ok := toolchainFiles(n); ok && s.holder != nil {
		go s.holder.hold(files)
	}
	return &buildResult{notice: n, output: out}, nil
}

// Only fixed messages and counts go into a shareable report. The builder's output,
// refusal paths, device, launch record and the report's own path belong to this host.
func (s *Server) packageDiscovery(m, notice map[string]any) string {
	raw, _ := notice["discovery"].(map[string]any)
	reason, _ := raw["reason"].(string)
	files, ok := raw["files"].(float64)
	if !ok || files < 0 || files != float64(int(files)) {
		return ""
	}
	d := map[string]any{"reason": reason, "files": files}
	if n, ok := raw["predicted"].(float64); ok && n >= files && n == float64(int(n)) {
		d["predicted"] = n
	}
	switch reason {
	case "confirmed":
		m["discovery"] = d
		return reason
	case "swiftPMUnavailable":
		switch cause, _ := raw["cause"].(string); cause {
		case "timeout", "commandFailed", "invalidDescription", "missingTarget", "invalidTarget":
			d["cause"] = cause
		}
		d["next"] = "SwiftPM could not check package membership. Run swift package describe in the affected package and retry."
	case "notCompiled":
		d["next"] = "SwiftPM listed new sources that Xcode did not compile. Check the active scheme and package target, then rebuild."
	case "missingFileList":
		d["next"] = "The build omitted the package source list. Run a clean baseline build to verify the new sources."
	default:
		return ""
	}
	m["discovery"] = d
	b, _ := json.MarshalIndent(map[string]any{"schemaVersion": 1, "kind": "swiftPackageDiscovery", "discovery": d}, "", "  ")
	f, err := os.CreateTemp(s.cfg.DataDir, "package-discovery-*.json")
	if err == nil {
		_, err = f.Write(append(b, '\n'))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			d["report"] = f.Name()
		} else {
			os.Remove(f.Name())
		}
	}
	if err != nil {
		d["reportError"] = "could not save the local diagnostic report"
	}
	return reason
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func (s *Server) handleApply(w http.ResponseWriter, r *http.Request) {
	target := r.URL.Query().Get("target")
	if target == "" {
		writeJSON(w, 400, map[string]any{"ok": false, "code": "badRequest", "error": "target is required"})
		return
	}
	if !s.applyMu.TryLock() {
		writeJSON(w, 409, map[string]any{"ok": false, "code": "busy", "error": "an apply is already running"})
		return
	}
	defer s.applyMu.Unlock()
	start := time.Now()
	// The launch on this target: its app, its loader's flags and its pill. A launch on another
	// target during the apply doesn't change it.
	st := s.targetEntry(target)
	// Every answer goes through reply, so each apply, failed or not, leaves one row in
	// applies.jsonl with where its time went.
	var prewarmWaitMs int64
	var proj *project // project mode: what the apply's project resolved to
	// The apply's loupe transaction, which the app shows as the edit pill. Every way out closes it
	// and lets the pill show again; a request dropped before it replies closes it as an error.
	var tx *applyTx
	defer s.holdPill(st, false)
	defer func() { tx.close("error", "cancelled") }()
	reply := func(code int, m map[string]any) {
		if _, ok := m["totalMs"]; !ok {
			m["totalMs"] = time.Since(start).Milliseconds()
		}
		if code == 200 {
			tx.close("done", doneDetail(m, time.Since(start)))
		} else {
			code, _ := m["code"].(string)
			if tx == nil {
				// Refused before the apply opened its own: close the one /begin opened.
				ctx, cancel := context.WithTimeout(s.stopCtx(), 10*time.Second)
				if t, err := s.txClose(ctx, target, r.Header, "error", code); err == nil && t != nil {
					s.setPill(st, pillFor(t, time.Now().UnixMilli()))
				}
				cancel()
			}
			tx.close("error", code)
		}
		s.holdPill(st, false)
		if _, ok := m["project"]; !ok && proj != nil {
			m["project"] = proj.answer()
		}
		if prewarmWaitMs > 0 {
			m["prewarmWaitMs"] = prewarmWaitMs
		}
		s.traceApply(start, target, code, m)
		writeJSON(w, code, m)
	}

	// The fallback: an edit the builder refuses (a new stored property, a changed class
	// initializer) is built in full, installed and relaunched instead of answering 422.
	fallback := s.cfg.Fallback && r.URL.Query().Get("fallback") != "0"
	// Without -build-cmd the apply names the project, and the launch record says which app in it.
	if s.cfg.BuildCmd == "" {
		p, rerr := s.useProject(st, r)
		if rerr != nil {
			reply(rerr.status, rerr.answer())
			return
		}
		proj = p
	}
	if s.rebuildPendingOn(st) {
		// The last fallback's build is the builder's baseline, but its app never reported: a patch
		// diffed against it may not match what the device runs.
		if !fallback {
			reply(409, map[string]any{"ok": false, "code": "rebuildPending",
				"error": "the last rebuild was not installed and launched; apply with the fallback on to finish it, or install and launch the app by hand and restart liveswap"})
			return
		}
	} else if !s.pollingOn(st) {
		// Before the build: a build for an app that is not listening is wasted.
		reply(409, map[string]any{"ok": false, "code": "appNotPolling",
			"error": fmt.Sprintf("the app has not polled /next in the last %s; launch the debug build with its liveswap base pointing at this server", s.cfg.PollWindow)})
		return
	}

	// The screen before the patch, taken while the build runs, so the response can say whether
	// the patch changed anything. A dylib can load and a redraw finish with the old body still on
	// screen, when the view it replaces is not re-evaluated. A shot that comes back after the
	// patch is published may already show it, so it is not compared.
	type shot struct {
		b  []byte
		at time.Time
	}
	// The transaction opens once the before shot is in, so the shot has no pill on it. A /begin
	// on this target already took one, before its own pill.
	before := make(chan shot, 1)
	begun := s.takeBegun(target)
	tx = s.openApplyTx(st, target, r.Header, func() {
		if begun != nil {
			before <- shot{begun.b, begun.at}
			return
		}
		b, _ := s.loupe.screenshot(target, r.Header)
		before <- shot{b, time.Now()}
	})

	// finish reads the settled screen and the tree into resp and replies. sent is when the change
	// went to the app (a patch published, a relaunch started); a before shot taken after it may
	// already show the change, so it is not compared.
	finish := func(resp map[string]any, seq int64, sent time.Time) {
		// The app reports once it has drawn the patch, which leaves it ahead of the screen by
		// at most a frame or two, or a whole animation; shooting until the screen is still covers that
		// and an app that cannot tell.
		// The tree is read after, so it describes the settled screen.
		sh := s.settle(target, r.Header)
		// The area the shots leave out, read once so the compare and the answer agree.
		mask := s.pillMask(st)
		// The screen is read; the pill turns to the closed transaction's check (or comes back as
		// it, from an older loader). The tree read below leaves it out, as it is no accessibility
		// element.
		if sh.err == nil {
			tx.close("done", doneDetail(resp, time.Since(start)))
		}
		s.holdPill(st, false)
		if begun != nil {
			resp["beforeShot"] = map[string]any{"from": "begin", "ageMs": time.Since(begun.at).Milliseconds()}
		}
		var tr struct {
			raw json.RawMessage
			err error
		}
		// The before/after compare needs only the two shots, so it runs while the tree is read.
		type cmp struct {
			changed, ok bool
			ms          int64
		}
		compared := make(chan cmp, 1)
		beforeLate := false
		go func() {
			t := time.Now()
			b := <-before
			if !b.at.Before(sent) {
				beforeLate = true
				compared <- cmp{ms: time.Since(t).Milliseconds()}
				return
			}
			c, ok := pixelsChanged(b.b, sh.b, mask)
			compared <- cmp{c, ok, time.Since(t).Milliseconds()}
		}()
		uiStart := time.Now()
		tr.raw, tr.err = s.loupe.ui(target, r.Header)
		resp["uiMs"] = time.Since(uiStart).Milliseconds()
		resp["settle"] = settleFields(sh)
		c := <-compared
		if c.ok {
			resp["changed"] = c.changed
		}
		if beforeLate {
			resp["beforeLate"] = true
		}
		resp["compareMs"] = c.ms
		// changed and settle leave the pill's area out: a change only under it reads as none.
		if a := mask.answer(); a != nil {
			resp["pillArea"] = a
		}
		var errs []string
		if sh.err != nil {
			errs = append(errs, "screenshot: "+sh.err.Error())
		} else {
			name := fmt.Sprintf("%d-%s.png", seq, unsafeName.ReplaceAllString(target, "_"))
			path, _ := filepath.Abs(filepath.Join(s.shotsDir, name))
			if err := os.WriteFile(path, sh.b, 0o644); err != nil {
				errs = append(errs, "screenshot: "+err.Error())
			} else {
				resp["screenshot"] = map[string]any{"path": path, "url": "http://" + r.Host + "/shots/" + name, "bytes": len(sh.b)}
			}
		}
		if tr.err != nil {
			errs = append(errs, "ui: "+tr.err.Error())
		} else if tr.raw != nil {
			resp["ui"] = tr.raw
		}
		code := 200
		if len(errs) > 0 {
			// The change is on the device; only the readback failed.
			resp["ok"] = false
			resp["code"] = "loupeError"
			resp["error"] = strings.Join(errs, "; ")
			code = 502
		}
		reply(code, resp)
	}

	// rebuild runs the fallback and answers. seq names its screenshot; buildMs is the patch build
	// that found the refusal.
	rebuild := func(seq, buildMs int64, why *refusedError) {
		tx.setText(rebuildText(r.Header))
		sent := time.Now()
		code, m := s.rebuild(st, target, r.Header, why)
		m["target"], m["seq"] = target, seq
		if why != nil {
			m["buildMs"] = buildMs
		}
		if code != 200 {
			reply(code, m)
			return
		}
		finish(m, seq, sent)
	}
	if s.rebuildPendingOn(st) {
		rebuild(s.nextSeq(), 0, nil)
		return
	}
	// An iOS app liveswap hasn't built (or not this build of it) has nothing to diff a patch
	// against: the bootstrap builds it with liveswap's flags, edit included, installs it and
	// relaunches it, as the fallback does.
	if proj != nil && proj.ios != nil {
		if why := s.bootstrapReason(st, proj); why != "" {
			l := s.record(st)
			if l.Platform == "revyl-ios" {
				reply(409, map[string]any{"ok": false, "code": "needsUpload", "fallback": "bootstrap", "reason": why,
					"error": why + "; liveswap would have to build, install and relaunch it, and " + s.revylUploadMsg()})
				return
			}
			if !fallback {
				reply(409, map[string]any{"ok": false, "code": "needsBootstrap", "reason": why,
					"error": why + ": liveswap must build, install and relaunch the app once before it can hot-swap; apply without fallback=0 to let it"})
				return
			}
			if err := writeBaselineArgs(proj, l.Team); err != nil {
				reply(500, map[string]any{"ok": false, "code": "bootstrapFailed", "error": "writing the baseline build's arguments: " + err.Error()})
				return
			}
			tx.setText(rebuildText(r.Header))
			seq, sent := s.nextSeq(), time.Now()
			code, m := s.fullBuild(st, target, r.Header, nil, "bootstrap")
			m["target"], m["seq"], m["reason"] = target, seq, why
			if code != 200 {
				reply(code, m)
				return
			}
			if again := s.bootstrapReason(st, proj); again != "" {
				// Not expected: the relaunched app should be the build just installed. Trust it for
				// this launch rather than bootstrap on every apply.
				m["warning"] = "after the bootstrap, " + again + "; liveswap takes the running app as its build until the next launch"
				s.trustLaunch(st)
			}
			finish(m, seq, sent)
			return
		}
	}

	// attempt builds a patch, publishes it and waits for the app's report. When it returns
	// false it has replied, unless refused is set: the builder refused the edit and the fallback is on.
	type attempt struct {
		br        *buildResult
		seq       int64
		buildMs   int64
		published time.Time
		rep       map[string]any
	}
	var refused *refusedError
	run := func(env ...string) (*attempt, bool) {
		// A prewarm started by the launch holds the builder's state; wait for it rather than race it.
		waitStart := time.Now()
		s.buildMu.Lock()
		prewarmWaitMs += time.Since(waitStart).Milliseconds()
		buildStart := time.Now()
		a := &attempt{seq: s.nextSeq()}
		br, err := s.runBuild(r.Context(), st, a.seq, env...)
		s.buildMu.Unlock()
		a.br, a.buildMs = br, time.Since(buildStart).Milliseconds()
		if err != nil {
			m := map[string]any{"ok": false, "code": "buildFailed", "error": err.Error(), "output": br.output, "buildMs": a.buildMs, "seq": a.seq}
			s.packageDiscovery(m, br.notice)
			if errors.As(err, &refused) {
				if fallback {
					return a, false
				}
				m["refused"] = refused.refused
				refused = nil
			}
			reply(422, m)
			return nil, false
		}
		reports, done := s.expectReport(a.seq)
		defer done()
		br.notice["seq"] = float64(a.seq)
		// An older loader takes the pill down before it applies the patch, so its report, and the
		// settle shots after it, come after the pill is off the screen. One that says pillStays
		// keeps it up, and the shots leave its area out (holdPill does nothing for it).
		s.holdPill(st, true)
		s.publishTo(st, br.notice)
		a.published = time.Now()
		if s.record(st).Platform == "ios-device" {
			// A phone reads the notice from its container, not from /next.
			if err := s.pushPatch(r.Context(), st, br.notice, r.Header); err != nil {
				reply(502, map[string]any{"ok": false, "code": "deviceWriteFailed", "seq": a.seq, "buildMs": a.buildMs, "error": err.Error()})
				return nil, false
			}
		}
		select {
		case a.rep = <-reports:
			return a, true
		case <-time.After(s.cfg.ReportTimeout):
			reply(504, map[string]any{"ok": false, "code": "noReport", "seq": a.seq, "buildMs": a.buildMs,
				"error": fmt.Sprintf("the app sent no patch report for seq %d in %s", a.seq, s.cfg.ReportTimeout)})
		case <-r.Context().Done():
		}
		return nil, false
	}
	a, ok := run()
	if !ok {
		if refused != nil {
			rebuild(a.seq, a.buildMs, refused)
		}
		return
	}
	first := a
	// An iOS simulator patch linked without auto-link (its notice says autolink: false) that the
	// app refuses asks for a library the app never loaded. Build it once more with auto-link:
	//   - refused at dlopen: the builder then keeps auto-link for the rest of its plan.
	//   - one of its weak symbols missing (code missingWeak, found before dlopen): for this patch
	//     only, since loading it loads the library for later patches.
	var retry map[string]any
	if ok, _ := a.rep["ok"].(bool); !ok && a.br.notice["autolink"] == false {
		relink := ""
		switch {
		case a.rep["code"] == "missingWeak":
			relink = "LIVESWAP_AUTOLINK=patch"
		case strings.HasPrefix(fmt.Sprint(a.rep["error"]), "dlopen("):
			relink = "LIVESWAP_AUTOLINK=1"
		}
		if relink != "" {
			retry = map[string]any{"seq": a.seq, "buildMs": a.buildMs, "error": a.rep["error"]}
			if a, ok = run(relink); !ok {
				if refused != nil {
					rebuild(a.seq, a.buildMs, refused)
				}
				return
			}
		}
	}
	seq, br, rep, buildMs := a.seq, a.br, a.rep, a.buildMs
	applyMs := time.Since(a.published).Milliseconds()
	if ok, _ := rep["ok"].(bool); !ok {
		m := map[string]any{"ok": false, "code": "needsRebuild", "seq": seq, "buildMs": buildMs,
			"error": rep["error"], "report": rep}
		if retry != nil {
			m["autolinkRetry"] = retry
		}
		reply(409, m)
		return
	}

	resp := map[string]any{"ok": true, "target": target, "seq": seq, "buildMs": buildMs, "applyMs": applyMs,
		"report": rep, "build": br.notice, "timings": timings(rep)}
	if retry != nil {
		resp["autolinkRetry"] = retry
	}
	finish(resp, seq, first.published)
}

// traceApply appends one row per /apply to applies.jsonl: the stages the extension timed, the
// build's own *Ms fields (compileMs, dexMs, signMs, ...) and the app's report timings. The tree,
// the compiler output and the report body stay out; the response carries those.
func (s *Server) traceApply(start time.Time, target string, status int, m map[string]any) {
	row := map[string]any{"t": start.UTC().Format(time.RFC3339Nano), "target": target, "status": status}
	for _, k := range []string{"code", "seq", "prewarmWaitMs", "buildMs", "applyMs", "uiMs", "compareMs", "totalMs", "changed", "beforeLate", "autolinkRetry", "timings", "settle", "fallback", "rebuild", "reason", "pid", "discovery"} {
		if v, ok := m[k]; ok {
			row[k] = v
		}
	}
	if discovery, ok := row["discovery"].(map[string]any); ok {
		if name, ok := discovery["report"].(string); ok {
			d := maps.Clone(discovery)
			d["report"] = filepath.Base(name)
			row["discovery"] = d
		}
	}
	if b, ok := m["build"].(map[string]any); ok {
		bt := map[string]any{}
		for k, v := range b {
			if _, num := v.(float64); num && strings.HasSuffix(k, "Ms") {
				bt[k] = v
			}
		}
		row["buildTimings"] = bt
	}
	line, err := json.Marshal(row)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.applyLog != nil {
		s.applyLog.Write(append(line, '\n'))
	}
}

// timings picks the numeric fields an app reports about the patch.
func timings(rep map[string]any) map[string]any {
	t := map[string]any{}
	for _, k := range []string{"downloadMs", "redefineMs", "recomposeMs", "loadMs", "shownMs", "bytes", "classes"} {
		if v, ok := rep[k]; ok {
			t[k] = v
		}
	}
	return t
}

type settled struct {
	b      []byte
	err    error
	stable bool
	shots  int
	ms     int64
	// timeline holds [ms since the report, 1 if the shot differed from the one before]
	// per shot, kept only with SettleTrace.
	timeline [][2]int64
}

// settle takes screenshots after the app's report and returns the last. A SettleTimeout of 0
// takes one shot and trusts the report. Otherwise it stops at SettleTimeout, or earlier once the
// screen is still:
//   - SettleQuiet > 0: no shot has differed from the one before for SettleQuiet. A shot that
//     takes a few ms can land twice inside one frame, or inside a pause in an animation, so two
//     equal shots in a row prove nothing on their own; a window longer than those pauses does.
//   - SettleQuiet 0: two shots in a row match. That fits a shot slow enough (simctl, adb) that
//     its own latency spans the motion.
//
// The quiet window compares PNG bytes: one encoder writes one picture the same way every time,
// and an encoder change can only read as motion, which waits longer rather than settling early.
//
// While the loader keeps its pill up (pillStays), the pill's area is left out of every comparison,
// so a spinning pill doesn't read as motion. That compares decoded pixels under either rule.
func (s *Server) settle(target string, from http.Header) settled {
	start := time.Now()
	st := s.targetEntry(target)
	var out settled
	var prev []byte
	var prevImg image.Image
	lastChange := start
	for {
		b, err := s.loupe.screenshot(target, from)
		now := time.Now()
		out.shots++
		if err != nil {
			out.err = err
			break
		}
		out.b = b
		if s.cfg.SettleTimeout <= 0 {
			break
		}
		var same bool
		if mask := s.pillMask(st); !mask.rect.Empty() {
			img, err := png.Decode(bytes.NewReader(b))
			if err != nil {
				break
			}
			same = prevImg != nil && samePixelsExcept(prevImg, img, mask.in(img.Bounds()))
			prevImg = img
		} else if s.cfg.SettleQuiet > 0 {
			same = prev != nil && bytes.Equal(prev, b)
		} else {
			img, err := png.Decode(bytes.NewReader(b))
			if err != nil {
				break
			}
			same = prevImg != nil && (bytes.Equal(prev, b) || samePixels(prevImg, img))
			prevImg = img
		}
		prev = b
		if s.cfg.SettleTrace {
			d := int64(1)
			if same {
				d = 0
			}
			out.timeline = append(out.timeline, [2]int64{now.Sub(start).Milliseconds(), d})
		}
		if !same {
			lastChange = now
		}
		if s.cfg.SettleQuiet > 0 && same && now.Sub(lastChange) >= s.cfg.SettleQuiet ||
			s.cfg.SettleQuiet <= 0 && same {
			out.stable = true
			// A traced run keeps shooting to the timeout, so every rule can be scored on it later.
			if !s.cfg.SettleTrace {
				break
			}
		}
		if time.Since(start) >= s.cfg.SettleTimeout {
			break
		}
	}
	out.ms = time.Since(start).Milliseconds()
	return out
}

func settleFields(sh settled) map[string]any {
	m := map[string]any{"stable": sh.stable, "shots": sh.shots, "settleMs": sh.ms}
	if sh.timeline != nil {
		m["timeline"] = sh.timeline
	}
	return m
}

// pillNoise is how far, in 8-bit levels per channel, a pixel may move between the before and
// after shots and still count as the same while the pill stays up. On a physical iPhone a no-op
// apply moved about 150k pixels by 1 to 3 levels while the pill's window was up.
const pillNoise = 4

// pixelsChanged reports whether two screenshots differ, and false for ok when either is missing
// or does not decode. The status bar counts: a clock that ticks between them reads as a change.
// Pixels inside mask (pillArea, scaled to the screenshots) don't count.
func pixelsChanged(a, b []byte, mask pillArea) (changed, ok bool) {
	if a == nil || b == nil {
		return false, false
	}
	// Equal bytes are equal pixels; the header check keeps "does not decode" meaning ok false.
	if bytes.Equal(a, b) {
		if _, err := png.DecodeConfig(bytes.NewReader(a)); err == nil {
			return false, true
		}
	}
	ia, err := png.Decode(bytes.NewReader(a))
	if err != nil {
		return false, false
	}
	ib, err := png.Decode(bytes.NewReader(b))
	if err != nil {
		return false, false
	}
	skip := mask.in(ia.Bounds())
	if skip.Empty() {
		return !samePixelsExcept(ia, ib, skip), true
	}
	return !nearPixelsExcept(ia, ib, skip, pillNoise), true
}

// nearPixelsExcept is samePixelsExcept with each 8-bit channel allowed to move by up to tol.
func nearPixelsExcept(a, b image.Image, skip image.Rectangle, tol int) bool {
	if a.Bounds() != b.Bounds() {
		return false
	}
	r := a.Bounds()
	near := func(p, q uint32) bool {
		d := int(p>>8) - int(q>>8)
		return d <= tol && d >= -tol
	}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if image.Pt(x, y).In(skip) {
				continue
			}
			r1, g1, b1, a1 := a.At(x, y).RGBA()
			r2, g2, b2, a2 := b.At(x, y).RGBA()
			if !near(r1, r2) || !near(g1, g2) || !near(b1, b2) || !near(a1, a2) {
				return false
			}
		}
	}
	return true
}

// samePixels compares two decoded pictures. Two of the same kind compare their Pix rows
// directly; otherwise each pixel's RGBA(), so an NRGBA and an RGBA of one picture match.
func samePixels(a, b image.Image) bool { return samePixelsExcept(a, b, image.Rectangle{}) }

// samePixelsExcept is samePixels with the pixels inside skip left out.
func samePixelsExcept(a, b image.Image, skip image.Rectangle) bool {
	if a.Bounds() != b.Bounds() {
		return false
	}
	r := a.Bounds()
	skip = skip.Intersect(r)
	if pa, sa, oa, bpp, ok := pixRows(a); ok {
		if pb, sb, ob, bppB, ok := pixRows(b); ok && bpp == bppB && fmt.Sprintf("%T", a) == fmt.Sprintf("%T", b) {
			w := r.Dx() * bpp
			// The skipped columns, in bytes from the row's start.
			s0, s1 := (skip.Min.X-r.Min.X)*bpp, (skip.Max.X-r.Min.X)*bpp
			for y := 0; y < r.Dy(); y++ {
				ra, rb := pa[oa+y*sa:oa+y*sa+w], pb[ob+y*sb:ob+y*sb+w]
				if !skip.Empty() && y >= skip.Min.Y-r.Min.Y && y < skip.Max.Y-r.Min.Y {
					if !bytes.Equal(ra[:s0], rb[:s0]) || !bytes.Equal(ra[s1:], rb[s1:]) {
						return false
					}
					continue
				}
				if !bytes.Equal(ra, rb) {
					return false
				}
			}
			return true
		}
	}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			if image.Pt(x, y).In(skip) {
				continue
			}
			r1, g1, b1, a1 := a.At(x, y).RGBA()
			r2, g2, b2, a2 := b.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
				return false
			}
		}
	}
	return true
}

// pixRows returns an image's pixel bytes, stride, the offset of its first pixel and its bytes
// per pixel, for the kinds the PNG decoder returns for screenshots.
func pixRows(img image.Image) (pix []byte, stride, off, bpp int, ok bool) {
	r := img.Bounds()
	switch m := img.(type) {
	case *image.NRGBA:
		return m.Pix, m.Stride, m.PixOffset(r.Min.X, r.Min.Y), 4, true
	case *image.RGBA:
		return m.Pix, m.Stride, m.PixOffset(r.Min.X, r.Min.Y), 4, true
	case *image.NRGBA64:
		return m.Pix, m.Stride, m.PixOffset(r.Min.X, r.Min.Y), 8, true
	case *image.RGBA64:
		return m.Pix, m.Stride, m.PixOffset(r.Min.X, r.Min.Y), 8, true
	case *image.Gray:
		return m.Pix, m.Stride, m.PixOffset(r.Min.X, r.Min.Y), 1, true
	}
	return nil, 0, 0, 0, false
}
