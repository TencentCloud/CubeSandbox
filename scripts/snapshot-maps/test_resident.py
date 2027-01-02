import unittest

from snapshot_maps import compare, parse

FIELD = "resident_file_overlap_upper_bytes"


def sample(anon=0, rss=16, ino=42, offset=0):
    return parse([f"1000-5000 rw-p {offset:x} 08:01 {ino} /snap",
                  f"Rss: {rss} kB", "Pss: 0 kB", f"Anonymous: {anon} kB"],
                 (8, 1, ino))


class TestResident(unittest.TestCase):
    def test_bounds(self):
        for right, expected in [(sample(), 16384), (sample(12), 4096),
                                (sample(16), 0), (sample(rss=0), 0),
                                (sample(ino=43), 0), (sample(offset=12288), 4096)]:
            for a, b in [(sample(), right), (right, sample())]:
                self.assertEqual(compare(a, b)[FIELD], expected)
        maps = parse(["1000-5000 rw-p 0 08:01 42 /snap"], (8, 1, 42))
        self.assertIsNone(compare(maps, sample())[FIELD])

    def test_invalid(self):
        with self.assertRaises(ValueError):
            sample(anon=12, rss=4)
