"""Compose group keys for the methods a patch changed.

The liveswap runtime recomposes by calling HotReloaderKt.invalidateGroupsWithKey for each key: that
group runs again with the new code and its remembered values are dropped, while every group
outside it keeps its state. So the keys must be the innermost groups that hold changed code, not
every group in the class: invalidating the composable that remembers a list resets that list.

For each method whose bytecode changed between the old and new class file:
  - a composable function: the key of its own startRestartGroup;
  - a composable lambda body (a static synthetic method): the key passed to
    composableLambdaInstance / rememberComposableLambda where the lambda is created;
  - otherwise the nearest enclosing name that resolves (ChatScreen$lambda$9$0$0 -> ChatScreen$lambda$9
    -> ChatScreen).
A changed method that resolves to nothing (a plain helper an unchanged composable calls) is
reported as unresolved, and every key in its class is returned, so the screen still shows the
change at the cost of that class's state. New methods are skipped: only changed code calls them.

A changed class initializer is refused: refuseAt gives its source file and first changed line.

  python3 groupkeys.py OLD.class NEW.class [OLD NEW ...]
    -> JSON {"keys": [...], "unresolved": [...], "refuse": [...], "refuseAt": [...]}
OLD may be a path that does not exist (a new class).
"""
import json, os, re, subprocess, sys

_HEADER = re.compile(r"^  \S.*\);$|^  static \{\};$")
_INSN = re.compile(r"^\s+\d+: ")
_INT = re.compile(r"// int (-?\d+)")
_INDY = re.compile(r"invokedynamic .*// InvokeDynamic #(\d+):")
_MH = re.compile(r"^\s+#(\d+) = MethodHandle\s+\S+\s+// REF_\w+ ([\w/$]+)\.([\w$<>]+):")
_BSM = re.compile(r"^\s+(\d+): #\d+ REF_")
_BSM_ARG = re.compile(r"^\s+#(\d+) ")
_LAMBDA_CALL = re.compile(r"ComposableLambdaKt\.(composableLambdaInstance|rememberComposableLambda|composableLambda)\b")
_RESTART = "Composer.startRestartGroup:(I)"
_NEW = re.compile(r"\bnew\s+#\d+\s+// class ([\w/$]+)")
_LINE = re.compile(r"^\s+line (\d+): (\d+)$")
_SOURCE = re.compile(r'^\s*Compiled from "([^"]+)"|^\s*SourceFile: "([^"]+)"')


_JAVAP = []
# Set by watch.py to a function paths -> javap text (or None) when a warm compiler can run javap.
RUNNER = None


def _javap_bin():
    if not _JAVAP:
        jh = os.environ.get("JAVA_HOME") or subprocess.run(["/usr/libexec/java_home"], capture_output=True, text=True).stdout.strip()
        _JAVAP.append(os.path.join(jh, "bin", "javap") if jh else "javap")
    return _JAVAP[0]


def _javap(path):
    return subprocess.run([_javap_bin(), "-c", "-p", "-v", path], capture_output=True, text=True, check=True).stdout


def _javap_many(paths):
    """javap of every path in one JVM start: path -> text. javap prints the classes in argument
    order, each starting with a "Classfile " line. Falls back to one call per path on any doubt."""
    paths = list(dict.fromkeys(paths))
    if not paths:
        return {}
    text = RUNNER(paths) if RUNNER else None
    if text is None:
        r = subprocess.run([_javap_bin(), "-c", "-p", "-v"] + paths, capture_output=True, text=True)
        text, rc = r.stdout, r.returncode
    else:
        rc = 0
    parts, cur = [], None
    for line in text.splitlines(keepends=True):
        if line.startswith("Classfile "):
            cur = []
            parts.append(cur)
        if cur is not None:
            cur.append(line)
    if rc != 0 or len(parts) != len(paths):
        return {p: _javap(p) for p in paths}
    return {p: "".join(t) for p, t in zip(paths, parts)}


def _name(header):
    if header.strip() == "static {};":
        return "<clinit>"
    return header.split("(", 1)[0].split()[-1]


def parse(text):
    """methods: name -> list of instruction lines; plus the method-handle and bootstrap tables."""
    methods, handles, bsm = {}, {}, {}
    cur, in_bsm, bsm_idx, bsm_args = None, False, None, []
    for line in text.splitlines():
        m = _MH.match(line)
        if m:
            handles[m.group(1)] = m.group(3)
            continue
        if line.startswith("BootstrapMethods:"):
            in_bsm, cur = True, None
            continue
        if in_bsm:
            b = _BSM.match(line)
            if b:
                if bsm_idx is not None:
                    bsm[bsm_idx] = bsm_args
                bsm_idx, bsm_args = b.group(1), []
            else:
                a = _BSM_ARG.match(line)
                if a and bsm_idx is not None:
                    bsm_args.append(a.group(1))
            continue
        if _HEADER.match(line):
            cur = _name(line)
            methods.setdefault(cur, [])
            continue
        if cur and _INSN.match(line):
            methods[cur].append(line)
    if bsm_idx is not None:
        bsm[bsm_idx] = bsm_args
    return methods, handles, bsm


