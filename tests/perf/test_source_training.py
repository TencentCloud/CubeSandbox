"""Exercise shared tasks with real source/profile validation and mocked capture."""

import training_test_paths  # noqa: F401
import argparse
import errno
from contextlib import ExitStack
import fcntl
import json
import os
from pathlib import Path
import tempfile
import time
import unittest
from unittest.mock import patch

import source_training as task


class SourceTrainingTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name).resolve()
        self.memory = self.root / "memory"
        self.memory.write_bytes(b"x" * 4096)
        self.runtime = self.root / "runtime"
        self.runtime.write_bytes(b"runtime")
        self.probes = self.root / "probes"
        self.probes.write_text("")
        self.args = argparse.Namespace(
            kind="template",
            source_id="tpl-test",
            template_id=None,
            memory_file=self.memory,
            runtime_binary=[self.runtime],
            runtime_sha256=task.train.sha(self.runtime),
            expected_kernel="test-kernel",
            registry_root=self.root / "registry",
            cube_bench=self.root / "cube-bench",
            lock=str(self.root / "lock"),
            controller_lock=str(self.root / "controller-lock"),
            retry=False,
            master_ip="127.0.0.1",
            master_port=8089,
            vmm_log=self.root / "vmm.log",
        )
        for target, value in [
            ("source_training.platform.release", "test-kernel"),
            ("source_training.train.vms", []),
            ("source_training.train.K", self.probes),
        ]:
            patcher = (
                patch(target, return_value=value)
                if isinstance(value, (str, list))
                else patch(target, value)
            )
            patcher.start()
            self.addCleanup(patcher.stop)
        self.calls = 0

    def capture(self, args, held_lock=None):
        self.assertIsNotNone(held_lock)
        self.calls += 1
        out = args.out
        out.mkdir(parents=True)
        pages = out / "selected.pages"
        pages.write_text("CUBE_COW_DIAG_V1 4096\n0\n")
        evidence = out / "evidence.txt"
        evidence.write_text("validated fixture")
        config = {"runtime_binaries": {str(self.runtime): self.args.runtime_sha256}, "source_id": args.source_id}
        names = ["evidence.txt"]
        if task.TRAINING_PROTOCOL_VERSION >= 4:
            protocol = task.train.CREATE_RETURN_WINDOW
            config["selection_window"] = protocol
            owners = ["vm-"+str(seq) for seq in range(1, 21)]
            task.save(out / "index.json", [{"id": sid} for sid in owners])
            task.save(out / "window.json", {"mono_start_ns": 1, "mono_end_ns": 30})
            task.save(out / "benchmark.json", {
                "config": dict(selection_window=protocol, total=20, concurrency=1, warmup=0,
                               template=args.source_id, mode="create-only"),
                "summary": dict(successful=20, errors=0),
                "raw": [dict(seq=seq, sandbox_id=sid, create_return_mono_ns=seq)
                        for seq, sid in enumerate(owners, 1)],
            })
            names.extend(("config.json", "index.json", "window.json", "benchmark.json"))
        task.save(out / "config.json", config)
        task.save(
            out / "training-manifest.json",
            dict(
                collector=getattr(args, "collector", "pagemap"),
                schema_version=1,
                status="VALIDATED_TRAINING",
                section="4.3" if args.kind == "snapshot" else "3.2",
                kind=args.kind,
                source_id=args.source_id,
                template_id=args.template_id or args.source_id,
                snapshot_id=args.source_id if args.kind == "snapshot" else None,
                memory_file=str(self.memory),
                host_page_size=os.sysconf("SC_PAGE_SIZE"),
                source_fingerprint=task.profile_tool().fingerprint(self.memory.stat()),
                source_sha256=task.train.sha(self.memory),
                probes_closed=True,
                frozen_at_epoch=time.time(),
                pages_file="selected.pages",
                pages_sha256=task.train.sha(pages),
                expected_pages=1,
                evidence_sha256={name: task.train.sha(out / name) for name in names},
            ),
        )

    def test_explicit_training_activates_profile_and_reuses_without_capture(self):
        result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED", result)
        self.assertTrue(
            task.profile_tool().read_profile(task.profile_tool().sidecar(self.memory))["enabled"]
        )
        self.assertEqual(task.train_source(self.args, self.capture)["status"], "REUSED")
        self.assertEqual(self.calls, 1)
        self.assertEqual(
            task.discover("tpl-test", "3.2", self.args.registry_root), Path(result["training_dir"])
        )

    def test_snapshot_worker_checks_catalog_and_only_preserves_its_live_origin(self):
        self.args.kind, self.args.source_id, self.args.template_id = "snapshot", "snap-test", "tpl-test"
        self.args.training_node_ip = "192.0.2.23"
        snapshot = dict(snapshot_id="snap-test", status="READY", origin_sandbox_id="source-sandbox")
        response = dict(ret={"ret_code": 200}, snapshot=snapshot)
        query = argparse.Namespace(returncode=0, stdout=json.dumps(response))

        def capture(args, held_lock):
            command = task.train.training_benchmark_args(args, args.out)
            self.assertEqual(command[command.index("--training-node-ip") + 1], "192.0.2.23")
            self.assertEqual(command[command.index("-t") + 1], "snap-test")
            self.assertEqual(
                args.origin_sandbox,
                {"source-sandbox": {"pid": 123, "start_ticks": 42, "tids": [123, 124]}},
            )
            self.capture(args, held_lock)

        proc = self.root / "proc"
        for tid in ("123", "124"):
            (proc / "123" / "task" / tid).mkdir(parents=True)
        (proc / "123" / "stat").write_text("123 (shim) S " + "0 " * 18 + "42 0")
        active_origin = task.train.active_snapshot_origin
        with ExitStack() as contexts:
            contexts.enter_context(patch.object(task.train, "vms", return_value=[123]))
            contexts.enter_context(patch.object(
                task.train,
                "active_snapshot_origin",
                side_effect=lambda args, live: active_origin(args, live, proc),
            ))
            lookup = contexts.enter_context(patch.object(task.train.subprocess, "run", return_value=query))
            for ids, pid in [
                (["other"], 123),
                (["source-sandbox", "other"], 123),
                (["source-sandbox"], 321),
            ]:
                with ExitStack() as case_contexts:
                    case_contexts.enter_context(self.subTest(ids=ids, pid=pid))
                    case_contexts.enter_context(patch.object(task.train, "sandbox_ids", return_value=ids))
                    case_contexts.enter_context(patch.object(task.train, "sandbox_pid", return_value=pid))
                    self.assertEqual(task.train_source(self.args, capture)["status"], "BUSY")
            with patch.object(task.train, "sandbox_ids", return_value=["source-sandbox"]), \
                 patch.object(task.train, "sandbox_pid", return_value=123):
                result = task.train_source(self.args, capture)
                self.assertEqual(result["status"], "TRAINED", result)
        self.assertIn("snap-test", lookup.call_args.args[0])
        self.assertTrue(
            task.profile_tool().read_profile(task.profile_tool().sidecar(self.memory))["enabled"]
        )
        self.assertEqual(self.calls, 1)

    def test_explicit_train_reactivates_a_valid_cached_profile(self):
        result = task.train_source(self.args, self.capture)
        tool = task.profile_tool()
        profile = tool.read_profile(tool.sidecar(self.memory))
        profile["enabled"] = False
        tool.publish(tool.sidecar(self.memory), profile, replace=True)
        reused = task.train_source(self.args, self.capture)
        self.assertEqual(reused["status"], "REUSED", reused)
        self.assertEqual(reused["training_dir"], result["training_dir"])
        self.assertEqual(self.calls, 1)
        self.assertTrue(tool.read_profile(tool.sidecar(self.memory))["enabled"])

    def test_invalid_capture_is_never_activated(self):
        def invalid_capture(args, held_lock=None):
            self.capture(args, held_lock)
            (args.out / "evidence.txt").write_text("tampered evidence")

        result = task.train_source(self.args, invalid_capture)
        self.assertEqual(result["status"], "FAILED", result)
        tool = task.profile_tool()
        self.assertFalse(tool.sidecar(self.memory).exists())
        self.assertFalse((self.args.registry_root / "sources/tpl-test.json").exists())

    def test_failed_activation_is_not_reported_as_trained(self):
        sidecar = task.profile_tool().sidecar(self.memory)
        replace = os.replace

        def fail_activation(src, dst):
            if Path(dst) == sidecar:
                raise OSError("publish failed")
            return replace(src, dst)

        with patch.object(os, "replace", side_effect=fail_activation):
            result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "FAILED", result)
        self.assertIn("publish failed", result["warning"])
        tool = task.profile_tool()
        self.assertFalse(tool.sidecar(self.memory).exists())

    def test_capture_restores_active_profile_when_evidence_disk_is_full(self):
        result = task.train_source(self.args, self.capture)
        self.assertEqual(result['status'], 'TRAINED', result)
        sidecar = task.profile_tool().sidecar(self.memory)
        original = sidecar.read_bytes()
        original_stat = sidecar.stat()
        with ExitStack() as mocks:
            with self.assertRaises(OSError) as error:
                with task.train.disabled_source_profile(sidecar) as saved:
                    self.assertEqual(saved, original)
                    self.assertFalse(task.read(sidecar)['enabled'])
                    mocks.enter_context(patch.object(Path, 'write_bytes',
                                                     side_effect=OSError(errno.ENOSPC, 'disk full')))
                    (self.root / 'capture-evidence').write_bytes(b'evidence')
        self.assertEqual(error.exception.errno, errno.ENOSPC)
        self.assertEqual(sidecar.read_bytes(), original)
        self.assertTrue(os.path.samestat(original_stat, sidecar.stat()))

    def test_capture_does_not_overwrite_externally_replaced_profile(self):
        sidecar = self.root / 'test.cow-pages.json'
        sidecar.write_text('{"enabled":true}')
        with self.assertRaisesRegex(RuntimeError, 'changed externally'):
            with task.train.disabled_source_profile(sidecar):
                replacement = self.root / 'replacement'
                replacement.write_text('{"enabled":false,"new":true}')
                os.replace(replacement, sidecar)
        self.assertTrue(task.read(sidecar)['new'])

    def test_failed_retraining_preserves_active_profile_and_registration(self):
        with patch.object(task, "TRAINING_PROTOCOL_VERSION", 3):
            old = task.train_source(self.args, self.capture)
        self.assertEqual(old["status"], "TRAINED", old)
        tool = task.profile_tool()
        sidecar = tool.sidecar(self.memory)
        index = self.args.registry_root / "sources/tpl-test.json"
        before_profile = sidecar.read_bytes()
        before_index = index.read_bytes()
        self.assertTrue(tool.read_profile(sidecar)["enabled"])
        self.args.retry = True
        replace = os.replace

        for failure in ("validation", "registration", "activation"):
            with self.subTest(failure=failure):

                def capture(args, held_lock):
                    self.capture(args, held_lock)
                    if failure == "validation":
                        (args.out / "evidence.txt").write_text("damaged evidence")

                def fail_publication(source, destination):
                    if (failure == "registration" and Path(destination) == index) or (
                        failure == "activation" and Path(destination) == sidecar
                    ):
                        raise OSError(errno.ENOSPC, "injected filesystem full")
                    replace(source, destination)

                with patch.object(os, "replace", side_effect=fail_publication):
                    result = task.train_source(self.args, capture)
                self.assertEqual(result["status"], "FAILED", result)
                self.assertEqual(sidecar.read_bytes(), before_profile)
                self.assertEqual(index.read_bytes(), before_index)
                self.assertEqual(
                    task.discover("tpl-test", "3.2", self.args.registry_root), Path(old["training_dir"])
                )

        upgraded = task.train_source(self.args, self.capture)
        self.assertEqual(upgraded["status"], "TRAINED", upgraded)
        self.assertEqual(task.train_source(self.args, self.capture)["status"], "REUSED")

    def test_hyphenated_template_ids_use_the_same_artifact_and_catalog_rules(self):
        self.args.source_id = "tpl-team-prod"
        result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED", result)
        self.assertEqual(
            task.discover(self.args.source_id, "3.2", self.args.registry_root),
            Path(result["training_dir"]),
        )
        self.assertTrue(task.train.valid_source_id(self.args.source_id, "template"))
        for source in ("tpl-../team", "tpl-/team", "tpl-team/prod", "tpl--team", "tpl-team-"):
            with self.subTest(source=source):
                with self.assertRaises(ValueError):
                    task.check_source(source, "3.2")

    def test_busy_lock_does_not_hash_or_train(self):
        with open(self.args.lock, "a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with patch.object(task, "profile_tool") as profile:
                self.assertEqual(task.train_source(self.args, self.capture)["status"], "BUSY")
                profile.assert_not_called()
        self.assertEqual(self.calls, 0)

    def test_v4_refuses_old_capture_and_preserves_existing_profile(self):
        with patch.object(task, "TRAINING_PROTOCOL_VERSION", 3):
            previous = task.train_source(self.args, self.capture)
        self.assertEqual(previous["status"], "TRAINED", previous)
        index = self.args.registry_root / "sources/tpl-test.json"
        sidecar = task.profile_tool().sidecar(self.memory)
        old = index.read_bytes(), sidecar.read_bytes()

        def old_collector(args, held_lock=None):
            with patch.object(task, "TRAINING_PROTOCOL_VERSION", 3):
                self.capture(args, held_lock)

        result = task.train_source(self.args, old_collector)
        self.assertEqual(result["status"], "FAILED", result)
        self.assertIn("evidence digests missing", result["warning"])
        self.assertEqual(old, (index.read_bytes(), sidecar.read_bytes()))
        self.assertEqual(task.discover("tpl-test", "3.2", self.args.registry_root), Path(previous["training_dir"]))

    def test_v4_discovery_validates_digest_coverage_and_the_cutoffs(self):
        result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED", result)
        directory = Path(result["training_dir"])
        manifest_path = directory / "training-manifest.json"
        index = self.args.registry_root / "sources/tpl-test.json"
        original = task.read(manifest_path)
        for fault in ("missing-digest", "wrong-source", "bad-cutoff"):
            with self.subTest(fault=fault):
                manifest = dict(original, evidence_sha256=dict(original["evidence_sha256"]))
                if fault == "missing-digest":
                    del manifest["evidence_sha256"]["benchmark.json"]
                else:
                    report = task.read(directory / "benchmark.json")
                    report["config"]["template"] = "tpl-other" if fault == "wrong-source" else self.args.source_id
                    if fault == "bad-cutoff":
                        report["raw"][0]["create_return_mono_ns"] = 31
                    task.save(directory / "benchmark.json", report)
                    manifest["evidence_sha256"]["benchmark.json"] = task.train.sha(directory / "benchmark.json")
                task.save(manifest_path, manifest)
                entry = task.read(index)
                entry["manifest_sha256"] = task.train.sha(manifest_path)
                task.save(index, entry)
                with self.assertRaises(ValueError):
                    task.discover("tpl-test", "3.2", self.args.registry_root)
                self.assertEqual(task.train_source(self.args, self.capture)["status"], "FAILED")

    def test_older_capture_protocol_retrains_same_source_before_reuse(self):
        with patch.object(task, "TRAINING_PROTOCOL_VERSION", 3):
            legacy = task.train_source(self.args, self.capture)
        self.assertEqual(legacy["status"], "TRAINED", legacy)
        # Existing frozen evidence stays readable, but an explicit train must
        # not claim the old key implements the current capture protocol.
        self.assertEqual(
            task.discover("tpl-test", "3.2", self.args.registry_root), Path(legacy["training_dir"])
        )
        fresh = task.train_source(self.args, self.capture)
        self.assertEqual(fresh["status"], "TRAINED", fresh)
        self.assertNotEqual(fresh["training_dir"], legacy["training_dir"])
        self.assertEqual(self.calls, 2)
        entry = task.read(self.args.registry_root / "sources/tpl-test.json")
        self.assertEqual(entry["training"]["version"], 4)
        self.assertEqual(task.train_source(self.args, self.capture)["status"], "REUSED")
        self.assertEqual(self.calls, 2)

    def test_running_guest_or_probes_refuses_perf_training(self):
        self.args.collector = "perf"
        for patcher in [
            patch.object(task.train, "vms", return_value=[123]),
            patch.object(task.train, "K", self.probes),
        ]:
            with patcher:
                self.probes.write_text("some existing probe" if not task.train.vms() else "")
                result = task.train_source(self.args, self.capture)
                self.assertEqual(result["status"], "BUSY")
        self.assertEqual(self.calls, 0)

    def test_default_pagemap_does_not_require_tracefs(self):
        with patch.object(task.train, "K", self.root / "missing-tracefs"):
            result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED")

    def test_entire_campaign_lock_prevents_between_point_training(self):
        with open(self.args.controller_lock, "a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            with patch.object(task, "profile_tool") as profile:
                self.assertEqual(task.train_source(self.args, self.capture)["status"], "BUSY")
                profile.assert_not_called()
        self.assertEqual(self.calls, 0)

    def test_failure_preserves_source_and_requires_explicit_retry(self):
        def failure(*args, **kwargs):
            raise RuntimeError("capture failed")

        result = task.train_source(self.args, failure)
        self.assertEqual(result["status"], "FAILED")
        self.assertEqual(self.memory.read_bytes(), b"x" * 4096)
        self.assertEqual(task.train_source(self.args, self.capture)["status"], "FAILED")
        self.assertEqual(self.calls, 0)
        self.args.retry = True
        self.assertEqual(task.train_source(self.args, self.capture)["status"], "TRAINED")

    def test_training_paths_reject_symlinks_to_sibling_directories(self):
        volumes = self.root / "volumes"
        source = volumes / "tpl-tpl-test-memory" / "tpl-tpl-test-memory"
        source.parent.mkdir(parents=True)
        source.write_bytes(b"local memory")
        self.assertEqual(task.resolve_memory("tpl-test", volumes), source)
        outside = self.root / "volumes-other"
        outside.mkdir()
        (outside / "memory").write_bytes(b"other memory")
        source.unlink()
        source.symlink_to(outside / "memory")
        with self.assertRaisesRegex(ValueError, "escapes volumes root"):
            task.resolve_memory("tpl-test", volumes)

        result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED", result)
        run = Path(result["training_dir"])
        for name, message in [("evidence.txt", "training evidence"), ("selected.pages", "training pages")]:
            path = run / name
            path.rename(outside / name)
            path.symlink_to(outside / name)
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, message):
                task.training_profile.training_source(run, "3.2")
            path.unlink()
            (outside / name).rename(path)

        outside_run = self.args.registry_root / "tasks-other" / run.name
        outside_run.parent.mkdir()
        run.rename(outside_run)
        run.symlink_to(outside_run, target_is_directory=True)
        with self.assertRaisesRegex(ValueError, "outside registry"):
            task.discover("tpl-test", "3.2", self.args.registry_root)

    def test_changed_kernel_runtime_source_or_evidence_rejected(self):
        result = task.train_source(self.args, self.capture)
        self.assertEqual(result["status"], "TRAINED")
        with patch.object(task.platform, "release", return_value="other"):
            with self.assertRaises(ValueError):
                task.discover("tpl-test", "3.2", self.args.registry_root)
        with self.assertRaises(ValueError):
            task.discover("tpl-test", "3.2", self.args.registry_root, "0" * 64)
        self.runtime.write_bytes(b"new runtime")
        with self.assertRaises(ValueError):
            task.discover("tpl-test", "3.2", self.args.registry_root)
        self.assertEqual(
            task.discover(
                "tpl-test",
                "3.2",
                self.args.registry_root,
                runtime_sha256="0" * 64,
                require_runtime=False,
            ),
            Path(result["training_dir"]),
        )
        self.runtime.write_bytes(b"runtime")
        (Path(result["training_dir"]) / "evidence.txt").write_text("changed")
        with self.assertRaises(ValueError):
            task.discover("tpl-test", "3.2", self.args.registry_root)

    def test_wrong_section_and_46_never_discovered(self):
        for section in ["4.3", "4.6"]:
            with self.assertRaises(ValueError):
                task.discover("tpl-test", section, self.args.registry_root)

    def test_owned_journal_never_derives_ids_from_cluster(self):
        journal = self.root / "owned.txt"
        journal.write_text("sb-owned\nsb-owned\n")
        self.assertEqual(task.train.owned_ids(journal), ["sb-owned"])
        journal.write_text("--all\n")
        with self.assertRaises(ValueError):
            task.train.owned_ids(journal)


if __name__ == "__main__":
    unittest.main()
