# PVM Kernel Configs

This directory stores the vetted kernel `.config` files consumed by the PVM
build scripts:

- `pvm_host` is used by the DEB path in
  `deploy/pvm/build-pvm-host-kernel-pkg.sh`. The RPM path uses the PVM kernel
  tree's `dist/configs/generic-release`, which enables `CONFIG_KVM_PVM=m`.
- `pvm_guest` is the x86_64 guest config used by
  `deploy/pvm/build-pvm-guest-vmlinux.sh`.
- `pvm_guest_arm64.fragment` is merged over `ARCH=arm64 virtconfig` to build
  the ARM PVM L2 `Image`. It intentionally selects VA39, disables guest KVM,
  and enables the complete virtio-pmem/ZONE_DEVICE/FS_DAX chain required by
  CubeShim's `ro,dax` mounts.

The configs are kept in-tree so the DEB and guest kernel builds are
reproducible offline. The guest config is derived from the PVM kernel tree used
by `build-pvm-guest-vmlinux.sh`
(`https://cnb.cool/CubeSandbox/OpenCloudOS-Kernel.git`, branch
`6.6.117-45.20.2.cubesandbox`) and the upstream reference configs published by
the virt-pvm project:

- `https://raw.githubusercontent.com/virt-pvm/misc/refs/heads/main/pvm-host-6.12.33.config`
- `https://raw.githubusercontent.com/virt-pvm/misc/refs/heads/main/pvm-guest-6.12.33.config`

These builds prefer local files via `LOCAL_CONFIG_FILE` (the RPM build uses
`dist/configs/generic-release` from the kernel tree instead). For the two full
x86_64 configs (`pvm_host` and `pvm_guest`), if `CONFIG_URL` is forced, the
downloaded file is verified against `CONFIG_SHA256` before use. The ARM64 build
always merges the local `pvm_guest_arm64.fragment` (overridable via
`LOCAL_CONFIG_FILE`) onto `ARCH=arm64 virtconfig` and does not use `CONFIG_URL`
or `CONFIG_SHA256`.

To refresh any config, update it against the target PVM kernel branch, boot
test it on the intended host or guest environment, replace the corresponding
file here, and (for `pvm_host` / `pvm_guest` when refreshing the remote URL)
update the default `CONFIG_SHA256` in the matching build script.
