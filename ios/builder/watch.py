#!/usr/bin/env python3
# The iOS builder for liveswap. It compiles what liveswap-thunk makes of each edited
# source file, one @_dynamicReplacement per changed body, as a fresh module (Live_<seq>) against
# the app's Debug build. The app needs no liveswap code or settings: baseline.sh builds it with the
# patch flags on the xcodebuild command line, and loupe inserts the loader at launch.
#
#   watch.py --baseline <build log>      snapshot the sources that build compiled (flags.sh runs it)
#   watch.py --once <codesign identity>  build patch LIVESWAP_SEQ into LIVESWAP_PATCHES and print the
#                                        notice JSON as the last stdout line
#
# Environment:
#   LIVESWAP_PROJECT  the app's checkout (default: the working directory). State goes in its
#                     .build/liveswap.
#   LIVESWAP_MODULE   the app target's Swift module name. Required.
#   LIVESWAP_SDK      iphonesimulator or iphoneos (default iphoneos).
#   LIVESWAP_DERIVED  the derived-data folder of the baseline build (default
#                     .build/liveswap/dd-<sdk>, where baseline.sh puts it).
#   LIVESWAP_THUNK    liveswap-thunk's path.
#   LIVESWAP_REBUILD  1: build no patch; run baseline.sh again with the arguments its last run
#                     recorded, zip the .app and print {"app", "install", "buildMs"} as the last
#                     stdout line. liveswap installs the zip through loupe.
# Each patch covers every change since the baseline, so a relaunched app catches up in one patch.
# An edit liveswap-thunk can't swap (a stored property, a signature, a new type), one in a package
# and a deleted file are refused: the build exits 3 and its last stdout line is
# {"refused": [{"file", "line", "reason"}]}, which liveswap answers by rebuilding the app. It does
# so only when every failure is a refusal; any other error exits 1.
import glob, hashlib, json, os, re, shlex, shutil, subprocess, sys, tempfile, time

import patched
import refusal
import toolchain

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.environ.get("LIVESWAP_PROJECT") or os.getcwd())
SDK = os.environ.get("LIVESWAP_SDK") or "iphoneos"
SIM = SDK == "iphonesimulator"
BASE = os.path.join(REPO, ".build/liveswap")
DERIVED = os.path.abspath(os.environ.get("LIVESWAP_DERIVED") or os.path.join(BASE, f"dd-{SDK}"))
PRODUCTS = os.path.join(DERIVED, f"Build/Products/Debug-{SDK}")
OUT = os.path.join(BASE, "out")
SERVE = os.environ.get("LIVESWAP_PATCHES") or os.path.join(BASE, "serve/patches")
FLAGS = os.path.join(BASE, f"flags-{SDK}.txt")
ONCE = "--once" in sys.argv
BASELINE = os.path.join(BASE, f"baseline-{SDK}")
# Each published patch's files as it was built from them, in PATCHED/<seq>/<path>. liveswap-thunk replaces
# a member such a patch replaced again once it's reverted, since the stale replacement stays live
# until then. patched.live says which of them the app may have loaded.
PATCHED = os.path.join(BASE, f"patched-{SDK}")
GEN = os.path.join(BASE, f"gen-{SDK}")
APP_MODULE = os.environ.get("LIVESWAP_MODULE") or ""
if not APP_MODULE:
    sys.exit("watch.py: set LIVESWAP_MODULE to the app target's Swift module name")
argv = [a for a in sys.argv[1:] if a != "--once"]


# Xcode's build products. A patch build reads them and must never write into them: flags that kept
# the app target's -emit-module-path made every patch overwrite the app's .swiftmodule.
XCODE = [os.path.realpath(DERIVED)]
# Flags that write a file beside the dylib, wherever it is.
WRITES = {"-save-temps", "-serialize-diagnostics", "-emit-dependencies", "-emit-module",
          "-experimental-emit-module-separately", "-emit-objc-header", "-emit-const-values",
          "-emit-localized-strings", "-incremental"}
