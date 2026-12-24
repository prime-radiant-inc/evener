#!/usr/bin/env python3
"""Make a restored build tree usable from a fresh checkout.

Usage: ios/scripts/build-tree.py record RECORD SOURCES
       ios/scripts/build-tree.py restore RECORD SOURCES

Xcode and SwiftPM decide what to rebuild from modification times. A checkout
stamps every file with the current time, so a build tree restored beside one
looks out of date as a whole and nothing in it is reused.

record writes the digest and modification time of every file and directory
under SOURCES to RECORD, which belongs inside the build tree. restore gives
each one whose digest still matches the time it had when the tree was built.
A changed or new file keeps the checkout's time, which is later than the
tree's, so the build sees it as changed whether it compares times for
equality or for order. A directory's digest is the names it holds, as a
filesystem would have it.

Build output under SOURCES is left out: directories named .build, build and
vendor.
"""

import hashlib
import json
import os
import sys

OUTPUT = {".build", "build", "vendor"}


def digest(data):
    return hashlib.sha256(data).hexdigest()


def entries(root):
    """Yield (path relative to root, digest) for everything under root."""
    for parent, dirs, files in os.walk(root):
        links = [d for d in dirs if os.path.islink(os.path.join(parent, d))]
        dirs[:] = sorted(set(dirs) - OUTPUT - set(links))
        names = sorted(files + links)
        yield os.path.relpath(parent, root), digest("\0".join(dirs + ["/"] + names).encode())
        for name in names:
            path = os.path.join(parent, name)
            if os.path.islink(path):
                data = os.readlink(path).encode()
            else:
                with open(path, "rb") as f:
                    data = f.read()
            yield os.path.relpath(path, root), digest(data)


def record(record_path, root):
    seen = {
        path: [found, os.lstat(os.path.join(root, path)).st_mtime_ns]
        for path, found in entries(root)
    }
    with open(record_path, "w", encoding="utf-8") as f:
        json.dump(seen, f)
    print(f"Recorded {len(seen)} sources.")


def restore(record_path, root):
    with open(record_path, encoding="utf-8") as f:
        seen = json.load(f)
    current = list(entries(root))
    unchanged = 0
    for path, found in current:
        was, mtime = seen.get(path, [None, None])
        if was == found:
            os.utime(os.path.join(root, path), ns=(mtime, mtime), follow_symlinks=False)
            unchanged += 1
    print(f"{unchanged} of {len(current)} sources are as they were when the build tree was made.")


if __name__ == "__main__":
    commands = {"record": record, "restore": restore}
    if len(sys.argv) != 4 or sys.argv[1] not in commands:
        asked = sys.argv[1:] in (["-h"], ["--help"])
        print(__doc__.strip(), file=sys.stdout if asked else sys.stderr)
        sys.exit(0 if asked else 2)
    commands[sys.argv[1]](sys.argv[2], sys.argv[3])
