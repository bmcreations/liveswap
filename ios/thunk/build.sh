#!/bin/bash
# Builds liveswap-thunk with Xcode's toolchain and prints the binary's path. A swift.org toolchain on PATH
# (6.2.1 here) crashed compiling swift-syntax's manifest against the macOS 27.2 SDK, so TOOLCHAINS
# is cleared and xcrun picks the default one. Arguments go to both swift build calls, e.g.
# --scratch-path <dir> to build outside this directory.
set -euo pipefail
cd "$(dirname "$0")"
swift=(env -u TOOLCHAINS xcrun --toolchain default swift)
"${swift[@]}" build -c release "$@" >&2
echo "$("${swift[@]}" build -c release "$@" --show-bin-path)/liveswap-thunk"
