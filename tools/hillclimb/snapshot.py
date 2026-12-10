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


def _open_nofollow(path: str | Path, flags: int, mode: int = 0o777, dir_fd: int | None = None) -> int:
    try:
        return os.open(path, flags | getattr(os, "O_NOFOLLOW", 0), mode, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise PermissionError(f"symlink refused: {path}") from exc
        raise


def pin_executable_or_file(
    src: str | Path, dst_dir: str | Path, *, expected_sha256: str | None = None, executable: bool = False,
) -> PinnedFile:
    src_path = Path(src)
    fd = _open_nofollow(src_path, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0))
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
    out_dir, mode = Path(dst_dir), 0o700 if (executable or (st1.st_mode & stat.S_IXUSR)) else 0o600
    if out_dir.is_symlink(): raise PermissionError(f"symlink dst_dir refused: {out_dir}")
    created = not out_dir.exists()
    out_dir.mkdir(parents=True, exist_ok=True)
    dir_fd = _open_nofollow(out_dir, os.O_RDONLY | getattr(os, "O_DIRECTORY", 0))
    try:
        if created:
            os.fchmod(dir_fd, 0o700)
        elif (os.fstat(dir_fd).st_mode & 0o022) != 0:
            raise PermissionError(f"writable dst_dir refused: {out_dir}")
        dst_fd = _open_nofollow(src_path.name, os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode, dir_fd=dir_fd)
        try:
            view, written = memoryview(data), 0
            while written < len(data):
                written += os.write(dst_fd, view[written:])
            os.fchmod(dst_fd, mode)
            os.fsync(dst_fd)
        except BaseException:
            os.unlink(src_path.name, dir_fd=dir_fd)
            raise
        finally:
            os.close(dst_fd)
    finally:
        os.close(dir_fd)
    return PinnedFile(path=out_dir / src_path.name, sha256=digest, mode=mode)
