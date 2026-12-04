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
#
# LIVESWAP_EMBED_LOADER=1 builds for a Revyl cloud simulator, which takes no DYLD_INSERT_LIBRARIES:
# the sdk must be iphonesimulator, the build is arm64 only, and the app links liveswap_loader.dylib
# (ios/loader/build.sh iphonesimulator) and carries it in Frameworks/. Still no project changes: the
# link and runpath go on the command line too, for .app targets only. The app's deployment target
# must not pass the Revyl runtime's iOS version, LIVESWAP_MAX_IOS (default 27.0); pass
# IPHONEOS_DEPLOYMENT_TARGET=27.0 among the xcodebuild args if the project's is higher. The .app is
# also zipped to .build/liveswap/<module>.app.zip, for loupe's /api/install on a revyl
# target. It is the build liveswap diffs patches against, so install this one and no other.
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
ldflags='$(inherited) -Xlinker -interposable'
embed=() embedding=
if [ "${LIVESWAP_EMBED_LOADER:-}" = 1 ]; then
  embedding=1
  if [ "$sdk" != iphonesimulator ]; then
    echo "baseline.sh: LIVESWAP_EMBED_LOADER=1 builds for a Revyl simulator; the sdk must be iphonesimulator, got $sdk" >&2
    exit 2
  fi
  # Revyl's simulators are arm64. 17.0: the loader's lowest iOS (it uses Observation).
  arch=(ARCHS=arm64 ONLY_ACTIVE_ARCH=YES)
  loader_dir=$project/.build/liveswap/loader-$sdk
  "$here/../loader/build.sh" iphonesimulator 17.0 "$loader_dir" > "$loader_dir.log" 2>&1 || {
    cat "$loader_dir.log" >&2; echo "baseline.sh: building the loader failed" >&2; exit 1; }
  loader=$loader_dir/liveswap_loader.dylib
  # Linked by the app target only (WRAPPER_EXTENSION app): LIVESWAP_LINK_appex and the rest are
  # unset. -needed_library keeps the load command though the app calls nothing in it.
  ldflags+=' $(LIVESWAP_LINK_$(WRAPPER_EXTENSION))'
  embed=("LIVESWAP_LINK_app=-Xlinker -needed_library -Xlinker \"$loader\""
    'LD_RUNPATH_SEARCH_PATHS=$(inherited) @executable_path/Frameworks')
fi
cd "$project"
xcodebuild build "$@" -configuration Debug -sdk "$sdk" -destination "$dest" -derivedDataPath "$dd" ${arch[@]+"${arch[@]}"} \
  'OTHER_SWIFT_FLAGS=$(inherited) -Xfrontend -enable-implicit-dynamic -Xfrontend -enable-private-imports' \
  "OTHER_LDFLAGS=$ldflags" ${embed[@]+"${embed[@]}"} > "$log" 2>&1 || {
  tail -20 "$log" >&2; echo "baseline.sh: xcodebuild failed; the log is $log" >&2; exit 1; }
app=$dd/Build/Products/Debug-$sdk/$module.app
if [ -n "$embedding" ]; then
  # The app's own code: the executable and, in a Debug build with ENABLE_DEBUG_DYLIB, the
  # <exe>.debug.dylib that holds it. Its minos must not pass the Revyl runtime's iOS.
  max=${LIVESWAP_MAX_IOS:-27.0}
  exe=$app/$(/usr/libexec/PlistBuddy -c 'Print :CFBundleExecutable' "$app/Info.plist")
  linked=
  for bin in "$exe" "$exe.debug.dylib"; do
    [ -f "$bin" ] || continue
    minos=$(otool -l "$bin" | awk '/LC_BUILD_VERSION/ { b = 1 } b && $1 == "minos" { print $2; exit }')
    if ! python3 -c 'import sys; v = lambda s: [int(x) for x in s.split(".")]; sys.exit(v(sys.argv[1]) > v(sys.argv[2]))' "$minos" "$max"; then
      echo "baseline.sh: $(basename "$bin") needs iOS $minos, past the Revyl simulator's $max (LIVESWAP_MAX_IOS);" \
        "pass IPHONEOS_DEPLOYMENT_TARGET=$max among the xcodebuild args" >&2
      exit 1
    fi
    if otool -L "$bin" | grep -q '@rpath/liveswap_loader.dylib'; then linked=1; fi
  done
  if [ -z "$linked" ]; then
    echo "baseline.sh: $module.app does not link liveswap_loader.dylib; is $module the app target's product name?" >&2
    exit 1
  fi
  mkdir -p "$app/Frameworks"
  cp -X "$loader" "$app/Frameworks/"
  codesign -f -s - "$app/Frameworks/liveswap_loader.dylib" 2> /dev/null
  # The bundle changed, so its seal is stale: sign it again as Xcode did, ad hoc.
  codesign -f -s - --preserve-metadata=entitlements,identifier,flags "$app" 2> /dev/null
fi
LIVESWAP_PROJECT=$project LIVESWAP_MODULE=$module LIVESWAP_SDK=$sdk "$here/flags.sh" "$log"
# The xcodebuild arguments, so liveswap can run this again when an edit needs the app rebuilt.
python3 -c 'import json, sys; print(json.dumps(sys.argv[1:]))' "$@" > "$project/.build/liveswap/baseline-$sdk.args"
echo "app: $app"
if [ -n "$embedding" ]; then
  zip=$project/.build/liveswap/$module.app.zip
  rm -f "$zip"
  ditto -c -k --norsrc --noextattr --noqtn --keepParent "$app" "$zip"
  echo "zip: $zip"
fi
