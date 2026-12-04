package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func mkfile(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

// androidServer is a Server for resolving Android projects, with a JDK and an SDK in the
// environment so resolution doesn't look on this Mac.
func androidServer(t *testing.T) *Server {
	t.Setenv("JAVA_HOME", t.TempDir())
	t.Setenv("ANDROID_HOME", t.TempDir())
	return &Server{cfg: Config{SrcDir: "/src"}}
}

// gradleProject makes root a Gradle root: settings file and wrapper.
func gradleProject(t *testing.T, root string) {
	mkfile(t, filepath.Join(root, "settings.gradle.kts"), `include(":app")`+"\n")
	mkfile(t, filepath.Join(root, "gradlew"), "#!/bin/sh\n")
}

const appModuleKts = `plugins {
    id("com.android.application")
    kotlin("android")
}
android {
    namespace = "com.example.app"
    defaultConfig {
        applicationId = "com.example.app"
    }
}
`

func TestAndroidFindsTheAppModuleByPluginID(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "compose") // the Gradle root below the project, as in porchlight
	gradleProject(t, root)
	mkfile(t, filepath.Join(root, "build.gradle.kts"), "plugins {\n    id(\"com.android.application\") version \"8.7.0\" apply false\n}\n")
	mkfile(t, filepath.Join(root, "app", "build.gradle.kts"), appModuleKts)
	mkdir(t, filepath.Join(root, "app", "src", "main", "kotlin"))
	// A dependency's sample app with the same id: found, it would make the project ambiguous.
	mkfile(t, filepath.Join(dir, "node_modules", "lib", "app", "build.gradle"),
		"apply plugin: 'com.android.application'\nandroid { defaultConfig { applicationId \"com.example.app\" } }\n")
	mkdir(t, filepath.Join(dir, "node_modules", "lib", "app", "src", "main", "java"))

	p, rerr := androidServer(t).resolveAndroid(dir, "com.example.app")
	if rerr != nil {
		t.Fatal(rerr.answer())
	}
	want := shellJoin("python3", "/src/android/builder/watch.py", "--once", "--module", ":app", "--src", "app/src/main/kotlin", "--project", root)
	if p.Spec.Cmd != want || p.Spec.Dir != root {
		t.Fatalf("spec %+v, want cmd %q in %s", p.Spec, want, root)
	}
	if len(p.Spec.Env) != 0 {
		t.Fatalf("env %v: JAVA_HOME and ANDROID_HOME are already set", p.Spec.Env)
	}
	if p.Detected["module"] != ":app" || p.Detected["applicationId"] != "com.example.app" || p.Detected["gradleRoot"] != root {
		t.Fatalf("detected %v", p.Detected)
	}
}

func TestAndroidFindsTheAppModuleByCatalogAlias(t *testing.T) {
	root := t.TempDir()
	gradleProject(t, root)
	mkfile(t, filepath.Join(root, "gradle", "libs.versions.toml"), `[versions]
agp = "8.7.0"

[libraries]
app-core = { module = "androidx.core:core-ktx", version = "1.13.1" }

[plugins]
android-app = { id = "com.android.application", version.ref = "agp" }
android-lib = { id = "com.android.library", version.ref = "agp" }
`)
	mkfile(t, filepath.Join(root, "build.gradle.kts"), "plugins {\n    alias(libs.plugins.android.app) apply false\n}\n")
	mkfile(t, filepath.Join(root, "mobile", "build.gradle.kts"), "plugins {\n    alias(libs.plugins.android.app)\n}\nandroid { namespace = \"com.example.mobile\" }\n")
	mkdir(t, filepath.Join(root, "mobile", "src", "main", "java"))
	mkfile(t, filepath.Join(root, "core", "build.gradle.kts"), "plugins {\n    alias(libs.plugins.android.lib)\n}\n")
	mkdir(t, filepath.Join(root, "core", "src", "main", "kotlin"))

	p, rerr := androidServer(t).resolveAndroid(root, "com.example.mobile")
	if rerr != nil {
		t.Fatal(rerr.answer())
	}
	if p.android.Module != ":mobile" || p.android.Src != "mobile/src/main/java" {
		t.Fatalf("module %s src %s", p.android.Module, p.android.Src)
	}
}

func TestAndroidSourceRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		dirs []string
		want string // "" expects noAppModule
	}{
		{"kotlin", []string{"kotlin"}, "app/src/main/kotlin"},
		{"java", []string{"java"}, "app/src/main/java"},
		{"both", []string{"kotlin", "java"}, "app/src/main"},
		{"neither", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			gradleProject(t, root)
			mkfile(t, filepath.Join(root, "app", "build.gradle.kts"), appModuleKts)
			for _, d := range tc.dirs {
				mkdir(t, filepath.Join(root, "app", "src", "main", d))
			}
			p, rerr := androidServer(t).resolveAndroid(root, "com.example.app")
			if tc.want == "" {
				if rerr == nil || rerr.code != "noAppModule" || !strings.Contains(rerr.msg, "src/main/kotlin") {
					t.Fatalf("want noAppModule, got %v %v", p, rerr)
				}
				return
			}
			if rerr != nil {
				t.Fatal(rerr.answer())
			}
			if p.android.Src != tc.want {
				t.Fatalf("src %s, want %s", p.android.Src, tc.want)
			}
		})
	}
}

