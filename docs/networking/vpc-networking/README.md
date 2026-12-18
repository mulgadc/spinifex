---
title: "VPC Networking"
seoTitle: "AWS-Compatible VPC Networking with OVN — Spinifex Docs"
description: "How Spinifex implements AWS-compatible VPC networking on bare metal with OVN: public and private subnets, security groups, route tables, and Elastic IPs."
category: "Networking"
tags:
  - vpc
  - networking
  - ovn
  - public-subnet
  - elastic-ip
  - vpc-endpoints
---

# VPC Networking

> How Spinifex implements AWS-compatible VPC networking with public and private subnets, security groups, and Elastic IPs using OVN.

## Overview

Spinifex provides AWS-compatible VPC networking on bare-metal. Every EC2 instance runs inside an isolated virtual network backed by OVN (Open Virtual Network). Instances can operate in two modes: **private** (overlay-only, no WAN access) or **public** (routable from the WAN with a unique public IP).

This page gives the concepts, the subnet types, Elastic IPs and a quick start.
The other VPC networking pages give the details:

| Page | Use it to |
| --- | --- |
| [External Connectivity Modes](/docs/external-connectivity-modes) | Select `pool`, `nat` or disabled, and find which mode your uplink needs |
| [Host Network Setup](/docs/host-network-setup) | Wire the WAN bridge, run `setup-ovn.sh` and set up the OVN control plane |
| [Network Configuration Reference](/docs/network-configuration-reference) | Look up every `spinifex.toml` network setting and copy a deployment example |
| [Security Groups and Egress](/docs/security-groups) | Write security group rules, and control outbound SMTP and the instance-to-host plane |
| [Gateway Load Balancer](/docs/gateway-load-balancer) | Send VPC traffic through firewall or inspection appliances in another account |
| [Overlay Encryption (IPsec)](/docs/overlay-encryption) | Turn IPsec on the Geneve overlay on or off, and see what it costs |
| [OVN Reference](/docs/ovn-reference) | See the OVN objects Spinifex creates, and the commands to inspect each layer |
| [VPC Network Troubleshooting](/docs/vpc-troubleshooting) | Find the cause of a symptom and fix it |

## Instructions

## How It Works

Spinifex maps AWS VPC concepts directly to OVN constructs:

| AWS Concept      | OVN Construct            | What It Does                                       |
| ---------------- | ------------------------ | -------------------------------------------------- |
| VPC              | Logical Router           | Isolates tenant networks, routes between subnets   |
| Subnet           | Logical Switch + DHCP    | L2 broadcast domain with automatic IP assignment   |
| ENI              | Logical Switch Port      | Per-instance network interface with MAC/IP binding |
| Internet Gateway | External Switch + NAT    | Connects VPC router to physical WAN                |
| Security Group   | Port Group + ACLs        | Stateful firewall rules enforced in OVS datapath   |
| Elastic IP       | `dnat_and_snat` NAT rule | Static 1:1 NAT between public and private IP       |

## Network Path

<p align="center">
  <img src="../../../.github/assets/diagrams/vpc-network-path.svg" alt="VPC logical topology — WAN, br-wan, veth pair, br-ext, VPC logical router, subnets, ENIs" width="700">
</p>

Cross-host traffic uses **Geneve tunnels** (UDP 6081) over the management/overlay NIC. Each host runs `ovn-controller` which programs OpenFlow rules on `br-int` (the integration bridge where all VM TAP devices connect).

## Private vs Public Subnets

A subnet's behavior depends on three things: whether the VPC has an Internet Gateway, whether the subnet's route table has a default route to that IGW, and whether the subnet has `MapPublicIpOnLaunch` enabled.

## Private Subnet (Default)

Instances get a private IP only. They can communicate with other instances in the same VPC (even across subnets and hosts via the overlay). They cannot reach the internet or be reached from the WAN.

<p align="center">
  <img src="../../../.github/assets/diagrams/vpc-private-subnet-flow.svg" alt="Private subnet — instance hits router, no default route, packet dropped" width="620">
</p>

