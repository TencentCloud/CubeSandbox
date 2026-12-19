#!/usr/bin/env python3
"""Manage private-page profiles without modifying memory images (standard library only)."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import stat
import sys
import tempfile

PAGE_SIZE = 4096
MAX_PAGES = 4096
MAX_PROFILE_BYTES = 256 * 1024
U64_MAX = (1 << 64) - 1


def fingerprint(st):
    ms, mn = divmod(st.st_mtime_ns, 1_000_000_000)
    cs, cn = divmod(st.st_ctime_ns, 1_000_000_000)
    return dict(dev=st.st_dev, ino=st.st_ino, len=st.st_size,
                mtime_sec=ms, mtime_nsec=mn, ctime_sec=cs, ctime_nsec=cn)


def source_path(name):
    path = Path(name).resolve(strict=True)
    st = path.stat()
    if not stat.S_ISREG(st.st_mode) or st.st_size <= 0:
        raise ValueError("memory source must be a nonempty regular file")
    return path


def sidecar(path):
    return Path(str(path) + ".cow-pages.json")


def read_profile(path):
    # Inspect the opened descriptor: a prior path.stat() would race with replacement.
    # NONBLOCK prevents a FIFO from blocking before the regular-file check.
    fd = os.open(path, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW | os.O_CLOEXEC)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise ValueError("profile must be a regular non-symlink file")
        if not 0 < st.st_size <= MAX_PROFILE_BYTES:
            raise ValueError("profile must contain at most 256 KiB")
        data = bytearray()
        while len(data) <= MAX_PROFILE_BYTES:
            chunk = os.read(fd, min(65536, MAX_PROFILE_BYTES + 1 - len(data)))
            if not chunk:
                break
            data.extend(chunk)
        if len(data) > MAX_PROFILE_BYTES:
            raise ValueError("profile exceeds 256 KiB")
        return json.loads(data)
    finally:
        os.close(fd)


def read_pages(path):
    with open(path, encoding="ascii") as stream:
        if stream.readline().strip() != "CUBE_COW_DIAG_V1 4096":
            raise ValueError("invalid pages header; expected CUBE_COW_DIAG_V1 4096")
        pages = []
        for line in stream:
            token = line.strip()
            digits = token[2:] if token.startswith("0x") else token
            if not digits or any(c not in "0123456789abcdefABCDEF" for c in digits):
                raise ValueError("invalid hexadecimal GFN")
            gfn = int(token, 16)
            if gfn > U64_MAX // PAGE_SIZE:
                raise ValueError("GFN byte offset overflows u64")
            if pages and gfn <= pages[-1]:
                raise ValueError("GFNs must be strictly increasing without duplicates")
            pages.append(gfn)
            if len(pages) > MAX_PAGES:
                raise ValueError("profile exceeds 4096 pages")
    if not pages:
        raise ValueError("page list must not be empty")
    return pages


def hash_source(path):
    # One open descriptor binds hashing and both metadata snapshots to the same inode.
    with open(path, "rb") as stream:
        before = os.fstat(stream.fileno())
        if not stat.S_ISREG(before.st_mode) or before.st_size <= 0:
            raise ValueError("memory source must be a nonempty regular file")
        digest = hashlib.sha256()
        while True:
            chunk = stream.read(1024 * 1024)
            if not chunk:
                break
            digest.update(chunk)
        after = os.fstat(stream.fileno())
        if fingerprint(before) != fingerprint(after) or fingerprint(after) != fingerprint(path.stat()):
            raise ValueError("memory source changed while hashing")
    return fingerprint(after), digest.hexdigest()


def publish(path, profile, replace=False):
    # Hard-link publication provides atomic no-clobber behavior; replace is explicit.
    fd, temporary = tempfile.mkstemp(prefix="." + path.name + ".", dir=path.parent)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            json.dump(profile, stream, sort_keys=True)
            stream.write("\n")
            stream.flush()
            os.fsync(stream.fileno())
        if replace:
            os.replace(temporary, path)
        else:
            try:
                os.link(temporary, path)
            except FileExistsError:
                raise ValueError("sidecar already exists; use --replace to overwrite") from None
    finally:
        try:
            os.unlink(temporary)
        except FileNotFoundError:
            pass


def register(args):
    path = source_path(args.memory_file)
    target = sidecar(path)
    if target.exists() and not args.replace:
        raise ValueError("sidecar already exists; use --replace to overwrite")
    pages = read_pages(args.pages)
    source, digest = hash_source(path)
    expected = args.expected_sha256
    if expected is not None:
        if len(expected) != 64 or any(c not in "0123456789abcdefABCDEF" for c in expected):
            raise ValueError("expected SHA-256 must contain 64 hexadecimal characters")
        if digest != expected.lower():
            raise ValueError("source SHA-256 mismatch")
    publish(target, dict(version=1, page_size=PAGE_SIZE, source=source,
                         source_sha256=digest, gfns=pages, enabled=not args.disabled), args.replace)
    print(target)


def validate_profile(profile):
    if not isinstance(profile, dict):
        raise ValueError("invalid profile object")
    if type(profile.get("version")) is not int or profile["version"] != 1:
        raise ValueError("unsupported profile version")
    if type(profile.get("page_size")) is not int or profile["page_size"] != PAGE_SIZE:
        raise ValueError("invalid profile page_size")
    if type(profile.get("enabled", True)) is not bool:
        raise ValueError("invalid profile enabled switch")
    digest = profile.get("source_sha256")
    if not isinstance(digest, str) or len(digest) != 64 or any(c not in "0123456789abcdefABCDEF" for c in digest):
        raise ValueError("invalid profile source_sha256")
    source = profile.get("source")
    if not isinstance(source, dict):
        raise ValueError("invalid profile source fingerprint")
    for key in ("dev", "ino", "len", "mtime_sec", "mtime_nsec", "ctime_sec", "ctime_nsec"):
        value = source.get(key)
        low, high = (-(1 << 63), (1 << 63) - 1) if key.endswith("_sec") else (0, U64_MAX)
        if type(value) is not int or not low <= value <= high:
            raise ValueError("invalid profile source fingerprint field: " + key)
    if source["len"] == 0 or source["mtime_nsec"] >= 1_000_000_000 or source["ctime_nsec"] >= 1_000_000_000:
        raise ValueError("invalid profile source fingerprint bounds")
    pages = profile.get("gfns")
    if not isinstance(pages, list) or not 1 <= len(pages) <= MAX_PAGES:
        raise ValueError("invalid profile page count")
    previous = -1
    for gfn in pages:
        if type(gfn) is not int or not 0 <= gfn <= U64_MAX // PAGE_SIZE or gfn <= previous:
            raise ValueError("invalid profile GFNs; expected increasing u64 byte offsets")
        previous = gfn


def show(args):
    path = source_path(args.memory_file)
    profile = read_profile(sidecar(path))
    validate_profile(profile)
    print(json.dumps(dict(version=profile["version"], page_size=profile["page_size"],
                         page_count=len(profile["gfns"]), enabled=profile.get("enabled", True),
                         valid=profile["source"] == fingerprint(path.stat())), sort_keys=True))


def set_enabled(args):
    path = source_path(args.memory_file)
    target = sidecar(path)
    profile = read_profile(target)
    validate_profile(profile)
    if profile["source"] != fingerprint(path.stat()):
        raise ValueError("memory source fingerprint changed; register a fresh profile")
    profile["enabled"] = args.command == "enable"
    publish(target, profile, replace=True)
    print(json.dumps(dict(enabled=profile["enabled"], profile=str(target)), sort_keys=True))


def remove(args):
    path = source_path(args.memory_file)
    sidecar(path).unlink()
    print("sidecar removed")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    for name, handler in (("register", register), ("show", show), ("remove", remove),
                          ("enable", set_enabled), ("disable", set_enabled)):
        cmd = commands.add_parser(name)
        cmd.add_argument("--memory-file", required=True)
        cmd.set_defaults(handler=handler)
        if name == "register":
            cmd.add_argument("--pages", required=True)
            cmd.add_argument("--disabled", action="store_true",
                             help="register without enabling private-page preparation")
            cmd.add_argument("--expected-sha256")
            cmd.add_argument("--replace", action="store_true")
    args = parser.parse_args(argv)
    try:
        args.handler(args)
    except (OSError, ValueError, KeyError, TypeError) as error:
        print("cow-pages: " + str(error), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
