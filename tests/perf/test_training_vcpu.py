"""Source CPU metadata and owner-thread validation for 1/2/4-vCPU captures."""

import training_test_paths  # noqa: F401
from contextlib import ExitStack
from pathlib import Path
import json
import os
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import train
from training_decode import reconstruct


class TrainingVcpuTests(unittest.TestCase):
    def query(self, kind, request, source_id=None):
        source_id = source_id or ("tpl-test" if kind == "template" else "snap-test")
        source = {
            "template_id" if kind == "template" else "snapshot_id": source_id,
            "status": "READY",
            "create_request": request,
        }
        response = dict(ret={"ret_code": 200})
        response.update(source if kind == "template" else {"snapshot": source})
        result = SimpleNamespace(returncode=0, stdout=json.dumps(response))
        with patch.object(train.subprocess, "run", return_value=result) as run:
            count = train.source_vcpu_count(source_id, kind, "controller", 8089)
        command = run.call_args.args[0]
        self.assertEqual(command[:5], ["cubemastercli", "--address", "controller", "--port", "8089"])
        self.assertIn("--include-request", command)
        self.assertIn("--template-id" if kind == "template" else "--snapshot-id", command)
        return count

    def test_fixed_source_cpu_quantities_and_rounding(self):
        for quantities, count in [
            (["1"], 1),
            (["2"], 2),
            (["4"], 4),
            (["500m", "500m"], 1),
            (["1001m"], 2),
            (["0.1", "0.9"], 1),
            (["0.1", "0.9001"], 2),
            (["1000000u"], 1),
            (["1e0"], 1),
        ]:
            with self.subTest(quantities=quantities):
                request = {"containers": [{"resources": {"cpu": value}} for value in quantities]}
                self.assertEqual(self.query("template", request), count)

    def test_snapshot_uses_own_configuration_and_canonical_vm_resources(self):
        request = {
            "annotations": {"cube.master.appsnapshot.template.id": "tpl-origin"},
            "containers": [{"resources": {"cpu": "4"}}],
        }
        self.assertEqual(self.query("snapshot", request), 4)
        request["annotations"]["cube.vmmres"] = json.dumps({"cpu": 1})
        self.assertEqual(self.query("snapshot", request), 1)

    def test_invalid_or_missing_source_cpu_is_not_inferred(self):
        for request in [
            {},
            {"containers": []},
            {"containers": [{"resources": {}}]},
            {"containers": [{"resources": {"cpu": "0"}}]},
            {"containers": [{"resources": {"cpu": "-1"}}]},
            {"containers": [{"resources": {"cpu": "NaN"}}]},
            {"annotations": {"cube.vmmres": '{"cpu":true}'}},
            {"annotations": {"cube.vmmres": '{"cpu":1.5}'}},
        ]:
            with self.subTest(request=request), self.assertRaises(ValueError):
                self.query("template", request)

    def test_source_query_rejects_wrong_identity_or_failed_response(self):
        for response in [
            dict(ret={"ret_code": 500}),
            dict(ret={"ret_code": 200}, template_id="tpl-other", status="READY"),
            dict(ret={"ret_code": 200}, template_id="tpl-test", status="PARTIALLY_READY"),
        ]:
            with ExitStack() as contexts:
                contexts.enter_context(self.subTest(response=response))
                contexts.enter_context(patch.object(
                    train.subprocess,
                    "run",
                    return_value=SimpleNamespace(returncode=0, stdout=json.dumps(response)),
                ))
                with self.assertRaises((ValueError, RuntimeError)):
                    train.source_vcpu_count("tpl-test", "template", "controller", 8089)

    def proc_fixture(self, root, count):
        ids = ["sb" + str(i) for i in range(20)]
        pids = [100 + i for i in range(20)]
        for i, pid in enumerate(pids):
            process = root / str(pid)
            for cpu in range(count):
                task = process / "task" / str(10000 + i * 100 + cpu)
                task.mkdir(parents=True)
                (task / "comm").write_text("vcpu" + str(cpu) + "\n")
            (process / "maps").write_text("00001000-00002000 rw-p 00000000 08:01 300 /source\n")
        return ids, pids

    def collect(self, root, count, ids, pids):
        def inspect(command, **kwargs):
            return json.dumps({"endpoint": {"Pid": pids[ids.index(command[-1])]}})

        with ExitStack() as contexts:
            contexts.enter_context(patch.object(train, "vms", return_value=pids))
            contexts.enter_context(patch.object(train, "runtime_executable", return_value={"sha256": "expected"}))
            contexts.enter_context(patch.object(train.subprocess, "check_output", side_effect=inspect))
            return train.collect_index(
                ids, dict(dev=os.makedev(8, 1), ino=300), "expected", count, proc_root=root
            )

    def test_collects_all_configured_vcpus_and_unique_owners(self):
        for count in (1, 2, 4):
            with self.subTest(count=count), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                ids, pids = self.proc_fixture(root, count)
                result = self.collect(root, count, ids, pids)
                self.assertEqual(len(result), 20)
                self.assertEqual({row["vcpu_count"] for row in result}, {count})
                self.assertEqual(len({tid for row in result for tid in row["tids"]}), 20 * count)

    def test_snapshot_origin_shim_is_excluded_from_owner_threads(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ids, pids = self.proc_fixture(root, 2)
            owners = dict(zip(ids, pids))
            owners["source-sandbox"] = 500
            (root / "500").mkdir()
            (root / "500" / "stat").write_text("500 (shim with ) space) " + "S " + "0 " * 18 + "42 0")
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train, "vms", return_value=list(owners.values())))
                contexts.enter_context(patch.object(train, "sandbox_pid", side_effect=owners.__getitem__))
                contexts.enter_context(patch.object(train, "runtime_executable", return_value={"sha256": "expected"}))
                origin = {"source-sandbox": {"pid": 500, "start_ticks": 42, "tids": [500, 501]}}
                index = train.collect_index(
                    ids,
                    dict(dev=os.makedev(8, 1), ino=300),
                    "expected",
                    2,
                    proc_root=root,
                    origin=origin,
                )
                # A retired source thread's events could overlap the same Linux TID
                # reused by a newly created vCPU. Reject the ambiguous capture.
                origin["source-sandbox"]["tids"].append(index[0]["tids"][0])
                with self.assertRaisesRegex(RuntimeError, "vCPU ownership"):
                    train.collect_index(
                        ids,
                        dict(dev=os.makedev(8, 1), ino=300),
                        "expected",
                        2,
                        proc_root=root,
                        origin=origin,
                    )
            self.assertEqual([row["host_pid"] for row in index], pids)
            self.assertEqual([row["id"] for row in index], ids)

    def test_origin_may_retire_and_a_reused_pid_is_not_exempt(self):
        origin = {"source-sandbox": {"pid": 500, "start_ticks": 42}}
        self.assertTrue(train.matches_origin([], [], origin))
        with patch.object(train, "process_start_ticks", return_value=43):
            self.assertFalse(train.matches_origin([], [500], origin))
            self.assertFalse(train.matches_origin(["other-sandbox"], [500], origin))

    def test_incomplete_or_mislabeled_threads_fail_instead_of_reducing_count(self):
        for change in ("missing", "duplicate-label", "wrong-label"):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                ids, pids = self.proc_fixture(root, 4)
                comm = root / str(pids[0]) / "task" / "10003" / "comm"
                comm.write_text(
                    {"missing": "worker", "duplicate-label": "vcpu2", "wrong-label": "vcpu9"}[change]
                )
                with self.assertRaisesRegex(RuntimeError, "configured vCPU count"):
                    self.collect(root, 4, ids, pids)

    def test_duplicate_vm_pid_does_not_alias_thread_ownership(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            ids, pids = self.proc_fixture(root, 2)
            pids[1] = pids[0]
            with self.assertRaisesRegex(RuntimeError, "ownership"):
                self.collect(root, 2, ids, pids)

    def decode_fixture(self, root, count):
        group = "cowtrain_fixture"
        config = {"group": group, "host_page_size": 4096, "vcpu_count": count}
        index = [
            {
                "id": "sb" + str(i),
                "vcpu_count": count,
                "tids": [10000 + i * 100 + cpu for cpu in range(count)],
            }
            for i in range(20)
        ]
        (root / "config.json").write_text(json.dumps(config))
        (root / "index.json").write_text(json.dumps(index))
        (root / "window.json").write_text(json.dumps({"mono_start": 0, "mono_end": 2}))
        lines = []
        for row in index:
            tid = row["tids"][0]
            lines += [
                f" {tid} 1.000000000: {group}:pfn_in: gfn=0x100 foll=0x1",
                f" {tid} 1.000000001: {group}:cow: x",
                f" {tid} 1.000000002: {group}:pfn_out: x",
            ]
        (root / "events.txt").write_text("\n".join(lines) + "\n")
        (root / "raw-perf-stats.txt").write_text(
            "\n".join(
                f"{group}:{event} stats: SAMPLE events: 20" for event in ["pfn_in", "pfn_out", "cow"]
            )
        )
        (root / "perf-record.log").write_text("")
        (root / "decode.log").write_text("")
        return config, index

    def test_decoder_accepts_20_times_configured_cpu_count(self):
        for count in (1, 2, 4):
            with self.subTest(count=count), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                self.decode_fixture(root, count)
                summary = reconstruct(root)
                self.assertEqual(summary["vcpu_count"], count)
                self.assertEqual(summary["unique_vcpu_threads"], 20 * count)
                self.assertEqual(summary["selected_pages"], 1)

    def test_decoder_rejects_missing_duplicate_and_inconsistent_owner_metadata(self):
        for change in ("missing", "duplicate", "wrong-count", "invalid-tid"):
            with self.subTest(change=change), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                _, index = self.decode_fixture(root, 4)
                if change == "missing":
                    index[0]["tids"].pop()
                elif change == "duplicate":
                    index[1]["tids"][0] = index[0]["tids"][0]
                elif change == "wrong-count":
                    index[0]["vcpu_count"] = 2
                else:
                    index[0]["tids"][0] = True
                (root / "index.json").write_text(json.dumps(index))
                with self.assertRaises(ValueError):
                    reconstruct(root)

    def test_legacy_two_cpu_frozen_capture_still_decodes(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            config, index = self.decode_fixture(root, 2)
            config.pop("vcpu_count")
            for row in index:
                row.pop("vcpu_count")
            (root / "config.json").write_text(json.dumps(config))
            (root / "index.json").write_text(json.dumps(index))
            self.assertEqual(reconstruct(root)["unique_vcpu_threads"], 40)


if __name__ == "__main__":
    unittest.main()