Private subnet instances reach the internet only if their route table has a default route to a NAT gateway, or, in `nat` mode only, to the IGW (shared SNAT, outbound only — they share the gateway IP).
In `pool` mode, as on AWS, a default route to the IGW gives an instance with no public IP no internet access.
With no default route, egress is dropped. Either way they cannot be reached from the WAN because they have no public IP.

## S3 From a Private Subnet (Gateway Endpoints)

A private subnet reaches the S3 API without an internet gateway or NAT once its route table is named by an S3 gateway endpoint (`CreateVpcEndpoint` with service `com.amazonaws.<region>.s3`).
The table gains a route to the endpoint's prefix list, whose entries are the cluster's S3 gate addresses and ports.

The guest's connection to an entry never leaves the host.
On the guest's `br-imds` bridge, endpoint flows send it to the guest's `ime-*` port, where a `TPROXY` rule hands it to vpcd's endpoint proxy on port 8473.
The proxy admits it only if the destination is an entry, the subnet's endpoint is in the same VPC, the source is the interface's primary address and the security groups allow the egress.
It then relays the connection over mutual TLS to the gate's endpoint listener on port 8474 on the node the guest dialled, and every refusal resets the connection.
Requests through an endpoint carry `aws:SourceVpce`, `aws:SourceVpc` and `aws:VpcSourceIp`, not the node's address, so an allow on `aws:SourceIp` does not match them.
The service is offered once every node reports feature level 2.
A node reports it only when its kernel passes the capture probe, its proxy can present the node certificate, and a gate accepts that certificate and a connection carrying an endpoint policy: its own on a node running Predastore, otherwise a peer's.
Its vpcd must also run this release, and its own prefix-list entry must be its advertised address rather than its management bridge address.
Until then `DescribeVpcEndpointServices` omits S3 and `CreateVpcEndpoint` refuses it.
`spx admin cluster status` shows each node's level.

### In the Console

**Networking › Endpoints** lists the account's endpoints and creates, changes and deletes them.
The create panel asks for the VPC, the service and the route tables, and shows the AWS CLI command that sends the same request.
Until the formation offers the service, the panel says so and cannot create an endpoint.
An endpoint's panel shows its prefix list, its route tables and its policy, and its Topology tab draws it beside the gateways, with a line to each subnet whose route table sends traffic to it.
The console offers the policy choice and **Edit policy** only while `DescribeVpcEndpointServices` lists the service with `VpcEndpointPolicySupported`.
During a rollback the service can still be listed; a policy write is then refused, and the refusal shows beside the submit button with the draft kept.

### Endpoint Policies

`CreateVpcEndpoint` and `ModifyVpcEndpoint` accept a custom `PolicyDocument` of up to 20,480 characters, and `ResetPolicy` restores the default, which allows everything.
On every request through the endpoint, including anonymous reads of a public object, the gate evaluates the endpoint policy as well as the caller's identity policy.
The request is allowed only if both allow it, and an explicit deny in either denies it.
In a `DeleteObjects` batch each key is decided on its own, and a denied key is reported in `Errors`.

A statement's `Principal` is `"*"`, `{"AWS": "*"}`, or an account by ID or root ARN.
As on AWS, an account principal names that account's root user only.
No tenant credential on Spinifex is an account's root user, so an `Allow` naming an account grants nothing.
A `Deny` naming an account still applies to a caller the gate cannot identify by type, such as an anonymous read or a service credential.
Name users and roles with the `aws:PrincipalArn` condition key; a role session matches its role's ARN.
A policy naming a user, role, service or federated principal is refused with `InvalidPolicyDocument`, which AWS stores instead.
So is a condition the gate could not enforce as written, such as an operand that does not parse or an unsupported key.

After a policy change, the endpoint's open connections close within seconds, on vpcd's next pass, and at most after its 5-minute resync.
Rolling back to level 1 needs every endpoint deleted, so no policy outlives it.

### Security Groups Naming the S3 Prefix List

A security-group rule can name the S3 prefix list as its peer, in either direction, from feature level 2, the same level that offers the endpoint service.
Until then a rule adding the list is refused with `InvalidPrefixListID.NotFound`, as any other prefix list always is.
From level 2, `DescribePrefixLists`, `GetManagedPrefixListEntries` and the capture rules list each node at its advertised address.

