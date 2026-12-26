#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Round-trip and cross-implementation tests for cubeiaa.
#
#   test/run_tests.sh [path-to-cubeiaa] [work-directory]
#
# Without a work directory one is made under /tmp and removed when the script
# ends, however it ends: it holds some 220 MB. One that is given is left as it is.
# Needs bash, coreutils, dd, cmp and python3 with the zlib module. To build
# test/serve_probe.c it also needs a C compiler (CC, default cc); without one the
# snapshot checks are skipped.
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
BIN=${1:-./cubeiaa}
GIVEN_WD=${2:-}
WD=${GIVEN_WD:-$(mktemp -d /tmp/cubeiaa-test.XXXXXX)}
[ -n "$GIVEN_WD" ] || trap 'rm -rf -- "$WD"' EXIT
PYTHON=${PYTHON:-python3}
MiB=1048576

pass=0
fail=0
ok() { pass=$((pass + 1)); echo "PASS $*"; }
bad() { fail=$((fail + 1)); echo "FAIL $*"; }
# The engines are probed once. An engine that answers "yes" here has to pass
# every test below; one that answers "no" (e.g. no IAA device on this host) is
# left out. Probing again per test would let an engine drop out unnoticed.
avail=$("$BIN" engines | awk '{ printf "%s=%s ", $1, $2 }')
has() { case " $avail " in *" $1=yes "*) return 0 ;; esac; return 1; }

