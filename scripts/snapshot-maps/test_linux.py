"""File identity and private writes on POSIX, plus live procfs checks on Linux."""
import mmap
import os
import subprocess
import sys
import unittest
from contextlib import ExitStack
from pathlib import Path
from tempfile import TemporaryDirectory

from snapshot_maps import file_key, read_pair

CHILD = """
import mmap, sys
with open(sys.argv[1], 'rb') as f:
    with mmap.mmap(f.fileno(), 0, access=mmap.ACCESS_COPY) as m:
        print(m[0], flush=True)
        for command in sys.stdin:
            if command.strip() == 'write':
                m[0] = 42
            print(m[0], flush=True)
"""


def start(stack, path):
    child = stack.enter_context(subprocess.Popen(
        [sys.executable, "-c", CHILD, str(path)],
        stdin=subprocess.PIPE, stdout=subprocess.PIPE))
    stack.callback(child.kill)
    return child


def ask(child, command):
    child.stdin.write(command + b"\n")
    child.stdin.flush()
    return child.stdout.readline()


class TestMappings(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.a = Path(tmp.name) / "a"
        self.b = Path(tmp.name) / "b"
        self.alias = Path(tmp.name) / "alias"
        for path in (self.a, self.b):
            path.write_bytes(bytes(mmap.PAGESIZE))
        os.link(self.a, self.alias)

    def test_private_write(self):
        self.assertEqual(file_key(self.a), file_key(self.alias))
        self.assertNotEqual(file_key(self.a), file_key(self.b))
        with ExitStack() as stack:
            first, second = start(stack, self.a), start(stack, self.alias)
            for child in (first, second):
                self.assertEqual(child.stdout.readline(), b"0\n")
            self.assertEqual(ask(first, b"write"), b"42\n")
            self.assertEqual(ask(second, b"read"), b"0\n")
            self.assertEqual(self.a.read_bytes()[0], 0)

    @unittest.skipUnless(sys.platform.startswith("linux"), "requires Linux procfs")
    def test_local_mappings(self):
        for second in (self.a, self.alias, self.b):
            with self.subTest(second=second.name), ExitStack() as stack:
                children = [start(stack, path) for path in (self.a, second)]
                for child in children:
                    self.assertEqual(child.stdout.readline(), b"0\n")
                pids = [child.pid for child in children]
                expected = 0 if second == self.b else mmap.PAGESIZE
                for counters in (False, True):
                    r = read_pair(pids, [self.a, second], counters)
                    self.assertEqual(r["offset_overlap_bytes"], mmap.PAGESIZE)
                    self.assertEqual(r["same_file_overlap_bytes"], expected)
                self.assertEqual(r["resident_file_overlap_upper_bytes"], expected)
                self.assertEqual(ask(children[0], b"write"), b"42\n")
                r = read_pair(pids, [self.a, second], True)
                self.assertEqual(r["same_file_overlap_bytes"], expected)
                self.assertEqual(r["resident_file_overlap_upper_bytes"], 0)
                self.assertEqual(r["left"]["smaps_kib"]["Anonymous"], mmap.PAGESIZE // 1024)
                self.assertEqual(ask(children[1], b"read"), b"0\n")
