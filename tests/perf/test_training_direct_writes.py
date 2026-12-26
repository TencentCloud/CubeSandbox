import training_test_paths  # noqa: F401
import collections
import json
from pathlib import Path
import re
import tempfile
import unittest

from training_decode import CREATE_RETURN_WINDOW, reconstruct


class DirectWriteTests(unittest.TestCase):
    def fixture(self, root, direct_vms=16):
        (root / "config.json").write_text(
            json.dumps(
                {
                    "group": "fixture",
                    "vcpu_count": 2,
                    "host_page_size": 4096,
                    "cow_attribution": {"mode": "x86-steal-v1"},
                }
            )
        )
        (root / "source-before.json").write_text(
            json.dumps(
                {
                    "fingerprint": {"dev": 11, "ino": 22, "len": 128 * 4096},
                }
            )
        )
        (root / "window.json").write_text(json.dumps({"mono_start": 10, "mono_end": 11}))
        index, events = [], []
        for vm in range(20):
            start, tid = (vm + 1) * 0x100000, 100 + vm * 2
            index.append(
                {
                    "id": "vm" + str(vm),
                    "tids": [tid, tid + 1],
                    "vcpu_count": 2,
                    "mapped_source_regions": [
                        {
                            "start": start,
                            "end": start + 128 * 4096,
                            "offset": 0,
                            "dev": 11,
                            "inode": 22,
                        }
                    ],
                }
            )
            # Reproduce a direct guest-page COW before this TID's first PFN call.
            if vm < direct_vms:
                events += [
                    (tid, "steal_in", "msr=0x63001 vcpu_id=0"),
                    (tid, "cow", "address=" + hex(start + 99 * 4096)),
                    (tid, "steal_out", ""),
                ]
            events += [
                (tid, "pfn_in", "gfn=42 foll=1"),
                (tid, "cow", "address=" + hex(start + 42 * 4096)),
                (tid, "pfn_out", ""),
            ]
        (root / "index.json").write_text(json.dumps(index))
        (root / "events.txt").write_text(
            "".join(f"{tid} 10.100000000: fixture:{event}: {args}\n" for tid, event, args in events)
        )
        for name in ("perf-record.log", "decode.log"):
            (root / name).write_text("")
        self.stats(root)

    def stats(self, root):
        counts = collections.Counter(re.findall(r"fixture:(\w+):", (root / "events.txt").read_text()))
        (root / "raw-perf-stats.txt").write_text(
            "".join(
                f"fixture:{event} stats:\n SAMPLE events: {counts[event]}\n"
                for event in ("pfn_in", "pfn_out", "cow", "steal_in", "steal_out")
            )
        )

    def test_direct_first_cow_is_attributed_with_same_16_of_20_threshold(self):
        for count in (15, 16, 20):
            with self.subTest(direct_vms=count), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root, count)
                result = reconstruct(root)
                self.assertEqual(result["frequencies"], {"42": 20, "99": count})
                self.assertEqual(result["selected_pages"], 2 if count >= 16 else 1)
                self.assertEqual(result["cow_route_counts"], {"steal": count, "pfn": 20})
                self.assertEqual(result["pending_at_end"], 0)
                self.assertEqual(result["boundary"], {})

    def test_unknown_first_cow_missing_entry_and_missing_return_still_fail(self):
        for mutation in (
            lambda text: text.replace(
                "100 10.100000000: fixture:steal_in: msr=0x63001 vcpu_id=0\n", "", 1
            ),
            lambda text: text.replace("100 10.100000000: fixture:steal_out: \n", "", 1),
            lambda text: text + "100 12.100000000: fixture:cow: address=0x163000\n",
        ):
            with self.subTest(mutation=mutation), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root)
                (root / "events.txt").write_text(mutation((root / "events.txt").read_text()))
                self.stats(root)
                with self.assertRaisesRegex(ValueError, "lost/unpaired"):
                    reconstruct(root)
                self.assertFalse((root / "selected.pages").exists())

    def test_source_address_cpu_and_msr_ownership_are_required(self):
        replacements = (
            ("msr=0x63001 vcpu_id=0", "msr=0x63001 vcpu_id=1"),
            ("msr=0x63001", "msr=0x63000"),  # disabled MSR
            ("msr=0x63001", "msr=0x63003"),  # reserved bit
            ("msr=0x63001", "msr=0x10000000000000001"),
            ("address=0x163000", "address=0x99999999"),
            ("address=0x163000", "address=0x10000000000000000"),
            ("address=0x163000", "unavailable=0x163000"),
        )
        for before, after in replacements:
            with self.subTest(after=after), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root)
                (root / "events.txt").write_text(
                    (root / "events.txt").read_text().replace(before, after, 1)
                )
                self.stats(root)
                with self.assertRaises(ValueError):
                    reconstruct(root)
                self.assertFalse((root / "selected.pages").exists())

    def test_missing_mismatched_and_ambiguous_source_mappings_refuse_training(self):
        for fault in ("missing", "device", "inode", "overlap", "unaligned"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root)
                index = json.loads((root / "index.json").read_text())
                regions = index[0]["mapped_source_regions"]
                if fault == "missing":
                    index[0].pop("mapped_source_regions")
                elif fault == "device":
                    regions[0]["dev"] += 1
                elif fault == "inode":
                    regions[0]["inode"] += 1
                elif fault == "overlap":
                    regions.append(regions[0].copy())
                else:
                    regions[0]["start"] += 1
                (root / "index.json").write_text(json.dumps(index))
                with self.assertRaises(ValueError):
                    reconstruct(root)

    def test_return_must_match_innermost_call_and_cross_tid_entry_cannot_pair(self):
        for fault in ("wrong_return_order", "foreign_tid"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root)
                text = (root / "events.txt").read_text()
                if fault == "wrong_return_order":
                    text = text.replace(
                        "100 10.100000000: fixture:steal_in:",
                        "100 10.100000000: fixture:pfn_in: gfn=42 foll=1\n"
                        "100 10.100000000: fixture:steal_in:",
                        1,
                    )
                    text = text.replace(
                        "100 10.100000000: fixture:steal_out:", "100 10.100000000: fixture:pfn_out:", 1
                    )
                else:
                    text = text.replace(
                        "100 10.100000000: fixture:steal_in:", "999 10.100000000: fixture:steal_in:", 1
                    )
                (root / "events.txt").write_text(text)
                self.stats(root)
                with self.assertRaisesRegex(ValueError, "lost/unpaired"):
                    reconstruct(root)

    def test_direct_fault_outside_source_is_checked_even_after_create_returns(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.fixture(root)
            cfg = json.loads((root / "config.json").read_text())
            cfg["selection_window"] = CREATE_RETURN_WINDOW
            (root / "config.json").write_text(json.dumps(cfg))
            (root / "window.json").write_text(json.dumps(dict(mono_start_ns=10**10, mono_end_ns=11*10**9)))
            (root / "benchmark.json").write_text(json.dumps(dict(
                config=dict(selection_window=CREATE_RETURN_WINDOW, total=20, concurrency=1, warmup=0, mode="create-only"),
                raw=[dict(seq=i+1, sandbox_id="vm"+str(i), create_return_mono_ns=10**10+i+1) for i in range(20)],
            )))
            events = (root / "events.txt").read_text()
            events = re.sub(r"fixture:cow: address=0x[0-9a-f]+", "fixture:cow: address=0x1", events, count=1)
            (root / "events.txt").write_text(events)
            with self.assertRaisesRegex(ValueError, "outside the exact source mapping"):
                reconstruct(root)
            self.assertFalse((root / "selected.pages").exists())

    def test_optional_zero_hit_direct_probes_do_not_require_guest_steal_feature(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.fixture(root, 0)
            stats = (root / "raw-perf-stats.txt").read_text()
            stats = re.sub(r"fixture:steal_\w+ stats:\n SAMPLE events: 0\n", "", stats)
            (root / "raw-perf-stats.txt").write_text(stats)
            result = reconstruct(root)
            self.assertEqual(result["selected_pages"], 1)
            self.assertEqual(result["raw_event_counts"]["steal_in"], 0)

    def test_direct_raw_counts_unknown_events_and_loss_remain_strict(self):
        for fault in ("raw", "event", "lost"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.fixture(root)
                if fault == "raw":
                    (root / "raw-perf-stats.txt").write_text(
                        (root / "raw-perf-stats.txt")
                        .read_text()
                        .replace(
                            "fixture:steal_in stats:\n SAMPLE events: 16",
                            "fixture:steal_in stats:\n SAMPLE events: 15",
                        )
                    )
                elif fault == "event":
                    with (root / "events.txt").open("a") as stream:
                        stream.write("100 10.1: fixture:unknown: x=1\n")
                    self.stats(root)
                else:
                    (root / "perf-record.log").write_text("1 chunks lost\n")
                with self.assertRaises(ValueError):
                    reconstruct(root)
                self.assertFalse((root / "selected.pages").exists())

    def test_large_host_page_mode_is_not_silently_reinterpreted_as_x86(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.fixture(root)
            config = json.loads((root / "config.json").read_text())
            config["host_page_size"] = 65536
            (root / "config.json").write_text(json.dumps(config))
            with self.assertRaisesRegex(ValueError, "requires 4096-byte"):
                reconstruct(root)


if __name__ == "__main__":
    unittest.main()
