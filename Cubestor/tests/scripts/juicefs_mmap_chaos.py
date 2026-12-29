#!/usr/bin/env python3
"""
Frontend block-device mmap() chaos test for Cubestor + JuiceFS.

Directly mmap()s /dev/ublkb* or /dev/nvme*n1 across multiple independent child
processes (so any kernel SIGBUS on page fault is immediately caught as exitcode
-SIGBUS instead of killing the orchestrator):

  shared_dev (128 MiB = 32768 x 4 KiB pages, cloned from JuiceFS base_vol):
    - Region A [0..48 MiB):    2 procs doing MAP_SHARED PROT_READ major faults
                               (with POSIX_FADV_DONTNEED + MADV_DONTNEED +
                               periodic drop_caches)
    - Region B [48..64 MiB):   1 proc doing MAP_PRIVATE COW read+write faults
                               (verifies underlying block device stays untouched)
    - Region C [64..96 MiB):   2 procs doing MAP_SHARED full/multi-page RW +
                               msync(MS_SYNC / MS_ASYNC) + evict + fault verify
    - Region D [96..128 MiB):  1 proc doing MAP_SHARED partial-page & cross-page
                               unaligned Read-Modify-Write + msync(MS_SYNC)
                               (forces kernel read-fault from JuiceFS on write
                               fault, then dirty page writeback to local delta)

  local_dev (64 MiB = 16384 x 4 KiB pages, local-only volume):
    - 1 proc doing MAP_SHARED RW + msync(MS_SYNC) + fault verify
      (must continue making progress during JuiceFS outage)

Chaos actions injected during active mmap faults & msync:
  - kill -9 JuiceFS worker (supervisor respawns)
  - kill -9 JuiceFS supervisor (orphan worker continues)
  - kill -9 BOTH JuiceFS supervisor + worker (outage ~2s -> remount)
  - kill -9 cubestord (outage ~1s -> restart with live ublk/nvme recovery)
  - COMBO kill -9 cubestord + JuiceFS BOTH (restart cubestord while JuiceFS is
    still down -> stale mount wait -> remount JuiceFS)

Post-chaos verification:
  - Zero SIGBUS / non-zero worker exits, zero EIO/msync errors, zero mismatches
  - Real major page faults (ru_majflt) confirmed across readers & RMW workers
  - sync + drop_caches + full 100% O_DIRECT scan of shared_dev (all 32768 pages)
    and local_dev (all 16384 pages), verifying every single byte of:
      * Region A (cold untouched base_vol pages)
      * Region B (MAP_PRIVATE untouched base_vol pages)
      * Region C (latest msync'd full/multi-page writes + untouched base pages)
      * Region D (exact partial/cross-page overlays + untouched original bytes
        in the same 4 KiB pages!)
      * local_dev (latest msync'd writes)
  - Fresh mmap readback verification + dmesg kernel error check
"""

import argparse
import ctypes
import hashlib
import json
import mmap
import multiprocessing as mp
import os
import random
import resource
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import threading
import time

libc = ctypes.CDLL("libc.so.6", use_errno=True)
libc.msync.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
libc.msync.restype = ctypes.c_int
libc.madvise.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
libc.madvise.restype = ctypes.c_int
libc.memcpy.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_size_t]
libc.memcpy.restype = ctypes.c_void_p
libc.posix_memalign.argtypes = [
    ctypes.POINTER(ctypes.c_void_p),
    ctypes.c_size_t,
    ctypes.c_size_t,
]
libc.posix_memalign.restype = ctypes.c_int
libc.free.argtypes = [ctypes.c_void_p]
libc.free.restype = None
libc.pread.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_longlong]
libc.pread.restype = ctypes.c_ssize_t
libc.pwrite.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_longlong]
libc.pwrite.restype = ctypes.c_ssize_t

libc.mmap.argtypes = [
    ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int, ctypes.c_int, ctypes.c_longlong
]
libc.mmap.restype = ctypes.c_void_p
libc.munmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t]
libc.munmap.restype = ctypes.c_int

MAP_FAILED = ctypes.c_void_p(-1).value
PROT_READ = 1
PROT_WRITE = 2
MAP_SHARED = 1
MS_ASYNC = 1
MS_SYNC = 4
MADV_DONTNEED = 4

PAGE_SIZE = 4096
SHARED_TOTAL_MB = 128
LOCAL_TOTAL_MB = 64
SHARED_PAGES = (SHARED_TOTAL_MB * 1024 * 1024) // PAGE_SIZE  # 32768
LOCAL_PAGES = (LOCAL_TOTAL_MB * 1024 * 1024) // PAGE_SIZE    # 16384

# Region page boundaries on shared_dev:
REG_A_START, REG_A_END = 0, 12288       # 48 MiB: MAP_SHARED PROT_READ cold
REG_B_START, REG_B_END = 12288, 16384   # 16 MiB: MAP_PRIVATE COW
REG_C_START, REG_C_END = 16384, 24576   # 32 MiB: MAP_SHARED full/multi-page RW
REG_C0_START, REG_C0_END = 16384, 20480
REG_C1_START, REG_C1_END = 20480, 24576
REG_D_START, REG_D_END = 24576, 32768   # 32 MiB: MAP_SHARED partial/cross-page RMW

def _cubestor_root():
    return os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))


def _resolve_bin(cli_val, env_key, name, repo_candidates=()):
    if cli_val:
        return cli_val
    env_val = os.environ.get(env_key)
    if env_val:
        return env_val
    for cand in repo_candidates:
        if os.path.isfile(cand) and os.access(cand, os.X_OK):
            return cand
    found = shutil.which(name)
    if found:
        return found
    raise RuntimeError(
        "could not locate `{}` binary; pass --{}-bin, set {}, or build Cubestor first".format(
            name, name.replace("_", "-"), env_key
        )
    )


def _configure_bins(cubestord_bin=None, cubestorcli_bin=None, juicefs_bin=None):
    global CUBESTORD_BIN, CUBESTORCLI_BIN, JUICEFS_BIN
    root = _cubestor_root()
    CUBESTORD_BIN = _resolve_bin(
        cubestord_bin, "CUBESTORD_BIN", "cubestord",
        [os.path.join(root, "target", "release", "cubestord"),
         os.path.join(root, "target", "debug", "cubestord")],
    )
    CUBESTORCLI_BIN = _resolve_bin(
        cubestorcli_bin, "CUBESTORCLI_BIN", "cubestorcli",
        [os.path.join(root, "target", "release", "cubestorcli"),
         os.path.join(root, "target", "debug", "cubestorcli")],
    )
    JUICEFS_BIN = _resolve_bin(juicefs_bin, "JUICEFS_BIN", "juicefs")


CUBESTORD_BIN = None
CUBESTORCLI_BIN = None
JUICEFS_BIN = None

MAGIC_SHARED = 0x53484D4D  # "SHMM"
MAGIC_LOCAL = 0x4C4F4D4D   # "LOMM"


def log(msg):
    ts = time.strftime("%H:%M:%S")
    ms = int((time.time() % 1) * 1000)
    print("[{}.{:03d}] {}".format(ts, ms, msg), flush=True)


