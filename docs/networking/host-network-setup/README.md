---
title: "Host Network Setup"
seoTitle: "OVN Host Network and WAN Bridge Setup — Spinifex Docs"
description: "Wire each Spinifex node for VPC networking: the br-wan Linux bridge, the br-ext and br-int OVS bridges, setup-ovn.sh, and the clustered OVN control plane."
category: "Networking"
tags:
  - vpc
  - networking
  - ovn
  - ovs
  - bridges
resources:
  - title: "VPC Networking"
    url: "/docs/vpc-networking"
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
---

# Host Network Setup

> How to wire the WAN bridge and the OVS bridges on each node, and how the OVN control plane runs on a cluster.

## Overview

Each node needs a Linux bridge on its WAN NIC and two OVS bridges before VPC networking can operate.
This page gives the physical wiring, the `setup-ovn.sh` options, the OVN database layout on a multi-node cluster, and the commands that verify the result.
For a node on WiFi, WWAN or a cloud VNIC, use routed `nat` mode instead: see [External Connectivity Modes](/docs/external-connectivity-modes).

## Instructions

## Bridge Setup: Physical Network Wiring

The WAN NIC must be a port of a Linux bridge named `br-wan`. The bridge owns the host address, the default route and any DHCP lease. OVS connects to the bridge through a veth pair, so the host keeps its address while `setup-ovn.sh` builds the OVS bridges.

`setup-ovn.sh` does not move the NIC that carries the default route into OVS, because that removes the host address. A dedicated WAN NIC that carries no SSH and no default route is the only exception: `--wan-bridge=br-wan --wan-iface=<nic>` adds it directly to an OVS bridge, and the NIC has no host address.

<p align="center">
  <img src="../../../.github/assets/diagrams/host-wan-bridge-wiring.svg" alt="Before and after: the host address moves from the physical NIC to the br-wan Linux bridge with the same MAC address; br-ext connects to br-wan through a veth pair" width="900">
</p>

The bridge uses the MAC address of the NIC. The DHCP server then sees the same client and gives the same address, and open SSH sessions stay up.

> **Wi-Fi and cellular uplinks cannot be bridged.** An access point drops frames from MAC addresses that did not associate with it, so a guest behind a bridged Wi-Fi NIC gets no traffic. Use routed `nat` mode instead: see [External Connectivity Modes](/docs/external-connectivity-modes).

### What the installer does

On a new install, the installer checks the uplink (the device of the route to the internet) and asks no question:

| Uplink | What the installer does |
| --- | --- |
| A bridge (`br-wan` or an OVS bridge) | Reports `WAN bridge: br-wan OK`. |
| A wired NIC, and the case is clear | Creates `br-wan`, checks it, and reverts on its own if a check fails. |
| A wired NIC, and the case is not clear | Changes nothing, and gives the reason and a link to this section. |
| Wi-Fi or cellular | Changes nothing, and points to `nat` mode. If a wired NIC has no cable, it names that NIC. |

