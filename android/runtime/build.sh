#!/bin/bash
# Builds the liveswap runtime the agent loads into an app: javac against android.jar, then d8.
# Java, not Kotlin, so the dex needs nothing from the app's classpath.
#   build.sh [outdir]   -> <outdir>/liveswap_runtime.dex (default ./build)
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
out=${1:-$here/build}
# The newest platform and build-tools in the first of these SDKs that has both.
jar= d8=
for sdk in "${ANDROID_HOME:-}" "${ANDROID_SDK_ROOT:-}" "$HOME/Library/Android/sdk"; do
  [ -n "$sdk" ] || continue
  jar=$(ls -d "$sdk"/platforms/android-*/android.jar 2>/dev/null | sort -V | tail -1 || true)
  d8=$(ls -d "$sdk"/build-tools/*/d8 2>/dev/null | sort -V | tail -1 || true)
  [ -n "$jar" ] && [ -n "$d8" ] && break
  jar= d8=
done
if [ -z "$jar" ]; then
  echo "build.sh: no SDK with platforms/android-*/android.jar and build-tools/*/d8 at ANDROID_HOME (${ANDROID_HOME:-unset}), ANDROID_SDK_ROOT (${ANDROID_SDK_ROOT:-unset}) or $HOME/Library/Android/sdk." >&2
  exit 1
fi
jh=${JAVA_HOME:-$(/usr/libexec/java_home 2>/dev/null || true)}
javac=$jh/bin/javac
[ -x "$javac" ] || javac=$(command -v javac || true)
if [ -z "$javac" ]; then
  echo "build.sh: no javac under JAVA_HOME (${jh:-unset}) or on PATH." >&2
  exit 1
fi
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# -source/-target 8 with android.jar as the boot classpath: the platform's classes, not the JDK's.
"$javac" -source 8 -target 8 -Xlint:-options -bootclasspath "$jar" -d "$tmp/classes" \
  $(find "$here/src" -name '*.java' | sort)
mkdir -p "$out"
# InMemoryDexClassLoader, which the agent loads this with, is API 26.
"$d8" --min-api 26 --lib "$jar" --output "$tmp" $(find "$tmp/classes" -name '*.class' | sort)
mv "$tmp/classes.dex" "$out/liveswap_runtime.dex"
ls -l "$out/liveswap_runtime.dex"
