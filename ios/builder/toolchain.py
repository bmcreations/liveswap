# What the iOS builder needs to know about the toolchain a replayed patch build runs:
#   toolchain_files  the files the build maps, for the extension to keep mapped between applies.
#                    It reads Mach-O load commands (only the header, so a 233 MB dylib costs a few
#                    kilobytes) to follow each tool to its libraries.
#   link_flags       what the replay adds to the link job. It reads the patch object's symbol
#                    table for weak references (weak_refs).
import os, struct

LC_LOAD_DYLIB = 0xC
LC_LOAD_WEAK_DYLIB = 0x80000018
LC_REEXPORT_DYLIB = 0x8000001F
LC_LAZY_LOAD_DYLIB = 0x20
LC_LOAD_UPWARD_DYLIB = 0x80000023
LC_RPATH = 0x8000001C
DYLIBS = {LC_LOAD_DYLIB, LC_LOAD_WEAK_DYLIB, LC_REEXPORT_DYLIB, LC_LAZY_LOAD_DYLIB, LC_LOAD_UPWARD_DYLIB}
CPU_ARM64 = 0x0100000C


def load_commands(path):
    """[(cmd, bytes)] of the arm64 slice, or of the only slice; [] if path is not a 64-bit Mach-O."""
    with open(path, "rb") as f:
        head = f.read(8)
        if len(head) < 8:
            return []
        base = 0
        magic = struct.unpack(">I", head[:4])[0]
        if magic in (0xCAFEBABE, 0xCAFEBABF):
            n = struct.unpack(">I", head[4:8])[0]
            size = 20 if magic == 0xCAFEBABE else 32
            arches = f.read(n * size)
            for i in range(n):
                cpu = struct.unpack(">i", arches[i * size:i * size + 4])[0]
                if cpu == CPU_ARM64:
                    if magic == 0xCAFEBABE:
                        base = struct.unpack(">I", arches[i * size + 8:i * size + 12])[0]
                    else:
                        base = struct.unpack(">Q", arches[i * size + 8:i * size + 16])[0]
                    break
            else:
                return []
        f.seek(base)
        header = f.read(32)
        if len(header) < 32 or struct.unpack("<I", header[:4])[0] != 0xFEEDFACF:
            return []
        ncmds, sizeofcmds = struct.unpack("<II", header[16:24])
        data = f.read(sizeofcmds)
    out, off = [], 0
    for _ in range(ncmds):
        if off + 8 > len(data):
            break
        cmd, size = struct.unpack("<II", data[off:off + 8])
        if size < 8:
            break
        out.append((cmd, data[off:off + size]))
        off += size
    return out


def _str(b, at):
    return b[at:].split(b"\0", 1)[0].decode("utf-8", "replace")


def dylibs(path):
    """The install names path loads."""
    return [_str(b, struct.unpack("<I", b[8:12])[0]) for cmd, b in load_commands(path) if cmd in DYLIBS]


def rpaths(path):
    return [_str(b, struct.unpack("<I", b[8:12])[0]) for cmd, b in load_commands(path) if cmd == LC_RPATH]


def resolve(name, binary, rpath_list):
    """The file an install name refers to from binary, or None if it doesn't exist on disk."""
    here = os.path.dirname(binary)
    if name.startswith("@rpath/"):
        for rp in rpath_list:
            p = os.path.join(rp.replace("@loader_path", here).replace("@executable_path", here), name[7:])
            if os.path.exists(p):
                return os.path.realpath(p)
        return None
    if name.startswith(("@loader_path/", "@executable_path/")):
        p = os.path.join(here, name.split("/", 1)[1])
        return os.path.realpath(p) if os.path.exists(p) else None
    return os.path.realpath(name) if os.path.exists(name) else None


def libraries(binary):
    """binary and every library file it loads, directly or through another. Libraries in the
    system's shared cache have no file of their own and are left out."""
    seen, todo = [], [os.path.realpath(binary)]
    while todo:
        b = todo.pop()
        if b in seen:
            continue
        seen.append(b)
        rp = rpaths(b)
        todo += [p for p in (resolve(n, b, rp) for n in dylibs(b)) if p and p not in seen]
    return seen


