import io
import json
import tempfile
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts/source-training"))
from compare_pagemap import compare
from train import select_pagemap_samples


class PagemapComparisonTests(unittest.TestCase):
    def capture(self):
        perf = {"host_page_size": 65536, "pages_by_vm": {}}
        shim, cubelet = [], []
        for index in range(20):
            sid = f"sandbox-{index}"
            perf["pages_by_vm"][sid] = [0, 16] if index < 16 else [0]
            regions = [{"gpa": 0, "length": 65536}]
            if index == 0:
                regions.append({"gpa": 131072, "length": 65536})
            shim.append(json.dumps({"LogContent":
                f"COW_TRAINING_PAGEMAP_RANGE {sid} 0 {json.dumps(regions)}"}))
            shim.append(json.dumps({"LogContent":
                f"COW_TRAINING_PAGEMAP_DONE {sid} 65536 100 128 0 {len(regions)}"}))
            cubelet.append(f"COW_TRAINING_PAGEMAP_RPC {sid} 200")
        return perf, shim, cubelet

    def test_overlap_distinguishes_single_sample_from_threshold(self):
        perf, shim, cubelet = self.capture()
        result = compare(perf, "\n".join(shim), "\n".join(cubelet))
        self.assertEqual(result["profiles_16_of_20"]["jaccard"], 0.5)
        sample = result["samples"]["sandbox-0"]
        self.assertEqual(sample["pagemap_vs_perf"]["intersection"], 1)
        self.assertEqual(sample["pagemap_vs_perf"]["jaccard"], 1 / 3)
        self.assertEqual(sample["pagemap_vs_pagemap_profile"]["right_coverage"], 1)
        self.assertEqual(sample["rpc_us"], 200)

    def test_missing_chunk_is_rejected(self):
        perf, shim, cubelet = self.capture()
        with self.assertRaisesRegex(ValueError, "missing pagemap chunks"):
            compare(perf, "\n".join(shim[1:]), "\n".join(cubelet))


    def test_default_selection_filters_a_single_outlier_without_rpc_logging(self):
        perf, shim, _ = self.capture()
        with tempfile.TemporaryDirectory() as work:
            out = Path(work)
            stream = io.StringIO("\n".join(shim) + "\n")
            report = select_pagemap_samples(out, stream, perf["pages_by_vm"], 65536)
            self.assertEqual(report["selected_pages"], 1)
            self.assertEqual((out / "selected.pages").read_text(), "CUBE_COW_DIAG_V1 4096\n0\n")
            self.assertEqual(report["pages_by_vm"]["sandbox-0"], [0, 32])
