---
title: "Multi-Node Architecture"
seoTitle: "How a Multi-Node Spinifex Cluster Works — Spinifex Docs"
description: "How a Spinifex cluster spreads its services across servers: sizing, network and ports, replicated cluster state, erasure-coded storage and server failure."
category: "Admin"
tags:
  - cluster
  - multi node
  - storage
  - predastore
  - nats
  - durability
resources:
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
  - title: "Host Firewall"
    url: "/docs/host-firewall"
  - title: "Predastore Repository"
    url: "https://github.com/mulgadc/predastore"
  - title: "Viperblock"
    url: "https://github.com/mulgadc/viperblock"
  - title: "Network Connections"
    url: "/docs/network-connections"
---

# Multi-Node Architecture

## Overview

A Spinifex cluster runs the same services on every server and copies its data across them, so that it continues to operate when one server fails. This page explains how: how many servers you need, the network between them, how the cluster keeps its own state, and how object and block storage are spread across the servers.

This is background reading. You do not configure any of it by hand: `spx admin init` and `spx admin join` build the cluster from the servers that join it. To build a cluster, follow [Multi-Node Install](/docs/install-multi-node).

## Instructions

## Cluster Sizing

**Three servers is the minimum for a multi-server cluster.** Three is the point at which every distributed layer can lose a node and keep running:

| Layer | What three servers gives you |
|---|---|
| **VPC networking** — OVN | Control-plane databases run clustered, surviving the loss of any one node. |
| **Object storage** — Predastore (S3 API) | Objects are erasure coded `RS(2,1)`, surviving the loss of any one node's shards. |
| **Block storage** — Viperblock | Volumes are stored in Predastore, so they inherit the same durability. |
| **Cluster state** — NATS JetStream | Every key-value bucket is replicated onto all three nodes, so the control plane keeps its own state through the loss of any one. |