case "$WD" in /*) ;; *) WD="$PWD/$WD" ;; esac
case "$BIN" in /*) ;; *) BIN="$PWD/$BIN" ;; esac
[ -x "$BIN" ] || { echo "cubeiaa binary not found at $BIN; build it first" >&2; exit 2; }
mkdir -p "$WD" || exit 1
cd "$WD" || exit 1
echo "binary: $BIN"
echo "workdir: $WD"
"$BIN" engines

# info_field <file> <field>: one number of the first line of `cubeiaa info`.
info_field() { "$BIN" info "$1" 2>/dev/null | head -n 1 | tr ' ' '\n' | sed -n "s/^$2=//p" | head -n 1; }

# ---- test data ------------------------------------------------------------
head -c $((16 * MiB)) /dev/urandom > random.bin
cat "$HERE"/../src/*.c "$HERE"/../include/*.h "$HERE"/../tools/*.c > text.src
: > text.bin
while [ "$(stat -c %s text.bin)" -lt $((16 * MiB)) ]; do cat text.src >> text.bin; done
head -c $((16 * MiB)) text.bin > text.tmp && mv text.tmp text.bin
# 64 MiB, mostly holes: data at 4M, explicit zeros at 16M, unaligned text at
# 33M+28K, 64K of random bytes at 60M.
rm -f sparse.bin && truncate -s $((64 * MiB)) sparse.bin
dd if=random.bin of=sparse.bin bs=1M count=1 seek=4 conv=notrunc status=none
dd if=/dev/zero of=sparse.bin bs=1M count=8 seek=16 conv=notrunc status=none
dd if=text.bin of=sparse.bin bs=4096 count=700 seek=$((33 * 256 + 7)) conv=notrunc status=none
dd if=random.bin of=sparse.bin bs=64K count=1 seek=960 conv=notrunc status=none
printf 'hello cubeiaa\n' > tiny.bin
: > empty.bin

engines="zlib"
has sw && engines="$engines sw"
has iaa && engines="$engines iaa"
echo "testing engines: $engines"

# ---- round trips ----------------------------------------------------------
for f in random.bin text.bin sparse.bin tiny.bin empty.bin; do
  for e in $engines; do
    for cfg in "-j 1 -c 64K" "-j 1 -c 4M" "-j 4 -c 1M" "-j 8 -c 16M"; do
      for h in fixed dynamic; do
        [ "$h" = dynamic ] && [ "$e" = zlib ] && continue
        tag="$f engine=$e huffman=$h $cfg"
        "$BIN" compress -e "$e" -m "$h" $cfg "$f" "$f.ciaa" > compress.log 2>&1 ||
          { bad "compress $tag: $(head -1 compress.log)"; continue; }
        "$BIN" decompress "$f.ciaa" "$f.out" > decompress.log 2>&1 ||
          { bad "decompress $tag: $(head -1 decompress.log)"; continue; }
        cmp -s "$f" "$f.out" && ok "roundtrip $tag" || bad "roundtrip $tag"
        for de in $engines; do
          "$BIN" verify -e "$de" "$f.ciaa" "$f" > verify.log 2>&1 &&
            ok "verify $tag with $de" || bad "verify $tag with $de: $(head -1 verify.log)"
        done
      done
    done
  done
done

# ---- sparse layout --------------------------------------------------------
"$BIN" compress sparse.bin sparse.ciaa > /dev/null &&
  "$BIN" decompress sparse.ciaa sparse.out > /dev/null
alloc=$(du -B1 sparse.out | cut -f1)
if cmp -s sparse.bin sparse.out && [ "$alloc" -lt $((40 * MiB)) ]; then
  ok "sparse layout is preserved ($alloc of $((64 * MiB)) bytes allocated)"
else
  bad "sparse layout is preserved ($alloc of $((64 * MiB)) bytes allocated)"
fi

# ---- extents close together are one range ---------------------------------
# Pieces of data with a hole of no more than 64 KiB between them are compressed
# as one range, whatever their offset in the file: the hole reads as zeros. A
# wider hole keeps them apart. The pieces are written with direct I/O where the
# filesystem allows it, so that they are not in the page cache and what is
# listed comes from the extent map of the file alone.
direct=""
dd if=/dev/zero of=direct.probe bs=4096 count=1 oflag=direct status=none 2>/dev/null && direct="oflag=direct"
# pieces <file> <page>...: a 64 MiB file of holes with four pages of random
# data at each of the pages.
pieces() {
  f=$1
  shift
  rm -f "$f" && truncate -s $((64 * MiB)) "$f"
  for page in "$@"; do
    dd if=random.bin of="$f" bs=4096 count=4 seek="$page" conv=notrunc $direct status=none
  done
}
rm -f near.ciaa far.ciaa direct.probe
pieces near.bin 256 265
pieces far.bin 256 265 330
"$BIN" compress -e zlib near.bin near.ciaa > /dev/null 2>&1 &&
  [ "$(info_field near.ciaa chunks)" = 1 ] &&
  ok "two pieces of data 20 KiB apart are one chunk" ||
  bad "pieces of data close together are not merged ($(info_field near.ciaa chunks) chunks)"
"$BIN" compress -e zlib far.bin far.ciaa > /dev/null 2>&1 &&
  [ "$(info_field far.ciaa chunks)" = 2 ] &&
  ok "a third piece 244 KiB after them is a chunk of its own" ||
  bad "pieces of data far apart are merged ($(info_field far.ciaa chunks) chunks)"
"$BIN" decompress near.ciaa near.out > /dev/null 2>&1 && cmp -s near.bin near.out &&
  ok "the merged range reads back as written" ||
  bad "the merged range does not read back as written"
"$BIN" decompress far.ciaa far.out > /dev/null 2>&1 && cmp -s far.bin far.out &&
  ok "the ranges apart read back as written" ||
  bad "the ranges apart do not read back as written"
rm -f near.bin near.ciaa near.out far.bin far.ciaa far.out

# ---- independent implementation ------------------------------------------
if "$PYTHON" -c 'import zlib' 2>/dev/null; then
  hw=$(has iaa && echo iaa || echo zlib)
  for f in random.bin text.bin sparse.bin; do
    "$BIN" compress -e "$hw" -c 256K "$f" "$f.ciaa" > /dev/null
    "$PYTHON" "$HERE/xcheck.py" decode "$f" "$f.ciaa" > xcheck.log 2>&1 &&
      ok "python zlib decodes $f.ciaa written by $hw" ||
      bad "python zlib decodes $f.ciaa written by $hw: $(head -1 xcheck.log)"
    "$PYTHON" "$HERE/xcheck.py" encode "$f" "$f.py.ciaa" 65536 > /dev/null 2>&1
    for de in $engines; do
      "$BIN" decompress -e "$de" "$f.py.ciaa" "$f.py.out" > /dev/null 2>&1 &&
        cmp -s "$f" "$f.py.out" &&
        ok "$de decodes $f written by python zlib" ||
        bad "$de decodes $f written by python zlib"
    done
  done
else
  echo "SKIP python cross-check: $PYTHON has no zlib module"
fi

# ---- known limit: IAA decodes only 4 KiB of history ------------------------
# An 8K random block repeated 64 times: zlib with a 32K window refers back
# 8 KiB, which IAA cannot decode; with the default 4K window the block is out
# of reach and the data is stored raw.
head -c 8192 random.bin > block8k.bin
for i in 1 2 3 4; do cat block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin block8k.bin; done > far.bin
"$BIN" compress -e zlib -w 32K -c 4M far.bin far32.ciaa > /dev/null 2>&1
"$BIN" compress -e zlib -w 4K -c 4M far.bin far4.ciaa > /dev/null 2>&1
"$BIN" verify -e zlib far32.ciaa far.bin > /dev/null 2>&1 &&
  ok "zlib reads a stream that refers 8 KiB back" ||
  bad "zlib reads a stream that refers 8 KiB back"
if has iaa; then
  "$BIN" verify -e iaa far32.ciaa far.bin > /dev/null 2>&1 &&
    bad "iaa accepted a stream that refers 8 KiB back; the 4K window assumption is wrong" ||
    ok "iaa rejects a stream that refers 8 KiB back (expected)"
  "$BIN" verify -e iaa far4.ciaa far.bin > /dev/null 2>&1 &&
    ok "iaa reads the same data compressed with the 4K window" ||
    bad "iaa reads the same data compressed with the 4K window"
fi
rm -f far.bin

# ---- a thread on a socket without an IAA device ---------------------------
# QPL 1.x submits a job only to the devices of the node the thread runs on, so
# a thread on a socket without an enabled IAA device has to be moved to a
# socket that has one for the time of each job.
other_cpu=""
if has iaa && command -v taskset > /dev/null; then
  dev_nodes=$(for d in /sys/bus/dsa/devices/iax[0-9]*; do
                [ "$(cat "$d/state" 2>/dev/null)" = enabled ] && cat "$d/numa_node" 2>/dev/null
              done | sort -u | tr '\n' ' ')
  for n in /sys/devices/system/node/node[0-9]*; do
    node=$(basename "$n" | sed 's/node//')
    case " $dev_nodes " in *" $node "*) continue ;; esac
    first=$(cut -d, -f1 "$n/cpulist" 2>/dev/null | cut -d- -f1)
    case "$first" in ''|*[!0-9]*) continue ;; esac
    other_cpu=$first
    break
  done
fi
if [ -n "$other_cpu" ]; then
  pin() { taskset -c "$other_cpu" "$@"; }
  if pin "$BIN" compress -e iaa -c 256K -j 1 text.bin numa.ciaa > numa.log 2>&1 &&
     pin "$BIN" decompress -e iaa numa.ciaa numa.out >> numa.log 2>&1 &&
     cmp -s text.bin numa.out; then
    ok "iaa roundtrip from a thread pinned to CPU $other_cpu, a socket without an IAA device"
  else
    bad "iaa roundtrip from a thread pinned to CPU $other_cpu: $(head -1 numa.log)"
  fi
  # 8 worker threads, all started on that CPU: every worker has to move by itself.
  if pin "$BIN" compress -e iaa -c 64K -j 8 sparse.bin numam.ciaa >> numa.log 2>&1 &&
     pin "$BIN" verify -e iaa numam.ciaa sparse.bin >> numa.log 2>&1; then
    ok "iaa with 8 worker threads pinned to CPU $other_cpu"
  else
    bad "iaa with 8 worker threads pinned to CPU $other_cpu: $(tail -1 numa.log)"
  fi
  # Information only: what happens when the move is switched off.
  if pin env CUBEIAA_IAA_NO_MIGRATE=1 "$BIN" compress -e iaa -c 256K -j 1 text.bin numan.ciaa > numan.log 2>&1; then
    echo "INFO without the thread move (CUBEIAA_IAA_NO_MIGRATE=1) iaa still works from CPU $other_cpu"
  else
    echo "INFO without the thread move (CUBEIAA_IAA_NO_MIGRATE=1): $(head -1 numan.log)"
  fi
else
  echo "SKIP socket test: every node with CPUs has an enabled IAA device, or taskset is missing"
fi

# ---- every engine reads every other engine --------------------------------
MATRIX="$HERE/../cubeiaa-enginetest"
if [ -x "$MATRIX" ]; then
  "$MATRIX" > matrix.log 2>&1
  # zlib-32K is expected to be unreadable by iaa and sw; nothing else may fail.
  if grep -v 'zlib-32K' matrix.log | grep -q -E 'error\(|WRONG\(|device-unavailable'; then
    bad "engine matrix: $(grep -v 'zlib-32K' matrix.log | grep -E 'error\(|WRONG\(|device-unavailable' | head -1)"
  else
    ok "engine matrix: $(grep -v 'zlib-32K' matrix.log | grep -c -E ':ok' ) decodes, no failure"
  fi
  echo "engine matrix (see $WD/matrix.log):"
  sed 's/  */ /g' matrix.log | grep -v '^engines' | head -60