The rule matches an OVN address set `spx_pl_<id>`, so it governs S3 traffic by the public path as well as the proxy's check, and the proxy reads the same set.
A security-group change creates the set empty if it is absent; vpcd's reconcile pass alone fills it, after the drift loop's debounce, so a new rule grants nothing for those seconds.
Each vpcd reads the node set when it starts and fills the set from that copy.
After a node joins, leaves or changes its advertised address, restart vpcd on every node; until then the set's members change whenever the reconcile lease moves to a vpcd holding a different copy.

Rolling back to level 1 withdraws every prefix-list grant once each vpcd has read the rollback, and leaves the rules stored.
Besides deleting every endpoint, the rollback then waits until every rule naming the prefix list is revoked and no ACL names the set; `RevokeSecurityGroupEgress` and `RevokeSecurityGroupIngress` still work during it, and nothing revokes a rule automatically.

### Formations Installed With v1.25.0 or Earlier

A formation installed with v1.25.0 or earlier stays at level 1 after an upgrade, because its `predastore.toml` does not configure the gate's endpoint listener.
Upgrading does not change these files, so add the settings by hand on every node:

1. In `/etc/spinifex/predastore/predastore.toml`, add `tls_ca = "/etc/spinifex/ca.pem"` to every `[[host]]` table.
2. Add `endpoint_port = 8474` to every `[[host.node]]` table with `role = "gate"`.
   Leave `version = 1` as it is.
3. In `/etc/spinifex/spinifex.toml`, add `bind = "<LAN IP>"` to every `[nodes.<node>]` table, with the LAN IP of that node.
   The VPC endpoint proxy then relays guest traffic to that node's gate on the LAN, not on its advertise address.
   Without the key, the proxy uses the advertise address.
4. Make sure that the gate accepts connections on the LAN IP.
   The gate listens on `host` in `[nodes.<node>.predastore]` of `spinifex.toml`, which Predastore needs to start.
   Set it to `"0.0.0.0:8443"`. Use `"<LAN IP>:8443"` only for a node that gets `bind` in step 5, because a node without `bind` is still dialled at its advertise address.
5. Make sure that the node certificate holds the LAN IP.
   Run `openssl x509 -in /etc/spinifex/server.pem -noout -ext subjectAltName` and look for `IP Address:<LAN IP>`.
   If the LAN IP is not there, do not add `bind` for that node on any node, because vpcd verifies the gate against the LAN IP. The proxy then keeps the advertise address for that node.
6. Re-run `setup.sh` on the node if it was upgraded without the `firewall` stage, so the host firewall accepts port 8474 from peers and the captured guest traffic.
7. Restart Predastore, vpcd and the daemon with `sudo systemctl restart spinifex-predastore spinifex-vpcd spinifex-daemon`.
   The daemon reads the `bind` values into the host firewall's peer set.

Once every node is done, `spx admin cluster status` shows level 2.
If `spinifex-predastore` fails to start after the change, remove the two settings and restart it; `journalctl -u spinifex-predastore` names the setting it rejected.

## Public Subnet

Instances get both a private IP and a public IP. The public IP is a 1:1 NAT managed by OVN — the instance OS only sees its private IP.

<p align="center">
  <img src="../../../.github/assets/diagrams/vpc-public-subnet-flow.svg" alt="Public subnet — outbound SNAT and inbound DNAT between private and public IPs" width="520">
</p>

**Requirements for a public subnet:**

1. VPC has an Internet Gateway attached
2. A route table associated with the subnet has a `0.0.0.0/0` route to the IGW
3. Subnet has `MapPublicIpOnLaunch = true`
4. External IP pool configured in `spinifex.toml`

