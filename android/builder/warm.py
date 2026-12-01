"""The warm compiler's client side, for watch.py --once.

A Warm.java daemon per module keeps the Kotlin compiler and D8 loaded, so an apply compiles only the
files edited since Gradle last ran instead of starting a Gradle build. It is opt-out by design:
anything it can't vouch for goes through Gradle.

- Gradle runs first. When no daemon answers for the current build files, that run adds --debug, and
  the module's exact compiler arguments and compiler classpath come from its "Kotlin compiler args"
  and "Kotlin compiler classpath" lines.
- The daemon starts detached, in its own session with stdio sent to a log file, so it outlives the
  build process group the extension kills on a timeout. It exits after IDLE_MIN idle minutes.
- On start it compiles the files that Gradle run compiled and byte-compares each class with Gradle's
  output. Applies use it only after that check passes ("ok" in the .verify file).
- It writes only to the overlay dir, never to Gradle's classes dir. Gradle's run wipes the overlay.
"""
import hashlib, json, os, re, shutil, socket, subprocess, tempfile, time

HERE = os.path.dirname(os.path.abspath(__file__))
WARM_JAVA = os.path.join(HERE, "warm", "Warm.java")
IDLE_MIN = 30
# Edits a single-file compile can't vouch for, because other files compile them into themselves:
# inline bodies, value classes, multifile facades.
UNSAFE = re.compile(r"\binline\b|\bvalue\s+class\b|@file:JvmMultifileClass")
BUILD_FILES = ("settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts", "gradle.properties",
               "local.properties", "gradle/libs.versions.toml")
_LOG_PREFIX = re.compile(r"^\S+ \[\w+\] \[[^\]]+\] ")


class Paths:
    def __init__(self, state_dir, mod, repo, module_dir):
        self.state_dir, self.repo, self.module_dir = state_dir, repo, module_dir
        base = os.path.join(state_dir, mod + "-warm")
        self.args, self.key, self.verify, self.log = base + ".args", base + ".key", base + ".verify", base + ".log"
        self.pid = base + ".pid"
        # The source hashes and classes fingerprint of this builder's last Gradle run.
        self.src_state = base + ".src.json"
        # What the start-up check compares against: Gradle's classes and the checked sources' hashes
        # as they were when the daemon started, so an apply that lands during the check can't fail it.
        self.snap, self.snap_src, self.snap_kt = base + "-classes", base + ".check.json", base + "-sources"
        self.overlay = os.path.join(state_dir, mod + "-overlay")
        self.sock = base + ".sock"
        if len(self.sock) > 100:  # sun_path holds 104 bytes on macOS
            h = hashlib.sha1(self.sock.encode()).hexdigest()[:12]
            self.sock = os.path.join(tempfile.gettempdir(), f"liveswap-{h}.sock")


def src_hashes(src):
    h = {}
    for dp, _, fs in os.walk(src):
        for f in fs:
            if f.endswith((".kt", ".java")):
                p = os.path.join(dp, f)
                h[p] = hashlib.sha1(open(p, "rb").read()).hexdigest()
    return h


def build_files_hash(p):
    """The daemon's key: the build files, and Warm.java itself, so an updated daemon replaces one
    that speaks an older request format."""
    h = hashlib.sha1(open(WARM_JAVA, "rb").read())
    for d in (p.repo, p.module_dir):
        for f in BUILD_FILES:
            fp = os.path.join(d, f)
            if os.path.exists(fp):
                h.update(fp.encode() + b"\0" + open(fp, "rb").read())
    return h.hexdigest()


def request(p, lines, timeout=60.0, wait=True):
    """Sends one request. Returns (ok, body lines), or (False, [reason]) if no daemon answers."""
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(timeout)
    try:
        s.connect(p.sock)
        s.sendall(("\n".join(lines) + "\n\n").encode())
        if not wait:
            return True, []
        data = b""
        while True:
            b = s.recv(65536)
            if not b:
                break
            data += b
    except OSError as e:
        return False, [f"warm compiler unreachable: {e}"]
    finally:
        s.close()
    out = data.decode().split("\n")
    return out[0] == "ok", [l for l in out[1:] if l]