fi

# ---- damaged input must be rejected --------------------------------------
"$BIN" compress -e zlib -c 64K text.bin corrupt.ciaa > /dev/null
size=$(stat -c %s corrupt.ciaa)
printf '\377\252' | dd of=corrupt.ciaa bs=1 seek=$((size - 100)) conv=notrunc status=none
"$BIN" verify corrupt.ciaa > /dev/null 2>&1 &&
  bad "a corrupted payload is accepted" || ok "a corrupted payload is rejected"
head -c $((size - 4096)) corrupt.ciaa > truncated.ciaa
"$BIN" verify truncated.ciaa > /dev/null 2>&1 &&
  bad "a truncated file is accepted" || ok "a truncated file is rejected"

# A chunk that did not compress is stored as it was read. decompress has to
# check its checksum too, or damaged bytes end up in the output with exit
# status 0.
head -c 1M /dev/urandom > random.bin
"$BIN" compress -e zlib -c 64K random.bin stored.ciaa > /dev/null
info=$("$BIN" info stored.ciaa)
stored_chunks=$(echo "$info" | sed 's/.*stored=\([0-9]*\).*/\1/')
data_off=$(echo "$info" | sed 's/.*data_offset=\([0-9]*\).*/\1/')
[ "$stored_chunks" -gt 0 ] &&
  ok "incompressible input has $stored_chunks stored chunks" ||
  bad "incompressible input has no stored chunk to test with"
