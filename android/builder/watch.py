#!/usr/bin/env python3
"""Watches a module's Kotlin sources; on a save, recompiles the module with Gradle, dexes the
class files that changed (d8) and publishes them to the liveswap server.

usage: watch.py --module :app --src app/src/main [--project DIR] [--apk GLOB]
                [--server http://127.0.0.1:18492] [--once]

Runs from this repo against any Gradle project: --project (default: the working directory, which
is the extension's -build-dir) is the root ./gradlew runs in, and --src and --apk are relative to it.

--once builds one patch and exits, for liveswap: the seq comes from LIVESWAP_SEQ, dex
files go to LIVESWAP_PATCHES, the last stdout line is the notice JSON, and nothing is published. The
baseline hashes and the cumulative class set persist in <project>/build/liveswap/ between calls;
delete that folder after an assembleDebug install to take a new baseline. LIVESWAP_APPLIED, the last
seq the app reported applied, keeps the group keys of later builds in each notice until the app
confirms one of them, so a retry after a lost apply still recomposes what it changed.

An edit to a class initializer (a top-level or companion val) can't be patched: --once exits 3 and
its last stdout line is {"refused": [{"file", "line", "reason"}]}, which liveswap answers by
rebuilding the app. Any other failure (a compile error) exits 1. With LIVESWAP_REBUILD=1, --once
runs <module>:assembleDebug instead and prints {"apk", "install", "buildMs"}.
"""
import argparse, glob, hashlib, json, os, re, shutil, subprocess, sys, time, urllib.request

REPO = os.getcwd()  # set from --project in main()
SDK = os.environ.get("ANDROID_HOME", os.path.expanduser("~/Library/Android/sdk"))
# None without an SDK, so the module imports for watch_test.py; a build without one fails at its first tool.
DEXDUMP = (sorted(glob.glob(f"{SDK}/build-tools/*/dexdump")) or [None])[-1]
D8 = (sorted(glob.glob(f"{SDK}/build-tools/*/d8")) or [None])[-1]
ANDROID_JAR = (sorted(glob.glob(f"{SDK}/platforms/android-*/android.jar")) or [None])[-1]
AAPT2 = (sorted(glob.glob(f"{SDK}/build-tools/*/aapt2")) or [None])[-1]
# D8's target: the APK's minSdkVersion, set in main(); this when it can't be read.
MIN_API = 29
HERE = os.path.dirname(os.path.abspath(__file__))
OUT = None  # set in main()


def class_hashes(root):
    h = {}
    for p in glob.glob(root + "/**/*.class", recursive=True):
        h[os.path.relpath(p, root)] = hashlib.sha1(open(p, "rb").read()).hexdigest()
    return h


def dex_class(path):
    """The class a one-class dex defines. d8 names synthetic lambdas by file ($0) differently from
    their descriptor (Foo$$ExternalSyntheticLambda0), and only the descriptor is what the app has loaded."""
    out = subprocess.run([DEXDUMP, path], capture_output=True, text=True).stdout
    for line in out.splitlines():
        if "Class descriptor" in line:
            return line.split("'")[1][1:-1].replace("/", ".")
    raise RuntimeError("no class descriptor in " + path)


def snapshot(classes, snap, files=None, view=None):
    """Copies class files into snap: all of them (the baseline) or the listed ones (after a patch),
    so the next call can diff each changed class against the code the app runs now. view maps a
    class to the file that holds it now (the warm overlay or the classes dir)."""
    for c in files if files is not None else [os.path.relpath(p, classes) for p in glob.glob(classes + "/**/*.class", recursive=True)]:
        src, dst = (view(c) if view else os.path.join(classes, c)), os.path.join(snap, c)
        os.makedirs(os.path.dirname(dst), exist_ok=True)
        if os.path.exists(src):
            shutil.copy2(src, dst)
        elif os.path.exists(dst):
            os.remove(dst)


def newest_mtime(src):
    m = 0.0
    for dp, _, fs in os.walk(src):
        for f in fs:
            if f.endswith(".kt"):
                m = max(m, os.stat(os.path.join(dp, f)).st_mtime)
    return m


def post(server, path, obj):
    req = urllib.request.Request(server + path, json.dumps(obj).encode(), {"Content-Type": "application/json"})
    urllib.request.urlopen(req, timeout=10).read()


