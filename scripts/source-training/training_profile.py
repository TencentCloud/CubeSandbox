"""Validate frozen source-training evidence and registered page profiles."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import time

ROOT = Path(__file__).resolve().parents[2]


def digest(path):
    value = hashlib.sha256()
    with Path(path).open('rb') as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b''):
            value.update(chunk)
    return value.hexdigest()


def validate_training_page_size(manifest):
    # Legacy manifests describe 4KiB-host training; do not reinterpret their
    # evidence on a larger-page kernel even though profile addresses are 4KiB.
    trained = manifest.get('host_page_size', 4096)
    current = os.sysconf('SC_PAGE_SIZE')
    for value in (trained, current):
        if type(value) is not int or value not in (4096, 16384, 65536):
            raise ValueError('unsupported training or current host page size')
    if trained != current:
        raise ValueError('training host page size differs from current host; retrain this source')
    for field, expected in (('kvm_gfn_unit_bytes', trained), ('profile_page_size', 4096)):
        if field in manifest and (type(manifest[field]) is not int or manifest[field] != expected):
            raise ValueError('inconsistent training page unit: ' + field)


def training_source(directory, section, *, candidate=None):
    """Validate the frozen evidence against the candidate or the runtime's installed profile."""
    directory = Path(directory).resolve(strict=True)
    manifest = json.loads((directory / 'training-manifest.json').read_text())
    validate_training_page_size(manifest)
    if (manifest.get('schema_version') != 1 or manifest.get('status') != 'VALIDATED_TRAINING'
            or manifest.get('section') != section or manifest.get('probes_closed') is not True):
        raise ValueError('training manifest is not validated for this section')
    if not isinstance(manifest.get('frozen_at_epoch'), (int, float)) or not 0 < manifest['frozen_at_epoch'] <= time.time():
        raise ValueError('invalid training freeze time')
    evidence = manifest.get('evidence_sha256')
    if not isinstance(evidence, dict) or not evidence:
        raise ValueError('training evidence hashes missing')
    for name, expected in evidence.items():
        path = (directory / name).resolve(strict=True)
        if directory not in path.parents or digest(path) != expected:
            raise ValueError('training evidence digest mismatch: ' + name)
    pages = (directory / manifest['pages_file']).resolve(strict=True)
    if directory not in pages.parents or digest(pages) != manifest['pages_sha256']:
        raise ValueError('training pages path or digest mismatch')
    spec = importlib.util.spec_from_file_location('quick_cow_pages', ROOT / 'scripts/cow_pages.py')
    tool = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(tool)
    gfns = tool.read_pages(pages)
    if type(manifest.get('expected_pages')) is not int or len(gfns) != manifest['expected_pages']:
        raise ValueError('training page count mismatch')
    memory = tool.source_path(manifest['memory_file'])
    profile = tool.read_profile(tool.sidecar(memory)) if candidate is None else candidate
    tool.validate_profile(profile)
    if (manifest.get('source_fingerprint') != tool.fingerprint(memory.stat())
            or profile['source'] != manifest['source_fingerprint'] or profile['gfns'] != gfns
            or profile['source_sha256'] != manifest['source_sha256']):
        raise ValueError('registered profile does not match frozen training source')
    if not manifest.get('template_id') or (section == '4.3' and not manifest.get('snapshot_id')):
        raise ValueError('training source ID missing')
    return manifest, memory, profile.get('enabled', True)