Spinifex follows AWS route-table semantics: a subnet is only "public" if its effective route table carries a default route to the IGW. A new VPC's main route table has the local route only — Spinifex does **not** add the IGW route for you. Without it, the subnet's egress is gated with a drop policy, so instances cannot reach the internet (and inbound connections cannot complete because return traffic is dropped) even with a public IP and an attached IGW. Add the route explicitly — either to the main route table, or to a custom route table associated with the subnet (see [Quick Start](#3-create-vpc-with-public-subnet)).

## Comparison

|                          | Private Subnet                    | Public Subnet                  |
| ------------------------ | --------------------------------- | ------------------------------ |
| Private IP               | Yes                               | Yes                            |
| Public IP                | No                                | Auto-assigned from pool        |
| Outbound internet        | Only with a default route to a NAT GW (or to the IGW in `nat` mode) | Yes (own public IP via SNAT)   |
| Inbound from WAN         | No                                | Yes (via 1:1 NAT to public IP) |
| Instance sees public IP? | N/A                               | No — only sees private IP      |
| Elastic IP support       | Only if explicitly associated     | Yes                            |

## Elastic IPs

Elastic IPs are static public IPs that persist across instance stop/start cycles. Unlike auto-assigned public IPs (which change on stop/start), an Elastic IP stays with your instance.

```bash
# Allocate
EIP=$(aws ec2 allocate-address --query AllocationId --output text)

# Associate with instance
aws ec2 associate-address --allocation-id $EIP --instance-id $INSTANCE

# Stop/start instance — same Elastic IP

# Disassociate
aws ec2 disassociate-address --association-id $ASSOC_ID

# Release back to pool
aws ec2 release-address --allocation-id $EIP
```

When you associate an Elastic IP with an instance that already has an auto-assigned public IP, the auto-assigned IP is released and replaced.

## Routing Through an Appliance

A route table can send traffic to a network interface, so that an instance you run (a firewall, a proxy or a NAT instance) forwards it.

1. Put the appliance in its own subnet. Give it a second interface with `create-network-interface` and `attach-network-interface` if it must also reach an outside subnet.
2. Turn off the source/destination check on each appliance interface that forwards traffic. An interface with the check on drops every packet that is not to or from its own address.
3. Add a route to the inside interface of the appliance in the route table of each subnet that must use it.

```bash
aws ec2 modify-network-interface-attribute --network-interface-id $INSIDE_ENI --no-source-dest-check
aws ec2 create-route --route-table-id $PRIVATE_RTB --destination-cidr-block 0.0.0.0/0 --network-interface-id $INSIDE_ENI
```

For an instance with one interface, `modify-instance-attribute --no-source-dest-check` does the same. With more than one interface it answers `InvalidInstanceID`, so set the check on each interface.

A route to an interface can be more specific than the VPC CIDR only when it is equal to the CIDR of a subnet in the VPC.
`DescribeRouteTables` shows the route `active` while the interface is attached to a running instance, and `blackhole` while the instance is stopped or the interface is detached or deleted. A `blackhole` route drops the traffic.

Limits:

- The appliance must do its own NAT for traffic to the internet. A NAT gateway translates only the subnets whose route table sends their traffic to it. A packet with a source address outside the VPC is dropped at the internet gateway.
- A security-group rule that names a group also accepts a packet that the appliance forwards with the address of a member of that group. On AWS, it does not. Do not let a security-group reference be the only control between the appliance and other instances in the VPC.
- With the check off, the appliance can answer ARP for other addresses in its own subnet. Keep only appliances in that subnet.
- After `modify-network-interface-attribute`, `DescribeInstances` can still show the old `SourceDestCheck`. `DescribeNetworkInterfaces` and `DescribeInstanceAttribute` show the value that applies.
- You cannot change the check of an interface that a Spinifex service manages, such as a load balancer interface.
## Quick Start

## 1. Set Up OVN Bridges

Make sure the WAN NIC is enslaved to a Linux bridge (e.g. `br-wan`) and that bridge owns the default route. Then run:

```bash
sudo setup-ovn.sh                       # auto-detect WAN bridge
# or
sudo setup-ovn.sh --wan-bridge=br-wan   # explicit
```

## 2. Configure External IP Pool

```bash
spx admin init --external-pool 192.168.1.150-192.168.1.250
# Detects the WAN interface and gateway from the default route.
# Without --external-pool, public IPs come from the router's DHCP server.
# Or edit spinifex.toml manually
```

## 3. Create VPC with Public Subnet

```bash
VPC=$(aws ec2 create-vpc --cidr-block 10.200.0.0/16 \
  --query Vpc.VpcId --output text)

IGW=$(aws ec2 create-internet-gateway \
  --query InternetGateway.InternetGatewayId --output text)
aws ec2 attach-internet-gateway \
  --internet-gateway-id $IGW --vpc-id $VPC

SUBNET=$(aws ec2 create-subnet --vpc-id $VPC \
  --cidr-block 10.200.1.0/24 \
  --query Subnet.SubnetId --output text)

# Route table — give the subnet a default route to the IGW. Spinifex does NOT
# add this automatically; without it the subnet's egress is dropped.
RT=$(aws ec2 create-route-table --vpc-id $VPC \
  --query RouteTable.RouteTableId --output text)

aws ec2 create-route --route-table-id $RT \
  --destination-cidr-block 0.0.0.0/0 --gateway-id $IGW

aws ec2 associate-route-table --route-table-id $RT --subnet-id $SUBNET

# Auto-assign a public IP to instances launched into the subnet
aws ec2 modify-subnet-attribute \
  --subnet-id $SUBNET --map-public-ip-on-launch

# Allow SSH + ICMP on the VPC's default security group (blocks inbound by default)
SG=$(aws ec2 describe-security-groups \
  --filters Name=vpc-id,Values=$VPC \
  --query 'SecurityGroups[0].GroupId' --output text)

aws ec2 authorize-security-group-ingress --group-id $SG \
  --protocol tcp --port 22 --cidr 0.0.0.0/0

aws ec2 authorize-security-group-ingress --group-id $SG \
  --protocol icmp --port -1 --cidr 0.0.0.0/0
```

## 4. Launch Instance

```bash
INSTANCE=$(aws ec2 run-instances \
  --image-id $AMI --instance-type t3.small \
  --subnet-id $SUBNET --key-name mykey \
  --query Instances[0].InstanceId --output text)

aws ec2 describe-instances --instance-ids $INSTANCE \
  --query 'Reservations[0].Instances[0].[PrivateIpAddress,PublicIpAddress]'
```

## Where Sections Moved

Sections that were on this page before are now on the pages below.
A link to an old section opens this page; use the table to find the section.

| Section | Page |
| --- | --- |
| Overlay Encryption (IPsec) | [Overlay Encryption (IPsec)](/docs/overlay-encryption) |
| External Connectivity Modes, `pool`, `nat`, Disabled, Mode Comparison | [External Connectivity Modes](/docs/external-connectivity-modes) |
| Bridge Setup, Three Bridges, Running setup-ovn.sh, OVN Control Plane on Multi-Node Clusters, Per-Node Configuration, Bridge Verification | [Host Network Setup](/docs/host-network-setup) |
| Configuration Reference, IP Pools, Pool Selection Logic, IPAM Storage, Deployment Examples | [Network Configuration Reference](/docs/network-configuration-reference) |
| Security Groups, Outbound SMTP, The Instance-to-Host Plane | [Security Groups and Egress](/docs/security-groups) |
| OVN Reference, Useful Debug Commands, Debugging Toolkit | [OVN Reference](/docs/ovn-reference) |
| Troubleshooting entries | [VPC Network Troubleshooting](/docs/vpc-troubleshooting) |

## Troubleshooting

All VPC networking symptoms are on [VPC Network Troubleshooting](/docs/vpc-troubleshooting).
The most frequent ones:

- [Instance has no public IP](/docs/vpc-troubleshooting#instance-has-no-public-ip)
- [Instance has a public IP but no internet](/docs/vpc-troubleshooting#instance-has-public-ip-but-no-internet)
- [Public IP not reachable from the WAN](/docs/vpc-troubleshooting#public-ip-not-reachable-from-wan)
- [Public IP replies leave the host but do not arrive](/docs/vpc-troubleshooting#public-ip-replies-leave-the-host-but-do-not-arrive)
- [Security group rules not taking effect](/docs/vpc-troubleshooting#security-group-rules-not-taking-effect)
