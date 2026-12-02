#!/bin/bash
# Attaches the liveswap agent to a running debuggable app and starts the runtime in it, so the app
# polls the extension at <server> and POST /apply reaches it. The app needs no liveswap code.
#   attach.sh <package> <server url> [abi]
# local://<name> needs `adb reverse localabstract:<name> tcp:<extension port>` and no INTERNET
# permission in the app; http:// needs INTERNET.
# adb picks the device; set ANDROID_SERIAL when more than one is attached. The ABI defaults to the
# device's ro.product.cpu.abi. Needs JAVA_HOME (jvmti.h, javac), an NDK and an SDK with d8.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
if [ $# -lt 2 ]; then
  echo "usage: attach.sh <package> <server url, e.g. http://10.0.2.2:18492> [abi]" >&2
  exit 2
fi
pkg=$1 server=$2
# Both land inside single quotes in the device shell, and the server inside the agent's
# comma-separated options, so neither may hold a quote, a comma, a space or a ';'.
if ! [[ $pkg =~ ^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$ ]]; then
  echo "attach.sh: \"$pkg\" is not a package name" >&2
  exit 2
fi
if ! [[ $server =~ ^http://[A-Za-z0-9.-]+(:[0-9]+)?/?$ || $server =~ ^local://[a-z][a-z0-9-]{0,31}$ ]]; then
  echo "attach.sh: server must be http://<host>[:port] or local://<name>, got \"$server\"" >&2
  exit 2
fi
abi=${3:-$(adb shell getprop ro.product.cpu.abi | tr -d '\r')}
"$here/agent/build.sh" "$abi" >/dev/null
"$here/runtime/build.sh" >/dev/null
so=$here/agent/build/$abi/libliveswap.so
dex=$here/runtime/build/liveswap_runtime.dex

pid=$(adb shell pidof "$pkg" | tr -d '\r' || true)
if [ -z "$pid" ]; then
  echo "attach.sh: $pkg is not running; launch it, wait for its first screen, then attach" >&2
  exit 1
fi
cache=/data/data/$pkg/code_cache
adb push "$so" "$dex" /data/local/tmp/ >/dev/null
# rm -f first: a cp over the .so the app already loaded rewrites the mapped library, and the
# next attach crashed the app (docs/notes/android-attach.md).
adb shell "run-as $pkg rm -f $cache/libliveswap.so $cache/liveswap_runtime.dex"
adb shell "run-as $pkg cp /data/local/tmp/libliveswap.so /data/local/tmp/liveswap_runtime.dex $cache/"
adb shell "cmd activity attach-agent $pkg '$cache/libliveswap.so=runtime=$cache/liveswap_runtime.dex,server=$server'"
echo "attached to $pkg (pid $pid); adb logcat -s liveswap shows the result"
