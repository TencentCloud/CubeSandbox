#!/usr/bin/env python3
"""Shared JuiceFS + cubestord chaos harness utilities.

Used by `juicefs_direct_chaos.py`, `juicefs_buffered_chaos.py`, and
`juicefs_mmap_chaos.py` to avoid duplicating binary discovery, JuiceFS mount
lifecycle, cubestord process management, and fault-injection actions.
"""

from collections import namedtuple
import os
import random
import shutil
import signal
import subprocess
import time

ChaosBins = namedtuple("ChaosBins", ["cubestord", "cubestorcli", "juicefs"])


def _cubestor_root():
    return os.path.abspath(
        os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..")
    )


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


def add_common_args(ap):
    ap.add_argument(
        "--work-root",
        default=None,
        help="Parent directory for temp sandbox (default: TMPDIR)",
    )
    ap.add_argument(
        "--cubestord-bin",
        default=None,
        help="Path to cubestord binary (default: CUBESTORD_BIN or target/{release,debug})",
    )
    ap.add_argument(
        "--cubestorcli-bin",
        default=None,
        help="Path to cubestorcli binary (default: CUBESTORCLI_BIN or target/{release,debug})",
    )
    ap.add_argument(
        "--juicefs-bin",
        default=None,
        help="Path to juicefs binary (default: JUICEFS_BIN or PATH)",
    )


def resolve_bins(cubestord_bin=None, cubestorcli_bin=None, juicefs_bin=None):
    root = _cubestor_root()
    return ChaosBins(
        cubestord=_resolve_bin(
            cubestord_bin,
            "CUBESTORD_BIN",
            "cubestord",
            [
                os.path.join(root, "target", "release", "cubestord"),
                os.path.join(root, "target", "debug", "cubestord"),
            ],
        ),
        cubestorcli=_resolve_bin(
            cubestorcli_bin,
            "CUBESTORCLI_BIN",
            "cubestorcli",
            [
                os.path.join(root, "target", "release", "cubestorcli"),
                os.path.join(root, "target", "debug", "cubestorcli"),
            ],
        ),
        juicefs=_resolve_bin(juicefs_bin, "JUICEFS_BIN", "juicefs"),
    )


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
    """Return list of (mnt_id, dev, fstype, opts) for exact mountpoint."""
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
    """Find (supervisor_pid, worker_pid, all_pids) for a specific JuiceFS mount path."""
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
    for pid, ppid, _ in matches:
        if ppid in pids:
            wrk = pid
            sup = ppid
    if sup is None and wrk is None and len(matches) == 1:
        pid, _, _ = matches[0]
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


def latest_dmesg_ts():
    out = subprocess.check_output(["dmesg"], universal_newlines=True).splitlines()
    for line in reversed(out):
        if line.startswith("[") and "]" in line:
            try:
                return float(line[1 : line.index("]")].strip())
            except ValueError:
                pass
    return 0.0


def abort_fuse_mounts(mnt_path):
    for _, dev, fstype, _ in get_mount_info(mnt_path):
        if fstype.startswith("fuse") and ":" in dev:
            minor = dev.split(":", 1)[1]
            abort_p = "/sys/fs/fuse/connections/{}/abort".format(minor)
            if os.path.exists(abort_p):
                try:
                    with open(abort_p, "w") as f:
                        f.write("1\n")
                except OSError:
                    pass


