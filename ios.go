package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// iosApp is the Xcode project an iOS /apply resolved to.
type iosApp struct {
	Container string // the .xcworkspace or .xcodeproj, absolute
	Scheme    string
	Module    string // PRODUCT_MODULE_NAME
	Product   string // FULL_PRODUCT_NAME, e.g. Porchlight.app
	Exe       string // EXECUTABLE_NAME
	Generated bool   // the .xcodeproj was generated from project.yml by this resolve
	SDK       string // iphonesimulator or iphoneos; "" is the simulator
}

// sdk is the SDK a's builds and baseline are for.
func (a *iosApp) sdk() string {
	if a.SDK == "" {
		return iosSDK
	}
	return a.SDK
}

// sdkFor is the SDK that builds the app for a launch's platform: iphoneos for a physical iPhone.
func sdkFor(platform string) string {
	if platform == "ios-device" {
		return "iphoneos"
	}
	return iosSDK
}

// iosSDK is the SDK liveswap builds iOS apps for unless the launch was on a physical iPhone.
const iosSDK = "iphonesimulator"

// xcodegenPath is where Homebrew puts xcodegen, for a PATH without /opt/homebrew/bin.
var xcodegenPath = "/opt/homebrew/bin/xcodegen"

// resolveIOS finds the Xcode project and scheme under dir that build the launched app, and the
// builder that patches it: ios/builder/watch.py, with its state in dir/.build/liveswap.
func (s *Server) resolveIOS(dir string, l launchRecord) (*project, *resolveError) {
	app, rerr := s.findIOSApp(dir, l.Package, sdkFor(l.Platform))
	if rerr != nil {
		return nil, rerr
	}
	// baseline.sh and watch.py name the app <module>.app.
	if app.Product != app.Module+".app" {
		return nil, &resolveError{422, "unsupportedProduct", fmt.Sprintf("scheme %s builds %s, but liveswap's iOS builder expects the app to be named "+
			"after its Swift module (%s.app): set PRODUCT_NAME to %s for Debug, or start liveswap with -build-cmd and your own builder",
			app.Scheme, app.Product, app.Module, app.Module), map[string]any{"container": app.Container, "scheme": app.Scheme}}
	}
	thunk, err := s.thunkPath()
	if err != nil {
		return nil, &resolveError{500, "thunkFailed", "building liveswap-thunk, which every iOS patch build runs, failed: " + err.Error() +
			"; check that Xcode's Swift toolchain works (xcrun swift build), then apply again", nil}
	}
	src := s.srcDir()
	return &project{
		Spec: buildSpec{
			// A simulator patch is signed ad hoc ("-"); a device patch with the identity that signed
			// the app, which execBuild puts in LIVESWAP_IDENTITY (deviceIdentity).
			Cmd: shellJoin("python3", filepath.Join(src, "ios", "builder", "watch.py"), "--once") + ` "${LIVESWAP_IDENTITY:--}"`,
			Dir: dir,
			Env: []string{"LIVESWAP_PROJECT=" + dir, "LIVESWAP_MODULE=" + app.Module, "LIVESWAP_SDK=" + app.sdk(), "LIVESWAP_THUNK=" + thunk},
		},
		Detected: map[string]any{"container": app.Container, "scheme": app.Scheme, "module": app.Module, "bundleId": l.Package,
			"thunk": thunk, "xcodegen": app.Generated},
		ios: app,
	}, nil
}

// srcDir holds liveswap's ios/ and android/: -src, or the source dir this binary was built from.
func (s *Server) srcDir() string {
	if s.launch != nil {
		return s.launch.srcDir
	}
	if s.cfg.SrcDir != "" {
		return s.cfg.SrcDir
	}
	return defaultSrcDir()
}

// iosCandidate is a place an Xcode project may be: a container, or a project.yml to generate one from.
type iosCandidate struct {
	container string // .xcworkspace or .xcodeproj; "" for yml
	yml       string // project.yml, when the directory has no Xcode project
	text      []string
}

