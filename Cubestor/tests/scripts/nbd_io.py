#!/usr/bin/env python3
"""Minimal Fixed Newstyle NBD client for stamp write/read/check/flush."""
from __future__ import print_function
import argparse, hashlib, socket, struct, sys

NBD_MAGIC = 0x4E42444D41474943
NBD_OPTS_MAGIC = 0x49484156454F5054
NBD_REP_MAGIC = 0x3E889045565A9
NBD_OPT_GO = 7
NBD_REP_ACK = 1
NBD_REP_INFO = 3
NBD_CMD_READ = 0
NBD_CMD_WRITE = 1
NBD_CMD_FLUSH = 3
NBD_CMD_FLAG_FUA = 1 << 0
NBD_REQUEST_MAGIC = 0x25609513
NBD_SIMPLE_REPLY_MAGIC = 0x67446698
NBD_FLAG_C_FIXED_NEWSTYLE = 1 << 0
NBD_FLAG_C_NO_ZEROES = 1 << 1


def recvall(sock, n):
    buf = bytearray()
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise EOFError("nbd eof")
        buf += chunk
    return bytes(buf)


class Nbd(object):
    def __init__(self, host, port, name):
        self.s = socket.create_connection((host, port), timeout=30)
        self.s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        init = recvall(self.s, 18)
        magic = struct.unpack(">Q", init[0:8])[0]
        if magic != NBD_MAGIC:
            raise RuntimeError("bad magic %#x" % magic)
        cflags = NBD_FLAG_C_FIXED_NEWSTYLE | NBD_FLAG_C_NO_ZEROES
        self.s.sendall(struct.pack(">I", cflags))
        name_b = name.encode("utf-8")
        payload = struct.pack(">I", len(name_b)) + name_b + struct.pack(">H", 0)
        self.s.sendall(struct.pack(">QII", NBD_OPTS_MAGIC, NBD_OPT_GO, len(payload)) + payload)
        size = None
        while True:
            hdr = recvall(self.s, 20)
            magic, opt, reply_type, reply_len = struct.unpack(">QIII", hdr)
            if magic != NBD_REP_MAGIC:
                raise RuntimeError("bad rep magic")
            body = recvall(self.s, reply_len) if reply_len else b""
            if reply_type == NBD_REP_INFO and len(body) >= 10 and struct.unpack(">H", body[:2])[0] == 0:
                size = struct.unpack(">Q", body[2:10])[0]
            elif reply_type == NBD_REP_ACK:
                break
            elif reply_type >= 2**31:
                raise RuntimeError("nbd error reply %s" % reply_type)
        if size is None:
            raise RuntimeError("no size")
        self.size = size
        self.cookie = 1

    def _req(self, cmd, offset, length, flags=0, data=b""):
        cookie = self.cookie
        self.cookie += 1
        self.s.sendall(
            struct.pack(">IHHQQI", NBD_REQUEST_MAGIC, flags, cmd, cookie, offset, length) + data
        )
        while True:
            magic, err, rcookie = struct.unpack(">IIQ", recvall(self.s, 16))
            if magic != NBD_SIMPLE_REPLY_MAGIC:
                raise RuntimeError("bad simple reply")
            if rcookie != cookie:
                continue
            if err != 0:
                raise RuntimeError("nbd errno %s" % err)
            if cmd == NBD_CMD_READ:
                return recvall(self.s, length)
            return b""

    def pread(self, offset, length):
        return self._req(NBD_CMD_READ, offset, length)

    def pwrite(self, offset, data, fua=False):
        flags = NBD_CMD_FLAG_FUA if fua else 0
        self._req(NBD_CMD_WRITE, offset, len(data), flags, data)

    def flush(self):
        self._req(NBD_CMD_FLUSH, 0, 0)

    def close(self):
        try:
            self.s.close()
        except Exception:
            pass


def stamp(page, gen, salt):
    bs = 4096
    head = struct.pack("<QQQ", page, gen, salt) + hashlib.sha256(
        ("%d:%d:%d" % (page, gen, salt)).encode()
    ).digest()
    return (head * ((bs // len(head)) + 1))[:bs]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, required=True)
    ap.add_argument("--name", required=True)
    ap.add_argument("--op", choices=["write", "read", "check", "bench"], required=True)
    ap.add_argument("--pages", type=int, default=256)
    ap.add_argument("--start-page", type=int, default=0)
    ap.add_argument("--gen", type=int, default=1)
    ap.add_argument("--salt", type=int, default=1)
    args = ap.parse_args()
    n = Nbd(args.host, args.port, args.name)
    try:
        if args.op == "write":
            for i in range(args.pages):
                p = args.start_page + i
                n.pwrite(p * 4096, stamp(p, args.gen, args.salt), fua=(p % 32 == 31))
            n.flush()
        elif args.op in ("read", "check"):
            for i in range(args.pages):
                p = args.start_page + i
                got = n.pread(p * 4096, 4096)
                exp = stamp(p, args.gen, args.salt)
                if got != exp:
                    print(
                        "MISMATCH page=%d gen=%d salt=%d" % (p, args.gen, args.salt),
                        file=sys.stderr,
                    )
                    sys.exit(2)
        elif args.op == "bench":
            import os, time

            buf = os.urandom(4096)
            t0 = time.time()
            for p in range(args.pages):
                page = struct.pack("<QQ", p, p * 3) + buf[16:]
                n.pwrite(p * 4096, page)
            n.flush()
            t1 = time.time()
            for p in range(args.pages):
                n.pread(p * 4096, 4096)
            t2 = time.time()
            bytes_ = args.pages * 4096
            print(
                "write_mibs=%.2f read_mibs=%.2f pages=%d write_s=%.3f read_s=%.3f"
                % (
                    (bytes_ / 1e6) / (t1 - t0),
                    (bytes_ / 1e6) / (t2 - t1),
                    args.pages,
                    t1 - t0,
                    t2 - t1,
                )
            )
        print("OK")
    finally:
        n.close()


if __name__ == "__main__":
    main()
