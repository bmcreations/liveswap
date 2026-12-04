package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	udidRe = regexp.MustCompile(`^[0-9A-Fa-f-]{36}$`)
	abiRe  = regexp.MustCompile(`^(arm64-v8a|x86_64)$`)
	// optionValueRe is loupe's rule for an agent option's value (loupe docs/extensions.md,
	// "What loupe checks").
	optionValueRe = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,200}$`)
)

// launchSpecRequest is what loupe sends before a launch that names this
// extension in "with" (loupe docs/extensions.md, Launch injection).
type launchSpecRequest struct {
	Target   string `json:"target"`
	Platform string `json:"platform"`
	Package  string `json:"package"`
	UDID     string `json:"udid"`
	Abi      string `json:"abi"`
	Team     string `json:"team"` // the app's signing team, on a phone
	// IOSVersion is the simulator runtime's iOS version on Revyl ("27.0"). liveswap builds nothing
	// for a Revyl launch, so it only reads it.
	IOSVersion string `json:"iosVersion"`
}

// launchBuilds compiles the loader and agent once per simulator or ABI and
// reuses the result for later launches.
type launchBuilds struct {
	srcDir, outDir string
	mu             sync.Mutex
	done           map[string]string
}

func newLaunchBuilds(srcDir, dataDir string) *launchBuilds {
	return &launchBuilds{srcDir: srcDir, outDir: filepath.Join(dataDir, "launch"), done: map[string]string{}}
}

// build runs script with args once per key and returns want, which the script
// must have written.
func (b *launchBuilds) build(key, want string, script string, args ...string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.done[key]; ok {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	cmd := exec.Command(filepath.Join(b.srcDir, script), args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%s: %v: %s", script, err, strings.TrimSpace(string(out)))
	}
	if _, err := os.Stat(want); err != nil {
		return "", fmt.Errorf("%s ran but %s is missing", script, want)
	}
	b.done[key] = want
	return want, nil
}

func (s *Server) handleLaunchSpec(w http.ResponseWriter, r *http.Request) {
	var req launchSpecRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if why := declines(req, s.cfg.IOSDevice, s.tunnel != nil); why != "" {
		// Nothing to load: loupe launches the app without liveswap. The launch record stays the
		// last app liveswap did launch, so a fallback still relaunches that one.
		w.Header().Set("X-Liveswap-Declined", why)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	b := s.launch
	switch req.Platform {
	case "ios-simulator":
		if !udidRe.MatchString(req.UDID) {
			http.Error(w, "udid must be a simulator UDID", http.StatusBadRequest)
			return
		}
		out := filepath.Join(b.outDir, "ios", req.UDID)
		dylib, err := b.build("ios/"+req.UDID, filepath.Join(out, "liveswap_loader.dylib"), "ios/loader/build.sh", req.UDID, out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.newLaunch()
		s.recordLaunch(req)
		s.warmIOS()
		writeJSON(w, http.StatusOK, map[string]any{"env": map[string]string{
			"DYLD_INSERT_LIBRARIES": dylib,
			"LIVESWAP_SERVER":       "http://" + s.cfg.Addr,
			"LIVESWAP_LAUNCH":       s.currentLaunch(),
		}})
	case "ios-device":
		if !deviceUDIDRe.MatchString(req.UDID) {
			http.Error(w, "udid must be an iPhone's UDID", http.StatusBadRequest)
			return
		}
		if !teamRe.MatchString(req.Team) {
			http.Error(w, "team must be the app's 10-character signing team", http.StatusBadRequest)
			return
		}
		// Unsigned: loupe signs the copy it puts in the container with the app's team.
		out := filepath.Join(b.outDir, "iphoneos")
		dylib, err := b.build("iphoneos", filepath.Join(out, "liveswap_loader.dylib"), "ios/loader/build.sh", "iphoneos", out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.newLaunch()
		s.recordLaunch(req)
		s.warmIOS()
		l, _ := s.launchRecorded()
		s.startReportPump(l, s.currentLaunch())
		writeJSON(w, http.StatusOK, deviceLaunchAnswer(dylib, s.currentLaunch()))
	case "revyl-ios":
		// The app carries the loader already: its Debug build links it (ios/builder/baseline.sh with
		// LIVESWAP_EMBED_LOADER=1), as a Revyl simulator takes no DYLD_INSERT_LIBRARIES. So nothing is built.
		// loupe passes the args with `revyl device launch --launch-arg`, which puts them in the app's
		// UserDefaults, and tunnels the port of the registered tunnelUrl, the one named here.
		s.newLaunch()
		s.recordLaunch(req)
		s.warmIOS()
		writeJSON(w, http.StatusOK, map[string]any{
			"args":   []string{"-LiveswapServer", s.tunnelURL(), "-LiveswapLaunch", s.currentLaunch()},
			"tunnel": true,
		})
	case "android":
		if !abiRe.MatchString(req.Abi) {
			http.Error(w, "abi must be arm64-v8a or x86_64", http.StatusBadRequest)
			return
		}
		so, err := b.build("agent/"+req.Abi, filepath.Join(b.outDir, "android", req.Abi, "libliveswap.so"),
			"android/agent/build.sh", req.Abi, filepath.Join(b.outDir, "android", req.Abi))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		dex, err := b.build("runtime", filepath.Join(b.outDir, "android", "liveswap_runtime.dex"),
			"android/runtime/build.sh", filepath.Join(b.outDir, "android"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.newLaunch()
		s.recordLaunch(req)
		s.startPrewarm()
		// The abstract socket the runtime dials: loupe runs `adb reverse localabstract:<name>
		// tcp:<our port>` on each launch, so the app needs no INTERNET permission.
		sock := s.name()
		opts := map[string]string{"runtime": "@dex", "server": "local://" + sock}
		// The runtime sends its target on /next and in reports, so staleLoader can turn away an
		// app still attached on another device. Left out when loupe's check on option values
		// would refuse it (and with it the launch).
		if optionValueRe.MatchString(req.Target) {
			opts["target"] = req.Target
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"agent": map[string]any{
				"so":      so,
				"dex":     dex,
				"options": opts,
			},
			"reverse": sock,
		})
	default:
		http.Error(w, "platform must be ios-simulator, ios-device, revyl-ios or android", http.StatusBadRequest)
	}
}