// findIOSApp is resolveIOS's search, cached per directory and bundle id: xcodebuild takes
// seconds per scheme.
func (s *Server) findIOSApp(dir, pkg, sdk string) (*iosApp, *resolveError) {
	key := dir + "\x00" + pkg + "\x00" + sdk
	s.iosMu.Lock()
	if a := s.iosCache[key]; a != nil && (isDir(a.Container) || isFile(filepath.Join(a.Container, "contents.xcworkspacedata"))) {
		s.iosMu.Unlock()
		return a, nil
	}
	s.iosMu.Unlock()

	cands := iosCandidates(dir)
	if len(cands) == 0 {
		return nil, &resolveError{422, "noXcodeProject", fmt.Sprintf("found no .xcworkspace, .xcodeproj or project.yml within %d levels of %s; "+
			"pass ?project= the directory of the app's Xcode project", projectDepth, dir), nil}
	}
	// Containers whose files name the bundle id come first; the rest are tried only when none do,
	// and a project.yml only when it is all there is, as generating one writes into the project.
	var named, rest []iosCandidate
	id := regexp.MustCompile(`(^|[^A-Za-z0-9.\-])` + regexp.QuoteMeta(pkg) + `($|[^A-Za-z0-9.\-])`)
	for _, c := range cands {
		if slices.ContainsFunc(c.text, func(f string) bool { b, _ := os.ReadFile(f); return id.Match(b) }) {
			named = append(named, c)
		} else if c.yml == "" || len(cands) == 1 {
			rest = append(rest, c)
		}
	}
	try := named
	if len(try) == 0 {
		try = rest
	}
	if len(try) > 6 {
		try = try[:6]
	}
	type found struct {
		app     iosApp
		target  string
		project string // PROJECT_FILE_PATH: the .xcodeproj a workspace's scheme builds from
	}
	var matches []found
	var tried []string
	for _, c := range try {
		generated := false
		if c.container == "" {
			var rerr *resolveError
			if c.container, rerr = s.xcodegen(c.yml); rerr != nil {
				return nil, rerr
			}
			generated = true
		}
		tried = append(tried, c.container)
		schemes, err := s.xcodeSchemes(c.container)
		if err != nil {
			return nil, &resolveError{422, "xcodebuildFailed", fmt.Sprintf("xcodebuild -list on %s failed: %v; open it in Xcode once "+
				"(or fix the error), then apply again", c.container, err), nil}
		}
		for _, sch := range schemes {
			sets, err := s.xcodeSettings(c.container, sch, sdk)
			if err != nil {
				continue // a scheme that doesn't build for the simulator, e.g. a macOS tool
			}
			for _, st := range sets {
				b := st.BuildSettings
				if b["PRODUCT_BUNDLE_IDENTIFIER"] != pkg || (b["PRODUCT_TYPE"] != "com.apple.product-type.application" && b["WRAPPER_EXTENSION"] != "app") {
					continue
				}
				matches = append(matches, found{iosApp{Container: c.container, Scheme: sch, Module: b["PRODUCT_MODULE_NAME"],
					Product: b["FULL_PRODUCT_NAME"], Exe: b["EXECUTABLE_NAME"], Generated: generated}, st.Target, b["PROJECT_FILE_PATH"]})
			}
		}
	}
	// One app target can show up more than once: in several schemes, or through a workspace and
	// its own .xcodeproj. Keep one per target, the workspace's and the scheme named like the target.
	var apps []found
	for _, m := range matches {
		i := slices.IndexFunc(apps, func(a found) bool { return a.target == m.target && a.project == m.project })
		switch {
		case i < 0:
			apps = append(apps, m)
		case strings.HasSuffix(m.app.Container, ".xcworkspace") && !strings.HasSuffix(apps[i].app.Container, ".xcworkspace"),
			m.app.Container == apps[i].app.Container && m.app.Scheme == m.target && apps[i].app.Scheme != m.target:
			apps[i] = m
		}
	}
	switch len(apps) {
	case 0:
		return nil, &resolveError{422, "noAppTarget", fmt.Sprintf("no scheme in %s builds an app with bundle id %s for the %s's Debug configuration; "+
			"pass ?project= the directory of that app's Xcode project", strings.Join(tried, ", "), pkg, sdkWhere(sdk)), nil}
	case 1:
	default:
		var cs []map[string]any
		for _, a := range apps {
			cs = append(cs, map[string]any{"container": a.app.Container, "scheme": a.app.Scheme, "target": a.target})
		}
		return nil, &resolveError{409, "ambiguousProject", fmt.Sprintf("%d app targets build bundle id %s; pass ?project= the directory "+
			"of the one you run", len(apps), pkg), map[string]any{"candidates": cs}}
	}
	a := apps[0].app
	a.SDK = sdk
	s.iosMu.Lock()
	if s.iosCache == nil {
		s.iosCache = map[string]*iosApp{}
	}
	s.iosCache[key] = &a
	s.iosMu.Unlock()
	return &a, nil
}

