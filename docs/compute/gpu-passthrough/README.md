---
title: "GPU Passthrough"
seoTitle: "VFIO GPU Passthrough for EC2 Instances — Spinifex Docs"
description: "Configure VFIO GPU passthrough on a Spinifex node to bind NVIDIA or AMD GPUs to guest VMs and expose GPU-enabled EC2 instance types to your workloads."
category: "Compute"
tags:
  - gpu
  - passthrough
  - vfio
  - ec2
sections:
  - overview
  - prerequisites
  - instructions
  - troubleshooting
resources:
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
  - title: "AWS EC2 Accelerated Computing Instance Types"
    url: "https://docs.aws.amazon.com/ec2/latest/instancetypes/ac.html"
---

## Overview

Spinifex supports VFIO-based GPU passthrough, binding NVIDIA and AMD GPUs directly to guest VMs via the `vfio-pci` kernel driver. Once configured, the node exposes GPU-enabled EC2 instance types and the GPU is allocated exclusively to individual instances.

At startup, Spinifex always probes for GPU hardware and surfaces the result in the node banner and in `spx top nodes` — regardless of whether passthrough is enabled. This lets operators verify hardware before activating the feature.

The passthrough state is reflected in the login banner:

<img src="../../../.github/assets/images/gpu-banner1.png" alt="GPU not yet enabled">

> **Note:** GPU passthrough is supported on x86_64 hosts only.

## Prerequisites

- IOMMU must be supported and enabled in the host BIOS/UEFI (`Intel VT-d` or `AMD-Vi`).
- An NVIDIA or AMD GPU must be physically installed.
- The Spinifex node must be running on bare metal (not inside a VM).

## Instructions

### Host Setup

Run the one-time host configuration as root. This command is idempotent — safe to re-run after a reboot.

```bash
sudo spx admin gpu setup
```

What it does:

1. Detects installed GPUs and their PCI IDs.
2. Adds the IOMMU kernel arguments (`intel_iommu=on iommu=pt` or `amd_iommu=on iommu=pt`): to `GRUB_CMDLINE_LINUX_DEFAULT` with `update-grub`, or with `grubby` to every boot entry and to `/etc/kernel/cmdline`, which kernels installed later inherit.
3. Writes the vfio udev rule (`/etc/udev/rules.d/99-spinifex-vfio.rules`).
4. Blacklists `nouveau` (NVIDIA) and `amdgpu` (AMD) so the host kernel does not claim the device.
5. Configures `vfio-pci` early binding in `/etc/modprobe.d/vfio-pci.conf`.
6. Loads the vfio modules from the initramfs: through `/etc/initramfs-tools/modules` and `update-initramfs -u`, or through `/etc/dracut.conf.d/spinifex-vfio.conf` and `dracut -f --regenerate-all`. With dracut, each rebuilt image is checked with `lsinitrd` for `vfio_pci`, its early-load line and the `modprobe.d` files, and setup stops naming whatever is missing.

The command finds its boot tools before changing anything, and stops naming them if the host has neither or both of `update-grub` and `grubby`, or of `update-initramfs` and `dracut`.

**Oracle Linux hosts** take the `grubby` and `dracut` path: Oracle Linux keeps kernel arguments in BLS boot entries and has no `GRUB_CMDLINE_LINUX_DEFAULT`.
`grubby --update-kernel=ALL` writes the IOMMU arguments to every entry and to `/etc/kernel/cmdline`, from which a kernel installed later builds its own entry, and dracut applies `spinifex-vfio.conf` to every initramfs it builds.
After installing a new `kernel-uek`, check its entry before rebooting into it:

```bash
sudo grubby --info=ALL | grep -E '^(kernel|args)'
sudo lsinitrd -k <new-kernel-version> | grep vfio
```

Whole-GPU passthrough is supported on Oracle Linux; NVIDIA MIG is not.
If any change requires a reboot, the command prints instructions and exits:

```
Setup complete — reboot required.
  sudo reboot
  Then run: sudo spx admin gpu enable
```

If no change needs a reboot, the command checks that `vfio_pci` is loaded and that each GPU is bound to it, then enables passthrough as `spx admin gpu enable` does.

### Enable Passthrough

After setup and reboot, enable GPU passthrough:

```bash
sudo spx admin gpu enable
```

The command writes the configuration, notifies the daemon and waits up to 30 seconds for the daemon to confirm the new state. On success it prints the current GPU status.

<img src="../../../.github/assets/images/gpu-enabled.png" alt="GPU enabled">

### Status and Monitoring

**Per-node status:**

```bash
spx admin gpu status
# or for a specific node in the cluster:
spx admin gpu status --node <node-name>
```

Output includes hardware detected, IOMMU state, vfio-pci binding, passthrough enabled/disabled, GPU pool allocation (`allocated/total`), and, when passthrough is enabled, every instance type that node offers, GPU types included.

**Cluster view:**

`spx top nodes` includes a `GPU (used/total)` column:

