"""Resolve optional x86 direct-guest-write probes from the running kernel BTF."""
from pathlib import Path
import hashlib
import platform
import re
import subprocess


class BTF:
    def __init__(self, text):
        self.types = {}
        for match in re.finditer(r"(?m)^\[(\d+)\] (\w+) (.*?)(?=\n\[|\Z)", text, re.S):
            number, kind, body = match.groups()
            number = int(number)
            if number in self.types:
                raise ValueError("duplicate BTF type")
            name = re.match(r"'([^']+)'", body)
            self.types[number] = dict(kind=kind, name=name[1] if name else None, body=body)

    def resolve(self, number):
        seen = set()
        while True:
            if number in seen or number not in self.types:
                raise ValueError("invalid BTF type reference")
            seen.add(number)
            item = self.types[number]
            if item["kind"] not in ("CONST", "VOLATILE", "RESTRICT", "TYPEDEF", "TYPE_TAG"):
                return item
            match = re.search(r"\btype_id=(\d+)", item["body"])
            if not match:
                raise ValueError("BTF qualifier has no target")
            number = int(match[1])

    def member(self, number, name, seen=()):
        if number in seen:
            raise ValueError("recursive BTF member")
        item = self.resolve(number)
        if item["kind"] not in ("STRUCT", "UNION"):
            raise ValueError("BTF member container is not a structure")
        members = re.findall(
            r"'([^']+)' type_id=(\d+) bits_offset=(\d+)(?: bitfield_size=(\d+))?",
            item["body"])
        matches = []
        for key, child, bits, bitfield in members:
            child, bits = int(child), int(bits)
            if key == name:
                if bitfield or bits % 8:
                    raise ValueError("BTF probe field must be byte aligned")
                matches.append((child, bits // 8))
            elif key == "(anon)":
                try:
                    leaf, offset = self.member(child, name, (*seen, number))
                except KeyError:
                    continue
                matches.append((leaf, bits // 8 + offset))
        if not matches:
            raise KeyError(name)
        if len(matches) != 1:
            raise ValueError("ambiguous BTF member: " + name)
        return matches[0]

    def scalar_offset(self, type_name, path, size, unsigned=True):
        numbers = [number for number, item in self.types.items()
                   if item["kind"] == "STRUCT" and item["name"] == type_name]
        if len(numbers) != 1:
            raise ValueError("missing or ambiguous BTF structure: " + type_name)
        number, total = numbers[0], 0
        for component in path.split("."):
            number, offset = self.member(number, component)
            total += offset
        item = self.resolve(number)
        actual_size = re.search(r"\bsize=(\d+)", item["body"])
        nr_bits = re.search(r"\bnr_bits=(\d+)", item["body"])
        if (item["kind"] != "INT" or not actual_size or int(actual_size[1]) != size
                or not nr_bits or int(nr_bits[1]) != size * 8
                or (unsigned and not re.search(r"\bencoding=(?:\(none\)|UNSIGNED)(?:\s|$)", item["body"]))):
            raise ValueError("unexpected BTF scalar for " + path)
        return total

    def require_single_pointer_argument(self, function, structure):
        functions = [item for item in self.types.values()
                     if item["kind"] == "FUNC" and item["name"] == function]
        if len(functions) != 1:
            raise ValueError("missing or ambiguous BTF function: " + function)
        match = re.search(r"\btype_id=(\d+)", functions[0]["body"])
        if not match:
            raise ValueError("BTF function has no prototype")
        prototype = self.resolve(int(match[1]))
        arguments = re.findall(r"'[^']+' type_id=(\d+)", prototype["body"])
        if prototype["kind"] != "FUNC_PROTO" or len(arguments) != 1:
            raise ValueError("unexpected BTF function arguments: " + function)
        pointer = self.resolve(int(arguments[0]))
        target = re.search(r"\btype_id=(\d+)", pointer["body"])
        if pointer["kind"] != "PTR" or not target:
            raise ValueError("BTF function argument is not a pointer")
        target = self.resolve(int(target[1]))
        if target["kind"] != "STRUCT" or target["name"] != structure:
            raise ValueError("unexpected BTF function argument type: " + function)


def probe_layout(machine=None, btf_path=Path("/sys/kernel/btf/vmlinux")):
    machine = machine or platform.machine()
    if machine not in ("x86_64", "amd64"):
        return dict(mode="pfn", machine=machine)
    try:
        result = subprocess.run(
            ["bpftool", "btf", "dump", "file", str(btf_path), "format", "raw"],
            capture_output=True, text=True, timeout=30, check=True)
        with Path(btf_path).open("rb") as stream:
            digest = hashlib.sha256()
            for chunk in iter(lambda: stream.read(8388608), b""):
                digest.update(chunk)
    except (OSError, subprocess.SubprocessError) as error:
        raise ValueError("x86 source training requires bpftool and readable running-kernel BTF") from error
    btf = BTF(result.stdout)
    btf.require_single_pointer_argument("wp_page_copy", "vm_fault")
    btf.require_single_pointer_argument("record_steal_time", "kvm_vcpu")
    return dict(
        mode="x86-steal-v1", machine=machine, btf_sha256=digest.hexdigest(),
        fault_address_offset=btf.scalar_offset("vm_fault", "address", 8),
        steal_msr_offset=btf.scalar_offset("kvm_vcpu", "arch.st.msr_val", 8),
        vcpu_id_offset=btf.scalar_offset("kvm_vcpu", "vcpu_id", 4, unsigned=False),
    )


def probe_definitions(group, layout):
    definitions = {
        "pfn_in": "p:" + group + "/pfn_in __kvm_faultin_pfn gfn=$arg2:u64 foll=$arg3:u32",
        "pfn_out": "r2048:" + group + "/pfn_out __kvm_faultin_pfn",
        "cow": "p:" + group + "/cow wp_page_copy",
    }
    if layout["mode"] == "x86-steal-v1":
        definitions["cow"] += " address=+" + str(layout["fault_address_offset"]) + "($arg1):x64"
        definitions["steal_in"] = (
            "p:" + group + "/steal_in record_steal_time msr=+"
            + str(layout["steal_msr_offset"]) + "($arg1):x64 vcpu_id=+"
            + str(layout["vcpu_id_offset"]) + "($arg1):u32")
        definitions["steal_out"] = "r2048:" + group + "/steal_out record_steal_time"
    elif layout["mode"] != "pfn":
        raise ValueError("unknown training probe layout")
    return definitions
