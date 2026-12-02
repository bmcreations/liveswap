package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// androidApp is an Android application module found under a project directory.
type androidApp struct {
	Root      string // the Gradle root: holds settings.gradle(.kts) and gradlew
	ModuleDir string
	Module    string // Gradle path, such as ":app"
	Src       string // the module's sources, relative to Root
	AppID     string // applicationId, plus a debug applicationIdSuffix when it has one
	Namespace string
	err       string // why it can't be built (no gradlew, no sources); reported only if it's the one
}

const androidAppPlugin = "com.android.application"

var (
	appPluginRe = regexp.MustCompile(`["']` + regexp.QuoteMeta(androidAppPlugin) + `["']`)
	aliasRe     = regexp.MustCompile(`\balias\s*\(?\s*libs\.plugins\.([A-Za-z0-9_.-]+)`)
	appIDRe     = regexp.MustCompile(`\bapplicationId\s*=?\s*\(?\s*["']([A-Za-z0-9_.]+)["']`)
	appSuffixRe = regexp.MustCompile(`\bapplicationIdSuffix\s*=?\s*\(?\s*["']([A-Za-z0-9_.]+)["']`)
	namespaceRe = regexp.MustCompile(`\bnamespace\s*=?\s*\(?\s*["']([A-Za-z0-9_.]+)["']`)
	tomlEntryRe = regexp.MustCompile(`^\s*([A-Za-z0-9_.-]+)\s*=\s*(.+)$`)
	tomlIDRe    = regexp.MustCompile(`\bid\s*=\s*["']([^"']+)["']`)
)

// findAndroidApps lists the application modules under dir: build files that apply
// com.android.application by id, by `apply plugin:`, or through a libs.plugins alias that the
// Gradle root's version catalog resolves to it.
func findAndroidApps(dir string) []androidApp {
	var apps []androidApp
	walkProject(dir, func(d string, names []string) {
		for _, n := range names {
			if n != "build.gradle" && n != "build.gradle.kts" {
				continue
			}
			text, err := os.ReadFile(filepath.Join(d, n))
			if err != nil {
				continue
			}
			root := gradleRoot(d)
			if !appliesAppPlugin(string(text), catalogAppAliases(root)) {
				continue
			}
			apps = append(apps, androidModule(root, d, string(text)))
		}
	})
	return apps
}

// appliesAppPlugin reports whether a build file applies the application plugin. A line that only
// declares it (`apply false`, as a root build file does) doesn't count.
func appliesAppPlugin(text string, aliases map[string]bool) bool {
	for _, line := range strings.Split(text, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		if strings.Contains(line, "apply false") || strings.Contains(line, "apply(false)") {
			continue
		}
		if appPluginRe.MatchString(line) {
			return true
		}
		if m := aliasRe.FindStringSubmatch(line); m != nil {
			a := catalogKey(m[1])
			if aliases[a] || a == "android.application" {
				return true
			}
		}
	}
	return false
}

// catalogKey is a version catalog alias as its accessor reads: -, _ and . all separate parts.
func catalogKey(s string) string {
	return strings.NewReplacer("-", ".", "_", ".").Replace(s)
}

// catalogAppAliases reads gradle/libs.versions.toml under root and returns the [plugins] aliases
// whose id is com.android.application, as accessors (android.application).
func catalogAppAliases(root string) map[string]bool {
	out := map[string]bool{}
	f, err := os.Open(filepath.Join(root, "gradle", "libs.versions.toml"))
	if err != nil {
		return out
	}
	defer f.Close()
	in := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "[") {
			in = line == "[plugins]"
			continue
		}
		m := tomlEntryRe.FindStringSubmatch(line)
		if !in || m == nil {
			continue
		}
		v := strings.TrimSpace(m[2])
		id := ""
		if im := tomlIDRe.FindStringSubmatch(v); im != nil {
			id = im[1]
		} else if strings.HasPrefix(v, `"`) || strings.HasPrefix(v, "'") {
			// "id:version"
			id = strings.Trim(v, `"'`)
			if i := strings.Index(id, ":"); i >= 0 {
				id = id[:i]
			}
		}
		if id == androidAppPlugin {
			out[catalogKey(m[1])] = true
		}
	}
	return out
}

