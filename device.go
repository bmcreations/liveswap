package main

// A physical iPhone can't reach liveswap's HTTP server: liveswap binds loopback only. So for an
// "ios-device" launch the loader polls a folder in the app's container instead (LIVESWAP_DIR, see
// ios/loader/Logic.swift LiveswapFolder), and liveswap reads and writes that folder through loupe's
// /api/app-file route:
//
//   - an apply PUTs patches/<name>, then notice.json, which names the patch, its size and the launch;
//   - pill.json holds the pill /next would send, rewritten each time its pillSeq moves;
//   - a pump GETs reports-<launch>.jsonl and feeds each new whole line to ingestReport, as a POST
//     to /report would be.
//
// What loupe's route looks like is kept to deviceLaunchAnswer, putAppFile and getAppFile, so a
// change on loupe's side is a change here only.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// deviceDir is the loader's folder, relative to the app's container (its home directory).
const deviceDir = "Library/liveswap"

var (
	// A physical iPhone's UDID: 8-16 hex digits since the iPhone XS, 40 before.
	deviceUDIDRe = regexp.MustCompile(`^([0-9A-Fa-f]{8}-[0-9A-Fa-f]{16}|[0-9A-Fa-f]{40})$`)
	teamRe       = regexp.MustCompile(`^[A-Z0-9]{10}$`)
)

// deviceLaunchAnswer is /launch-spec's answer for a physical iPhone: loupe copies files into the
// container (signing Mach-O files with the app's team), replaces @home with the container's path,
// and reports the launch loaded once marker exists.
func deviceLaunchAnswer(loader, launch string) map[string]any {
	return map[string]any{
		"env": map[string]string{
			"DYLD_INSERT_LIBRARIES": "@home/" + deviceDir + "/loader.dylib",
			"LIVESWAP_DIR":          "@home/" + deviceDir,
			"LIVESWAP_LAUNCH":       launch,
		},
		"files":  []map[string]string{{"src": loader, "dst": deviceDir + "/loader.dylib"}},
		"marker": deviceDir + "/loaded",
	}
}

// putAppFile writes body to path in the container of the app pkg on target.
func (c *loupeClient) putAppFile(ctx context.Context, target, pkg, path string, body []byte, from http.Header) error {
	q := url.Values{"target": {target}, "package": {pkg}, "path": {path}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.base+"/api/app-file?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	c.auth(req, from)
	resp, err := c.slow.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return &statusError{"/api/app-file", resp.StatusCode, string(bytes.TrimSpace(b))}
	}
	return nil
}

// getAppFile reads path from the container of the app pkg on target. A file that isn't there
// reads as empty.
func (c *loupeClient) getAppFile(target, pkg, path string) ([]byte, error) {
	b, err := c.get("/api/app-file", url.Values{"target": {target}, "package": {pkg}, "path": {path}}, http.Header{})
	var se *statusError
	if errors.As(err, &se) && se.status == http.StatusNotFound {
		return nil, nil
	}
	return b, err
}

func (c *loupeClient) auth(req *http.Request, from http.Header) {
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for _, h := range passHeaders {
		if v := from.Get(h); v != "" {
			req.Header.Set(h, v)
		}
	}
}