func TestAndroidPicksAmongAppModulesByPackage(t *testing.T) {
	root := t.TempDir()
	gradleProject(t, root)
	mkfile(t, filepath.Join(root, "app", "build.gradle.kts"), appModuleKts)
	mkdir(t, filepath.Join(root, "app", "src", "main", "kotlin"))
	mkfile(t, filepath.Join(root, "wear", "build.gradle"),
		"apply plugin: 'com.android.application'\nandroid {\n    namespace 'com.example.wear'\n    defaultConfig { applicationId \"com.example.wear\" }\n}\n")
	mkdir(t, filepath.Join(root, "wear", "src", "main", "kotlin"))
	s := androidServer(t)

	for pkg, want := range map[string]string{
		"com.example.wear":      ":wear",
		"com.example.app":       ":app",
		"com.example.app.debug": ":app", // a debug applicationIdSuffix
	} {
		p, rerr := s.resolveAndroid(root, pkg)
		if rerr != nil {
			t.Fatalf("%s: %v", pkg, rerr.answer())
		}
		if p.android.Module != want {
			t.Fatalf("%s: module %s, want %s", pkg, p.android.Module, want)
		}
	}

	_, rerr := s.resolveAndroid(root, "com.example.tv")
	if rerr == nil || rerr.status != 409 || rerr.code != "ambiguousProject" {
		t.Fatalf("want 409 ambiguousProject, got %+v", rerr)
	}
	if cs, _ := rerr.extra["candidates"].([]map[string]any); len(cs) != 2 {
		t.Fatalf("candidates %v", rerr.extra["candidates"])
	}
}

func TestAndroidWithoutAnAppModule(t *testing.T) {
	root := t.TempDir()
	gradleProject(t, root)
	mkfile(t, filepath.Join(root, "lib", "build.gradle.kts"), "plugins {\n    id(\"com.android.library\")\n}\n")
	_, rerr := androidServer(t).resolveAndroid(root, "com.example.app")
	if rerr == nil || rerr.status != 422 || rerr.code != "noAppModule" {
		t.Fatalf("want 422 noAppModule, got %+v", rerr)
	}
}

func TestJavaHomeAndSDKOrder(t *testing.T) {
	jdk := t.TempDir()
	mkfile(t, filepath.Join(jdk, "bin", "java"), "")
	old := javaHomeCandidates
	t.Cleanup(func() { javaHomeCandidates = old })
	javaHomeCandidates = func() []string { return []string{"", filepath.Join(t.TempDir(), "missing"), jdk} }

	t.Setenv("JAVA_HOME", "/env/jdk")
	if j, err := findJavaHome(); err != nil || j != "/env/jdk" {
		t.Fatalf("JAVA_HOME set: %q %v", j, err)
	}
	t.Setenv("JAVA_HOME", "")
	if j, err := findJavaHome(); err != nil || j != jdk {
		t.Fatalf("first JDK found: %q %v, want %s", j, err, jdk)
	}

	// Found, not inherited: the builder gets it in its environment.
	root := t.TempDir()
	gradleProject(t, root)
	mkfile(t, filepath.Join(root, "app", "build.gradle.kts"), appModuleKts)
	mkdir(t, filepath.Join(root, "app", "src", "main", "kotlin"))
	t.Setenv("ANDROID_HOME", "/env/sdk")
	p, rerr := (&Server{cfg: Config{SrcDir: "/src"}}).resolveAndroid(root, "com.example.app")
	if rerr != nil {
		t.Fatal(rerr.answer())
	}
	if !slices.Equal(p.Spec.Env, []string{"JAVA_HOME=" + jdk}) {
		t.Fatalf("env %v", p.Spec.Env)
	}

	javaHomeCandidates = func() []string { return nil }
	if _, err := findJavaHome(); err == nil || !strings.Contains(err.Error(), "JAVA_HOME") {
		t.Fatalf("no JDK: %v", err)
	}

	// ANDROID_HOME wins over local.properties.
	sdk := t.TempDir()
	mkfile(t, filepath.Join(root, "local.properties"), "sdk.dir="+sdk+"\n")
	if d, _ := findAndroidSDK(root); d != "/env/sdk" {
		t.Fatalf("ANDROID_HOME set: %q", d)
	}
	t.Setenv("ANDROID_HOME", "")
	t.Setenv("ANDROID_SDK_ROOT", "")
	if d, _ := findAndroidSDK(root); d != sdk {
		t.Fatalf("local.properties: %q, want %s", d, sdk)
	}
}