head -c 64 /dev/zero | tr '\0' '\377' |
  dd of=stored.ciaa bs=1 seek=$((data_off + 32)) conv=notrunc status=none
"$BIN" decompress stored.ciaa stored.out > /dev/null 2>&1 &&
  bad "damaged bytes in a stored chunk are decoded" ||
  ok "damaged bytes in a stored chunk are rejected by decompress"
"$BIN" decompress --no-verify stored.ciaa stored.out > /dev/null 2>&1 &&
  ok "--no-verify decodes without the checksums" ||
  bad "--no-verify fails to decode"
"$BIN" verify stored.ciaa stored.out > /dev/null 2>&1 &&
  bad "verify accepts a damaged stored chunk" ||
  ok "verify rejects a damaged stored chunk"

# A memory image as the hypervisor leaves it is a reflinked file with pages
# freshly written, into shared extents and into holes, and not yet synced.
# Listing its extents is tricky there: on XFS, SEEK_DATA / SEEK_HOLE report
# pages of the shared extents around the write as holes although they read
# back as data, and FIEMAP without the sync flag does not see the written
# pages at all. A compressor that trusts either drops such pages and the
# restored guest comes up with damaged memory, so the file is compressed
# right after writing, with no sync in between. Needs a filesystem with
# reflink; else skipped.
rm -f rl-base rl-clone rl.ciaa rl.out rl-last.bin rl-last.enc rl-last.out rl-runs
truncate -s 64M rl-base
rl_pos=0
while [ "$rl_pos" -lt $((64 * 1024 * 1024)) ]; do
  rl_data=$(( (RANDOM % 7 + 1) * 4096 ))
  rl_hole=$(( (RANDOM % 7 + 1) * 4096 ))
  head -c "$rl_data" /dev/urandom > run.tmp
  dd if=run.tmp of=rl-base bs=512 seek=$((rl_pos / 512)) conv=notrunc status=none
  echo "$rl_pos $rl_data $rl_hole" >> rl-runs
  rl_pos=$((rl_pos + rl_data + rl_hole))