The case is clear when one tool (NetworkManager, netplan or ifupdown) manages the NIC, the NIC has one IPv4 address and no static IPv6 address, no policy routing rule names the NIC, uses `suppress_ifgroup` or looks up a table with a route on the NIC, the NetworkManager profile of the NIC has no routing rules, no 802.1X is set on the NIC, the first default route uses the NIC, the firewall rules can be read, no firewall rule names the NIC or `br-wan` (firewalld zone rules are allowed on a NetworkManager host, where the bridge takes the NIC's zone) or matches interfaces by group, kind, type or bridge, no IPv6 SSH session is open, and the host is not a public cloud VM (EC2, GCP, Azure, OCI and similar, found by their DMI vendor names). A VM on KVM, Proxmox, VMware or Hyper-V on your own hosts gets the bridge as usual. A netplan NIC can use DHCP or static addresses; its `addresses`, `routes`, `nameservers` and gateways move to `br-wan`, and a stanza with other keys such as `routing-policy` is skipped.

The installer copies each file that it changes to `/var/lib/spinifex/hostnet-backup/<time>/`, with a `restore.sh`. It starts a 90-second revert timer, then applies the change in its own systemd unit, so a lost SSH session cannot stop the change halfway. The change is kept only when `br-wan` has the same IPv4 address, a stable IPv6 address when the NIC had one, each IPv6 prefix of the NIC (a SLAAC address can change on the bridge, because stable-privacy mode uses the interface name; the installer then prints the old and new address so that you can update DNS), every route that the NIC had, the same route to each SSH session, and internet access if the host had it before. Otherwise the installer runs `restore.sh` at once.

To leave the host network as it is:

```bash
curl -fsSL https://install.mulgadc.com -o /tmp/spx-install.sh
sudo INSTALL_SPINIFEX_BRIDGE=0 bash /tmp/spx-install.sh
```

### Create br-wan by hand

Use these steps when the installer does not create the bridge, or when you want to make the change yourself.

**1. Find the uplink NIC, its MAC address and the tool that manages it.**

```bash
ip -4 route get 1.1.1.1                       # "dev eno1": the uplink NIC
cat /sys/class/net/eno1/address               # the MAC address to keep
nmcli -g GENERAL.STATE device show eno1       # "connected": NetworkManager
ls /etc/netplan/                              # netplan
grep -n eno1 /etc/network/interfaces          # ifupdown
ls /etc/systemd/network/                      # systemd-networkd
```

Exactly one tool must manage the NIC. Ubuntu Server uses netplan. Ubuntu Desktop and NVIDIA Jetson images use NetworkManager. Debian uses ifupdown. A Spinifex ISO install uses systemd-networkd and creates `br-wan` for you.

**2. Make a revert timer before the change.** If the change cuts off your session, the timer puts back the old config after two minutes. Replace the restore command with the one for your tool, given in each section below.

```bash
sudo systemd-run --on-active=120 --unit=br-wan-revert /bin/sh -c '<restore command>'
```

When the new bridge works and you can open a new SSH session, stop the timer:

```bash
sudo systemctl stop br-wan-revert.timer
```

**3. Apply the config for your tool.** Each section gives a DHCP example. For a static address, use the static lines given after it.

#### netplan (Ubuntu Server)

Back up the current config, then replace the NIC stanza with this file. Remove `eno1` from every other file in `/etc/netplan/`, so only this file configures it.

```bash
sudo cp -a /etc/netplan /root/netplan.bak
```

`/etc/netplan/60-spinifex-br-wan.yaml`:

```yaml
network:
  version: 2
  ethernets:
    eno1:
      dhcp4: false
      dhcp6: false
  bridges:
    br-wan:
      interfaces: [eno1]
      macaddress: "aa:bb:cc:dd:ee:01"   # the MAC address of eno1
      dhcp4: true
      parameters:
        stp: false
```

For a static address, replace `dhcp4: true` with:

```yaml
      addresses: [192.168.1.14/21]
      routes:
        - to: default
          via: 192.168.1.1
      nameservers:
        addresses: [192.168.1.1]
```

If cloud-init wrote the original file (`50-cloud-init.yaml`), stop it writing the file again on the next boot:

```bash
echo 'network: {config: disabled}' | sudo tee /etc/cloud/cloud.cfg.d/99-spinifex-network.cfg
```

Apply:

```bash
sudo chmod 600 /etc/netplan/60-spinifex-br-wan.yaml
sudo netplan generate
sudo systemd-run --wait --unit=br-wan-apply netplan apply
```

Restore command for the revert timer: `cp /root/netplan.bak/* /etc/netplan/ && rm /etc/netplan/60-spinifex-br-wan.yaml; rm -f /etc/cloud/cloud.cfg.d/99-spinifex-network.cfg; ip link del br-wan; netplan apply`. It also removes the cloud-init override, so cloud-init manages the network again.

Do not use `netplan try` for this change. It cannot revert bridge parameters.

#### NetworkManager (Ubuntu Desktop, NVIDIA Jetson)

```bash
NIC=eno1
MAC=$(cat /sys/class/net/$NIC/address)
OLD=$(nmcli -g GENERAL.CONNECTION device show $NIC)

# The bridge, with the NIC's MAC address. Use ipv4.method manual for a static address.
sudo nmcli connection add type bridge ifname br-wan con-name br-wan \
  bridge.stp no bridge.mac-address "$MAC" \
  ipv4.method auto ipv6.method auto

# The NIC as a port of the bridge.
sudo nmcli connection add type ethernet ifname $NIC con-name br-wan-port-$NIC \
  master br-wan slave-type bridge

# Stop NetworkManager making its default "Wired connection" for this NIC again.
printf '[main]\nno-auto-default=%s\n' "$MAC" | sudo tee /etc/NetworkManager/conf.d/90-spinifex-br-wan.conf
sudo nmcli general reload conf
```

For a static address, use these settings in the first command in place of `ipv4.method auto`:

```bash
  ipv4.method manual ipv4.addresses 192.168.1.14/21 \
  ipv4.gateway 192.168.1.1 ipv4.dns 192.168.1.1
```

Apply. This moves the NIC from its old connection to the bridge:

```bash
sudo systemd-run --wait --unit=br-wan-apply nmcli connection up br-wan-port-$NIC
```

If the old connection is a file on disk, stop it starting at boot: `sudo nmcli connection modify "$OLD" connection.autoconnect no`. The "Wired connection 1" profile on a Jetson is not on disk, and the `no-auto-default` line above stops it coming back.

Restore command for the revert timer (put in your NIC name): `nmcli connection delete br-wan-port-eno1 br-wan; rm -f /etc/NetworkManager/conf.d/90-spinifex-br-wan.conf; nmcli general reload conf; nmcli device connect eno1`.

#### ifupdown (Debian)

Install `bridge-utils`, back up the config, and write the new config to a second file:

```bash
sudo apt-get install -y bridge-utils
sudo cp /etc/network/interfaces /root/interfaces.bak
```

In `/etc/network/interfaces.new`, replace the `eno1` stanza with:

```
auto eno1
iface eno1 inet manual

auto br-wan
iface br-wan inet dhcp
    bridge_ports eno1
    bridge_hw aa:bb:cc:dd:ee:01
    bridge_stp off
    bridge_fd 0
    bridge_maxwait 0
```

For a static address, replace `inet dhcp` with `inet static` and add:

```
    address 192.168.1.14/21
    gateway 192.168.1.1
```

Apply. ifupdown must take the NIC down with the old config, so the file changes inside the same command:

```bash
sudo systemd-run --wait --unit=br-wan-apply /bin/sh -c \
  'ifdown eno1; mv /etc/network/interfaces.new /etc/network/interfaces; ifup eno1; ifup br-wan'
```

Restore command for the revert timer: `ifdown br-wan; ifdown eno1; ip link del br-wan; cp /root/interfaces.bak /etc/network/interfaces; ifup eno1`. Take `eno1` down before the old file comes back: if ifupdown still records `eno1` as configured, `ifup eno1` does nothing and the NIC stays without an address.

#### systemd-networkd

A Spinifex ISO install writes a bridge like this at first boot. On an existing host, `MACAddress=none` keeps the MAC address of the NIC, so the DHCP lease does not change.

Back up the current config before you change it:

```bash
sudo cp -a /etc/systemd/network /root/network.bak
```

`/etc/systemd/network/20-br-wan.netdev`:

```ini
[NetDev]
Name=br-wan
Kind=bridge
# The bridge takes the MAC address of its port.
MACAddress=none

[Bridge]
STP=no
```

`/etc/systemd/network/05-eno1.network`:

```ini
[Match]
Name=eno1

[Network]
Bridge=br-wan
```

`/etc/systemd/network/20-br-wan.network`:

```ini
[Match]
Name=br-wan

[Network]
DHCP=ipv4
```

For a static address, replace `DHCP=ipv4` with `Address=192.168.1.14/21`, `Gateway=192.168.1.1` and `DNS=192.168.1.1`. Move any other `.network` file that matches `eno1` out of `/etc/systemd/network` (it is in the backup), then apply with `sudo systemd-run --wait --unit=br-wan-apply networkctl reload`.

Restore command for the revert timer: `rm -f /etc/systemd/network/05-eno1.network /etc/systemd/network/20-br-wan.network /etc/systemd/network/20-br-wan.netdev; cp -a /root/network.bak/. /etc/systemd/network/; ip link del br-wan; networkctl reload; networkctl reconfigure eno1`.

### Example: Required `br-wan` State

After the change, the bridge has the address and the NIC has none:

```
$ ip -br addr show br-wan
br-wan           UP             192.168.1.14/21 fe80::a8bb:ccff:fedd:ee01/64
$ ip -br link show master br-wan
eno1             UP             aa:bb:cc:dd:ee:01 <BROADCAST,MULTICAST,UP,LOWER_UP>
$ ip -4 route get 1.1.1.1
1.1.1.1 via 192.168.1.1 dev br-wan src 192.168.1.14 uid 0
```

Then run `setup-ovn.sh`. It finds `br-wan` from the default route, and creates `br-ext`, the veth pair and `br-int`.

## Three Bridges, Three Jobs

Every Spinifex node has three bridges in the datapath:

| Bridge   | Type         | Created By                  | Purpose                                       | Ports                        |
| -------- | ------------ | --------------------------- | --------------------------------------------- | ---------------------------- |
| `br-wan` | Linux bridge | The installer, or the host network config | Host WAN uplink — owns host IP and default route | Physical WAN NIC, veth peer  |
| `br-ext` | OVS bridge   | `setup-ovn.sh`              | OVN external uplink (`localnet`)              | veth peer to `br-wan`        |
| `br-int` | OVS bridge   | `setup-ovn.sh`              | VM overlay traffic (Geneve tunnels)           | VM TAP devices, tunnel ports |

`br-wan` comes from the installer or from your distro's network configuration (netplan, NetworkManager, ifupdown, systemd-networkd). `br-int` and `br-ext` are always created by `setup-ovn.sh`. `setup-ovn.sh` accepts a Linux bridge of any name, but vpcd expects the name `br-wan`. On a veth uplink, vpcd does not start if the master of `veth-wan-br` is not `br-wan`.

The link between `br-ext` and the VM datapath is logical, not physical: OVN's `localnet` port type maps the logical external switch to `br-ext` via `ovn-bridge-mappings`. Frames egressing a VM travel TAP → `br-int` → OVN pipeline → `br-ext` → veth → `br-wan` → physical NIC → wire.

<p align="center">
  <img src="../../../.github/assets/diagrams/vpc-datapath-localnet.svg" alt="Data path — VM TAP through br-int, OVN pipeline, br-ext, veth pair, br-wan, physical NIC" width="900">
</p>

## Running setup-ovn.sh

```bash
# Auto-detect the WAN bridge (recommended)
sudo setup-ovn.sh

# Explicitly specify the WAN bridge name
sudo setup-ovn.sh --wan-bridge=br-wan
```

In environments where the WAN IP comes from a router's DHCP server (homelab, small office), add `--dhcp` to obtain a gateway IP from the router automatically:

```bash
sudo setup-ovn.sh --dhcp
```

This requests an IP from the **router's DHCP** (e.g., 192.168.1.1 serving addresses on the LAN). This is not Spinifex's internal OVN DHCP that assigns private IPs to VMs — it's your network's existing DHCP server.

| Flags                          | Result                                                                |
| ------------------------------ | --------------------------------------------------------------------- |
| (no flags)                     | Auto-detect WAN bridge from default route, create `br-int` + `br-ext` |
| `--wan-bridge=<name>`          | Use the specified Linux bridge as the WAN uplink                      |
| `--wan-iface=<name>`           | With `--wan-bridge`, add a dedicated WAN NIC directly to an OVS bridge |
| `--nat-uplink`                 | Routed `nat` mode: bridge no WAN NIC, create the `spx-nat-host` transit veth and host masquerade rules |
| `--dhcp`                       | Obtain the OVN gateway IP from the router's DHCP (ignored with `--nat-uplink`) |

If no Linux bridge owns the default route, `setup-ovn.sh` exits with guidance rather than silently breaking host connectivity.

## OVN Control Plane on Multi-Node Clusters

How OVN is deployed depends on the size of the cluster, and this is the main reason three servers is the recommended minimum for a multi-server deployment.

| Cluster size | OVN databases | Tolerates |
|---|---|---|
| 1–2 servers | standalone, on the first node | nothing — that node is a single point of failure for the control plane |
| 3 or more | clustered (RAFT) across the first three nodes | loss of any one database node |

Servers beyond the third run the full set of Spinifex services, but do not join the OVN database cluster — they connect to it as clients. The quorum stays at three however large the cluster gets, which is what keeps control-plane write latency stable.

### What a control-plane outage actually costs

Less than it sounds. `ovn-controller` has already programmed the forwarding rules into each host, so **running instances keep full networking** — east-west, north-south, NAT and security groups all continue to work with the databases down.

What stops is *change*. Creating a VPC, launching an instance, and updating a security group all need the control plane, because each has to write new logical topology before anything can program it.

So a standalone OVN deployment is a reasonable choice for a lab or a single-server install. It is a poor one for production, where the inability to launch an instance during an outage is usually as bad as the instances being down.

### Clustering the databases

The three database nodes are set up with `--db-cluster-local-addr`, and nodes 2 and 3 additionally point at node 1 with `--db-cluster-remote-addr`. Compute nodes take `--ovn-remote` listing all three, so they survive any one of them failing. See [Multi-Node Install](/docs/install-multi-node) for the exact commands in sequence.

A clustered database can only be created from scratch — the `ovn-central` package starts a standalone one on install, so the cluster setup passes `--recreate-db` to replace it. Confirm the result with:

```bash
sudo ovn-appctl -t /var/run/ovn/ovnnb_db.ctl cluster/status OVN_Northbound
```

Three servers should be listed with exactly one leader. A report of a standalone database means the cluster flags did not take.

## Per-Node Configuration

Different nodes in a cluster can have different WAN NICs under the `br-wan` bridge:

```toml
[nodes.node1.vpcd]
external_interface = "br-wan"      # br-wan enslaving eno1

[nodes.node2.vpcd]
external_interface = "br-wan"      # br-wan enslaving eth1

[nodes.node3.vpcd]
external_interface = "br-wan"      # br-wan enslaving bond0
```

`external_interface` is the **Linux bridge** that owns the WAN uplink on this node — not the physical NIC. The physical NIC lives underneath the bridge. `spx admin init` writes the interface that owns the default route. OVN only requires `ovn-bridge-mappings` to point at `br-ext`. The bridge name must be `br-wan` on every node, because vpcd checks the veth pair against that name.

## Bridge Verification

```bash
# OVS bridges created by setup-ovn.sh
sudo ovs-vsctl br-exists br-int && echo "br-int OK" || echo "br-int MISSING"
sudo ovs-vsctl br-exists br-ext && echo "br-ext OK" || echo "br-ext MISSING"

# Linux WAN bridge owns the host IP and default route
ip -br addr show br-wan
ip route show default
# Default route's dev should be br-wan (or your WAN bridge name)

# br-ext should have one veth port linking it to br-wan
sudo ovs-vsctl list-ports br-ext
# Expect: a veth name (e.g. "veth-wan-ovs")

# Confirm the matching peer is enslaved to the Linux WAN bridge
sudo bridge link show | grep br-wan

# Bridge mappings must point at br-ext
sudo ovs-vsctl get Open_vSwitch . external-ids:ovn-bridge-mappings
# Output: "external:br-ext"

# Physical NIC is enslaved to br-wan (master should be br-wan)
ip -d link show wan
```

## Network Flow Diagram

<p align="center">
  <img src="../../../.github/assets/diagrams/vpc-host-flow.svg" alt="Bare-metal host — br-int overlay, br-ext OVS uplink, br-wan Linux bridge, physical NIC, OVN NAT pipeline" width="280">
</p>

## Troubleshooting

- [WAN NIC not enslaved to a bridge](/docs/vpc-troubleshooting#wan-nic-not-enslaved-to-a-bridge): `setup-ovn.sh` stops because the default route is on a physical NIC.
- [Public IP not reachable from WAN](/docs/vpc-troubleshooting#public-ip-not-reachable-from-wan): verify the OVS wiring and the bridge mappings.
- [OVN DB RAFT cluster](/docs/ovn-reference#ovn-db-raft-cluster-nbsb-replication): check the database cluster when the control plane stops.