const xcodebuildScript = `D=%q
echo "$*" >> "$D/xcodebuild.log"
case " $* " in
*" -list "*) cat "$D/list.json" ;;
*" -showBuildSettings "*)
  s=""; prev=""
  for a in "$@"; do [ "$prev" = "-scheme" ] && s="$a"; prev="$a"; done
  [ -f "$D/settings-$s.json" ] || { echo "xcodebuild: error: The project does not contain a scheme named \"$s\"." >&2; exit 65; }
  echo "Build settings from command line:"
  cat "$D/settings-$s.json" ;;
*) exit 64 ;;
esac
`

const xcodegenScript = `D=%q
echo "$*" >> "$D/xcodegen.log"
mkdir -p Porchlight.xcodeproj
echo "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;" > Porchlight.xcodeproj/project.pbxproj
`

// fakeXcode puts a fake xcodebuild first on PATH, and xcodegen with gen. xcodebuild -list answers
// schemes; -showBuildSettings answers settings[scheme], or fails as for a scheme that isn't there.
// It returns the directory whose xcodebuild.log and xcodegen.log hold a line per call.
func fakeXcode(t *testing.T, schemes []string, settings map[string][]map[string]any, gen bool) string {
	t.Helper()
	d := t.TempDir()
	list, _ := json.Marshal(map[string]any{"project": map[string]any{"name": "X", "schemes": schemes}})
	mkfile(t, filepath.Join(d, "list.json"), string(list))
	for s, v := range settings {
		b, _ := json.Marshal(v)
		mkfile(t, filepath.Join(d, "settings-"+s+".json"), string(b))
	}
	bin := filepath.Join(d, "bin")
	writeExec(t, filepath.Join(bin, "xcodebuild"), fmt.Sprintf(xcodebuildScript, d))
	if gen {
		writeExec(t, filepath.Join(bin, "xcodegen"), fmt.Sprintf(xcodegenScript, d))
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	old := xcodegenPath
	t.Cleanup(func() { xcodegenPath = old })
	xcodegenPath = filepath.Join(d, "no-xcodegen") // not the Mac's own
	t.Setenv("LIVESWAP_THUNK", mkfile(t, filepath.Join(d, "liveswap-thunk"), ""))
	return d
}

func logLines(t *testing.T, path string) []string {
	b, _ := os.ReadFile(path)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// target is one entry of xcodebuild -showBuildSettings -json.
func target(name, id, typ string, set map[string]string) map[string]any {
	b := map[string]string{"PRODUCT_BUNDLE_IDENTIFIER": id, "PRODUCT_TYPE": typ, "PRODUCT_MODULE_NAME": name,
		"FULL_PRODUCT_NAME": name + ".app", "EXECUTABLE_NAME": name}
	for k, v := range set {
		b[k] = v
	}
	return map[string]any{"action": "build", "target": name, "buildSettings": b}
}

const appType = "com.apple.product-type.application"

func porchlightSettings(container string) map[string][]map[string]any {
	return map[string][]map[string]any{
		"PorchlightApp": {target("Porchlight", "com.example.porchlight", appType, map[string]string{"PROJECT_FILE_PATH": container})},
		"Widgets": {target("Widgets", "com.example.porchlight.widgets", "com.apple.product-type.app-extension",
			map[string]string{"FULL_PRODUCT_NAME": "Widgets.appex", "WRAPPER_EXTENSION": "appex", "PROJECT_FILE_PATH": container})},
	}
}

func TestIOSPicksTheSchemeThatBuildsTheBundleID(t *testing.T) {
	dir := t.TempDir()
	container := filepath.Join(dir, "ios", "Porchlight.xcodeproj")
	mkfile(t, filepath.Join(container, "project.pbxproj"),
		"PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\nPRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight.widgets;\n")
	// Another project, which doesn't name the app, and build output, which isn't searched.
	mkfile(t, filepath.Join(dir, "tools", "Other.xcodeproj", "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.other;\n")
	mkfile(t, filepath.Join(dir, "build", "Junk.xcodeproj", "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\n")
	fx := fakeXcode(t, []string{"Widgets", "PorchlightApp"}, porchlightSettings(container), false)

	s := &Server{cfg: Config{SrcDir: "/src"}}
	l := launchRecord{Platform: "ios-simulator", Package: "com.example.porchlight"}
	p, rerr := s.resolveIOS(dir, l)
	if rerr != nil {
		t.Fatal(rerr.answer())
	}
	a := p.ios
	if a.Container != container || a.Scheme != "PorchlightApp" || a.Module != "Porchlight" || a.Exe != "Porchlight" || a.Generated {
		t.Fatalf("app %+v", a)
	}
	if want := shellJoin("python3", "/src/ios/builder/watch.py", "--once") + ` "${LIVESWAP_IDENTITY:--}"`; p.Spec.Cmd != want || p.Spec.Dir != dir {
		t.Fatalf("spec %+v", p.Spec)
	}
	for _, e := range []string{"LIVESWAP_PROJECT=" + dir, "LIVESWAP_MODULE=Porchlight", "LIVESWAP_SDK=iphonesimulator",
		"LIVESWAP_THUNK=" + os.Getenv("LIVESWAP_THUNK")} {
		if !slices.Contains(p.Spec.Env, e) {
			t.Fatalf("env %v lacks %s", p.Spec.Env, e)
		}
	}
	calls := logLines(t, filepath.Join(fx, "xcodebuild.log"))
	if len(calls) != 3 || strings.Contains(strings.Join(calls, "\n"), "Other.xcodeproj") || strings.Contains(strings.Join(calls, "\n"), "Junk") {
		t.Fatalf("xcodebuild calls %q: want -list and two -showBuildSettings, on Porchlight.xcodeproj only", calls)
	}
	if _, rerr := s.resolveIOS(dir, l); rerr != nil {
		t.Fatal(rerr.answer())
	}
	if n := len(logLines(t, filepath.Join(fx, "xcodebuild.log"))); n != 3 {
		t.Fatalf("%d xcodebuild calls after a second resolve; the result is cached", n)
	}
}

func TestIOSGeneratesTheProjectFromProjectYML(t *testing.T) {
	dir := t.TempDir()
	yml := mkfile(t, filepath.Join(dir, "swiftui", "project.yml"), "name: Porchlight\noptions:\n  bundleIdPrefix: com.example\n")
	container := filepath.Join(dir, "swiftui", "Porchlight.xcodeproj")
	fx := fakeXcode(t, []string{"Porchlight"}, map[string][]map[string]any{
		"Porchlight": {target("Porchlight", "com.example.porchlight", appType, nil)},
	}, true)

	p, rerr := (&Server{cfg: Config{SrcDir: "/src"}}).resolveIOS(dir, launchRecord{Platform: "ios-simulator", Package: "com.example.porchlight"})
	if rerr != nil {
		t.Fatal(rerr.answer())
	}
	if p.ios.Container != container || p.ios.Scheme != "Porchlight" || !p.ios.Generated || p.Detected["xcodegen"] != true {
		t.Fatalf("app %+v detected %v", p.ios, p.Detected)
	}
	if calls := logLines(t, filepath.Join(fx, "xcodegen.log")); len(calls) != 1 || calls[0] != "generate --spec "+yml {
		t.Fatalf("xcodegen calls %q", calls)
	}
}

func TestIOSProjectYMLWithoutXcodegen(t *testing.T) {
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "project.yml"), "name: Porchlight\n")
	fakeXcode(t, nil, nil, false)
	_, rerr := (&Server{}).resolveIOS(dir, launchRecord{Platform: "ios-simulator", Package: "com.example.porchlight"})
	if rerr == nil || rerr.status != 422 || rerr.code != "noXcodegen" || !strings.Contains(rerr.msg, "brew install xcodegen") {
		t.Fatalf("want 422 noXcodegen, got %+v", rerr)
	}
}

func TestIOSAppNamedOtherThanItsModuleIsRefused(t *testing.T) {
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "App.xcodeproj", "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\n")
	fakeXcode(t, []string{"App"}, map[string][]map[string]any{
		"App": {target("Porchlight", "com.example.porchlight", appType, map[string]string{"FULL_PRODUCT_NAME": "Porch Light.app"})},
	}, false)
	_, rerr := (&Server{}).resolveIOS(dir, launchRecord{Platform: "ios-simulator", Package: "com.example.porchlight"})
	if rerr == nil || rerr.code != "unsupportedProduct" {
		t.Fatalf("want unsupportedProduct, got %+v", rerr)
	}
}

// machO is a minimal 64-bit Mach-O header with a segment command and an LC_UUID.
func machO(cpu uint32, uuid [16]byte) []byte {
	le := binary.LittleEndian
	var cmds bytes.Buffer
	for _, v := range []uint32{0x19, 16, 0, 0} { // LC_SEGMENT_64, cut short
		binary.Write(&cmds, le, v)
	}
	binary.Write(&cmds, le, uint32(0x1b)) // LC_UUID
	binary.Write(&cmds, le, uint32(24))
	cmds.Write(uuid[:])
	var b bytes.Buffer
	for _, v := range []uint32{0xfeedfacf, cpu, 0, 2, 2, uint32(cmds.Len()), 0, 0} {
		binary.Write(&b, le, v)
	}
	b.Write(cmds.Bytes())
	return b.Bytes()
}

const (
	cpuARM64 = 0x0100000c
	cpuX8664 = 0x01000007
)

func uuidString(u [16]byte) string {
	return fmt.Sprintf("%X-%X-%X-%X-%X", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
}

func hostCPU() uint32 {
	if runtime.GOARCH == "amd64" {
		return cpuX8664
	}
	return cpuARM64
}

func TestMachoUUID(t *testing.T) {
	ua := [16]byte{0xde, 0xad, 0xbe, 0xef, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	ux := [16]byte{0x0a, 0x0b, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	d := t.TempDir()

	thin := mkfile(t, filepath.Join(d, "thin"), string(machO(cpuARM64, ua)))
	if u, err := machoUUID(thin); err != nil || u != "DEADBEEF-0102-0304-0506-0708090A0B0C" {
		t.Fatalf("thin: %q %v", u, err)
	}

	arm, x86 := machO(cpuARM64, ua), machO(cpuX8664, ux)
	var hdr bytes.Buffer
	for _, v := range []uint32{0xcafebabe, 2, cpuX8664, 3, 4096, uint32(len(x86)), 12, cpuARM64, 0, 8192, uint32(len(arm)), 14} {
		binary.Write(&hdr, binary.BigEndian, v)
	}
	fat := make([]byte, 8192+len(arm))
	copy(fat, hdr.Bytes())
	copy(fat[4096:], x86)
	copy(fat[8192:], arm)
	want := uuidString(ua)
	if hostCPU() == cpuX8664 {
		want = uuidString(ux)
	}
	if u, err := machoUUID(mkfile(t, filepath.Join(d, "fat"), string(fat))); err != nil || u != want {
		t.Fatalf("fat: %q %v, want %s", u, err, want)
	}

	if _, err := machoUUID(mkfile(t, filepath.Join(d, "text"), "#!/bin/sh\n")); err == nil {
		t.Fatal("a script has no UUID")
	}
}

func TestBootstrapReason(t *testing.T) {
	dir := t.TempDir()
	p := &project{Dir: dir, ios: &iosApp{Container: filepath.Join(dir, "App.xcodeproj"), Scheme: "App", Module: "App", Product: "App.app", Exe: "App"}}
	s := &Server{}
	base := baselineDir(p)
	expect := func(want string) {
		t.Helper()
		got := s.bootstrapReason(s.newest(), p)
		if want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Fatalf("reason %q, want %q", got, want)
		}
	}

	expect("has not built this app")
	mkfile(t, filepath.Join(base, "baseline-iphonesimulator.args"), `["-project","App.xcodeproj","-scheme","Other"]`)
	expect("another scheme or project")
	if err := writeBaselineArgs(p, ""); err != nil {
		t.Fatal(err)
	}
	expect("did not finish")
	mkdir(t, filepath.Join(base, "baseline-iphonesimulator"))
	mkfile(t, filepath.Join(base, "flags-iphonesimulator.txt"), "-Onone\n")
	expect("gone from .build/liveswap")

	exe, dylib := [16]byte{1, 1}, [16]byte{2, 2}
	app := filepath.Join(base, "dd-iphonesimulator", "Build", "Products", "Debug-iphonesimulator", "App.app")
	mkfile(t, filepath.Join(app, "App"), string(machO(hostCPU(), exe)))
	mkfile(t, filepath.Join(app, "App.debug.dylib"), string(machO(hostCPU(), dylib)))
	expect("has not said which build")

	// Xcode's Debug stub can be the same across builds; the debug dylib holds the code.
	st := s.newest()
	st.uuids = []string{uuidString(exe)}
	expect("not liveswap's build")
	st.uuids = []string{uuidString(exe), uuidString(dylib), "OTHER"}
	expect("")

	// A launch taken as liveswap's build stays so until the next launch.
	st.uuids, st.id = []string{"OTHER"}, "L1"
	s.trustLaunch(st)
	expect("")
	st.id = "L2"
	expect("not liveswap's build")
}

// stubWatch plays ios/builder/watch.py: LIVESWAP_REBUILD=1 makes the baseline (the app, from
// $STUB_MACHO), anything else builds a patch, which needs the baseline. calls.log in $STUB_DIR
// gets a line per run.
const stubWatch = `import json, os, shutil, sys
d = os.environ["STUB_DIR"]
def log(s):
    with open(os.path.join(d, "calls.log"), "a") as f:
        f.write(s + "\n")
if os.environ.get("LIVESWAP_PREWARM"):
    log("prewarm")
    print(json.dumps({"toolchainFiles": []}))
    sys.exit(0)
sdk, mod = os.environ["LIVESWAP_SDK"], os.environ["LIVESWAP_MODULE"]
base = os.path.join(os.environ["LIVESWAP_PROJECT"], ".build", "liveswap")
if os.environ.get("LIVESWAP_REBUILD") == "1":
    args = json.load(open(os.path.join(base, "baseline-%s.args" % sdk)))
    log("rebuild " + " ".join(args[2:]))
    app = os.path.join(base, "dd-" + sdk, "Build", "Products", "Debug-" + sdk, mod + ".app")
    os.makedirs(app, exist_ok=True)
    shutil.copy(os.environ["STUB_MACHO"], os.path.join(app, mod))
    os.makedirs(os.path.join(base, "baseline-" + sdk), exist_ok=True)
    open(os.path.join(base, "flags-%s.txt" % sdk), "w").write("-Onone\n")
    z = os.path.join(base, "install-%s.zip" % sdk)
    open(z, "wb").write(b"zip")
    print(json.dumps({"app": app, "install": z, "buildMs": 7, "zipMs": 1}))
    sys.exit(0)
if not os.path.isdir(os.path.join(base, "baseline-" + sdk)):
    print("no baseline", file=sys.stderr)
    sys.exit(1)
log("patch")
print(json.dumps({"seq": 1, "classes": [], "compileMs": 5}))
`

// newProjectRig is a rig without -build-cmd: each /apply names its project.
func newProjectRig(t *testing.T, src string) *rig {
	t.Helper()
	fl := &fakeLoupe{}
	lts := httptest.NewServer(fl)
	t.Cleanup(lts.Close)
	s, err := NewServer(Config{LoupeURL: lts.URL, Token: "tok", SrcDir: src, DataDir: t.TempDir(),
		BuildTimeout: 5 * time.Second, ReportTimeout: 600 * time.Millisecond, PollWindow: time.Second,
		Fallback: true, RelaunchTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &rig{s: s, ts: ts, loupe: fl}
}

func applyTo(t *testing.T, g *rig, query string, hdr http.Header) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", g.ts.URL+"/apply?"+query, nil)
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("body %q: %v", b, err)
	}
	return resp.StatusCode, out
}

func report(g *rig, body string) {
	if resp, err := http.Post(g.ts.URL+"/report", "application/json", strings.NewReader(body)); err == nil {
		resp.Body.Close()
	}
}

func TestApplyNeedsAProject(t *testing.T) {
	g := newProjectRig(t, t.TempDir())
	g.s.recordLaunch(launchSpecRequest{Target: "avd:P", Platform: "android", Package: "com.example.app"})
	code, out := applyTo(t, g, "target=avd:P", nil)
	if code != 400 || out["code"] != "noProject" || !strings.Contains(out["error"].(string), "project=") {
		t.Fatalf("%d %v", code, out)
	}
	code, out = applyTo(t, g, "target=avd:P&project=compose", nil)
	if code != 400 || out["code"] != "badProject" {
		t.Fatalf("relative project: %d %v", code, out)
	}
}

func TestApplyWithoutALaunchSaysToLaunchThroughLoupe(t *testing.T) {
	g := newProjectRig(t, t.TempDir())
	code, out := applyTo(t, g, "target=avd:P&project="+url.QueryEscape(t.TempDir()), nil)
	if code != 409 || out["code"] != "noLaunch" || !strings.Contains(out["error"].(string), `"with":["liveswap"]`) {
		t.Fatalf("%d %v", code, out)
	}
}

// An apply to a phone after a simulator launch once pushed the simulator build onto the phone.
func TestApplyToAnotherTargetThanTheLaunchIsRefused(t *testing.T) {
	g := newProjectRig(t, t.TempDir())
	g.s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.app", UDID: "A"})
	code, out := applyTo(t, g, "target=ios:PHONE&project="+url.QueryEscape(t.TempDir()), nil)
	if code != 409 || out["code"] != "noLaunch" || fmt.Sprint(out["launchedOn"]) != "[sim:A]" || !strings.Contains(out["error"].(string), "ios:PHONE") {
		t.Fatalf("%d %v", code, out)
	}
}

func TestBuildCmdIgnoresTheProject(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	stop := g.app(t, patchOK)
	defer stop()
	waitPolling(t, g)
	code, out := applyTo(t, g, "target=avd:x&project=/no/such/dir", http.Header{"X-Loupe-Cwd": {"/nor/this"}})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	if _, ok := out["project"]; ok {
		t.Fatalf("project %v in flag mode", out["project"])
	}
}

func TestProjectParamBeatsTheCwdHeader(t *testing.T) {
	g := newProjectRig(t, t.TempDir())
	t.Setenv("JAVA_HOME", t.TempDir())
	t.Setenv("ANDROID_HOME", t.TempDir())
	g.s.recordLaunch(launchSpecRequest{Target: "avd:P", Platform: "android", Package: "com.example.app"})
	app := t.TempDir()
	gradleProject(t, app)
	mkfile(t, filepath.Join(app, "app", "build.gradle.kts"), appModuleKts)
	mkdir(t, filepath.Join(app, "app", "src", "main", "kotlin"))
	empty := t.TempDir()
	cwd := http.Header{"X-Loupe-Cwd": {app}}

	code, out := applyTo(t, g, "target=avd:P&project="+url.QueryEscape(empty), cwd)
	if code != 422 || out["code"] != "noAppModule" || out["project"] != empty {
		t.Fatalf("?project= must win: %d %v", code, out)
	}
	// The header alone resolves; with no app polling, the apply stops before building.
	code, out = applyTo(t, g, "target=avd:P", cwd)
	p, _ := out["project"].(map[string]any)
	if code != 409 || out["code"] != "appNotPolling" || p["dir"] != app || p["module"] != ":app" || p["platform"] != "android" {
		t.Fatalf("X-Loupe-Cwd: %d %v", code, out)
	}
}

func TestFirstIOSApplyBootstrapsThenHotSwaps(t *testing.T) {
	src, dir, stub := t.TempDir(), t.TempDir(), t.TempDir()
	mkfile(t, filepath.Join(src, "ios", "builder", "watch.py"), stubWatch)
	container := filepath.Join(dir, "ios", "Porchlight.xcodeproj")
	mkfile(t, filepath.Join(container, "project.pbxproj"), "PRODUCT_BUNDLE_IDENTIFIER = com.example.porchlight;\n")
	fakeXcode(t, []string{"Porchlight"}, map[string][]map[string]any{
		"Porchlight": {target("Porchlight", "com.example.porchlight", appType, nil)},
	}, false)
	built := [16]byte{0xb0, 0x07}
	t.Setenv("STUB_DIR", stub)
	t.Setenv("STUB_MACHO", mkfile(t, filepath.Join(stub, "Porchlight"), string(machO(hostCPU(), built))))

	g := newProjectRig(t, src)
	g.s.relaunch()
	g.s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.porchlight"})
	// The app on the simulator is Xcode's build: its loader reports a UUID liveswap didn't build.
	report(g, `{"event":"baseline","ok":true,"uuids":["00000000-0000-0000-0000-000000000001"]}`)
	// The relaunched app is liveswap's build.
	g.loupe.onLaunch = func(map[string]any) {
		report(g, `{"event":"baseline","ok":true,"uuids":["`+uuidString(built)+`"]}`)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", g.ts.URL+"/next?after=999999999999", nil)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}
	stop := g.app(t, patchOK)
	defer stop()
	waitPolling(t, g)
	q := "target=sim:A&project=" + url.QueryEscape(dir)
	builds := func() []string {
		var out []string
		for _, l := range logLines(t, filepath.Join(stub, "calls.log")) {
			if l != "prewarm" && l != "" {
				out = append(out, l)
			}
		}
		return out
	}

	code, out := applyTo(t, g, q+"&fallback=0", nil)
	if code != 409 || out["code"] != "needsBootstrap" || !strings.Contains(out["reason"].(string), "has not built") {
		t.Fatalf("fallback=0: %d %v", code, out)
	}
	if b := builds(); len(b) != 0 {
		t.Fatalf("builds %q before the bootstrap", b)
	}

	code, out = applyTo(t, g, q, nil)
	if code != 200 || out["fallback"] != "bootstrap" || out["state"] != "reset" || out["note"] == nil || out["warning"] != nil {
		t.Fatalf("bootstrap: %d %v", code, out)
	}
	if p := out["project"].(map[string]any); p["scheme"] != "Porchlight" || p["container"] != container {
		t.Fatalf("project %v", p)
	}
	args, _ := os.ReadFile(filepath.Join(dir, ".build", "liveswap", "baseline-iphonesimulator.args"))
	if want := `["-project","` + container + `","-scheme","Porchlight"]`; strings.TrimSpace(string(args)) != want {
		t.Fatalf("args %s, want %s", args, want)
	}
	g.loupe.mu.Lock()
	installs, launch := len(g.loupe.installs), g.loupe.inputs[len(g.loupe.inputs)-1]
	g.loupe.mu.Unlock()
	if installs != 1 || launch["action"] != "launch" || fmt.Sprint(launch["with"]) != "[liveswap]" {
		t.Fatalf("installs %d, last input %v", installs, launch)
	}

	code, out = applyTo(t, g, q, nil)
	if code != 200 || out["fallback"] != nil {
		t.Fatalf("after the bootstrap: %d %v", code, out)
	}
	if b := builds(); !slices.Equal(b, []string{"rebuild -scheme Porchlight", "patch"}) {
		t.Fatalf("builds %q", b)
	}

	// The app installed from Xcode again: a new launch whose UUIDs aren't liveswap's build.
	g.s.relaunch()
	report(g, `{"event":"baseline","ok":true,"uuids":["00000000-0000-0000-0000-000000000002"]}`)
	code, out = applyTo(t, g, q, nil)
	if code != 200 || out["fallback"] != "bootstrap" || !strings.Contains(out["reason"].(string), "not liveswap's build") {
		t.Fatalf("Xcode build again: %d %v", code, out)
	}
}

func TestProxySecretAuthorizes(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	const secret = "c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3JldA"
	g.s.cfg.ProxySecret = secret
	call := func(method, path, sec, bearer string, setSec bool) int {
		t.Helper()
		var body io.Reader
		if method == "POST" {
			body = strings.NewReader("{}")
		}
		req, _ := http.NewRequest(method, g.ts.URL+path, body)
		if setSec {
			req.Header.Set("X-Loupe-Proxy-Secret", sec)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	// Past the check, each route fails on its own terms: /publish on the empty notice, /shots/ on a
	// missing file, /apply on an app that isn't polling.
	for _, r := range []struct {
		method, path string
		through      int
	}{{"POST", "/publish", 400}, {"GET", "/shots/none.png", 404}, {"POST", "/apply?target=avd:x", 409}} {
		if got := call(r.method, r.path, secret, "", true); got != r.through {
			t.Errorf("%s %s with the secret: %d, want %d", r.method, r.path, got, r.through)
		}
		if got := call(r.method, r.path, "x"+secret, "", true); got != 401 {
			t.Errorf("%s %s with a wrong secret: %d", r.method, r.path, got)
		}
		if got := call(r.method, r.path, "", "", true); got != 401 {
			t.Errorf("%s %s with an empty secret: %d", r.method, r.path, got)
		}
		if got := call(r.method, r.path, "", "tok", false); got != r.through {
			t.Errorf("%s %s with the token: %d, want %d", r.method, r.path, got, r.through)
		}
	}
	// No secret configured: an empty header is no secret either.
	g.s.cfg.ProxySecret = ""
	if got := call("POST", "/publish", "", "", true); got != 401 {
		t.Errorf("empty header, no secret configured: %d", got)
	}
}

func TestDeclinedLaunchKeepsTheLaunchRecord(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	g.s.newLaunch("avd:P")
	id := g.s.currentLaunch()
	g.s.recordLaunch(launchSpecRequest{Target: "avd:P", Platform: "android", Package: "com.example.app"})

	resp, err := http.Post(g.ts.URL+"/launch-spec", "application/json", strings.NewReader(
		`{"target":"sim:61AF58F2-EE45-4E95-9FAB-0CF41CC3525A","platform":"ios-simulator","package":"com.apple.Preferences","udid":"61AF58F2-EE45-4E95-9FAB-0CF41CC3525A"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 204 || len(b) != 0 || resp.Header.Get("X-Liveswap-Declined") == "" {
		t.Fatalf("%d %q %v", resp.StatusCode, b, resp.Header)
	}
	if l, _ := g.s.launchRecorded(); l.Package != "com.example.app" || g.s.currentLaunch() != id {
		t.Fatalf("record %+v, launch %s (want %s)", l, g.s.currentLaunch(), id)
	}
	s2, err := NewServer(Config{DataDir: g.s.cfg.DataDir, SrcDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if l, _ := s2.launchRecorded(); l.Package != "com.example.app" || s2.currentLaunch() != id {
		t.Fatalf("after a restart: record %+v, launch %s", l, s2.currentLaunch())
	}
}

func TestLoaderFlagsSurviveARestartForTheirLaunch(t *testing.T) {
	g := newRig(t, writeBuilder(t, okBuild))
	g.s.newLaunch("sim:A")
	g.s.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.app"})
	report(g, `{"event":"baseline","ok":true,"weakCheck":true,"tokens":true,"uuids":["U1"]}`)

	restart := func() *Server {
		s, err := NewServer(Config{DataDir: g.s.cfg.DataDir, SrcDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s2 := restart()
	if !s2.loaderChecksWeak() || !s2.loaderReadsTokens() || !slices.Equal(s2.newest().uuids, []string{"U1"}) {
		t.Fatalf("after a restart: weakCheck %v tokens %v uuids %v", s2.loaderChecksWeak(), s2.loaderReadsTokens(), s2.newest().uuids)
	}
	// Another launch's process has said nothing yet.
	time.Sleep(time.Millisecond) // launch ids are nanosecond times
	s2.newLaunch("sim:A")
	s2.recordLaunch(launchSpecRequest{Target: "sim:A", Platform: "ios-simulator", Package: "com.example.app"})
	if s3 := restart(); s3.loaderChecksWeak() || s3.loaderReadsTokens() || len(s3.newest().uuids) != 0 {
		t.Fatalf("a new launch kept the last one's flags")
	}
}