done
dd if=/dev/null of=rl-base conv=notrunc,fsync status=none
if cp --reflink=always rl-base rl-clone 2> /dev/null; then
  rl_i=0
  while read -r rl_off rl_len rl_hole; do
    rl_i=$((rl_i + 1))
    head -c 4096 /dev/urandom > run.tmp
    # Every third data run gets a page in its middle: a page written over a
    # shared extent. Every second hole gets one as well: a page written where
    # the extent map has a hole.
    if [ $((rl_i % 3)) -eq 0 ]; then
      dd if=run.tmp of=rl-clone bs=512 seek=$(( (rl_off + rl_len / 2) / 4096 * 4096 / 512 )) conv=notrunc status=none
    fi
    if [ $((rl_i % 2)) -eq 0 ]; then
      dd if=run.tmp of=rl-clone bs=512 seek=$(( (rl_off + rl_len + rl_hole / 2) / 4096 * 4096 / 512 )) conv=notrunc status=none
    fi
  done < rl-runs
  "$BIN" compress -e zlib -c 1M rl-clone rl.ciaa > /dev/null &&
    "$BIN" decompress rl.ciaa rl.out > /dev/null &&
    cmp -s rl-clone rl.out &&
    ok "a reflinked file with pages just written into shared extents and into holes is kept whole" ||
    bad "a reflinked file with pages just written into shared extents and into holes loses data"
  # Compressing it must not write those pages to disk: the stream replaces the
  # image, so the sync would cost the write for nothing. filefrag shows them
  # as delayed allocation until then.
  if command -v filefrag > /dev/null; then
    rl_delalloc=$(filefrag -v rl-clone 2>/dev/null | grep -c delalloc)
    if [ "$rl_delalloc" -gt 0 ]; then
      ok "compressing does not write the pages back ($rl_delalloc are still unsynced)"
    else
      bad "compressing wrote the pages of the image back"
    fi
  else
    ok "SKIP: no filefrag here, the check that compressing does not sync did not run"
  fi

  # A single byte at the very end of an otherwise empty file.
  truncate -s 8M rl-last.bin
  printf '\254' | dd of=rl-last.bin bs=1 seek=8388607 conv=notrunc status=none
  "$BIN" compress -e zlib rl-last.bin rl-last.enc > /dev/null &&
    "$BIN" decompress rl-last.enc rl-last.out > /dev/null &&
    cmp -s rl-last.bin rl-last.out &&
    ok "a byte at the end of the file is kept" ||
    bad "a byte at the end of the file is lost"
else
  ok "SKIP: no reflink here, the reflinked-file check did not run"
fi

# ---- many processes at once -------------------------------------------------
# Every process hands its jobs to the same work queues. Started by the dozen at
# the same instant, a job is now and then not taken by a device; it is executed
# again (eng_qpl.c), and no process may fail because of it.
if ! has iaa; then
  ok "SKIP: no IAA here, the concurrent-processes check did not run"
elif ! { cat text.bin text.bin text.bin text.bin > conc.bin &&
         "$BIN" compress -e iaa conc.bin conc.ciaa > conc-comp.log 2>&1; }; then
  bad "compressing the input of the concurrent-processes check"
else
  for i in $(seq 1 64); do
    "$BIN" decompress -e iaa conc.ciaa conc-$i.out > conc-$i.log 2>&1 &
  done
  wait
  conc_failed=$(grep -l 'failure' conc-[0-9]*.log 2>/dev/null | wc -l)
  conc_bad=0
  for i in $(seq 1 64); do cmp -s conc.bin conc-$i.out || conc_bad=$((conc_bad + 1)); done
  conc_retried=$(cat conc-[0-9]*.log | grep -o 'retried=[0-9]*' | cut -d= -f2 | awk '{ s += $1 } END { print s + 0 }')
  if [ "$conc_failed" -eq 0 ] && [ "$conc_bad" -eq 0 ]; then
    ok "64 processes decompress at once without a failure ($conc_retried jobs retried)"
  else
    bad "64 processes decompress at once: $conc_failed failed, $conc_bad outputs differ"
  fi
fi
rm -f conc.bin conc.ciaa conc-[0-9]*.out conc-[0-9]*.log conc-comp.log

# ---- a restored file that replaces another one whole ------------------------
# --atomic writes beside the file it replaces and puts the result in its place
# once it is complete: whoever reads the file sees the old one or the new one.
"$BIN" compress -e zlib text.bin whole.ciaa > /dev/null &&
  printf 'the file that is there now\n' > whole.bin &&
  "$BIN" decompress --atomic whole.ciaa whole.bin > whole.log 2>&1 &&
  cmp -s text.bin whole.bin &&
  [ ! -e whole.bin.cubeiaa-decoding ] &&
  ok "decompress --atomic puts the restored file in place of the old one and leaves nothing beside it" ||
  bad "decompress --atomic: $(head -n 1 whole.log)"
# --no-sync does the same without the fsync: the file is whole for everybody
# who reads it from then on.
"$BIN" compress -e zlib text.bin whole.ciaa > /dev/null &&
  printf 'the file that is there now\n' > whole.bin &&
  "$BIN" decompress --atomic --no-sync whole.ciaa whole.bin > whole.log 2>&1 &&
  cmp -s text.bin whole.bin &&
  [ ! -e whole.bin.cubeiaa-decoding ] &&
  ok "decompress --atomic --no-sync puts the restored file in place and leaves nothing beside it" ||
  bad "decompress --atomic --no-sync: $(head -n 1 whole.log)"
