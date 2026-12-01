# Sorts why a build stopped before compiling: an edit hot-swap can't apply (refused), which
# liveswap answers by rebuilding and relaunching the app, from any other failure (a syntax error, a
# missing tool), which it reports as is. watch.py exits 3 with REFUSED's JSON as its last stdout line
# only when every failure is a refusal.
import json, re

EXIT = 3
_LOC = re.compile(r"^(?P<file>.+?):(?P<line>\d+): error: (?P<reason>.*)$")


def from_thunk(stderr, rel):
    """liveswap-thunk's exit-2 stderr as refusals, one per `PATH:LINE: error: REASON` line."""
    out = []
    for line in stderr.splitlines():
        m = _LOC.match(line.strip())
        if m:
            out.append({"file": m["file"], "line": int(m["line"]), "reason": m["reason"]})
    return out or [{"file": rel, "reason": stderr.strip() or "liveswap-thunk refused the edit"}]


def text(r):
    """One refusal as the build output names it."""
    return f"{r['file']}:{r['line']}: error: {r['reason']}" if "line" in r else f"{r['file']}: error: {r['reason']}"


def notice(errors, refused):
    """The last stdout line for a build that stopped before compiling, or None when it is an
    ordinary failure: an error that is not a refusal means no rebuild."""
    if errors or not refused:
        return None
    return json.dumps({"refused": refused})


def build_errors(log, limit=20):
    """The distinct `error:` lines of an xcodebuild log, so a failed rebuild names the compiler's
    message; the log's last lines are xcodebuild's summary, which only names the failed step."""
    out = []
    for line in log.splitlines():
        line = line.strip()
        if ": error:" in line and line not in out:
            out.append(line)
    return out[:limit]