// declines is why liveswap has nothing for a launch, or "". loupe injects liveswap into every
// launch by default and treats a 204 as "not for this app": Apple's own apps run no code
// liveswap can build. A platform liveswap has no loader for is declined too, so a default launch
// there goes ahead without liveswap instead of failing. A physical iPhone ("ios-device") is one
// when device is off (-ios-device=false), and a Revyl simulator ("revyl-ios") when there is no
// tunnel listener (-revyl=false).
func declines(req launchSpecRequest, device, tunnel bool) string {
	switch req.Platform {
	case "ios-simulator", "android":
	case "ios-device":
		if !device {
			return "liveswap was started with -ios-device=false, so it skips physical iPhones"
		}
	case "revyl-ios":
		if !tunnel {
			return "liveswap was started with -revyl=false, so it has no tunnel listener for Revyl simulators"
		}
	default:
		return fmt.Sprintf("liveswap has no loader for platform %q", req.Platform)
	}
	if req.Platform != "android" && strings.HasPrefix(req.Package, "com.apple.") {
		return "Apple's own app"
	}
	return ""
}

// defaultSrcDir is this package's source directory, where ios/ and android/
// hold the loader and agent scripts. It is the path the binary was built from.
func defaultSrcDir() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "."
	}
	return filepath.Dir(file)
}

// newLaunch marks that loupe is about to start a new app process. The process
// runs the installed build with no patches, so the next build must not diff
// against the patches the previous process had: builders drop their saved
// state when LIVESWAP_LAUNCH changes.
func (s *Server) newLaunch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launchID = strconv.FormatInt(time.Now().UnixNano(), 10)
}

func (s *Server) currentLaunch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.launchID
}

// startPrewarm runs the build command with LIVESWAP_PREWARM=1 for the launch
// newLaunch just set, in the background: the Android builder takes the new
// process's baseline and starts its warm compiler, so the launch's first apply
// skips Gradle. One runs at a time; a launch that lands during one runs another
// after it, for the newer launch id. Applies wait on buildMu meanwhile. A
// failure is only logged: the apply then takes Gradle as before.
func (s *Server) startPrewarm() {
	s.prewarmMu.Lock()
	defer s.prewarmMu.Unlock()
	if s.prewarmDone != nil {
		s.prewarmAgain = true
		return
	}
	done := make(chan struct{})
	s.prewarmDone = done
	go func() {
		for {
			s.prewarm()
			s.prewarmMu.Lock()
			if !s.prewarmAgain {
				s.prewarmDone = nil
				s.prewarmMu.Unlock()
				close(done)
				return
			}
			s.prewarmAgain = false
			s.prewarmMu.Unlock()
		}
	}()
}

func (s *Server) prewarm() {
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	start := time.Now()
	row := map[string]any{"t": start.UTC().Format(time.RFC3339Nano), "launch": s.currentLaunch()}
	sp, ok := s.currentSpec()
	var br *buildResult
	var err error
	if ok {
		br, err = s.execBuild(s.stopCtx(), sp, s.cfg.BuildTimeout, "LIVESWAP_PREWARM=1")
	}
	row["ms"] = time.Since(start).Milliseconds()
	if !ok {
		// Project mode before an /apply has named this app's project: its first apply takes the
		// baseline itself, as one with no prewarm does.
		row["skipped"] = "no project resolved for this launch yet"
	} else if err != nil {
		row["error"] = err.Error()
		row["output"] = br.output
		log.Printf("liveswap: prewarm: %v: %s", err, tail(br.output, 500))
	} else {
		row["result"] = br.notice
	}
	line, _ := json.Marshal(row)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prewarmLog != nil {
		s.prewarmLog.Write(append(line, '\n'))
	}
}

// waitPrewarm blocks until no prewarm runs. For tests.
func (s *Server) waitPrewarm() {
	s.prewarmMu.Lock()
	done := s.prewarmDone
	s.prewarmMu.Unlock()
	if done != nil {
		<-done
	}
}
