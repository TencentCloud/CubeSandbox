import contextlib
import hashlib
import io
import json
import os
from pathlib import Path
import tempfile
import subprocess
import sys
import unittest
from unittest.mock import patch

import cow_pages as cow


class Profiles(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.memory = self.root / "memory.blob"
        self.content = b"memory image bytes" * 1000
        self.memory.write_bytes(self.content)
        self.pages = self.root / "pages"
        self.write_pages([0, 1, 10])

    def write_pages(self, pages):
        self.pages.write_text("CUBE_COW_DIAG_V1 4096\n" + "".join(f"{g:x}\n" for g in pages))

    def run_cli(self, *args):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = cow.main([args[0], "--memory-file", str(self.memory), *args[1:]])
        return code, out.getvalue(), err.getvalue()

    def register(self, *args):
        return self.run_cli("register", "--pages", str(self.pages), *args)

    def test_register_fingerprint_and_bytes_and_show(self):
        before = self.memory.stat()
        self.assertEqual(self.register()[0], 0)
        self.assertEqual(self.memory.read_bytes(), self.content)
        profile = json.loads(cow.sidecar(self.memory).read_text())
        self.assertEqual(profile["source"], cow.fingerprint(before))
        self.assertEqual(profile["source_sha256"], hashlib.sha256(self.content).hexdigest())
        self.assertEqual(profile["gfns"], [0, 1, 10])
        self.assertEqual(cow.sidecar(self.memory).stat().st_mode & 0o777, 0o600)
        self.assertTrue(json.loads(self.run_cli("show")[1])["valid"])
        self.memory.write_bytes(b"changed")
        self.assertFalse(json.loads(self.run_cli("show")[1])["valid"])

    def test_show_rejects_malformed_profiles(self):
        self.assertEqual(self.register()[0], 0)
        target = cow.sidecar(self.memory)
        original = json.loads(target.read_text())
        changes = [("enabled", 1), ("enabled", "false"), ("version", 2), ("version", True), ("page_size", 8192),
                   ("source_sha256", "not a digest"), ("source_sha256", "z" * 64),
                   ("gfns", []), ("gfns", [1, 1]), ("gfns", [2, 1]),
                   ("gfns", list(range(4097))), ("gfns", [1 << 52]),
                   ("gfns", [-1]), ("gfns", [True]), ("gfns", [1.0]),
                   ("source", {}), ("source", dict(original["source"], len=-1)),
                   ("source", dict(original["source"], mtime_nsec=1_000_000_000))]
        for key, value in changes:
            with self.subTest(field=key, value=str(value)[:40]):
                profile = dict(original, **{key: value})
                target.write_text(json.dumps(profile))
                code, output, error = self.run_cli("show")
                self.assertEqual(code, 1)
                self.assertEqual(output, "")
                self.assertIn("profile", error)

    def test_switch_preserves_source_and_pages_without_rehashing(self):
        self.assertEqual(self.register("--disabled")[0], 0)
        target = cow.sidecar(self.memory)
        original = json.loads(target.read_text())
        self.assertFalse(original["enabled"])
        with patch.object(cow, "hash_source", side_effect=AssertionError("unexpected rehash")):
            for command, enabled in [("enable", True), ("disable", False)]:
                self.assertEqual(self.run_cli(command)[0], 0)
                updated = json.loads(target.read_text())
                self.assertEqual(updated, dict(original, enabled=enabled))
                self.assertEqual(json.loads(self.run_cli("show")[1])["enabled"], enabled)
        self.assertEqual(self.memory.read_bytes(), self.content)

    def test_switch_legacy_and_stale_profile(self):
        self.assertEqual(self.register()[0], 0)
        target = cow.sidecar(self.memory)
        profile = json.loads(target.read_text())
        del profile["enabled"]
        target.write_text(json.dumps(profile))
        self.assertTrue(json.loads(self.run_cli("show")[1])["enabled"])
        self.assertEqual(self.run_cli("disable")[0], 0)
        before = target.read_bytes()
        self.memory.write_bytes(b"changed")
        self.assertEqual(self.run_cli("enable")[0], 1)
        self.assertEqual(target.read_bytes(), before)

    def test_nonregular_profiles_rejected_without_blocking(self):
        target = cow.sidecar(self.memory)
        os.mkfifo(target)
        for command in ('show', 'enable', 'disable'):
            result = subprocess.run([sys.executable, cow.__file__, command,
                                     '--memory-file', str(self.memory)],
                                    capture_output=True, text=True, timeout=3)
            self.assertEqual(result.returncode, 1)
            self.assertIn('regular', result.stderr)
            self.assertTrue(target.is_fifo())
        target.unlink()
        target.symlink_to(self.pages)
        for command in ('show', 'enable', 'disable'):
            self.assertEqual(self.run_cli(command)[0], 1)
        target.unlink()
        target.mkdir()
        self.assertEqual(self.run_cli('show')[0], 1)

    def test_oversized_profile_rejected_and_descriptor_closed(self):
        target = cow.sidecar(self.memory)
        target.write_bytes(b' ' * (cow.MAX_PROFILE_BYTES + 1))
        with patch.object(cow.os, 'close', wraps=os.close) as closed:
            self.assertEqual(self.run_cli('show')[0], 1)
            closed.assert_called_once()
        self.assertEqual(self.run_cli('disable')[0], 1)

    def test_reads_one_optional_hex_prefix(self):
        self.pages.write_text("CUBE_COW_DIAG_V1 4096\n0\n0xA\n")
        self.assertEqual(cow.read_pages(self.pages), [0, 10])
        for invalid in ("0x", "0x0x1", "0X1"):
            self.pages.write_text("CUBE_COW_DIAG_V1 4096\n" + invalid + "\n")
            with self.subTest(token=invalid), self.assertRaises(ValueError):
                cow.read_pages(self.pages)

    def test_bad_lists(self):
        for content in ["bad\n0\n", "CUBE_COW_DIAG_V1 4096\n", "CUBE_COW_DIAG_V1 4096\n1\n0\n", "CUBE_COW_DIAG_V1 4096\n1\n1\n", "CUBE_COW_DIAG_V1 4096\n10000000000000\n", "CUBE_COW_DIAG_V1 4096\n-1\n"]:
            with self.subTest(content=content):
                self.pages.write_text(content)
                self.assertEqual(self.register()[0], 1)
                self.assertFalse(cow.sidecar(self.memory).exists())
        self.write_pages(range(4097))
        self.assertEqual(self.register()[0], 1)

    def test_1852_pages_and_hash(self):
        self.write_pages(range(1852))
        self.assertEqual(self.register("--expected-sha256", "0" * 64)[0], 1)
        self.assertEqual(self.register("--expected-sha256", hashlib.sha256(self.content).hexdigest())[0], 0)
        self.assertEqual(len(json.loads(cow.sidecar(self.memory).read_text())["gfns"]), 1852)

    def test_source_change_detected(self):
        original = cow.os.fstat
        calls = []
        def changing(fd):
            calls.append(fd)
            if len(calls) == 2:
                self.memory.write_bytes(b"change during hash")
            return original(fd)
        with patch.object(cow.os, "fstat", side_effect=changing):
            code, _, error = self.register()
        self.assertEqual(code, 1)
        self.assertIn("changed while hashing", error)
        self.assertFalse(cow.sidecar(self.memory).exists())

    def test_existing_protection_and_atomic_replace_failure(self):
        self.assertEqual(self.register()[0], 0)
        target = cow.sidecar(self.memory)
        old = target.read_bytes()
        self.write_pages([9])
        self.assertEqual(self.register()[0], 1)
        self.assertEqual(target.read_bytes(), old)
        with patch.object(cow.os, "replace", side_effect=OSError("publish failed")):
            self.assertEqual(self.register("--replace")[0], 1)
        self.assertEqual(target.read_bytes(), old)
        self.assertEqual(sorted(p.name for p in self.root.iterdir()), ["memory.blob", "memory.blob.cow-pages.json", "pages"])
        self.assertEqual(self.register("--replace")[0], 0)
        self.assertEqual(json.loads(target.read_text())["gfns"], [9])

    def test_remove_only_sidecar_and_missing_source(self):
        self.assertEqual(self.register()[0], 0)
        self.assertEqual(self.run_cli("remove")[0], 0)
        self.assertEqual(self.memory.read_bytes(), self.content)
        self.assertTrue(self.pages.exists())
        self.assertFalse(cow.sidecar(self.memory).exists())
        self.memory.unlink()
        self.assertEqual(self.run_cli("remove")[0], 1)

    def test_canonical_symlink_and_nonregular_empty_source(self):
        alias = self.root / "alias"
        alias.symlink_to(self.memory)
        self.assertEqual(cow.source_path(alias), self.memory.resolve())
        self.memory.write_bytes(b"")
        self.assertEqual(self.register()[0], 1)
        self.memory.unlink()
        self.memory.mkdir()
        self.assertEqual(self.register()[0], 1)


if __name__ == "__main__":
    unittest.main()
