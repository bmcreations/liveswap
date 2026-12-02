package main

import (
	"context"
	"net/http"
	"net/http/httptest"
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
		r, err := s.runBuild(context.Background(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return r.notice["launch"].(string)
	}
	if got := launch(); got != "" {
		t.Errorf("before any /launch-spec: LIVESWAP_LAUNCH=%q, want unset", got)
	}
	s.newLaunch()
	first := launch()
	if first == "" || launch() != first {
		t.Errorf("LIVESWAP_LAUNCH changed between builds of one launch: %q", first)
	}
	time.Sleep(time.Millisecond)
	s.newLaunch()
	if got := launch(); got == first {
		t.Errorf("LIVESWAP_LAUNCH stayed %q across a new launch", got)
	}
}