On one or two servers none of that holds. OVN runs standalone on the first node, and the storage metadata quorum has no majority to lose. If that node goes down, running instances keep full networking — but nothing can *change*: no new VPCs, no launches, no security group edits. See [OVN control plane on multi-node clusters](/docs/host-network-setup#ovn-control-plane-on-multi-node-clusters).

Servers beyond the third run the full set of services — storage, gateway and networking agents — and add their capacity to the pool. What they do not do is join the OVN database cluster, which stays at three members, so write latency there stays flat as the cluster grows.

## Network

### Interfaces and Speed

Each server has two kinds of traffic. WAN traffic goes to and from the cluster: the AWS API, the console, S3 clients and instances with public IP addresses. LAN and VPC traffic goes between the servers: Geneve tunnels between instances on different servers, object storage shards, metadata consensus, NATS and OVN database replication.

Two network interfaces, one for each kind of traffic, keep them apart. With one interface, traffic between the servers competes with everything that goes in and out of the cluster.

The LAN and VPC interface carries most of the load, and its speed sets the limit for two things:

- **Storage.** Every object write sends its erasure-coded shards to other servers, and every EBS volume is stored in object storage. A read that must reconstruct an object fetches shards from more than one server.
- **Instance traffic between servers.** Two instances in one VPC on different servers send all their traffic through a Geneve tunnel on this interface.

10 GbE is the recommended minimum for this interface. Spinifex supports 25, 100, 200 GbE and faster interfaces, and faster interfaces give more storage throughput and more bandwidth between instances on different servers. The WAN interface needs 1 GbE or more.

### Ports Between Servers

These are the ports that your network must permit between the servers: switches, upstream firewalls and any other device in the path.

Open between all servers:

| Protocol and port | Used by |
|---|---|
| UDP 6081 | Geneve tunnels |
| UDP 500, 4500 and IP protocol 50 (ESP) | IPsec for the Geneve tunnels, while IPsec is on |
| TCP 4222, 4248 | NATS |
| TCP 4432 | Cluster formation, then the daemon cluster manager |
| TCP and UDP 5300 | Internal DNS |
| TCP 6641, 6642 | OVN northbound and southbound |
| TCP 8443 | Predastore gate (S3 API) |
| TCP 8474 | Predastore endpoint listener for VPC endpoints |
| TCP 8660 | Predastore admin listener |
| UDP 6660, 7660 | Object shards, metadata consensus |

UDP 4500 carries the tunnel traffic only where IKE detects NAT between two nodes; otherwise it travels as ESP, on Oracle Linux as on Debian.

Open between the three OVN database servers (servers 1 to 3) only:

| Protocol and port | Used by |
|---|---|
| TCP 6643, 6644 | OVN database clustering |

Predastore uses the same ports on every server, so the surface does not widen as the cluster grows. See [Hosts and Nodes](#hosts-and-nodes).

### Host Firewall

Spinifex has its own host firewall, which already permits these ports between the servers of a cluster. See [Host Firewall](/docs/host-firewall).

- The firewall is on after an ISO install. After a binary install it is off, unless firewalld or ufw was active when you installed.
- Cluster ports are open only to the other servers of the cluster. Servers that are not yet in one cluster cannot reach each other, which is why ISO-installed servers turn the firewall off while the cluster forms.
- The formation port, TCP 4432, needs nothing from you. `spx admin init` opens it to any source while it waits for servers to join, then closes it. The join uses TLS 1.3 and the token.

## Cluster State

Guest data has an obvious home: volumes live in Viperblock, objects in Predastore, both erasure coded across the cluster. The cluster's own bookkeeping has a less obvious one, and it matters just as much. Every instance record, every VPC and subnet, the server roster, IAM users and access keys, quotas and DNS records are kept in **NATS JetStream key-value buckets** — Spinifex's control-plane database, replicated across the servers you installed rather than sitting on any one of them. A cluster that has lost its state has lost the ability to describe, launch, terminate or route anything, even while every guest is still running.

**A bucket is replicated across the largest odd number of nodes the cluster has, up to five.** That number is decided once, by the `--nodes` count you give `spx admin init` when you form the cluster, and every service on every node reads it back out of `/etc/spinifex/spinifex.toml` before it creates anything.

| Servers | Replicas per bucket | Quorum | Survives |
|---|---|---|---|
| 1 | 1 | 1 | nothing — a single node is a single point of failure by definition |
| 2 | — | — | rejected by `spx admin init`; see below |
| 3 | 3 | 2 | any 1 node lost |
| 4 | 3 | 2 | any 1 node lost |
| 5 | 5 | 3 | any 2 nodes lost |
| 10 | 5 | 3 | any 2 of the 5 nodes holding each bucket |

**The count is always odd, and that is why four servers replicate three ways rather than four.** Agreement is by majority, and an even number of copies does not buy you one: four copies cost a fourth write every time and still survive exactly one loss, the same as three. On four servers NATS spreads which three nodes hold each bucket, so all four carry their share and none of them is idle.

Five is JetStream's own ceiling on a stream's replica count, not a choice of ours. Past five servers the buckets stay at five and NATS spreads which five nodes hold each one, so the cluster keeps growing while the cost of a write does not.

**Two servers is refused rather than allowed with a warning.** There is no replica count that works on two: one disappears with the node holding it, and two stop accepting writes when either member goes, because neither survivor is a majority on its own. OVN and the storage metadata quorum have the same problem on two servers, so `spx admin init --nodes 2` fails and tells you to use one server or three.

### Worked Example: Three Servers

Say you formed the cluster with `--nodes 3` on `node1`, `node2` and `node3`. Every bucket the cluster creates is held by all three servers, with one of them responsible for coordinating changes to it:

```
KV bucket "spinifex-instance-state"        KV bucket "spinifex-vpcd-reconcile"
┌──────────┬──────────┬──────────┐         ┌──────────┬──────────┬──────────┐
│  node1   │  node2   │  node3   │         │  node1   │  node2   │  node3   │
│  leader  │ follower │ follower │         │ follower │  leader  │ follower │
└──────────┴──────────┴──────────┘         └──────────┴──────────┴──────────┘
        quorum = 2 of 3                            quorum = 2 of 3
```

Three things follow from that picture, and they are the whole reason three servers is the floor:

- **A change is not confirmed until most of the cluster has it.** When you launch an instance, the API does not report success until at least two of the three servers have written the record to disk. Losing a server afterwards cannot lose that instance.
- **Losing a server costs a pause, not the data.** If `node1` goes down, `node2` and `node3` are still a majority. They take over the buckets `node1` was responsible for — seconds on a healthy cluster — and the API keeps answering throughout. Nothing becomes unreadable, because nothing lived only on `node1`.
- **The cluster keeps repairing itself.** Spinifex runs background workers that fix up VPC state, enforce quotas and publish DNS. Only one server runs each at a time, and they claim that right by writing to a bucket. If those buckets were not replicated, a server failure would stop the repair work at precisely the moment there was repair work to do.

Contrast that with a bucket on **one** server. It lives wherever it happened to be created, which is not recorded in any config file you can inspect. Stopping, rebooting or losing that one server makes the bucket unreachable from *every* node at once — a single-server event becomes a cluster-wide outage, on a server nobody chose.

### What You See When a Server Fails

Majority is not an implementation detail. It is what stops two halves of a damaged cluster from both believing they are in charge, and it is the reason the minimum is three servers rather than two.

**With one server down, the cluster carries on.** `node2` and `node3` are two of three. Instances launch, VPCs change, the API answers normally, and there is nothing to do but replace the failed server. What you have lost is the *next* failure: a second server down leaves no majority and the cluster stops accepting changes until one comes back.

**A server that is cut off stops accepting changes, on purpose.** If `node1` is not down but isolated — a failed switch, a misconfigured port — it is one server out of three, which is not a majority, so it will not record anything. An operator working on `node1` who tries to launch an instance gets a failure rather than a success. That is the behaviour you want: if `node1` accepted changes while `node2` and `node3` were also accepting them, you would end up with two different versions of the same cluster and no way to merge them. Refusing the isolated side is what makes the surviving side worth trusting.

Everything else on `node1` keeps running. Guests continue to execute and their volumes keep serving. What stops is anything that has to be recorded: launching, terminating, attaching a volume, changing a security group. Storage writes fail alongside it, so a guest on the isolated server stalls rather than quietly diverging from the rest of the cluster.

**Be careful reading state from an isolated server.** A server that is cut off can still answer `describe-instances` from its own copy of the data — frozen at the moment it lost contact, with nothing in the answer to say so. **Run operator commands from a server you know is with the majority**, and if one server's answers disagree with its peers', believe the peers.

**A returning server catches up on its own.** Bring `node1` back and it synchronises from the others automatically: no command to run, no restart, no repair step. (`spx admin kv replicas --repair` exists for a different situation — a bucket configured with too few copies — not a server that is simply behind.)

### Growing an Existing Cluster

Adding a fourth server does not, on its own, re-replicate the buckets that already exist — the nodes that hold them are perfectly healthy, so nothing prompts a change. Spinifex raises them for you at the next service start: each service checks every bucket it opens against the cluster's current node count and raises any that are short. It never lowers one.

**A config that names a node before that node is serving is safe.** It is the ordinary middle of growing a cluster, and services start normally through it: a bucket that cannot be raised yet keeps working at the count it has, and the node logs `Could not raise KV bucket to the cluster's replica count`. The raise is retried every time a service opens the bucket, so it completes on its own once the new server is in the cluster.

To do it immediately rather than waiting for a restart, run the audit with `--repair` from any node:

```bash
sudo spx admin kv replicas --repair
```

It changes nothing about a bucket except the replica count, never lowers one, and is safe to run twice or on a healthy cluster.

### Checking Cluster State

```bash
sudo spx admin kv replicas
```

```
spinifex@node1:~$ sudo spx admin kv replicas
BUCKET                         REPLICAS  WANT  ONLINE  STATUS  LEADER                HELD BY
spinifex-cluster-config        3         3     3       ok      spinifex-nats-node1   spinifex-nats-node1,spinifex-nats-node2,spinifex-nats-node3
spinifex-dns-reconcile         3         3     3       ok      spinifex-nats-node2   spinifex-nats-node2,spinifex-nats-node1,spinifex-nats-node3
spinifex-iam-users             3         3     3       ok      spinifex-nats-node3   spinifex-nats-node3,spinifex-nats-node1,spinifex-nats-node2
spinifex-instance-state        3         3     3       ok      spinifex-nats-node1   spinifex-nats-node1,spinifex-nats-node2,spinifex-nats-node3
spinifex-quota-reconcile       3         3     3       ok      spinifex-nats-node2   spinifex-nats-node2,spinifex-nats-node3,spinifex-nats-node1
spinifex-terminated-instances  3         3     3       ok      spinifex-nats-node3   spinifex-nats-node3,spinifex-nats-node2,spinifex-nats-node1
spinifex-vpcd-reconcile        3         3     3       ok      spinifex-nats-node2   spinifex-nats-node2,spinifex-nats-node1,spinifex-nats-node3

47 buckets, 0 under-replicated, 0 without quorum
```

Server names are the node name behind a `spinifex-nats-` prefix, which is what NATS itself calls each server.

What to check:

- **`0 under-replicated, 0 without quorum`.** These are different problems. Under-replicated means a bucket lives on fewer nodes than depend on it — see [Buckets Report as Under-Replicated](#buckets-report-as-under-replicated), and `--repair` is the fix. Without quorum means a bucket is not able to accept a write right now, whatever its replica count says, and no repair helps until you find out why a node is not answering.
- **`WANT` is the largest odd number of nodes you have**, capped at five — 3 on three or four servers, 5 on five or more. If it says 1 on a three-server cluster, the node the command ran on is not configured for three: check the `--nodes` value given to `spx admin init` and the `[nodes.*]` sections of that host's `/etc/spinifex/spinifex.toml`.
- **`ONLINE` equals `REPLICAS`.** It counts the replicas that are caught up and reachable, so a bucket at `3` replicas with `ONLINE 2` is one node away from being unavailable and needs looking at before anything else is done to the cluster.
- **`LEADER` is spread across the cluster** rather than parked on one node, and `HELD BY` names as many distinct servers as `REPLICAS`.

Exit status is what a deployment gate should read rather than the output: `0` healthy, `1` something is under-replicated, `2` something has no quorum or the report could not be produced at all.

Run it on every node, not just one. It reads cluster-global Raft metadata, so all of them should give the same answer; one that disagrees is not fully part of the cluster.

## Object and Block Storage

Predastore is the S3-compatible object store underneath a Spinifex cluster, and almost everything durable ends up in it:

- **Machine images** — the AMIs instances launch from
- **Block storage** — EBS volume data and snapshots, written through [Viperblock](https://github.com/mulgadc/viperblock), which uses Predastore as its S3 backend
- **User data** — cloud-init configuration and system artifacts
- **DNS zone files** — the zones Northstar serves
- **Anything your own workloads put in a bucket** through the S3 API

You do not configure any of it by hand: `spx admin init` and `spx admin join` build the storage topology from the servers that form the cluster, and every server gets the same file with its own host ID recorded in `spinifex.toml`.

### Hosts and Nodes

A cluster is two levels.

A **host** is one machine: one Predastore process owning that machine's data directory, TLS identity and encryption key. A **node** is a role pinned to a host, running inside that process on its own port. Every server in a Spinifex cluster is one host carrying three nodes:

| Role | Port | Purpose |
|---|---|---|
| `gate` | TCP 8443 | Serves the S3 API — SigV4, IAM, erasure coding, placement. Every server runs one, so any of them answers an S3 request. |
| `blob` | UDP 6660 | Holds erasure-coded object shards. One per machine. |
| `meta` | UDP 7660 | Member of the Raft quorum over global state — buckets and the object index. |

Ports have to be unique within a host but not across the cluster, so every machine uses the same three. That is why the port surface does not widen as the cluster grows — see [Ports Between Servers](#ports-between-servers).

Which transport a pair of nodes uses follows from where they sit, not from a mode flag. Nodes on the same machine talk over an in-process pipe and open no socket at all; nodes on different machines talk over QUIC, TLS 1.3, authenticated by the cluster CA. A single-server install is therefore one process that listens on 8443 for S3 and on 8474 for VPC endpoint traffic.

A gate binds no Raft or shard listener. It has two ports: the S3 port, and an endpoint listener on TCP 8474. The endpoint listener accepts VPC gateway endpoint connections from the endpoint proxy on each node, over mutual TLS. It admits only a client certificate that the cluster CA issued.

### The Configuration File

The whole cluster's storage topology lives in `/etc/spinifex/predastore/predastore.toml`, identical on every server apart from which host the local process is told to be.

Each server is one `[[host]]` block carrying three `[[host.node]]` blocks:

```toml
[[host]]
id = 1
bind_addr = "10.2.0.2"                                   # cluster plane: raft and blob
addr = "10.2.0.2"                                        # what the other hosts dial
data_dir = "/var/lib/spinifex/predastore"
tls_cert = "/etc/spinifex/server.pem"
tls_key = "/etc/spinifex/server.key"
tls_ca = "/etc/spinifex/ca.pem"                          # CA for endpoint proxy client certificates
encryption_key = "/etc/spinifex/predastore/encryption.key"
admin_port = 8660                                        # /healthz, /readyz, /repair

[[host.node]]
id = 1
role = "gate"
port = 8443
bind_addr = "0.0.0.0"                                    # public plane; only a gate may set this
endpoint_port = 8474                                     # VPC endpoint proxies, mutual TLS
```

The two bind addresses are the point. `bind_addr` on the host is the cluster plane — Raft consensus and shard traffic listen there and nowhere else, at the address peers dial rather than a wildcard, so on a multi-homed machine replication never reaches the public interface. The gate binds the public plane separately, because S3 is meant to be reachable.

### Erasure Coding and Durability

The erasure code is cluster configuration, not a per-request choice, and it is chosen at formation from the number of servers — each machine contributes exactly one blob node:

| Servers | Code | What it survives |
|---|---|---|
| 1 | `RS(1,0)` | Nothing at this layer. One shard on one node; redundancy is the pool's job — ZFS raidz or a mirror under the data directory. |
| 2 | Not supported | `spx admin init` refuses a two-server cluster, because the metadata quorum has no majority to lose. |
| 3 or more | `RS(2,1)` | Any one server's shards, with the metadata quorum intact. |

An object is encoded end to end into `K` data and `M` parity shards with no intermediate chunking. Each shard is roughly `⌈size / K⌉` bytes, and any `K` of the `K+M` shards rebuild the object.

`data + parity` must not exceed the number of blob nodes, because a stripe is spread over distinct nodes and a narrower cluster would fail every write. `RS(2,1)` surviving the loss of any one server is the reason [three servers is the minimum for a multi-server cluster](#cluster-sizing).

### Placement

Which nodes hold an object's shards comes from a consistent hash ring over the blob nodes, keyed by the object hash. `Nodes(hash, K+M)` returns the placement in shard order — shard `i` goes to the node at position `i` — so every gate in the cluster derives the same placement from the same object without consulting anything.

The gate then **records** that placement in the metadata plane rather than trusting the ring at read time. A ring that has since changed shape does not lose objects placed under the old one.

### The Write Path

The gate authenticates the request, resolves the bucket, hashes the object name, places it on the ring, encodes the body into data and parity shards, streams each shard to its blob node in parallel, and records the placement.

Three properties matter operationally:

- **The write is two-phase.** Each shard put makes the bytes durable and invisible. The placement record landing in Raft is the commit point, and the shards are published only afterwards — so an interrupted writer costs a round trip rather than the object. Shards are always durable before metadata: a crash between the two leaves shards nothing points at, rather than metadata pointing at data that was never written.
- **Every write mints an epoch**, stamped on every shard of the stripe and into the record. The record names one generation, and a shard either belongs to it or does not. That is what makes a half-completed overwrite a reconstruction rather than an object spliced from two generations.
- **One server down does not refuse writes.** The write is acknowledged once `K` shards are durable, and the response carries `X-Spx-Degraded-Write: <n>`. `K` is the floor rather than `K+1` because any `K` of the `K+M` reconstruct — at `RS(2,1)` one more buys no redundancy and would refuse three quarters of writes with a single server down.

A shard its owner will not take is written to the next node along the ring instead of being given up on — **hinted handoff** — and the response carries `X-Spx-Handoff: <n>`. The stripe is then complete and the object is as redundant as a full-width write; what is outstanding is only that the shards are not all where the record says. The holder is derived rather than recorded, so there is no hint to store, replicate or lose. Handoff is skipped when the cluster has no node to spare, since a second shard of one object on a node that already holds one is not redundancy.

If any node reported storage pressure the response also carries `X-Predastore-Pool-Pressure: nearfull`; a node that refused outright surfaces as `507 InsufficientStorage`.

### The Read Path

The gate reads the recorded placement, fetches the data shards, and joins them. Parity is never touched on the happy path. Only if the join fails does it refetch including parity and reconstruct, and a read that had to reconstruct says so in `X-Spx-Degraded: <n>` — a cost report, not an error.

Every shard read names the record's epoch, and a node holding another generation answers `epoch-mismatch`. **The gate counts that exactly as a missing shard**, so the read either rebuilds the object the record names or fails. It never returns plausible nonsense.

A shard its owner cannot serve is looked for on the handoff node before it is counted as failed, since a write that could not reach the owner will have put it there.

A `Range` request that lands entirely inside one data shard takes a fast path — a single ranged shard read — because Reed-Solomon splits data sequentially. Anything wider reconstructs the object and slices it.

### Repair

Degraded writes trade redundancy for availability, and repair is what pays that back. It restores shards a blob node owns but does not hold at the generation its object's record names, and it runs on every server with a local blob node.

Two things are worth knowing about it:

- **It carries no correctness weight.** A read compares each shard's epoch against the record it has already loaded and discards a stale one whether or not repair has ever run. What repair restores is redundancy — the number of further losses an object survives — and never the object.
- **It rebuilds onto the owner**, so it closes the gap only once the missing server returns. At `RS(2,1)` an object written while a server is down holds no parity for the duration of the outage. That is the accepted position: refusing writes meanwhile is the worse failure.

Every pass scans the placement records from the beginning, asks each holder which generation it has, and rebuilds the ones that disagree. A shard that was handed off is returned rather than recomputed — cheaper by a decode — and the holder's copy is released only after the owner's is published. If fewer than `K` peers hold the record's generation the rebuild fails and says so, rather than inventing a shard from a mixture of generations.

### Encryption at Rest

Every fragment is sealed independently under AES-256-GCM, with a deterministic nonce and additional data reconstructed at read time from the on-disk header plus per-data-directory state. There is no unencrypted code path: the process refuses to start without an encryption key.

| Property | What it means |
|---|---|
| **Confidentiality** | Disk-level access yields ciphertext and tags. Plaintext is never written. |
| **Authenticated integrity** | GCM is the sole integrity authority; there is no separate checksum. Corruption, tampering and a wrong key all surface as one integrity error. |
| **Position binding** | The additional data binds each fragment to its slot, so swapping fragments between objects fails the tag. |
| **Cross-directory defence** | A per-data-directory store ID enters the nonce, so splicing a fragment from one data directory into another fails the tag. |

The key is one 32-byte AES-256 key per cluster, and **every server must be given the same file** — fragments sealed under one key cannot be opened under another. `spx admin init` generates it and `spx admin join` distributes it, which is also why joining a server that has already been in service discards its own key and orphans everything sealed under it. The loader is fail-closed on permissions: a group- or other-readable key file is rejected outright, with no override.

### Server Failure and Storage

| What fails | Reads | Writes |
|---|---|---|
| One gate (of three or more) | Unaffected — any gate answers for the cluster | Unaffected |
| One blob node, `RS(2,1)` | Served by reconstruction, reported in `X-Spx-Degraded` | Accepted at the `K` floor, reported in `X-Spx-Degraded-Write`, or placed complete via handoff |
| More than `M` blob nodes | Objects placed on them are lost | Refused |
| Metadata quorum | Serve whatever the surviving replicas last applied | Stopped entirely |

Reads try the cached Raft leader first, then every replica, and report not-found only once every replica has answered not-found — a replica that has not applied a key yet must not be mistaken for absence. Writes go through the leader, and a replica that cannot commit redirects the client to the one that can.

Replacing a server restores capacity, not the shards that were on the old one: repair rebuilds onto the owner it expects, so plan a replacement as a return of that node rather than as re-replication onto a new one.

### Checking Object Storage

Each host runs an unauthenticated admin listener on port 8660, bound to the cluster plane rather than the S3 address. It serves counters and readiness, never addresses or keys:

```bash
curl -s http://$(hostname -I | awk '{print $1}'):8660/readyz
curl -s http://$(hostname -I | awk '{print $1}'):8660/repair
```

`/readyz` reports the most recent probe cycle for the nodes in that process, and answers `503` until one has completed — reporting ready on no information would send traffic to a process that has never answered the question. `/healthz` answers for the process itself: reaching the handler is the whole check.

That the gate is serving is an S3 request like any other:

```bash
export AWS_PROFILE=spinifex
aws s3 ls
```

To see whether a write or read was degraded, ask for the response headers:

```bash
aws s3api put-object --bucket predastore --key probe --body /etc/hostname --debug 2>&1 | grep -i 'x-spx-\|x-predastore-'
```

And `spx get nodes` should list `predastore` in `SERVICES` on every node — a short service list on one server means something failed to start there.

## Troubleshooting

### Buckets Report as Under-Replicated

```bash
sudo spx admin kv replicas
```

A bucket showing `UNDER-REPLICATED` lives on fewer nodes than the cluster has, so losing the node holding it takes it down for the whole cluster. Two things put a bucket in that state, and the fix is the same for both:

```bash
sudo spx admin kv replicas --repair
```

The first cause is **a cluster that grew**: buckets created when there were three servers stay on three replicas until something raises them. Services do this themselves as they restart, and `--repair` does it now.

The second is **a node that was down when the bucket was created**, so the Raft group formed short. Bring the node back first — `--repair` on an incomplete cluster raises the configured count, but the group cannot place the extra replica until the node is there to hold it. Confirm with `spx get nodes` before repairing.

If `WANT` itself is wrong — 1 on a three-server cluster — the problem is not the buckets but that host's view of the cluster. Check it has all three `[nodes.*]` sections:

```bash
sudo grep -oP '^\[nodes\.\K[^.\]]+' /etc/spinifex/spinifex.toml | sort -u
```

### S3 Answers but Every Write Fails

The gate is up and the metadata quorum is not. Check that a majority of servers are running `spinifex-predastore`:

```bash
spx get nodes
sudo systemctl is-active spinifex-predastore
```

Reads keep serving what the surviving replicas last applied, which is why this presents as a write-only outage.

### 507 InsufficientStorage, or nearfull on Every Response

A blob node is out of space, or close enough that compaction has been kicked. Free space in the data directory on each server:

```bash
df -h /var/lib/spinifex/predastore
```

Capacity here is per server, not pooled: a stripe needs its shard on a specific node, so one full server refuses writes for the objects the ring places on it.

### Reads Fail with an Integrity Error

GCM is the only integrity authority, so corruption, tampering and a wrong encryption key are indistinguishable. Confirm the key first, since it is by far the most likely of the three — every server must hold the identical file:

```bash
sudo sha256sum /etc/spinifex/predastore/encryption.key
```

Compare the digest across servers. A mismatch means that server was initialized separately rather than joined, and the fragments it sealed cannot be opened by the cluster.

### Degraded Reads That Never Clear

`X-Spx-Degraded` on reads long after an outage means repair has not restored the shards. Repair rebuilds onto the node that owns the shard, so it cannot finish while that node is absent:

```bash
curl -s http://$(hostname -I | awk '{print $1}'):8660/repair
```

`"enabled": false` means the sweep is off on that host. Otherwise bring the missing server back and let a pass complete — the sweep runs every five minutes by default.
