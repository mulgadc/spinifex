---
title: "Multi-Node Install"
seoTitle: "Multi-Node Spinifex Cluster Install — Spinifex Docs"
description: "Deploy Spinifex across three or more servers to form an availability zone with clustered OVN, replicated object storage, and automatic cluster formation."
category: "Install"
tags:
  - install
  - multi node
  - cluster
  - iso
  - bare-metal
resources:
  - title: "Multi-Node Architecture"
    url: "/docs/multi-node-architecture"
  - title: "Single-Node Install"
    url: "/docs/install"
  - title: "Bootable USB Install"
    url: "/docs/install-usb"
  - title: "Setting Up Your Cluster"
    url: "/docs/setting-up-your-cluster"
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
---

# Multi-Node Install

## Overview

Spinifex is an open-source infrastructure platform that brings core AWS services (EC2, S3, EBS, VPC and EKS) to bare-metal, edge and on-prem deployments. It exposes an AWS-compatible API, so standard tools such as the `aws` CLI and Terraform work against Spinifex with only a change of profile and endpoint.

This guide joins three or more servers into one cluster: a highly available and redundant availability zone. VPC networking, object storage, block storage and the cluster's own state are copied across the servers, so the cluster continues to operate when one server fails.

For one server, use [Single-Node Install](/docs/install). To learn how the cluster spreads its services and data, read [Multi-Node Architecture](/docs/multi-node-architecture).

## Prerequisites

### Servers

- **Three or more servers.** Three is the minimum for high availability. Spinifex does not support a cluster of two servers.
- **The same operating system on every server:** Ubuntu 26.04, Debian 13, or Oracle Linux 10.2 or later on the UEK R8 kernel. Do not mix operating systems in one cluster.
- Root or `sudo` access on each server.

This guide uses three servers. If you have more, each step tells you what to do on server 4 and up.

### Hardware

For each server:

| | Minimum | Recommended |
| --- | --- | --- |
| CPU | 16 cores | 32 cores or more |
| Memory | 32 GB | 128 GB |
| Disk | SSD | NVMe |

### Network

**Two network interfaces are recommended:** one for WAN traffic, and one for LAN and VPC traffic between the servers. This keeps storage and instance traffic between servers apart from traffic to and from the cluster. One interface is supported.

| Interface | Minimum | Recommended |
| --- | --- | --- |
| WAN | 1 GbE | 10 GbE |
| LAN and VPC | 10 GbE | 25 GbE or faster |

Spinifex supports 25, 100, 200 GbE and faster interfaces. A faster LAN and VPC interface gives faster storage and faster traffic between instances on different servers.

