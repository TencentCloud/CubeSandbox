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

libc = ctypes.CDLL("libc.so.6", use_errno=True)
libc.msync.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
libc.msync.restype = ctypes.c_int
libc.memcpy.argtypes = [ctypes.c_void_p, ctypes.c_void_p, ctypes.c_size_t]
libc.memcpy.restype = ctypes.c_void_p
MS_SYNC = 4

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

SHARED_TOTAL_MB = 128
LOCAL_TOTAL_MB = 64
NUM_COLD_FILES = 48
COLD_FILE_SIZE = 1024 * 1024  # 1 MiB each = 48 MiB cold files on JuiceFS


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


def is_mount_rw(mnt_path):
    mi = get_mount_info(mnt_path)
    if not mi:
        return False
    opts = mi[-1][3].split(",")
    return "rw" in opts and "ro" not in opts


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


class BufferedChaosHarness:
    def __init__(self, frontend, base_dir, port, seed, shared_cache="all"):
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
        self.prep_fs_mnt = os.path.join(base_dir, "prep-fs")
        self.shared_fs_mnt = os.path.join(base_dir, "shared-fs")
        self.local_fs_mnt = os.path.join(base_dir, "local-fs")

        self.ctl_sock = os.path.join(base_dir, "cubestord.ctl")
        self.pidfile = os.path.join(base_dir, "cubestord.pid")
        self.cubestor_log = os.path.join(base_dir, "cubestord.log")
        self.cubestor_conf = os.path.join(base_dir, "cubestord.conf")
        self.listen = "127.0.0.1:{}".format(port)

        self.cubestord_proc = None
        self.shared_dev = None
        self.local_dev = None

        self.cold_hashes = {}       # filename -> sha256
        self.written_hashes = {}    # relpath -> sha256 (committed via atomic rename + fsync)
        self.local_hashes = {}      # relpath -> sha256

        self.stop_event = threading.Event()
        self.io_lock = threading.Lock()
        self.errors = []
        self.mismatches = []
        self.stats = {}
        self.workers = []
        self.dmesg_start_ts = 0.0

    def _latest_dmesg_ts(self):
        out = subprocess.check_output(["dmesg"], universal_newlines=True).splitlines()
        for line in reversed(out):
            if line.startswith("[") and "]" in line:
                try:
                    return float(line[1:line.index("]")].strip())
                except ValueError:
                    pass
        return 0.0

    def setup_dirs(self):
        for d in [
            self.jfs_obj, self.jfs_mnt, self.jfs_cache,
            self.prep_local, self.local_dir,
            self.prep_fs_mnt, self.shared_fs_mnt, self.local_fs_mnt,
        ]:
            os.makedirs(d, exist_ok=True)
        self.dmesg_start_ts = self._latest_dmesg_ts()

    def format_jfs(self):
        run_cmd([
            JUICEFS_BIN, "format", self.meta_url, "bufchaos",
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

    def prepare_filesystems(self):
        # 1. Create base_vol (128 MiB, --verify), format ext4, populate 48 MiB cold files, sync to JuiceFS
        self.write_conf(self.prep_local, shared_cache="off")
        run_cmd([
            CUBESTORCLI_BIN, "-c", self.cubestor_conf,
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
        run_cmd([CUBESTORCLI_BIN, "-c", self.cubestor_conf, "sync", "--name", "base_vol"], timeout=90)

        # 2. Switch to clean local_dir with configured shared_cache (default 'all'!)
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
            log("CHAOS: supervisor already absent (orphan wrk={}), full remount first".format(wrk))
            if wrk:
                os.kill(wrk, signal.SIGKILL)
            time.sleep(1.0)
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        log("CHAOS: kill -9 JuiceFS supervisor pid={} (wrk={} stays alive)".format(sup, wrk))
        os.kill(sup, signal.SIGKILL)
        time.sleep(0.5)

    def action_kill_jfs_both(self, outage_s=None):
        sup, wrk, all_p = find_jfs_pids(self.jfs_mnt)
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
        local_delta = (during["loc-buf-rw-0"] - before["loc-buf-rw-0"]) + (
            during["loc-buf-rw-1"] - before["loc-buf-rw-1"]
        )
        log("  During {:.2f}s JuiceFS outage: local_mnt buffered ops={}".format(outage_s, local_delta))
        self.mount_jfs()
        return local_delta

    def action_kill_cubestord(self, outage_s=None):
        if outage_s is None:
            outage_s = self.rng.uniform(0.6, 1.5)
        pid = self.cubestord_proc.pid if self.cubestord_proc else None
        log("CHAOS: kill -9 cubestord pid={} outage={:.2f}s".format(pid, outage_s))
        self.stop_cubestord(sig=signal.SIGKILL)
        time.sleep(outage_s)
        self.start_cubestord()

    def action_kill_combo(self):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        cpid = self.cubestord_proc.pid if self.cubestord_proc else None
        outage_c = self.rng.uniform(0.5, 1.2)
        outage_j = self.rng.uniform(1.6, 2.5)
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
            self.dmesg_start_ts = self._latest_dmesg_ts()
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
            _, _, all_p = find_jfs_pids(self.jfs_mnt)
            subprocess.run([JUICEFS_BIN, "umount", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10)
            for p in all_p:
                try:
                    os.kill(p, signal.SIGKILL)
                except OSError:
                    pass
            subprocess.run(["fusermount", "-uz", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["umount", "-l", self.jfs_mnt], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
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
    ap.add_argument("--work-root", default=None, help="Parent directory for temp sandbox (default: TMPDIR)")
    ap.add_argument("--cubestord-bin", default=None, help="Path to cubestord binary (default: CUBESTORD_BIN or target/{release,debug})")
    ap.add_argument("--cubestorcli-bin", default=None, help="Path to cubestorcli binary (default: CUBESTORCLI_BIN or target/{release,debug})")
    ap.add_argument("--juicefs-bin", default=None, help="Path to juicefs binary (default: JUICEFS_BIN or PATH)")
    args = ap.parse_args()

    _configure_bins(args.cubestord_bin, args.cubestorcli_bin, args.juicefs_bin)
    if args.work_root:
        os.makedirs(args.work_root, exist_ok=True)
    base_dir = tempfile.mkdtemp(prefix="jfs-bufchaos-{}-".format(args.frontend), dir=args.work_root)
    log("Starting BUFFERED IO + ext4 chaos test: frontend={} port={} shared_cache={} seed={} dir={}".format(
        args.frontend, args.port, args.shared_cache, args.seed, base_dir
    ))
    h = BufferedChaosHarness(args.frontend, base_dir, args.port, args.seed, shared_cache=args.shared_cache)
    sys.exit(h.run())


if __name__ == "__main__":
    main()
