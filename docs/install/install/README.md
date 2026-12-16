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
  - title: "Predastore (S3 API)"
    url: "https://github.com/mulgadc/predastore"
  - title: "Viperblock"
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

| Operating system | Architecture |
|---|---|
| Ubuntu 26.04 | x86_64, arm64 |
| Ubuntu 24.04 | x86_64, arm64 |
| Debian 13 | x86_64 |
| Oracle Linux 10.2, on UEK R8 | x86_64. Prepare the host with [Oracle Linux Hosts](/docs/install-oracle-linux) first. |

**What Gets Installed:**

- Spinifex daemon and CLI
- QEMU/KVM for virtual machine management
- OVN/Open vSwitch for VPC networking
- [Predastore](https://github.com/mulgadc/predastore) (S3-compatible object storage)
- [Viperblock](https://github.com/mulgadc/viperblock) (EBS-compatible block storage)
- AWS CLI v2

## Prerequisites

> [!NOTE]
> **The installer sets up the WAN bridge.**
>
> Guests on a public subnet reach the network through a Linux bridge named `br-wan` on the host's wired uplink. On a new install, the installer moves the uplink's address to `br-wan`, with the same MAC address and routes, and checks the result. If a check fails, it puts back the old network config on its own. If it cannot make the change safely, it changes nothing and tells you why.
>
> To leave the host network as it is, set `INSTALL_SPINIFEX_BRIDGE=0`. See [Host Network Setup → Bridge Setup](/docs/host-network-setup#bridge-setup-physical-network-wiring) for what the installer does and how to make the bridge by hand.

### Disk

Use an SSD, or best an NVMe drive. An HDD works, but writes are slower.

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

`setup-ovn.sh` finds `br-wan` from the default route:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management
```

If the installer did not create `br-wan`, it printed the reason. Create the bridge by hand ([Bridge Setup](/docs/host-network-setup#bridge-setup-physical-network-wiring)), or, for a dedicated WAN NIC that does not carry your SSH session:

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

### NVIDIA Jetson

The NVIDIA L4T kernel on a Jetson is built without the `openvswitch`, `geneve` and `vhost_net` modules, which the VPC datapath needs. The installer checks the running kernel before it installs anything, and stops with this message on an L4T kernel. Boot a kernel built from the NVIDIA L4T source with these modules turned on, then run the installer again. Spinifex does not publish such a kernel yet.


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