dex_failures = []


def dex_changed(changed, classes, seq, view=None):
    """Dexes each changed class file into OUT, one dex per class, and returns [{name, file}]."""
    specs = []
    for c in changed:
        dexdir = os.path.join(OUT, f"tmp-{seq}-{len(specs)}")
        os.makedirs(dexdir, exist_ok=True)
        # Desugared (lambdas become synthetic classes, as in the installed dex) and one dex per
        # class: ART's RedefineClasses takes exactly one class per dex.
        d = subprocess.run([D8, "--min-api", str(MIN_API), "--lib", ANDROID_JAR, "--classpath", classes,
                            "--file-per-class", "--output", dexdir, view(c) if view else os.path.join(classes, c)],
                           capture_output=True, text=True)
        if d.returncode != 0:
            print("d8 failed:", d.stderr[-1500:], file=sys.stderr, flush=True)
            dex_failures.append(c)
            continue
        for dp, _, fs in os.walk(dexdir):
            for f in fs:
                if not f.endswith(".dex"):
                    continue
                fn = f"{seq}-{len(specs)}.dex"
                os.replace(os.path.join(dp, f), os.path.join(OUT, fn))
                specs.append({"name": dex_class(os.path.join(OUT, fn)), "file": fn})
        shutil.rmtree(dexdir, ignore_errors=True)
    return specs


def unconfirmed(state, seq, gk):
    """Joins this build's group keys with those of every earlier build the app has not confirmed.

    The baseline moves on with each build, so a build the app never loaded (it refused the redefine,
    or its report or the apply's connection was lost) leaves no diff behind: a retry with no new edit
    would send the classes again with no keys, and the app would recompose nothing. LIVESWAP_APPLIED
    is the last seq the app reported applied; without it every build counts as applied. Returns
    (keys, unresolved, the entries to save, the seqs joined)."""
    applied = os.environ.get("LIVESWAP_APPLIED")
    prior = [] if applied is None else [p for p in (state or {}).get("unconfirmed", []) if p["seq"] > int(applied)]
    keys, unresolved = list(gk["keys"]), list(gk["unresolved"])
    for p in prior:
        keys += [k for k in p["keys"] if k not in keys]
        unresolved += [u for u in p["unresolved"] if u not in unresolved]
    keep = prior + ([{"seq": seq, "keys": gk["keys"], "unresolved": gk["unresolved"]}] if gk["keys"] or gk["unresolved"] else [])
    return keys, unresolved, keep, [p["seq"] for p in prior]


def apk_min_api(args, cache):
    """The debug APK's minSdkVersion, or None when there is no APK or aapt2 can't read one. D8
    targets it so a patch desugars and dexes as the app's own classes did: a higher level can drop
    desugaring the app relies on, or emit a dex version older devices refuse. Read once per APK
    build and kept in cache."""
    apks = sorted(glob.glob(os.path.join(REPO, args.apk)))
    if not apks or not AAPT2:
        return None
    key = f"{apks[0]}:{os.stat(apks[0]).st_mtime_ns}"
    try:
        c = json.load(open(cache))
        if c["key"] == key:
            return c["minApi"]
    except (OSError, ValueError, KeyError):
        pass
    r = subprocess.run([AAPT2, "dump", "badging", apks[0]], capture_output=True, text=True)
    m = re.search(r"^(?:minSdkVersion|sdkVersion):'(\d+)'", r.stdout, re.M)
    if not m:
        return None
    json.dump({"key": key, "minApi": int(m.group(1))}, open(cache + ".tmp", "w"))
    os.replace(cache + ".tmp", cache)
    return int(m.group(1))


def fingerprint(hashes):
    return hashlib.sha1(json.dumps(hashes, sort_keys=True).encode()).hexdigest()