# Flags whose value is a path the build writes to.
WRITES_TO = {"-o", "-output-file-map", "-index-store-path", "-module-cache-path",
             "-clang-scanner-module-cache-path", "-sdk-module-cache-path", "-fmodules-cache-path"}


def check_outputs(argv):
    """Exit before swiftc starts if argv would write a file other than the patch, or into Xcode's dirs."""
    for i, a in enumerate(argv):
        flag, eq, value = a.partition("=")
        if flag in WRITES:
            sys.exit(f"watch.py: {flag} writes beside the patch; regenerate {FLAGS} with flags.sh")
        if flag in WRITES_TO or (flag.startswith("-emit-") and flag.endswith("-path")):
            path = os.path.realpath(value if eq else argv[i + 1])
            if any(path == d or path.startswith(d + os.sep) for d in XCODE):
                sys.exit(f"watch.py: {flag} {path} is inside Xcode's build products; "
                         f"regenerate {FLAGS} with flags.sh")


def ms():
    return int(time.time() * 1000)


def driver_argv(seq, out, sources):
    flags = open(FLAGS).read().split("\n")
    # xcrun names the SDK by its real path; a symlinked one in the flags loads every module map twice.
    flags = [os.path.realpath(f) if f.endswith(".sdk") else f for f in flags if f]
    # On a simulator the patch leaves the app's symbols undefined and dyld binds them by name to
    # <module>.debug.dylib, which the process has already loaded. Not reading that 233 MB dylib takes
    # 80-100 ms off the link. ld warns that dynamic_lookup is deprecated on iOS-simulator. A device
    # patch still links against the dylib. Its one symbol from elsewhere is the token read, which
    # is in the loader that loupe inserts, not in the app: -U leaves only that name to be bound by
    # name when the patch loads.
    app = (["-Xlinker", "-undefined", "-Xlinker", "dynamic_lookup"] if SIM
           else [os.path.join(PRODUCTS, f"{APP_MODULE}.app/{APP_MODULE}.debug.dylib"),
                 *(["-Xlinker", "-U", "-Xlinker", "_liveswap_token_read"] if TOKENS else [])])
    return ["xcrun", "--sdk", SDK, "swiftc", "-emit-library", "-Onone",
            "-module-name", f"Live_{seq}", *flags,
            "-Xlinker", "-install_name", "-Xlinker", f"@rpath/{os.path.basename(out)}",
            *app, *sources, "-o", out]


# The driver's planning is ~400 ms of an ~800 ms build, nearly all of it the explicit-module
# dependency scan. Its answer only changes with the flags, Live.swift's imports and the toolchain.
# So a build saves the jobs the driver plans (swiftc -###) with the module map the scan writes, and
# later builds run those two jobs, swift-frontend then clang, without the driver. A replay that
# fails goes back to the driver, so a stale plan costs one slow build. A plan that fails as soon as
# it is made is kept as an empty one, so builds with that key skip planning and use the driver.
PLAN = os.path.join(BASE, f"plan-{SDK}")
SEQ, OBJ = "@SEQ@", "@OBJ@"
# The files a replay maps (toolchain.toolchain_files), saved with the plan. The extension keeps them
# mapped: after 10-20 s with no build, swift-frontend otherwise maps ~6400 pages of them back in,
# and a 250 ms build takes 750 ms.
TOOLS = os.path.join(PLAN, "toolchain.json")
# A simulator replay links with -ignore_auto_link: the linker then skips the ~60 SDK libraries the
# object asks for (137 ms of a 250 ms build), and the app resolves the patch's symbols from what it
# has loaded (the link uses -undefined dynamic_lookup). A patch that needs a library the app never
# loaded is refused at dlopen; the extension then builds it again with LIVESWAP_AUTOLINK=1, and this
# file keeps auto-link on for the rest of the plan. A weak reference (toolchain.unsafe_weak) would
# bind to NULL instead of failing, so the notice lists them as weak and the app looks each one up
# before dlopen; one it can't find gets the patch rebuilt with LIVESWAP_AUTOLINK=patch, for that
# patch only. Without LIVESWAP_WEAKCHECK=1 (an app whose loader doesn't check), such a patch keeps
# auto-link.
AUTOLINK = os.path.join(PLAN, "autolink")
# Set by compile_patch for the notice: the toolchain files when this build made the plan, whether
# the link skipped auto-link, and the patch's unsafe weak references.
made_tools, autolink, autolink_weak = None, None, []


