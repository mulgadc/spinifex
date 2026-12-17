---
title: "Gateway Load Balancer"
seoTitle: "Gateway Load Balancer and Central Inspection — Spinifex Docs"
description: "How to send VPC traffic through firewall or inspection appliances with a Spinifex Gateway Load Balancer, an endpoint service and a Gateway Load Balancer endpoint."
category: "Networking"
tags:
  - vpc
  - elbv2
  - gateway-load-balancer
  - geneve
  - inspection
resources:
  - title: "VPC Networking"
    url: "/docs/vpc-networking"
  - title: "Network Configuration Reference"
    url: "/docs/network-configuration-reference"
---

# Gateway Load Balancer

> Send the traffic of a VPC through firewall or inspection appliances that run in another VPC or another account.

## Overview

A Gateway Load Balancer (GWLB) sends packets to a group of appliance instances in GENEVE on UDP port 6081. An appliance inspects each packet and sends it back with its GENEVE options unchanged. The GWLB then sends the packet on to its destination.

The provider runs the appliances and the GWLB, and publishes the GWLB as a VPC endpoint service. The consumer makes a Gateway Load Balancer endpoint in its own VPC and points routes at it. The two can be different accounts.

The API is the AWS API. The AWS CLI, the SDKs and OpenTofu work with no change.

## Instructions

### Requirements

- The cluster must be at feature level 5 (`gateway-load-balancers`).
- No network change is needed. On a standard 1500-byte underlay, a large packet reaches the appliance as two IPv4 fragments (see below), so the appliance must reassemble IPv4 fragments. A Linux appliance, including one that runs `gwlbtun`, does.
- Each appliance must answer the health check of the target group and accept UDP 6081 from the GWLB subnet.

### 1. Make the GWLB (provider)

```bash
aws elbv2 create-target-group --name inspect-tg --protocol GENEVE --port 6081 \
  --vpc-id vpc-PROVIDER --health-check-protocol TCP --health-check-port 80
aws elbv2 register-targets --target-group-arn TG_ARN --targets Id=i-APPLIANCE1 Id=i-APPLIANCE2
aws elbv2 create-load-balancer --name inspect --type gateway --subnets subnet-APPLIANCES
aws elbv2 create-listener --load-balancer-arn LB_ARN \
  --default-actions Type=forward,TargetGroupArn=TG_ARN
```

A gateway listener has no protocol and no port.

### 2. Publish it as an endpoint service (provider)

```bash
aws ec2 create-vpc-endpoint-service-configuration \
  --gateway-load-balancer-arns LB_ARN --acceptance-required
aws ec2 modify-vpc-endpoint-service-permissions --service-id vpce-svc-ID \
  --add-allowed-principals arn:aws:iam::CONSUMER_ACCOUNT:root
```

### 3. Make the endpoint (consumer)

```bash
aws ec2 create-vpc-endpoint --vpc-endpoint-type GatewayLoadBalancer \
  --vpc-id vpc-CONSUMER --service-name SERVICE_NAME --subnet-ids subnet-ENDPOINT
```

With `--acceptance-required`, the endpoint stays `pendingAcceptance` until the provider accepts it:

```bash
aws ec2 accept-vpc-endpoint-connections --service-id vpce-svc-ID --vpc-endpoint-ids vpce-ID
```

### 4. Route traffic to the endpoint (consumer)

Between two subnets of the VPC, add a route in the table of each subnet:

```bash
aws ec2 create-route --route-table-id rtb-APP --destination-cidr-block 10.0.3.0/24 --vpc-endpoint-id vpce-ID
aws ec2 create-route --route-table-id rtb-CLIENT --destination-cidr-block 10.0.2.0/24 --vpc-endpoint-id vpce-ID
```

For traffic that comes in from the internet, associate a route table with the internet gateway (an edge association). Each route in that table must have a subnet CIDR as its destination:

```bash
aws ec2 associate-route-table --route-table-id rtb-EDGE --gateway-id igw-ID
aws ec2 create-route --route-table-id rtb-EDGE --destination-cidr-block 10.0.2.0/24 --vpc-endpoint-id vpce-ID
```

### 5. Delete in order

Delete the routes and the endpoint first, then the endpoint service, then the GWLB, then the target group. An available endpoint keeps its service, and a service keeps its GWLB. After `delete-vpc-endpoints`, the endpoint can stay `deleting` for about two minutes.

## How It Works

- Each GWLB has one node, a hidden instance in its subnet. Each node holds the flow table for its endpoints.
- The GENEVE header carries the AWS options of class `0x0108`: the endpoint ID (type 1), attachment ID 0 (type 2) and a flow cookie (type 3). An appliance that works with an AWS GWLB, such as one that uses `gwlbtun`, reads the same options.
- A flow stays on its appliance while that appliance is healthy. When an appliance becomes unhealthy, new flows go to the healthy appliances.
- GENEVE adds 68 bytes. On an underlay below 1626 bytes (1660 with IPsec), a guest packet larger than the guest MTU minus 68 bytes goes to the appliance as two fragments of one GENEVE datagram. AWS never fragments, because its network carries jumbo frames. To remove the fragments, raise `network.underlay_mtu` on a network that carries 1626 bytes or more.
- A packet larger than 8500 bytes is dropped, as AWS drops it. Only a jumbo underlay gives a guest MTU that large.
- The endpoint state comes from the connection: `pendingAcceptance`, then `pending`, then `available` when the node has checked its path to the endpoint. `rejected` stays until the endpoint is deleted.

## Limits and differences from AWS

- One subnet mapping per GWLB, so one node and one Availability Zone. Cross-zone load balancing is not available.
- No IPv6 (`dualstack`) and no Transit Gateway appliance mode.
- `ReplaceRouteTableAssociation` refuses an edge association with `InvalidParameterValue`. AWS accepts it. Disassociate and associate again.
- A route to an endpoint that is not `available` shows `blackhole` and drops packets.

## Troubleshooting

| Symptom | Cause | Fix |
| --- | --- | --- |
| `create-load-balancer --type gateway` gets `InvalidParameterValue` | The cluster is below feature level 5 | Check the feature level |
| The endpoint stays `pending` | The GWLB node has not yet checked its path to the endpoint | Check that the GWLB is `active` and its node is running |
| Small packets pass and large packets are lost | The appliance drops IPv4 fragments | Let the appliance reassemble fragments, or raise the underlay MTU to 1626 bytes (1660 with IPsec) |
| `DescribeLoadBalancers` shows `active_impaired` | The node cannot reach a gateway or an endpoint on its path | The node repairs the path itself. If the state stays, check the node in the daemon log |
