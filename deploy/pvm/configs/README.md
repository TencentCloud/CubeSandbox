# PVM Kernel Configs

This directory stores the vetted kernel `.config` files consumed by the PVM
build scripts:

- `pvm_host` is used by the DEB path in
  `deploy/pvm/build-pvm-host-kernel-pkg.sh`. The RPM path uses the PVM kernel
  tree's `dist/configs/generic-release`, which enables `CONFIG_KVM_PVM=m`.
- `pvm_guest` is used by `deploy/pvm/build-pvm-guest-vmlinux.sh` to build the
  guest `vmlinux` consumed by CubeSandbox.

The configs are kept in-tree so the DEB and guest `vmlinux` builds are
reproducible offline. They are derived from the PVM kernel tree used by these
scripts (`https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git`,
tag `6.6.117-45.16.cubesandbox`) and the upstream reference configs published by
the virt-pvm project:

- `https://raw.githubusercontent.com/virt-pvm/misc/refs/heads/main/pvm-host-6.12.33.config`
- `https://raw.githubusercontent.com/virt-pvm/misc/refs/heads/main/pvm-guest-6.12.33.config`

These builds prefer local files via `LOCAL_CONFIG_FILE` (the RPM build uses
`dist/configs/generic-release` from the kernel tree instead). If `CONFIG_URL` is
forced, the downloaded file is verified against `CONFIG_SHA256` before use.

To refresh either config, update it against the target PVM kernel branch, boot
test it on the intended host or guest environment, replace the corresponding
file here, and update the default `CONFIG_SHA256` in the matching build script.