def compile_patch(args, src, classes, mdir, wp, gradle_hashes):
    """Brings the module's classes up to the sources: with the warm compiler into wp.overlay when it
    can vouch for the edits, else with Gradle into the classes dir. Returns (compiler, why Gradle)."""
    import warm
    try:
        ws = json.load(open(wp.src_state))
    except (OSError, ValueError):
        ws = None
    why = None
    # The source hashes from this builder's last Gradle run describe the classes dir only while
    # nothing else has compiled into it since (an assembleDebug, another tool).
    if ws is None or ws.get("classes") != fingerprint(gradle_hashes):
        why = "no Gradle run of this builder matches the classes dir"
    elif not warm.usable(wp):
        why = "no checked warm compiler for these build files"
    else:
        cur = warm.src_hashes(src)
        edited = sorted(f for f in cur if cur[f] != ws["src"].get(f))
        if set(cur) != set(ws["src"]):
            why = "a source file was added or deleted"
        else:
            why = warm.unsafe(edited)
        if why is None:
            nxt = wp.overlay + ".next"
            shutil.rmtree(nxt, ignore_errors=True)
            os.makedirs(nxt)
            if edited:
                ok, msgs = warm.request(wp, ["compile", nxt] + edited)
                if not ok:
                    why = "warm compile failed: " + " ".join(msgs)[:500]
                else:
                    pairs = [(os.path.join(classes, c), os.path.join(nxt, c)) for c in class_hashes(nxt)
                             if os.path.exists(os.path.join(classes, c))]
                    ok, diff = warm.request(wp, ["abi"] + [a + "\t" + b for a, b in pairs]) if pairs else (True, [])
                    if not ok:
                        why = "ABI check failed: " + " ".join(diff)[:300]
                    elif diff:
                        why = "API changed in " + ", ".join(os.path.relpath(d, nxt) for d in diff[:5])
            if why is None:
                shutil.rmtree(wp.overlay, ignore_errors=True)
                os.replace(nxt, wp.overlay)
                return "warm", None
            shutil.rmtree(nxt, ignore_errors=True)
    gradle_compile(args, src, classes, mdir, wp)
    return "gradle", why


def gradle_compile(args, src, classes, mdir, wp, rerun=False, restart=False):
    """Compiles the module with Gradle into the classes dir, records which sources that was, and
    (re)starts the warm compiler when no usable one is up, or when restart is set. Exits 1 on a
    compile error."""
    import warm
    want = restart or warm.needs_args(wp)
    # Hash before Gradle runs: an edit saved during the run then counts as not yet compiled, so the
    # next apply compiles it instead of answering without it.
    pre = warm.src_hashes(src)
    ok, err, found = warm.gradle(REPO, args.module, want, rerun)
    if not ok:
        print("compile failed:\n" + err, file=sys.stderr)
        sys.exit(1)
    shutil.rmtree(wp.overlay, ignore_errors=True)
    json.dump({"src": pre, "classes": fingerprint(class_hashes(classes))}, open(wp.src_state + ".tmp", "w"))
    os.replace(wp.src_state + ".tmp", wp.src_state)
    if want:
        javac = os.path.join(mdir, "build/intermediates/javac/debug/compileDebugJavaWithJavac/classes")
        for cp, line in found:
            parsed = cp and warm.split_args(line, classes, javac)
            if not parsed:
                continue
            wargs, compiled = parsed
            java = "java"
            if "-jdk-home" in wargs:
                java = os.path.join(wargs[wargs.index("-jdk-home") + 1], "bin", "java")
            # Check on what this run compiled, or on any source: Gradle's classes match them all now.
            check = [f for f in compiled if f.startswith(src)][:8] or sorted(warm.src_hashes(src))[:3]
            warm.start(wp, java, cp, wargs, ANDROID_JAR, os.path.join(os.path.dirname(D8), "lib", "d8.jar"), classes, check, pre)
            break


def module_paths(args):
    """(module name, module dir, state dir, state file, warm.Paths) for --module."""
    import warm
    mod = args.module.strip(":").replace(":", "_")
    mdir = os.path.join(REPO, args.module.strip(":").replace(":", "/"))
    state_dir = os.path.join(REPO, "build", "liveswap")
    os.makedirs(state_dir, exist_ok=True)
    return mod, mdir, state_dir, os.path.join(state_dir, mod + ".json"), warm.Paths(state_dir, mod, REPO, mdir)