// gradleRoot is the nearest directory at or above d with a settings file, or d when none has one.
func gradleRoot(d string) string {
	for p := d; ; p = filepath.Dir(p) {
		for _, n := range []string{"settings.gradle.kts", "settings.gradle"} {
			if isFile(filepath.Join(p, n)) {
				return p
			}
		}
		if filepath.Dir(p) == p {
			return d
		}
	}
}

func androidModule(root, dir, text string) androidApp {
	a := androidApp{Root: root, ModuleDir: dir}
	if m := appIDRe.FindStringSubmatch(text); m != nil {
		a.AppID = m[1]
		if s := appSuffixRe.FindStringSubmatch(text); s != nil {
			a.AppID += s[1]
		}
	}
	if m := namespaceRe.FindStringSubmatch(text); m != nil {
		a.Namespace = m[1]
	}
	rel, _ := filepath.Rel(root, dir)
	if rel == "." || strings.HasPrefix(rel, "..") {
		a.err = fmt.Sprintf("the app module %s is its Gradle root; liveswap builds an app that is a subproject (such as :app)", dir)
		return a
	}
	a.Module = ":" + strings.ReplaceAll(filepath.ToSlash(rel), "/", ":")
	kt, java := filepath.Join(rel, "src/main/kotlin"), filepath.Join(rel, "src/main/java")
	switch hasK, hasJ := isDir(filepath.Join(root, kt)), isDir(filepath.Join(root, java)); {
	case hasK && hasJ:
		// The builder takes one source root and reads the .kt and .java files under it.
		a.Src = filepath.Join(rel, "src/main")
	case hasK:
		a.Src = kt
	case hasJ:
		a.Src = java
	default:
		a.err = fmt.Sprintf("%s has neither src/main/kotlin nor src/main/java", dir)
	}
	if !isFile(filepath.Join(root, "gradlew")) {
		a.err = fmt.Sprintf("%s has no gradlew; liveswap builds with the Gradle wrapper, so add one there (gradle wrapper)", root)
	}
	return a
}

// pickAndroidApp chooses the module that builds pkg: the only one, or the one whose applicationId
// or namespace is pkg, or failing that the one pkg extends with a suffix (.debug).
func pickAndroidApp(apps []androidApp, pkg string) (androidApp, *resolveError) {
	if len(apps) == 0 {
		return androidApp{}, nil
	}
	if len(apps) == 1 {
		return apps[0], nil
	}
	var exact, prefix []androidApp
	for _, a := range apps {
		switch {
		case pkg != "" && (a.AppID == pkg || a.Namespace == pkg):
			exact = append(exact, a)
		case pkg != "" && a.AppID != "" && strings.HasPrefix(pkg, a.AppID+"."):
			prefix = append(prefix, a)
		}
	}
	for _, l := range [][]androidApp{exact, prefix} {
		if len(l) == 1 {
			return l[0], nil
		}
	}
	cands := []map[string]any{}
	for _, a := range apps {
		c := map[string]any{"dir": a.ModuleDir, "module": a.Module}
		if a.AppID != "" {
			c["applicationId"] = a.AppID
		}
		if a.Namespace != "" {
			c["namespace"] = a.Namespace
		}
		cands = append(cands, c)
	}
	return androidApp{}, &resolveError{409, "ambiguousProject",
		fmt.Sprintf("%d Android app modules under the project and none, or more than one, has applicationId or namespace %s; "+
			"pass the module's own directory as project", len(apps), pkg),
		map[string]any{"candidates": cands}}
}

