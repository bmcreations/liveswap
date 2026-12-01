# What watch.py keeps between patches: each published patch's files as it was built from them, in
# <dir>/<seq>/<path>, and the per-type digests that go in its notice.
import hashlib, os, shutil


def seqs(root):
    try:
        return sorted(int(d) for d in os.listdir(root) if d.isdigit())
    except FileNotFoundError:
        return []


def live(root, applied):
    """The kept patches whose replacements may be live in the app, oldest first: the last one it
    reported applied and every later one. A later one may have loaded with its report late or lost,
    or never loaded: the refused first attempt of an auto-link retry, a notice the app missed.
    applied is None when the builder runs by hand: every build then counts as applied, so only the
    newest is live."""
    have = seqs(root)
    if applied is None:
        return have[-1:]
    confirmed = [s for s in have if s <= applied]
    return have[have.index(confirmed[-1]):] if confirmed else have


def previous(root, seqs_live, rel):
    """rel as each live patch was built from it, oldest first, for liveswap-thunk's PREVIOUS arguments."""
    return [p for p in (os.path.join(root, str(s), rel) for s in seqs_live) if os.path.exists(p)]


def record(root, seq, used, keep):
    """Keep the files patch seq was built from, and drop the kept patches not in keep."""
    tmp = os.path.join(root, f".{seq}.tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    for rel, text in used.items():
        os.makedirs(os.path.dirname(os.path.join(tmp, rel)), exist_ok=True)
        with open(os.path.join(tmp, rel), "wb") as f:
            f.write(text)
    os.makedirs(tmp, exist_ok=True)
    shutil.rmtree(os.path.join(root, str(seq)), ignore_errors=True)
    os.replace(tmp, os.path.join(root, str(seq)))
    for s in seqs(root):
        if s != seq and s not in keep:
            shutil.rmtree(os.path.join(root, str(s)), ignore_errors=True)


def merge_digests(per_file):
    """One digest per type from each file's {type: digest}, given as {rel: {type: digest}}. A type
    edited in one file keeps that file's digest; one edited in several gets a hash of them all, so
    an edit in any of them changes it."""
    by_type = {}
    for rel, digests in per_file.items():
        for t, d in digests.items():
            by_type.setdefault(t, []).append(f"{rel}\0{d}")
    out = {}
    for t, parts in by_type.items():
        if len(parts) == 1:
            out[t] = parts[0].split("\0", 1)[1]
        else:
            out[t] = hashlib.sha256("\1".join(sorted(parts)).encode()).hexdigest()[:16]
    return out


def merge_tokens(per_file):
    """The types the loader can redraw by their views' bodies alone, from each file's
    (types, tokens) as {rel: (types, tokens)}. A type extended in several files is tokened only when
    every one of them tokened it: an edit in a file that didn't (a helper) can show in other views."""
    out, no = [], set()
    for types, tokens in per_file.values():
        no.update(t for t in types if t not in tokens)
    for types, tokens in per_file.values():
        out += [t for t in tokens if t not in no and t not in out]
    return out