def new_baseline(args, classes, wp, snap, before, launch):
    """Starts over for a process that runs the installed APK with no patches. The baseline is the
    classes that match that APK: the classes dir as it is now (before: its class hashes) when nothing
    has compiled into it since the APK was built, else the copy kept when it last matched this APK.
    Snapshots the baseline into snap. Returns (baseline hashes, warning or None), and records the
    warning for every apply under launch (see launch_warning)."""
    shutil.rmtree(wp.overlay, ignore_errors=True)
    shutil.rmtree(snap, ignore_errors=True)
    warning = None
    apk = glob.glob(os.path.join(REPO, args.apk))
    # A Gradle compile since the APK was built (a prewarm, an apply that fell back to Gradle) leaves
    # classes the running APK lacks; a baseline taken from them hides those edits.
    matched, kept = snap + "-apk.json", snap + "-apk"
    try:
        m = json.load(open(matched))
    except (OSError, ValueError):
        m = {}
    built = max(os.stat(p).st_mtime for p in apk) if apk else None
    newest = max((os.stat(p).st_mtime for p in glob.glob(classes + "/**/*.class", recursive=True)), default=0)
    if built is not None and newest <= built:
        snapshot(classes, snap)
        shutil.rmtree(kept, ignore_errors=True)
        shutil.copytree(snap, kept)
        json.dump({"apk": built, "classes": fingerprint(before), "hashes": before}, open(matched + ".tmp", "w"))
        os.replace(matched + ".tmp", matched)
    elif built is not None and m.get("apk") == built and m.get("classes") == fingerprint(before):
        # Newer only: a prewarm's forced compile rewrites every class with the same bytes.
        snapshot(classes, snap)
    elif built is not None and m.get("apk") == built and "hashes" in m and os.path.isdir(kept):
        shutil.copytree(kept, snap)
        before = m["hashes"]
    else:
        snapshot(classes, snap)
        if built is not None:
            # The check is by mtime, and an up-to-date assembleDebug leaves the APK's alone: after a
            # compile that rewrote the same bytes it repackages nothing, so the advice has to make
            # the APK newer some other way. Only a new baseline (a new launch) reads it again.
            warning = ("classes dir is newer than the debug APK and no copy of the classes that match it "
                       "was kept: classes compiled since the install are not in the baseline, so their changes "
                       "will not be patched. For an exact baseline, make the APK newer than the classes "
                       "(./gradlew assembleDebug; if that is up to date, delete the APK and run it again), "
                       "install it, and launch the app through loupe again, which takes a new baseline.")
    json.dump({"launch": launch, "warning": warning}, open(snap + "-warning.json.tmp", "w"))
    os.replace(snap + "-warning.json.tmp", snap + "-warning.json")
    return before, warning


def launch_warning(snap, launch):
    """The baseline warning new_baseline recorded for launch, so every apply under that launch
    carries it, not only the one that took the baseline."""
    try:
        w = json.load(open(snap + "-warning.json"))
    except (OSError, ValueError):
        return None
    return w.get("warning") if w.get("launch") == launch else None


VERIFY_WAIT_S = 90  # the start-up check compiles up to 8 files in a cold JVM; a few seconds