var workspaceRef = regexp.MustCompile(`location\s*=\s*"(?:group|container):([^"]+\.xcodeproj)"`)

// iosCandidates lists the Xcode projects under dir: in each directory its workspaces, else its
// projects, else its project.yml. A workspace (CocoaPods, a package checkout) wraps the projects
// beside it.
func iosCandidates(dir string) []iosCandidate {
	var out []iosCandidate
	walkProject(dir, func(d string, names []string) {
		var ws, ps []string
		yml := false
		for _, n := range names {
			switch {
			case strings.HasSuffix(n, ".xcworkspace"):
				ws = append(ws, n)
			case strings.HasSuffix(n, ".xcodeproj"):
				ps = append(ps, n)
			case n == "project.yml":
				yml = true
			}
		}
		switch {
		case len(ws) > 0:
			for _, w := range ws {
				c := iosCandidate{container: filepath.Join(d, w)}
				for _, p := range ps {
					c.text = append(c.text, filepath.Join(d, p, "project.pbxproj"))
				}
				if b, err := os.ReadFile(filepath.Join(d, w, "contents.xcworkspacedata")); err == nil {
					for _, m := range workspaceRef.FindAllSubmatch(b, -1) {
						c.text = append(c.text, filepath.Join(d, string(m[1]), "project.pbxproj"))
					}
				}
				out = append(out, c)
			}
		case len(ps) > 0:
			for _, p := range ps {
				out = append(out, iosCandidate{container: filepath.Join(d, p), text: []string{filepath.Join(d, p, "project.pbxproj")}})
			}
		case yml:
			y := filepath.Join(d, "project.yml")
			out = append(out, iosCandidate{yml: y, text: []string{y}})
		}
	})
	return out
}

// xcodegen generates the Xcode project yml describes and returns it.
func (s *Server) xcodegen(yml string) (string, *resolveError) {
	bin, err := exec.LookPath("xcodegen")
	if err != nil {
		if !isFile(xcodegenPath) {
			return "", &resolveError{422, "noXcodegen", fmt.Sprintf("%s has no Xcode project, only %s, and xcodegen is not installed: "+
				"brew install xcodegen (or run xcodegen generate there yourself), then apply again", filepath.Dir(yml), filepath.Base(yml)), nil}
		}
		bin = xcodegenPath
	}
	d := filepath.Dir(yml)
	if _, err := s.runTool(2*time.Minute, d, bin, "generate", "--spec", yml); err != nil {
		return "", &resolveError{422, "xcodegenFailed", fmt.Sprintf("xcodegen generate in %s failed: %v; fix project.yml, then apply again", d, err), nil}
	}
	ents, _ := os.ReadDir(d)
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".xcodeproj") {
			return filepath.Join(d, e.Name()), nil
		}
	}
	return "", &resolveError{422, "xcodegenFailed", fmt.Sprintf("xcodegen generate in %s wrote no .xcodeproj", d), nil}
}