// pushPatch hands a published notice to the app on a physical iPhone: the patch first, then the
// notice, so the loader never sees a notice whose patch has not started arriving. The loader also
// waits until the patch file has the notice's bytes.
func (s *Server) pushPatch(ctx context.Context, st *targetLaunch, notice map[string]any, from http.Header) error {
	s.mu.Lock()
	l, launch := st.rec, st.id
	s.mu.Unlock()
	name, _ := notice["name"].(string)
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return fmt.Errorf("the build's notice names no patch file (name %q)", name)
	}
	patch, err := os.ReadFile(filepath.Join(s.patchesDir, name))
	if err != nil {
		return fmt.Errorf("reading the patch: %w", err)
	}
	n := make(map[string]any, len(notice)+2)
	for k, v := range notice {
		n[k] = v
	}
	n["bytes"] = len(patch)
	n["launch"] = launch
	body, err := json.Marshal(n)
	if err != nil {
		return err
	}
	// The pill goes first, as in a /next reply carrying the notice. For an older loader it is held
	// by now, so this is the cleared pill, and the loader takes it down before the patch lands.
	if err := s.writePill(ctx, st, from); err != nil {
		log.Printf("liveswap: %v", err)
	}
	if err := s.loupe.putAppFile(ctx, l.Target, l.Package, deviceDir+"/patches/"+name, patch, from); err != nil {
		return fmt.Errorf("writing the patch to the app: %w", err)
	}
	if err := s.loupe.putAppFile(ctx, l.Target, l.Package, deviceDir+"/notice.json", body, from); err != nil {
		return fmt.Errorf("writing the notice to the app: %w", err)
	}
	return nil
}

// writePill puts st's pill in the app's container as pill.json, as /next would send it, when its
// pillSeq has moved since the last write for this launch (LiveswapFolder.pill). A launch that has
// shown no pill yet has nothing on its screen to take down, so no pill writes nothing. Writes go
// one at a time, so the file's pillSeq never goes back.
func (s *Server) writePill(ctx context.Context, st *targetLaunch, from http.Header) error {
	st.pillWriting.Lock()
	defer st.pillWriting.Unlock()
	s.mu.Lock()
	l, launch, seq, p, wrote := st.rec, st.id, st.pillSeq, st.pillLocked(), st.pillWrote
	s.mu.Unlock()
	if wrote.launch == launch && wrote.seq >= seq || wrote.launch != launch && p == nil {
		return nil
	}
	body, err := json.Marshal(map[string]any{"launch": launch, "pillSeq": seq, "pill": p})
	if err != nil {
		return err
	}
	if err := s.loupe.putAppFile(ctx, l.Target, l.Package, deviceDir+"/pill.json", body, from); err != nil {
		return fmt.Errorf("writing the pill to the app: %w", err)
	}
	s.mu.Lock()
	st.pillWrote = pillWrite{launch, seq}
	s.mu.Unlock()
	return nil
}

// pumpPill keeps pill.json on a phone in step with st's pill until ctx ends: it writes after each
// change, and a second after a write that failed.
func (s *Server) pumpPill(ctx context.Context, st *targetLaunch) {
	failing := false
	for {
		s.mu.Lock()
		changed := st.changed
		s.mu.Unlock()
		var retry <-chan time.Time
		if err := s.writePill(ctx, st, http.Header{}); err != nil && ctx.Err() == nil {
			if !failing {
				log.Printf("liveswap: %v", err)
			}
			failing = true
			retry = time.After(time.Second)
		} else {
			failing = false
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-retry:
		}
	}
}

// reportsPath is the loader's reports file for a launch (LiveswapFolder.reports).
func reportsPath(launch string) string {
	if launch == "" {
		return deviceDir + "/reports.jsonl"
	}
	return deviceDir + "/reports-" + launch + ".jsonl"
}

// newReports splits the reports file buf, of which off bytes were read before, into the whole
// lines past off and the offset to read from next. A line the loader is still writing has no
// newline yet and waits for the next read. A file shorter than off was started over: it is read
// from the top.
func newReports(buf []byte, off int) (lines [][]byte, next int) {
	if len(buf) < off {
		off = 0
	}
	end := bytes.LastIndexByte(buf[off:], '\n')
	if end < 0 {
		return nil, off
	}
	for _, line := range bytes.Split(buf[off:off+end], []byte{'\n'}) {
		if line = bytes.TrimSpace(line); len(line) > 0 {
			lines = append(lines, line)
		}
	}
	return lines, off + end + 1
}