def plan_key(sources):
    argv = driver_argv(SEQ, os.path.join(OUT, f"live-{SEQ}.dylib"), sources)
    imports = sorted(l.strip() for src in sources for l in open(src) if re.match(r"\s*(@\S+\s+)*import\s", l))
    # xcodebuild rewrote the clang build session file when it rebuilt .build/ds; keying on its
    # mtime has a rebuilt app plan again.
    session = argv[argv.index("-clang-build-session-file") + 1] if "-clang-build-session-file" in argv else None
    stamp = str(os.stat(session).st_mtime_ns) if session and os.path.exists(session) else ""
    parts = [*argv, *imports, stamp,
             os.path.realpath("/var/db/xcode_select_link"), os.environ.get("DEVELOPER_DIR", "")]
    return hashlib.sha256("\0".join(parts).encode()).hexdigest()


def read_plan():
    try:
        plan = json.load(open(os.path.join(PLAN, "jobs.json")))
        return plan if isinstance(plan, dict) else {}
    except (OSError, ValueError):
        return {}


def load_plan(key):
    """The saved jobs for key (empty if they can't be replayed), or None to plan again."""
    plan = read_plan()
    try:
        # A toolchain updated in place keeps its paths; its binaries' mtimes change.
        if plan["key"] == key and not plan.get("cold") and all(
                os.stat(j[0]).st_mtime_ns == m for j, m in zip(plan["jobs"], plan["mtimes"])):
            return plan["jobs"]
    except (OSError, KeyError, TypeError):
        pass
    return None


def no_plan(key, cold=False):
    """Record that this key's builds can't be replayed, and return the empty plan. A cold record
    has the next build plan again, after the driver has filled the module cache."""
    shutil.rmtree(PLAN, ignore_errors=True)
    os.makedirs(PLAN)
    json.dump({"key": key, "jobs": [], "mtimes": [], "cold": cold}, open(os.path.join(PLAN, "jobs.json"), "w"))
    return []


def save_plan(key, argv, seq):
    """Plan with the driver and save its jobs, with seq and the object file as placeholders."""
    old = read_plan()
    retried = old.get("key") == key and old.get("cold")
    shutil.rmtree(PLAN, ignore_errors=True)
    os.makedirs(PLAN)
    # The driver writes its module map into a temporary directory that -### leaves behind.
    tmp = tempfile.mkdtemp(prefix="plan.", dir=BASE)
    try:
        r = subprocess.run([*argv, "-###"], capture_output=True, text=True, env={**os.environ, "TMPDIR": tmp})
        maps = glob.glob(os.path.join(tmp, "*", "*.json"))
        # With a cold module cache the driver also plans a job per missing module, so the first
        # capture that can't be replayed only asks for another one.
        if r.returncode or len(maps) != 1:
            return no_plan(key, cold=not retried)
        shutil.move(maps[0], os.path.join(PLAN, "modules.json"))
        jobs = []
        for line in r.stdout.splitlines():
            job = []
            for a in shlex.split(line):
                a = a.replace(maps[0], os.path.join(PLAN, "modules.json"))
                a = a.replace(f"Live_{seq}", f"Live_{SEQ}").replace(f"live-{seq}", f"live-{SEQ}")
                if a.startswith(tmp) and a.endswith(".o"):
                    a = OBJ
                job.append(a)
            jobs.append(job)
        if len(jobs) != 2 or any(tmp in a for j in jobs for a in j):
            return no_plan(key, cold=not retried)
        for job in jobs:
            check_outputs(job)
        mtimes = [os.stat(j[0]).st_mtime_ns for j in jobs]
        json.dump({"key": key, "jobs": jobs, "mtimes": mtimes}, open(os.path.join(PLAN, "jobs.json"), "w"))
        global made_tools
        made_tools = save_tools(jobs)
        return jobs
    finally:
        shutil.rmtree(tmp, ignore_errors=True)


