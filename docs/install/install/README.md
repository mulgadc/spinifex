---
title: "Single-Node Install"
seoTitle: "Install Spinifex on a Single Server — Spinifex Docs"
description: "Install Spinifex on one Debian, Ubuntu or Oracle Linux server with the binary installer and run an AWS-compatible EC2, S3 and VPC stack on your hardware."
category: "Install"
tags:
  - install
  - single node
  - quickstart
resources:
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
  - title: "Predastore (S3)"
    url: "https://github.com/mulgadc/predastore"
  - title: "Viperblock (EBS)"
    url: "https://github.com/mulgadc/viperblock"
---

# Installing Spinifex

> Install Spinifex on a single server using the binary installer.

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Instructions](#instructions)
- [Troubleshooting](#troubleshooting)

---

## Overview

Spinifex is an open-source infrastructure platform that brings core AWS services to bare-metal, edge, and on-prem environments.

This guide installs Spinifex on a single server using the binary installer. For multi-server clusters, see [Multi-Node Install](/docs/install-multi-node). To build from source, see [Source Install](/docs/install-source).

**Supported Operating Systems:**

- Ubuntu 26.04
- Debian 13
- Oracle Linux 10.2, on UEK R8, x86_64 only. Prepare the host with [Oracle Linux Hosts](/docs/install-oracle-linux) first.

**What Gets Installed:**

- Spinifex daemon and CLI
- QEMU/KVM for virtual machine management
- OVN/Open vSwitch for VPC networking
- Predastore (S3-compatible object storage)
- Viperblock (EBS-compatible block storage)
- AWS CLI v2

## Prerequisites

> [!IMPORTANT]
> **Prerequisite — WAN bridge required.**
>
> Before running the installer, the host's WAN interface **must** already be enslaved to a Linux bridge named `br-wan`. The host IP, default route, and DHCP must all live on the bridge — not on the bare NIC.
>
> The bootstrap installer does **not** create this bridge for you yet. Running it on a host whose default route is still on a bare NIC will leave the install in a non-working state. Auto-provisioning of `br-wan` will land in a future release.
>
> **Verify before continuing:**
>
> - `ip -br link show br-wan` — bridge exists and is `UP`
> - `ip route` — default route's `dev` is `br-wan`
>
> **Setup references:** [VPC Networking → Bridge Setup](/docs/vpc-networking#bridge-setup-physical-network-wiring) for the topology.

> [!IMPORTANT]
> **Prerequisite — a supported host kernel.**
>
> The host kernel must carry upstream commit `6785011f8b16` (SEC-021): on a vhost tap, the checksum and segmentation metadata a guest supplies is guest-controlled input to the host IP stack, and that commit closes the bug that turns it into host memory disclosure. `spx admin init`, `spx admin join` and `spx admin preflight` verify the running kernel and refuse one they cannot verify.
>
> A kernel release alone cannot prove a backport — distros ship fixes under older version numbers — so the check verifies either the kernel's own release against the upstream fix floors, or the running kernel's **package version** against the floors recorded from each distro's security advisory. The floors are data in the check; updating one is a reviewed change.
>
> **Supported kernels (package-version floors):**
>
> Every floor below is the first fixed package version the distro's own security advisory publishes for that kernel family (Ubuntu: [CVE-2026-99999](https://ubuntu.com/security/CVE-2026-99999); Oracle Linux: [ELSA-2026-500572](https://linux.oracle.com/errata/ELSA-2026-500572.html)). A kernel family the advisory does not fix has no floor and is refused — notably Ubuntu's `linux-nvidia-6.17` on 24.04, which the tracker records as end of life with no fix.
>
> | Distro | Release | Kernel series | First fixed package | Upstream floor |
> |---|---|---|---|---|
> | Ubuntu | 26.10 | 7.3 | `linux-image` ≥ 7.3.0-10.10 | — |
> | Ubuntu | 26.04 | 7.0 | `linux-image` ≥ 7.0.0-43.43 | — |
> | Ubuntu | 24.04 | 6.8 | `linux-image` ≥ 6.8.0-149.149 | — |
> | Ubuntu | 24.04 (NVIDIA) | 6.8 | `linux-image` ≥ 6.8.0-1067.70 | — |
> | Ubuntu | 24.04 (HWE) | 7.0 | `linux-image` ≥ 7.0.0-43.43~24.04.1 | — |
> | Ubuntu | 22.04 | 5.15 | `linux-image` ≥ 5.15.0-203.213 | 5.15.223 |
> | Ubuntu | 22.04 (HWE) | 6.8 | `linux-image` ≥ 6.8.0-149.149~22.04.1 | — |
> | Debian | 13 | 6.12 | package ≥ 6.12.113-1 | 6.12.113 |
> | Oracle Linux | 10 (UEK R8) | 6.12 | `kernel-uek` ≥ 6.12.0-208.112.5 | 6.12.113 |
>
> "Upstream floor" is the upstream stable release that first carried the fix (the verified floors are 5.10.272, 5.15.223, 6.1.190, 6.6.159, 6.12.113, 6.18.57, 7.2.11, mainline ≥ 7.3, corroborated by the Debian tracker's 7.3-rc7 note). Release-only verification applies on a distro **no floor table covers** — an identified but unfloored distro, or a kernel whose release string is honest about an rc build. Ubuntu, Oracle Linux and Debian require package evidence even for a self-built kernel, because a distro build's release string hides its rc ancestry; a self-built kernel on those distros needs `--allow-unverified-kernel` to record the operator's decision. Debian floors are read from the package version's upstream part. On an unrecognized distro or an unverifiable kernel, the check fails with what it needs; `--allow-unverified-kernel` records an operator's explicit decision to proceed unsupported, and the daemon logs the unverified state at every startup.

## Instructions

## Step 1. Install Spinifex

```bash
curl -fsSL https://install.mulgadc.com | bash
```

The installer downloads the Spinifex binary and bootstraps all dependencies (QEMU, OVN/OVS, AWS CLI).

This installs the latest release. To try the newest development build instead, set the channel — it carries unreleased work and has not been through release testing, so use it to evaluate a fix or a new feature rather than for anything you depend on.

```bash
curl -fsSL https://install.mulgadc.com -o /tmp/spx-install.sh
sudo INSTALL_SPINIFEX_CHANNEL=dev bash /tmp/spx-install.sh
```

## Step 2. Setup OVN Networking

If your WAN interface is already a bridge (e.g. `br-wan`), setup-ovn.sh auto-detects it:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management
```

If your WAN is a physical NIC:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management --wan-bridge=br-wan --wan-iface=eth1
```

**Separating VPC tunnel traffic from WAN:** If you want Geneve tunnel traffic (inter-VM east-west for VPC traffic) to use a dedicated interface instead of the WAN IP, add `--encap-ip=<IP>` to specify the tunnel endpoint address:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management --encap-ip=10.0.0.1
```

This is recommended for production and required in multi-node deployments. See [Multi-Node Install](/docs/install-multi-node) for details.

## Step 3. Initialize

```bash
sudo spx admin init --node node1 --nodes 1
```

This auto-detects your network topology, generates configuration and TLS certificates, installs the CA into the system trust store, and configures AWS CLI credentials (saved in `~/.aws/credentials`)

## Step 4. Start Services

```bash
sudo systemctl start spinifex.target
```

## Step 5. Verify

```bash
export AWS_PROFILE=spinifex
aws ec2 describe-instance-types
```

If this returns a list of available instance types, your installation is working.

**Congratulations! Spinifex is installed.**

## Step 6. Set Up Your Cluster

Spinifex is running, but it holds nothing yet — no machine images, no networks, no instances.

Continue to [Setting Up Your Cluster](/docs/setting-up-your-cluster) to import an AMI, create an SSH key pair, create a VPC with a public subnet, and launch your first instance.

## Troubleshooting

### spx Command Not Found

The installer puts `spx` in `/usr/local/bin`.
Where `sudo`'s `secure_path` leaves that directory out, as on Oracle Linux, the installer also links `/usr/bin/spx` to it, so `sudo spx` works; changing `PATH` in your shell does not reach commands run with `sudo`.
Check both:

```bash
ls -l /usr/local/bin/spx /usr/bin/spx
sudo sh -c 'command -v spx'
```

If `sudo` still finds no `spx`, run the installer again, or call `sudo /usr/local/bin/spx` meanwhile.

### CA Certificate Not Trusted

`sudo spx admin init` installs the CA automatically. If you need to re-install it manually on Debian or Ubuntu:

```bash
sudo cp /etc/spinifex/ca.pem /usr/local/share/ca-certificates/spinifex-ca.crt
sudo update-ca-certificates
```

On Oracle Linux:

```bash
sudo cp /etc/spinifex/ca.pem /etc/pki/ca-trust/source/anchors/spinifex-ca.crt
sudo update-ca-trust
```

### OVN Services Not Starting

```bash
sudo systemctl is-active ovn-controller
journalctl -u ovn-controller --no-pager -n 20
```