// containerArgs are xcodebuild's arguments naming c.
func containerArgs(c string) []string {
	if strings.HasSuffix(c, ".xcworkspace") {
		return []string{"-workspace", c}
	}
	return []string{"-project", c}
}

// xcodeSchemes lists c's schemes, the one named like c first, at most 12.
func (s *Server) xcodeSchemes(c string) ([]string, error) {
	out, err := s.runTool(2*time.Minute, filepath.Dir(c), "xcodebuild", append([]string{"-list", "-json"}, containerArgs(c)...)...)
	if err != nil {
		return nil, err
	}
	var l struct {
		Project, Workspace struct{ Schemes []string }
	}
	if i := bytes.IndexByte(out, '{'); i < 0 || json.Unmarshal(out[i:], &l) != nil {
		return nil, errors.New("xcodebuild -list printed no JSON")
	}
	schemes := append(l.Project.Schemes, l.Workspace.Schemes...)
	base := strings.TrimSuffix(filepath.Base(c), filepath.Ext(c))
	if i := slices.Index(schemes, base); i > 0 {
		schemes = append([]string{base}, slices.Delete(schemes, i, i+1)...)
	}
	if len(schemes) > 12 {
		schemes = schemes[:12]
	}
	return schemes, nil
}

type xcodeTargetSettings struct {
	Target        string
	BuildSettings map[string]string
}

func (s *Server) xcodeSettings(c, scheme, sdk string) ([]xcodeTargetSettings, error) {
	args := append([]string{"-showBuildSettings", "-json", "-scheme", scheme, "-sdk", sdk, "-configuration", "Debug"}, containerArgs(c)...)
	out, err := s.runTool(2*time.Minute, filepath.Dir(c), "xcodebuild", args...)
	if err != nil {
		return nil, err
	}
	var sets []xcodeTargetSettings
	if i := bytes.IndexByte(out, '['); i < 0 || json.Unmarshal(out[i:], &sets) != nil {
		return nil, errors.New("xcodebuild -showBuildSettings printed no JSON")
	}
	return sets, nil
}

// runTool runs name with args in dir and returns its stdout. A timeout or liveswap stopping kills
// it with its process group. The error ends with the tail of its stderr.
func (s *Server) runTool(timeout time.Duration, dir, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(s.stopCtx(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			err = fmt.Errorf("timed out after %s", timeout)
		}
		if e := strings.TrimSpace(tail(stderr.String(), 1500)); e != "" {
			err = fmt.Errorf("%v: %s", err, e)
		}
		return stdout.Bytes(), err
	}
	return stdout.Bytes(), nil
}

// thunkPath is liveswap-thunk's path, built on first use with ios/thunk/build.sh into the data
// dir, as the source dir may be read-only. LIVESWAP_THUNK naming a file skips the build.
func (s *Server) thunkPath() (string, error) {
	s.thunkMu.Lock()
	defer s.thunkMu.Unlock()
	if s.thunk != "" && isFile(s.thunk) {
		return s.thunk, nil
	}
	if p := os.Getenv("LIVESWAP_THUNK"); p != "" && isFile(p) {
		s.thunk = p
		return p, nil
	}
	script := filepath.Join(s.srcDir(), "ios", "thunk", "build.sh")
	if !isFile(script) {
		return "", fmt.Errorf("%s is missing; is -src liveswap's source directory?", script)
	}
	var args []string
	if s.cfg.DataDir != "" {
		args = []string{"--scratch-path", filepath.Join(s.cfg.DataDir, "thunk")}
	}
	t := time.Now()
	out, err := s.runTool(15*time.Minute, filepath.Dir(script), script, args...)
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	p := strings.TrimSpace(lines[len(lines)-1])
	if !isFile(p) {
		return "", fmt.Errorf("build.sh printed %q, which is not a file", p)
	}
	log.Printf("liveswap: built liveswap-thunk in %s: %s", time.Since(t).Round(time.Second), p)
	s.thunk = p
	return p, nil
}