head -c 4096 whole.ciaa > broken.ciaa && cat text.bin >> broken.ciaa
printf 'the file that is there now\n' > whole.bin
if "$BIN" decompress --atomic broken.ciaa whole.bin > broken.log 2>&1; then
  bad "decompress --atomic accepted a damaged file"
else
  [ "$(cat whole.bin)" = "the file that is there now" ] && [ ! -e whole.bin.cubeiaa-decoding ] &&
    ok "a restored file that cannot be decoded does not replace the old one" ||
    bad "decompress --atomic on a damaged file changed or left files behind"
fi
rm -f whole.ciaa whole.bin whole.log broken.ciaa broken.log

# ---- asked to stop, a program finishes the chunk in its hands and leaves -----
# It must not be killed: a job in flight at an accelerator belongs to the
# process that submitted it, and a process killed with one left a work queue of
# the device waiting for it for ever (Linux 6.8, idxd). So TERM, INT and HUP
# end the work between two chunks. One thread and a slower level keep the
# program busy long enough to be asked in time.
head -c $((768 * MiB)) /dev/urandom > big.bin
stops_cleanly() { # $1 = what to run, the rest: its arguments
  local what=$1
  shift
  local t0 t1
  "$BIN" "$@" > stop.log 2>&1 &
  local pid=$!
  sleep 0.6
  if ! kill -0 $pid 2> /dev/null; then
    bad "$what ended before it could be asked to stop ($(head -n 1 stop.log))"
    return
  fi
  t0=$SECONDS
  kill -TERM $pid
  wait $pid
  local rc=$?
  t1=$((SECONDS - t0))
  if [ $rc -eq 0 ]; then
    bad "$what ended well although it was asked to stop"
  elif ! grep -q "stopped before the end" stop.log; then
    bad "$what was asked to stop but said: $(head -n 1 stop.log)"
  elif [ $t1 -gt 3 ]; then
    bad "$what took $t1 s to end after it was asked to stop"
  else
    ok "$what ends cleanly when asked to stop ($t1 s): $(grep -o "stopped before the end.*" stop.log | head -n 1)"
  fi
}
stops_cleanly "compress" compress -e zlib -l 9 -j 1 big.bin big.partial.ciaa
# Text inflates at a few hundred MB a second on one thread: long enough too.
: > bigtext.bin
while [ "$(stat -c %s bigtext.bin)" -lt $((768 * MiB)) ]; do cat text.bin >> bigtext.bin; done
if "$BIN" compress -e zlib -j 8 bigtext.bin bigtext.ciaa > bigtext.log 2>&1; then
  stops_cleanly "decompress" decompress -e zlib -j 1 bigtext.ciaa big.out
  rm -f big.out
  stops_cleanly "decompress --atomic" decompress --atomic -e zlib -j 1 bigtext.ciaa big.out &&
    { [ ! -e big.out.cubeiaa-decoding ] && [ ! -e big.out ] &&
      ok "a decompress --atomic that was asked to stop leaves nothing behind" ||
      bad "a decompress --atomic that was asked to stop left a file behind"; }
else
  bad "compress of 768 MiB of text failed: $(head -n 1 bigtext.log)"
fi
rm -f big.bin bigtext.bin bigtext.ciaa bigtext.log big.out big.partial.ciaa stop.log

# ---- a snapshot of the pages a VM has modified (snap, serve) ----------------
# `cubeiaa snap` compresses the ranges of guest memory the hypervisor names,
# where the memory lies, into a stream; `cubeiaa serve` decodes such a stream
# into the memory of the hypervisor before the VM starts. A small program
# (test/serve_probe.c) stands in for the hypervisor: for snap it maps 12 MiB of
# guest memory, modifies five ranges of it and names them on the socket; for
# serve it maps 12 MiB that hold another image, does what serve asks of it,
# and checks that the ranges hold what was snapshotted and that nothing else
# was touched.
kv() { grep -o " $2=[0-9]*" <<< "$1" | head -n 1 | cut -d= -f2; }
SERVE_PROBE=${SERVE_PROBE:-}
if [ -z "$SERVE_PROBE" ] && command -v "${CC:-cc}" > /dev/null 2>&1; then
  "${CC:-cc}" -O2 -o serve-probe "$HERE/serve_probe.c" 2> serve-probe.log && SERVE_PROBE=$PWD/serve-probe