| Value | Meaning |
|-------|---------|
| `1/2` | Passthrough active — 1 of 2 GPUs allocated |
| `0/1*` | Node has a GPU but passthrough is not enabled |
| `-` | No GPU hardware detected |

```bash
spx top nodes
```

### GPU Instance Types

GPU instance types are derived from detected hardware.
The family follows the GPU model: for example `g5` for an A10G, `p4d` for an A100 40 GiB and `p5` for an H100.
To list the GPU instance types that the cluster offers, including the `p` families and the Spinifex `gpu.*` family:

```bash
aws ec2 describe-instance-types \
  --filters 'Name=instance-type,Values=g*,p*'
```

### Launching GPU Instances

Spinifex ships two pre-built GPU guest images. Import the one that matches your host hardware before launching:

```bash
spx admin images import --name ubuntu-26.04-nvidia-gpu-x86_64   # NVIDIA hosts
spx admin images import --name ubuntu-26.04-amd-gpu-x86_64      # AMD hosts
```

These images are built on Ubuntu 26.04 and serve as a base for GPU workloads. Both include Docker CE, Python 3, and common utilities (`git`, `curl`, `htop`, `tmux`, `ffmpeg`).

**NVIDIA** (`ubuntu-26.04-nvidia-gpu-x86_64`): NVIDIA server driver with DKMS pre-built against the image kernel, `nvidia-smi`, nvidia-container-toolkit wired into Docker (`--gpus all` works on first boot). CUDA toolkit and cuDNN are not included — use an NGC container or install inside the instance.

**AMD** (`ubuntu-26.04-amd-gpu-x86_64`): `linux-firmware` (amdgpu firmware blobs), ROCm 7.2 CLI tools (`rocm-smi`, `rocminfo`, `amd-smi`). Full ROCm compute libraries (`rocblas`, etc.) are not included — install inside the instance as needed.

Launch a GPU instance:

```bash
aws ec2 run-instances \
  --image-id $GPU_AMI \
  --instance-type $INSTANCE_TYPE \
  --key-name spinifex-key
```

### Multi-GPU Instances

The GPU count comes from the instance type, exactly as it does in EC2. AWS multi-GPU types pair eight GPUs with a very large host — `p4d.24xlarge` is 96 vCPU and 1152 GiB, — so an edge rig with eight cards and 256 GiB cannot admit them even though it has the GPUs. For those hosts Spinifex offers its own `gpu.*` family, which is not an EC2 family:

```bash
aws ec2 run-instances \
  --image-id $GPU_AMI \
  --instance-type gpu.8x4c \
  --key-name spinifex-key
```

`gpu.<count>x<vcpu>c` is that many GPUs at that many vCPU each, so `gpu.8x4c` is eight GPUs on 32 vCPU and 128 GiB. Counts run in three tiers — `2c`, `4c` and `8c` — all at 4 GiB of memory per vCPU. The GPU model and VRAM reported in `DescribeInstanceTypes` are whatever the node discovered, so a `gpu.8x4c` on an 8×RTX 3090 box advertises eight RTX 3090s at 24 GiB each.

A node holding more than one distinct GPU model offers single-GPU types only, and logs each withheld type by name. Two devices count as the same model when their reported name and VRAM match, which keeps a mixed-SKU H100 node fully usable.

To verify the GPU is visible from inside the instance, SSH in and run:

```bash
# NVIDIA
nvidia-smi

# AMD
rocm-smi
```

### Disable Passthrough

Passthrough cannot be disabled while GPU instances are running. Terminate all GPU instances first, then:

```bash
sudo spx admin gpu disable
```

The command signals the daemon and waits for confirmation.
The node then stops offering GPU instance types.
Disable does not undo `setup`: the files that `setup` wrote in `/etc/modprobe.d` stay, so `vfio-pci` keeps the GPU after a reboot, and no `spx` command removes them.

## Troubleshooting

### IOMMU not active after reboot

Verify IOMMU is enabled in BIOS/UEFI (`Intel VT-d` or `AMD-Vi`). Then check the boot loader picked up the parameters (on Oracle Linux, `sudo grubby --info=DEFAULT` lists them for the default entry):

```bash
cat /proc/cmdline | grep iommu
ls /sys/kernel/iommu_groups/
```

If `/sys/kernel/iommu_groups/` is empty, IOMMU is not active. Re-run `sudo spx admin gpu setup` after enabling it in firmware.

### GPU bound to native driver instead of vfio-pci

```bash
lspci -k | grep -A3 -i "vga\|3d\|display"
```

If the driver is `amdgpu` or `nvidia` rather than `vfio-pci`, the blacklist or early binding did not take effect. Re-run setup and reboot:

```bash
sudo spx admin gpu setup
sudo reboot
```

### `spx admin gpu enable` fails with "prerequisites not met"

Run `setup` first to configure the host, then retry `enable`:

```bash
sudo spx admin gpu setup
sudo spx admin gpu enable
```

### Daemon does not confirm within 30 seconds

Check the daemon log for errors:

```bash
journalctl -u spinifex-daemon -n 50
```
