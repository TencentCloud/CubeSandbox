#!/usr/bin/env python3
import argparse
import ctypes
import hashlib
import mmap
import os
import random
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time

from juicefs_chaos_common import (
    BaseChaosHarness,
    add_common_args,
    get_mount_info,
    is_mount_rw,
    latest_dmesg_ts,
    log,
    resolve_bins,
    run_cmd,
)

libc = ctypes.CDLL("libc.so.6", use_errno=True)
libc.msync.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
libc.msync.restype = ctypes.c_int
libc.memcpy.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_size_t]
libc.memcpy.restype = ctypes.c_void_p
MS_SYNC = 4

SHARED_TOTAL_MB = 128
LOCAL_TOTAL_MB = 64
NUM_COLD_FILES = 48
COLD_FILE_SIZE = 1024 * 1024  # 1 MiB each = 48 MiB cold files on JuiceFS


def make_file_bytes(tag, size):
    """Fast deterministic payload of arbitrary (even unaligned) size."""
    seed = hashlib.sha256(tag.encode("utf-8")).digest()
    # Expand in 64-byte unique blocks
    chunks = []
    pos = 0
    idx = 0
    while pos < size:
        blk = hashlib.blake2b(seed + idx.to_bytes(8, "little"), digest_size=64).digest()
        # Repeat/slice up to 4096 bytes per hash step for speed while keeping every 4K page unique
        take = min(4096, size - pos)
        rep = (blk * ((take + 63) // 64))[:take]
        chunks.append(rep)
        pos += take
        idx += 1
    return b"".join(chunks)


def sha256_file(path, chunk_size=256 * 1024):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        while True:
            b = f.read(chunk_size)
            if not b:
                break
            h.update(b)
    return h.hexdigest()


class BufferedChaosHarness(BaseChaosHarness):
    def __init__(self, frontend, base_dir, port, seed, bins, shared_cache="all"):
        super().__init__(
            frontend, base_dir, port, seed, bins,
            shared_cache=shared_cache, jfs_vol_name="bufchaos",
        )
        self.prep_fs_mnt = os.path.join(base_dir, "prep-fs")
        self.shared_fs_mnt = os.path.join(base_dir, "shared-fs")
        self.local_fs_mnt = os.path.join(base_dir, "local-fs")

        self.cold_hashes = {}       # filename -> sha256
        self.written_hashes = {}    # relpath -> sha256 (committed via atomic rename + fsync)
        self.local_hashes = {}      # relpath -> sha256

        self.stop_event = threading.Event()
        self.io_lock = threading.Lock()
        self.errors = []
        self.mismatches = []
        self.stats = {}
        self.workers = []

    def setup_dirs(self):
        super().setup_dirs([self.prep_fs_mnt, self.shared_fs_mnt, self.local_fs_mnt])

    def prepare_filesystems(self):
        # 1. Create base_vol (128 MiB, --verify), format ext4, populate 48 MiB cold files, sync to JuiceFS
        self.write_conf(self.prep_local, shared_cache="off")
        run_cmd([
            self.bins.cubestorcli, "-c", self.cubestor_conf,
            "create", "--name", "base_vol", "--size", "{}M".format(SHARED_TOTAL_MB), "--verify",
        ])
        self.start_cubestord()
        base_dev = self.attach_vol("base_vol")
        log("Formatting ext4 on base_vol ({}) and populating {} x 1 MiB cold files...".format(
            base_dev, NUM_COLD_FILES
        ))
        run_cmd(["mkfs.ext4", "-q", "-F", base_dev])
        run_cmd(["mount", "-o", "errors=remount-ro", base_dev, self.prep_fs_mnt])
        try:
            cold_dir = os.path.join(self.prep_fs_mnt, "cold")
            os.makedirs(cold_dir, exist_ok=True)
            for i in range(NUM_COLD_FILES):
                fname = "cold_{:03d}.bin".format(i)
                data = make_file_bytes("base-cold-{}".format(i), COLD_FILE_SIZE)
                self.cold_hashes[fname] = hashlib.sha256(data).hexdigest()
                with open(os.path.join(cold_dir, fname), "wb") as f:
                    f.write(data)
            os.makedirs(os.path.join(self.prep_fs_mnt, "rw"), exist_ok=True)
            run_cmd(["sync"])
        finally:
            run_cmd(["umount", self.prep_fs_mnt])
        self.detach_dev(base_dev)
        self.stop_cubestord()

        log("Syncing base_vol (ext4 + 48 MiB cold files) to JuiceFS...")
        run_cmd([self.bins.cubestorcli, "-c", self.cubestor_conf, "sync", "--name", "base_vol"], timeout=90)

        # 2. Switch to clean local_dir with configured shared_cache (default 'all'!)
        self.write_conf(self.local_dir, shared_cache=self.shared_cache)
        run_cmd([
            self.bins.cubestorcli, "-c", self.cubestor_conf,
            "clone", "base_vol", "shared_vol", "--follow", "true",
        ])
        run_cmd([
            self.bins.cubestorcli, "-c", self.cubestor_conf,
            "create", "--name", "local_vol", "--size", "{}M".format(LOCAL_TOTAL_MB), "--verify",
        ])
        self.start_cubestord()
        self.shared_dev = self.attach_vol("shared_vol")
        self.local_dev = self.attach_vol("local_vol")
        log("Attached shared_vol={} local_vol={}".format(self.shared_dev, self.local_dev))

        # Mount shared_vol ext4 (pre-populated from JuiceFS!) and format+mount local_vol ext4
        run_cmd(["mount", "-o", "errors=remount-ro", self.shared_dev, self.shared_fs_mnt])
        run_cmd(["mkfs.ext4", "-q", "-F", self.local_dev])
        run_cmd(["mount", "-o", "errors=remount-ro", self.local_dev, self.local_fs_mnt])
        os.makedirs(os.path.join(self.local_fs_mnt, "rw"), exist_ok=True)
        # Drop page cache so shared_mnt cold files start 100% cold!
        with open("/proc/sys/vm/drop_caches", "w") as f:
            f.write("3\n")
        log("Mounted ext4 filesystems: shared_mnt={} local_mnt={} (shared-cache={})".format(
            self.shared_fs_mnt, self.local_fs_mnt, self.shared_cache
        ))

    def _record_op(self, name, dt):
        now = time.time()
        with self.io_lock:
            st = self.stats[name]
            st["ops"] += 1
            st["last_ok"] = now
            if dt > st["max_lat"]:
                st["max_lat"] = dt
            st["in_flight_since"] = None

    def _mark_inflight(self, name):
        with self.io_lock:
            self.stats[name]["in_flight_since"] = time.time()

    def _record_err(self, name, msg):
        with self.io_lock:
            self.stats[name]["errs"] += 1
            self.stats[name]["in_flight_since"] = None
            self.errors.append((time.time(), name, msg))
        log("ERROR [{}]: {}".format(name, msg))

    def _record_mismatch(self, name, msg):
        with self.io_lock:
            self.stats[name]["mismatches"] += 1
            self.mismatches.append((time.time(), name, msg))
        log("DATA MISMATCH [{}]: {}".format(name, msg))

    def shared_buffered_reader(self, name, seed):
        rng = random.Random(seed)
        cold_dir = os.path.join(self.shared_fs_mnt, "cold")
        names = sorted(self.cold_hashes.keys())
        while not self.stop_event.is_set():
            fname = rng.choice(names)
            fpath = os.path.join(cold_dir, fname)
            chunk_sz = rng.choice([13 * 1024, 64 * 1024, 256 * 1024, 1024 * 1024])
            self._mark_inflight(name)
            t0 = time.time()
            try:
                fd = os.open(fpath, os.O_RDONLY)
                try:
                    # Evict this file from kernel page cache before reading so kernel readahead hits block dev!
                    os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
                    h = hashlib.sha256()
                    total = 0
                    while True:
                        b = os.read(fd, chunk_sz)
                        if not b:
                            break
                        h.update(b)
                        total += len(b)
                finally:
                    os.close(fd)
                dt = time.time() - t0
                if total != COLD_FILE_SIZE or h.hexdigest() != self.cold_hashes[fname]:
                    self._record_mismatch(name, "cold file {} len={} hash={} want={}".format(
                        fname, total, h.hexdigest()[:12], self.cold_hashes[fname][:12]
                    ))
                self._record_op(name, dt)
            except OSError as e:
                self._record_err(name, "buffered read {} errno={} ({}) dt={:.3f}s".format(
                    fname, e.errno, e.strerror, time.time() - t0
                ))
                time.sleep(0.05)

    def buffered_writer(self, name, root_dir, hash_map, seed, max_slots=16):
        rng = random.Random(seed)
        rw_dir = os.path.join(root_dir, "rw")
        seq = 0
        while not self.stop_event.is_set():
            slot = rng.randint(0, max_slots - 1)
            rel = "{}_slot_{:02d}.dat".format(name, slot)
            final_path = os.path.join(rw_dir, rel)
            tmp_path = os.path.join(rw_dir, ".{}.tmp".format(rel))
            self._mark_inflight(name)
            t0 = time.time()
            try:
                mode = rng.random()
                if mode < 0.55:
                    # Buffered unaligned write + fsync + atomic rename
                    sz = rng.choice([3333, 17 * 1024 + 511, 131 * 1024 + 7, 512 * 1024])
                    seq += 1
                    data = make_file_bytes("{}-{}-{}".format(name, slot, seq), sz)
                    digest = hashlib.sha256(data).hexdigest()
                    fd = os.open(tmp_path, os.O_CREAT | os.O_WRONLY | os.O_TRUNC, 0o644)
                    try:
                        # Write in multiple unaligned buffered chunks
                        off = 0
                        while off < len(data):
                            step = min(rng.choice([4097, 32768, 131072]), len(data) - off)
                            os.write(fd, data[off:off + step])
                            off += step
                        os.fsync(fd)
                    finally:
                        os.close(fd)
                    os.replace(tmp_path, final_path)
                    # fsync parent dir occasionally
                    if seq % 4 == 0:
                        dfd = os.open(rw_dir, os.O_RDONLY | os.O_DIRECTORY)
                        try:
                            os.fsync(dfd)
                        finally:
                            os.close(dfd)
                    with self.io_lock:
                        hash_map[rel] = digest
                elif mode < 0.75:
                    # mmap + msync buffered write
                    sz = rng.choice([16 * 1024, 64 * 1024, 256 * 1024])
                    seq += 1
                    data = make_file_bytes("{}-mmap-{}-{}".format(name, slot, seq), sz)
                    digest = hashlib.sha256(data).hexdigest()
                    fd = os.open(tmp_path, os.O_CREAT | os.O_RDWR | os.O_TRUNC, 0o644)
                    try:
                        os.ftruncate(fd, sz)
                        mm = mmap.mmap(fd, sz)
                        try:
                            addr = ctypes.addressof(ctypes.c_char.from_buffer(mm))
                            src = ctypes.create_string_buffer(data, sz)
                            # ctypes releases the Python GIL during page faults & msync!
                            libc.memcpy(addr, src, sz)
                            if libc.msync(addr, sz, MS_SYNC) != 0:
                                e = ctypes.get_errno()
                                raise OSError(e, os.strerror(e))
                        finally:
                            mm.close()
                        os.fsync(fd)
                    finally:
                        os.close(fd)
                    os.replace(tmp_path, final_path)
                    with self.io_lock:
                        hash_map[rel] = digest
                else:
                    # Buffered readback & SHA256 verify (with DONTNEED to exercise page-cache reload)
                    with self.io_lock:
                        want = hash_map.get(rel)
                    if want is None or not os.path.exists(final_path):
                        continue
                    fd = os.open(final_path, os.O_RDONLY)
                    try:
                        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
                        h = hashlib.sha256()
                        while True:
                            b = os.read(fd, 65536)
                            if not b:
                                break
                            h.update(b)
                    finally:
                        os.close(fd)
                    if h.hexdigest() != want:
                        self._record_mismatch(name, "rw file {} hash={} want={}".format(
                            rel, h.hexdigest()[:12], want[:12]
                        ))
                self._record_op(name, time.time() - t0)
            except OSError as e:
                self._record_err(name, "buffered rw {} errno={} ({}) dt={:.3f}s".format(
                    rel, e.errno, e.strerror, time.time() - t0
                ))
                time.sleep(0.05)

    def start_io_workers(self):
        specs = [
            ("sh-buf-rd-0", self.shared_buffered_reader, (101,)),
            ("sh-buf-rd-1", self.shared_buffered_reader, (102,)),
            ("sh-buf-rd-2", self.shared_buffered_reader, (103,)),
            ("sh-buf-rw-0", self.buffered_writer, (self.shared_fs_mnt, self.written_hashes, 201, 16)),
            ("sh-buf-rw-1", self.buffered_writer, (self.shared_fs_mnt, self.written_hashes, 202, 16)),
            ("loc-buf-rw-0", self.buffered_writer, (self.local_fs_mnt, self.local_hashes, 301, 16)),
            ("loc-buf-rw-1", self.buffered_writer, (self.local_fs_mnt, self.local_hashes, 302, 16)),
        ]
        now = time.time()
        for name, fn, extra_args in specs:
            self.stats[name] = {
                "ops": 0, "errs": 0, "mismatches": 0,
                "max_lat": 0.0, "last_ok": now, "in_flight_since": None,
            }
            t = threading.Thread(target=fn, args=(name,) + extra_args, name=name, daemon=True)
            t.start()
            self.workers.append(t)
        time.sleep(1.5)
        log("Baseline buffered IO running: {}".format(self.snapshot_ops()))

    def snapshot_ops(self):
        with self.io_lock:
            return {k: v["ops"] for k, v in self.stats.items()}

    def wait_all_threads_progress(self, label, timeout=20.0):
        before = self.snapshot_ops()
        deadline = time.time() + timeout
        while time.time() < deadline:
            cur = self.snapshot_ops()
            stuck = [k for k in before if cur[k] == before[k]]
            if not stuck:
                return True, []
            time.sleep(0.1)
        cur = self.snapshot_ops()
        stuck = [k for k in before if cur[k] == before[k]]
        log("STALL DETECTED after {}: stuck={}".format(label, stuck))
        return False, stuck

    def action_kill_jfs_both(self, outage_s=None):
        return self.kill_jfs_both_and_remount(
            local_op_keys=("loc-buf-rw-0", "loc-buf-rw-1"),
            outage_s=outage_s,
        )

    def verify_filesystems_and_fsck(self):
        log("Checking ext4 rw mount state (no remount-ro)...")
        sh_rw = is_mount_rw(self.shared_fs_mnt)
        loc_rw = is_mount_rw(self.local_fs_mnt)
        log("  shared_mnt rw={} local_mnt rw={}".format(sh_rw, loc_rw))

        log("Syncing & dropping page cache, then verifying 100% SHA256 of all cold + written files...")
        run_cmd(["sync"])
        with open("/proc/sys/vm/drop_caches", "w") as f:
            f.write("3\n")

        bad = 0
        # Verify all 48 cold files
        for fname, want in sorted(self.cold_hashes.items()):
            got = sha256_file(os.path.join(self.shared_fs_mnt, "cold", fname))
            if got != want:
                bad += 1
                log("VERIFY FAIL cold {}: got={} want={}".format(fname, got[:12], want[:12]))
        # Verify all committed rw files on shared_mnt
        for rel, want in sorted(self.written_hashes.items()):
            got = sha256_file(os.path.join(self.shared_fs_mnt, "rw", rel))
            if got != want:
                bad += 1
                log("VERIFY FAIL shared rw {}: got={} want={}".format(rel, got[:12], want[:12]))
        # Verify all committed rw files on local_mnt
        for rel, want in sorted(self.local_hashes.items()):
            got = sha256_file(os.path.join(self.local_fs_mnt, "rw", rel))
            if got != want:
                bad += 1
                log("VERIFY FAIL local rw {}: got={} want={}".format(rel, got[:12], want[:12]))
        log("  Verified {} cold + {} shared-rw + {} local-rw files: bad={}".format(
            len(self.cold_hashes), len(self.written_hashes), len(self.local_hashes), bad
        ))

        # Unmount and run e2fsck -fn on both block devices!
        run_cmd(["umount", self.shared_fs_mnt])
        run_cmd(["umount", self.local_fs_mnt])
        p_sh = run_cmd(["e2fsck", "-fn", self.shared_dev], check=False)
        p_loc = run_cmd(["e2fsck", "-fn", self.local_dev], check=False)
        log("  e2fsck shared_dev ({}): rc={}".format(self.shared_dev, p_sh.returncode))
        if p_sh.returncode != 0:
            log("  e2fsck shared stdout/stderr:\n{}\n{}".format(p_sh.stdout, p_sh.stderr))
        log("  e2fsck local_dev ({}): rc={}".format(self.local_dev, p_loc.returncode))
        if p_loc.returncode != 0:
            log("  e2fsck local stdout/stderr:\n{}\n{}".format(p_loc.stdout, p_loc.stderr))

        # Check new dmesg lines (by monotonic timestamp) for any EXT4 or block I/O errors
        out = subprocess.check_output(["dmesg"], universal_newlines=True).splitlines()
        new_lines = []
        for line in out:
            if line.startswith("[") and "]" in line:
                try:
                    if float(line[1:line.index("]")].strip()) > self.dmesg_start_ts:
                        new_lines.append(line)
                except ValueError:
                    pass
        bad_dmesg = []
        ra_aborts = 0
        for l in new_lines:
            if any(k in l for k in ["EXT4-fs error", "Remounting filesystem read-only", "Buffer I/O error", "I/O error, dev"]):
                # Linux nvme-tcp intentionally aborts speculative readahead BIOs marked
                # REQ_RAHEAD|REQ_FAILFAST_MASK (flags 0x80700) on socket drop; demand reads retry.
                if self.frontend == "nvme" and "op 0x0:(READ) flags 0x80700" in l:
                    ra_aborts += 1
                else:
                    bad_dmesg.append(l)
        if bad_dmesg:
            log("  BAD DMESG LINES ({}):".format(len(bad_dmesg)))
            for l in bad_dmesg[:10]:
                log("    " + l)
        else:
            log("  dmesg check: 0 EXT4/block I/O errors in {} new kernel log lines (nvme_rahead_aborts={})".format(
                len(new_lines), ra_aborts
            ))

        return sh_rw and loc_rw and bad == 0 and p_sh.returncode == 0 and p_loc.returncode == 0 and len(bad_dmesg) == 0

    def run(self):
        failed = False
        phase_results = []
        try:
            self.setup_dirs()
            self.format_jfs()
            self.mount_jfs()
            self.prepare_filesystems()
            self.dmesg_start_ts = latest_dmesg_ts()
            self.start_io_workers()

            log("========== PHASE 1: JuiceFS worker SIGKILL (x4) ==========")
            p1_ok = True
            for i in range(4):
                self.action_kill_jfs_worker()
                ok, _ = self.wait_all_threads_progress("p1-r{}".format(i + 1))
                p1_ok = p1_ok and ok
                time.sleep(self.rng.uniform(0.8, 1.5))
            phase_results.append(("Phase 1: JFS worker SIGKILL (x4)", p1_ok))

            log("========== PHASE 2: JuiceFS supervisor SIGKILL (x2) ==========")
            p2_ok = True
            for i in range(2):
                self.action_kill_jfs_supervisor()
                ok, _ = self.wait_all_threads_progress("p2-r{}".format(i + 1))
                p2_ok = p2_ok and ok
                time.sleep(1.0)
            phase_results.append(("Phase 2: JFS supervisor SIGKILL (x2)", p2_ok))

            log("========== PHASE 3: JuiceFS full crash + remount (x3) ==========")
            p3_ok = True
            local_ops = []
            for i in range(3):
                ld = self.action_kill_jfs_both()
                local_ops.append(ld)
                ok, _ = self.wait_all_threads_progress("p3-r{}".format(i + 1))
                p3_ok = p3_ok and ok
                time.sleep(1.0)
            phase_results.append(("Phase 3: JFS full crash + remount (x3), local_buf_ops={}".format(local_ops), p3_ok and all(x > 0 for x in local_ops)))

            log("========== PHASE 4: cubestord SIGKILL + restart (x3) ==========")
            p4_ok = True
            for i in range(3):
                self.action_kill_cubestord()
                ok, _ = self.wait_all_threads_progress("p4-r{}".format(i + 1))
                p4_ok = p4_ok and ok
                time.sleep(1.0)
            phase_results.append(("Phase 4: cubestord SIGKILL + restart (x3)", p4_ok))

            log("========== PHASE 5: FULL RANDOM CHAOS (12 events) ==========")
            p5_ok = True
            actions = ["jfs_worker", "jfs_supervisor", "jfs_both", "cubestord", "combo"]
            for i in range(12):
                act = self.rng.choice(actions)
                log("--- Random event {}/12: {} ---".format(i + 1, act))
                if act == "jfs_worker":
                    self.action_kill_jfs_worker()
                elif act == "jfs_supervisor":
                    self.action_kill_jfs_supervisor()
                elif act == "jfs_both":
                    self.action_kill_jfs_both()
                elif act == "cubestord":
                    self.action_kill_cubestord()
                elif act == "combo":
                    self.action_kill_combo()
                ok, _ = self.wait_all_threads_progress("p5-ev{}-{}".format(i + 1, act))
                p5_ok = p5_ok and ok
                time.sleep(self.rng.uniform(1.0, 2.0))
            phase_results.append(("Phase 5: Full random chaos (12 events)", p5_ok))

            self.stop_event.set()
            for t in self.workers:
                t.join(timeout=20)

            fs_ok = self.verify_filesystems_and_fsck()
            phase_results.append(("Final buffered SHA256 + ext4 rw + e2fsck -fn + dmesg", fs_ok))

            log("================ BUFFERED SUMMARY (frontend={}, shared-cache={}) ================".format(
                self.frontend, self.shared_cache
            ))
            for title, ok in phase_results:
                log("  [{}] {}".format("PASS" if ok else "FAIL", title))
            with self.io_lock:
                for k, st in sorted(self.stats.items()):
                    log("  worker {:13s}: ops={:6d} errs={} mismatches={} max_lat={:.3f}s".format(
                        k, st["ops"], st["errs"], st["mismatches"], st["max_lat"]
                    ))
            log("  TOTAL IO errors={} data_mismatches={}".format(len(self.errors), len(self.mismatches)))
            if len(self.errors) > 0 or len(self.mismatches) > 0 or not all(ok for _, ok in phase_results):
                failed = True
        except Exception as e:
            failed = True
            log("FATAL EXCEPTION: {}".format(e))
            import traceback
            traceback.print_exc()
        finally:
            self.stop_event.set()
            for t in self.workers:
                t.join(timeout=5)
            try:
                if not get_mount_info(self.jfs_mnt):
                    self.mount_jfs()
            except Exception:
                pass
            try:
                if not self.cubestord_proc or self.cubestord_proc.poll() is not None:
                    self.start_cubestord()
            except Exception:
                pass
            for m in [self.prep_fs_mnt, self.shared_fs_mnt, self.local_fs_mnt]:
                if get_mount_info(m):
                    subprocess.run(["umount", m], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            self.detach_dev(self.shared_dev)
            self.detach_dev(self.local_dev)
            self.stop_cubestord(sig=signal.SIGTERM)
            self.cleanup_jfs()
            if failed:
                log("Keeping logs/workdir for inspection: {}".format(self.base_dir))
            else:
                shutil.rmtree(self.base_dir, ignore_errors=True)
        return 0 if not failed else 1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--frontend", choices=["ublk", "nvme"], default="ublk")
    ap.add_argument("--port", type=int, default=20810)
    ap.add_argument("--seed", type=int, default=20261229)
    ap.add_argument("--shared-cache", choices=["off", "all"], default="all")
    add_common_args(ap)
    args = ap.parse_args()

    bins = resolve_bins(args.cubestord_bin, args.cubestorcli_bin, args.juicefs_bin)
    if args.work_root:
        os.makedirs(args.work_root, exist_ok=True)
    base_dir = tempfile.mkdtemp(prefix="jfs-bufchaos-{}-".format(args.frontend), dir=args.work_root)
    log("Starting BUFFERED IO + ext4 chaos test: frontend={} port={} shared_cache={} seed={} dir={}".format(
        args.frontend, args.port, args.shared_cache, args.seed, base_dir
    ))
    h = BufferedChaosHarness(args.frontend, base_dir, args.port, args.seed, bins, shared_cache=args.shared_cache)
    sys.exit(h.run())


if __name__ == "__main__":
    main()