// warmIOS builds liveswap-thunk in the background when a simulator launch names liveswap, so the
// first iOS apply doesn't wait for it. With -build-cmd the builder brings its own.
func (s *Server) warmIOS() {
	if s.cfg.BuildCmd != "" {
		return
	}
	go func() {
		if _, err := s.thunkPath(); err != nil {
			log.Printf("liveswap: building liveswap-thunk: %v", err)
		}
	}()
}

// baselineDir is where ios/builder keeps p's baseline: its arguments, flags, source snapshot and build.
func baselineDir(p *project) string { return filepath.Join(p.Dir, ".build", "liveswap") }

// bootstrapReason says why the app can't take a patch yet, or "" when it can. A patch is diffed
// against liveswap's own build of the app (ios/builder/baseline.sh), so that build must exist, be
// of this scheme, and be what the simulator runs: the running app's LC_UUIDs, which its loader
// reports at start, must include the build's executable and debug dylib.
func (s *Server) bootstrapReason(st *targetLaunch, p *project) string {
	a, base := p.ios, baselineDir(p)
	sdk := a.sdk()
	b, err := os.ReadFile(filepath.Join(base, "baseline-"+sdk+".args"))
	if err != nil {
		return "liveswap has not built this app yet"
	}
	var args []string
	if json.Unmarshal(b, &args) != nil || !sameBaselineArgs(p.Dir, args, a) {
		return "liveswap's last build here was of another scheme or project"
	}
	if !isDir(filepath.Join(base, "baseline-"+sdk)) || !isFile(filepath.Join(base, "flags-"+sdk+".txt")) {
		return "liveswap's last build of this app did not finish"
	}
	built, err := builtUUIDs(p)
	if err != nil {
		return "liveswap's build of this app is gone from .build/liveswap"
	}
	s.mu.Lock()
	trusted := st.uuidTrust != "" && st.uuidTrust == st.id
	have := slices.Clone(st.uuids)
	s.mu.Unlock()
	if trusted {
		return ""
	}
	if len(have) == 0 {
		return "the running app has not said which build it is (its liveswap loader reports that when the app starts)"
	}
	for _, u := range built {
		if !slices.Contains(have, u) {
			return "the app on the " + sdkWhere(sdk) + " is not liveswap's build of it (it was installed from Xcode or another build)"
		}
	}
	return ""
}

// sameBaselineArgs says whether baseline.sh arguments build a's container and scheme. A relative
// container is relative to the project, where baseline.sh runs xcodebuild.
func sameBaselineArgs(dir string, args []string, a *iosApp) bool {
	var container, scheme string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-project", "-workspace":
			container = args[i+1]
			if !filepath.IsAbs(container) {
				container = filepath.Join(dir, container)
			}
		case "-scheme":
			scheme = args[i+1]
		}
	}
	return filepath.Clean(container) == filepath.Clean(a.Container) && scheme == a.Scheme
}

// writeBaselineArgs points the builder's rebuild (LIVESWAP_REBUILD=1, which reruns baseline.sh with
// these arguments) at a's container and scheme, unless the saved ones already build them. A phone
// build is signed for team, the team that signed the app loupe launched: an unsigned app doesn't install.
func writeBaselineArgs(p *project, team string) error {
	f := filepath.Join(baselineDir(p), "baseline-"+p.ios.sdk()+".args")
	var sign []string
	if p.ios.sdk() == "iphoneos" && team != "" {
		sign = []string{"DEVELOPMENT_TEAM=" + team, "CODE_SIGN_STYLE=Automatic", "CODE_SIGNING_ALLOWED=YES", "CODE_SIGN_IDENTITY=Apple Development"}
	}
	var args []string
	if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &args) == nil && sameBaselineArgs(p.Dir, args, p.ios) &&
		(sign == nil || slices.Contains(args, sign[0])) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		return err
	}
	b, _ := json.Marshal(append(append(containerArgs(p.ios.Container), "-scheme", p.ios.Scheme), sign...))
	return os.WriteFile(f, append(b, '\n'), 0o644)
}

