#!/usr/bin/env python3
"""仅在自己创建的临时文件验证DONTNEED；不访问数据库卷或全机缓存。"""
import argparse
import ctypes
import hashlib
import json
import mmap
import os
from pathlib import Path
import sys
import tempfile
import time


def resident(fd, size):
    with mmap.mmap(fd, size, access=mmap.ACCESS_COPY) as mapping:
        anchor = ctypes.c_char.from_buffer(mapping)
        address = ctypes.addressof(anchor)
        pages = (size + mmap.PAGESIZE - 1) // mmap.PAGESIZE
        vector = (ctypes.c_ubyte * pages)()
        libc = ctypes.CDLL(None, use_errno=True)
        libc.mincore.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_void_p]
        libc.mincore.restype = ctypes.c_int
        try:
            if libc.mincore(address, size, vector) != 0:
                raise OSError(ctypes.get_errno(), "mincore失败")
            return sum(value & 1 for value in vector), pages
        finally:
            del anchor


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--directory", required=True, help="仅用于创建临时文件的本机目录")
    args = parser.parse_args()
    # 调用者只提供目录，不接受现有文件或卷设备路径。
    size = 16 * 1024 * 1024
    output = {"method": "fsync + posix_fadvise(DONTNEED) + mincore", "directory": args.directory,
              "bytes": size, "epoch": time.time(), "scope": "仅本次临时文件，不证明数据库或p1冷缓存重演"}
    try:
        directory = Path(args.directory).resolve(strict=True)
        if not directory.is_dir():
            raise ValueError("directory 必须为目录")
        output["directory"] = str(directory)
        with tempfile.TemporaryFile(prefix="vf-r10-cache-", dir=directory) as stream:
            fd = stream.fileno()
            for _ in range(16):
                stream.write(b"v" * (1024 * 1024))
            stream.flush()
            os.fsync(fd)
            before = os.pread(fd, size, 0)
            if len(before) != size:
                raise OSError("临时文件预热读取不完整")
            warm, pages = resident(fd, size)
            os.posix_fadvise(fd, 0, size, os.POSIX_FADV_DONTNEED)
            cold, _ = resident(fd, size)
            after = os.pread(fd, size, 0)
            rewarm, _ = resident(fd, size)
            output.update(pages=pages, warm_pages=warm, after_dontneed_pages=cold, rewarm_pages=rewarm)
            output.update(before_sha256=hashlib.sha256(before).hexdigest(), after_sha256=hashlib.sha256(after).hexdigest())
            output["supported_for_scratch"] = warm == pages and cold == 0 and rewarm == pages and before == after
    except (OSError, AttributeError, ValueError) as exc:
        output.update(supported_for_scratch=False, error=str(exc))
    print(json.dumps(output, ensure_ascii=False, indent=2))
    return 0 if output["supported_for_scratch"] else 1


if __name__ == "__main__":
    sys.exit(main())