def run_cmd(cmd, check=True, timeout=60):
    p = subprocess.run(
        cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        universal_newlines=True,
        timeout=timeout,
    )
    if check and p.returncode != 0:
        raise RuntimeError(
            "cmd failed (rc={}): {}\nstdout:\n{}\nstderr:\n{}".format(
                p.returncode, " ".join(cmd), p.stdout, p.stderr
            )
        )
    return p


def get_mount_info(mnt_path):
    res = []
    with open("/proc/self/mountinfo", "r") as f:
        for line in f:
            parts = line.split()
            if len(parts) >= 5 and parts[4] == mnt_path:
                sep = parts.index("-")
                fstype = parts[sep + 1]
                opts = parts[5]
                res.append((parts[0], parts[2], fstype, opts))
    return res


def find_jfs_pids(mnt_path, known_sup=None):
    out = subprocess.check_output(["ps", "-eo", "pid,ppid,cmd"], universal_newlines=True)
    matches = []
    for line in out.splitlines():
        if mnt_path in line and "juicefs" in line and "mount" in line:
            parts = line.split(None, 2)
            pid = int(parts[0])
            ppid = int(parts[1])
            cmd = parts[2]
            matches.append((pid, ppid, cmd))
    pids = {p for p, _, _ in matches}
    sup = None
    wrk = None
    for pid, ppid, cmd in matches:
        if ppid in pids:
            wrk = pid
            sup = ppid
    if sup is None and wrk is None and len(matches) == 1:
        pid, ppid, cmd = matches[0]
        if known_sup is not None and pid == known_sup:
            sup = pid
        else:
            wrk = pid
    return sup, wrk, [p for p, _, _ in matches]


_XOR_TABLES = [bytes(b ^ ((s * 37) & 0xFF) for b in range(256)) for s in range(64)]


def make_page(magic, page_idx, ver):
    """Deterministic unique 4096-byte page where every 64B stripe is distinct (C-speed)."""
    hdr = struct.pack("<IIII", magic, page_idx, ver, (page_idx ^ (ver * 0x9E3779B1)) & 0xFFFFFFFF)
    digest = hashlib.blake2b(hdr, digest_size=64).digest()
    parts = [hdr + digest[16:64]]
    for s in range(1, 64):
        parts.append(digest.translate(_XOR_TABLES[s]))
    return b"".join(parts)


def make_patch_bytes(page_idx, seq, length):
    seed = struct.pack("<III", 0x50415443, page_idx, seq)
    d = hashlib.blake2b(seed, digest_size=64).digest()
    parts = []
    rem = length
    s = 0
    while rem > 0:
        chunk = d.translate(_XOR_TABLES[(s + seq) & 63])
        if rem < 64:
            parts.append(chunk[:rem])
            break
        parts.append(chunk)
        rem -= 64
        s += 1
    return b"".join(parts)


def pread_direct(dev_path, offset, length):
    fd = os.open(dev_path, os.O_RDONLY | os.O_DIRECT)
    ptr = ctypes.c_void_p()
    try:
        rc = libc.posix_memalign(ctypes.byref(ptr), PAGE_SIZE, length)
        if rc != 0:
            raise OSError(rc, "posix_memalign failed")
        done = 0
        while done < length:
            n = libc.pread(fd, ptr.value + done, length - done, offset + done)
            if n <= 0:
                e = ctypes.get_errno()
                raise OSError(e, "pread O_DIRECT failed at off={}: {}".format(offset + done, os.strerror(e)))
            done += n
        return ctypes.string_at(ptr.value, length)
    finally:
        if ptr.value:
            libc.free(ptr)
        os.close(fd)


def pwrite_direct_fill(dev_path, magic, num_pages):
    """Populate entire raw block device with deterministic ver=0 pages via O_DIRECT."""
    chunk_pages = 256  # 1 MiB chunks
    chunk_bytes = chunk_pages * PAGE_SIZE
    fd = os.open(dev_path, os.O_WRONLY | os.O_DIRECT)
    ptr = ctypes.c_void_p()
    try:
        rc = libc.posix_memalign(ctypes.byref(ptr), PAGE_SIZE, chunk_bytes)
        if rc != 0:
            raise OSError(rc, "posix_memalign failed")
        for start in range(0, num_pages, chunk_pages):
            cnt = min(chunk_pages, num_pages - start)
            buf = b"".join(make_page(magic, p, 0) for p in range(start, start + cnt))
            libc.memcpy(ptr.value, buf, len(buf))
            done = 0
            while done < len(buf):
                n = libc.pwrite(fd, ptr.value + done, len(buf) - done, start * PAGE_SIZE + done)
                if n <= 0:
                    e = ctypes.get_errno()
                    raise OSError(e, "pwrite O_DIRECT failed: {}".format(os.strerror(e)))
                done += n
        os.fsync(fd)
    finally:
        if ptr.value:
            libc.free(ptr)
        os.close(fd)


# Shared per-worker stats array layout (6 int64 slots per worker):
#   0: ops
#   1: errs
#   2: mismatches
#   3: majflt
#   4: max_lat_us
#   5: last_ok_ms
STAT_SLOTS = 6


def _update_stat(arr, idx, ops_inc=0, err_inc=0, mm_inc=0, dt_s=None):
    base = idx * STAT_SLOTS
    if ops_inc:
        arr[base + 0] += ops_inc
    if err_inc:
        arr[base + 1] += err_inc
    if mm_inc:
        arr[base + 2] += mm_inc
    arr[base + 3] = resource.getrusage(resource.RUSAGE_SELF).ru_majflt
    if dt_s is not None:
        us = int(dt_s * 1_000_000)
        if us > arr[base + 4]:
            arr[base + 4] = us
        arr[base + 5] = int(time.time() * 1000)


def worker_mmap_ro(idx, name, dev_path, start_page, end_page, magic, seed, stop_ev, stats_arr, err_q):
    """Child process: MAP_SHARED PROT_READ major page faults on raw block device."""
    rng = random.Random(seed)
    n_pages = end_page - start_page
    byte_off = start_page * PAGE_SIZE
    byte_len = n_pages * PAGE_SIZE

    fd = os.open(dev_path, os.O_RDONLY)
    addr = libc.mmap(0, byte_len, PROT_READ, MAP_SHARED, fd, byte_off)
    if addr == MAP_FAILED or addr is None:
        e = ctypes.get_errno()
        os.close(fd)
        raise OSError(e, "libc.mmap PROT_READ failed: {}".format(os.strerror(e)))
    try:
        while not stop_ev.is_set():
            cnt = rng.choice([1, 2, 4, 8, 16, 32])
            rel_p = rng.randint(0, n_pages - cnt)
            sub_off = rng.choice([0, 0, 0, 137, 512, 2048])
            if sub_off > 0 and cnt == 1:
                cnt = 2
                if rel_p + cnt > n_pages:
                    rel_p = n_pages - cnt
            ev_off = rel_p * PAGE_SIZE
            ev_len = cnt * PAGE_SIZE
            rd_off = ev_off + sub_off
            rd_len = ev_len - sub_off

            t0 = time.time()
            try:
                # Zap PTEs FIRST, then evict clean pages from block device page cache
                # so the read below triggers genuine kernel major page faults!
                libc.madvise(addr + ev_off, ev_len, MADV_DONTNEED)
                os.posix_fadvise(fd, byte_off + ev_off, ev_len, os.POSIX_FADV_DONTNEED)
                got = ctypes.string_at(addr + rd_off, rd_len)
                want = b"".join(
                    make_page(magic, start_page + rel_p + i, 0) for i in range(cnt)
                )[sub_off:sub_off + rd_len]
                if got != want:
                    _update_stat(stats_arr, idx, mm_inc=1, dt_s=time.time() - t0)
                    err_q.put(("MISMATCH", name, "page={}..{} sub_off={} len={}".format(
                        start_page + rel_p, start_page + rel_p + cnt, sub_off, rd_len
                    )))
                else:
                    _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
            except OSError as e:
                _update_stat(stats_arr, idx, err_inc=1, dt_s=time.time() - t0)
                err_q.put(("ERROR", name, "errno={} ({})".format(e.errno, e.strerror)))
                time.sleep(0.05)
    finally:
        libc.munmap(addr, byte_len)
        os.close(fd)