def save_tools(jobs):
    try:
        files = toolchain.toolchain_files(jobs, json.load(open(os.path.join(PLAN, "modules.json"))))
    except (OSError, ValueError):
        files = []
    json.dump(files, open(TOOLS, "w"))
    return files


def read_tools():
    """The saved plan's toolchain files, for the extension to map before the first build."""
    try:
        return json.load(open(TOOLS))
    except (OSError, ValueError):
        jobs = read_plan().get("jobs")
        return save_tools(jobs) if jobs else []


def link_flags(job, obj):
    global autolink, autolink_weak
    flags, used, weak = toolchain.link_flags(job[0], SIM, AUTOLINK, os.environ.get("LIVESWAP_AUTOLINK", ""), obj,
                                             os.environ.get("LIVESWAP_WEAKCHECK") == "1")
    if used is not None:
        autolink, autolink_weak = used, weak
    return flags


def replay(jobs, seq, obj):
    try:
        for job in jobs:
            r = subprocess.run([job[0], *link_flags(job, obj), *(a.replace(SEQ, str(seq)).replace(OBJ, obj) for a in job[1:])],
                               capture_output=True, text=True)
            if r.returncode:
                return False
        return True
    finally:
        if os.path.exists(obj):
            os.remove(obj)


def compile_patch(seq, out, sources):
    argv = driver_argv(seq, out, sources)
    check_outputs(argv)
    key = plan_key(sources)
    jobs = load_plan(key)
    fresh = jobs is None
    if fresh:
        jobs = save_plan(key, argv, seq)
    if jobs and replay(jobs, seq, os.path.join(OUT, f"live-{seq}.o")):
        return None
    global autolink, autolink_weak
    autolink, autolink_weak = None, []
    r = subprocess.run(argv, capture_output=True, text=True)
    if r.returncode:
        return r.stderr.strip()
    if jobs:
        # The driver built what the replay could not. An older plan may be stale, so the next build
        # plans again; one made for this build failing means replay doesn't work with this key.
        if fresh:
            no_plan(key)
        else:
            shutil.rmtree(PLAN, ignore_errors=True)
    return None


