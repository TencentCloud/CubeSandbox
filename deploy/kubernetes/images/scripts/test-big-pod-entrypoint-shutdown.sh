#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
python3 - "${script_dir}" <<'PY'
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time

scripts = Path(sys.argv[1])


def executable(path, source):
    path.write_text(source)
    path.chmod(0o700)
    return path


def wait_for(predicate):
    deadline = time.monotonic() + 5
    while not predicate():
        assert time.monotonic() < deadline, 'timed out waiting for the entrypoint fixture'
        time.sleep(0.025)


def signal_entrypoint(command, env, ready):
    process = subprocess.Popen(command, env=env, text=True, start_new_session=True,
                               stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    try:
        wait_for(ready)
        process.terminate()
        output, _ = process.communicate(timeout=3)
        assert process.returncode == 0, output
        return output
    finally:
        try:
            os.killpg(process.pid, signal.SIGKILL)
        except ProcessLookupError:
            pass
        process.wait()


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    timer = root / 'timer'
    calls = root / 'iptables.calls'
    executable(root / 'ip', '#!/bin/bash\nexit 0\n')
    executable(root / 'sleep', '#!/bin/bash\nprintf "%s\\n" "$$" > "$TIMER"\nexec /bin/sleep "$@"\n')
    egress_init = executable(root / 'iptables-init', '#!/bin/bash\nprintf "%s\\n" "$1" >> "$CALLS"\n')
    egress_env = dict(os.environ, PATH=f"{root}:{os.environ['PATH']}", TIMER=str(timer), CALLS=str(calls),
                      CUBE_EGRESS_NET_INIT=str(egress_init), CUBE_EGRESS_NET_REAPPLY_INTERVAL_SECONDS='120')
    signal_entrypoint(['bash', str(scripts / 'cube-egress-net-entrypoint.sh')], egress_env, timer.exists)
    assert calls.read_text().splitlines() == ['up', 'down']
    assert not Path('/proc', timer.read_text().strip()).exists(), 'reapply timer was not reaped'
    timer.unlink()
    calls.unlink()
    signal_entrypoint(['bash', str(scripts / 'cube-egress-net-entrypoint.sh')],
                      dict(egress_env, CUBE_EGRESS_NET_SKIP_TEARDOWN='true'), timer.exists)
    assert calls.read_text().splitlines() == ['up']
    assert not Path('/proc', timer.read_text().strip()).exists(), 'reapply timer was not reaped'

    pidfile = root / 'cubelet.pid'
    ready = root / 'ready'
    terminated = root / 'terminated'
    child = executable(root / 'cubelet', '''#!/bin/bash
trap 'echo "$$" > "$TERMINATED"; exit 0' TERM
echo "$$" > "$READY"
while [[ ! -f "$CRASH" ]]; do /bin/sleep 0.05; done
exit 17
''')
    env = dict(os.environ, CUBE_PID_DIR=str(root), CUBE_SANDBOX_ENDPOINT_IP='127.0.0.1',
               READY=str(ready), TERMINATED=str(terminated), CRASH=str(root / 'crash'))
    supervisor = ['bash', '-ec', '''
source <(sed '$d' "$1")
ss() { [[ -f "$READY" && -z "${NO_LISTENER:-}" ]] && echo ':9999'; }
supervise_cubelet "$2" config dynamic
''', 'test', str(scripts / 'component-entrypoint.sh'), str(child)]
    signal_entrypoint(supervisor, env, pidfile.exists)
    assert terminated.read_text() == ready.read_text() and not pidfile.exists()

    ready.unlink()
    terminated.unlink()
    signal_entrypoint(supervisor, dict(env, NO_LISTENER='1'), ready.exists)
    assert terminated.read_text() == ready.read_text() and not pidfile.exists()

    ready.unlink()
    with subprocess.Popen(supervisor, env=env, text=True, stdout=subprocess.PIPE,
                          stderr=subprocess.STDOUT) as process:
        try:
            wait_for(pidfile.exists)
            Path(env['CRASH']).touch()
            output, _ = process.communicate(timeout=3)
            assert process.returncode != 0 and 'status 17' in output, output
            assert not pidfile.exists()
        finally:
            Path(env['CRASH']).touch()
            if process.poll() is None:
                process.kill()

print('Big Pod entrypoints stop promptly, clean up once, and surface unexpected Cubelet exits')
PY