def worker_mmap_private_cow(idx, name, dev_path, start_page, end_page, magic, seed, stop_ev, stats_arr, err_q):
    """Child process: MAP_PRIVATE PROT_READ|PROT_WRITE COW page faults on raw block device."""
    rng = random.Random(seed)
    n_pages = end_page - start_page
    byte_off = start_page * PAGE_SIZE
    byte_len = n_pages * PAGE_SIZE

    fd = os.open(dev_path, os.O_RDONLY)
    try:
        seq = 0
        while not stop_ev.is_set():
            # Fresh MAP_PRIVATE mapping every ~20 ops so pages must be re-faulted from JuiceFS
            os.posix_fadvise(fd, byte_off, byte_len, os.POSIX_FADV_DONTNEED)
            mm = mmap.mmap(
                fd, byte_len, flags=mmap.MAP_PRIVATE,
                prot=mmap.PROT_READ | mmap.PROT_WRITE, offset=byte_off,
            )
            addr = ctypes.addressof(ctypes.c_char.from_buffer(mm))
            try:
                # Sample 16 disjoint pages in this fresh MAP_PRIVATE mapping
                sampled = rng.sample(range(0, n_pages - 2, 2), 16)
                for rel_p in sampled:
                    if stop_ev.is_set():
                        break
                    seq += 1
                    cnt = rng.choice([1, 2])
                    off = rel_p * PAGE_SIZE
                    sz = cnt * PAGE_SIZE
                    t0 = time.time()
                    try:
                        # 1. Fault original base pages from block device
                        got = mm[off:off + sz]
                        want = b"".join(
                            make_page(magic, start_page + rel_p + i, 0) for i in range(cnt)
                        )
                        if got != want:
                            _update_stat(stats_arr, idx, mm_inc=1, dt_s=time.time() - t0)
                            err_q.put(("MISMATCH", name, "private read page={}..{}".format(
                                start_page + rel_p, start_page + rel_p + cnt
                            )))
                            continue
                        # 2. COW write into MAP_PRIVATE (must NOT modify block device!)
                        cow_data = make_patch_bytes(start_page + rel_p, seq, sz)
                        src = ctypes.create_string_buffer(cow_data, sz)
                        libc.memcpy(addr + off, src, sz)
                        if mm[off:off + sz] != cow_data:
                            _update_stat(stats_arr, idx, mm_inc=1, dt_s=time.time() - t0)
                            err_q.put(("MISMATCH", name, "private cow readback page={}".format(start_page + rel_p)))
                            continue
                        _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
                    except OSError as e:
                        _update_stat(stats_arr, idx, err_inc=1, dt_s=time.time() - t0)
                        err_q.put(("ERROR", name, "errno={} ({})".format(e.errno, e.strerror)))
                        time.sleep(0.05)
            finally:
                mm.close()
    finally:
        os.close(fd)


def worker_mmap_rw_full(
    idx, name, dev_path, start_page, end_page, magic, seed,
    stop_ev, stats_arr, err_q, state_path,
):
    """Child process: MAP_SHARED full/multi-page writes + msync(MS_SYNC/MS_ASYNC) + evict + fault verify."""
    rng = random.Random(seed)
    n_pages = end_page - start_page
    byte_off = start_page * PAGE_SIZE
    byte_len = n_pages * PAGE_SIZE

    versions = {}  # abs_page -> committed ver (int)
    seq = 0

    fd = os.open(dev_path, os.O_RDWR)
    mm = mmap.mmap(
        fd, byte_len, flags=mmap.MAP_SHARED,
        prot=mmap.PROT_READ | mmap.PROT_WRITE, offset=byte_off,
    )
    addr = ctypes.addressof(ctypes.c_char.from_buffer(mm))
    try:
        while not stop_ev.is_set():
            t0 = time.time()
            try:
                mode = rng.random()
                if mode < 0.65:
                    # MAP_SHARED multi-page write + msync
                    cnt = rng.choice([1, 2, 4, 8, 16])
                    rel_p = rng.randint(0, n_pages - cnt)
                    seq += 1
                    ver = seq
                    payload = b"".join(
                        make_page(magic, start_page + rel_p + i, ver) for i in range(cnt)
                    )
                    off = rel_p * PAGE_SIZE
                    sz = cnt * PAGE_SIZE
                    src = ctypes.create_string_buffer(payload, sz)
                    libc.memcpy(addr + off, src, sz)
                    # Exercise both MS_ASYNC -> MS_SYNC and direct MS_SYNC
                    if rng.random() < 0.25:
                        if libc.msync(addr + off, sz, MS_ASYNC) != 0:
                            e = ctypes.get_errno()
                            raise OSError(e, "msync(MS_ASYNC): " + os.strerror(e))
                    if libc.msync(addr + off, sz, MS_SYNC) != 0:
                        e = ctypes.get_errno()
                        raise OSError(e, "msync(MS_SYNC): " + os.strerror(e))
                    for i in range(cnt):
                        versions[start_page + rel_p + i] = ver
                    _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
                else:
                    # Evict and major-fault verify a random page (either written or untouched base!)
                    rel_p = rng.randint(0, n_pages - 1)
                    abs_p = start_page + rel_p
                    off = rel_p * PAGE_SIZE
                    libc.madvise(addr + off, PAGE_SIZE, MADV_DONTNEED)
                    os.posix_fadvise(fd, byte_off + off, PAGE_SIZE, os.POSIX_FADV_DONTNEED)
                    got = mm[off:off + PAGE_SIZE]
                    want_ver = versions.get(abs_p, 0)
                    want = make_page(magic, abs_p, want_ver)
                    if got != want:
                        _update_stat(stats_arr, idx, mm_inc=1, dt_s=time.time() - t0)
                        err_q.put(("MISMATCH", name, "page={} want_ver={}".format(abs_p, want_ver)))
                    else:
                        _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
            except OSError as e:
                _update_stat(stats_arr, idx, err_inc=1, dt_s=time.time() - t0)
                err_q.put(("ERROR", name, "errno={} ({})".format(e.errno, e.strerror)))
                time.sleep(0.05)

        # Final msync of whole region before exit
        if libc.msync(addr, byte_len, MS_SYNC) != 0:
            e = ctypes.get_errno()
            _update_stat(stats_arr, idx, err_inc=1)
            err_q.put(("ERROR", name, "final msync errno={} ({})".format(e, os.strerror(e))))
    finally:
        mm.close()
        os.close(fd)
        with open(state_path, "w") as f:
            json.dump({str(k): v for k, v in versions.items()}, f)