def javap(p, paths):
    """javap -c -p -v of paths, run inside the warm compiler: the text, or None to run javap here."""
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(30.0)
    try:
        s.connect(p.sock)
        s.sendall(("\n".join(["javap"] + list(paths)) + "\n\n").encode())
        data = b""
        while True:
            b = s.recv(1 << 20)
            if not b:
                break
            data += b
    except OSError:
        return None
    finally:
        s.close()
    text = data.decode()
    return text[3:] if text.startswith("ok\n") else None


def alive(p):
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.settimeout(1.0)
    try:
        s.connect(p.sock)
        return True
    except OSError:
        return False
    finally:
        s.close()


def verdict(p):
    try:
        return open(p.verify).read().strip()
    except OSError:
        return None


def usable(p):
    """True when a daemon for the current build files answers and its start-up check passed."""
    try:
        key = open(p.key).read().strip()
    except OSError:
        return False
    return key == build_files_hash(p) and (verdict(p) or "").startswith("ok") and alive(p)


def needs_args(p):
    """Whether the next Gradle run should log compiler args to (re)start the daemon. A live daemon
    for the current build files is kept while its start-up check runs, so applies that land during
    the check don't replace it, and after a failed check, so a mismatch doesn't rerun --debug on
    every apply. It stays unused until the build files change."""
    try:
        key = open(p.key).read().strip()
    except OSError:
        return True
    if key != build_files_hash(p) or not (alive(p) or starting(p)):
        return True
    return stale(p)


def stale(p):
    """A failed check run on sources that changed while Gradle ran: Gradle may have compiled the
    older text, so the failure says nothing about the arguments. Restart rather than give up."""
    v = verdict(p)
    if v is None or v.startswith("ok"):
        return False
    try:
        c = json.load(open(p.snap_src))
    except (OSError, ValueError):
        return True
    return c["before"] != c["checked"]


STARTUP_S = 30  # a daemon binds its socket in a few seconds; past this its pid file says nothing


def starting(p):
    """True while the process start() spawned may still be binding its socket. Only for STARTUP_S
    after the spawn: a daemon that hung or died is then restarted, and a pid reused by another
    process is never mistaken for it, or signalled."""
    try:
        if time.time() - os.stat(p.pid).st_mtime > STARTUP_S:
            return False
        os.kill(int(open(p.pid).read()), 0)
        return True
    except (OSError, ValueError):
        return False


def gradle(repo, module, want_args, rerun=False):
    """Runs compileDebugKotlin. Returns (ok, error text, [(compiler classpath, args line)]). An
    up-to-date task never starts the compiler and logs no args; rerun forces it to run."""
    # --rerun is a task option, so it goes right after the task.
    cmd = ["./gradlew", f"{module}:compileDebugKotlin"] + (["--rerun"] if want_args and rerun else [])
    cmd += ["--offline"] + (["--debug"] if want_args else ["-q"])
    r = subprocess.run(cmd, cwd=repo, capture_output=True, text=True)
    if not want_args:
        return r.returncode == 0, (r.stdout + r.stderr)[-3000:], []
    found, cp = [], None
    errs = []
    for line in (r.stdout + "\n" + r.stderr).splitlines():
        body = _LOG_PREFIX.sub("", line)
        if "Kotlin compiler classpath: " in body:
            cp = body.split("Kotlin compiler classpath: ", 1)[1].strip()
        elif "Kotlin compiler args: " in body:
            found.append((cp, body.split("Kotlin compiler args: ", 1)[1].strip()))
        elif "[ERROR]" in line or body.startswith(("e: ", "w: ")):
            errs.append(body)
    return r.returncode == 0, "\n".join(errs)[-3000:], found


