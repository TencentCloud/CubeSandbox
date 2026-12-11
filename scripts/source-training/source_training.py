"""Shared node-local training task. Creation remains successful on training failure."""
import argparse
import contextlib
import fcntl
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import platform
import sys
import time
import uuid

import train
import training_profile

ROOT = Path(__file__).resolve().parents[2]
DEFAULT_REGISTRY = '/data/cube-training'
# Version 4 ends each sandbox's selection window at its Create response.
# Do not reuse an older capture merely because its source/runtime still match.
TRAINING_PROTOCOL_VERSION = 4


def registry_path(value=None):
    return Path(value or os.environ.get('CUBE_TRAINING_REGISTRY', DEFAULT_REGISTRY)).resolve()


def check_source(source_id, section=None):
    if not train.valid_source_id(source_id):
        raise ValueError('invalid training source ID')
    if section and (section not in ('3.2', '4.3') or source_id.startswith('tpl-') != (section == '3.2')):
        raise ValueError('source kind differs from section; 4.6 does not use pretraining')


def read(path):
    return json.loads(Path(path).read_text())


def save(path, value):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + '.' + uuid.uuid4().hex + '.tmp')
    try:
        with temporary.open('x') as stream:
            os.chmod(temporary, 0o600)
            json.dump(value, stream, sort_keys=True, indent=2)
            stream.write('\n'); stream.flush(); os.fsync(stream.fileno())
        os.replace(temporary, path)
    finally:
        temporary.unlink(missing_ok=True)


def validate_create_returns(directory, manifest, config):
    """Require digest-checked response boundaries before publishing or reusing v4."""
    required = {'config.json', 'benchmark.json', 'index.json', 'window.json'}
    # training_source already verified every digest declared by this manifest.
    if not required.issubset(manifest['evidence_sha256']):
        raise ValueError('per-sandbox Create evidence digests missing')
    if config.get('source_id') != manifest['source_id']:
        raise ValueError('Create evidence source differs from the manifest')
    report = read(directory / 'benchmark.json')
    try:
        train.validate_benchmark(report, manifest['source_id'])
    except RuntimeError as error:
        raise ValueError(str(error)) from error
    owned = [row['id'] for row in read(directory / 'index.json')]
    train.create_return_cutoffs(config.get('selection_window'), report, owned, read(directory / 'window.json'))


def discover(source_id, section, registry_root=None, runtime_sha256=None, require_runtime=True):
    """Return a validated training directory; never silently accept stale inputs."""
    check_source(source_id, section)
    registry = registry_path(registry_root)
    entry = read(registry / 'sources' / (source_id + '.json'))
    directory = Path(entry['training_dir']).resolve(strict=True)
    if (registry / 'tasks') not in directory.parents:
        raise ValueError('training directory is outside registry')
    if entry['source_id'] != source_id or entry['kernel'] != platform.release():
        raise ValueError('training source or kernel differs; retrain this source')
    manifest_path = directory / 'training-manifest.json'
    if train.sha(manifest_path) != entry['manifest_sha256']:
        raise ValueError('training manifest digest changed')
    manifest, memory, enabled = training_profile.training_source(directory, section)
    if manifest['source_id'] != source_id or entry['source_fingerprint'] != manifest['source_fingerprint']:
        raise ValueError('training source binding differs')
    config = read(directory / 'config.json')
    if entry.get('training', {}).get('version', 0) >= 4 or 'selection_window' in config:
        validate_create_returns(directory, manifest, config)
    binaries = config['runtime_binaries']
    if not binaries or len(set(binaries.values())) != 1:
        raise ValueError('training runtime identity missing')
    expected = next(iter(binaries.values()))
    if require_runtime and runtime_sha256 is not None and runtime_sha256 != expected:
        raise ValueError('training runtime differs; retrain this source')
    if entry['runtime_sha256'] != expected or (require_runtime and any(train.sha(p) != digest for p, digest in binaries.items())):
        raise ValueError('training runtime binary changed')
    return directory


def resolve_memory(source_id, volumes_root):
    check_source(source_id)
    volumes = Path(volumes_root).resolve(strict=True)
    name = 'tpl-' + source_id + '-memory'
    direct = volumes / name / name
    matches = [direct] if direct.is_file() else list(volumes.glob('*/' + name))
    if len(matches) != 1:
        raise ValueError('source memory missing or ambiguous')
    memory = matches[0].resolve(strict=True)
    if volumes not in memory.parents or not memory.is_file():
        raise ValueError('source memory escapes volumes root')
    return memory


def profile_tool():
    spec = importlib.util.spec_from_file_location('source_training_profile', ROOT / 'scripts/cow_pages.py')
    tool = importlib.util.module_from_spec(spec); spec.loader.exec_module(tool)
    return tool


