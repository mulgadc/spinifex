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
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
  - title: "Air-Gapped Install"
    url: "/docs/install-airgapped"
  - title: "Setting Up Your Cluster"
    url: "/docs/setting-up-your-cluster"
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
---

# Single-Node Install

## Overview

Spinifex is an open-source infrastructure platform that brings core AWS services (EC2, S3, EBS, VPC and EKS) to bare-metal, edge and on-prem deployments. It exposes an AWS-compatible API, so standard tools such as the `aws` CLI and Terraform work against Spinifex with only a change of profile and endpoint.

This guide installs Spinifex on one server. A single node is the fastest way to start, and it suits development, edge sites and evaluation.

A single node has no redundancy: if the server stops, the services stop. For a highly available cluster that continues to operate when a server fails, use [Multi-Node Install](/docs/install-multi-node).

## Prerequisites

### Operating system

| Operating system | Architecture |
| --- | --- |
| Ubuntu 26.04 | x86_64, arm64 |
| Ubuntu 24.04 | x86_64, arm64 |
| Debian 13 | x86_64 |
| Oracle Linux 10.2 or later, on the UEK R8 kernel | x86_64 |

You need root or `sudo` access on the server.

### Hardware

| | Minimum | Recommended |
| --- | --- | --- |
| CPU | 4 cores | 8 cores or more |
| Memory | 4 GB | 16 GB or more |
| Disk | Hard disk drive | NVMe or SSD |

The minimum is enough to try Spinifex on a small board such as a Raspberry Pi 5. Each instance you launch uses CPU and memory from the server, so more resources let you run more instances.

**Bare metal is recommended.** You can also install Spinifex in a virtual machine with the recommended resources. The hypervisor must have **nested virtualization** turned on, so that the VM can use the CPU's virtualization extensions (Intel VT-x or AMD-V).

### Network

**A wired network interface is recommended.** Spinifex gives each instance on a public subnet its own IP address on your network. It gets the address from your network's DHCP server, the same way a physical computer does, or from a range of addresses that you define in the Spinifex configuration. This works only on a wired interface.

**On Wi-Fi or a cellular connection, use NAT mode.** These connections accept traffic for one device only, so Spinifex cannot give instances their own address. In NAT mode, instances connect out to the internet through the host's address, and you connect to instances from the host. Step 2 and Step 3 show the commands for NAT mode.

**The installer needs internet access** to download Spinifex and its packages. To install on a server with no internet access, use [Air-Gapped Install](/docs/install-airgapped).

## Instructions

## Step 1. Install Spinifex

Run the installer. Replace `you@company.com` with the email address of the person or team that is responsible for the security of this server:

```bash
curl -fsSL https://install.mulgadc.com | bash -s -- --admin-email you@company.com
```

The admin email is the security contact for the cluster. Mulga sends the activation code to it. After activation, it receives security advisories, critical patch notices and release notices. Use an address that a person or a team reads.

The installer downloads Spinifex and installs the packages it needs: QEMU/KVM for virtual machines, Open vSwitch and OVN for VPC networking, and the AWS CLI.

On a wired interface, the installer also moves the host's IP address to a bridge named `br-wan`, so that instances can use the same network. The address, MAC address and routes stay the same. If the installer cannot make this change safely, it changes nothing and tells you why.

## Step 2. Set up networking

On a wired interface, run:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management
```

On Wi-Fi or a cellular connection, run this command instead:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh --management --nat-uplink
```

This configures OVN, the software network that your VPCs use.

## Step 3. Initialize Spinifex

On a wired interface, run:

```bash
sudo spx admin init --node node1 --nodes 1
```

On Wi-Fi or a cellular connection, run this command instead:

```bash
sudo spx admin init --node node1 --nodes 1 --external-mode=nat
```

`--node` is the name of this server and `--nodes 1` tells Spinifex that the cluster has one server.

`spx admin init` uses the admin email that you gave the installer. To set it here, add `--email you@company.com`.

This command creates the configuration and TLS certificates, and adds the Spinifex certificate authority to the system trust store. It also writes AWS CLI credentials to the `spinifex` profile in `~/.aws/credentials`.

## Step 4. Start Spinifex

```bash
sudo systemctl start spinifex.target
```

## Step 5. Verify the install

```bash
export AWS_PROFILE=spinifex
aws ec2 describe-instance-types
```

The command shows a list of instance types. This means the Spinifex API is running and accepts your credentials.

## Conclusion

You now have Spinifex on your own hardware: a complete AWS-compatible stack with EC2, S3, EBS and VPC, controlled through the same AWS CLI, SDKs and Terraform that you use on AWS. Your own AWS cloud runs on your infrastructure, whether that is a server in your rack, an edge device or a neocloud provider.

The cluster is empty. Continue to [Setting Up Your Cluster](/docs/setting-up-your-cluster) to import a machine image, create a VPC, launch your first instance and activate the cluster in the web console.

## Troubleshooting

### Setup stops with "cannot be bridged" or "Cannot auto-create a bridge"

The server connects through Wi-Fi or a cellular connection, so it needs NAT mode. Run Step 2 again with `--nat-uplink`, then Step 3 with `--external-mode=nat`.

### AWS CLI shows a certificate error

The system does not trust the Spinifex certificate authority. `spx admin init` adds it, but you can add it again. On Debian or Ubuntu:

```bash
sudo cp /etc/spinifex/ca.pem /usr/local/share/ca-certificates/spinifex-ca.crt
sudo update-ca-certificates
```

On Oracle Linux:

```bash
sudo cp /etc/spinifex/ca.pem /etc/pki/ca-trust/source/anchors/spinifex-ca.crt
sudo update-ca-trust
```

### sudo cannot find spx

The command fails with `sudo: spx: command not found`. The installer puts `spx` in `/usr/local/bin`, and some systems do not include that directory in the path that `sudo` uses. Run the command with the full path, for example `sudo /usr/local/bin/spx admin init`, or run the installer again.

### Instances are very slow in a virtual machine

The VM does not have nested virtualization, so instances run in software emulation. To check, run this in the VM:

```bash
ls /dev/kvm
```

If it shows `No such file or directory`, turn on nested virtualization in your hypervisor and restart the VM. Then restart Spinifex with `sudo systemctl restart spinifex.target`.