Each server needs a fixed IP address that the other servers can reach. If a firewall is between the servers, open the ports in [Multi-Node Architecture](/docs/multi-node-architecture#ports-between-servers).

The installer needs internet access on each server. For a site with no internet access, use [Air-Gapped Install](/docs/install-airgapped).

### Region and availability zone

Choose a region and availability zone name for the cluster, for example `us-east-1` and `us-east-1a`. You set them in Step 2, and the AWS CLI and console show them.

## Instructions

> [!NOTE]
> **Installed from the ISO?** The ISO installs the operating system and Spinifex, and each server starts as its own single-node cluster. Skip Step 1. Before Step 2, run these commands on every server to stop Spinifex and turn off its firewall while the cluster forms:
>
> ```bash
> sudo systemctl stop spinifex.target
> sudo /usr/local/lib/spinifex/spinifex-firewall-apply disable
> ```
>
> After Step 6, run `sudo systemctl restart spinifex-daemon` on every server to turn the firewall on again.

## Step 1. Install Spinifex on each server

Run the installer on every server. Replace `you@company.com` with the email address of the person or team that is responsible for the security of the cluster, and use the same address on every server:

```bash
curl -fsSL https://install.mulgadc.com | bash -s -- --admin-email you@company.com
```

The admin email is the security contact for the cluster. Mulga sends the activation code to it. After activation, it receives security advisories, critical patch notices and release notices. Use an address that a person or a team reads. Spinifex uses the address from server 1 when you form the cluster in Step 4.

Install all the servers before you continue. Step 4 needs every server to be ready at the same time.

## Step 2. Set the cluster variables

On every server, set the IP address of each server, and the region and availability zone. Use the same values on every server:

```bash
export SPINIFEX_NODE1=192.168.1.10
export SPINIFEX_NODE2=192.168.1.11
export SPINIFEX_NODE3=192.168.1.12
export AWS_REGION=us-east-1
export AWS_AZ=us-east-1a
```

For server 4 and up, also add `SPINIFEX_NODE4`, `SPINIFEX_NODE5` and so on, on every server.

These variables last only for this shell session. Run Step 3 and Step 4 in the same session.

## Step 3. Set up networking

Servers 1, 2 and 3 hold the VPC network database. Set up server 1 first.

On server 1:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh \
  --management \
  --db-cluster-local-addr=$SPINIFEX_NODE1 \
  --recreate-db \
  --encap-ip=$SPINIFEX_NODE1
```

When server 1 is done, run this on server 2:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh \
  --management \
  --db-cluster-local-addr=$SPINIFEX_NODE2 \
  --db-cluster-remote-addr=$SPINIFEX_NODE1 \
  --recreate-db \
  --encap-ip=$SPINIFEX_NODE2
```

And on server 3:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh \
  --management \
  --db-cluster-local-addr=$SPINIFEX_NODE3 \
  --db-cluster-remote-addr=$SPINIFEX_NODE1 \
  --recreate-db \
  --encap-ip=$SPINIFEX_NODE3
```

On server 4 and up, run this command, with the server's own variable in `--encap-ip`:

```bash
sudo /usr/local/share/spinifex/setup-ovn.sh \
  --ovn-remote=tcp:$SPINIFEX_NODE1:6642,tcp:$SPINIFEX_NODE2:6642,tcp:$SPINIFEX_NODE3:6642 \
  --encap-ip=$SPINIFEX_NODE4
```

To check the network database, run this on server 1:

```bash
sudo ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound
```

The output lists three servers, and one of them is the leader.

## Step 4. Form the cluster

Server 1 starts the cluster and waits for the other servers. While it waits, you run the join command on each of the other servers.

> [!WARNING]
> Run these commands only on new servers. On a server that already holds data, `--force` replaces its encryption key, and its existing volumes cannot be recovered.

On server 1:

```bash
sudo spx admin init --force \
  --node node1 --nodes 3 \
  --bind $SPINIFEX_NODE1 --cluster-bind $SPINIFEX_NODE1 \
  --port 4432 --region $AWS_REGION --az $AWS_AZ
```

Set `--nodes` to the total number of servers in the cluster.

The output shows a join token:

```
📡 Formation server started on 192.168.1.10:4432
   Waiting for 2 more node(s) to join...
   Token expires in 30m0s

   Other nodes should run:
   sudo spx admin join --host 192.168.1.10:4432 --token spx_join_a8Bf3x9Kz2mN --node <name> --bind <ip>
```

Copy the token. Use it in the commands below, not the command in the output.

On server 2, put the token in `<token>`:

```bash
sudo spx admin join --force \
  --node node2 --bind $SPINIFEX_NODE2 --cluster-bind $SPINIFEX_NODE2 \
  --host $SPINIFEX_NODE1:4432 --token <token> \
  --region $AWS_REGION --az $AWS_AZ
```

On server 3:

```bash
sudo spx admin join --force \
  --node node3 --bind $SPINIFEX_NODE3 --cluster-bind $SPINIFEX_NODE3 \
  --host $SPINIFEX_NODE1:4432 --token <token> \
  --region $AWS_REGION --az $AWS_AZ
```

On server 4 and up, run the same command with the server's own name in `--node` (`node4`) and its own variable in `--bind` and `--cluster-bind`.

When the last server joins, the command on server 1 finishes.

## Step 5. Start Spinifex

On every server:

```bash
sudo systemctl start spinifex.target
```

## Step 6. Verify the cluster

On any server:

```bash
spx get nodes
```

```
NAME  | STATUS | ROLES         | IP           | REGION    | AZ         | UPTIME | VMs | SERVICES
node1 | Ready  | nats:follower | 192.168.1.10 | us-east-1 | us-east-1a | 2m     | 0   | nats,predastore,viperblock,daemon,awsgw,vpcd,ui
node2 | Ready  | nats:follower | 192.168.1.11 | us-east-1 | us-east-1a | 2m     | 0   | nats,predastore,viperblock,daemon,awsgw,vpcd,ui
node3 | Ready  | nats:leader   | 192.168.1.12 | us-east-1 | us-east-1a | 2m     | 0   | nats,predastore,viperblock,daemon,awsgw,vpcd,ui
```

Every server is in the list, with the status `Ready` and the same services.

Then check the AWS API:

```bash
export AWS_PROFILE=spinifex
aws ec2 describe-instance-types
```

The command shows a list of instance types.

## Conclusion

You now have a highly available Spinifex cluster: your own AWS-compatible cloud with EC2, S3, EBS and VPC, spread across your servers. It continues to operate when a server fails, and you control it with the same AWS CLI, SDKs and Terraform that you use on AWS.

The cluster is empty. Continue to [Setting Up Your Cluster](/docs/setting-up-your-cluster) to import a machine image, create a VPC, launch your first instance and activate the cluster in the web console.

## Troubleshooting

### A server does not join

The join works only while `spx admin init` on server 1 waits, and the token expires after 30 minutes. If init stopped, run the Step 4 commands again: init on server 1 first, then the join on the other servers.

To check that a server can reach server 1, run this on it:

```bash
curl -sk https://$SPINIFEX_NODE1:4432/formation/health
```

If the connection is refused, init is not running on server 1. If the command hangs, a firewall blocks the connection. See the next entry.

### A firewall blocks traffic between the servers

If a network firewall or a switch filter is between the servers, open the ports in [Ports between servers](/docs/multi-node-architecture#ports-between-servers).

On servers installed from the ISO, the Spinifex firewall is on until you turn it off. Run `sudo /usr/local/lib/spinifex/spinifex-firewall-apply disable` on every server, then try again.

### The network database does not show three servers

`cluster/status` in Step 3 shows one server, or a standalone database. Run Step 3 again on all three servers, server 1 first, and wait for each command to finish.

### Instances on different servers cannot connect to each other

Traffic between instances on different servers uses UDP port 6081. Make sure it is open between all the servers. To check that the tunnels exist, run this on a server:

```bash
sudo ovs-vsctl show | grep -i geneve
```

The output has one `geneve` line for each of the other servers.

### AWS CLI shows a certificate error

The system does not trust the cluster's certificate authority. On a server or on any computer that runs `aws` against the cluster, add it:

```bash
sudo cp /etc/spinifex/ca.pem /usr/local/share/ca-certificates/spinifex-ca.crt
sudo update-ca-certificates
```

On Oracle Linux, copy the file to `/etc/pki/ca-trust/source/anchors/` and run `sudo update-ca-trust`.