def prewarm(args, src, classes):
    """LIVESWAP_PREWARM=1: run by the extension when loupe launches the app. Takes the new launch's
    baseline before anything compiles, then gets a checked warm compiler up, so the launch's first
    apply needn't run Gradle. Builds and publishes no patch. The last stdout line is a JSON summary."""
    sys.path.insert(0, HERE)
    import warm
    launch = os.environ.get("LIVESWAP_LAUNCH")
    if not launch:
        print(json.dumps({"prewarm": "skipped", "why": "LIVESWAP_LAUNCH is unset"}), flush=True)
        return
    mod, mdir, state_dir, state_path, wp = module_paths(args)
    t0 = time.time()
    out = {}
    try:
        state = json.load(open(state_path))
    except (OSError, ValueError):
        state = None
    # An apply may already have run under this launch; its state stands.
    if state is None or state.get("launch") != launch:
        before, out["warning"] = new_baseline(args, classes, wp, os.path.join(state_dir, mod + "-classes"),
                                              class_hashes(classes), launch)
        saved = {"before": before, "cumulative": {}, "keyHistory": {}, "launch": launch}
        json.dump(saved, open(state_path + ".tmp", "w"))
        os.replace(state_path + ".tmp", state_path)
    try:
        ws = json.load(open(wp.src_state))
    except (OSError, ValueError):
        ws = None
    if ws is not None and ws.get("classes") == fingerprint(class_hashes(classes)) and warm.usable(wp):
        out["gradle"] = False
    else:
        t = time.time()
        # Right after an install the compile task is up to date, and an up-to-date task logs no
        # compiler args: rerun it so the daemon can start. It compiles the same bytes.
        gradle_compile(args, src, classes, mdir, wp, rerun=True)
        # An edit saved while Gradle ran (an apply soon after launch) leaves a start-up check that
        # can't count, since Gradle may have compiled the older text (see warm.stale). The apply waits
        # on this prewarm, so compile again now rather than make it wait out that check and then run
        # Gradle itself.
        if json.load(open(wp.src_state))["src"] != warm.src_hashes(src):
            gradle_compile(args, src, classes, mdir, wp, rerun=True, restart=True)
            out["gradleRuns"] = 2
        out["gradleMs"] = int((time.time() - t) * 1000)
        t = time.time()
        while time.time() - t < VERIFY_WAIT_S and warm.verdict(wp) is None and (warm.alive(wp) or warm.starting(wp)):
            time.sleep(0.1)
        out["verifyMs"] = int((time.time() - t) * 1000)
    out.update(prewarm="ready" if warm.usable(wp) else "no warm compiler", verify=warm.verdict(wp),
               totalMs=int((time.time() - t0) * 1000))
    print(json.dumps({k: v for k, v in out.items() if v is not None}), flush=True)


# The exit code of a build that stopped on an edit a patch can't show; its last stdout line is
# {"refused": [{"file", "line", "reason"}]} and liveswap answers by rebuilding the app. Not 2:
# argparse exits 2 on a usage error.
REFUSED_EXIT = 3


def refusals(at, changed, src):
    """groupkeys' refuseAt as {file, line, reason}: file relative to the project when one source
    file under src has that name (preferring the class's package directory), else the bare name."""
    out = []
    for r in at:
        cls, name = r["class"], r.get("source")
        pkg = next((os.path.dirname(c) for c in changed if os.path.basename(c)[:-6] == cls), "")
        path = name or cls
        if name:
            found = glob.glob(os.path.join(src, "**", name), recursive=True)
            inpkg = [f for f in found if os.path.dirname(f).endswith(pkg)] if pkg else []
            pick = inpkg if len(inpkg) == 1 else found
            if len(pick) == 1:
                path = os.path.relpath(pick[0], REPO)
        e = {"file": path, "reason": f"class initializer of {cls} changed (a top-level or companion val, an "
             "object's field); it runs only when the class loads, so a patch cannot show it"}
        if r.get("line"):
            e["line"] = r["line"]
        out.append(e)
    return out


def rebuild(args):
    """LIVESWAP_REBUILD=1: assemble the module's debug APK; the last stdout line is
    {"apk", "install", "buildMs"}. liveswap installs it through loupe and relaunches the app, and
    that launch's prewarm takes the new baseline (the APK is newer than its classes)."""
    t0 = time.time()
    r = subprocess.run(["./gradlew", f"{args.module}:assembleDebug", "-q"], cwd=REPO, capture_output=True, text=True)
    if r.returncode:
        sys.exit("assembleDebug failed:\n" + (r.stdout + r.stderr)[-4000:])
    apk = sorted(glob.glob(os.path.join(REPO, args.apk)), key=os.path.getmtime)
    if not apk:
        sys.exit(f"assembleDebug made no APK matching {args.apk}")
    print(json.dumps({"apk": apk[-1], "install": apk[-1], "buildMs": int((time.time() - t0) * 1000)}), flush=True)


