#!/usr/bin/env bash
# Configuration fixture only: no services, perf, sandboxes or compiler invoked.
set -euo pipefail
ONE_CLICK_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
python3 - "$ONE_CLICK_DIR" <<'PY'
import hashlib, json, os, pathlib, shlex, shutil, subprocess, sys, tempfile
oneclick = pathlib.Path(sys.argv[1])
helper = oneclick / 'scripts/one-click/configure-source-training.sh'
with tempfile.TemporaryDirectory() as temporary:
    root = pathlib.Path(temporary)
    def run(name, role, extra=None, prior=None):
        prefix = root / name
        for relative in ('cube-shim/bin/containerd-shim-cube-rs',
                         'source-training/scripts/source-training/source_training.py',
                         'source-training/bin/cube-bench'):
            path = prefix / relative
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b'fixture-only; never execute')
        env = {k: v for k, v in os.environ.items() if not k.startswith((
            'CUBE_SOURCE_TRAINING_', 'ONE_CLICK_CONTROL_PLANE_'))
            and k not in ('E2B_API_URL', 'E2B_API_KEY', 'CUBE_API_URL',
                          'CUBE_API_KEY', 'CUBE_API_HEALTH_ADDR')}
        if prior is not None:
            (prefix / '.one-click.env').write_text(prior)
        config = prefix / 'etc/source-training.json'
        env['CUBE_SOURCE_TRAINING_CONFIG'] = str(config)
        env.update(extra or {})
        result = subprocess.run(['bash', str(helper), str(prefix), role], env=env,
                                capture_output=True, text=True, check=True)
        values = dict(line.split('=', 1) for line in (prefix / '.one-click.env').read_text().splitlines())
        values = {k: shlex.split(v)[0] for k, v in values.items()}
        return prefix, config, values, result
    # An older Python leaves optional training unconfigured on a fresh install.
    old = root / 'old-python'
    old.mkdir()
    (old / 'sitecustomize.py').write_text('import sys; sys.version_info = (3, 7, 17)\n')
    skipped = root / 'skipped'
    skipped.mkdir()
    config = skipped / 'source-training.json'
    result = subprocess.run(['bash', str(helper), str(skipped), 'control'],
                            env=dict(os.environ, PYTHONPATH=str(old), CUBE_SOURCE_TRAINING_CONFIG=str(config)),
                            capture_output=True, text=True, check=True)
    assert 'Python 3.8 or later' in result.stderr
    assert not config.exists() and not (skipped / '.one-click.env').exists()
    prefix, config, values, result = run('single', 'control')
    token = values['CUBE_SOURCE_TRAINING_TOKEN']
    assert values['CUBE_SOURCE_TRAINING_ROLE'] == 'control'
    assert values['E2B_API_URL'] == 'http://127.0.0.1:3000'
    assert 'E2B_API_KEY' not in values and 'E2B_API_KEY or CUBE_API_KEY' in result.stderr
    assert len(token) == 64 and token not in result.stdout + result.stderr
    assert (config.stat().st_mode & 0o777) == 0o600
    assert ((prefix / '.one-click.env').stat().st_mode & 0o777) == 0o600
    saved = json.loads(config.read_text())
    assert saved['master_ip'] == '127.0.0.1' and saved['master_port'] == 8089
    assert saved['script'] == str(prefix / 'source-training/scripts/source-training/source_training.py')
    assert saved['runtime_sha256'] == hashlib.sha256(b'fixture-only; never execute').hexdigest()
    _, _, again, _ = run('single', 'control')
    assert again['CUBE_SOURCE_TRAINING_TOKEN'] == token
    # install.sh exports these as empty strings on the all-in-one node.
    # Empty and absent settings must both retain the localhost defaults.
    _, config, values, _ = run('empty-control-address', 'control', {
        'ONE_CLICK_CONTROL_PLANE_IP': '',
        'ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR': '',
        'CUBE_API_HEALTH_ADDR': ''})
    saved = json.loads(config.read_text())
    assert saved['master_ip'] == '127.0.0.1' and saved['master_port'] == 8089
    assert values['E2B_API_URL'] == 'http://127.0.0.1:3000'
    _, config, values, result = run('compute', 'compute', {
        'ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR': '10.1.180.1:18089',
        'CUBE_SOURCE_TRAINING_TOKEN': 'fixture-shared-token'})
    saved = json.loads(config.read_text())
    assert saved['master_ip'] == '10.1.180.1' and saved['master_port'] == 18089
    assert values['CUBE_SOURCE_TRAINING_TOKEN'] == 'fixture-shared-token'
    assert values['CUBE_SOURCE_TRAINING_ROLE'] == 'compute'
    assert values['E2B_API_URL'] == 'http://10.1.180.1:3000'
    secret = 'fixture key with spaces $() and quotes"'
    prefix, config, values, result = run('authenticated-control', 'control', {
        'CUBE_API_HEALTH_ADDR': '127.0.0.1:13000', 'CUBE_API_KEY': secret})
    assert values['E2B_API_URL'] == 'http://127.0.0.1:13000'
    assert values['E2B_API_KEY'] == secret
    assert secret not in result.stdout + result.stderr + config.read_text()
    assert ((prefix / '.one-click.env').stat().st_mode & 0o777) == 0o600
    _, _, values, _ = run('authenticated-control', 'control')
    assert values['E2B_API_KEY'] == secret
    _, _, values, result = run('explicit-api', 'compute', {
        'ONE_CLICK_CONTROL_PLANE_IP': '10.1.180.1',
        'E2B_API_URL': 'https://api.fixture:1443/cluster/',
        'CUBE_API_URL': 'http://ignored.fixture:3000',
        'E2B_API_KEY': secret, 'CUBE_API_KEY': 'fixture-ignored-key'})
    assert values['E2B_API_URL'] == 'https://api.fixture:1443/cluster'
    assert values['E2B_API_KEY'] == secret
    assert secret not in result.stdout + result.stderr
    _, _, values, _ = run('persisted-api', 'control', prior=(
        'CUBE_API_URL=http://persisted.fixture:3000\nCUBE_API_KEY='
        + shlex.quote(secret) + '\n'))
    assert values['E2B_API_URL'] == 'http://persisted.fixture:3000'
    assert values['E2B_API_KEY'] == secret
    _, _, values, _ = run('literal-hash-key', 'control',
                         prior='CUBE_API_KEY=fixture-key#literal\n')
    assert values['E2B_API_KEY'] == 'fixture-key#literal'
    try:
        run('invalid-api', 'control', {'E2B_API_URL': 'https://user:fixture-secret@api.fixture'})
        raise AssertionError('credential-bearing URL was accepted')
    except subprocess.CalledProcessError as error:
        assert 'fixture-secret' not in error.stdout + error.stderr
        assert not (root / 'invalid-api/etc/source-training.json').exists()
        assert not (root / 'invalid-api/.one-click.env').exists()
    _, _, values, result = run('unconfigured-compute', 'compute', {
        'ONE_CLICK_CONTROL_PLANE_IP': '10.1.180.1'})
    assert 'CUBE_SOURCE_TRAINING_TOKEN' not in values
    assert 'control node token' in result.stderr
    bundle = (oneclick / 'build-release-bundle.sh').read_text()
    assert 'source_training.py train.py training_decode.py training_profile.py training_probes.py compare_pagemap.py' in bundle
    assert '${ROOT_DIR}/scripts/source-training/${source}' in bundle
    assert '${PACKAGE_ROOT}/source-training/scripts/source-training/${source}' in bundle
    assert 'source-training/bin/cube-bench' in bundle
    assert 'ONE_CLICK_CUBE_BENCH_BIN' in (oneclick / 'build-release-bundle-builder.sh').read_text()
    # Exercise imports using only the installed runtime layout, outside the repo.
    installed = root / 'standalone/source-training'
    worker = installed / 'scripts/source-training'
    worker.mkdir(parents=True)
    repository = oneclick.parents[1]
    for name in ('source_training.py', 'train.py', 'training_decode.py', 'training_profile.py', 'training_probes.py', 'compare_pagemap.py'):
        shutil.copy2(repository / 'scripts/source-training' / name, worker / name)
    shutil.copy2(repository / 'scripts/cow_pages.py', installed / 'scripts/cow_pages.py')
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE='1', PYTHONPATH='')
    subprocess.run([sys.executable, str(worker / 'train.py')],
                   cwd=root, env=env, capture_output=True, text=True, check=True)
    subprocess.run([sys.executable, str(worker / 'source_training.py'), '--help'],
                   cwd=root, env=env, capture_output=True, text=True, check=True)
    subprocess.run([sys.executable, '-c',
                    'import pathlib, sys; sys.path.insert(0, sys.argv[1]); '
                    'import source_training, train, training_profile; '
                    'assert source_training.ROOT == pathlib.Path(sys.argv[2]).resolve(); '
                    'assert training_profile.ROOT == pathlib.Path(sys.argv[2]).resolve(); '
                    'assert "quick_driver" not in sys.modules', str(worker), str(installed)],
                   cwd=root, env=env, capture_output=True, text=True, check=True)
print('source training installation fixtures PASS')
PY