_KEYCALL = re.compile(r"Composer\.start\w*Group|ComposerKt\.(sourceInformationMarkerStart|traceEventStart)|ComposableLambdaKt\.\w+")
# sourceInformation strings: "C(Bubble)N(message)257@10524L7,...", "266@10941L211", "*196@7713L376".
_SRCINFO = re.compile(r"// String (C(\(\w+\))?(N\([^)]*\))?)?\*?\d+@\d+L\d+\S*|// String C(\(\w+\))?(N\([^)]*\))?:\S+\.kt#\w+")


# traceEventStart labels: "com.example.app.Header (MainActivity.kt:233)".
_TRACE = re.compile(r"(\(\w+\.kt):\d+\)")


def source_file(text):
    """The source file name javap reports for a class ("Main.kt"), or None."""
    for line in text.splitlines():
        m = _SOURCE.match(line)
        if m:
            return m.group(1) or m.group(2)
    return None


def _line_runs(text, method, keys):
    """method's instructions as runs of one source line each: [(line, [normalized insn])]."""
    insns, table, cur = [], [], None
    for line in text.splitlines():
        if _HEADER.match(line):
            cur = _name(line)
        elif cur == method:
            m = _LINE.match(line)
            if m:
                table.append((int(m.group(2)), int(m.group(1))))
            elif _INSN.match(line):
                insns.append((int(line.split(":", 1)[0]), line))
    table.sort()
    runs = []
    for pc, insn in insns:
        at = next((ln for start, ln in reversed(table) if start <= pc), None)
        if not runs or runs[-1][0] != at:
            runs.append((at, []))
        runs[-1][1].extend(_norm([insn], keys))
    return runs


def first_changed_line(old_text, new_text, method, keys=frozenset()):
    """The source line in new_text where method's code first differs from old_text, or None when
    the class has no line table. Runs are compared in order, so lines moved by an edit above them
    don't count. Code before the first line entry (Kotlin's setup of a companion object) has no
    line, so a change there reports the next line that has one."""
    old, new = _line_runs(old_text, method, keys), _line_runs(new_text, method, keys)
    for i, (ln, insns) in enumerate(new):
        if i >= len(old) or old[i][1] != insns:
            return next((l for l, _ in new[i:] if l is not None), None)
    return new[-1][0] if new else None


def group_key_ints(methods):
    """Ints a method passes to Compose as group or lambda keys. The compiler derives them from source
    offsets, so an edit that lengthens the file changes every key after it without changing code."""
    out = set()
    for insns in methods.values():
        last = None
        for l in insns:
            if _KEYCALL.search(l) and last is not None:
                out.add(last)
            i = _INT.search(l)
            if i:
                last = int(i.group(1))
    return out


def _norm(insns, keys=frozenset()):
    # Constant-pool indices and offsets move when unrelated code changes; the values they name sit
    # in the trailing comment, which stays. javap pads the column after an index, so whitespace
    # before the comment collapses too: #99 -> #100 leaves one space fewer. The comment keeps its
    # spacing, since it carries string values. Group keys and sourceInformation strings are masked
    # too: they move with source offsets (see group_key_ints).
    out = []
    for l in insns:
        code, sep, comment = re.sub(r"#\d+(,\s*\d+)?", "#", _INSN.sub("", l)).partition("//")
        l = (re.sub(r"\s+", " ", code) + sep + comment).strip()
        l = _SRCINFO.sub("// String <srcinfo>", l)
        l = _TRACE.sub(r"\1:<line>)", l)
        i = _INT.search(l)
        if i and int(i.group(1)) in keys:
            l = l[:i.start()] + "// int <key>"
        out.append(l)
    return out


def keys_of(methods, handles, bsm):
    """own: method -> its restart key; lam: lambda impl method -> its composable-lambda key;
    cls: lambda class (a `new` the compiler wraps, such as an inlined items{} body) -> its key."""
    own, lam, cls = {}, {}, {}
    for name, insns in methods.items():
        last_int, last_impl, last_int_before_indy = None, None, None
        last_new, last_int_before_new = None, None
        for l in insns:
            i = _INT.search(l)
            if _RESTART in l and last_int is not None and name not in own:
                own[name] = last_int
            d = _INDY.search(l)
            if d:
                impl = None
                for arg in bsm.get(d.group(1), []):
                    if arg in handles and handles[arg] != "metafactory":
                        impl = handles[arg]
                last_impl, last_int_before_indy, last_new = impl, last_int, None
            n = _NEW.search(l)
            if n:
                last_new, last_int_before_new, last_impl = n.group(1).rsplit("/", 1)[-1], last_int, None
            if _LAMBDA_CALL.search(l):
                if last_impl and last_int_before_indy is not None:
                    lam.setdefault(last_impl, last_int_before_indy)
                elif last_new and last_int_before_new is not None:
                    cls.setdefault(last_new, last_int_before_new)
                last_impl, last_new = None, None
            if i:
                last_int = int(i.group(1))
    return own, lam, cls


