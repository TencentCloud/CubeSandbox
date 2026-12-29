import training_test_paths  # noqa: F401
from contextlib import ExitStack
import collections
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest
from training_decode import reconstruct, profile_gfn, validate_host_page_size
import train
from unittest.mock import patch
from types import SimpleNamespace


class TrainingTests(unittest.TestCase):
    def test_training_benchmark_uses_catalog_node(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            args = SimpleNamespace(cube_bench=root / "cube-bench", source_id="tpl-fixture", training_node_ip="192.0.2.23")
            command = train.training_benchmark_args(args, root)
            self.assertEqual(command[command.index("--training-node-ip") + 1], args.training_node_ip)
            self.assertEqual(command[command.index("--owned-ids-file") + 1], str(root / "owned-ids.txt"))
            args.training_node_ip = None
            self.assertNotIn("--training-node-ip", train.training_benchmark_args(args, root))

    def test_all_perf_commands_are_owned_and_timeout_stops_children(self):
        children = []
        with patch.object(train.subprocess, "Popen") as popen:
            popen.return_value.wait.return_value = 0
            self.assertEqual(
                train.run_child(["perf", "script"], children, lambda: None, "stdout", "stderr", 600), 0
            )
            self.assertIs(children[0], popen.return_value)
            self.assertTrue(popen.call_args.kwargs["start_new_session"])
            popen.return_value.wait.side_effect = subprocess.TimeoutExpired(["perf", "report"], 600)
            stopped = []
            with self.assertRaisesRegex(RuntimeError, "training command timeout"):
                train.run_child(
                    ["perf", "report"], children, lambda: stopped.append(True), "stdout", "stderr", 600
                )
            self.assertEqual(stopped, [True])

    def capture_fixture(self, p):
        config = p / "capture-config.json"
        config.write_text(
            json.dumps(
                dict(
                    out=str(p),
                    master_ip="fixture",
                    master_port=8089,
                    source_id="tpl-fixture",
                    source_fingerprint={"dev": 1, "ino": 2},
                    runtime_sha256="a" * 64,
                )
            )
        )
        owned = ["vm" + str(i) for i in range(20)]
        doc = dict(
            config=dict(template="tpl-fixture", mode="create-only", total=20, concurrency=1, warmup=0),
            summary=dict(successful=20, errors=0),
            raw=[dict(seq=i+1, sandbox_id=sid) for i, sid in enumerate(owned)],
        )
        (p / "benchmark.json").write_text(json.dumps(doc))
        (p / "owned-ids.txt").write_text("\n".join(owned) + "\n")
        return config, owned

    def test_capture_indexes_live_guests_and_closes_vcpus_before_return(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            order = []

            def run(cmd, **kwargs):
                order.append("destroy" if "destroy" in cmd else "benchmark")
                if "destroy" in cmd:
                    self.assertTrue((p / "index.json").exists())
                return SimpleNamespace(returncode=0)

            def index(ids, fp, sha, **options):
                self.assertEqual(ids, owned)
                self.assertTrue((p / "window.json").exists())
                order.append("index")
                return [dict(id=sid, host_pid=100 + i) for i, sid in enumerate(ids)]

            def processes():
                order.append("vcpus-exited")
                return []

            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                contexts.enter_context(patch.object(train.subprocess, "run", side_effect=run))
                contexts.enter_context(patch.object(
                    train.subprocess,
                    "check_output",
                    side_effect=["\n".join(owned), "\n".join(owned), ""],
                ))
                contexts.enter_context(patch.object(train, "collect_index", side_effect=index))
                contexts.enter_context(patch.object(train, "vms", side_effect=processes))
                self.assertEqual(train.capture_window(cfg, ["fixture-bench"]), 0)
            self.assertEqual(order, ["benchmark", "index", "destroy", "vcpus-exited"])
            closed = json.loads((p / "capture-cleanup.json").read_text())
            self.assertEqual(closed["status"], "COMPLETE")
            self.assertEqual(closed["requested_ids"], owned)

    def test_snapshot_capture_preserves_source_during_success_and_failure(self):
        origin = {"source-sandbox": {"pid": 200, "start_ticks": 42}}
        for scenario in ("running", "retired", "foreign", "overlap"):
            with self.subTest(scenario=scenario), tempfile.TemporaryDirectory() as tmp:
                directory = pathlib.Path(tmp)
                cfg, owned = self.capture_fixture(directory)
                data = json.loads(cfg.read_text())
                data.update(source_id="snap-test", origin_sandbox=origin)
                cfg.write_text(json.dumps(data))
                bench = json.loads((directory / "benchmark.json").read_text())
                bench["config"]["template"] = "snap-test"
                (directory / "benchmark.json").write_text(json.dumps(bench))
                if scenario == "overlap":
                    (directory / "owned-ids.txt").write_text("\n".join(owned + list(origin)) + "\n")

                existing = [] if scenario == "retired" else list(origin)
                if scenario == "foreign":
                    existing.append("foreign-sandbox")
                listing = owned + existing
                rows = [dict(id=sid, host_pid=100 + i) for i, sid in enumerate(owned)]
                with ExitStack() as contexts:
                    contexts.enter_context(patch.object(train.time, "sleep"))
                    run = contexts.enter_context(patch.object(
                        train.subprocess, "run", return_value=SimpleNamespace(returncode=0)
                    ))
                    contexts.enter_context(patch.object(train, "sandbox_ids", side_effect=[listing, listing, existing]))
                    contexts.enter_context(patch.object(train, "vms", return_value=[] if scenario == "retired" else [200]))
                    contexts.enter_context(patch.object(train, "process_start_ticks", return_value=42))
                    index = contexts.enter_context(patch.object(train, "collect_index", return_value=rows))
                    if scenario in ("foreign", "overlap"):
                        with self.assertRaisesRegex(RuntimeError, "unexpected sandbox"):
                            train.capture_window(cfg, ["fixture-bench"])
                        index.assert_not_called()
                    else:
                        self.assertEqual(train.capture_window(cfg, ["fixture-bench"]), 0)
                        self.assertEqual(index.call_args.args[0], owned)
                        self.assertEqual(index.call_args.kwargs["origin"], origin)
                destroy = run.call_args_list[-1].args[0]
                self.assertEqual(destroy[destroy.index("destroy") + 1 :], owned)

    def test_capture_index_failure_still_destroys_but_fails_training(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                run = contexts.enter_context(patch.object(train.subprocess, "run", return_value=SimpleNamespace(returncode=0)))
                contexts.enter_context(patch.object(
                    train.subprocess,
                    "check_output",
                    side_effect=["\n".join(owned), "\n".join(owned), ""],
                ))
                contexts.enter_context(patch.object(train, "collect_index", side_effect=RuntimeError("maps mismatch")))
                contexts.enter_context(patch.object(train, "vms", return_value=[]))
                with self.assertRaisesRegex(RuntimeError, "maps mismatch"):
                    train.capture_window(cfg, ["fixture-bench"])
            self.assertIn("destroy", run.call_args_list[-1].args[0])
            self.assertFalse((p / "index.json").exists())

    def test_capture_destroy_failure_cannot_publish_complete_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                contexts.enter_context(patch.object(
                    train.subprocess,
                    "run",
                    side_effect=[SimpleNamespace(returncode=0), SimpleNamespace(returncode=1)],
                ))
                contexts.enter_context(patch.object(train.subprocess, "check_output", return_value="\n".join(owned)))
                contexts.enter_context(patch.object(
                    train, "collect_index", return_value=[dict(id=x, host_pid=123) for x in owned]
                ))
                with self.assertRaisesRegex(RuntimeError, "in-capture training cleanup failed"):
                    train.capture_window(cfg, ["fixture-bench"])
            self.assertNotEqual(
                json.loads((p / "capture-cleanup.json").read_text()).get("status"), "COMPLETE"
            )

    def test_capture_waits_for_actual_vcpu_exit_and_rejects_timeout(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                contexts.enter_context(patch.object(train.time, "monotonic", side_effect=[1, 2, 3, 1000]))
                contexts.enter_context(patch.object(train.subprocess, "run", return_value=SimpleNamespace(returncode=0)))
                contexts.enter_context(patch.object(train.subprocess, "check_output", return_value="\n".join(owned)))
                contexts.enter_context(patch.object(
                    train, "collect_index", return_value=[dict(id=x, host_pid=123) for x in owned]
                ))
                contexts.enter_context(patch.object(train, "vms", return_value=[123]))
                with self.assertRaisesRegex(RuntimeError, "vCPUs remain"):
                    train.capture_window(cfg, ["fixture-bench"])
            self.assertNotEqual(
                json.loads((p / "capture-cleanup.json").read_text()).get("status"), "COMPLETE"
            )

    def test_foreign_arrival_is_not_destroyed(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            listing = "\n".join(owned + ["foreign-sandbox"])
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                run = contexts.enter_context(patch.object(train.subprocess, "run", return_value=SimpleNamespace(returncode=0)))
                contexts.enter_context(patch.object(
                    train.subprocess, "check_output", side_effect=[listing, listing, "foreign-sandbox"]
                ))
                index = contexts.enter_context(patch.object(train, "collect_index"))
                contexts.enter_context(patch.object(train, "vms", return_value=[]))
                with self.assertRaisesRegex(RuntimeError, "unexpected sandbox"):
                    train.capture_window(cfg, ["fixture-bench"])
            index.assert_not_called()
            destroyed = run.call_args_list[-1].args[0]
            self.assertNotIn("foreign-sandbox", destroyed)
            self.assertEqual(destroyed[destroyed.index("destroy") + 1 :], owned)

    def test_old_benchmark_with_new_collector_releases_only_journaled_ids(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(root)
            conf = json.loads(cfg.read_text())
            conf["selection_window"] = train.CREATE_RETURN_WINDOW
            cfg.write_text(json.dumps(conf))
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                run = contexts.enter_context(patch.object(train.subprocess, "run", return_value=SimpleNamespace(returncode=0)))
                contexts.enter_context(patch.object(train.subprocess, "check_output",
                    side_effect=["\n".join(owned+["foreign"]), "foreign"]))
                contexts.enter_context(patch.object(train, "vms", return_value=[]))
                with self.assertRaisesRegex(ValueError, "Linux cube-bench"):
                    train.capture_window(cfg, ["fixture-bench"])
            destroy = run.call_args_list[-1].args[0]
            self.assertEqual(destroy[destroy.index("destroy")+1:], owned)
            self.assertEqual(json.loads((root/"capture-cleanup.json").read_text())["status"], "COMPLETE")

    def test_torn_guarded_journal_cleans_only_completed_ids_without_report(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(root)
            (root / "benchmark.json").unlink()
            journal = root / "owned-ids.txt"
            journal.write_bytes(b"# cube-bench guarded-v1\n" + owned[0].encode() + b"\nforeign")
            with self.assertRaisesRegex(ValueError, "incomplete"):
                train.owned_ids(journal)
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                run = contexts.enter_context(patch.object(train.subprocess, "run", side_effect=[
                    SimpleNamespace(returncode=1), SimpleNamespace(returncode=0)]))
                contexts.enter_context(patch.object(train.subprocess, "check_output",
                    side_effect=[owned[0] + "\nforeign\nforeign-next", "foreign\nforeign-next"]))
                contexts.enter_context(patch.object(train, "vms", return_value=[]))
                with self.assertRaisesRegex(RuntimeError, "cube-bench failed"):
                    train.capture_window(cfg, ["fixture-bench"])
            self.assertEqual(run.call_args_list[0].kwargs["env"]["CUBE_TRAINING_OWNED_JOURNAL"], "guarded-v1")
            args = run.call_args_list[1].args[0]
            self.assertEqual(args[args.index("destroy") + 1:], [owned[0]])

    def test_legacy_journal_cannot_authorize_a_concatenated_or_partial_id(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            _, owned = self.capture_fixture(root)
            journal = root / "owned-ids.txt"
            # Two failed/successive appends made a syntactically valid ID that
            # could appear in the cluster, but this benchmark never returned it.
            journal.write_text(owned[0] + "\nfragment" + owned[1] + "\n" + owned[2] + "\n" + owned[3])
            self.assertEqual(train.owned_ids(journal, cleanup=True), [owned[0], owned[2]])
            (root / "benchmark.json").unlink()
            self.assertEqual(train.owned_ids(journal, cleanup=True), [])

    def test_missing_journal_never_authorizes_cluster_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            cfg, owned = self.capture_fixture(p)
            (p / "owned-ids.txt").unlink()
            with ExitStack() as contexts:
                contexts.enter_context(patch.object(train.time, "sleep"))
                run = contexts.enter_context(patch.object(train.subprocess, "run", return_value=SimpleNamespace(returncode=0)))
                contexts.enter_context(patch.object(train.subprocess, "check_output", return_value="foreign-sandbox"))
                contexts.enter_context(patch.object(train, "vms", return_value=[]))
                with self.assertRaisesRegex(RuntimeError, "unexpected sandbox"):
                    train.capture_window(cfg, ["fixture-bench"])
            self.assertTrue(all("destroy" not in call.args[0] for call in run.call_args_list))

    def test_vms_includes_ordinary_and_deleted_executables(self):
        processes = [pathlib.Path("/proc/101"), pathlib.Path("/proc/102")]
        with ExitStack() as contexts:
            contexts.enter_context(patch.object(train.Path, "glob", return_value=processes))
            contexts.enter_context(patch.object(
                train.os,
                "readlink",
                side_effect=[
                    "/opt/bin/containerd-shim-cube-rs",
                    "/opt/bin/containerd-shim-cube-rs (deleted)",
                ],
            ))
            self.assertEqual(train.vms(), [101, 102])

    def test_orphan_deleted_vm_does_not_require_master_record(self):
        with ExitStack() as contexts:
            contexts.enter_context(patch.object(train.Path, "glob", return_value=[pathlib.Path("/proc/4242")]))
            contexts.enter_context(patch.object(
                train.os, "readlink", return_value="/old/bin/containerd-shim-cube-rs (deleted)"
            ))
            master = contexts.enter_context(patch.object(train.subprocess, "check_output"))
            self.assertEqual(train.vms(), [4242])
        master.assert_not_called()

    def test_vms_does_not_match_substrings_or_other_basenames(self):
        targets = [
            "/opt/containerd-shim-cube-rs/other",
            "/opt/prefix-containerd-shim-cube-rs",
            "/opt/containerd-shim-cube-rs.bak (deleted)",
            "/opt/containerd-shim-cube-rs (deleted) (deleted)",
        ]
        with ExitStack() as contexts:
            contexts.enter_context(patch.object(
                train.Path, "glob", return_value=[pathlib.Path("/proc/" + str(i)) for i in range(1, 5)]
            ))
            contexts.enter_context(patch.object(train.os, "readlink", side_effect=targets))
            self.assertEqual(train.vms(), [])

    def test_vms_skips_disappeared_processes_but_not_permission_errors(self):
        processes = [pathlib.Path("/proc/" + str(i)) for i in range(1, 4)]
        with ExitStack() as contexts:
            contexts.enter_context(patch.object(train.Path, "glob", return_value=processes))
            contexts.enter_context(patch.object(
                train.os,
                "readlink",
                side_effect=[FileNotFoundError(), ProcessLookupError(), "/opt/containerd-shim-cube-rs"],
            ))
            self.assertEqual(train.vms(), [3])
        for error in (PermissionError("proc denied"), OSError("unexpected proc read error")):
            with ExitStack() as contexts:
                contexts.enter_context(self.subTest(error=type(error).__name__))
                contexts.enter_context(patch.object(train.Path, "glob", return_value=processes))
                contexts.enter_context(patch.object(train.os, "readlink", side_effect=error))
                with self.assertRaises(type(error)):
                    train.vms()

    def test_running_runtime_hashes_proc_executable_and_records_resolved_path(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            binary = root / "containerd-shim-cube-rs"
            binary.write_bytes(b"actual running runtime")
            process = root / "proc" / "123"
            process.mkdir(parents=True)
            (process / "exe").symlink_to(binary)
            expected = train.sha(binary)
            result = train.runtime_executable(123, expected, root / "proc")
            self.assertEqual(
                result,
                dict(
                    proc_exe=str(process / "exe"),
                    resolved_exe_path=str(binary),
                    sha256=expected,
                    deleted=False,
                ),
            )
            with self.assertRaisesRegex(RuntimeError, "running runtime identity mismatch"):
                train.runtime_executable(123, "0" * 64, root / "proc")

    def test_deleted_runtime_hashes_live_proc_link_instead_of_missing_target(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            binary = root / "backing-inode"
            binary.write_bytes(b"old but live executable")
            process = root / "proc" / "123"
            process.mkdir(parents=True)
            (process / "exe").symlink_to(binary)
            target = "/removed/version/containerd-shim-cube-rs (deleted)"
            # Linux proc exe links remain openable after unlink, although readlink's
            # target label is no longer an openable filename. Mock only that label.
            with patch.object(train.os, "readlink", return_value=target):
                result = train.runtime_executable(123, train.sha(binary), root / "proc")
                self.assertTrue(result["deleted"])
                self.assertEqual(result["resolved_exe_path"], target)
                with self.assertRaisesRegex(RuntimeError, "running runtime identity mismatch"):
                    train.runtime_executable(123, "0" * 64, root / "proc")

    def test_disappeared_runtime_and_changed_proc_link_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with self.assertRaises(FileNotFoundError):
                train.runtime_executable(123, "0" * 64, root)
            binary = root / "runtime"
            binary.write_bytes(b"actual runtime")
            process = root / "123"
            process.mkdir()
            (process / "exe").symlink_to(binary)
            with patch.object(
                train.os, "readlink", side_effect=["/original/runtime", "/replacement/runtime"]
            ):
                with self.assertRaisesRegex(RuntimeError, "changed during inspection"):
                    train.runtime_executable(123, train.sha(binary), root)

    def fixture(self, p):
        (p / "config.json").write_text(json.dumps({"group": "testgroup"}))
        (p / "window.json").write_text(json.dumps({"mono_start": 10, "mono_end": 11}))
        (p / "index.json").write_text(
            json.dumps([{"id": "vm" + str(i), "tids": [100 + i * 2, 101 + i * 2]} for i in range(20)])
        )
        events = []
        counts = collections.Counter()
        for i in range(20):
            for gfn in [42, 43] if i < 15 else [42]:
                for event, args in [("pfn_in", f"gfn={gfn} foll=1"), ("cow", ""), ("pfn_out", "")]:
                    events.append(f"{100 + i * 2} 10.100000000: testgroup:{event}: {args}\n")
                    counts[event] += 1
        (p / "events.txt").write_text("".join(events))
        (p / "perf-record.log").write_text("")
        (p / "decode.log").write_text("")
        (p / "raw-perf-stats.txt").write_text(
            "".join(
                f"testgroup:{name} stats:\n SAMPLE events: {count}\n" for name, count in counts.items()
            )
        )

    def test_exact_frequency_threshold_and_complete_counts(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.fixture(p)
            s = reconstruct(p)
            self.assertEqual(s["host_page_size"], 4096)
            self.assertEqual(s["selected_pages"], 1)
            self.assertEqual(s["frequencies"], {"42": 20, "43": 15})
            self.assertEqual((p / "selected.pages").read_text(), "CUBE_COW_DIAG_V1 4096\n2a\n")
            self.assertEqual(s["all_group_event_counts"], s["raw_event_counts"])

    def per_create_fixture(self, p):
        self.fixture(p)
        start = 20_000_000 * 10**9  # Adjacent nanoseconds cannot be compared as floats here.
        window = dict(mono_start_ns=start, mono_end_ns=start + 1_000)
        (p / "config.json").write_text(json.dumps(dict(group="testgroup", selection_window=train.CREATE_RETURN_WINDOW)))
        (p / "window.json").write_text(json.dumps(window))
        report = dict(
            config=dict(selection_window=train.CREATE_RETURN_WINDOW, total=20, concurrency=1, warmup=0, mode="create-only"),
            raw=[dict(seq=i+1, sandbox_id="vm"+str(i), create_return_mono_ns=start+10*(i+1)) for i in range(20)],
        )
        events = []
        for i, row in enumerate(report["raw"]):
            end = row["create_return_mono_ns"]
            for gfn, stamp in ((42, end), (52, end+1), (53, end if i < 16 else end+1)):
                for event, delta, args in (("pfn_in", -1, f"gfn={gfn} foll=1"), ("cow", 0, ""), ("pfn_out", 1, "")):
                    seconds, ns = divmod(stamp+delta, 10**9)
                    events.append(f"{100+i*2} {seconds}.{ns:09}: testgroup:{event}: {args}\n")
        (p / "events.txt").write_text("".join(events))
        (p / "raw-perf-stats.txt").write_text("".join(
            f"testgroup:{event} stats:\n SAMPLE events: 60\n" for event in ("pfn_in", "cow", "pfn_out")
        ))
        report["raw"].reverse()  # Raw result order need not match the serial dispatch sequence.
        (p / "benchmark.json").write_text(json.dumps(report))
        return report

    def test_selects_through_each_owners_create_but_validates_every_event(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.per_create_fixture(p)
            result = reconstruct(p)
            self.assertEqual(result["frequencies"], {"42": 20, "53": 16})
            self.assertEqual(result["selected_pages"], 2)
            self.assertEqual(result["owned_event_counts"]["cow"], 60)
            self.assertEqual(result["after_create_cow_events_by_vm"]["vm15"], 1)
            self.assertEqual(result["after_create_cow_events_by_vm"]["vm16"], 2)
            self.assertEqual(result["all_group_event_counts"], result["raw_event_counts"])

    def test_capture_rejects_missing_or_inconsistent_create_cutoffs(self):
        for fault in ("protocol", "unknown", "missing", "duplicate-seq", "fractional-seq", "foreign", "duplicate-id",
                      "wrong-order", "before-window", "past-window", "equal", "reversed", "count", "parallel"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                p = pathlib.Path(tmp)
                doc = self.per_create_fixture(p)
                rows = sorted(doc["raw"], key=lambda r: r["seq"])
                first = rows[0]
                if fault == "protocol":
                    del doc["config"]["selection_window"]
                elif fault == "unknown":
                    doc["config"]["selection_window"] = "future"
                elif fault == "missing":
                    del first["create_return_mono_ns"]
                elif fault == "duplicate-seq":
                    first["seq"] = 2
                elif fault == "fractional-seq":
                    first["seq"] = 1.0
                elif fault == "foreign":
                    first["sandbox_id"] = "foreign"
                elif fault == "duplicate-id":
                    first["sandbox_id"] = rows[1]["sandbox_id"]
                elif fault == "wrong-order":
                    first["sandbox_id"], rows[1]["sandbox_id"] = rows[1]["sandbox_id"], first["sandbox_id"]
                elif fault == "before-window":
                    first["create_return_mono_ns"] -= 11
                elif fault == "past-window":
                    rows[-1]["create_return_mono_ns"] += 1_000
                elif fault in ("equal", "reversed"):
                    first["create_return_mono_ns"] = rows[1]["create_return_mono_ns"] + int(fault == "reversed")
                elif fault == "count":
                    doc["raw"].pop()
                else:
                    doc["config"]["concurrency"] = 2
                (p / "benchmark.json").write_text(json.dumps(doc))
                with self.assertRaises(ValueError):
                    reconstruct(p)
                self.assertFalse((p / "selected.pages").exists())

    def test_per_create_tail_must_still_be_paired(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.per_create_fixture(p)
            with (p / "events.txt").open("a") as f:
                f.write("100 20000000.000000999: testgroup:pfn_out: \n")
            with self.assertRaisesRegex(ValueError, "lost/unpaired"):
                reconstruct(p)
            self.assertFalse((p / "selected.pages").exists())

    def test_host_page_sizes_convert_kvm_gfns_to_4k_addresses(self):
        for size in (4096, 16384, 65536):
            with self.subTest(host_page_size=size), tempfile.TemporaryDirectory() as tmp:
                p = pathlib.Path(tmp)
                self.fixture(p)
                (p / "config.json").write_text(
                    json.dumps({"group": "testgroup", "host_page_size": size})
                )
                summary = reconstruct(p)
                factor = size // 4096
                self.assertEqual(summary["host_page_size"], size)
                self.assertEqual(summary["kvm_gfn_unit_bytes"], size)
                self.assertEqual(summary["profile_page_size"], 4096)
                self.assertEqual(summary["selection_unit"], "host_page_first_4k_gfn")
                self.assertEqual(summary["frequencies"], {str(42 * factor): 20, str(43 * factor): 15})
                self.assertEqual(
                    (p / "selected.pages").read_text(), f"CUBE_COW_DIAG_V1 4096\n{42 * factor:x}\n"
                )
                self.assertEqual(summary["pages_by_vm"]["vm0"], [42 * factor, 43 * factor])

    def test_unsupported_page_sizes_and_gfn_overflow_rejected(self):
        for value in (0, 8192, 32768, 131072, "4096", True, None):
            with self.subTest(page_size=value), self.assertRaises(ValueError):
                validate_host_page_size(value)
        for size in (4096, 16384, 65536):
            last = ((1 << 64) - 1) // size
            self.assertEqual(profile_gfn(last, size), last * (size // 4096))
            for value in (-1, last + 1, 1 << 64, True, "42"):
                with self.subTest(host_page_size=size, gfn=value), self.assertRaises(ValueError):
                    profile_gfn(value, size)
            with tempfile.TemporaryDirectory() as tmp:
                p = pathlib.Path(tmp)
                self.fixture(p)
                (p / "config.json").write_text(
                    json.dumps({"group": "testgroup", "host_page_size": size})
                )
                (p / "events.txt").write_text(
                    (p / "events.txt").read_text().replace("gfn=42 ", f"gfn={last + 1} ")
                )
                with self.assertRaises(ValueError):
                    reconstruct(p)
                self.assertFalse((p / "selected.pages").exists())

    def test_invalid_config_page_size_rejected_before_selection(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.fixture(p)
            (p / "config.json").write_text(json.dumps({"group": "testgroup", "host_page_size": 8192}))
            with self.assertRaises(ValueError):
                reconstruct(p)
            self.assertFalse((p / "selected.pages").exists())

    def test_loss_unpaired_and_missing_raw_events_rejected(self):
        for fault in ["lost", "orphan", "pending", "rawstats"]:
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                p = pathlib.Path(tmp)
                self.fixture(p)
                if fault == "lost":
                    (p / "perf-record.log").write_text("1 chunks lost")
                elif fault == "orphan":
                    with (p / "events.txt").open("a") as f:
                        f.write("100 10.2: testgroup:pfn_out: \n")
                elif fault == "pending":
                    with (p / "events.txt").open("a") as f:
                        f.write("100 10.2: testgroup:pfn_in: gfn=44 foll=1\n")
                else:
                    (p / "raw-perf-stats.txt").write_text("")
                with self.assertRaises(ValueError):
                    reconstruct(p)
                self.assertFalse((p / "selected.pages").exists())

    def test_duplicate_owner_threads_rejected(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.fixture(p)
            idx = json.loads((p / "index.json").read_text())
            idx[1]["tids"] = idx[0]["tids"]
            (p / "index.json").write_text(json.dumps(idx))
            with self.assertRaises(ValueError):
                reconstruct(p)

    def test_capture_tail_unpaired_event_still_fails_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.fixture(p)
            with (p / "events.txt").open("a") as f:
                f.write("100 12.2: testgroup:pfn_in: gfn=44 foll=1\n")
            with self.assertRaisesRegex(ValueError, "lost/unpaired"):
                reconstruct(p)
            self.assertFalse((p / "selected.pages").exists())

    def test_cow_outside_window_not_selected(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = pathlib.Path(tmp)
            self.fixture(p)
            (p / "window.json").write_text(json.dumps({"mono_start": 20, "mono_end": 21}))
            with self.assertRaises(ValueError):
                reconstruct(p)

    def test_plan_has_no_service_calls_or_old_artifact_paths(self):
        result = subprocess.run(
            [sys.executable, str(pathlib.Path(train.__file__))],
            capture_output=True,
            text=True,
            check=True,
        )
        d = json.loads(result.stdout)
        self.assertEqual(d["mode"], "PLAN_ONLY")
        self.assertTrue(d["no_old_artifact_dependencies"])
        self.assertEqual(d["samples"], 20)

    def test_execution_requires_explicit_inputs(self):
        result = subprocess.run(
            [sys.executable, str(pathlib.Path(train.__file__)), "--execute"],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("--execute requires", result.stderr)

    def test_actual_kprobe_profile_has_unqualified_event_names(self):
        self.assertEqual(
            train.read_probe_counters(
                "  pfn_in 100 0\n pfn_out 100 0\n cow 40 0\n", {"pfn_in", "pfn_out", "cow"}
            )["cow"],
            {"hits": 40, "miss": 0},
        )
        for text in ["pfn_in 1 1\npfn_out 1 0\ncow 1 0", "pfn_in 1 0\npfn_in 1 0\npfn_out 1 0\ncow 1 0"]:
            with self.assertRaises(RuntimeError):
                train.read_probe_counters(text, {"pfn_in", "pfn_out", "cow"})

    def test_optional_direct_probes_may_be_zero_but_never_miss_or_disappear(self):
        text = "pfn_in 1 0\npfn_out 1 0\ncow 1 0\nsteal_in 0 0\nsteal_out 0 0\n"
        names = {"pfn_in", "pfn_out", "cow", "steal_in", "steal_out"}
        optional = {"steal_in", "steal_out"}
        self.assertEqual(train.read_probe_counters(text, names, optional)["steal_in"]["hits"], 0)
        for broken in (
            text.replace("steal_in 0 0", "steal_in 0 1"),
            text.replace("steal_out 0 0\n", ""),
            text.replace("pfn_in 1 0", "pfn_in 0 0"),
        ):
            with self.assertRaises(RuntimeError):
                train.read_probe_counters(broken, names, optional)

    def test_source_hash_is_full_and_repeatable(self):
        with tempfile.TemporaryFile() as f:
            f.write(b"abc" * 5000)
            f.flush()
            before = train.identity(f)
            one = train.hash_fd(f)
            self.assertEqual(one, train.hash_fd(f))
            self.assertEqual(before, train.identity(f))


if __name__ == "__main__":
    unittest.main()