def once(args, src, classes):
    """One patch for LIVESWAP_SEQ, then exit. See the module docstring."""
    sys.path.insert(0, HERE)
    import groupkeys, warm
    seq = int(os.environ["LIVESWAP_SEQ"])
    mod, mdir, state_dir, state_path, wp = module_paths(args)
    state = None
    try:
        state = json.load(open(state_path))
    except (OSError, ValueError):
        pass
    # The extension sets LIVESWAP_LAUNCH anew each time loupe launches the app with it. A new
    # process runs the installed APK with none of the earlier patches, so state saved under another
    # launch would hide changes the old process had and this one hasn't.
    launch = os.environ.get("LIVESWAP_LAUNCH") or None
    if state is not None and launch and state.get("launch") != launch:
        state = None
    warning = None
    gradle_hashes = class_hashes(classes)

    def view(c):
        """Where class c is now: the warm compiler's overlay shadows Gradle's classes dir."""
        o = os.path.join(wp.overlay, c)
        return o if os.path.exists(o) else os.path.join(classes, c)

    snap = os.path.join(state_dir, mod + "-classes")
    if state is None:
        # No state (and no prewarm for this launch): the baseline is the classes dir before this compile.
        before, cumulative = dict(gradle_hashes), {}
        before, warning = new_baseline(args, classes, wp, snap, before, launch)
    else:
        before, cumulative = state["before"], state["cumulative"]
        warning = launch_warning(snap, launch)
        # Dex files of earlier calls must still be served; restore any the patches dir lost.
        for n, f in cumulative.items():
            keep = os.path.join(state_dir, f)
            if os.path.exists(keep) and not os.path.exists(os.path.join(OUT, f)):
                shutil.copy(keep, os.path.join(OUT, f))
        if not os.path.isdir(snap):
            snapshot(classes, snap)
    t0 = time.time()
    compiler, why = compile_patch(args, src, classes, mdir, wp, gradle_hashes)
    t_compile = time.time()
    after = class_hashes(classes)
    after.update(class_hashes(wp.overlay))
    changed = sorted(c for c, h in after.items() if before.get(c) != h)
    # The keys of the groups this call's changes sit in, read before any state is saved, so a
    # refused call leaves the next one comparing against the same snapshot.
    history = dict((state or {}).get("keyHistory", {}))
    if warm.usable(wp):
        groupkeys.RUNNER = lambda paths: warm.javap(wp, paths)
    gk = groupkeys.changed_keys([(os.path.join(snap, c), view(c)) for c in changed if os.path.exists(view(c))], history)
    if gk["refuse"]:
        refused = refusals(gk.get("refuseAt") or [{"class": r.split(".")[0]} for r in gk["refuse"]], changed, src)
        print("\n".join(f"{r['file']}{':' + str(r['line']) if 'line' in r else ''}: error: {r['reason']}"
                        for r in refused), file=sys.stderr)
        print(json.dumps({"refused": refused}), flush=True)
        sys.exit(REFUSED_EXIT)
    specs = None
    present = [c for c in changed if os.path.exists(view(c))]
    if present and warm.usable(wp):
        ok, lines = warm.request(wp, ["dex", OUT, str(seq), classes, str(MIN_API)] + [view(c) for c in present])
        if ok:
            specs = [{"name": l.split("\t")[0], "file": l.split("\t")[1]} for l in lines]
        else:
            print("warm dex failed, using d8:", " ".join(lines)[-500:], file=sys.stderr, flush=True)
    if specs is None:
        specs = dex_changed(changed, classes, seq, view)
    # One class file can dex to several (desugared lambdas), so count failures, not files.
    if dex_failures:
        print("some classes failed to dex; state not saved", file=sys.stderr)
        sys.exit(1)
    for sp in specs:
        cumulative[sp["name"]] = sp["file"]
        shutil.copy(os.path.join(OUT, sp["file"]), os.path.join(state_dir, sp["file"]))
    keys, unresolved, pending, joined = unconfirmed(state, seq, gk)
    saved = {"before": after, "cumulative": cumulative, "keyHistory": history, "launch": launch, "unconfirmed": pending}
    if not cumulative:
        print("no class changed since the baseline; nothing to patch", file=sys.stderr)
        json.dump(saved, open(state_path, "w"))
        sys.exit(1)
    json.dump(saved, open(state_path + ".tmp", "w"))
    os.replace(state_path + ".tmp", state_path)
    t_dex = time.time()
    snapshot(classes, snap, changed, view)
    notice = {"classes": [{"name": n, "file": f} for n, f in cumulative.items()], "changed": [c[:-6].replace("/", ".") for c in changed],
              "compileMs": int((t_compile - t0) * 1000), "dexMs": int((t_dex - t_compile) * 1000),
              "compiler": compiler, "groupKeys": keys}
    if why:
        notice["gradleReason"] = why
    if unresolved:
        notice["groupKeysUnresolved"] = unresolved
    if joined:
        notice["unconfirmed"] = joined
    if warning:
        notice["warning"] = warning
    if not changed:
        notice["warning"] = (warning + " " if warning else "") + "no class changed this call; re-sending the cumulative set"
    print(json.dumps(notice), flush=True)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--module", required=True)
    ap.add_argument("--src", required=True)
    ap.add_argument("--server", default="http://127.0.0.1:18492")
    ap.add_argument("--once", action="store_true", help="build one patch for LIVESWAP_SEQ into LIVESWAP_PATCHES and print its notice")
    ap.add_argument("--classes", default=None, help="kotlin-classes dir (default: module build dir)")
    ap.add_argument("--project", default=".", help="Gradle project root (default: working directory)")
    ap.add_argument("--apk", default=None, help="installed debug APK glob, relative to --project (default: the module's)")
    args = ap.parse_args()
    # LIVESWAP_PREWARM=toolchain is the extension's start-up call for the iOS builder's toolchain
    # files; the warm compiler starts with the launch instead.
    if args.once and os.environ.get("LIVESWAP_PREWARM") == "toolchain":
        print("{}", flush=True)
        return 0
    global REPO, OUT
    REPO = os.path.abspath(args.project)
    OUT = os.environ.get("LIVESWAP_PATCHES") or os.path.join(REPO, "build", "liveswap", "patches")
    os.makedirs(OUT, exist_ok=True)
    if args.apk is None:
        args.apk = os.path.join(args.module.strip(":").replace(":", "/"), "build/outputs/apk/debug/*.apk")
    src = os.path.join(REPO, args.src)
    mdir = os.path.join(REPO, args.module.strip(":").replace(":", "/"))
    classes = args.classes or os.path.join(mdir, "build/intermediates/built_in_kotlinc/debug/compileDebugKotlin/classes")
    global MIN_API
    state_dir = os.path.join(REPO, "build", "liveswap")
    os.makedirs(state_dir, exist_ok=True)
    api = apk_min_api(args, os.path.join(state_dir, args.module.strip(":").replace(":", "_") + "-min-api.json"))
    if api is None:
        print(f"can't read minSdkVersion from {args.apk}; dexing for API {MIN_API}", file=sys.stderr, flush=True)
    else:
        MIN_API = api
    if args.once:
        if os.environ.get("LIVESWAP_REBUILD") == "1":
            return rebuild(args)
        if os.environ.get("LIVESWAP_PREWARM") == "1":
            return prewarm(args, src, classes)
        return once(args, src, classes)
    seq = int(json.load(urllib.request.urlopen(args.server + "/seq"))["seq"])
    before = class_hashes(classes)
    seen = newest_mtime(src)
    cumulative = {}  # class name -> dex file, for every class changed since the watcher started
    print(f"watching {src} (seq {seq}, {len(before)} classes)", flush=True)
    while True:
        time.sleep(0.05)
        m = newest_mtime(src)
        if m <= seen:
            continue
        seen = m
        t_save = int(m * 1000)
        t0 = time.time()
        r = subprocess.run(["./gradlew", f"{args.module}:compileDebugKotlin", "--offline", "-q"],
                           cwd=REPO, capture_output=True, text=True)
        t_compile = time.time()
        if r.returncode != 0:
            print("compile failed:\n" + (r.stdout + r.stderr)[-2000:], flush=True)
            continue
        after = class_hashes(classes)
        changed = sorted(c for c, h in after.items() if before.get(c) != h)
        before = after
        if not changed:
            print("no class changed", flush=True)
            continue
        seq += 1
        specs = dex_changed(changed, classes, seq)
        t_dex = time.time()
        for sp in specs:
            cumulative[sp["name"]] = sp["file"]
        specs = [{"name": n, "file": f} for n, f in cumulative.items()]
        post(args.server, "/publish", {"seq": seq, "classes": specs, "savedAt": t_save,
                                       "compileMs": int((t_compile - t0) * 1000),
                                       "dexMs": int((t_dex - t_compile) * 1000)})
        print(f"published seq {seq}: {[s['name'] for s in specs]} compile {t_compile-t0:.2f}s dex {t_dex-t_compile:.2f}s", flush=True)


if __name__ == "__main__":
    main()