fi
if [ -z "$SERVE_PROBE" ]; then
  ok "SKIP: no way to build test/serve_probe.c, the snapshot checks did not run"
else
  "$BIN" compress -e zlib sparse.bin serve.ciaa > serve-comp.log 2>&1 ||
    bad "compress for the serve checks: $(head -1 serve-comp.log)"
  # A serve that no hypervisor comes for, because the sandbox could not be
  # started, leaves by itself; one that is asked to stop while it waits leaves.
  # It does not read its stream before the hypervisor comes.
  t0=$SECONDS
  "$BIN" serve --wait 1 -s lonely.sock serve.ciaa > lonely.log 2>&1
  t1=$((SECONDS - t0))
  if [ $t1 -gt 10 ] || ! grep -q "no hypervisor came within 1 s" lonely.log || [ -e lonely.sock ]; then
    bad "serve --wait 1: $t1 s, $(tail -n 1 lonely.log | cut -c1-120)"
  else
    ok "serve leaves by itself when no hypervisor comes (--wait 1 took $t1 s)"
  fi
  "$BIN" serve --wait 0 -s lonely.sock serve.ciaa > lonely.log 2>&1 &
  lonely=$!
  sleep 0.5
  t0=$SECONDS
  kill -TERM $lonely
  wait $lonely
  lonely_rc=$?
  t1=$((SECONDS - t0))
  if [ $lonely_rc -ne 0 ] || [ $t1 -gt 3 ] || ! grep -q "asked to stop while waiting" lonely.log || [ -e lonely.sock ]; then
    bad "serve asked to stop while it waits: rc $lonely_rc, $t1 s, $(tail -n 1 lonely.log | cut -c1-120)"
  else
    ok "serve leaves when it is asked to stop while it waits ($t1 s)"
  fi
  # What a VM has modified (snap), as the Diff snapshot of Firecracker holds
  # the pages that are dirty. The probe names five ranges of its 12 MiB of
  # memory, one of them zeroed by the guest; what comes back is exactly those
  # ranges over zeros, and the zeroed one is recorded as zero. The same image,
  # written into memory that holds another image (serve): the ranges hold what
  # was snapshotted afterwards, and not one byte outside them is touched.
  for e in $engines; do
    rm -f snap.sock snap.ciaa snap-expected.bin snap-restored.bin serve.sock
    "$BIN" snap -e "$e" -s "$PWD/snap.sock" snap.ciaa > snap.log 2>&1 &
    snap_pid=$!
    for i in $(seq 1 50); do [ -S snap.sock ] && break; sleep 0.1; done
    "$SERVE_PROBE" "$PWD/snap.sock" snap-expected.bin snapdirty > snap-probe.out 2>&1
    probe_rc=$?
    wait $snap_pid
    snap_rc=$?
    summary=$(grep '^snap ' snap.log | head -n 1)
    "$BIN" decompress -e "$e" snap.ciaa snap-restored.bin > /dev/null 2>&1 &&
      cmp -s -n $((12 * MiB)) snap-restored.bin snap-expected.bin
    same=$?
    if [ "$probe_rc" -eq 0 ] && [ "$snap_rc" -eq 0 ] && [ $same -eq 0 ] &&
       [ "$(kv "$summary" chunks)" = 6 ] && [ "$(kv "$summary" zero_chunks)" = 1 ] &&
       [ "$(kv "$summary" raw_bytes)" = "$((2 * MiB + 64 * 1024))" ]; then
      ok "only what the VM modified, with $e: $(grep '^snap ' snap.log | cut -c12-190)"
    else
      bad "only what the VM modified with $e: probe exit $probe_rc, snap exit $snap_rc, restored differs $same: $(grep -v '^snap ' snap-probe.out snap.log | head -n 2 | tr '\n' ';')"
    fi
    "$BIN" serve -e "$e" --wait 120 --sock "$PWD/serve.sock" snap.ciaa > serve.log 2>&1 &
    serve_pid=$!
    for i in $(seq 1 50); do [ -S serve.sock ] && break; sleep 0.1; done
    "$SERVE_PROBE" "$PWD/serve.sock" snap-expected.bin dirtyfill > serve-probe.out 2>&1
    probe_rc=$?
    wait $serve_pid
    serve_rc=$?
    summary=$(grep '^serve ' serve.log | head -n 1)
    if [ "$probe_rc" -eq 0 ] && [ "$serve_rc" -eq 0 ] &&
       [ "$(kv "$summary" written_bytes)" = "$((2 * MiB + 64 * 1024))" ] &&
       [ "$(kv "$summary" software_chunks)" = 0 ]; then
      ok "what the VM modified written into memory before it starts, with $e: $(grep '^serve ' serve.log | cut -c12-200); $(tail -n 1 serve-probe.out)"
    else
      bad "what the VM modified before the VM starts with $e: probe exit $probe_rc, serve exit $serve_rc: $(grep -v '^serve ' serve-probe.out serve.log | head -n 2 | tr '\n' ';')"
    fi
  done
  # A VM that has modified nothing: the image is empty and whole.
  rm -f snap.sock snap.ciaa snap-expected.bin serve.sock
  "$BIN" snap -e zlib -s "$PWD/snap.sock" snap.ciaa > snap.log 2>&1 &
  snap_pid=$!
  for i in $(seq 1 50); do [ -S snap.sock ] && break; sleep 0.1; done
  "$SERVE_PROBE" "$PWD/snap.sock" snap-expected.bin snapdirty0 > snap-probe.out 2>&1
  probe_rc=$?
  wait $snap_pid
  snap_rc=$?
  "$BIN" serve -e zlib --wait 120 --sock "$PWD/serve.sock" snap.ciaa > serve.log 2>&1 &
  serve_pid=$!
  for i in $(seq 1 50); do [ -S serve.sock ] && break; sleep 0.1; done
  "$SERVE_PROBE" "$PWD/serve.sock" snap-expected.bin dirtyfill > serve-probe.out 2>&1
  wait $serve_pid
  serve_rc=$?
  summary=$(grep '^serve ' serve.log | head -n 1)
  if [ "$probe_rc" -eq 0 ] && [ "$snap_rc" -eq 0 ] && [ -s snap.ciaa ] && [ "$serve_rc" -eq 0 ] &&
     [ "$(kv "$(grep '^snap ' snap.log | head -n 1)" chunks)" = 0 ] && [ "$(kv "$summary" written_bytes)" = 0 ]; then
    ok "a VM that modified nothing: an empty image ($(grep '^snap ' snap.log | cut -c12-120)), nothing written before it starts"
  else
    bad "a VM that modified nothing: probe exit $probe_rc, snap exit $snap_rc, serve exit $serve_rc: $(grep -v '^snap ' snap-probe.out snap.log serve.log | head -n 2 | tr '\n' ';')"
  fi
  # snap refuses a range that is not made of whole pages.
  rm -f snap.sock snap.ciaa
  "$BIN" snap -e zlib -s "$PWD/snap.sock" snap.ciaa > snap.log 2>&1 &
  snap_pid=$!
  for i in $(seq 1 50); do [ -S snap.sock ] && break; sleep 0.1; done
  "$SERVE_PROBE" "$PWD/snap.sock" snap-expected.bin snapdirtybad > snap-probe.out 2>&1
  probe_rc=$?
  wait $snap_pid
  snap_rc=$?
  if [ "$probe_rc" -eq 0 ] && [ "$snap_rc" -ne 0 ] && [ ! -s snap.ciaa ]; then
    ok "snap answers a refusal for a range that is not made of whole pages"
  else
    bad "snap, a range not made of whole pages: probe exit $probe_rc, snap exit $snap_rc"
  fi
  # snap that is asked to stop while it waits leaves, and takes its socket.
  rm -f snap.sock snap.ciaa
  "$BIN" snap -s "$PWD/snap.sock" snap.ciaa > snap.log 2>&1 &
  snap_pid=$!
  for i in $(seq 1 50); do [ -S snap.sock ] && break; sleep 0.1; done
  t0=$SECONDS
  kill -TERM $snap_pid
  wait $snap_pid
  snap_rc=$?
  t1=$((SECONDS - t0))
  if [ $snap_rc -eq 0 ] && [ $t1 -le 3 ] && grep -q "asked to stop while waiting" snap.log && [ ! -e snap.sock ]; then
    ok "snap leaves when it is asked to stop while it waits ($t1 s)"
  else
    bad "snap asked to stop while it waits: rc $snap_rc, $t1 s, $(tail -n 1 snap.log | cut -c1-120)"
  fi
  rm -f snap.sock snap.ciaa snap-expected.bin snap-restored.bin snap.log snap-probe.out
  rm -f serve-probe serve-probe.out serve-probe.log serve.sock serve.ciaa serve.log serve-comp.log
  rm -f lonely.sock lonely.log
fi

echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
