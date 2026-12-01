package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// jdkInclude is the include directory of the JDK at JAVA_HOME, or of the one
// /usr/libexec/java_home names, or "" when neither has jvmti.h. The agent takes
// jvmti.h from a JDK, as android/agent/build.sh does.
func jdkInclude() string {
	home := os.Getenv("JAVA_HOME")
	if home == "" {
		if out, err := exec.Command("/usr/libexec/java_home").Output(); err == nil {
			home = strings.TrimSpace(string(out))
		}
	}
	if home == "" {
		return ""
	}
	inc := filepath.Join(home, "include")
	if _, err := os.Stat(filepath.Join(inc, "jvmti.h")); err != nil {
		return ""
	}
	return inc
}

// TestAgentOnHost compiles the Android agent for this machine with fake JNI and
// JVMTI tables (android/agent/hosttest/harness.c) and runs every attach path:
// each must return JNI_OK, log what went wrong, and release what it took.
func TestAgentOnHost(t *testing.T) {
	inc := jdkInclude()
	if inc == "" {
		t.Skip("no jvmti.h: set JAVA_HOME to a JDK to test the Android agent")
	}
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no cc on PATH")
	}
	dir := filepath.Join("android", "agent", "hosttest")
	bin := filepath.Join(t.TempDir(), "harness")
	build := exec.Command(cc, "-std=c11", "-D_DEFAULT_SOURCE", "-D_DARWIN_C_SOURCE", "-Wall", "-Wextra", "-Wno-unused-parameter", "-Werror",
		"-I", dir, "-I", inc, "-I", filepath.Join(inc, runtime.GOOS),
		"-o", bin, filepath.Join(dir, "harness.c"))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building the harness: %v\n%s", err, out)
	}
	out, err := exec.Command(bin).CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
}
