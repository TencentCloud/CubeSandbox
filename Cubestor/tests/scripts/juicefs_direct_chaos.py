#!/usr/bin/env python3
import argparse
import ctypes
import errno
import hashlib
import mmap
import os
import random
import shutil
import signal
import struct
import subprocess
import sys
import tempfile
import threading
import time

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

BLOCK_SIZE = 4096
SHARED_READ_BLOCKS = 4096   # default 16 MiB (overridable via --shared-read-mb)
SHARED_WRITE_BLOCKS = 4096  # 16 MiB -> local COW writes
LOCAL_BLOCKS = 4096         # 16 MiB -> pure local volume
LOCAL_TOTAL_MB = 16

MAGIC = 0x435542454A465331  # "CUBEJFS1"

libc = ctypes.CDLL("libc.so.6", use_errno=True)
libc.pread.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_longlong]
libc.pread.restype = ctypes.c_ssize_t
libc.pwrite.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_longlong]
libc.pwrite.restype = ctypes.c_ssize_t


def log(msg):
    ts = time.strftime("%H:%M:%S")
    ms = int((time.time() % 1) * 1000)
    print("[{}.{:03d}] {}".format(ts, ms, msg), flush=True)


def make_block(vol_tag, blk_idx, gen):
    """Deterministic 4096-byte pattern with header + hash-derived body."""
    hdr = struct.pack("<QQQQ", MAGIC, vol_tag, blk_idx, gen)
    # 32-byte header repeated 128 times = 4096 bytes, fast and unique per (vol, blk, gen)
    h = hashlib.blake2b(hdr, digest_size=32).digest()
    return (hdr + h) * 64


def verify_block(data, vol_tag, blk_idx, allowed_gens):
    if len(data) != BLOCK_SIZE:
        return False, "short read len={}".format(len(data))
    magic, vtag, bidx, gen = struct.unpack("<QQQQ", data[:32])
    if magic != MAGIC or vtag != vol_tag or bidx != blk_idx or gen not in allowed_gens:
        return False, "header mismatch got=({:#x},{},{},{}) want_tag={} want_blk={} allowed_gens={}".format(
            magic, vtag, bidx, gen, vol_tag, blk_idx, allowed_gens
        )
    expected = make_block(vol_tag, blk_idx, gen)
    if data != expected:
        return False, "payload corruption at blk={} gen={}".format(blk_idx, gen)
    return True, None


def pread_direct(fd, buf, buf_addr, length, offset):
    n = libc.pread(fd, buf_addr, length, offset)
    if n < 0:
        e = ctypes.get_errno()
        raise OSError(e, os.strerror(e))
    return buf[:n]


def pwrite_direct(fd, buf, buf_addr, data, offset):
    buf[:len(data)] = data
    n = libc.pwrite(fd, buf_addr, len(data), offset)
    if n < 0:
        e = ctypes.get_errno()
        raise OSError(e, os.strerror(e))
    return n


def run_cmd(cmd, check=True, timeout=30):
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
    """Return list of (mnt_id, dev, fstype) for exact mountpoint."""
    res = []
    with open("/proc/self/mountinfo", "r") as f:
        for line in f:
            parts = line.split()
            if len(parts) >= 5 and parts[4] == mnt_path:
                sep = parts.index("-")
                fstype = parts[sep + 1]
                res.append((parts[0], parts[2], fstype))
    return res


def find_jfs_pids(mnt_path, known_sup=None):
    """Find (supervisor_pid, worker_pid, all_pids) for our specific mount path."""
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
            # Orphan worker (when supervisor was killed)
            wrk = pid
    return sup, wrk, [p for p, _, _ in matches]


def proc_alive(pid):
    if pid is None:
        return False
    try:
        os.kill(pid, 0)
        with open("/proc/{}/stat".format(pid)) as f:
            st = f.read().split()
            if len(st) > 2 and st[2] == "Z":
                return False
        return True
    except OSError:
        return False


