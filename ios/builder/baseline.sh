#!/bin/bash
# Builds an app's Debug configuration with the flags liveswap patches need, then recovers its
# compile flags and snapshots its sources (flags.sh). The app's project needs no changes: the
# flags go on the xcodebuild command line.
#   baseline.sh <checkout> <module> <sdk> <xcodebuild args...>
# e.g. baseline.sh /path/to/app Sample iphonesimulator \
#        -project Sample.xcodeproj -scheme Sample
# The build goes to <checkout>/.build/liveswap/dd-<sdk>, the log beside it. The .app is at
# dd-<sdk>/Build/Products/Debug-<sdk>/<module>.app.
#
# The flags reach every target, packages included: -enable-implicit-dynamic makes each body
# replaceable, -enable-private-imports lets a patch reach private members, and -interposable
# keeps calls going through the replacement. docs/notes/ios-loader-and-flags.md has what they cost.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
if [ $# -lt 3 ]; then
  echo "usage: baseline.sh <checkout> <module> <sdk> <xcodebuild args...>" >&2
  exit 2
fi
project=$(cd "$1" && pwd) module=$2 sdk=$3
shift 3
# A simulator runs the Mac's own architecture only. A generic simulator build would compile both,
# and the patch must match the one the app runs.
case $sdk in iphonesimulator) dest='generic/platform=iOS Simulator' arch=(ARCHS="$(uname -m)" ONLY_ACTIVE_ARCH=YES) ;;
  iphoneos) dest='generic/platform=iOS' arch=() ;;
  *) echo "baseline.sh: sdk must be iphonesimulator or iphoneos, got $sdk" >&2; exit 2 ;; esac
dd=$project/.build/liveswap/dd-$sdk
mkdir -p "$project/.build/liveswap"
log=$project/.build/liveswap/build-$sdk.log
cd "$project"
xcodebuild build "$@" -configuration Debug -sdk "$sdk" -destination "$dest" -derivedDataPath "$dd" ${arch[@]+"${arch[@]}"} \
  'OTHER_SWIFT_FLAGS=$(inherited) -Xfrontend -enable-implicit-dynamic -Xfrontend -enable-private-imports' \
  'OTHER_LDFLAGS=$(inherited) -Xlinker -interposable' > "$log" 2>&1 || {
  tail -20 "$log" >&2; echo "baseline.sh: xcodebuild failed; the log is $log" >&2; exit 1; }
LIVESWAP_PROJECT=$project LIVESWAP_MODULE=$module LIVESWAP_SDK=$sdk "$here/flags.sh" "$log"
# The xcodebuild arguments, so liveswap can run this again when an edit needs the app rebuilt.
python3 -c 'import json, sys; print(json.dumps(sys.argv[1:]))' "$@" > "$project/.build/liveswap/baseline-$sdk.args"
echo "app: $dd/Build/Products/Debug-$sdk/$module.app"
