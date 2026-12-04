#!/usr/bin/env bash
set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export fixture
export REAL_AWK
REAL_AWK=$(command -v awk)
mkdir -p "$fixture/bin"

cat > "$fixture/bin/awk" <<'EOF'
#!/usr/bin/env bash
exec "$REAL_AWK" "$1" "$fixture/mountinfo"
EOF
cat > "$fixture/bin/stat" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$PROBE_ERROR" >&2
exit 1
EOF
cat > "$fixture/bin/fusermount" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "fusermount $1"
exit 1
EOF
cat > "$fixture/bin/umount" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "umount $1"
EOF
chmod +x "$fixture/bin/"*
export PATH="$fixture/bin:$PATH"
export PROBE_ERROR='Transport endpoint is not connected'

for plugin in "$root/cos/binary/cube-volume-cos.sh" "$root/juicefs/cube-volume-juicefs.sh"; do
    (
        source /dev/stdin < <(sed '/^OP=""/,$d' "$plugin")
        mnt="$fixture/path with \\slash"
        target="$fixture/path\040with\040\134slash"
        printf '10 20 0:42 / %s rw - fuse none rw\n20 19 0:41 / %s rw - tmpfs none rw\n' "$target" "$target" > "$fixture/mountinfo"
        [[ $(mount_state "$mnt") == stale ]]
        [[ $(mount_state "$mnt/child") == unmounted ]]
        if PROBE_ERROR='Input/output error' mount_state "$mnt" 2> "$fixture/stderr"; then exit 1; fi
        grep -Fq 'Input/output error' "$fixture/stderr"

        output=$(detach_stale_mount "$mnt" 2> "$fixture/stderr")
        [[ -z "$output" ]]
        grep -Fxq 'fusermount -uz' "$fixture/stderr"
        grep -Fxq 'umount -l' "$fixture/stderr"

        printf '10 20 0:42 / %s rw - tmpfs none rw\n20 19 0:41 / %s rw - fuse.cosfs none rw\n' "$target" "$target" > "$fixture/mountinfo"
        if mount_state "$mnt" 2> "$fixture/stderr"; then exit 1; fi
        rm "$fixture/mountinfo"
        if [[ "$plugin" == */cube-volume-cos.sh ]]; then
            if cosfs_unmount_volume "$mnt" 2> "$fixture/stderr"; then exit 1; fi
        else
            if ADMIN_MOUNT="$mnt" LOCK_DIR="$fixture/locks" LOG_DIR="$fixture/logs" \
                ensure_admin_mount 2> "$fixture/stderr"; then exit 1; fi
        fi
        grep -Fq 'could not determine top mount' "$fixture/stderr"
        if grep -Eq 'fusermount|umount|mounting file system root' "$fixture/stderr"; then exit 1; fi
    )
done
