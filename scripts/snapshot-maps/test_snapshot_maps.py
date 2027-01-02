import random
import unittest
from unittest.mock import patch
from pathlib import Path
from tempfile import TemporaryDirectory

import snapshot_maps as sm

KEY = (8, 10, 42)
A = "1000-5000 rw-p 00000000 08:0a 42 /mem file"
B = "8000-c000 rw-p 00002000 08:0a 42 /alias (deleted)"
STATS = ["Rss: 12 kB", "Pss: 7 kB", "Anonymous: 2 kB"]


class TestMaps(unittest.TestCase):
    def test_overlap(self):
        for lines, key, expected in [
            ([B], KEY, 8192), ([B, B.replace("8000-c000", "d000-11000")], KEY, 8192),
            ([B.replace("42", "43")], (8, 10, 43), 0),
            ([B.replace("08:", "09:")], (9, 10, 42), 0),
            ([B.replace("00002000", "00004000")], KEY, 0),
            ([B.replace("42", "0"), B], KEY, 8192),
        ]:
            with self.subTest(lines=lines):
                report = sm.compare(sm.parse([A], KEY), sm.parse(lines, key))
                self.assertEqual(report["same_file_overlap_bytes"], expected)
                self.assertIsNone(report["right"]["smaps_kib"])
                if key != KEY:
                    self.assertEqual(report["offset_overlap_bytes"], 8192)

    def test_counters(self):
        lines = [A, *STATS, B.replace("42", "0"), *STATS, B, *STATS]
        _, _, info = sm.parse(lines, KEY)
        self.assertEqual(info["smaps_kib"], {"Rss": 24, "Pss": 14, "Anonymous": 4})
        self.assertEqual(info["mapped_unique_bytes"], 24576)

    def test_invalid(self):
        for lines in [[], [A.replace("42", "0")], [A, "Pss: 0 kB"], [A, *STATS, B],
                      ["1000-bad header"], [A, "Rss: -1 kB"], [A, *STATS, *STATS]]:
            with self.subTest(lines=lines), self.assertRaises(ValueError):
                sm.parse(lines, KEY)
        with self.assertRaises(ValueError):
            sm.read_pair([42, 42], [], False)

    def test_random_intervals(self):
        rng = random.Random(1934)
        for _ in range(1000):
            def generate():
                pairs = [sorted(rng.sample(range(65), 2)) for _ in range(rng.randrange(1, 16))]
                return (KEY, sm.merge(pairs), {}), {x for a, b in pairs for x in range(a, b)}
            a, x = generate()
            b, y = generate()
            self.assertEqual(sm.compare(a, b)["same_file_overlap_bytes"], len(x & y))

    def test_proc_fixture(self):
        with TemporaryDirectory() as tmp, patch.object(sm, "Path", return_value=Path(tmp)):
            snap = Path(tmp) / "snapshot"
            snap.touch()
            major, minor, ino = sm.file_key(snap)
            for pid, line in enumerate([A, B], 1):
                root = Path(tmp) / str(pid)
                root.mkdir()
                (root / "status").write_text(f"Tgid:\t{pid}\n")
                (root / "stat").write_text(str(pid) + " (guest ) vm) S" + " 1" * 19)
                header = line.replace("08:0a 42", f"{major:x}:{minor:x} {ino}")
                (root / "smaps").write_text("\n".join([header, *STATS]))
            result = sm.read_pair([1, 2], [snap, snap], True)
            self.assertEqual(result["same_file_overlap_bytes"], 8192)
            with patch.object(sm, "file_key", side_effect=[(major, minor, ino)] * 3 + [KEY]):
                with self.assertRaisesRegex(ValueError, "changed"):
                    sm.read_pair([1, 2], [snap, snap], True)

            for status in ("Tgid: 1", "Pid: 2"):
                (root / "status").write_text(status)
                with self.assertRaisesRegex(ValueError, "process leader"):
                    sm.read_pair([1, 2], [snap, snap], True)


if __name__ == "__main__":
    unittest.main()