MODULE_FILES = ("modulePath", "clangModulePath", "clangModuleMapPath")


def toolchain_files(jobs, modules):
    """The files a replayed patch build maps: each job's tool with its libraries, the ld that
    clang runs from beside it, and each file the module map names (the driver's explicit-module
    JSON: [{"modulePath": ..., "clangModulePath": ..., ...}])."""
    tools = [j[0] for j in jobs if j]
    if tools:
        tools.append(os.path.join(os.path.dirname(tools[-1]), "ld"))
    files = [f for t in tools if os.path.isfile(t) for f in libraries(t)]
    for m in modules:
        for k in MODULE_FILES:
            p = m.get(k) if isinstance(m, dict) else None
            if isinstance(p, str) and os.path.isfile(p):
                files.append(os.path.realpath(p))
    return list(dict.fromkeys(files))


LC_SYMTAB = 0x2
N_STAB, N_TYPE, N_EXT, N_UNDF, N_WEAK_REF = 0xE0, 0x0E, 0x01, 0x0, 0x40


def weak_refs(path):
    """The weak undefined symbols of the object at path, or None if it can't be read as a thin
    64-bit Mach-O with a symbol table."""
    try:
        with open(path, "rb") as f:
            b = f.read()
    except OSError:
        return None
    if len(b) < 32 or struct.unpack("<I", b[:4])[0] != 0xFEEDFACF:
        return None
    ncmds, sizeofcmds = struct.unpack("<II", b[16:24])
    off, end = 32, min(32 + sizeofcmds, len(b))
    for _ in range(ncmds):
        if off + 8 > end:
            break
        cmd, size = struct.unpack("<II", b[off:off + 8])
        if size < 8:
            break
        if cmd == LC_SYMTAB and size >= 24:
            symoff, nsyms, stroff, strsize = struct.unpack("<IIII", b[off + 8:off + 24])
            if symoff + nsyms * 16 > len(b) or stroff + strsize > len(b):
                return None
            names = []
            for i in range(nsyms):
                strx, typ, _, desc, _ = struct.unpack("<IBBHQ", b[symoff + i * 16:symoff + i * 16 + 16])
                if (not typ & N_STAB and typ & N_TYPE == N_UNDF and typ & N_EXT and desc & N_WEAK_REF
                        and strx < strsize):
                    names.append(_str(b, stroff + strx))
            return names
        off += size
    return None


def unsafe_weak(names):
    """The weak references a patch can't leave for the app to resolve. Every Swift object has
    __swift_FORCE_LOAD_$_<library> markers and __availability_version_check, which bind to NULL
    harmlessly; any other weak symbol (an API newer than the deployment target, or one a header
    marks weak_import, like GameKit's GKErrorDomain) binds to NULL without an error when the app
    hasn't loaded its library, and the patch crashes when it reads it."""
    return [n for n in names if not n.startswith("__swift_FORCE_LOAD_$_") and n != "__availability_version_check"]


def link_flags(tool, sim, marker, relink, obj, weak_check):
    """(flags, autolink, weak) for a replayed job run by tool, whose object is obj. autolink is
    None for a job that isn't the simulator link, which skips auto-link (-ignore_auto_link)
    unless:
      - relink is "1" (LIVESWAP_AUTOLINK=1, the extension's retry after the app refused the patch
        at dlopen), which creates marker, or marker exists: the rest of the plan keeps auto-link.
      - relink is "patch" (the retry after the app found a weak symbol missing): this patch only.
      - obj can't be read, or has a weak reference in unsafe_weak and weak_check is off.
    With weak_check on (LIVESWAP_WEAKCHECK=1: the app's loader looks the names up before dlopen),
    a patch with unsafe weak references still skips auto-link. weak lists them either way: the
    notice sends them for the app to check only when autolink is False."""
    if not sim or os.path.basename(tool) != "clang":
        return [], None, []
    if relink == "1":
        open(marker, "w").close()
    if relink == "patch" or os.path.exists(marker):
        return [], True, []
    refs = weak_refs(obj)
    if refs is None:
        return [], True, []
    weak = unsafe_weak(refs)
    if weak and not weak_check:
        return [], True, weak
    return ["-Xlinker", "-ignore_auto_link"], False, weak
