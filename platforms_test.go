package main

import (
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
)

func TestSDKFollowsThePlatformTable(t *testing.T) {
	if sdkFor("ios-device") != "iphoneos" || sdkFor("revyl-ios") != iosSDK || sdkFor("ios-simulator") != iosSDK {
		t.Fatalf("sdk device %s revyl %s simulator %s", sdkFor("ios-device"), sdkFor("revyl-ios"), sdkFor("ios-simulator"))
	}
}

func TestErrorsNameEveryPlatform(t *testing.T) {
	dir := t.TempDir()
	s, err := NewServer(Config{DataDir: dir, SrcDir: dir, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.a", UDID: "A"})
	msg, extra := s.noLaunch("phone:1", "building the app")
	if _, ok := extra["launchedOn"]; !ok {
		t.Fatalf("noLaunch with another target recorded: %s", msg)
	}
	for _, p := range platforms {
		if !strings.Contains(msg, p.where) {
			t.Errorf("noLaunch omits %q; that sentence is platformList(), from the platforms table in platforms.go\n%s", p.where, msg)
		}
	}

	s.recordLaunch(launchSpecRequest{Target: "other", Platform: "no-such", Package: "com.example.a"})
	req := httptest.NewRequest("POST", "/apply?project="+url.QueryEscape(dir), nil)
	_, rerr := s.useProject(s.targetEntry("other"), req)
	if rerr == nil || rerr.code != "unsupportedPlatform" {
		t.Fatalf("useProject on an unknown platform: %+v", rerr)
	}
	for _, p := range platforms {
		if !strings.Contains(rerr.msg, p.where) {
			t.Errorf("unsupportedPlatform omits %q; that sentence is platformList(), from the platforms table in platforms.go\n%s", p.where, rerr.msg)
		}
	}
}

func TestPlatformCasesMatchTheTable(t *testing.T) {
	ids := map[string]bool{}
	for _, p := range platforms {
		ids[p.id] = true
	}
	spec := funcBody(t, "launchspec.go", "func (s *Server) handleLaunchSpec(")
	decl := funcBody(t, "launchspec.go", "func declines(")
	use := funcBody(t, "project.go", "func (s *Server) useProject(")
	seenSpec := map[string]bool{}
	for _, c := range []struct{ name, body string }{
		{"handleLaunchSpec", spec},
		{"declines", decl},
		{"useProject", use},
	} {
		for _, id := range caseStrings(c.body) {
			if c.name == "handleLaunchSpec" {
				seenSpec[id] = true
			}
			if !ids[id] {
				t.Errorf("%s case %q is not in the platforms table in platforms.go. Add it there. The errors that list where liveswap runs are built from that table.", c.name, id)
			}
		}
	}
	for id := range ids {
		if !seenSpec[id] {
			t.Errorf("platforms lists %q but handleLaunchSpec has no case for it. A launch of that platform is refused as a bad platform.", id)
		}
	}
}

func funcBody(t *testing.T, file, sig string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	i := strings.Index(src, sig)
	if i < 0 {
		t.Fatalf("%s has no %s", file, sig)
	}
	rest := src[i:]
	if n := strings.Index(rest[len(sig):], "\nfunc "); n >= 0 {
		rest = rest[:len(sig)+n]
	}
	return rest
}

var caseLine = regexp.MustCompile(`(?m)^\tcase\s+.+$`)
var caseQuote = regexp.MustCompile(`"([^"]+)"`)

func caseStrings(body string) []string {
	var out []string
	for _, line := range caseLine.FindAllString(body, -1) {
		for _, m := range caseQuote.FindAllStringSubmatch(line, -1) {
			out = append(out, m[1])
		}
	}
	return out
}
