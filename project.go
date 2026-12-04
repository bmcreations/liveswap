package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// buildSpec is how to run the builder for the app liveswap serves: a shell command, the directory
// it runs in and what it adds to the environment. With -build-cmd it is the flags; without, the
// project an /apply named resolves to one (see useProject).
type buildSpec struct {
	Cmd string
	Dir string
	Env []string
}

// project is a project directory resolved for one app: the builder to run for it and what
// resolution found.
type project struct {
	Dir      string // the directory the /apply named
	Platform string // the launch record's, when it was resolved
	Package  string
	Spec     buildSpec
	Detected map[string]any // what was found, for /apply's answer
	android  *androidApp
	ios      *iosApp
}

// answer is the project as /apply's answer reports it.
func (p *project) answer() map[string]any {
	m := map[string]any{"dir": p.Dir, "platform": p.Platform}
	for k, v := range p.Detected {
		m[k] = v
	}
	return m
}

var errNoSpec = errors.New("liveswap has no project for the app it launched: call /apply with " +
	"?project=<the app's project directory> (loupe ext call sends its working directory as X-Loupe-Cwd), " +
	"or start liveswap with -build-cmd")

// currentSpec is the builder to run now. With -build-cmd that is always the flags. Without, it is
// the project the last /apply resolved, but only while the launch record still names that
// project's app: a launch of another app makes the next /apply resolve again.
func (s *Server) currentSpec() (buildSpec, bool) {
	if s.cfg.BuildCmd != "" {
		return buildSpec{Cmd: s.cfg.BuildCmd, Dir: s.cfg.BuildDir}, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.proj
	if p == nil || p.Platform != s.lastLaunch.Platform || p.Package != s.lastLaunch.Package {
		return buildSpec{}, false
	}
	return p.Spec, true
}

func (s *Server) currentProject() *project {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proj
}

// resolveError is a project that can't be built, as /apply answers it.
type resolveError struct {
	status int
	code   string
	msg    string
	extra  map[string]any
}

func (e *resolveError) answer() map[string]any {
	m := map[string]any{"ok": false, "code": e.code, "error": e.msg}
	for k, v := range e.extra {
		m[k] = v
	}
	return m
}

// projectDir is the project an /apply names: ?project=, then the X-Loupe-Cwd header loupe ext
// call sends with its working directory.
func projectDir(r *http.Request) string {
	if p := r.URL.Query().Get("project"); p != "" {
		return p
	}
	return r.Header.Get("X-Loupe-Cwd")
}

// useProject resolves the /apply's project for the launched app and makes it the one builds run
// for. It is the first thing a project-mode /apply does. A project already resolved for the same
// directory and app is reused.
func (s *Server) useProject(r *http.Request) (*project, *resolveError) {
	dir := projectDir(r)
	if dir == "" {
		return nil, &resolveError{400, "noProject", "name the app's project directory: /apply?project=<absolute path>, " +
			"or call through loupe ext call, which sends its working directory as X-Loupe-Cwd " +
			"(this liveswap runs without -build-cmd, so it builds whatever project the apply names)", nil}
	}
	if !filepath.IsAbs(dir) {
		return nil, &resolveError{400, "badProject", fmt.Sprintf("project %q is not an absolute path; pass the full path to the app's project directory", dir), nil}
	}
	dir = filepath.Clean(dir)
	if !isDir(dir) {
		return nil, &resolveError{400, "badProject", fmt.Sprintf("project %s is not a directory on this Mac; pass the app's project directory", dir), nil}
	}
	l, ok := s.launchRecorded()
	if !ok {
		return nil, &resolveError{409, "noLaunch", fmt.Sprintf("liveswap hasn't seen the app launch, so it doesn't know which app or platform to build: "+
			"launch the app through loupe with liveswap (POST /api/input {\"action\":\"launch\",\"package\":\"<id>\",\"with\":[%q]}), then apply again", s.name()), nil}
	}
	if t := r.URL.Query().Get("target"); t != "" && l.Target != "" && t != l.Target {
		return nil, &resolveError{409, "noLaunch", otherTargetMsg(l, t, s.name()), map[string]any{"launchedOn": l.Target}}
	}
	if p := s.currentProject(); p != nil && p.Dir == dir && p.Platform == l.Platform && p.Package == l.Package {
		return p, nil
	}
	var p *project
	var rerr *resolveError
	switch l.Platform {
	case "android":
		p, rerr = s.resolveAndroid(dir, l.Package)
	case "ios-simulator", "ios-device", "revyl-ios":
		// A Revyl simulator runs a simulator build: sdkFor gives iphonesimulator.
		p, rerr = s.resolveIOS(dir, l)
	default:
		rerr = &resolveError{409, "unsupportedPlatform", fmt.Sprintf("the last launch was on %q; liveswap builds for an iOS simulator, a physical iPhone, a Revyl iOS simulator or Android", l.Platform), nil}
	}
	if rerr != nil {
		if rerr.extra == nil {
			rerr.extra = map[string]any{}
		}
		rerr.extra["project"] = dir
		return nil, rerr
	}
	p.Dir, p.Platform, p.Package = dir, l.Platform, l.Package
	s.setProject(p)
	return p, nil
}

// setProject makes p the project builds run for. What liveswap holds for another project (the
// mapped toolchain, an Android warm compiler) is let go.
func (s *Server) setProject(p *project) {
	s.mu.Lock()
	old := s.proj
	s.proj = p
	s.mu.Unlock()
	if old != nil && !sameBuild(old, p) {
		s.releaseProject(old)
	}
	if p != nil && p.ios != nil && (old == nil || !sameBuild(old, p)) {
		// The builder names its saved plan's toolchain files; a first build hands over its own.
		go s.holdToolchain()
	}
}

func sameBuild(a, b *project) bool {
	return a != nil && b != nil && a.Spec.Cmd == b.Spec.Cmd && a.Spec.Dir == b.Spec.Dir &&
		strings.Join(a.Spec.Env, "\x00") == strings.Join(b.Spec.Env, "\x00")
}

// releaseProject stops what liveswap started for p: the toolchain mapping and, for Android, the
// builder's warm compiler.
func (s *Server) releaseProject(p *project) {
	if s.holder != nil {
		s.holder.hold(nil)
	}
	if p.android != nil {
		stopWarmCompiler(p.android)
	}
}

// launchChanged drops the resolved project when a launch names another app, so its warm compiler
// and toolchain mapping don't outlive it.
func (s *Server) launchChanged(l launchRecord) {
	s.mu.Lock()
	old := s.proj
	if old != nil && (old.Platform != l.Platform || old.Package != l.Package) {
		s.proj = nil
	} else {
		old = nil
	}
	s.mu.Unlock()
	if old != nil {
		s.releaseProject(old)
	}
}

// projectDepth is how many directory levels below the project are searched for the app.
const projectDepth = 4

// walkSkip are directories the search doesn't enter: build output and dependencies.
var walkSkip = map[string]bool{"build": true, ".gradle": true, "node_modules": true, "DerivedData": true,
	".build": true, "Pods": true}

// walkProject calls visit with each directory under root, root included, down to projectDepth
// levels, and the names in it. It skips walkSkip, hidden directories and Xcode's bundles.
func walkProject(root string, visit func(dir string, names []string)) {
	var walk func(d string, depth int)
	walk = func(d string, depth int) {
		ents, err := os.ReadDir(d)
		if err != nil {
			return
		}
		names := make([]string, 0, len(ents))
		for _, e := range ents {
			names = append(names, e.Name())
		}
		visit(d, names)
		if depth == projectDepth {
			return
		}
		for _, e := range ents {
			n := e.Name()
			if !e.IsDir() || walkSkip[n] || strings.HasPrefix(n, ".") {
				continue
			}
			switch filepath.Ext(n) {
			case ".xcodeproj", ".xcworkspace", ".xcassets", ".app", ".framework", ".bundle", ".lproj":
				continue
			}
			walk(filepath.Join(d, n), depth+1)
		}
	}
	walk(root, 0)
}

func isFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:=@%+,-]+$`)

// shellJoin quotes args for sh -c.
func shellJoin(args ...string) string {
	q := make([]string, len(args))
	for i, a := range args {
		if shellSafe.MatchString(a) {
			q[i] = a
		} else {
			q[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(q, " ")
}
