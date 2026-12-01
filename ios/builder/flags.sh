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
' > "$out"
wc -l "$out"
LIVESWAP_PROJECT=$PWD LIVESWAP_SDK=$sdk python3 "$here/watch.py" --baseline "$log"