class ChaosHarness:
    def __init__(self, frontend, base_dir, port, seed, keep_on_fail=True, drop_caches=False, shared_cache="off", shared_read_mb=16):
        self.frontend = frontend
        self.base_dir = base_dir
        self.port = port
        self.rng = random.Random(seed)
        self.keep_on_fail = keep_on_fail
        self.drop_caches = drop_caches
        self.shared_cache = shared_cache
        self.shared_read_blocks = shared_read_mb * 256
        self.shared_total_mb = shared_read_mb + 16
        self.cold_cursor_lock = threading.Lock()
        self.cold_cursor = 0

        self.meta_url = "sqlite3://{}/jfs-meta.db".format(base_dir)
        self.jfs_obj = os.path.join(base_dir, "jfs-obj")
        self.jfs_mnt = os.path.join(base_dir, "jfs-mnt")
        self.jfs_cache = os.path.join(base_dir, "jfs-cache")
        self.jfs_log = os.path.join(base_dir, "juicefs.log")
        self.jfs_metrics_port = port + 1000

        self.prep_local = os.path.join(base_dir, "prep-local")
        self.local_dir = os.path.join(base_dir, "local")
        self.ctl_sock = os.path.join(base_dir, "cubestord.ctl")
        self.pidfile = os.path.join(base_dir, "cubestord.pid")
        self.cubestor_log = os.path.join(base_dir, "cubestord.log")
        self.cubestor_conf = os.path.join(base_dir, "cubestord.conf")
        self.listen = "127.0.0.1:{}".format(port)

        self.cubestord_proc = None
        self.shared_dev = None
        self.local_dev = None

        self.stop_event = threading.Event()
        self.io_lock = threading.Lock()
        self.errors = []
        self.mismatches = []
        self.stats = {}  # thread_name -> dict
        self.shared_write_gens = {i: {0} for i in range(self.shared_read_blocks, self.shared_read_blocks + SHARED_WRITE_BLOCKS)}
        self.shared_write_locks = {i: threading.Lock() for i in range(self.shared_read_blocks, self.shared_read_blocks + SHARED_WRITE_BLOCKS)}
        self.local_gens = {i: {1} for i in range(LOCAL_BLOCKS)}
        self.local_locks = {i: threading.Lock() for i in range(LOCAL_BLOCKS)}
        self.workers = []

    def setup_dirs(self):
        for d in [self.jfs_obj, self.jfs_mnt, self.jfs_cache, self.prep_local, self.local_dir]:
            os.makedirs(d, exist_ok=True)

    def format_jfs(self):
        log("Formatting JuiceFS volume at {}".format(self.meta_url))
        run_cmd([
            JUICEFS_BIN, "format", self.meta_url, "chaosvol",
            "--storage", "file", "--bucket", self.jfs_obj,
        ])

    def mount_jfs(self):
        # Detach any stale mount first (and abort its FUSE conn so a leaked child like `df` cannot pin it)
        old_mi = get_mount_info(self.jfs_mnt)
        if old_mi:
            for _, dev, fstype in old_mi:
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
                log("JuiceFS mounted: mountinfo={} sup={} wrk={}".format(mi, sup, wrk))
                return
            time.sleep(0.1)
        raise RuntimeError("JuiceFS mount did not become ready")

    def write_conf(self, local_dir, shared_cache="off"):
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

    def wait_cubestord_ready(self, timeout=15.0):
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
        raise RuntimeError("cubestord did not create control socket {}".format(self.ctl_sock))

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
        try:
            run_cmd([CUBESTORCLI_BIN, "-c", self.cubestor_conf, "detach", "--device", dev], check=False, timeout=20)
        except Exception as e:
            log("WARN detach {} failed: {}".format(dev, e))

    def prepare_volumes(self):
        # Step 1: Create base_vol in prep_local, populate read region + write region, sync to JuiceFS!
        self.write_conf(self.prep_local, shared_cache="off")
        log("Creating base_vol ({} MiB, --verify) in prep_local".format(self.shared_total_mb))
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "create", "--name", "base_vol", "--size", "{}M".format(self.shared_total_mb), "--verify",
        ])
        self.start_cubestord()
        base_dev = self.attach_vol("base_vol")
        total = self.shared_read_blocks + SHARED_WRITE_BLOCKS
        log("Populating base_vol on {} ({} blocks)...".format(base_dev, total))
        fd = os.open(base_dev, os.O_RDWR | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE * 256)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        try:
            for start in range(0, total, 256):
                cnt = min(256, total - start)
                chunk = b"".join(make_block(1, b, 0) for b in range(start, start + cnt))
                n = pwrite_direct(fd, buf, buf_addr, chunk, start * BLOCK_SIZE)
                if n != len(chunk):
                    raise RuntimeError("short write during base_vol populate")
            os.fsync(fd)
        finally:
            buf.close()
            os.close(fd)
        self.detach_dev(base_dev)
        self.stop_cubestord()

        log("Syncing base_vol to JuiceFS shared dir ({})...".format(self.jfs_mnt))
        run_cmd([CUBESTORCLI_BIN, "-c", self.cubestor_conf, "sync", "--name", "base_vol"], timeout=120)

        # Step 2: Switch to clean self.local_dir with configured shared_cache
        self.write_conf(self.local_dir, shared_cache=self.shared_cache)
        log("Cloning base_vol -> shared_vol in clean local_dir (shared-cache={})".format(self.shared_cache))
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "clone", "base_vol", "shared_vol", "--follow", "true",
        ])

        log("Creating local_vol ({} MiB, --verify) in clean local_dir".format(LOCAL_TOTAL_MB))
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
            "create", "--name", "local_vol", "--size", "{}M".format(LOCAL_TOTAL_MB), "--verify",
        ])

        self.start_cubestord()
        self.shared_dev = self.attach_vol("shared_vol")
        self.local_dev = self.attach_vol("local_vol")
        log("Attached shared_vol={} local_vol={}".format(self.shared_dev, self.local_dev))

        # Populate local_vol completely locally (gen=1)
        log("Populating local_vol on {} ({} blocks)...".format(self.local_dev, LOCAL_BLOCKS))
        fd = os.open(self.local_dev, os.O_RDWR | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE * 64)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        try:
            for start in range(0, LOCAL_BLOCKS, 64):
                chunk = b"".join(make_block(2, b, 1) for b in range(start, start + 64))
                n = pwrite_direct(fd, buf, buf_addr, chunk, start * BLOCK_SIZE)
                if n != len(chunk):
                    raise RuntimeError("short write during local_vol populate")
            os.fsync(fd)
        finally:
            buf.close()
            os.close(fd)
        log("Volume preparation complete!")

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

    def shared_reader_worker(self, name, seed):
        rng = random.Random(seed)
        fd = os.open(self.shared_dev, os.O_RDONLY | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE * 8)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        try:
            while not self.stop_event.is_set():
                count = rng.choice([1, 1, 2, 4, 8])
                # In shared-cache=all mode, pace fresh cold-cursor reads (30%) alongside
                # random re-reads of cached+uncached blocks (70%) so both copy-up fills
                # AND cached-page verification stay active across all 5 chaos phases.
                if self.shared_cache == "all" and rng.random() < 0.35:
                    with self.cold_cursor_lock:
                        blk = self.cold_cursor % (self.shared_read_blocks - count)
                        self.cold_cursor = (self.cold_cursor + count) % (self.shared_read_blocks - 8)
                else:
                    blk = rng.randint(0, self.shared_read_blocks - count)
                self._mark_inflight(name)
                t0 = time.time()
                try:
                    data = pread_direct(fd, buf, buf_addr, count * BLOCK_SIZE, blk * BLOCK_SIZE)
                except OSError as e:
                    self._record_err(name, "pread blk={} count={} errno={} ({}) dt={:.3f}s".format(
                        blk, count, e.errno, e.strerror, time.time() - t0
                    ))
                    time.sleep(0.05)
                    continue
                dt = time.time() - t0
                if len(data) != count * BLOCK_SIZE:
                    self._record_mismatch(name, "short pread blk={} got={} want={}".format(blk, len(data), count * BLOCK_SIZE))
                else:
                    for i in range(count):
                        ok, reason = verify_block(data[i * BLOCK_SIZE:(i + 1) * BLOCK_SIZE], 1, blk + i, {0})
                        if not ok:
                            self._record_mismatch(name, reason)
                            break
                self._record_op(name, dt)
        finally:
            buf.close()
            os.close(fd)

    def shared_writer_worker(self, name, seed):
        rng = random.Random(seed)
        fd = os.open(self.shared_dev, os.O_RDWR | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        next_gen = 1
        try:
            while not self.stop_event.is_set():
                blk = rng.randint(self.shared_read_blocks, self.shared_read_blocks + SHARED_WRITE_BLOCKS - 1)
                lk = self.shared_write_locks[blk]
                with lk:
                    if rng.random() < 0.5:
                        gen = next_gen
                        next_gen += 1
                        payload = make_block(1, blk, gen)
                        # Before write finishes, either previous committed gen or new gen is valid if crash reissues
                        self.shared_write_gens[blk].add(gen)
                        self._mark_inflight(name)
                        t0 = time.time()
                        try:
                            n = pwrite_direct(fd, buf, buf_addr, payload, blk * BLOCK_SIZE)
                            if n != BLOCK_SIZE:
                                self._record_err(name, "short pwrite blk={} n={}".format(blk, n))
                                continue
                        except OSError as e:
                            self._record_err(name, "pwrite blk={} errno={} ({}) dt={:.3f}s".format(
                                blk, e.errno, e.strerror, time.time() - t0
                            ))
                            time.sleep(0.05)
                            continue
                        # Write succeeded -> only new gen is valid now
                        self.shared_write_gens[blk] = {gen}
                        self._record_op(name, time.time() - t0)
                    else:
                        allowed = set(self.shared_write_gens[blk])
                        self._mark_inflight(name)
                        t0 = time.time()
                        try:
                            data = pread_direct(fd, buf, buf_addr, BLOCK_SIZE, blk * BLOCK_SIZE)
                        except OSError as e:
                            self._record_err(name, "pread-w blk={} errno={} ({}) dt={:.3f}s".format(
                                blk, e.errno, e.strerror, time.time() - t0
                            ))
                            time.sleep(0.05)
                            continue
                        ok, reason = verify_block(data, 1, blk, allowed)
                        if not ok:
                            self._record_mismatch(name, reason)
                        self._record_op(name, time.time() - t0)
        finally:
            buf.close()
            os.close(fd)

    def local_worker(self, name, seed):
        rng = random.Random(seed)
        fd = os.open(self.local_dev, os.O_RDWR | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        next_gen = 1000 * (seed % 100) + 2
        try:
            while not self.stop_event.is_set():
                blk = rng.randint(0, LOCAL_BLOCKS - 1)
                lk = self.local_locks[blk]
                with lk:
                    if rng.random() < 0.3:
                        gen = next_gen
                        next_gen += 1
                        payload = make_block(2, blk, gen)
                        self.local_gens[blk].add(gen)
                        self._mark_inflight(name)
                        t0 = time.time()
                        try:
                            n = pwrite_direct(fd, buf, buf_addr, payload, blk * BLOCK_SIZE)
                            if n != BLOCK_SIZE:
                                self._record_err(name, "short pwrite local blk={}".format(blk))
                                continue
                        except OSError as e:
                            self._record_err(name, "pwrite local blk={} errno={} ({})".format(blk, e.errno, e.strerror))
                            time.sleep(0.05)
                            continue
                        self.local_gens[blk] = {gen}
                        self._record_op(name, time.time() - t0)
                    else:
                        allowed = set(self.local_gens[blk])
                        self._mark_inflight(name)
                        t0 = time.time()
                        try:
                            data = pread_direct(fd, buf, buf_addr, BLOCK_SIZE, blk * BLOCK_SIZE)
                        except OSError as e:
                            self._record_err(name, "pread local blk={} errno={} ({})".format(blk, e.errno, e.strerror))
                            time.sleep(0.05)
                            continue
                        ok, reason = verify_block(data, 2, blk, allowed)
                        if not ok:
                            self._record_mismatch(name, reason)
                        self._record_op(name, time.time() - t0)
        finally:
            buf.close()
            os.close(fd)

    def _drop_caches_now(self):
        if self.drop_caches:
            try:
                with open("/proc/sys/vm/drop_caches", "w") as f:
                    f.write("1\n")
            except OSError:
                pass

    def _drop_caches_loop(self):
        while not self.stop_event.is_set():
            self._drop_caches_now()
            time.sleep(0.2)

    def start_io_workers(self):
        specs = [
            ("shared-rd-0", self.shared_reader_worker, 101),
            ("shared-rd-1", self.shared_reader_worker, 102),
            ("shared-rd-2", self.shared_reader_worker, 103),
            ("shared-rw-0", self.shared_writer_worker, 201),
            ("local-rw-0", self.local_worker, 301),
            ("local-rw-1", self.local_worker, 302),
        ]
        now = time.time()
        for name, fn, sd in specs:
            self.stats[name] = {
                "ops": 0, "errs": 0, "mismatches": 0,
                "max_lat": 0.0, "last_ok": now, "in_flight_since": None,
            }
            t = threading.Thread(target=fn, args=(name, sd), name=name, daemon=True)
            t.start()
            self.workers.append(t)
        if self.drop_caches:
            dc = threading.Thread(target=self._drop_caches_loop, name="drop-caches", daemon=True)
            dc.start()
            self.workers.append(dc)
        time.sleep(1.0)
        log("Baseline IO running (drop_caches={}): {}".format(self.drop_caches, self.snapshot_ops()))

    def snapshot_ops(self):
        with self.io_lock:
            return {k: v["ops"] for k, v in self.stats.items()}

    def wait_all_threads_progress(self, label, timeout=15.0):
        """Wait until EVERY single IO worker completes >= 1 new IO after a fault."""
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
        log("STALL DETECTED after {}: stuck threads = {}".format(label, stuck))
        with self.io_lock:
            for k in stuck:
                st = self.stats[k]
                in_f = time.time() - st["in_flight_since"] if st["in_flight_since"] else 0.0
                log("  thread {}: ops={} errs={} in_flight_for={:.2f}s".format(k, st["ops"], st["errs"], in_f))
        return False, stuck

    def ensure_jfs_healthy(self):
        sup, wrk, all_p = find_jfs_pids(self.jfs_mnt)
        mi = get_mount_info(self.jfs_mnt)
        if not wrk or not mi:
            log("External watchdog: remounting JuiceFS (sup={} wrk={} mi={})".format(sup, wrk, mi))
            for p in all_p:
                try:
                    os.kill(p, signal.SIGKILL)
                except OSError:
                    pass
            time.sleep(0.2)
            self.mount_jfs()
        elif not sup:
            # Worker is alive as orphan, supervisor died. To restore supervisor protection,
            # external watchdog can leave it alone or force full remount when needed.
            pass

    def action_kill_jfs_worker(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not wrk:
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            # If supervisor was killed in a prior step, killing orphan worker causes full outage -> remount
            log("CHAOS: kill -9 orphan JuiceFS worker pid={} (no supervisor -> expect ENOTCONN & remount)".format(wrk))
            os.kill(wrk, signal.SIGKILL)
            time.sleep(self.rng.uniform(1.0, 2.0))
            self.mount_jfs()
            return "jfs_orphan_worker_remount"
        mi_before = get_mount_info(self.jfs_mnt)
        log("CHAOS: kill -9 JuiceFS worker pid={} (supervisor pid={} stays alive, mi={})".format(wrk, sup, mi_before))
        os.kill(wrk, signal.SIGKILL)
        # Wait for supervisor to respawn a new worker
        for _ in range(80):
            sup2, wrk2, _ = find_jfs_pids(self.jfs_mnt, known_sup=sup)
            if wrk2 and wrk2 != wrk:
                log("  JuiceFS supervisor {} respawned new worker {} (mi={})".format(sup2, wrk2, get_mount_info(self.jfs_mnt)))
                break
            time.sleep(0.1)
        return "jfs_worker"

    def action_kill_jfs_supervisor(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            log("CHAOS: supervisor already absent (orphan wrk={}), skipping to full remount first".format(wrk))
            if wrk:
                os.kill(wrk, signal.SIGKILL)
            time.sleep(1.0)
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        log("CHAOS: kill -9 JuiceFS supervisor pid={} (worker pid={} stays alive)".format(sup, wrk))
        os.kill(sup, signal.SIGKILL)
        time.sleep(0.5)
        sup2, wrk2, _ = find_jfs_pids(self.jfs_mnt)
        log("  After supervisor kill: sup={} wrk={} (orphan alive={})".format(sup2, wrk2, proc_alive(wrk2)))
        return "jfs_supervisor"

    def action_kill_jfs_both(self, outage_s=None):
        sup, wrk, all_p = find_jfs_pids(self.jfs_mnt)
        mi_before = get_mount_info(self.jfs_mnt)
        if outage_s is None:
            outage_s = self.rng.uniform(1.5, 2.5)
        log("CHAOS: kill -9 BOTH JuiceFS sup={} wrk={} (all={}) outage={:.2f}s mi_before={}".format(
            sup, wrk, all_p, outage_s, mi_before
        ))
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        # Measure local_vol progress DURING the JuiceFS outage!
        local_before = self.snapshot_ops()
        time.sleep(outage_s)
        local_during = self.snapshot_ops()
        local_delta = (local_during["local-rw-0"] - local_before["local-rw-0"]) + (
            local_during["local-rw-1"] - local_before["local-rw-1"]
        )
        log("  During {:.2f}s JuiceFS outage: local_vol completed {} IOs (shared_rd delta={})".format(
            outage_s,
            local_delta,
            sum(local_during[k] - local_before[k] for k in ["shared-rd-0", "shared-rd-1", "shared-rd-2"]),
        ))
        self.mount_jfs()
        return "jfs_both", local_delta

    def action_kill_cubestord(self, outage_s=None):
        if outage_s is None:
            outage_s = self.rng.uniform(0.5, 1.5)
        pid = self.cubestord_proc.pid if self.cubestord_proc else None
        log("CHAOS: kill -9 cubestord pid={} outage={:.2f}s".format(pid, outage_s))
        self.stop_cubestord(sig=signal.SIGKILL)
        time.sleep(outage_s)
        self.start_cubestord()
        return "cubestord"

    def action_kill_combo(self):
        sup, wrk, all_p = find_jfs_pids(self.jfs_mnt)
        cpid = self.cubestord_proc.pid if self.cubestord_proc else None
        outage_c = self.rng.uniform(0.5, 1.2)
        outage_j = self.rng.uniform(1.5, 2.5)
        log("CHAOS: COMBO kill -9 cubestord={} AND JuiceFS={} (outage_c={:.2f}s, outage_j={:.2f}s)".format(
            cpid, all_p, outage_c, outage_j
        ))
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        self.stop_cubestord(sig=signal.SIGKILL)
        # Spawn cubestord BEFORE JuiceFS is back (hardest ordering: cubestord boots into stale ENOTCONN mount!)
        time.sleep(outage_c)
        new_pid = self.spawn_cubestord()
        log("  cubestord spawned pid={} while JuiceFS is STILL DOWN (stale mount)".format(new_pid))
        time.sleep(max(0.4, outage_j - outage_c))
        self.mount_jfs()
        self.wait_cubestord_ready(timeout=15.0)
        return "combo_jfs_and_cubestord"

    def dump_diagnostics(self):
        log("=== DIAGNOSTICS DUMP ===")
        sup, wrk, all_p = find_jfs_pids(self.jfs_mnt)
        log("JFS pids: sup={} wrk={} all={}".format(sup, wrk, all_p))
        log("mountinfo: {}".format(get_mount_info(self.jfs_mnt)))
        if os.path.exists(self.jfs_log):
            log("--- tail juicefs.log ---")
            with open(self.jfs_log) as f:
                for line in f.readlines()[-25:]:
                    print("  JFS: " + line.rstrip(), flush=True)
        if os.path.exists(self.cubestor_log):
            log("--- tail cubestord.log ---")
            with open(self.cubestor_log) as f:
                for line in f.readlines()[-35:]:
                    print("  CSD: " + line.rstrip(), flush=True)
        # Check kernel stack of stuck python threads & cubestord threads
        for label, pid in [("harness", os.getpid()), ("cubestord", self.cubestord_proc.pid if self.cubestord_proc else None)]:
            if not pid or not proc_alive(pid):
                continue
            task_dir = "/proc/{}/task".format(pid)
            try:
                for tid in os.listdir(task_dir):
                    with open("{}/{}/stat".format(task_dir, tid)) as f:
                        st = f.read().split()
                    if len(st) > 2 and st[2] == "D":
                        with open("{}/{}/stack".format(task_dir, tid)) as f:
                            stk = f.read().strip().replace("\n", " | ")
                        log("  D-state thread {} tid={}: {}".format(label, tid, stk[:300]))
            except OSError:
                pass

    def full_verify(self):
        log("Running final full-volume O_DIRECT data verification...")
        # Verify all 4096 shared_read blocks + 4096 shared_write blocks
        fd = os.open(self.shared_dev, os.O_RDONLY | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE * 64)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        bad = 0
        try:
            for start in range(0, self.shared_read_blocks + SHARED_WRITE_BLOCKS, 64):
                cnt = min(64, self.shared_read_blocks + SHARED_WRITE_BLOCKS - start)
                data = pread_direct(fd, buf, buf_addr, BLOCK_SIZE * cnt, start * BLOCK_SIZE)
                for i in range(cnt):
                    blk = start + i
                    allowed = {0} if blk < self.shared_read_blocks else self.shared_write_gens[blk]
                    ok, reason = verify_block(data[i * BLOCK_SIZE:(i + 1) * BLOCK_SIZE], 1, blk, allowed)
                    if not ok:
                        bad += 1
                        if bad <= 5:
                            log("FINAL VERIFY FAIL shared_vol blk={}: {}".format(blk, reason))
        finally:
            buf.close()
            os.close(fd)

        fd = os.open(self.local_dev, os.O_RDONLY | os.O_DIRECT)
        buf = mmap.mmap(-1, BLOCK_SIZE * 64)
        buf_addr = ctypes.addressof(ctypes.c_char.from_buffer(buf))
        try:
            for start in range(0, LOCAL_BLOCKS, 64):
                data = pread_direct(fd, buf, buf_addr, BLOCK_SIZE * 64, start * BLOCK_SIZE)
                for i in range(64):
                    blk = start + i
                    ok, reason = verify_block(data[i * BLOCK_SIZE:(i + 1) * BLOCK_SIZE], 2, blk, self.local_gens[blk])
                    if not ok:
                        bad += 1
                        if bad <= 5:
                            log("FINAL VERIFY FAIL local_vol blk={}: {}".format(blk, reason))
        finally:
            buf.close()
            os.close(fd)
        log("Final full-volume verification finished: bad_blocks={}".format(bad))
        return bad == 0

    def run(self):
        failed = False
        phase_results = []
        try:
            self.setup_dirs()
            self.format_jfs()
            self.mount_jfs()
            self.prepare_volumes()
            self.start_io_workers()

            # Phase 1: JuiceFS worker-only kills (x4)
            log("========== PHASE 1: JuiceFS worker SIGKILL (x4) ==========")
            p1_ok = True
            for i in range(4):
                self.action_kill_jfs_worker()
                ok, stuck = self.wait_all_threads_progress("phase1-round{}".format(i + 1), timeout=15.0)
                if not ok:
                    p1_ok = False
                    self.dump_diagnostics()
                    # Recover by killing supervisor + full remount so remaining phases can still run
                    log("  Recovering from Phase 1 stall via full JuiceFS remount...")
                    self.action_kill_jfs_both(outage_s=0.5)
                    ok2, _ = self.wait_all_threads_progress("phase1-forced-remount", timeout=15.0)
                    log("  After forced full remount: recovered={}".format(ok2))
                    if not ok2:
                        raise RuntimeError("Unrecoverable hang after Phase 1")
                time.sleep(self.rng.uniform(0.8, 1.5))
            phase_results.append(("Phase 1: JFS worker-only SIGKILL (x4)", p1_ok))

            # Phase 2: JuiceFS supervisor-only kills (x2)
            log("========== PHASE 2: JuiceFS supervisor SIGKILL (x2) ==========")
            p2_ok = True
            for i in range(2):
                self.action_kill_jfs_supervisor()
                ok, _ = self.wait_all_threads_progress("phase2-round{}".format(i + 1), timeout=10.0)
                if not ok:
                    p2_ok = False
                    self.dump_diagnostics()
                time.sleep(1.0)
            phase_results.append(("Phase 2: JFS supervisor-only SIGKILL (x2)", p2_ok))

            # Phase 3: JuiceFS BOTH supervisor+worker SIGKILL -> real ENOTCONN + remount (x3)
            log("========== PHASE 3: JuiceFS supervisor+worker SIGKILL + remount (x3) ==========")
            p3_ok = True
            local_outage_ios = []
            for i in range(3):
                _, ldelta = self.action_kill_jfs_both(outage_s=self.rng.uniform(1.8, 2.5))
                local_outage_ios.append(ldelta)
                ok, _ = self.wait_all_threads_progress("phase3-round{}".format(i + 1), timeout=15.0)
                if not ok:
                    p3_ok = False
                    self.dump_diagnostics()
                time.sleep(1.0)
            log("Phase 3 local_vol IOs during JuiceFS outages: {}".format(local_outage_ios))
            phase_results.append(("Phase 3: JFS full crash + remount (x3), local_ios={}".format(local_outage_ios), p3_ok and all(x > 0 for x in local_outage_ios)))

            # Phase 4: cubestord SIGKILL + restart (x3)
            log("========== PHASE 4: cubestord SIGKILL + restart (x3) ==========")
            p4_ok = True
            for i in range(3):
                self.action_kill_cubestord(outage_s=self.rng.uniform(0.5, 1.5))
                ok, _ = self.wait_all_threads_progress("phase4-round{}".format(i + 1), timeout=15.0)
                if not ok:
                    p4_ok = False
                    self.dump_diagnostics()
                time.sleep(1.0)
            phase_results.append(("Phase 4: cubestord SIGKILL + restart (x3)", p4_ok))

            # Phase 5: FULL RANDOM CHAOS (12 random events)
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

                ok, _ = self.wait_all_threads_progress("phase5-ev{}-{}".format(i + 1, act), timeout=15.0)
                if not ok:
                    p5_ok = False
                    self.dump_diagnostics()
                    log("  Recovering from Phase 5 stall via full JFS remount + cubestord check...")
                    self.action_kill_jfs_both(outage_s=0.5)
                    if not self.cubestord_proc or self.cubestord_proc.poll() is not None:
                        self.start_cubestord()
                    ok2, _ = self.wait_all_threads_progress("phase5-forced-recover", timeout=15.0)
                    if not ok2:
                        raise RuntimeError("Unrecoverable hang in Phase 5")
                time.sleep(self.rng.uniform(1.0, 2.5))
            phase_results.append(("Phase 5: Full random chaos (12 events)", p5_ok))

            # Stop IO workers and do full volume verify
            self.stop_event.set()
            for t in self.workers:
                t.join(timeout=15)

            verify_ok = self.full_verify()
            phase_results.append(("Final full-volume O_DIRECT verify", verify_ok))

            log("================ SUMMARY (frontend={}) ================".format(self.frontend))
            for title, ok in phase_results:
                log("  [{}] {}".format("PASS" if ok else "FAIL", title))
            with self.io_lock:
                for k, st in sorted(self.stats.items()):
                    log("  worker {:12s}: ops={:6d} errs={} mismatches={} max_lat={:.3f}s".format(
                        k, st["ops"], st["errs"], st["mismatches"], st["max_lat"]
                    ))
            log("  TOTAL IO errors={} data_mismatches={}".format(len(self.errors), len(self.mismatches)))
            if len(self.errors) > 0 or len(self.mismatches) > 0 or not all(ok for _, ok in phase_results):
                failed = True
                self.dump_diagnostics()
        except Exception as e:
            failed = True
            log("FATAL EXCEPTION: {}".format(e))
            import traceback
            traceback.print_exc()
            self.dump_diagnostics()
        finally:
            self.stop_event.set()
            for t in self.workers:
                t.join(timeout=5)
            # Ensure JuiceFS & cubestord are up so detach succeeds cleanly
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
            self.detach_dev(self.shared_dev)
            self.detach_dev(self.local_dev)
            self.stop_cubestord(sig=signal.SIGTERM)
            # Kill ONLY our JuiceFS processes and unmount our mount
            _, _, all_p = find_jfs_pids(self.jfs_mnt)
            subprocess.run([JUICEFS_BIN, "umount", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
            for p in all_p:
                try:
                    os.kill(p, signal.SIGKILL)
                except OSError:
                    pass
            subprocess.run(["fusermount", "-uz", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["umount", "-l", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if failed and self.keep_on_fail:
                log("Keeping logs/workdir for inspection: {}".format(self.base_dir))
            else:
                shutil.rmtree(self.base_dir, ignore_errors=True)
        return 0 if not failed else 1


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--frontend", choices=["ublk", "nvme"], default="ublk")
    ap.add_argument("--port", type=int, default=20810)
    ap.add_argument("--seed", type=int, default=20261229)
    ap.add_argument("--work-root", default=None, help="Parent directory for temp sandbox (default: TMPDIR)")
    ap.add_argument("--drop-caches", action="store_true")
    ap.add_argument("--shared-cache", choices=["off", "all"], default="off")
    ap.add_argument("--shared-read-mb", type=int, default=16)
    ap.add_argument("--cubestord-bin", default=None, help="Path to cubestord binary (default: CUBESTORD_BIN or target/{release,debug})")
    ap.add_argument("--cubestorcli-bin", default=None, help="Path to cubestorcli binary (default: CUBESTORCLI_BIN or target/{release,debug})")
    ap.add_argument("--juicefs-bin", default=None, help="Path to juicefs binary (default: JUICEFS_BIN or PATH)")
    args = ap.parse_args()

    _configure_bins(args.cubestord_bin, args.cubestorcli_bin, args.juicefs_bin)
    if args.work_root:
        os.makedirs(args.work_root, exist_ok=True)
    base_dir = tempfile.mkdtemp(prefix="jfs-chaos-{}-".format(args.frontend), dir=args.work_root)
    log("Starting JuiceFS + cubestord chaos test: frontend={} port={} seed={} shared_cache={} read_mb={} drop_caches={} dir={}".format(
        args.frontend, args.port, args.seed, args.shared_cache, args.shared_read_mb, args.drop_caches, base_dir
    ))
    h = ChaosHarness(
        args.frontend, base_dir, args.port, args.seed,
        drop_caches=args.drop_caches,
        shared_cache=args.shared_cache,
        shared_read_mb=args.shared_read_mb,
    )
    sys.exit(h.run())


if __name__ == "__main__":
    main()
