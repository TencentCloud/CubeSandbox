import training_test_paths  # noqa: F401
from contextlib import ExitStack
import hashlib
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import training_probes as probes


BTF = """[1] INT 'unsigned long' size=8 bits_offset=0 nr_bits=64 encoding=(none)
[2] INT 'int' size=4 bits_offset=0 nr_bits=32 encoding=SIGNED
[3] STRUCT '(anon)' size=16 vlen=1
 'address' type_id=1 bits_offset=64
[4] CONST '(anon)' type_id=3
[5] STRUCT 'vm_fault' size=24 vlen=1
 '(anon)' type_id=4 bits_offset=0
[6] TYPEDEF 'u64' type_id=1
[7] STRUCT '(anon)' size=16 vlen=1
 'msr_val' type_id=6 bits_offset=64
[8] STRUCT 'kvm_vcpu_arch' size=32 vlen=1
 'st' type_id=7 bits_offset=64
[9] STRUCT 'kvm_vcpu' size=64 vlen=2
 'vcpu_id' type_id=2 bits_offset=32
 'arch' type_id=8 bits_offset=128
[10] PTR '(anon)' type_id=9
[11] FUNC_PROTO '(anon)' ret_type_id=0 vlen=1
 'vcpu' type_id=10
[12] FUNC 'record_steal_time' type_id=11 linkage=static
[13] PTR '(anon)' type_id=5
[14] FUNC_PROTO '(anon)' ret_type_id=0 vlen=1
 'vmf' type_id=13
[15] FUNC 'wp_page_copy' type_id=14 linkage=static
"""


class ProbeTests(unittest.TestCase):
    def test_layout_follows_running_btf_instead_of_fixed_kernel_offsets(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "btf"
            path.write_bytes(b"running-kernel-btf")
            with patch.object(
                probes.subprocess,
                "run",
                return_value=subprocess.CompletedProcess([], 0, stdout=BTF, stderr=""),
            ) as run:
                layout = probes.probe_layout("x86_64", path)
            self.assertEqual(layout["fault_address_offset"], 8)
            self.assertEqual(layout["steal_msr_offset"], 32)
            self.assertEqual(layout["vcpu_id_offset"], 4)
            self.assertEqual(layout["btf_sha256"], hashlib.sha256(path.read_bytes()).hexdigest())
            self.assertEqual(run.call_args.args[0][-2:], ["format", "raw"])
            definitions = probes.probe_definitions("fixture", layout)
            self.assertIn("address=+8($arg1):x64", definitions["cow"])
            self.assertIn("msr=+32($arg1):x64 vcpu_id=+4($arg1):u32", definitions["steal_in"])
            self.assertEqual(set(definitions), {"pfn_in", "pfn_out", "cow", "steal_in", "steal_out"})

    def test_arm_keeps_existing_probe_contract_without_btf_dependency(self):
        with patch.object(probes.subprocess, "run") as run:
            layout = probes.probe_layout("aarch64", Path("/unavailable"))
        run.assert_not_called()
        definitions = probes.probe_definitions("fixture", layout)
        self.assertEqual(set(definitions), {"pfn_in", "pfn_out", "cow"})
        self.assertEqual(definitions["cow"], "p:fixture/cow wp_page_copy")

    def test_missing_btf_tool_and_failed_dump_refuse_x86_training(self):
        for error in (FileNotFoundError(), subprocess.CalledProcessError(1, ["bpftool"])):
            with ExitStack() as contexts:
                contexts.enter_context(self.subTest(error=type(error).__name__))
                contexts.enter_context(patch.object(probes.subprocess, "run", side_effect=error))
                contexts.enter_context(self.assertRaisesRegex(ValueError, "requires bpftool"))
                probes.probe_layout("x86_64")

    def test_missing_ambiguous_wrong_width_and_bitfield_fields_refuse_layout(self):
        for text in (
            BTF.replace("'address'", "'other'"),
            BTF.replace("'address' type_id=1", "'address' type_id=2"),
            BTF.replace(
                "'address' type_id=1 bits_offset=64",
                "'address' type_id=1 bits_offset=64 bitfield_size=32",
            ),
            BTF + "[10] STRUCT 'vm_fault' size=24 vlen=0\n",
        ):
            with self.subTest(text=text), self.assertRaises((ValueError, KeyError)):
                probes.BTF(text).scalar_offset("vm_fault", "address", 8)

    def test_cycles_and_ambiguous_anonymous_members_refuse_layout(self):
        cycle = "[1] CONST '(anon)' type_id=2\n[2] TYPEDEF 'u64' type_id=1\n"
        with self.assertRaisesRegex(ValueError, "invalid BTF type reference"):
            probes.BTF(cycle).resolve(1)
        text = BTF.replace(
            "'(anon)' type_id=4 bits_offset=0",
            "'(anon)' type_id=4 bits_offset=0\n '(anon)' type_id=4 bits_offset=64",
        )
        with self.assertRaisesRegex(ValueError, "ambiguous BTF member"):
            probes.BTF(text).scalar_offset("vm_fault", "address", 8)

    def test_changed_probe_argument_type_or_count_refuses_capture(self):
        for text in (
            BTF.replace("'vcpu' type_id=10", "'vcpu' type_id=13"),
            BTF.replace("'vcpu' type_id=10", "'vcpu' type_id=10\n 'other' type_id=2"),
            BTF.replace("'record_steal_time'", "'unavailable'"),
        ):
            with self.subTest(text=text), self.assertRaises(ValueError):
                probes.BTF(text).require_single_pointer_argument("record_steal_time", "kvm_vcpu")


if __name__ == "__main__":
    unittest.main()