def _outers(path):
    """Class files that may construct the lambda class at path: each $-prefix of its name."""
    d, base = os.path.dirname(path), os.path.basename(path)[:-6]
    parts = [p for p in base.split("$")]
    out = []
    for n in range(1, len(parts)):
        cand = os.path.join(d, "$".join(parts[:n]).rstrip("$") + ".class")
        if cand not in out and os.path.exists(cand):
            out.append(cand)
    return out


def changed_keys(pairs, history=None):
    """Keys to invalidate for the methods that changed between each (old, new) class pair.

    Keys come from source offsets, so a group the running composition last built from an older
    version of the file holds that version's key. history (identity -> keys seen, kept by the
    caller across patches) records every key each composable method or lambda class has had, and
    a changed method is sent with all of them. refuse lists changes no recompose can show: a class
    initializer only runs when the class loads, so a new constant needs a relaunch."""
    history = {} if history is None else history
    keys, unresolved, refuse, refuse_at = [], [], [], []
    cache, raw = {}, {}
    # Every class file the loop below reads, so javap starts once rather than once per file.
    wanted = []
    for old, new in pairs:
        wanted += [old, new]
        for o in _outers(new):
            wanted += [o, os.path.join(os.path.dirname(old), os.path.basename(o))]
    texts = _javap_many([p for p in wanted if os.path.exists(p)])
    for p, t in texts.items():
        cache[p], raw[p] = parse(t), t

    def parsed(path):
        if path not in cache:
            raw[path] = _javap(path) if os.path.exists(path) else ""
            cache[path] = parse(raw[path]) if raw[path] else ({}, {}, {})
        return cache[path]

    def add(k):
        if k not in keys:
            keys.append(k)

    def note(ident, k):
        if k is not None:
            h = history.setdefault(ident, [])
            if k not in h:
                h.append(k)

    def send(ident, k):
        note(ident, k)
        for k2 in history.get(ident, [k]):
            add(k2)

    for old, new in pairs:
        nm, nh, nb = parsed(new)
        om, oh, ob = parsed(old)
        own, lam, _ = keys_of(nm, nh, nb)
        oown, olam, _ = keys_of(om, oh, ob)
        clsmap, oclsmap = {}, {}
        for o in _outers(new):
            clsmap.update(keys_of(*parsed(o))[2])
            oo = os.path.join(os.path.dirname(old), os.path.basename(o))
            oclsmap.update(keys_of(*parsed(oo))[2])
        cls = os.path.basename(new)[:-6]
        for table, otable in ((own, oown), (lam, olam)):
            for name, k in otable.items():
                note(f"{cls}.{name}", k)
            for name, k in table.items():
                note(f"{cls}.{name}", k)
        note(cls, oclsmap.get(cls))
        note(cls, clsmap.get(cls))
        mask = group_key_ints(nm) | group_key_ints(om)
        for name, insns in nm.items():
            if name not in om or _norm(om[name], mask) == _norm(insns, mask):
                continue
            if name == "<clinit>":
                refuse.append(f"{cls}.<clinit>")
                refuse_at.append({"class": cls, "source": source_file(raw.get(new, "")),
                                  "line": first_changed_line(raw.get(old, ""), raw.get(new, ""), name, mask)})
                continue
            parts = name.split("$")
            ident = None
            for n in range(len(parts), 0, -1):
                cand = "$".join(parts[:n])
                if cand in lam or cand in own:
                    ident, k = f"{cls}.{cand}", lam.get(cand, own.get(cand))
                    break
            if ident is None and cls in clsmap:
                ident, k = cls, clsmap[cls]
            if ident is None:
                unresolved.append(f"{cls}.{name}")
                for t in (own, lam):
                    for n2, k2 in t.items():
                        send(f"{cls}.{n2}", k2)
            else:
                send(ident, k)
    return {"keys": keys, "unresolved": unresolved, "refuse": refuse, "refuseAt": refuse_at}

if __name__ == "__main__":
    a = sys.argv[1:]
    if not a or len(a) % 2:
        sys.exit("usage: groupkeys.py OLD.class NEW.class [OLD NEW ...]")
    print(json.dumps(changed_keys(list(zip(a[::2], a[1::2])))))
