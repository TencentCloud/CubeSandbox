#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Cross-check cubeiaa files with an independent DEFLATE implementation.

    xcheck.py decode <original> <cubeiaa-file>
    xcheck.py encode <original> <cubeiaa-file> <chunk-size> [window-bits]

decode inflates every chunk with Python's zlib and compares the result with
the original file. encode writes a cubeiaa file whose chunks were deflated by
zlib, so that other decoders (IAA) have something they did not produce to
read. window-bits defaults to 12: IAA cannot decode references farther back
than 4 KiB, so that is the window the zlib engine of cubeiaa uses too.
"""
import struct
import sys
import zlib

MAGIC = b"CUBEIAC1"
HEADER = "<8sHHIIIQQQIIQ"
INDEX = "<QIIII"
CHUNK_STORED = 0x80000000
CHUNK_ZERO = 0x40000000


def header_crc(hdr):
    return zlib.crc32(hdr[:52] + b"\0" * 4 + hdr[56:]) & 0xFFFFFFFF


def decode(orig_path, ciaa_path):
    with open(orig_path, "rb") as f:
        orig = f.read()  # holes read as zeros
    with open(ciaa_path, "rb") as f:
        data = f.read()
    if len(data) < 64:
        raise SystemExit("file is shorter than a header")
    (magic, version, hdr_size, _flags, _chunk_size, count, orig_size, index_off,
     data_off, _engine, crc, _reserved) = struct.unpack(HEADER, data[:64])
    if magic != MAGIC or version != 1 or hdr_size != 64:
        raise SystemExit("not a cubeiaa v1 file")
    if header_crc(data[:64]) != crc:
        raise SystemExit("header checksum mismatch")
    if len(orig) != orig_size:
        raise SystemExit("original size %d, header says %d" % (len(orig), orig_size))
    if index_off != 64 or data_off != 64 + 24 * count:
        raise SystemExit("inconsistent offsets")
    pos = data_off
    for i in range(count):
        off, raw_len, comp_len, cflags, ccrc = struct.unpack(
            INDEX, data[index_off + 24 * i:index_off + 24 * (i + 1)])
        payload = data[pos:pos + comp_len]
        pos += comp_len
        if len(payload) != comp_len:
            raise SystemExit("chunk %d is truncated" % i)
        if cflags & CHUNK_ZERO:
            if comp_len != 0:
                raise SystemExit("zero chunk %d carries data" % i)
            raw = b"\0" * raw_len
        elif cflags & CHUNK_STORED:
            if comp_len != raw_len:
                raise SystemExit("stored chunk %d has a bad length" % i)
            raw = payload
        else:
            d = zlib.decompressobj(-15)
            raw = d.decompress(payload)
            if not d.eof or d.unused_data:
                raise SystemExit("chunk %d is not one raw DEFLATE stream" % i)
        if len(raw) != raw_len:
            raise SystemExit("chunk %d inflated to %d bytes, expected %d" % (i, len(raw), raw_len))
        if zlib.crc32(raw) & 0xFFFFFFFF != ccrc:
            raise SystemExit("chunk %d checksum mismatch" % i)
        if orig[off:off + raw_len] != raw:
            raise SystemExit("chunk %d differs from the original" % i)
    print("decode ok: %d chunks, %d bytes" % (count, len(orig)))


def encode(orig_path, ciaa_path, chunk_size, window_bits=12):
    with open(orig_path, "rb") as f:
        orig = f.read()
    entries = []
    payloads = []
    for off in range(0, len(orig), chunk_size):
        raw = orig[off:off + chunk_size]
        comp = zlib.compressobj(1, zlib.DEFLATED, -window_bits)
        payload = comp.compress(raw) + comp.flush()
        crc = zlib.crc32(raw) & 0xFFFFFFFF
        if not raw.strip(b"\0"):
            entries.append((off, len(raw), 0, CHUNK_ZERO, crc))
        elif len(payload) < len(raw):
            entries.append((off, len(raw), len(payload), 0, crc))
            payloads.append(payload)
        else:
            entries.append((off, len(raw), len(raw), CHUNK_STORED, crc))
            payloads.append(raw)
    count = len(entries)
    data_off = 64 + 24 * count
    hdr = bytearray(struct.pack(HEADER, MAGIC, 1, 64, 1, chunk_size, count, len(orig),
                                64, data_off, 3, 0, 0))
    struct.pack_into("<I", hdr, 52, header_crc(hdr))
    with open(ciaa_path, "wb") as f:
        f.write(hdr)
        for e in entries:
            f.write(struct.pack(INDEX, *e))
        for p in payloads:
            f.write(p)
    print("encode ok: %d chunks, %d bytes" % (count, len(orig)))


def main():
    args = sys.argv[1:]
    if len(args) == 3 and args[0] == "decode":
        decode(args[1], args[2])
    elif len(args) == 4 and args[0] == "encode":
        encode(args[1], args[2], int(args[3], 0))
    elif len(args) == 5 and args[0] == "encode":
        encode(args[1], args[2], int(args[3], 0), int(args[4], 0))
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main()