def worker_mmap_rmw_partial(
    idx, name, dev_path, start_page, end_page, magic, seed,
    stop_ev, stats_arr, err_q, state_path,
):
    """
    Child process: MAP_SHARED unaligned partial-page & cross-page Read-Modify-Write.
    Before writing a small slice into a page, evicts the page from page cache so
    the CPU store triggers a real write page fault -> kernel MUST read the 4 KiB
    page from JuiceFS via cubestord, apply the partial store, and write back the
    full 4 KiB page on msync(MS_SYNC)!
    """
    rng = random.Random(seed)
    n_pages = end_page - start_page
    byte_off = start_page * PAGE_SIZE
    byte_len = n_pages * PAGE_SIZE

    # Track exact page images for any modified page: abs_page -> bytearray(4096)
    expected_pages = {}
    seq = 0

    fd = os.open(dev_path, os.O_RDWR)
    mm = mmap.mmap(
        fd, byte_len, flags=mmap.MAP_SHARED,
        prot=mmap.PROT_READ | mmap.PROT_WRITE, offset=byte_off,
    )
    addr = ctypes.addressof(ctypes.c_char.from_buffer(mm))
    try:
        while not stop_ev.is_set():
            t0 = time.time()
            try:
                if rng.random() < 0.70:
                    # Pick either intra-page partial write or cross-page straddling write
                    cross = rng.random() < 0.45
                    if cross:
                        rel_p = rng.randint(0, n_pages - 2)
                        sub_off = rng.randint(PAGE_SIZE - 300, PAGE_SIZE - 16)
                        plen = rng.choice([64, 128, 256, 512])
                        span_pages = 2
                    else:
                        rel_p = rng.randint(0, n_pages - 1)
                        plen = rng.choice([32, 64, 128, 384, 777])
                        sub_off = rng.randint(0, PAGE_SIZE - plen)
                        span_pages = 1

                    # Evict from page cache FIRST so the partial store triggers a real
                    # read-fault from JuiceFS / local delta!
                    ev_off = rel_p * PAGE_SIZE
                    ev_len = span_pages * PAGE_SIZE
                    libc.madvise(addr + ev_off, ev_len, MADV_DONTNEED)
                    os.posix_fadvise(fd, byte_off + ev_off, ev_len, os.POSIX_FADV_DONTNEED)

                    seq += 1
                    patch = make_patch_bytes(start_page + rel_p, seq, plen)
                    w_off = rel_p * PAGE_SIZE + sub_off
                    src = ctypes.create_string_buffer(patch, plen)
                    libc.memcpy(addr + w_off, src, plen)

                    # msync requires page-aligned address
                    if libc.msync(addr + ev_off, ev_len, MS_SYNC) != 0:
                        e = ctypes.get_errno()
                        raise OSError(e, "rmw msync(MS_SYNC): " + os.strerror(e))

                    # Update expected page images
                    rem = plen
                    cur_rel = rel_p
                    cur_sub = sub_off
                    p_pos = 0
                    while rem > 0:
                        abs_p = start_page + cur_rel
                        if abs_p not in expected_pages:
                            expected_pages[abs_p] = bytearray(make_page(magic, abs_p, 0))
                        take = min(rem, PAGE_SIZE - cur_sub)
                        expected_pages[abs_p][cur_sub:cur_sub + take] = patch[p_pos:p_pos + take]
                        rem -= take
                        p_pos += take
                        cur_rel += 1
                        cur_sub = 0
                    _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
                else:
                    # Evict & readback verify a previously modified page (or random untouched page)
                    if expected_pages and rng.random() < 0.7:
                        abs_p = rng.choice(list(expected_pages.keys()))
                        rel_p = abs_p - start_page
                        want = bytes(expected_pages[abs_p])
                    else:
                        rel_p = rng.randint(0, n_pages - 1)
                        abs_p = start_page + rel_p
                        want = bytes(expected_pages[abs_p]) if abs_p in expected_pages else make_page(magic, abs_p, 0)
                    off = rel_p * PAGE_SIZE
                    libc.madvise(addr + off, PAGE_SIZE, MADV_DONTNEED)
                    os.posix_fadvise(fd, byte_off + off, PAGE_SIZE, os.POSIX_FADV_DONTNEED)
                    got = mm[off:off + PAGE_SIZE]
                    if got != want:
                        _update_stat(stats_arr, idx, mm_inc=1, dt_s=time.time() - t0)
                        err_q.put(("MISMATCH", name, "rmw verify page={}".format(abs_p)))
                    else:
                        _update_stat(stats_arr, idx, ops_inc=1, dt_s=time.time() - t0)
            except OSError as e:
                _update_stat(stats_arr, idx, err_inc=1, dt_s=time.time() - t0)
                err_q.put(("ERROR", name, "errno={} ({})".format(e.errno, e.strerror)))
                time.sleep(0.05)

        if libc.msync(addr, byte_len, MS_SYNC) != 0:
            e = ctypes.get_errno()
            _update_stat(stats_arr, idx, err_inc=1)
            err_q.put(("ERROR", name, "final rmw msync errno={} ({})".format(e, os.strerror(e))))
    finally:
        mm.close()
        os.close(fd)
        # Save hex hashes / raw bytes of modified pages for O_DIRECT verification
        # (Use compact binary format: [uint32 count] + count * ([uint32 abs_p] + [4096 bytes]))
        with open(state_path, "wb") as f:
            f.write(struct.pack("<I", len(expected_pages)))
            for abs_p, img in sorted(expected_pages.items()):
                f.write(struct.pack("<I", abs_p))
                f.write(img)


