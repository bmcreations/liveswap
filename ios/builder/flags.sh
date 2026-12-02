#!/bin/bash
# Recovers the app target's Swift compile flags from an xcodebuild log into
# <project>/.build/liveswap/flags-<sdk>.txt, one per line, for watch.py, then snapshots the
# sources that build compiled. baseline.sh runs it; by hand:
#   LIVESWAP_PROJECT=<checkout> LIVESWAP_MODULE=<module> LIVESWAP_SDK=<sdk> flags.sh <build log>
#
# A patch build must not write into Xcode's build products. Xcode's line names its own outputs
# (the .swiftmodule, -Swift.h, the output file map, .d/.dia files, the incremental priors) and
# -save-temps; a patch built with them overwrote the app's swiftmodule with Live_<seq>.
# So every output and temporaries flag is dropped, and the module caches, which a build writes
# into, move to .build/liveswap/cache. What is left are inputs: defines, search paths, module maps,
# the SDK and target, language mode. Also dropped: the file list, coverage, index, testing and
# batch flags, and -g.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
log=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
: "${LIVESWAP_MODULE:?set LIVESWAP_MODULE to the Swift module name of the app target}"
sdk=${LIVESWAP_SDK:-iphoneos}
cd "${LIVESWAP_PROJECT:-.}"
mkdir -p .build/liveswap
out=.build/liveswap/flags-$sdk.txt
# A build with nothing to recompile logs no swiftc line. Its sources are the ones the last
# baseline compiled, so that baseline's flags and snapshot still hold. The kept patches don't: the
# app this build installs carries none of them, as after watch.py --baseline.
if ! grep -q -- "swiftc -module-name $LIVESWAP_MODULE " "$log"; then
  if [ -s "$out" ] && [ -d ".build/liveswap/baseline-$sdk" ]; then
    rm -rf ".build/liveswap/patched-$sdk"
    echo "flags.sh: the build compiled nothing for $LIVESWAP_MODULE; keeping $out and its snapshot"
    exit 0
  fi
  echo "flags.sh: no swiftc line for module $LIVESWAP_MODULE in $log, and no earlier $out;" \
    "delete .build/liveswap/dd-$sdk and run baseline.sh again" >&2
  exit 1
fi
grep -m1 -- "swiftc -module-name $LIVESWAP_MODULE " "$log" | python3 -c '
import os, shlex, sys
a = shlex.split(sys.stdin.read().replace("\\=", "="))
a = a[a.index("-Onone") + 1:]
cache = os.path.abspath(".build/liveswap/cache")
# Flags that take no value.
skip1 = {
    "-c", "-g", "-enable-batch-mode", "-enable-testing",
    "-profile-coverage-mapping", "-profile-generate",
    "-incremental", "-save-temps", "-serialize-diagnostics",
    "-emit-module", "-experimental-emit-module-separately", "-emit-dependencies",
    "-emit-objc-header", "-emit-const-values", "-emit-localized-strings",
}
# Flags followed by a value.
skip2 = {
    "-module-name", "-output-file-map", "-index-store-path",
    "-emit-module-path", "-emit-objc-header-path", "-emit-localized-strings-path",
    "-dependency-scan-serialize-diagnostics-path", "-const-gather-protocols-list",
}
# Module caches: the explicit module build writes the PCMs it plans into these.
caches = {
    "-module-cache-path": "modules",
    "-clang-scanner-module-cache-path": "scanner",
    "-sdk-module-cache-path": "sdk",
}
out, i = [], 0
while i < len(a):
    x = a[i]
    if x.startswith("@") or x.startswith("-j"): i += 1; continue
    if x in skip1: i += 1; continue
    if x in skip2: i += 2; continue
    if x in caches:
        out += [x, os.path.join(cache, caches[x])]; i += 2; continue
    if x == "-Xfrontend" and a[i + 1] in ("-serialize-debugging-options", "-enable-implicit-dynamic"): i += 2; continue
    if x.startswith("-emit-"):
        sys.exit(f"flags.sh: unhandled output flag {x}; add it to skip1 or skip2")
    out.append(x); i += 1
print("\n".join(out))
' > "$out.tmp"
# Moved into place only once whole: a failed run must not leave an empty file that the no-op
# check above would keep.
mv "$out.tmp" "$out"
wc -l "$out"
LIVESWAP_PROJECT=$PWD LIVESWAP_SDK=$sdk python3 "$here/watch.py" --baseline "$log"