def train_source(args, execute=None):
    """Fail fast on a busy node before hashing or touching a source."""
    result = dict(source_id=args.source_id, status='FAILED', training_dir=None, manifest_path=None)
    try:
        with contextlib.ExitStack() as locks:
            node_lock = None
            for path in (getattr(args, 'controller_lock', '/tmp/cube-cow-switch-controller.lock'), args.lock):
                node_lock = locks.enter_context(open(path, 'a'))
                try:
                    fcntl.flock(node_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                except BlockingIOError:
                    return dict(result, status='BUSY', warning='node is running a benchmark or training task')
            return _train_source_locked(args, execute or train.execute, node_lock)
    except OSError as error:
        return dict(result, warning=str(error))


def activate_profile(tool, directory, section):
    # Explicit training opts this source into preparation. Ordinary sandbox
    # creation and benchmark clients need no training-specific parameters.
    _, memory, enabled = training_profile.training_source(directory, section)
    if enabled:
        return
    profile = tool.read_profile(tool.sidecar(memory))
    profile['enabled'] = True
    tool.publish(tool.sidecar(memory), profile, replace=True)


def register_profile(index, entry, tool, memory, candidate):
    """Publish a validated profile last; preserve the previous registration if activation fails."""
    index.parent.mkdir(parents=True, exist_ok=True)
    previous = index.with_name('.' + index.name + '.' + uuid.uuid4().hex + '.previous')
    try:
        # A link preserves the original bytes and permits rollback even if a
        # later write runs out of space. Both names are on the registry filesystem.
        try:
            os.link(index, previous)
        except FileNotFoundError:
            pass
        with train.control_publication():
            save(index, entry)
            try:
                tool.publish(tool.sidecar(memory), candidate, replace=True)
            except BaseException:
                if previous.exists():
                    os.replace(previous, index)
                else:
                    index.unlink()
                raise
    finally:
        previous.unlink(missing_ok=True)


def _train_source_locked(args, execute, node_lock):
    section = '3.2' if args.kind == 'template' else '4.3'
    check_source(args.source_id, section)
    if args.kind == 'snapshot' and not args.template_id:
        raise ValueError('snapshot training requires its origin template ID')
    registry = registry_path(args.registry_root)
    result = dict(source_id=args.source_id, status='FAILED', training_dir=None, manifest_path=None)
    try:
        collector = getattr(args, 'collector', 'pagemap')
        if collector == 'perf' and train.K.read_text().strip():
            return dict(result, status='BUSY', warning='node has existing kprobes')
        live_pids = train.vms()
        origin = train.active_snapshot_origin(args, live_pids)
        if live_pids and not origin and train.vms():
            return dict(result, status='BUSY', warning='node has unrelated running sandboxes')
        memory = Path(args.memory_file).resolve(strict=True) if args.memory_file else resolve_memory(args.source_id, args.volumes_root)
        tool = profile_tool()
        source, source_sha = tool.hash_source(memory)
        if not args.runtime_binary or any(train.sha(p) != args.runtime_sha256 for p in args.runtime_binary):
            raise ValueError('runtime identity mismatch')
        if platform.release() != args.expected_kernel:
            raise ValueError('kernel differs from the configured training kernel')
        binding = dict(source_id=args.source_id, source_fingerprint=source, source_sha256=source_sha,
            kernel=args.expected_kernel, host_page_size=os.sysconf('SC_PAGE_SIZE'),
            runtime_sha256=args.runtime_sha256, template_id=args.template_id,
            training=dict(collector=collector, samples=20, concurrency=1, warmup=0, threshold=16, version=TRAINING_PROTOCOL_VERSION))
        key = hashlib.sha256(json.dumps(binding, sort_keys=True).encode()).hexdigest()
        task = registry / 'tasks' / key
        task.mkdir(parents=True, exist_ok=True)
        try:
            directory = discover(args.source_id, section, registry, args.runtime_sha256)
            cached = read(registry / 'sources' / (args.source_id + '.json'))
            cached_key = cached['key'] if cached.get('training') == binding['training'] else None
        except (OSError, ValueError, KeyError, TypeError):
            cached_key = None
        if cached_key == key:
            try:
                activate_profile(tool, directory, section)
            except (OSError, ValueError, KeyError, TypeError) as error:
                return dict(result, warning=str(error))
            return dict(result, status='REUSED', training_dir=str(directory), manifest_path=str(directory / 'training-manifest.json'))
        previous = task / 'result.json'
        if (previous.exists() or (task / 'intent.json').exists()) and not args.retry:
            return dict(result, warning='previous training did not produce a reusable result; explicitly retry training')
        directory = task / ('run-' + uuid.uuid4().hex)
        save(task / 'intent.json', dict(binding=binding, status='TRAINING', started=time.time(), training_dir=str(directory)))
        training_args = argparse.Namespace(**vars(args))
        training_args.origin_sandbox = origin
        training_args.memory_file = memory; training_args.out = directory
        execute(training_args, held_lock=node_lock)
        manifest = read(directory / 'training-manifest.json')
        if manifest.get('status') != 'VALIDATED_TRAINING' or manifest.get('source_sha256') != source_sha:
            raise ValueError('training manifest is not validated for the fixed source')
        if manifest.get('collector', 'perf') != collector:
            raise ValueError('training manifest collector differs from the requested collector')
        pages = tool.read_pages(directory / manifest['pages_file'])
        if pages is None or tool.fingerprint(memory.stat()) != source:
            raise ValueError('source changed during training')
        candidate = dict(version=1, page_size=4096, source=source, source_sha256=source_sha,
                         gfns=pages, enabled=True)
        verified, verified_memory, _ = training_profile.training_source(directory, section, candidate=candidate)
        if verified_memory != memory or verified['source_id'] != args.source_id:
            raise ValueError('training manifest belongs to a different source')
        if binding['training']['version'] >= 4:
            validate_create_returns(directory, verified, read(directory / 'config.json'))
        entry = dict(binding, key=key, training_dir=str(directory), manifest_sha256=train.sha(directory / 'training-manifest.json'))
        completed = dict(result, status='TRAINED', training_dir=str(directory), manifest_path=str(directory / 'training-manifest.json'))
        save(task / 'result.json', completed)
        register_profile(registry / 'sources' / (args.source_id + '.json'), entry,
                         tool, memory, candidate)
        return completed
    except BaseException as error:
        if not isinstance(error, (Exception, SystemExit, KeyboardInterrupt)):
            raise
        result['warning'] = str(error)
        if 'task' in locals():
            save(task / 'result.json', result)
        return result


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('command', choices=['train', 'discover'])
    parser.add_argument('--collector', choices=['pagemap', 'perf'], default='pagemap')
    parser.add_argument('--kind', choices=['template', 'snapshot'])
    parser.add_argument('--section', choices=['3.2', '4.3'])
    parser.add_argument('--source-id', required=True)
    parser.add_argument('--template-id')
    parser.add_argument('--memory-file', type=Path)
    parser.add_argument('--volumes-root', type=Path, default=Path('/data/cubelet/storage/xfs/objects/volumes'))
    parser.add_argument('--runtime-binary', type=Path, action='append')
    parser.add_argument('--runtime-sha256')
    parser.add_argument('--expected-kernel')
    parser.add_argument('--cube-bench', type=Path)
    parser.add_argument('--registry-root', type=Path)
    parser.add_argument('--retry', action='store_true')
    parser.add_argument('--training-node-ip', help='catalog-selected worker IP for training sandbox placement')
    parser.add_argument('--master-ip', default='127.0.0.1')
    parser.add_argument('--master-port', type=int, default=8089)
    parser.add_argument('--deployment-role', choices=['control', 'compute'],
                        default=os.environ.get('CUBE_SOURCE_TRAINING_ROLE', 'control'))
    parser.add_argument('--vmm-log', type=Path, default=Path('/data/log/CubeVmm/vmm.log'))
    parser.add_argument('--lock', default=os.environ.get('CUBE_COW_LOCK', '/tmp/cube-cow-benchmark.lock'))
    parser.add_argument('--controller-lock', default=os.environ.get('CUBE_COW_CONTROLLER_LOCK', '/tmp/cube-cow-switch-controller.lock'))
    args = parser.parse_args(argv)
    if (ROOT / 'bin').is_dir():
        os.environ['PATH'] = str(ROOT / 'bin') + os.pathsep + os.environ.get('PATH', '')
    if args.command == 'discover':
        if args.section is None:
            parser.error('discover requires --section')
        try:
            directory = discover(args.source_id, args.section, args.registry_root, args.runtime_sha256)
            result = dict(source_id=args.source_id, status='REUSED', training_dir=str(directory), manifest_path=str(directory / 'training-manifest.json'))
        except (OSError, ValueError, KeyError, TypeError) as error:
            result = dict(source_id=args.source_id, status='FAILED', warning=str(error))
        print(json.dumps(result, sort_keys=True))
        return 0
    if not all([args.kind, args.runtime_binary, args.runtime_sha256, args.expected_kernel, args.cube_bench]):
        parser.error('train requires kind/runtime-binary/runtime-sha256/expected-kernel/cube-bench')
    if os.geteuid() != 0 or platform.system() != 'Linux':
        print(json.dumps(dict(source_id=args.source_id, status='FAILED', warning='training requires node-local Linux root')))
        return 0
    print(json.dumps(train_source(args), sort_keys=True))
    return 0


if __name__ == '__main__':
    sys.exit(main())