def snapshot(log):
    """Copy every repo source file the build in `log` compiled into BASELINE, with its module.

    Run it right after the build: an edit made in between is missing from the running app but would
    count as baseline here.
    """
    files = {}
    for line in open(log, errors="replace"):
        m = re.search(r"\bswiftc -module-name (\S+) .*?@(\S+\.SwiftFileList)", line)
        if not m:
            continue
        module, lst = m.group(1), m.group(2).replace("\\ ", " ")
        for f in open(lst).read().split("\n"):
            # The list escapes spaces in paths with a backslash.
            if not f.strip():
                continue
            f = os.path.realpath(f.strip().replace("\\ ", " "))
            rel = os.path.relpath(f, REPO)
            if not rel.startswith(("..", ".build/")):
                files[rel] = module
    if APP_MODULE not in files.values():
        sys.exit(f"watch.py: no {APP_MODULE} file list in {log}")
    # A local package's files, so an edit to one is refused rather than missed. An incremental build
    # doesn't recompile up-to-date packages, so their file lists may be absent from the log: take
    # every .swift under each top-level directory with a Package.swift instead.
    for d in sorted(os.listdir(REPO)):
        if not os.path.isfile(os.path.join(REPO, d, "Package.swift")):
            continue
        for root, dirs, names in os.walk(os.path.join(REPO, d)):
            dirs[:] = [x for x in dirs if not x.startswith(".")]
            for n in names:
                if n.endswith(".swift") and n != "Package.swift":
                    files.setdefault(os.path.relpath(os.path.join(root, n), REPO), d)
    tmp = BASELINE + ".tmp"
    shutil.rmtree(tmp, ignore_errors=True)
    for rel in files:
        os.makedirs(os.path.dirname(os.path.join(tmp, "src", rel)), exist_ok=True)
        shutil.copyfile(os.path.join(REPO, rel), os.path.join(tmp, "src", rel))
    json.dump(files, open(os.path.join(tmp, "modules.json"), "w"), indent=0, sort_keys=True)
    shutil.rmtree(BASELINE, ignore_errors=True)
    shutil.rmtree(PATCHED, ignore_errors=True)
    os.replace(tmp, BASELINE)
    print(f"baseline: {len(files)} files, {sum(m == APP_MODULE for m in files.values())} in {APP_MODULE}")


def live_patches():
    applied = os.environ.get("LIVESWAP_APPLIED")
    return patched.live(PATCHED, None if applied is None else int(applied))


def changed_files(live):
    """Files that differ from the baseline, plus files a live patch covered."""
    modules = json.load(open(os.path.join(BASELINE, "modules.json")))
    out = []
    for rel, module in sorted(modules.items()):
        if patched.previous(PATCHED, live, rel):
            out.append((rel, module))
            continue
        cur = os.path.join(REPO, rel)
        try:
            same = open(cur, "rb").read() == open(os.path.join(BASELINE, "src", rel), "rb").read()
        except FileNotFoundError:
            same = False
        if not same:
            out.append((rel, module))
    return out


# Set by thunk_sources for the notice: each type the patch extends, qualified with the app module
# (Sample.Screens.Detail). An extension of another module's type (UIView) comes out as
# Sample.UIView, which names no class, so it refreshes nothing.
patch_types = []
# Also set by thunk_sources: the digest of each type's members that differ from the baseline, keyed
# like patch_types. It depends on the baseline and the current files only, so the auto-link retry
# and the build after a lost report give the same digests. The loader refreshes UIKit objects of a
# type when its digest differs from the one it loaded last, a type that went back to the baseline
# (no digest now) included.
patch_digests = {}
# Also set by thunk_sources, with LIVESWAP_TOKENS=1 (the app's loader has the token read): the
# types whose views the loader can redraw by their bodies alone (liveswap-thunk's Redraw), and
# whether the patch has code outside any type. None leaves them out of the notice, and the loader
# redraws every view.
patch_tokens, patch_untyped = None, False
TOKENS = os.environ.get("LIVESWAP_TOKENS") == "1"


def qualified(types):
    out = []
    for t in types:
        t = t if t.startswith(APP_MODULE + ".") else f"{APP_MODULE}.{t}"
        if t not in out:
            out.append(t)
    return out


# Set by thunk_sources: the edits that need the app rebuilt, as refusal.notice prints them, and the
# build's other errors.
refused, notice_errors = [], []


