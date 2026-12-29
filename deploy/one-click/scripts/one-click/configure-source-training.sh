#!/usr/bin/env bash
# Install server-owned trainer paths; never collect probes or create sandboxes.
set -euo pipefail
prefix="${1:?usage: configure-source-training.sh INSTALL_PREFIX}"
config="${CUBE_SOURCE_TRAINING_CONFIG:-/etc/cube/source-training.json}"
role="${2:-control}"
if ! command -v python3 >/dev/null 2>&1 || ! python3 -c 'import sys; sys.exit(sys.version_info < (3, 8))'; then
  echo '[one-click] WARNING: Python 3.8 or later is required for optional source training' >&2
  exit 0
fi
python3 - "$prefix" "$config" "$role" <<'PY'
import hashlib, json, os, pathlib, secrets, shlex, shutil, sys, tempfile
from urllib.parse import urlsplit
prefix, config = map(pathlib.Path, sys.argv[1:3])
role = sys.argv[3]
root = prefix / 'source-training'
runtime = prefix / 'cube-shim/bin/containerd-shim-cube-rs'
script = root / 'scripts/source-training/source_training.py'
bench = root / 'bin/cube-bench'
if not all(p.is_file() for p in (runtime, script, bench)):
    print('[one-click] WARNING: optional source training bundle is incomplete', file=sys.stderr)
    sys.exit(0)
address = os.environ.get('ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR', '')
if role == 'compute' and not address and not os.environ.get('ONE_CLICK_CONTROL_PLANE_IP'):
    raise ValueError('compute training requires the configured control plane address')
if not address:
    address = (os.environ.get('ONE_CLICK_CONTROL_PLANE_IP') or '127.0.0.1') + ':8089'
host, port = address.rsplit(':', 1)
with runtime.open('rb') as stream:
    digest = hashlib.sha256()
    for chunk in iter(lambda: stream.read(8388608), b''):
        digest.update(chunk)
value = dict(python=shutil.which('python3'), script=str(script), cube_bench=str(bench),
             runtime_binary=[str(runtime)], runtime_sha256=digest.hexdigest(),
             expected_kernel=os.uname().release, registry_root='/data/cube-training',
             volumes_root='/data/cubelet/storage/xfs/objects/volumes',
             master_ip=host, master_port=int(port))
def atomic(path, data):
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists() and path.read_bytes() != data:
        shutil.copy2(path, str(path) + '.bak')
        os.chmod(str(path) + '.bak', 0o600)
    fd, name = tempfile.mkstemp(prefix=path.name + '.', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as stream:
            stream.write(data); stream.flush(); os.fsync(stream.fileno())
        os.replace(name, path)
    finally:
        if os.path.exists(name): os.unlink(name)
runtime_env = prefix / '.one-click.env'
lines = runtime_env.read_text().splitlines() if runtime_env.exists() else []
def configured(name, default=''):
    if name in os.environ:
        return os.environ[name]
    for line in reversed(lines):
        if line.startswith(name + '='):
            parts = shlex.split(line.split('=', 1)[1])
            if len(parts) > 1:
                raise ValueError('invalid training environment setting: ' + name)
            return parts[0] if parts else ''
    return default

api_url = configured('E2B_API_URL') or configured('CUBE_API_URL')
if not api_url:
    if role == 'compute':
        api_host = configured('ONE_CLICK_CONTROL_PLANE_IP') or host
        api_url = 'http://' + api_host + ':3000'
    else:
        api_url = 'http://' + (configured('CUBE_API_HEALTH_ADDR') or '127.0.0.1:3000')
parts = urlsplit(api_url)
if (parts.scheme not in ('http', 'https') or not parts.hostname
        or parts.username is not None or parts.password is not None
        or parts.query or parts.fragment):
    raise ValueError('invalid training CubeAPI URL')
parts.port  # Reject malformed port values before persisting the environment.
api_key = configured('E2B_API_KEY') or configured('CUBE_API_KEY')
token_key = 'CUBE_SOURCE_TRAINING_TOKEN'
token = os.environ.get(token_key)
if not token:
    for line in lines:
        if line.startswith(token_key + '='):
            parts = shlex.split(line.split('=', 1)[1])
            token = parts[0] if parts else ''
if not token and role != 'compute':
    token = secrets.token_hex(32)
settings = dict(CUBE_SOURCE_TRAINING_CONFIG=str(config),
                CUBE_SOURCE_TRAINING_ROLE=role,
                CUBE_SOURCE_TRAINING_NODE_PORT=os.environ.get('CUBE_SOURCE_TRAINING_NODE_PORT', '9998'),
                E2B_API_URL=api_url.rstrip('/'))
if api_key:
    settings['E2B_API_KEY'] = api_key
else:
    print('[one-click] WARNING: optional source training needs E2B_API_KEY or CUBE_API_KEY in the node environment', file=sys.stderr)
if token:
    if '\n' in token or '\r' in token:
        raise ValueError('training token must be a single line')
    settings[token_key] = token
elif role == 'compute':
    print('[one-click] WARNING: set CUBE_SOURCE_TRAINING_TOKEN to the control node token to enable training on this compute node', file=sys.stderr)
if any(any(char in value for char in '\n\r\0') for value in settings.values()):
    raise ValueError('training environment settings must be single-line values')
lines = [line for line in lines if line.split('=', 1)[0] not in settings]
lines += [key + '=' + shlex.quote(value) for key, value in settings.items()]
atomic(config, (json.dumps(value, sort_keys=True, indent=2) + '\n').encode())
atomic(runtime_env, ('\n'.join(lines) + '\n').encode())
if shutil.which('perf') is None:
    print('[one-click] WARNING: perf is required when optional source training is requested', file=sys.stderr)
if os.uname().machine in ('x86_64', 'amd64') and (
        shutil.which('bpftool') is None or not pathlib.Path('/sys/kernel/btf/vmlinux').is_file()):
    print('[one-click] WARNING: x86 optional source training requires bpftool and running-kernel BTF', file=sys.stderr)
PY
