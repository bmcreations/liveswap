#!/bin/bash
# Builds libliveswap.so with the NDK for one ABI (default arm64-v8a).
# jvmti.h comes from the JDK; the NDK does not ship it.
#   build.sh [arm64-v8a|x86_64] [outdir]
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
abi=${1:-arm64-v8a}
out=${2:-$here/build/$abi}
case $abi in arm64-v8a) tgt=aarch64 ;; x86_64) tgt=x86_64 ;; *) echo "unsupported abi $abi" >&2; exit 2 ;; esac
# ANDROID_NDK_HOME when it holds an NDK; else the newest NDK in the first of these SDKs that has
# one. ~/Library/Android/sdk is where Android Studio puts the SDK on macOS.
ndk=
if [ -n "${ANDROID_NDK_HOME:-}" ] && [ -d "$ANDROID_NDK_HOME/toolchains/llvm/prebuilt" ]; then
  ndk=$ANDROID_NDK_HOME
else
  for sdk in "${ANDROID_HOME:-}" "${ANDROID_SDK_ROOT:-}" "$HOME/Library/Android/sdk"; do
    [ -n "$sdk" ] || continue
    ndk=$(ls -d "$sdk"/ndk/*/ 2>/dev/null | sort -V | tail -1 || true)
    [ -n "$ndk" ] && break
  done
fi
if [ -z "$ndk" ]; then
  echo "build.sh: no NDK at ANDROID_NDK_HOME (${ANDROID_NDK_HOME:-unset}) or in <sdk>/ndk/<version> for ANDROID_HOME (${ANDROID_HOME:-unset}), ANDROID_SDK_ROOT (${ANDROID_SDK_ROOT:-unset}) or $HOME/Library/Android/sdk." >&2
  exit 1
fi
ndk=${ndk%/}
jh=${JAVA_HOME:-$(/usr/libexec/java_home 2>/dev/null || true)}
if [ ! -f "$jh/include/jvmti.h" ]; then
  echo "build.sh: no jvmti.h under JAVA_HOME (${jh:-unset, and /usr/libexec/java_home found no JDK})." >&2
  echo "Set JAVA_HOME to a JDK home, e.g. JAVA_HOME=\$(brew --prefix openjdk@21)/libexec/openjdk.jdk/Contents/Home" >&2
  exit 1
fi
bin=$(echo "$ndk"/toolchains/llvm/prebuilt/*/bin)
mkdir -p "$out"
"$bin/${tgt}-linux-android29-clang" -shared -fPIC -O2 -I"$jh/include" -I"$jh/include/darwin" \
  -Wl,-z,max-page-size=16384 -llog -o "$out/libliveswap.so" "$here/liveswap_agent.c"
ls -l "$out/libliveswap.so"