def thunk_sources():
    """Generate the patch's sources from the changes since the baseline; (sources, error)."""
    global patch_types, patch_digests, patch_tokens, patch_untyped, refused
    patch_types, patch_digests, refused = [], {}, []
    patch_tokens, patch_untyped = None, False
    live = live_patches()
    per_file, per_file_redraw = {}, {}
    thunk = os.environ.get("LIVESWAP_THUNK")
    if not thunk:
        return None, None, "LIVESWAP_THUNK is not set: it names the liveswap-thunk binary"
    shutil.rmtree(GEN, ignore_errors=True)
    os.makedirs(GEN)
    sources, errors, used = [], [], {}
    for rel, module in changed_files(live):
        if not os.path.exists(os.path.join(REPO, rel)):
            refused.append({"file": rel, "reason": "deleted since the baseline build; rebuild the app"})
        elif module != APP_MODULE:
            refused.append({"file": rel, "reason": f"in package {module}; hot-swap covers only "
                            f"{APP_MODULE}'s own files; rebuild the app"})
        else:
            # Read once, so the copy kept for the next patch is the text this one was built from.
            text = open(os.path.join(REPO, rel), "rb").read()
            cur = os.path.join(GEN, ".current")
            open(cur, "wb").write(text)
            argv = [thunk, *(["--tokens"] if TOKENS else []), APP_MODULE, rel, os.path.join(BASELINE, "src", rel), cur]
            argv += patched.previous(PATCHED, live, rel)
            r = subprocess.run(argv, capture_output=True, text=True)
            if r.returncode in (0, 1):
                used[rel] = text
            if r.returncode == 0:
                file_types = []
                for line in r.stdout.split("\n", 3)[:3]:
                    if line.startswith("// liveswap-thunk types: "):
                        file_types = qualified(json.loads(line[len("// liveswap-thunk types: "):]))
                        patch_types = qualified(patch_types + file_types)
                    elif line.startswith("// liveswap-thunk redraw: "):
                        redraw = json.loads(line[len("// liveswap-thunk redraw: "):])
                        per_file_redraw[rel] = (file_types, redraw.get("tokens", []))
                        patch_untyped = patch_untyped or bool(redraw.get("untyped"))
                    elif line.startswith("// liveswap-thunk digests: "):
                        per_file[rel] = {qualified([t])[0]: d
                                         for t, d in json.loads(line[len("// liveswap-thunk digests: "):]).items()}
                # One generated file per source, named after its path so two files called View.swift
                # don't collide.
                src = os.path.join(GEN, rel.replace("/", "_"))
                open(src, "w").write(r.stdout)
                sources.append(src)
            elif r.returncode == 2:
                refused.extend(refusal.from_thunk(r.stderr, rel))
            elif r.returncode != 1:
                errors.append(r.stderr.strip() or f"{rel}: error: liveswap-thunk exited {r.returncode}")
    if errors or refused:
        # An ordinary error alongside a refusal is fixed first: refusal.notice prints nothing then.
        notice_errors.extend(errors)
        return None, None, "\n".join(errors + [refusal.text(r) for r in refused])
    if not sources:
        return None, None, "error: nothing changed since the baseline build"
    patch_digests = patched.merge_digests(per_file)
    if TOKENS:
        patch_tokens = patched.merge_tokens(per_file_redraw)
    return sources, (used, live), None


def build(seq):
    name = f"live-{seq}.dylib"
    out = os.path.join(OUT, name)
    t0 = ms()
    used = None
    sources, used, err = thunk_sources()
    if not err:
        err = compile_patch(seq, out, sources)
    t1 = ms()
    if err:
        print(err, file=sys.stderr if ONCE else sys.stdout, flush=True)
        return None
    subprocess.run(["codesign", "-f", "-s", identity, out], check=True, capture_output=True)
    t2 = ms()
    shutil.copy(out, os.path.join(SERVE, name + ".tmp"))
    os.replace(os.path.join(SERVE, name + ".tmp"), os.path.join(SERVE, name))
    if used is not None:
        files, live = used
        patched.record(PATCHED, seq, files, set(live))
    return name, t1 - t0, t2 - t1