class BaseChaosHarness:
    """Common JuiceFS + cubestord lifecycle and chaos fault-injection base class."""

    def __init__(
        self,
        frontend,
        base_dir,
        port,
        seed,
        bins,
        shared_cache="off",
        jfs_vol_name="chaosvol",
    ):
        self.frontend = frontend
        self.base_dir = base_dir
        self.port = port
        self.rng = random.Random(seed)
        self.bins = bins
        self.shared_cache = shared_cache
        self.jfs_vol_name = jfs_vol_name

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
        self.dmesg_start_ts = 0.0

    def setup_dirs(self, extra_dirs=()):
        dirs = [
            self.jfs_obj,
            self.jfs_mnt,
            self.jfs_cache,
            self.prep_local,
            self.local_dir,
        ] + list(extra_dirs)
        for d in dirs:
            os.makedirs(d, exist_ok=True)
        self.dmesg_start_ts = latest_dmesg_ts()

    def format_jfs(self):
        log("Formatting JuiceFS volume {} at {}".format(self.jfs_vol_name, self.meta_url))
        run_cmd(
            [
                self.bins.juicefs,
                "format",
                self.meta_url,
                self.jfs_vol_name,
                "--storage",
                "file",
                "--bucket",
                self.jfs_obj,
            ]
        )

    def mount_jfs(self):
        # Detach any stale mount first (and abort its FUSE conn so a leaked child cannot pin it).
        if get_mount_info(self.jfs_mnt):
            abort_fuse_mounts(self.jfs_mnt)
            subprocess.run(
                ["fusermount", "-uz", self.jfs_mnt],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            subprocess.run(
                ["umount", "-l", self.jfs_mnt],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            time.sleep(0.2)
        run_cmd(
            [
                self.bins.juicefs,
                "mount",
                self.meta_url,
                self.jfs_mnt,
                "--cache-dir",
                self.jfs_cache,
                "--cache-size",
                "64",
                "--writeback=false",
                "--metrics",
                "127.0.0.1:{}".format(self.jfs_metrics_port),
                "--no-usage-report",
                "-d",
                "--log",
                self.jfs_log,
            ]
        )
        for _ in range(50):
            mi = get_mount_info(self.jfs_mnt)
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
            if mi and wrk:
                log(
                    "JuiceFS mounted: mountinfo={} sup={} wrk={}".format(
                        mi[0][:3], sup, wrk
                    )
                )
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
            [self.bins.cubestord, "--multi-instance", "-c", self.cubestor_conf],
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
                raise RuntimeError(
                    "cubestord exited early rc={} stderr={}".format(
                        self.cubestord_proc.returncode, stderr_txt.strip()
                    )
                )
            if os.path.exists(self.ctl_sock):
                time.sleep(0.2)
                log(
                    "cubestord ready: pid={} frontend={} listen={}".format(
                        self.cubestord_proc.pid, self.frontend, self.listen
                    )
                )
                return
            time.sleep(0.1)
        raise RuntimeError(
            "cubestord did not create control socket {}".format(self.ctl_sock)
        )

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
        cmd = [self.bins.cubestorcli, "-c", self.cubestor_conf, "attach", "--name", name]
        if self.frontend == "nvme":
            cmd += [
                "--reconnect-delay",
                "1",
                "--ctrl-loss-tmo",
                "-1",
                "--keep-alive-tmo",
                "5",
            ]
        p = run_cmd(cmd, timeout=30)
        for line in (p.stdout + "\n" + p.stderr).splitlines():
            for tok in line.split():
                if tok.startswith("/dev/ublkb") or tok.startswith("/dev/nvme"):
                    return tok.strip().rstrip(",.;:")
        raise RuntimeError(
            "could not parse attached device from: {}\n{}".format(p.stdout, p.stderr)
        )

    def detach_dev(self, dev):
        if not dev:
            return
        try:
            run_cmd(
                [
                    self.bins.cubestorcli,
                    "-c",
                    self.cubestor_conf,
                    "detach",
                    "--device",
                    dev,
                ],
                check=False,
                timeout=20,
            )
        except Exception as e:
            log("WARN detach {} failed: {}".format(dev, e))

    def snapshot_ops(self):
        raise NotImplementedError

    def action_kill_jfs_worker(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not wrk:
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            log(
                "CHAOS: kill -9 orphan JuiceFS worker pid={} -> remount".format(wrk)
            )
            os.kill(wrk, signal.SIGKILL)
            time.sleep(self.rng.uniform(1.0, 2.0))
            self.mount_jfs()
            return "jfs_orphan_worker_remount"
        log(
            "CHAOS: kill -9 JuiceFS worker pid={} (sup={} stays alive)".format(
                wrk, sup
            )
        )
        os.kill(wrk, signal.SIGKILL)
        for _ in range(80):
            sup2, wrk2, _ = find_jfs_pids(self.jfs_mnt, known_sup=sup)
            if wrk2 and wrk2 != wrk:
                log(
                    "  JuiceFS supervisor {} respawned new worker {}".format(
                        sup2, wrk2
                    )
                )
                break
            time.sleep(0.1)
        return "jfs_worker"

    def action_kill_jfs_supervisor(self):
        sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        if not sup:
            log(
                "CHAOS: supervisor already absent (orphan wrk={}), full remount first".format(
                    wrk
                )
            )
            if wrk:
                os.kill(wrk, signal.SIGKILL)
            time.sleep(1.0)
            self.mount_jfs()
            sup, wrk, _ = find_jfs_pids(self.jfs_mnt)
        log(
            "CHAOS: kill -9 JuiceFS supervisor pid={} (wrk={} stays alive)".format(
                sup, wrk
            )
        )
        os.kill(sup, signal.SIGKILL)
        time.sleep(0.5)
        sup2, wrk2, _ = find_jfs_pids(self.jfs_mnt)
        log(
            "  After supervisor kill: sup={} wrk={} (orphan alive={})".format(
                sup2, wrk2, proc_alive(wrk2)
            )
        )
        return "jfs_supervisor"

    def kill_jfs_both_and_remount(
        self, local_op_keys, outage_s=None, shared_op_keys=()
    ):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        if outage_s is None:
            outage_s = self.rng.uniform(1.8, 2.5)
        log(
            "CHAOS: kill -9 BOTH JuiceFS all={} outage={:.2f}s".format(
                all_p, outage_s
            )
        )
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        before = self.snapshot_ops()
        time.sleep(outage_s)
        during = self.snapshot_ops()
        local_delta = sum(during[k] - before[k] for k in local_op_keys)
        if shared_op_keys:
            shared_delta = sum(during[k] - before[k] for k in shared_op_keys)
            log(
                "  During {:.2f}s JuiceFS outage: local ops={} (shared_rd delta={})".format(
                    outage_s, local_delta, shared_delta
                )
            )
        else:
            log(
                "  During {:.2f}s JuiceFS outage: local ops={}".format(
                    outage_s, local_delta
                )
            )
        self.mount_jfs()
        return local_delta

    def action_kill_cubestord(self, outage_s=None):
        if outage_s is None:
            outage_s = self.rng.uniform(0.6, 1.5)
        pid = self.cubestord_proc.pid if self.cubestord_proc else None
        log(
            "CHAOS: kill -9 cubestord pid={} outage={:.2f}s".format(pid, outage_s)
        )
        self.stop_cubestord(sig=signal.SIGKILL)
        time.sleep(outage_s)
        self.start_cubestord()
        return "cubestord"

    def action_kill_combo(self):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        cpid = self.cubestord_proc.pid if self.cubestord_proc else None
        outage_c = self.rng.uniform(0.5, 1.2)
        outage_j = self.rng.uniform(1.6, 2.5)
        log(
            "CHAOS: COMBO kill -9 cubestord={} AND JuiceFS={} (outage_c={:.2f}s, outage_j={:.2f}s)".format(
                cpid, all_p, outage_c, outage_j
            )
        )
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        self.stop_cubestord(sig=signal.SIGKILL)
        # Spawn cubestord BEFORE JuiceFS is back (stale ENOTCONN mount at boot).
        time.sleep(outage_c)
        new_pid = self.spawn_cubestord()
        log(
            "  cubestord spawned pid={} while JuiceFS is STILL DOWN".format(
                new_pid
            )
        )
        time.sleep(max(0.4, outage_j - outage_c))
        self.mount_jfs()
        self.wait_cubestord_ready(timeout=20.0)
        return "combo_jfs_and_cubestord"

    def cleanup_jfs(self):
        _, _, all_p = find_jfs_pids(self.jfs_mnt)
        try:
            subprocess.run(
                [self.bins.juicefs, "umount", self.jfs_mnt],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                timeout=10,
            )
        except Exception:
            pass
        for p in all_p:
            try:
                os.kill(p, signal.SIGKILL)
            except OSError:
                pass
        abort_fuse_mounts(self.jfs_mnt)
        subprocess.run(
            ["fusermount", "-uz", self.jfs_mnt],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        subprocess.run(
            ["umount", "-l", self.jfs_mnt],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