// resolveAndroid finds the app module under dir for the launched package and the builder command.
func (s *Server) resolveAndroid(dir, pkg string) (*project, *resolveError) {
	apps := findAndroidApps(dir)
	if len(apps) == 0 {
		return nil, &resolveError{422, "noAppModule", fmt.Sprintf("no Android app module under %s: no build.gradle(.kts) "+
			"in the %d levels below it applies %s; pass the directory that holds the app's Gradle project", dir, projectDepth, androidAppPlugin), nil}
	}
	a, rerr := pickAndroidApp(apps, pkg)
	if rerr != nil {
		return nil, rerr
	}
	if a.err != "" {
		return nil, &resolveError{422, "noAppModule", a.err, nil}
	}
	var env []string
	java, err := findJavaHome()
	if err != nil {
		return nil, &resolveError{422, "noJdk", err.Error(), nil}
	}
	if os.Getenv("JAVA_HOME") == "" {
		env = append(env, "JAVA_HOME="+java)
	}
	sdk, err := findAndroidSDK(a.Root)
	if err != nil {
		return nil, &resolveError{422, "noAndroidSdk", err.Error(), nil}
	}
	if os.Getenv("ANDROID_HOME") == "" {
		env = append(env, "ANDROID_HOME="+sdk)
	}
	watch := filepath.Join(s.srcDir(), "android", "builder", "watch.py")
	p := &project{
		Platform: "android",
		Spec: buildSpec{
			Cmd: shellJoin("python3", watch, "--once", "--module", a.Module, "--src", a.Src, "--project", a.Root),
			Dir: a.Root,
			Env: env,
		},
		Detected: map[string]any{"gradleRoot": a.Root, "module": a.Module, "src": a.Src, "javaHome": java, "androidHome": sdk},
		android:  &a,
	}
	if a.AppID != "" {
		p.Detected["applicationId"] = a.AppID
	}
	return p, nil
}

// javaHomeCandidates are where a JDK 21 is looked for after JAVA_HOME. A var for tests.
var javaHomeCandidates = func() []string {
	var c []string
	if out, err := exec.Command("/usr/libexec/java_home", "-v", "21").Output(); err == nil {
		c = append(c, strings.TrimSpace(string(out)))
	}
	prefixes := []string{}
	if out, err := exec.Command("brew", "--prefix").Output(); err == nil {
		prefixes = append(prefixes, strings.TrimSpace(string(out)))
	}
	prefixes = append(prefixes, "/opt/homebrew", "/usr/local")
	for _, p := range prefixes {
		c = append(c, filepath.Join(p, "opt/openjdk@21/libexec/openjdk.jdk/Contents/Home"))
	}
	return append(c, "/Applications/Android Studio.app/Contents/jbr/Contents/Home")
}

// findJavaHome is JAVA_HOME, then a JDK 21 from java_home, Homebrew or Android Studio.
func findJavaHome() (string, error) {
	if j := os.Getenv("JAVA_HOME"); j != "" {
		return j, nil
	}
	for _, c := range javaHomeCandidates() {
		if c != "" && isFile(filepath.Join(c, "bin", "java")) {
			return c, nil
		}
	}
	return "", fmt.Errorf("no JDK found for the Android build: set JAVA_HOME, or install a JDK 21 " +
		"(brew install openjdk@21, or Android Studio's bundled one)")
}

// findAndroidSDK is ANDROID_HOME, then ANDROID_SDK_ROOT, local.properties' sdk.dir, and
// ~/Library/Android/sdk.
func findAndroidSDK(root string) (string, error) {
	for _, k := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if v := os.Getenv(k); v != "" {
			return v, nil
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "local.properties")); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "sdk.dir="); ok && isDir(v) {
				return v, nil
			}
		}
	}
	if h, err := os.UserHomeDir(); err == nil && isDir(filepath.Join(h, "Library/Android/sdk")) {
		return filepath.Join(h, "Library/Android/sdk"), nil
	}
	return "", fmt.Errorf("no Android SDK found: set ANDROID_HOME, or sdk.dir in %s", filepath.Join(root, "local.properties"))
}

// stopWarmCompiler asks the Android builder's warm compiler for a module to quit, over its own
// socket (android/builder/warm.py Paths.sock), so a stale pid file can't name another process.
func stopWarmCompiler(a *androidApp) {
	mod := strings.ReplaceAll(strings.Trim(a.Module, ":"), ":", "_")
	sock := filepath.Join(a.Root, "build", "liveswap", mod+"-warm.sock")
	if len(sock) > 100 {
		h := sha1.Sum([]byte(sock))
		sock = filepath.Join(os.TempDir(), "liveswap-"+hex.EncodeToString(h[:])[:12]+".sock")
	}
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(3 * time.Second))
	c.Write([]byte("quit\n\n"))
	buf := make([]byte, 256)
	for {
		if _, err := c.Read(buf); err != nil {
			return
		}
	}
}