def split_args(line, classes, javac):
    """The compiler args for warm compiles of this module: Gradle's, minus -d, -verbose and the
    sources, with Gradle's own classes on the classpath and as a friend path (for internal). Returns
    (args, sources), or None when a path in the logged line does not exist: the log joins args with
    spaces, so a path with a space can't be split back out."""
    toks = line.split(" ")
    sources = []
    while toks and toks[-1].endswith((".kt", ".java")) and os.path.isfile(toks[-1]):
        sources.insert(0, toks.pop())
    out, i, friend = [], 0, False
    while i < len(toks):
        t = toks[i]
        if t == "-verbose":
            i += 1
            continue
        if t == "-d":
            if toks[i + 1] != classes:
                return None
            i += 2
            continue
        if not _whole(t, toks[i - 1] if i else ""):
            return None
        if t == "-classpath":
            extra = [classes] + ([javac] if os.path.isdir(javac) else [])
            out += [t, ":".join(extra + [toks[i + 1]])]
            i += 2
            continue
        if t.startswith("-Xfriend-paths="):
            t, friend = t + "," + classes, True
        out.append(t)
        i += 1
    if not friend:
        out.append("-Xfriend-paths=" + classes)
    return out, [s for s in sources if s.endswith(".kt")]


def _whole(t, prev):
    """False when t looks like part of an argument the log split at a space: a path in it that does
    not exist, or a bare value after an option that already carries its own (-Xplugin=...)."""
    if not t.startswith("-") and (not prev.startswith("-") or "=" in prev):
        return False
    val = t.split("=", 1)[1] if t.startswith("-") and "=" in t else t
    for part in re.split(r"[:,]", val):
        if part.startswith("/") and not os.path.exists(part):
            return False
    return True


def start(p, java, compiler_cp, args, android_jar, d8_jar, classes, verify_sources, src_before):
    """Replaces any daemon for this module with one for these args, then returns at once."""
    if alive(p):
        request(p, ["quit"], timeout=5)
    elif starting(p):
        os.kill(int(open(p.pid).read()), 15)
    for f in (p.verify, p.key):
        if os.path.exists(f):
            os.remove(f)
    shutil.rmtree(p.snap, ignore_errors=True)
    shutil.copytree(classes, p.snap)
    shutil.rmtree(p.snap_kt, ignore_errors=True)
    copies, checked = [], {}
    for i, f in enumerate(verify_sources):  # one dir each: two sources may share a basename
        d = os.path.join(p.snap_kt, str(i))
        os.makedirs(d)
        copies.append(shutil.copy2(f, d))
        checked[f] = hashlib.sha1(open(copies[-1], "rb").read()).hexdigest()
    json.dump({"before": {f: src_before.get(f) for f in verify_sources}, "checked": checked}, open(p.snap_src, "w"))
    open(p.args, "w").write("\n".join(args) + "\n")
    open(p.key, "w").write(build_files_hash(p) + "\n")
    log = open(p.log, "a")
    proc = subprocess.Popen([java, "-Dkotlin.environment.keepalive=true", "-cp", compiler_cp + ":" + d8_jar, WARM_JAVA,
                      p.sock, p.args, android_jar, str(IDLE_MIN), p.verify, p.snap] + copies,
                     stdin=subprocess.DEVNULL, stdout=log, stderr=log, close_fds=True, start_new_session=True)
    open(p.pid, "w").write(str(proc.pid))


def unsafe(files):
    """The first edited file a warm compile can't vouch for, with why, or None."""
    for f in files:
        if f.endswith(".java"):
            return f"{os.path.basename(f)} is Java, which the warm compiler doesn't compile"
        try:
            m = UNSAFE.search(open(f).read())
        except OSError:
            return f"{f} unreadable"
        if m:
            return f"{os.path.basename(f)} has {m.group(0)!r}"
    return None
