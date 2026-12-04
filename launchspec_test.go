package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLaunchSpecRefusesBadInput(t *testing.T) {
	s := &Server{cfg: Config{Addr: "127.0.0.1:1"}, launch: newLaunchBuilds(t.TempDir(), t.TempDir())}
	for _, body := range []string{
		`not json`,
		`{"platform":"ios-simulator","udid":"../../etc"}`,
		`{"platform":"ios-simulator","udid":"00000000-0000-0000-0000-000000000000; rm -rf /"}`,
		`{"platform":"android","abi":"armeabi-v7a"}`,
		`{"platform":"android","abi":"arm64-v8a x86_64"}`,
	} {
		w := httptest.NewRecorder()
		s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d %q, want 400", body, w.Code, w.Body.String())
		}
	}
}

// loupe injects liveswap into every launch by default, so a platform liveswap has no loader for
// must be declined with a 204, which launches the app without it, never refused.
func TestLaunchSpecDeclinesAPlatformWithoutALoader(t *testing.T) {
	s := &Server{cfg: Config{Addr: "127.0.0.1:1"}, launch: newLaunchBuilds(t.TempDir(), t.TempDir())}
	for _, body := range []string{
		`{"target":"ios:PHONE","platform":"ios-device","package":"com.x","udid":"PHONE","team":"TEAM"}`,
		`{"platform":"windows"}`,
	} {
		w := httptest.NewRecorder()
		s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(body)))
		if w.Code != http.StatusNoContent || w.Header().Get("X-Liveswap-Declined") == "" {
			t.Errorf("%s: got %d %q, want 204 with X-Liveswap-Declined", body, w.Code, w.Body.String())
		}
	}
	if _, ok := s.launchRecorded(); ok {
		t.Error("a declined launch was recorded")
	}
}

func TestLaunchSpecReportsAFailedBuild(t *testing.T) {
	// srcDir has no scripts, so the build fails and the reply says why.
	s := &Server{cfg: Config{Addr: "127.0.0.1:1"}, launch: newLaunchBuilds(t.TempDir(), t.TempDir())}
	w := httptest.NewRecorder()
	s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(`{"platform":"android","abi":"arm64-v8a"}`)))
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "build.sh") {
		t.Errorf("got %d %q, want 500 naming build.sh", w.Code, w.Body.String())
	}
}

func TestBuildsSeeTheLaunchID(t *testing.T) {
	s := &Server{cfg: Config{BuildCmd: `printf '{"launch":"%s"}\n' "$LIVESWAP_LAUNCH"`, BuildDir: t.TempDir(), BuildTimeout: 10 * time.Second}}
	launch := func() string {
		r, err := s.runBuild(context.Background(), nil, 1)
		if err != nil {
			t.Fatal(err)
		}
		return r.notice["launch"].(string)
	}
	if got := launch(); got != "" {
		t.Errorf("before any /launch-spec: LIVESWAP_LAUNCH=%q, want unset", got)
	}
	s.newLaunch("")
	first := launch()
	if first == "" || launch() != first {
		t.Errorf("LIVESWAP_LAUNCH changed between builds of one launch: %q", first)
	}
	time.Sleep(time.Millisecond)
	s.newLaunch("")
	if got := launch(); got == first {
		t.Errorf("LIVESWAP_LAUNCH stayed %q across a new launch", got)
	}
}

// The Android agent's options carry the launch's target, which the runtime sends back on /next
// and in reports, unless loupe's check on option values would refuse it and with it the launch.
func TestLaunchSpecPassesTheTargetToTheAgent(t *testing.T) {
	for _, tc := range []struct{ target, want string }{
		{"SM02G4061915766", "SM02G4061915766"},
		{"avd:Pixel_7a_API_36", "avd:Pixel_7a_API_36"},
		{"has space", ""},
		{"", ""},
	} {
		b := newLaunchBuilds(t.TempDir(), t.TempDir())
		so, dex := filepath.Join(t.TempDir(), "libliveswap.so"), filepath.Join(t.TempDir(), "liveswap_runtime.dex")
		for _, p := range []string{so, dex} {
			if err := os.WriteFile(p, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		b.done["agent/arm64-v8a"], b.done["runtime"] = so, dex
		s := &Server{cfg: Config{Addr: "127.0.0.1:1"}, launch: b}
		body := fmt.Sprintf(`{"target":%q,"platform":"android","package":"com.x","abi":"arm64-v8a"}`, tc.target)
		w := httptest.NewRecorder()
		s.handleLaunchSpec(w, httptest.NewRequest("POST", "/launch-spec", strings.NewReader(body)))
		s.waitPrewarm()
		if w.Code != http.StatusOK {
			t.Fatalf("%s: got %d %q", body, w.Code, w.Body.String())
		}
		var got struct {
			Agent struct{ Options map[string]string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Agent.Options["target"] != tc.want {
			t.Errorf("%s: options %v, want target %q", body, got.Agent.Options, tc.want)
		}
		if _, ok := got.Agent.Options["target"]; ok != (tc.want != "") {
			t.Errorf("%s: options %v carry target=%v, want %v", body, got.Agent.Options, ok, tc.want != "")
		}
	}
}
