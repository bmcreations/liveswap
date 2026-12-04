#!/bin/sh
# Builds liveswap_loader.dylib.
#   build.sh <simulator udid> [out dir]: for that simulator's arch and iOS version, signed ad hoc.
#   build.sh iphoneos [out dir]: for any physical iPhone on iOS 17 or later, unsigned. dyld loads
#     only a library signed by the app's own team, so whoever installs it signs it (loupe does).
#   build.sh iphonesimulator <minos> [out dir]: for an arm64 simulator on iOS <minos> or later,
#     signed ad hoc, with no simulator on this Mac. For an app that links the loader, such as one
#     built for a Revyl simulator (ios/builder/baseline.sh with LIVESWAP_EMBED_LOADER=1).
set -eu
udid=${1:?simulator udid, iphoneos, or iphonesimulator <minos>}
here=$(cd "$(dirname "$0")" && pwd)
if [ "$udid" = iphonesimulator ]; then
  ver=${2:?build.sh iphonesimulator <minos> [out dir]: name the lowest iOS version, such as 17.0}
  out=${3:-$here/.build}
else
  out=${2:-$here/.build}
fi
mkdir -p "$out"
if [ "$udid" = iphoneos ]; then
  # 17.0: the loader uses Observation.
  target=arm64-apple-ios17.0
  sdk=$(xcrun --sdk iphoneos --show-sdk-path)
  xcrun --sdk iphoneos clang -c -target "$target" -isysroot "$sdk" "$here/entry.c" -o "$out/entry.o"
  xcrun --sdk iphoneos swiftc -emit-library -Onone -target "$target" -sdk "$sdk" \
    -module-name LiveswapLoader -parse-as-library \
    -Xlinker -install_name -Xlinker @rpath/liveswap_loader.dylib \
    "$here/Liveswap.swift" "$here/Logic.swift" "$out/entry.o" -o "$out/liveswap_loader.dylib"
  echo "$out/liveswap_loader.dylib ($target, unsigned)"
  exit 0
fi
if [ "$udid" = iphonesimulator ]; then
  arch=
  case $ver in
    *[!0-9.]* | .* | *. | *..*) ;;
    1[7-9].* | [2-9][0-9].*) arch=arm64 ;;
  esac
  if [ "${arch:-}" != arm64 ]; then
    echo "build.sh: iphonesimulator needs an iOS version of 17.0 or later, such as 27.0, not \"$ver\"." >&2
    exit 1
  fi
else
# The simulator's iOS version: 27.2 from runtime com.apple.CoreSimulator.SimRuntime.iOS-27-2
# or iOS-27-2-iPhone19-4. sh has no pipefail, so ver is checked, not the pipeline's status.
ver=$(xcrun simctl list -j devices | python3 -c '
import json, re, sys
udid = sys.argv[1]
for rt, devs in json.load(sys.stdin)["devices"].items():
    if any(x["udid"] == udid for x in devs):
        m = re.search(r"SimRuntime\.iOS-(\d+)-(\d+)", rt)
        if m:
            print(m.group(1) + "." + m.group(2))
        break' "$udid" 2>/dev/null || true)
case $ver in
  [0-9]*.[0-9]*) ;;
  *) echo "build.sh: no iOS simulator with UDID $udid in xcrun simctl list devices." >&2; exit 1 ;;
esac
arch=$(uname -m)
fi
sdk=$(xcrun --sdk iphonesimulator --show-sdk-path)
target="$arch-apple-ios$ver-simulator"
xcrun --sdk iphonesimulator clang -c -target "$target" -isysroot "$sdk" "$here/entry.c" -o "$out/entry.o"
xcrun --sdk iphonesimulator swiftc -emit-library -Onone -target "$target" -sdk "$sdk" \
  -module-name LiveswapLoader -parse-as-library \
  -Xlinker -install_name -Xlinker @rpath/liveswap_loader.dylib \
  "$here/Liveswap.swift" "$here/Logic.swift" "$out/entry.o" -o "$out/liveswap_loader.dylib"
codesign -f -s - "$out/liveswap_loader.dylib"
echo "$out/liveswap_loader.dylib ($target)"
