"""TOCTOU-hardened evaluator file pinning with O_NOFOLLOW, mode check, fstat, and SHA-256."""

from __future__ import annotations

import errno
import hashlib
import os
import stat
from pathlib import Path
from typing import NamedTuple


class PinnedFile(NamedTuple):
    path: Path
    sha256: str
    mode: int


def pin_executable_or_file(
    src: str | Path, dst_dir: str | Path, *, expected_sha256: str | None = None, executable: bool = False,
) -> PinnedFile:
    src_path, nofollow = Path(src), getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(src_path, os.O_RDONLY | nofollow)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise PermissionError(f"symlink refused: {src_path}") from exc
        raise
    try:
        st1 = os.fstat(fd)
        if not stat.S_ISREG(st1.st_mode) or (st1.st_mode & 0o022) != 0:
            raise PermissionError(f"unsafe file mode or type: {src_path}")
        data = b"".join(iter(lambda: os.read(fd, 65536), b""))
        st2 = os.fstat(fd)
        if (st1.st_dev, st1.st_ino, st1.st_size, st1.st_mtime_ns) != (st2.st_dev, st2.st_ino, st2.st_size, st2.st_mtime_ns) or len(data) != st1.st_size:
            raise OSError(f"file changed during read: {src_path}")
    finally:
        os.close(fd)
    digest = hashlib.sha256(data).hexdigest()
    if expected_sha256 is not None and digest != expected_sha256.lower():
        raise ValueError(f"sha256 mismatch for {src_path}")
    out_dir = Path(dst_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    os.chmod(out_dir, 0o700)
    dst_path, mode = out_dir / src_path.name, 0o700 if (executable or (st1.st_mode & stat.S_IXUSR)) else 0o600
    dst_fd = os.open(dst_path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | nofollow, mode)
    try:
        view, written = memoryview(data), 0
        while written < len(data):
            written += os.write(dst_fd, view[written:])
        os.fchmod(dst_fd, mode)
        os.fsync(dst_fd)
    finally:
        os.close(dst_fd)
    return PinnedFile(path=dst_path, sha256=digest, mode=mode)
