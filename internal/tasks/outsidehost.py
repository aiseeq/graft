"""Run a step with read-only outside inputs. Sent with the command as python -c."""

import hashlib
import os
import shutil
import stat
import subprocess
import sys
import tempfile


def snapshot(roots, parents, scratch):
    # Never follow links or open special files. Timestamps and directory
    # sizes can change even when a step puts everything back.
    state = {}
    entries = 4096
    remaining = 256 << 20

    def visit(directory, recursive):
        nonlocal entries, remaining
        info = os.lstat(directory)
        if not stat.S_ISDIR(info.st_mode):
            raise ValueError("not a directory: " + directory)
        state[directory] = (info.st_mode, info.st_uid, info.st_gid)
        with os.scandir(directory) as children:
            for child in children:
                entries -= 1
                if entries < 0:
                    raise ValueError("more than 4096 entries")
                path = child.path
                if path == scratch or (not recursive and child.name.startswith(".")):
                    continue
                info = child.stat(follow_symlinks=False)
                mode = info.st_mode
                value = (mode, info.st_uid, info.st_gid)
                if stat.S_ISDIR(mode) and recursive:
                    visit(path, True)
                    continue
                if stat.S_ISREG(mode):
                    remaining -= info.st_size
                    if remaining < 0:
                        raise ValueError("more than 256 MiB")
                    digest = hashlib.sha256()
                    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
                    with os.fdopen(fd, "rb") as f:
                        if not os.path.samestat(info, os.fstat(fd)):
                            raise ValueError("changed while opening: " + path)
                        left = info.st_size
                        while left:
                            chunk = f.read(min(left, 1 << 20))
                            if not chunk:
                                raise ValueError("short read: " + path)
                            digest.update(chunk)
                            left -= len(chunk)
                        if f.read(1):
                            raise ValueError("grew while reading: " + path)
                    value += (digest.digest(),)
                elif stat.S_ISLNK(mode):
                    value += (os.readlink(path),)
                state[path] = value

    for directory in roots:
        visit(directory, True)
    for directory in parents:
        visit(directory, False)
    return state


def run():
    home, tmp, extra, retry_failure, count, *args = sys.argv[1:]
    directories = {os.path.dirname(p) for p in args[:int(count)]}
    command = args[int(count):]
    excluded = {"/", "/home", "/tmp", "/var/tmp", os.path.expanduser("~"),
                home, tmp, extra, os.getenv("TMPDIR"), os.getenv("CLAUDE_CODE_TMPDIR")}
    scratch = os.environ.pop("GRAFT_OUTSIDE_SCRATCH", None)
    roots, parents = set(), set()
    for directory in directories:
        # If another input's directory contains this one, its recursive
        # scan already covers this directory and the intervening parents.
        if any(directory.startswith(root + "/") for root in directories):
            continue
        roots.add(directory)
        parent = os.path.dirname(directory)
        while parent != "/":
            if parent not in excluded and not os.path.basename(parent).startswith("."):
                parents.add(parent)
            parent = os.path.dirname(parent)

    # Keep output off the wire until we know this attempt stands. Both
    # files are unlinked before the step starts, even if it uses /tmp.
    with tempfile.TemporaryFile() as out, tempfile.TemporaryFile() as err:
        before = snapshot(roots, parents, scratch)
        code = subprocess.run(command, stdout=out, stderr=err).returncode
        interrupted = code < 0 or code in (129, 130, 131, 143)
        try:
            after = snapshot(roots, parents, scratch)
            if not interrupted:
                for path in sorted(before.keys() | after.keys()):
                    if before.get(path) != after.get(path):
                        return code, "changed a path near an outside input: " + ascii(path)
                if code and retry_failure == "yes":
                    return code, "failed with read-only inputs from outside the tree"
        except Exception:
            if not interrupted:
                raise
        for stream, dest in ((out, sys.stdout), (err, sys.stderr)):
            stream.seek(0)
            shutil.copyfileobj(stream, dest.buffer)
            dest.flush()
        if interrupted:
            return 128-code if code < 0 else code, "signal"
        return code, "failed" if code else "ok"


try:
    code, result = run()
except Exception as error:
    code, result = 1, "could not check paths near outside inputs: " + ascii(str(error))
print("\036graft-host-outside:" + result, file=sys.stderr)
sys.exit(code)