class MmapChaosHarness:
    def __init__(self, frontend, base_dir, port, seed, shared_cache="off"):
        self.frontend = frontend
        self.base_dir = base_dir
        self.port = port
        self.rng = random.Random(seed)
        self.shared_cache = shared_cache

        self.meta_url = "sqlite3://{}/jfs-meta.db".format(base_dir)
        self.jfs_obj = os.path.join(base_dir, "jfs-obj")
        self.jfs_mnt = os.path.join(base_dir, "jfs-mnt")
        self.jfs_cache = os.path.join(base_dir, "jfs-cache")
        self.jfs_log = os.path.join(base_dir, "juicefs.log")
        self.jfs_metrics_port = port + 1000

        self.prep_local = os.path.join(base_dir, "prep-local")
        self.local_dir = os.path.join(base_dir, "local")
        self.state_dir = os.path.join(base_dir, "state")

        self.ctl_sock = os.path.join(base_dir, "cubestord.ctl")
        self.pidfile = os.path.join(base_dir, "cubestord.pid")
        self.cubestor_log = os.path.join(base_dir, "cubestord.log")
        self.cubestor_conf = os.path.join(base_dir, "cubestord.conf")
        self.listen = "127.0.0.1:{}".format(port)

        self.cubestord_proc = None
        self.shared_dev = None
        self.local_dev = None

        self.stop_ev = mp.Event()
        self.err_q = mp.Queue()
        self.worker_names = [
            "mm-sh-ro-0",
            "mm-sh-ro-1",
            "mm-sh-priv",
            "mm-sh-rw-0",
            "mm-sh-rw-1",
            "mm-sh-rmw",
            "mm-loc-rw",
        ]
        self.stats_arr = mp.Array(ctypes.c_longlong, len(self.worker_names) * STAT_SLOTS, lock=False)
        self.procs = []
        self.worker_crashes = []
        self.errors = []
        self.mismatches = []
        self.drop_stop = threading.Event()
        self.drop_thread = None
        self.dmesg_start_ts = 0.0

    def setup_dirs(self):
        for d in [self.jfs_obj, self.jfs_mnt, self.jfs_cache, self.prep_local, self.local_dir, self.state_dir]:
            os.makedirs(d, exist_ok=True)
        self.dmesg_start_ts = self._latest_dmesg_ts()

    def _latest_dmesg_ts(self):
        out = subprocess.check_output(["dmesg"], universal_newlines=True).splitlines()
        for line in reversed(out):
            if line.startswith("[") and "]" in line:
                try:
                    return float(line[1:line.index("]")].strip())
                except ValueError:
                    pass
        return 0.0

    def format_jfs(self):
        run_cmd([
            JUICEFS_BIN, "format", self.meta_url, "mmapchaos",
            "--storage", "file", "--bucket", self.jfs_obj,
        ])

    def mount_jfs(self):
        old_mi = get_mount_info(self.jfs_mnt)
        if old_mi:
            for _, dev, fstype, _ in old_mi:
                if fstype.startswith("fuse") and ":" in dev:
                    minor = dev.split(":", 1)[1]
                    abort_p = "/sys/fs/fuse/connections/{}/abort".format(minor)
                    if os.path.exists(abort_p):
                        try:
                            with open(abort_p, "w") as f:
                                f.write("1\n")
                        except OSError:
                            pass
            subprocess.run(["fusermount", "-uz", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["umount", "-l", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            time.sleep(0.2)
        run_cmd([
            JUICEFS_BIN, "mount", self.meta_url, self.jfs_mnt,
            "--cache-dir", self.jfs_cache,
            "--cache-size", "64",
            "--writeback=false",
            "--metrics", "127.0.0.1:{}".format(self.jfs_metrics_port),
            "--no-usage-report",
            "-d", "--log", self.jfs_log,
        ])
        for _ in range(50):
            mi = get_mount_info(self.jfs_mnt)
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
            if mi and wrk:
                log("JuiceFS mounted: mountinfo={} sup={} wrk={}".format(mi[0][:3], sup, wrk))
                return
            time.sleep(0.1)
        raise RuntimeError("JuiceFS mount did not become ready")

    def write_conf(self, local_dir, shared_cache):
        conf = """[common]
pidfile = {pidfile}
log-level = info
log-file = {log_file}
control-socket = {ctl_sock}
threads = 4
verify-policy = abort

[frontend]
type = {frontend}
listen = {listen}
io-queues = 2

[backend]
type = overlay
local-dir = {local_dir}
shared-dir = {shared_dir}
follow = true
shared-cache = {shared_cache}
shared-io-timeout = 0
""".format(
            pidfile=self.pidfile,
            log_file=self.cubestor_log,
            ctl_sock=self.ctl_sock,
            frontend=self.frontend,
            listen=self.listen,
            local_dir=local_dir,
            shared_dir=self.jfs_mnt,
            shared_cache=shared_cache,
        )
        with open(self.cubestor_conf, "w") as f:
            f.write(conf)

    def spawn_cubestord(self):
        if os.path.exists(self.ctl_sock):
            try:
                os.unlink(self.ctl_sock)
            except OSError:
                pass
        stderr_path = os.path.join(self.base_dir, "cubestord.stderr")
        err_f = open(stderr_path, "a")
        self.cubestord_proc = subprocess.Popen(
            [CUBESTORD_BIN, "--multi-instance", "-c", self.cubestor_conf],
            stdout=subprocess.DEVNULL,
            stderr=err_f,
        )
        err_f.close()
        return self.cubestord_proc.pid

    def wait_cubestord_ready(self, timeout=20.0):
        deadline = time.time() + timeout
        while time.time() < deadline:
            if self.cubestord_proc.poll() is not None:
                stderr_txt = ""
                stderr_path = os.path.join(self.base_dir, "cubestord.stderr")
                if os.path.exists(stderr_path):
                    with open(stderr_path) as f:
                        stderr_txt = f.read()[-500:]
                raise RuntimeError("cubestord exited early rc={} stderr={}".format(
                    self.cubestord_proc.returncode, stderr_txt.strip()
                ))
            if os.path.exists(self.ctl_sock):
                time.sleep(0.2)
                log("cubestord ready: pid={} frontend={} listen={}".format(
                    self.cubestord_proc.pid, self.frontend, self.listen
                ))
                return
            time.sleep(0.1)
        raise RuntimeError("cubestord did not create control socket")

    def start_cubestord(self):
        self.spawn_cubestord()
        self.wait_cubestord_ready()

    def stop_cubestord(self, sig=signal.SIGTERM):
        if self.cubestord_proc is not None and self.cubestord_proc.poll() is None:
            self.cubestord_proc.send_signal(sig)
            try:
                self.cubestord_proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.cubestord_proc.kill()
                self.cubestord_proc.wait(timeout=5)
        self.cubestord_proc = None

    def attach_vol(self, name):
        cmd = [CUBESTORCLI_BIN, "-c", self.cubestor_conf, "attach", "--name", name]
        if self.frontend == "nvme":
            cmd += ["--reconnect-delay", "1", "--ctrl-loss-tmo", "-1", "--keep-alive-tmo", "5"]
        p = run_cmd(cmd, timeout=30)
        for line in (p.stdout + "\n" + p.stderr).splitlines():
            for tok in line.split():
                if tok.startswith("/dev/ublkb") or tok.startswith("/dev/nvme"):
                    return tok.strip().rstrip(",.;:")
        raise RuntimeError("could not parse attached device from: {}\n{}".format(p.stdout, p.stderr))

    def detach_dev(self, dev):
        if not dev:
            return
        run_cmd([CUBESTORCLI_BIN, "-c", self.cubestor_conf, "detach", "--device", dev], check=False, timeout=20)

    def prepare_volumes(self):
        # 1. Create base_vol (128 MiB, --verify), fill all 32768 pages via O_DIRECT, sync to JuiceFS
        self.write_conf(self.prep_local, shared_cache="off")
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "create", "--name", "base_vol", "--size", "{}M".format(SHARED_TOTAL_MB), "--verify",
        ])
        self.start_cubestord()
        base_dev = self.attach_vol("base_vol")
        log("Filling base_vol ({}, {} MiB = {} pages) via O_DIRECT...".format(
            base_dev, SHARED_TOTAL_MB, SHARED_PAGES
        ))
        pwrite_direct_fill(base_dev, MAGIC_SHARED, SHARED_PAGES)
        self.detach_dev(base_dev)
        self.stop_cubestord()

        log("Syncing base_vol to JuiceFS...")
        run_cmd([CUBESTORCLI_BIN, "-c", self.cubestor_conf, "sync", "--name", "base_vol"], timeout=90)

        # 2. Switch to clean local_dir with configured shared_cache
        self.write_conf(self.local_dir, shared_cache=self.shared_cache)
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "clone", "base_vol", "shared_vol", "--follow", "true",
        ])
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "create", "--name", "local_vol", "--size", "{}M".format(LOCAL_TOTAL_MB), "--verify",
        ])
        self.start_cubestord()
        self.shared_dev = self.attach_vol("shared_vol")
        self.local_dev = self.attach_vol("local_vol")
        log("Filling local_vol ({}, {} MiB = {} pages) via O_DIRECT...".format(
            self.local_dev, LOCAL_TOTAL_MB, LOCAL_PAGES
        ))
        pwrite_direct_fill(self.local_dev, MAGIC_LOCAL, LOCAL_PAGES)

        # Drop all page caches so shared_dev starts 100% cold!
        with open("/proc/sys/vm/drop_caches", "w") as f:
            f.write("3\n")
        log("Prepared raw devices: shared_dev={} local_dev={} (shared-cache={})".format(
            self.shared_dev, self.local_dev, self.shared_cache
        ))

    def _drop_caches_loop(self):
        while not self.drop_stop.is_set():
            self.drop_stop.wait(1.5)
            if self.drop_stop.is_set():
                break
            try:
                with open("/proc/sys/vm/drop_caches", "w") as f:
                    f.write("3\n")
            except OSError:
                pass

    def start_workers(self):
        self.c0_state = os.path.join(self.state_dir, "c0.json")
        self.c1_state = os.path.join(self.state_dir, "c1.json")
        self.rmw_state = os.path.join(self.state_dir, "rmw.bin")
        self.loc_state = os.path.join(self.state_dir, "loc.json")

        specs = [
            (0, "mm-sh-ro-0", worker_mmap_ro,
             (self.shared_dev, REG_A_START, 6144, MAGIC_SHARED, 1001)),
            (1, "mm-sh-ro-1", worker_mmap_ro,
             (self.shared_dev, 5120, REG_A_END, MAGIC_SHARED, 1002)),
            (2, "mm-sh-priv", worker_mmap_private_cow,
             (self.shared_dev, REG_B_START, REG_B_END, MAGIC_SHARED, 2001)),
            (3, "mm-sh-rw-0", worker_mmap_rw_full,
             (self.shared_dev, REG_C0_START, REG_C0_END, MAGIC_SHARED, 3001, self.c0_state)),
            (4, "mm-sh-rw-1", worker_mmap_rw_full,
             (self.shared_dev, REG_C1_START, REG_C1_END, MAGIC_SHARED, 3002, self.c1_state)),
            (5, "mm-sh-rmw", worker_mmap_rmw_partial,
             (self.shared_dev, REG_D_START, REG_D_END, MAGIC_SHARED, 4001, self.rmw_state)),
            (6, "mm-loc-rw", worker_mmap_rw_full,
             (self.local_dev, 0, LOCAL_PAGES, MAGIC_LOCAL, 5001, self.loc_state)),
        ]
        for idx, name, fn, extra in specs:
            if fn in (worker_mmap_rw_full, worker_mmap_rmw_partial):
                args = (idx, name) + extra[:5] + (self.stop_ev, self.stats_arr, self.err_q, extra[5])
            else:
                args = (idx, name) + extra + (self.stop_ev, self.stats_arr, self.err_q)
            p = mp.Process(target=fn, args=args, name=name)
            p.start()
            self.procs.append((idx, name, p))

        self.drop_thread = threading.Thread(target=self._drop_caches_loop, daemon=True)
        self.drop_thread.start()

        time.sleep(1.5)
        self.drain_errors()
        self.check_workers_alive("baseline")
        log("Baseline mmap ops={} majflt={}".format(self.snapshot_ops(), self.snapshot_majflt()))

    def drain_errors(self):
        while True:
            try:
                kind, name, msg = self.err_q.get_nowait()
            except Exception:
                break
            if kind == "MISMATCH":
                self.mismatches.append((name, msg))
                log("MISMATCH [{}]: {}".format(name, msg))
            else:
                self.errors.append((name, msg))
                log("ERROR [{}]: {}".format(name, msg))

    def check_workers_alive(self, phase):
        for idx, name, p in self.procs:
            if not p.is_alive():
                rc = p.exitcode
                sig_str = ""
                if rc is not None and rc < 0:
                    try:
                        sig_str = " ({})".format(signal.Signals(-rc).name)
                    except ValueError:
                        pass
                msg = "worker {} DIED during {} with exitcode={}{}".format(name, phase, rc, sig_str)
                if (name, rc) not in [(x[0], x[1]) for x in self.worker_crashes]:
                    self.worker_crashes.append((name, rc, msg))
                    log("FATAL WORKER CRASH: " + msg)

    def snapshot_ops(self):
        return {name: self.stats_arr[i * STAT_SLOTS + 0] for i, name in enumerate(self.worker_names)}

    def snapshot_majflt(self):
        return {name: self.stats_arr[i * STAT_SLOTS + 3] for i, name in enumerate(self.worker_names)}

    def wait_all_progress(self, label, timeout=20.0):
        before = self.snapshot_ops()
        deadline = time.time() + timeout
        while time.time() < deadline:
            self.drain_errors()
            self.check_workers_alive(label)
            if self.worker_crashes:
                return False, ["CRASHED"]
            cur = self.snapshot_ops()
            stuck = [k for k in before if cur[k] == before[k]]
            if not stuck:
                return True, []
            time.sleep(0.1)
        cur = self.snapshot_ops()
        stuck = [k for k in before if cur[k] == before[k]]
        log("STALL DETECTED after {}: stuck={}".format(label, stuck))
        return False, stuck

    def action_kill_jfs_worker(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not wrk:
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            log("CHAOS: kill -9 orphan JuiceFS worker pid={} -> remount".format(wrk))
            os.kill(wrk, signal.SIGKILL)
            time.sleep(self.rng.uniform(1.0, 2.0))
            self.mount_jfs()
            return
        log("CHAOS: kill -9 JuiceFS worker pid={} (sup={} stays alive)".format(wrk, sup))
        os.kill(wrk, signal.SIGKILL)
        for _ in range(80):
            sup2, wrk2, _ = find_jfs_pids(self.jfs_mnt, known_sup=sup)
            if wrk2 and wrk2 != wrk:
                log("  JuiceFS supervisor {} respawned new worker {}".format(sup2, wrk2))
                break
            time.sleep(0.1)

    def action_kill_jfs_supervisor(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            if wrk:
                os.kill(wrk, signal.SIGKILL)
            time.sleep(1.0)
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        log("CHAOS: kill -9 JuiceFS supervisor pid={} (wrk={} stays alive)".format(sup, wrk))
        os.kill(sup, signal.SIGKILL)
        time.sleep(0.5)

    def action_kill_jfs_both(self, outage_s=None):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        if outage_s is None:
            outage_s = self.rng.uniform(1.8, 2.5)
        log("CHAOS: kill -9 BOTH JuiceFS all={} outage={:.2f}s".format(all_p, outage_s))
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        before = self.snapshot_ops()
        time.sleep(outage_s)
        during = self.snapshot_ops()
        loc_delta = during["mm-loc-rw"] - before["mm-loc-rw"]
        log("  During {:.2f}s JuiceFS outage: mm-loc-rw ops={}".format(outage_s, loc_delta))
        self.mount_jfs()
        return loc_delta

    def action_kill_cubestord(self, outage_s=None):
        if outage_s is None:
            outage_s = self.rng.uniform(0.6, 1.4)
        pid = self.cubestord_proc.pid if self.cubestord_proc else None
        log("CHAOS: kill -9 cubestord pid={} outage={:.2f}s".format(pid, outage_s))
        self.stop_cubestord(sig=signal.SIGKILL)
        time.sleep(outage_s)
        self.start_cubestord()

    def action_kill_combo(self):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        cpid = self.cubestord_proc.pid if self.cubestord_proc else None
        outage_c = self.rng.uniform(0.5, 1.1)
        outage_j = self.rng.uniform(1.6, 2.4)
        log("CHAOS: COMBO kill -9 cubestord={} AND JuiceFS={} (outage_c={:.2f}s, outage_j={:.2f}s)".format(
            cpid, all_p, outage_c, outage_j
        ))
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        self.stop_cubestord(sig=signal.SIGKILL)
        time.sleep(outage_c)
        new_pid = self.spawn_cubestord()
        log("  cubestord spawned pid={} while JuiceFS is STILL DOWN".format(new_pid))
        time.sleep(max(0.4, outage_j - outage_c))
        self.mount_jfs()
        self.wait_cubestord_ready(timeout=20.0)

    def stop_workers(self):
        self.drop_stop.set()
        if self.drop_thread:
            self.drop_thread.join(timeout=3)
        self.stop_ev.set()
        for idx, name, p in self.procs:
            p.join(timeout=15)
            if p.is_alive():
                log("WARNING: worker {} did not exit cleanly, terminating".format(name))
                p.terminate()
                p.join(timeout=5)
            if p.exitcode != 0:
                self.check_workers_alive("shutdown")
        self.drain_errors()

    def verify_full_devices_direct_and_mmap(self):
        log("Syncing & dropping page caches before 100% O_DIRECT + fresh mmap verification...")
        run_cmd(["sync"])
        with open("/proc/sys/vm/drop_caches", "w") as f:
            f.write("3\n")

        # Load committed state from workers
        with open(self.c0_state) as f:
            c0_vers = {int(k): v for k, v in json.load(f).items()}
        with open(self.c1_state) as f:
            c1_vers = {int(k): v for k, v in json.load(f).items()}
        with open(self.loc_state) as f:
            loc_vers = {int(k): v for k, v in json.load(f).items()}

        rmw_pages = {}
        with open(self.rmw_state, "rb") as f:
            (cnt,) = struct.unpack("<I", f.read(4))
            for _ in range(cnt):
                (abs_p,) = struct.unpack("<I", f.read(4))
                rmw_pages[abs_p] = f.read(PAGE_SIZE)

        log("Loaded committed state: c0={} pages, c1={} pages, rmw={} pages, loc={} pages".format(
            len(c0_vers), len(c1_vers), len(rmw_pages), len(loc_vers)
        ))

        c_vers = {}
        c_vers.update(c0_vers)
        c_vers.update(c1_vers)

        bad_direct = 0
        chunk_pages = 256  # 1 MiB
        # 1. Full 100% O_DIRECT scan of shared_dev (all 32768 pages = 128 MiB)
        for start in range(0, SHARED_PAGES, chunk_pages):
            cnt = min(chunk_pages, SHARED_PAGES - start)
            raw = pread_direct(self.shared_dev, start * PAGE_SIZE, cnt * PAGE_SIZE)
            for i in range(cnt):
                p = start + i
                got = raw[i * PAGE_SIZE:(i + 1) * PAGE_SIZE]
                if p < REG_C_START:
                    # Region A (cold RO) & Region B (MAP_PRIVATE COW) must both be ver=0!
                    want = make_page(MAGIC_SHARED, p, 0)
                elif p < REG_D_START:
                    want = make_page(MAGIC_SHARED, p, c_vers.get(p, 0))
                else:
                    want = rmw_pages[p] if p in rmw_pages else make_page(MAGIC_SHARED, p, 0)
                if got != want:
                    bad_direct += 1
                    if bad_direct <= 10:
                        log("O_DIRECT MISMATCH shared_dev page={}".format(p))

        # 2. Full 100% O_DIRECT scan of local_dev (all 16384 pages = 64 MiB)
        for start in range(0, LOCAL_PAGES, chunk_pages):
            cnt = min(chunk_pages, LOCAL_PAGES - start)
            raw = pread_direct(self.local_dev, start * PAGE_SIZE, cnt * PAGE_SIZE)
            for i in range(cnt):
                p = start + i
                got = raw[i * PAGE_SIZE:(i + 1) * PAGE_SIZE]
                want = make_page(MAGIC_LOCAL, p, loc_vers.get(p, 0))
                if got != want:
                    bad_direct += 1
                    if bad_direct <= 10:
                        log("O_DIRECT MISMATCH local_dev page={}".format(p))

        # 3. Spot-check fresh mmap readback across all 4 regions of shared_dev
        bad_mmap = 0
        with open("/proc/sys/vm/drop_caches", "w") as f:
            f.write("3\n")
        fd = os.open(self.shared_dev, os.O_RDONLY)
        mm = mmap.mmap(fd, SHARED_PAGES * PAGE_SIZE, flags=mmap.MAP_SHARED, prot=mmap.PROT_READ)
        try:
            sample_pages = (
                list(range(0, 64))
                + list(range(REG_B_START, REG_B_START + 64))
                + list(c_vers.keys())[:128]
                + list(rmw_pages.keys())[:128]
            )
            for p in sample_pages:
                got = mm[p * PAGE_SIZE:(p + 1) * PAGE_SIZE]
                if p < REG_C_START:
                    want = make_page(MAGIC_SHARED, p, 0)
                elif p < REG_D_START:
                    want = make_page(MAGIC_SHARED, p, c_vers.get(p, 0))
                else:
                    want = rmw_pages[p] if p in rmw_pages else make_page(MAGIC_SHARED, p, 0)
                if got != want:
                    bad_mmap += 1
                    if bad_mmap <= 10:
                        log("FRESH MMAP MISMATCH shared_dev page={}".format(p))
        finally:
            mm.close()
            os.close(fd)

        log("Verification done: bad_direct={} (across {} shared + {} local pages), bad_mmap={}".format(
            bad_direct, SHARED_PAGES, LOCAL_PAGES, bad_mmap
        ))
        return bad_direct, bad_mmap

    def check_dmesg(self):
        out = subprocess.check_output(["dmesg"], universal_newlines=True).splitlines()
        new_lines = []
        for line in out:
            if line.startswith("[") and "]" in line:
                try:
                    ts = float(line[1:line.index("]")].strip())
                    if ts > self.dmesg_start_ts:
                        new_lines.append(line)
                except ValueError:
                    pass
        bad_kw = ["I/O error", "EXT4-fs error", "hung_task", "blocked for more than", "SIGBUS", "Buffer I/O error"]
        real_hits = []
        ra_hits = []
        for l in new_lines:
            if any(k in l for k in bad_kw):
                # Linux nvme-tcp intentionally aborts speculative mmap readahead BIOs
                # marked REQ_RAHEAD|REQ_FAILFAST_MASK (flags 0x80700) on socket drop;
                # filemap_fault immediately retries as a non-failfast demand read.
                if "op 0x0:(READ) flags 0x80700" in l and self.frontend == "nvme":
                    ra_hits.append(l)
                else:
                    real_hits.append(l)
        return real_hits, ra_hits

    def cleanup(self):
        log("Cleaning up...")
        try:
            self.stop_workers()
        except Exception as e:
            log("cleanup stop_workers err: {}".format(e))
        try:
            if self.cubestord_proc is None or self.cubestord_proc.poll() is not None:
                # Ensure cubestord is running if needed to detach cleanly
                pass
            if self.shared_dev:
                self.detach_dev(self.shared_dev)
            if self.local_dev:
                self.detach_dev(self.local_dev)
        except Exception as e:
            log("cleanup detach err: {}".format(e))
        self.stop_cubestord(sig=signal.SIGTERM)

        # Cleanly unmount JuiceFS & kill any stray df/juicefs processes for this mount
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        old_mi = get_mount_info(self.jfs_mnt)
        for _, dev, fstype, _ in old_mi:
            if fstype.startswith("fuse") and ":" in dev:
                minor = dev.split(":", 1)[1]
                abort_p = "/sys/fs/fuse/connections/{}/abort".format(minor)
                if os.path.exists(abort_p):
                    try:
                        with open(abort_p, "w") as f:
                            f.write("1\n")
                    except OSError:
                        pass
        subprocess.run(["fusermount", "-uz", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        subprocess.run(["umount", "-l", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        time.sleep(0.3)
        try:
            shutil.rmtree(self.base_dir)
        except Exception as e:
            log("cleanup rmtree err: {}".format(e))

    def run(self, rounds):
        self.setup_dirs()
        self.format_jfs()
        self.mount_jfs()
        self.prepare_volumes()
        # Reset dmesg watermark after volume preparation (excludes udev probe on base_vol detach)
        self.dmesg_start_ts = self._latest_dmesg_ts()
        self.start_workers()

        stalls = 0
        min_loc_outage_ops = None
        actions = [
            ("kill_jfs_worker", self.action_kill_jfs_worker),
            ("kill_jfs_supervisor", self.action_kill_jfs_supervisor),
            ("kill_jfs_both", self.action_kill_jfs_both),
            ("kill_cubestord", self.action_kill_cubestord),
            ("kill_combo", self.action_kill_combo),
        ]
        # Deterministic coverage of every action first, then random
        plan = list(actions)
        while len(plan) < rounds:
            plan.append(self.rng.choice(actions))
        plan = plan[:rounds]

        for r, (aname, afn) in enumerate(plan, 1):
            log("=== Round {}/{}: {} ===".format(r, rounds, aname))
            res = afn()
            if aname == "kill_jfs_both" and res is not None:
                if min_loc_outage_ops is None or res < min_loc_outage_ops:
                    min_loc_outage_ops = res
            ok, stuck = self.wait_all_progress("round-{}-{}".format(r, aname), timeout=20.0)
            if not ok:
                stalls += 1
            if self.worker_crashes:
                break
            time.sleep(self.rng.uniform(0.8, 1.4))

        # Final grace period
        time.sleep(1.5)
        self.stop_workers()

        bad_direct, bad_mmap = self.verify_full_devices_direct_and_mmap()
        dmesg_hits, dmesg_ra_hits = self.check_dmesg()

        log("================ MMAP CHAOS SUMMARY ({}, shared-cache={}) ================".format(
            self.frontend, self.shared_cache
        ))
        total_ops = 0
        total_majflt = 0
        for i, name in enumerate(self.worker_names):
            b = i * STAT_SLOTS
            ops = self.stats_arr[b + 0]
            errs = self.stats_arr[b + 1]
            mms = self.stats_arr[b + 2]
            maj = self.stats_arr[b + 3]
            max_lat_ms = self.stats_arr[b + 4] / 1000.0
            total_ops += ops
            total_majflt += maj
            log("  {:12s}: ops={:6d} majflt={:7d} errs={} mismatches={} max_lat={:.1f}ms".format(
                name, ops, maj, errs, mms, max_lat_ms
            ))
        log("Total ops={} total_majflt={} crashes={} errs={} mismatches={} stalls={} "
            "min_local_outage_ops={} bad_direct={} bad_mmap={} dmesg_real_hits={} dmesg_nvme_rahead_aborts={}".format(
                total_ops, total_majflt, len(self.worker_crashes), len(self.errors),
                len(self.mismatches), stalls, min_loc_outage_ops,
                bad_direct, bad_mmap, len(dmesg_hits), len(dmesg_ra_hits),
            ))
        if dmesg_hits:
            for l in dmesg_hits[:10]:
                log("  DMESG: " + l)

        passed = (
            len(self.worker_crashes) == 0
            and len(self.errors) == 0
            and len(self.mismatches) == 0
            and stalls == 0
            and bad_direct == 0
            and bad_mmap == 0
            and len(dmesg_hits) == 0
            and total_majflt > 0
            and (min_loc_outage_ops is None or min_loc_outage_ops > 0)
        )
        log("RESULT: {}".format("PASS" if passed else "FAIL"))
        return passed


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--frontend", choices=["ublk", "nvme"], required=True)
    ap.add_argument("--shared-cache", choices=["off", "all"], default="off")
    ap.add_argument("--rounds", type=int, default=8)
    ap.add_argument("--port", type=int, default=4610)
    ap.add_argument("--seed", type=int, default=2026)
    ap.add_argument("--work-root", default=None, help="Parent directory for temp sandbox (default: TMPDIR)")
    ap.add_argument("--cubestord-bin", default=None, help="Path to cubestord binary (default: CUBESTORD_BIN or target/{release,debug})")
    ap.add_argument("--cubestorcli-bin", default=None, help="Path to cubestorcli binary (default: CUBESTORCLI_BIN or target/{release,debug})")
    ap.add_argument("--juicefs-bin", default=None, help="Path to juicefs binary (default: JUICEFS_BIN or PATH)")
    args = ap.parse_args()

    _configure_bins(args.cubestord_bin, args.cubestorcli_bin, args.juicefs_bin)
    if args.work_root:
        os.makedirs(args.work_root, exist_ok=True)
    base_dir = tempfile.mkdtemp(prefix="cubestor-mmap-{}-".format(args.frontend), dir=args.work_root)
    h = MmapChaosHarness(args.frontend, base_dir, args.port, args.seed, shared_cache=args.shared_cache)
    passed = False
    try:
        passed = h.run(args.rounds)
    finally:
        h.cleanup()
    sys.exit(0 if passed else 1)


if __name__ == "__main__":
    main()