// builtApp is liveswap's own build of p's app, which baseline.sh puts under .build/liveswap.
func builtApp(p *project) string {
	sdk := p.ios.sdk()
	return filepath.Join(baselineDir(p), "dd-"+sdk, "Build", "Products", "Debug-"+sdk, p.ios.Product)
}

// builtUUIDs are the LC_UUIDs of liveswap's build of p: the executable and, when Xcode split the
// Debug build (ENABLE_DEBUG_DYLIB), <exe>.debug.dylib, which holds the app's code.
func builtUUIDs(p *project) ([]string, error) {
	app := builtApp(p)
	u, err := machoUUID(filepath.Join(app, p.ios.Exe))
	if err != nil {
		return nil, err
	}
	out := []string{u}
	if dy := filepath.Join(app, p.ios.Exe+".debug.dylib"); isFile(dy) {
		u, err := machoUUID(dy)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

// trustLaunch takes st's current launch's app as liveswap's build though its UUIDs don't match, so
// a bootstrap that succeeded doesn't repeat on every apply.
func (s *Server) trustLaunch(st *targetLaunch) {
	s.mu.Lock()
	st.uuidTrust = st.id
	s.mu.Unlock()
}

// machoUUID is the LC_UUID of the Mach-O at path, as UUID.uuidString prints it; of the slice for
// this Mac's architecture in a universal file. It reads the header and load commands only.
func machoUUID(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var hdr [32]byte
	if _, err := io.ReadFull(f, hdr[:8]); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	off := int64(0)
	if binary.BigEndian.Uint32(hdr[:4]) == 0xcafebabe { // FAT_MAGIC
		want := uint32(0x0100000c) // CPU_TYPE_ARM64
		if runtime.GOARCH == "amd64" {
			want = 0x01000007 // CPU_TYPE_X86_64
		}
		n, found := binary.BigEndian.Uint32(hdr[4:8]), false
		for i := uint32(0); i < n && i < 32; i++ {
			var a [20]byte
			if _, err := io.ReadFull(f, a[:]); err != nil {
				return "", fmt.Errorf("%s: %w", path, err)
			}
			if binary.BigEndian.Uint32(a[:4]) == want {
				off, found = int64(binary.BigEndian.Uint32(a[8:12])), true
				break
			}
		}
		if !found {
			return "", fmt.Errorf("%s has no %s slice", path, runtime.GOARCH)
		}
	}
	if _, err := f.ReadAt(hdr[:], off); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if binary.LittleEndian.Uint32(hdr[:4]) != 0xfeedfacf { // MH_MAGIC_64
		return "", fmt.Errorf("%s is not a 64-bit Mach-O", path)
	}
	ncmds, size := binary.LittleEndian.Uint32(hdr[16:20]), binary.LittleEndian.Uint32(hdr[20:24])
	if size > 16<<20 {
		return "", fmt.Errorf("%s: load commands too large", path)
	}
	cmds := make([]byte, size)
	if _, err := f.ReadAt(cmds, off+32); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	for i, p := uint32(0), uint32(0); i < ncmds && uint64(p)+8 <= uint64(size); i++ {
		cmd, sz := binary.LittleEndian.Uint32(cmds[p:]), binary.LittleEndian.Uint32(cmds[p+4:])
		if cmd == 0x1b && sz >= 24 && uint64(p)+24 <= uint64(size) { // LC_UUID
			u := cmds[p+8 : p+24]
			return fmt.Sprintf("%X-%X-%X-%X-%X", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16]), nil
		}
		if sz < 8 {
			break
		}
		p += sz
	}
	return "", fmt.Errorf("%s has no LC_UUID", path)
}

// sdkWhere names the device an sdk builds for, for messages.
func sdkWhere(sdk string) string {
	if sdk == "iphoneos" {
		return "iPhone"
	}
	return "simulator"
}