def rebuild():
    """Run baseline.sh again as its last run was called, then zip the .app for loupe's install."""
    args = os.path.join(BASE, f"baseline-{SDK}.args")
    if not os.path.exists(args):
        sys.exit(f"watch.py: no {args}; run baseline.sh once by hand, then liveswap can rerun it")
    t0 = ms()
    r = subprocess.run([os.path.join(HERE, "baseline.sh"), REPO, APP_MODULE, SDK, *json.load(open(args))],
                       capture_output=True, text=True)
    if r.returncode:
        # The snapshot and flags are untouched until xcodebuild succeeds, so the old baseline stays.
        log = os.path.join(BASE, f"build-{SDK}.log")
        errs = refusal.build_errors(open(log, errors="replace").read()) if os.path.exists(log) else []
        sys.exit("\n".join(errs + [r.stderr.strip() or f"watch.py: baseline.sh exited {r.returncode}"]))
    app = next((l[len("app: "):] for l in reversed(r.stdout.splitlines()) if l.startswith("app: ")), "")
    if not os.path.isdir(app):
        sys.exit(f"watch.py: baseline.sh printed no .app; its output:\n{r.stdout.strip()}")
    t1 = ms()
    zipped = os.path.join(BASE, f"install-{SDK}.zip")
    subprocess.run(["ditto", "-c", "-k", "--keepParent", app, zipped + ".tmp"], check=True, capture_output=True)
    os.replace(zipped + ".tmp", zipped)
    return {"app": app, "install": zipped, "buildMs": t1 - t0, "zipMs": ms() - t1}


if "--baseline" in argv:
    snapshot(argv[argv.index("--baseline") + 1])
    sys.exit(0)
if not ONCE or not argv:
    sys.exit("usage: watch.py --baseline <build log> | watch.py --once <codesign identity>")
# LIVESWAP_PREWARM=toolchain: run by the extension when it starts, so the first build after a long
# idle finds the toolchain mapped. Builds nothing.
if os.environ.get("LIVESWAP_PREWARM") == "toolchain":
    print(json.dumps({"toolchainFiles": read_tools()}), flush=True)
    sys.exit(0)
if os.environ.get("LIVESWAP_REBUILD") == "1":
    print(json.dumps(rebuild()), flush=True)
    sys.exit(0)
if not os.path.isdir(BASELINE):
    sys.exit(f"watch.py: no baseline in {BASELINE}; run baseline.sh first")
identity = argv[0]
os.makedirs(OUT, exist_ok=True)
os.makedirs(SERVE, exist_ok=True)
seq = int(os.environ["LIVESWAP_SEQ"])
# LIVESWAP_LAUNCH changes each time loupe launches the app with the extension. The new process has
# no replacements loaded, so the last patch's sources no longer describe what is live.
launch = os.environ.get("LIVESWAP_LAUNCH")
marker = os.path.join(BASE, f"launch-{SDK}")
if launch and (open(marker).read() if os.path.exists(marker) else "") != launch:
    shutil.rmtree(PATCHED, ignore_errors=True)
    open(marker, "w").write(launch)
srcs = [os.path.join(REPO, r) for r, _ in changed_files(live_patches())]
saved = max((os.stat(f).st_mtime_ns for f in srcs if os.path.exists(f)), default=time.time_ns()) // 1_000_000
built = build(seq)
if not built:
    line = refusal.notice(notice_errors, refused)
    if line:
        print(line, flush=True)
        sys.exit(refusal.EXIT)
    sys.exit(1)
name, compile_ms, sign_ms = built
notice = {"name": name, "savedAt": saved, "compileMs": compile_ms, "signMs": sign_ms}
if autolink is not None:
    notice["autolink"] = autolink
# weak is every name the app must find before it loads the patch, so it is never cut short.
if autolink is False and autolink_weak:
    notice["weak"] = autolink_weak
elif autolink_weak:
    notice["autolinkWeak"] = autolink_weak[:5]
if made_tools is not None:
    notice["toolchainFiles"] = made_tools
notice["types"] = patch_types
notice["digests"] = patch_digests
if patch_tokens is not None:
    notice["tokens"] = patch_tokens
    notice["untyped"] = patch_untyped
print(json.dumps(notice), flush=True)