// startReportPump reads the reports of st's current launch from the app's container until the next
// launch on that phone, and marks the app as polling while it answers: the device has no /next to
// count. It also starts pumpPill for the launch.
func (s *Server) startReportPump(st *targetLaunch) {
	ctx, cancel := context.WithCancel(s.stopCtx())
	s.mu.Lock()
	if st.pumpStop != nil {
		st.pumpStop()
	}
	st.pumpStop = cancel
	l, launch := st.rec, st.id
	s.mu.Unlock()
	// A phone never polls /next, which is where a simulator's watcher starts, so it starts here.
	s.watch(st, l.Target)
	go s.pumpPill(ctx, st)
	fast := s.cfg.DevicePoll
	if fast <= 0 {
		fast = 250 * time.Millisecond
	}
	go func() {
		off, alive, failing := 0, false, false
		for {
			buf, err := s.loupe.getAppFile(l.Target, l.Package, reportsPath(launch))
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				if !failing {
					log.Printf("liveswap: reading the app's reports on %s: %v", l.Target, err)
				}
				failing = true
			} else {
				failing = false
				var lines [][]byte
				lines, off = newReports(buf, off)
				for _, line := range lines {
					rec := map[string]any{}
					if json.Unmarshal(line, &rec) != nil {
						rec = map[string]any{"raw": string(line)}
					}
					if ev, _ := rec["event"].(string); ev == "baseline" {
						alive = true
					}
					s.ingestReport(st, rec)
				}
				if alive {
					// The loader started in this launch: count each read as a poll.
					s.mu.Lock()
					st.lastPoll = time.Now()
					st.pollStarted = st.lastPoll
					s.mu.Unlock()
				}
			}
			wait := fast
			s.mu.Lock()
			if alive && len(s.waiters) == 0 && st.startWaiter == nil {
				wait = time.Second
			}
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

// deviceIdentity is the codesign identity a patch for p's app on a physical iPhone is signed
// with: the one that signed liveswap's own build of the app, whose team must be the launch's. A
// dylib signed by another team doesn't load into the app.
func (s *Server) deviceIdentity(p *project, team string) (string, error) {
	app := builtApp(p)
	out, err := exec.Command("codesign", "-dvv", app).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("reading the signature of %s: %v: %s", app, err, bytes.TrimSpace(out))
	}
	authority, appTeam := parseCodesign(string(out))
	if authority == "" {
		return "", fmt.Errorf("%s is not signed with a certificate; build it for a device with a signing team", app)
	}
	if team != "" && appTeam != team {
		return "", fmt.Errorf("liveswap's build of the app is signed by team %s, but the app on the phone by team %s", appTeam, team)
	}
	ids, err := exec.Command("security", "find-identity", "-v", "-p", "codesigning").Output()
	if err != nil {
		return "", fmt.Errorf("listing signing identities: %v", err)
	}
	return pickIdentity(string(ids), authority)
}

// parseCodesign reads the leaf certificate's name and the team from `codesign -dvv` output.
func parseCodesign(out string) (authority, team string) {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Authority="); ok && authority == "" {
			authority = v
		}
		if v, ok := strings.CutPrefix(line, "TeamIdentifier="); ok {
			team = v
		}
	}
	return authority, team
}

var identityLine = regexp.MustCompile(`^\s*\d+\) ([0-9A-F]{40}) "(.*)"`)

// pickIdentity is the hash of the one valid identity named authority in `security find-identity
// -v` output. The same identity can be listed once per keychain; two different ones of that name
// are ambiguous.
func pickIdentity(out, authority string) (string, error) {
	found := ""
	for _, line := range strings.Split(out, "\n") {
		m := identityLine.FindStringSubmatch(line)
		if m == nil || m[2] != authority {
			continue
		}
		if found != "" && found != m[1] {
			return "", fmt.Errorf("two signing identities are named %q; remove the expired one from the keychain", authority)
		}
		found = m[1]
	}
	if found == "" {
		return "", fmt.Errorf("no valid signing identity named %q in the keychain, which signed liveswap's build of the app", authority)
	}
	return found, nil
}
