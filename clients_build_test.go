package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// writeExec writes an executable shell script at path, making its directories.
func writeExec(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeNDK makes <sdk>/ndk/<version> with a clang that records its arguments in
// $CALLS and creates its -o file, which is all android/agent/build.sh needs.
func fakeNDK(t *testing.T, sdk, version string) {
	t.Helper()
	writeExec(t, filepath.Join(sdk, "ndk", version, "toolchains", "llvm", "prebuilt", "host", "bin", "aarch64-linux-android29-clang"),
		`echo "$0 $*" > "$CALLS"
prev=
for a; do [ "$prev" = -o ] && : > "$a"; prev=$a; done
`)
}

func TestAgentBuildFindsNDK(t *testing.T) {
	script, _ := filepath.Abs(filepath.Join("android", "agent", "build.sh"))
	jdk := t.TempDir()
	if err := os.MkdirAll(filepath.Join(jdk, "include", runtime.GOOS), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jdk, "include", "jvmti.h"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		// androidHome, sdkRoot and home are the NDK versions to make under
		// each place build.sh looks; nil leaves that SDK with no ndk/.
		androidHome, sdkRoot, home []string
		// ndkHome is the NDK version ANDROID_NDK_HOME points at; "" leaves it
		// unset, and "empty" points it at a directory with no NDK.
		ndkHome              string
		unsetHome, unsetRoot bool
		want                 string // where the clang used lives; "" wants the no-NDK error
	}{
		{name: "ANDROID_NDK_HOME first", ndkHome: "26.3.0", androidHome: []string{"27.1.1"}, want: "ndk_home/ndk/26.3.0/"},
		{name: "ANDROID_NDK_HOME without an NDK", ndkHome: "empty", androidHome: []string{"27.1.1"}, want: "android_home/ndk/27.1.1/"},
		{name: "ANDROID_HOME first", androidHome: []string{"27.1.1"}, sdkRoot: []string{"29.0.1"}, want: "android_home/ndk/27.1.1/"},
		{name: "newest version", androidHome: []string{"9.0.0", "27.1.1", "26.3.0"}, want: "android_home/ndk/27.1.1/"},
		{name: "ANDROID_HOME without ndk/", sdkRoot: []string{"29.0.1"}, want: "sdk_root/ndk/29.0.1/"},
		{name: "neither variable has ndk/", home: []string{"28.2.1"}, want: "home/Library/Android/sdk/ndk/28.2.1/"},
		{name: "ANDROID_HOME unset", unsetHome: true, sdkRoot: []string{"29.0.1"}, want: "sdk_root/ndk/29.0.1/"},
		{name: "no NDK anywhere", unsetRoot: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			androidHome := filepath.Join(dir, "android_home")
			sdkRoot := filepath.Join(dir, "sdk_root")
			home := filepath.Join(dir, "home")
			for _, d := range []string{androidHome, sdkRoot, home} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, v := range c.androidHome {
				fakeNDK(t, androidHome, v)
			}
			for _, v := range c.sdkRoot {
				fakeNDK(t, sdkRoot, v)
			}
			for _, v := range c.home {
				fakeNDK(t, filepath.Join(home, "Library", "Android", "sdk"), v)
			}
			calls := filepath.Join(dir, "calls")
			env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "JAVA_HOME=" + jdk, "CALLS=" + calls}
			if !c.unsetHome {
				env = append(env, "ANDROID_HOME="+androidHome)
			}
			if !c.unsetRoot {
				env = append(env, "ANDROID_SDK_ROOT="+sdkRoot)
			}
			switch c.ndkHome {
			case "":
			case "empty":
				env = append(env, "ANDROID_NDK_HOME="+t.TempDir())
			default:
				fakeNDK(t, filepath.Join(dir, "ndk_home"), c.ndkHome)
				env = append(env, "ANDROID_NDK_HOME="+filepath.Join(dir, "ndk_home", "ndk", c.ndkHome))
			}
			cmd := exec.Command("bash", script, "arm64-v8a", filepath.Join(dir, "out"))
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if c.want == "" {
				if err == nil {
					t.Fatalf("build.sh succeeded with no NDK:\n%s", out)
				}
				msg := strings.TrimSpace(string(out))
				if strings.Count(msg, "\n") != 0 || !strings.Contains(msg, "no NDK") || !strings.Contains(msg, androidHome) {
					t.Fatalf("want one line saying no NDK and naming %s, got:\n%s", androidHome, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("build.sh: %v\n%s", err, out)
			}
			got, _ := os.ReadFile(calls)
			if !strings.Contains(string(got), filepath.Join(dir, c.want)) {
				t.Fatalf("want the clang under %s, build.sh ran:\n%s", c.want, got)
			}
		})
	}
}

func TestLoaderBuildReadsSimulatorVersion(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	script, _ := filepath.Abs(filepath.Join("ios", "loader", "build.sh"))
	dir := t.TempDir()
	devices := filepath.Join(dir, "devices.json")
	if err := os.WriteFile(devices, []byte(`{"devices": {
		"com.apple.CoreSimulator.SimRuntime.iOS-27-2-iPhone19-4": [{"udid": "DUO"}],
		"com.apple.CoreSimulator.SimRuntime.iOS-26-2": [{"udid": "OLD"}, {"udid": "OLD2"}],
		"com.apple.CoreSimulator.SimRuntime.watchOS-11-0": [{"udid": "WATCH"}],
		"com.apple.CoreSimulator.SimRuntime.iOS-18-0": []
	}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	// xcrun answers simctl list from devices.json and records every other call,
	// as does codesign.
	writeExec(t, filepath.Join(bin, "xcrun"), `if [ "$1 $2 $3" = "simctl list -j" ]; then cat "$DEVICES"; exit 0; fi
echo "xcrun $*" >> "$CALLS"
`)
	writeExec(t, filepath.Join(bin, "codesign"), `echo "codesign $*" >> "$CALLS"
`)
	arch, _ := exec.Command("uname", "-m").Output()
	cases := []struct{ udid, target string }{
		{"DUO", strings.TrimSpace(string(arch)) + "-apple-ios27.2-simulator"},
		{"OLD2", strings.TrimSpace(string(arch)) + "-apple-ios26.2-simulator"},
		{"NOPE", ""},
		{"WATCH", ""},
	}
	for _, c := range cases {
		t.Run(c.udid, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			cmd := exec.Command("sh", script, c.udid, filepath.Join(t.TempDir(), "out"))
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir, "DEVICES=" + devices, "CALLS=" + calls}
			out, err := cmd.CombinedOutput()
			ran, _ := os.ReadFile(calls)
			if c.target == "" {
				msg := strings.TrimSpace(string(out))
				if err == nil || len(ran) > 0 {
					t.Fatalf("build.sh went on with an unknown UDID (err %v), ran:\n%s\noutput:\n%s", err, ran, out)
				}
				if strings.Count(msg, "\n") != 0 || !strings.Contains(msg, c.udid) {
					t.Fatalf("want one line naming %s, got:\n%s", c.udid, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("build.sh: %v\n%s", err, out)
			}
			if !strings.Contains(string(ran), "-target "+c.target+" ") {
				t.Fatalf("want -target %s, build.sh ran:\n%s", c.target, ran)
			}
		})
	}
}

func TestLoaderBuildForAMinimumSimulatorVersion(t *testing.T) {
	script, _ := filepath.Abs(filepath.Join("ios", "loader", "build.sh"))
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	// Every xcrun and codesign call is recorded; none answers simctl, which this mode must not ask.
	writeExec(t, filepath.Join(bin, "xcrun"), `echo "xcrun $*" >> "$CALLS"
`)
	writeExec(t, filepath.Join(bin, "codesign"), `echo "codesign $*" >> "$CALLS"
`)
	for _, c := range []struct{ ver, target string }{
		{"26.0", "arm64-apple-ios26.0-simulator"},
		{"27.1", "arm64-apple-ios27.1-simulator"},
		{"16.4", ""},
		{"26", ""},
		{"26.0;x", ""},
	} {
		t.Run(c.ver, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			out := filepath.Join(t.TempDir(), "out")
			cmd := exec.Command("sh", script, "iphonesimulator", c.ver, out)
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + dir, "CALLS=" + calls}
			msg, err := cmd.CombinedOutput()
			ran, _ := os.ReadFile(calls)
			if c.target == "" {
				if err == nil || len(ran) > 0 || strings.Count(strings.TrimSpace(string(msg)), "\n") != 0 {
					t.Fatalf("want one line and nothing run for %q (err %v), ran:\n%s\noutput:\n%s", c.ver, err, ran, msg)
				}
				return
			}
			if err != nil {
				t.Fatalf("build.sh: %v\n%s", err, msg)
			}
			if strings.Contains(string(ran), "simctl") || !strings.Contains(string(ran), "-target "+c.target+" ") ||
				!strings.Contains(string(ran), "codesign -f -s - "+filepath.Join(out, "liveswap_loader.dylib")) {
				t.Fatalf("want -target %s, a signature and no simctl, build.sh ran:\n%s", c.target, ran)
			}
		})
	}
}
