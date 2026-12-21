# Network realisation contract, version 1

This package owns the deployed wire vocabulary for the `vpc.*`
control-plane-to-network-realisation boundary: subjects, payload JSON, the
`{success,error}` acknowledgement envelope, delivery mode and the
`vpcd-workers` queue group. It does not move `vpcd`, perform any NATS I/O, or
change any lifecycle or reliability semantics. It is a characterization of
what is deployed today, split one route family per file, not a redesign.

## Ownership

Network owns the meaning and wire contract of every route below, because it
owns OVN and host realisation. EC2 and the other managed-service domains own
their own AWS-visible state transitions and decide when, and whether, to
issue a projection onto one of these subjects; this package does not grant
them authority over a route's semantics, only a stable shape to publish
against.

## Route table

| Subject | Payload | Reply | Delivery | Queue group |
|---|---|---|---|---|
| `vpc.create` | `VPCEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.delete` | `VPCEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.create-subnet` | `SubnetEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.delete-subnet` | `SubnetEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.create-port` | `PortEvent` | `AckEnvelope` | request/reply, 5s | `vpcd-workers` |
| `vpc.delete-port` | `PortEvent` | `AckEnvelope` | request/reply, 5s; caller treats failure as non-fatal | `vpcd-workers` |
| `vpc.update-port-sgs` | `PortSecurityGroupsUpdateEvent` | `AckEnvelope` | request/reply, 5s | `vpcd-workers` |
| `vpc.igw-attach` | `InternetGatewayEvent` | none | fire-and-forget, non-fatal | `vpcd-workers` |
| `vpc.igw-detach` | `InternetGatewayEvent` | none | fire-and-forget, non-fatal | `vpcd-workers` |
| `vpc.add-nat` | `NATEvent` | `AckEnvelope` | request/reply, 45s (OVN flows barrier); some callers fire-and-forget | `vpcd-workers` |
| `vpc.delete-nat` | `NATEvent` | `AckEnvelope` | request/reply, 15s, retried on `ErrNoResponders` (3 attempts, 500ms apart) | `vpcd-workers` |
| `vpc.add-nat-gateway` | `NATGatewayEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.delete-nat-gateway` | `NATGatewayEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.add-igw-route` | `IGWRouteEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.delete-igw-route` | `IGWRouteEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.gate-subnet-egress` | `SubnetEgressGateEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.ungate-subnet-egress` | `SubnetEgressUngateEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.add-system-egress` | `SystemEgressEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.delete-system-egress` | `SystemEgressEvent` | none | fire-and-forget | `vpcd-workers` |
| `vpc.create-sg` | `SecurityGroupEvent` | `AckEnvelope` | request/reply, 5s | `vpcd-workers` |
| `vpc.delete-sg` | `SecurityGroupEvent` | `AckEnvelope` | request/reply, 5s, idempotent | `vpcd-workers` |
| `vpc.update-sg` | `SecurityGroupEvent` | `AckEnvelope` | request/reply, 5s | `vpcd-workers` |

Producer for every route above is the daemon (`spinifex-daemon`), through the
typed client in `domains/network/projection`; `vpc.add-system-egress` has no
current producer.
Consumer for every route is `vpcd`, by way of `domains/network/subscribers`.
This package is the sole declared owner of every subject and type above,
including `vpc.igw-attach`/`vpc.igw-detach`, which were previously also
declared in `contracts/ec2/v1`; that duplicate has been removed.

## NLB intent record

`NLBIntent` is not a NATS route. ELBv2 writes one record for each OVN network
load balancer to the KV bucket `spinifex-vpc-nlb-intents`, keyed by the load
balancer ID, and `vpcd` reads it. `format_version` is the first field. A reader
refuses a version it does not know (`DecodeNLBIntent`). `generation` rises at
each content change. Every slice in the record is sorted.

`inbound_rules` lists the inbound rules of the load balancer security groups,
one entry for each source. The field was added to version 1 without a version
bump: a record without it reads as a list with no rule. An intent that has
security groups and no rule that admits a listener port drops traffic to that
port, so an old record fails closed until ELBv2 writes the field.

`deleting` was added to version 1 without a version bump. A record without it
reads as false, a live intent. A deleting intent asks for no OVN state and keeps
its mappings, so `vpcd` knows which addresses to check for absence.

## NLB applied record

`NLBApplied` is the generation of an intent that `vpcd` has written to OVN and
read back. `vpcd` writes one record for each load balancer to the KV bucket
`spinifex-vpc-nlb-applied`, keyed by the load balancer ID, and ELBv2 reads it.
`format_version` is the first field. A reader refuses a version it does not
know (`DecodeNLBApplied`).

`absent` was added to version 1 without a version bump. A record without it
reads as false. When it is true, `vpcd` has read back that no OVN state of the
load balancer remains at `generation`. ELBv2 frees the addresses only after it.

## Compatibility rules

This is the deployed v1 contract. Changes follow N/N-1: a subject, JSON field
name, JSON field type, or the ack envelope shape must not be renamed,
retyped, or reinterpreted to mean something else. A breaking change needs a
new, explicitly versioned successor package, not an edit here. Every subject
and golden JSON literal in this package is pinned by an external `_test`
package; a failing pin means the change broke compatibility, not that the
test is stale.

## What this package does not do

It does not move `vpcd` or any subscriber out of its current package. It does
not change any route's delivery mode, timeout, retry budget, queue group, or
the NAT add barrier.
