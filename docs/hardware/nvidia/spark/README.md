---
title: "NVIDIA Spark (GB10)"
seoTitle: "Spinifex on NVIDIA DGX Spark (GB10) — Spinifex Docs"
description: "EC2, EBS, S3, VPC and RDS on one NVIDIA DGX Spark, with the gb10 instance family that gives instances access to the Blackwell GPU on the GB10 superchip."
category: "Reference Architectures"
tags:
  - nvidia
  - gb10
  - dgx-spark
  - edge
  - single-node
  - gpu
resources:
  - title: "Single-Node Install"
    url: "/docs/install"
  - title: "VPC Networking"
    url: "/docs/vpc-networking"
  - title: "Launching Instances"
    url: "/docs/launching-instances"
  - title: "Spark demo workbook (nvidia-spark-spinifex-demo)"
    url: "https://github.com/mulgadc/nvidia-spark-spinifex-demo"
  - title: "NVIDIA DGX Spark"
    url: "https://www.nvidia.com/en-us/products/workstations/dgx-spark/"
sections:
  - overview
  - prerequisites
  - instructions
---

## Overview

The [NVIDIA DGX Spark](https://www.nvidia.com/en-us/products/workstations/dgx-spark/) is a desktop computer built on the GB10 Grace Blackwell superchip. It has 20 Arm cores, a Blackwell GPU on the same chip, and 128 GB of memory that the CPU and the GPU share.

Spinifex is an open-source infrastructure platform that brings core AWS services to bare-metal, edge, and on-prem environments. Installed on a Spark, it turns one box that you own into a small AWS region: EC2, EBS, S3, VPC and RDS, all driven through the AWS APIs. You keep the tools you already use on AWS, such as the `aws` CLI, the SDKs, and Terraform or OpenTofu, and your data and models stay on your hardware, next to the camera or the production line that feeds them. Spinifex also adds the `gb10` instance family, so an EC2 instance can run CUDA workloads on the GPU of the Spark.

This guide installs Spinifex on a Spark, checks the `gb10` family, and ends with a Terraform workbook that deploys a GPU image pipeline on the box.

<p align="center"><img src="../../../../.github/assets/images/nvidia/dgx-spark.png" alt="NVIDIA DGX Spark"></p>
<p align="center"><sub>Photo: <a href="https://commons.wikimedia.org/wiki/File:RTX_50%E7%B3%BB%E6%98%BE%E5%8D%A1%E6%9D%A5%E4%BA%86%EF%BC%81NV%E6%9C%89%E5%93%AA%E4%BA%9B%E5%B9%B2%E8%B4%A7%EF%BC%9F_(2160p_60fps_VP9-128kbit_AAC)-00.18.49.165.png">Wikimedia Commons</a>, <a href="https://creativecommons.org/licenses/by/3.0/">CC BY 3.0</a>, cropped.</sub></p>

### Platform

| Component | Specification |
|---|---|
| **Host** | NVIDIA DGX Spark, GB10 Grace Blackwell superchip |
| **CPU** | 20 Arm cores (10 Cortex-X925, 10 Cortex-A725) |
| **Memory** | 128 GB LPDDR5x, shared by the CPU and the GPU (119 GiB visible to Linux) |
| **GPU** | Blackwell, compute capability 12.1 |
| **Storage** | 1 TB NVMe |
| **Host OS** | DGX OS 7.5.0 (Ubuntu 24.04 arm64), kernel `6.17.0-1022-nvidia`, driver 580.159.03, CUDA 13.0 |
| **Guest OS** | Debian 13 arm64 |
| **Instance types** | `gb10.*` with the GPU, and the Arm EC2 families such as `t4g` and `m7g` (QEMU/KVM, no GPU) |

### Who it is for

A Spark with Spinifex is a box for one operator: one company, on site, at the edge or in a lab. It is not a multi-tenant data-centre node. Every `gb10` instance shares one GPU, its memory, the driver and the host kernel, so read [Shared memory](#shared-memory-the-operators-responsibility) before you launch.

## Architecture

### AWS services exercised

| Service | Role |
|---|---|
| **EC2** | `gb10.*` instances with the GPU, and Arm QEMU/KVM instances, on the same VPC networks |
| **EBS (Viperblock)** | The root volume of every instance, on the host NVMe |
| **S3 (Predastore)** | Single-node object storage |
| **VPC (OVN)** | VPCs, subnets, security groups, Internet gateways, NAT gateways |
| **RDS** | PostgreSQL and MariaDB on `db.t4g` and `db.m7g` classes, with arm64 engine images |
| **ECS** | Container instances of the `gb10` family, with GPU tasks and `awsvpc` task interfaces |
| **EKS** | Managed node groups of the `gb10` family, with the NVIDIA device plugin |

### How the `gb10` family works

The GPU is part of the GB10 superchip. Linux shows it as a PCI device, but it cannot be passed through to a virtual machine, because the GB10 does not support VFIO passthrough, MIG or vGPU.

A `gb10` instance is therefore not a virtual machine. Spinifex runs it with `runc` as a system container:

- systemd runs as PID 1, in its own user, mount, PID and network namespaces.
- The root file system is an EBS volume from Viperblock.
- A veth connects it to the same OVN network as a virtual machine, so security groups, IMDS, cloud-init and SSH keys work as they do for any instance.
- The host NVIDIA driver libraries and device nodes are mounted in from the host CDI specification (`/etc/cdi/nvidia.yaml`).

Do not install an NVIDIA driver in a `gb10` instance, because the instance uses the host driver. The CUDA toolkit and CUDA libraries are fine.

<p align="center">
  <img src="../../../../.github/assets/diagrams/nvidia-spark-gb10.svg" alt="One Spark runs the Spinifex services, gb10 instances as runc system containers with the GPU and the host driver, and t4g instances under QEMU/KVM, all on one OVN network" width="700">
</p>

### Instance sizes

| Type | vCPU | System memory |
|---|---:|---:|
| `gb10.small` | 2 | 2 GiB |
| `gb10.medium` | 2 | 4 GiB |
| `gb10.large` | 2 | 8 GiB |
| `gb10.xlarge` | 4 | 16 GiB |
| `gb10.2xlarge` | 8 | 32 GiB |
| `gb10.4xlarge` | 16 | 64 GiB |

The system memory of an instance is a hard limit. GPU memory is not part of it, as the next section explains.

## Shared memory: the operator's responsibility

**Read this section before you launch a `gb10` instance.**

The CPU and the GPU use the same 128 GB. The size of an instance limits its system memory (`gb10.small` 2 GiB, `gb10.large` 8 GiB), but not its GPU memory. A CUDA allocation is not charged to the instance, and the R580 driver has no GPU memory limit for each instance.

An instance that allocates too much GPU memory can make the whole host stop responding, including the Spinifex control plane, the storage and every other instance. Only a power cycle recovers it.

Follow these rules:

1. **Plan the GPU memory of all models before you launch them.** Write a table with the model, its weight size, the context or batch size, and the total. Add up the totals of all instances.
2. **Keep a margin for the host.** Spinifex, the storage services and the host need memory too. Keep the total of all instances, system memory and GPU memory together, well below the 119 GiB that Linux sees.
3. **Use small and quantized models.** A 4-bit model of a few billion parameters needs a few GB, and a detection model such as YOLO needs less than 1 GB.
4. **Limit each framework.** Set the GPU memory limit of each framework when it has one, for example `--gpu-memory-utilization` in vLLM, or a fixed context size in `llama.cpp` or Ollama.

The [demo workbook](#next-steps-deploy-the-demo-with-terraform) shows a budget for two models.

## Prerequisites

- An NVIDIA DGX Spark running DGX OS 7.
- One wired uplink, attached to a Linux bridge named `br-wan`. See [Host Network Setup](/docs/host-network-setup).
- A range of addresses on your LAN for instances, or a router that gives instances addresses by DHCP. See [External Connectivity Modes](/docs/external-connectivity-modes).

## Instructions

### 1. Install Spinifex

Follow the [Single-Node Install](/docs/install) guide. There are no extra steps for the Spark:

- `setup.sh` detects the GB10 by its PCI ID. It installs `runc` and `nbd-client` and the `gb10` instance unit, loads the `nbd` module, and writes the CDI specification `/etc/cdi/nvidia.yaml` with the NVIDIA Container Toolkit that comes with DGX OS.
- Choose `pool` mode, with a static range or with DHCP from your router. The demo workbook needs `pool` mode.
- `nat` mode also works, but then an instance has no address on your LAN. You reach it from the host through the route in [Host access to instances](/docs/external-connectivity-modes#host-access-to-instances-jumpbox-pattern).

### 2. Verify the `gb10` family

```bash
export AWS_PROFILE=spinifex
aws ec2 describe-instance-types \
  --filters Name=instance-type,Values='gb10.*' \
  --query 'InstanceTypes[].[InstanceType,VCpuInfo.DefaultVCpus,MemoryInfo.SizeInMiB]' \
  --output text
```

```text
gb10.small      2       2048
gb10.medium     2       4096
gb10.large      2       8192
gb10.xlarge     4       16384
gb10.2xlarge    8       32768
gb10.4xlarge    16      65536
```

If the list is empty, the node did not detect the GB10, or `/etc/cdi/nvidia.yaml` is missing. Run `sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml` and restart `spinifex.target`.

### 3. Set up the cluster

Create a VPC, a subnet, a key pair and a security group that allows SSH, as [Setting up your cluster](/docs/setting-up-your-cluster) describes. Then import the Debian 13 arm64 image:

```bash
sudo spx admin images import --name debian-13-arm64
```

### 4. Launch `gb10` instances and a `t4g` instance

```bash
for TYPE in gb10.small gb10.large t4g.small; do
  aws ec2 run-instances \
    --image-id "$AMI" --instance-type "$TYPE" \
    --subnet-id "$SUBNET" --security-group-ids "$SECURITY_GROUP" \
    --key-name "$KEY_NAME" \
    --tag-specifications "ResourceType=instance,Tags=[{Key=Name,Value=$TYPE}]"
done
```

Log in as `debian` and check the size and the GPU:

```bash
nproc
cat /sys/fs/cgroup/memory.max
nvidia-smi --query-gpu=name,driver_version --format=csv,noheader
```

This short CUDA check uses only the driver library that Spinifex mounts in:

```bash
python3 - <<'EOF'
import ctypes
cuda = ctypes.CDLL("libcuda.so.1")
assert cuda.cuInit(0) == 0
dev, major, minor = ctypes.c_int(), ctypes.c_int(), ctypes.c_int()
cuda.cuDeviceGet(ctypes.byref(dev), 0)
name = ctypes.create_string_buffer(100)
cuda.cuDeviceGetName(name, 100, dev)
cuda.cuDeviceGetAttribute(ctypes.byref(major), 75, dev)
cuda.cuDeviceGetAttribute(ctypes.byref(minor), 76, dev)
print(f"{name.value.decode()}, compute capability {major.value}.{minor.value}")
EOF
```

Results on our Spark:

| | `gb10.small` | `gb10.large` | `t4g.small` |
|---|---|---|---|
| `nproc` | 2 | 2 | 2 |
| `memory.max` | 2147483648 (2 GiB) | 8589934592 (8 GiB) | not set (QEMU guest) |
| `nvidia-smi` | `NVIDIA GB10, 580.159.03` | `NVIDIA GB10, 580.159.03` | not installed |
| CUDA check | `NVIDIA GB10, compute capability 12.1` | `NVIDIA GB10, compute capability 12.1` | no `libcuda` |

In a `gb10` instance, `free` shows the host memory, not the limit of the instance. Use `memory.max` instead.

### 5. Limits of a `gb10` instance

- One network interface at launch. You can attach more network interfaces with `AttachNetworkInterface`. Each one shows in the instance as `eth<n>`, where n is the device index.
- The root volume only. You cannot attach another EBS volume.
- `CreateImage` works only when the instance is stopped.
- No GPU memory limit for each instance. See [Shared memory](#shared-memory-the-operators-responsibility).
- Docker, containerd and k3s run in the instance. But `ip netns exec`, `ip -n`, `docker run --privileged` and a nested `systemd-nspawn` fail, because they remount `/sys`. To run a command in another network namespace, use `nsenter --net` instead.

#### Kernel modules

A `gb10` instance uses the host kernel. Docker, k3s and flannel in an instance need kernel modules such as `overlay`, `br_netfilter` and `vxlan`. `setup.sh` writes a fixed list of these modules to `/etc/modules-load.d/spinifex-gb10.conf` and loads them on the host.

An instance cannot load a module with `modprobe`. But an instance can make the host kernel load a network-device module that is not in the list, for example with `ip link add type dummy` or `ip link add type ipip`. Each module that the host loads adds to the attack surface of the host kernel. This is one more reason that a Spark with Spinifex is a box for one operator.

### 6. Run ECS and EKS on `gb10`

ECS container instances and EKS managed node groups can use the `gb10` family. Tasks and pods that ask for a GPU get the GB10 GPU.

Use `gb10.large` or a larger type for real GPU workloads. A model server and the CUDA Python libraries do not fit in the 2 GiB of a `gb10.small`.

#### Build and import the GPU worker images

The published ECS and EKS GPU images are for x86_64 only. On the Spark, build the arm64 GPU images from a Spinifex source checkout, then import them. Each image is 16 GiB. If `/tmp` is small, set `SYSTEM_IMAGE_BUILD_DIR` to a directory on the NVMe.

```bash
make build-system-image IMAGE=ecs-agent-gpu
make build-system-image IMAGE=eks-node-gpu
```

Import each image with the name and tags of its manifest (`scripts/images/ecs-agent-gpu/manifest.conf` and `scripts/images/eks-node-gpu/manifest.conf`):

```bash
sudo spx admin images import \
  --file /tmp/ecs-agent-gpu-image-build/ecs-agent-gpu-ubuntu.raw \
  --distro ubuntu --version 26.04 --arch arm64 --boot-mode uefi \
  --ami-name spinifex-ecs-node-gpu \
  --tag spinifex:managed-by=ecs --tag gpu-vendor=nvidia

sudo spx admin images import \
  --file /tmp/eks-node-gpu-image-build/eks-node-gpu-ubuntu.raw \
  --distro ubuntu --version 26.04 --arch arm64 --boot-mode uefi \
  --ami-name spinifex-eks-node-gpu \
  --tag spinifex:managed-by=eks --tag gpu-vendor=nvidia
```

The build prints the import command with the correct file path. The arm64 images do not install an NVIDIA kernel driver, because a `gb10` instance uses the host driver.

#### ECS

Add `gb10` capacity to a cluster as for any other GPU instance type: use **Provision capacity** in the console, or launch instances from `spinifex-ecs-node-gpu` with the `ecsInstanceRole` instance profile. See [ECS](/docs/ecs).

- Each `gb10` container instance reports one GPU. A task asks for it with a `resourceRequirements` entry of type `GPU` and value `1`.
- An `awsvpc` task gets its own network interface in the subnet of its network configuration, public or private, with its own security groups. A load balancer can target the task address (`targetType: ip`).

#### EKS

Create a managed node group with a `gb10` instance type. Set the disk size to 40 GiB for CUDA workloads. The GPU worker image uses 16 GiB, and the CUDA libraries of a workload need more space.

```bash
aws eks create-nodegroup \
  --cluster-name "$CLUSTER" --nodegroup-name gpu \
  --node-role "$NODE_ROLE_ARN" --subnets "$SUBNET" \
  --instance-types gb10.large --disk-size 40 \
  --scaling-config minSize=1,maxSize=1,desiredSize=1
```

The node group reports the AMI type `AL2023_ARM_64_NVIDIA`, because Spinifex has one GPU worker image for arm64. Spinifex installs the NVIDIA device plugin on the node group.

Each GPU node has the taint `nvidia.com/gpu=present:NoSchedule`. A pod that runs on a GPU node needs a toleration for this taint:

```yaml
spec:
  tolerations:
    - key: nvidia.com/gpu
      operator: Exists
      effect: NoSchedule
  containers:
    - name: cuda
      image: nvidia/cuda:13.0.0-base-ubuntu24.04
      command: ["nvidia-smi"]
      resources:
        limits:
          nvidia.com/gpu: 1
```

The device plugin offers one `nvidia.com/gpu` on each node. Only one pod on a node can ask for it. To share the GPU with more pods on the same node, do not ask for `nvidia.com/gpu` in those pods. Set `runtimeClassName: nvidia` and the environment variable `NVIDIA_VISIBLE_DEVICES=all`, and keep the toleration. The [shared memory rules](#shared-memory-the-operators-responsibility) apply to these pods too.

## Next steps: deploy the demo with Terraform

The [nvidia-spark-spinifex-demo](https://github.com/mulgadc/nvidia-spark-spinifex-demo) workbook uses OpenTofu to deploy an image pipeline on one Spark. It runs a YOLO detection model on a `gb10.small` and a small quantized LLM, served by Ollama, on a `gb10.large`. The LLM describes each scene. RDS PostgreSQL (`db.t4g.micro`) stores the results, an S3 bucket holds the images, and a web app runs on a `t4g.small`.

<p align="center">
  <img src="../../../../.github/assets/diagrams/tf-nvidia-spark-demo.svg" alt="Spark demo: a feeder and the web app's Upload page put images in S3; the vision worker on a gb10.small ingests them, asks the LLM on a gb10.large to describe the scene, and stores the result in RDS; both gb10 instances use the GB10 GPU" width="900">
</p>

A feeder script, which acts like a camera, and the Upload page of the web app put each image in the S3 bucket. The vision worker picks up new images from there. The web app shows each result with a box and a confidence score for each object, links each object to the other images that contain it, and has a chat where you can ask the LLM about the scene.

<p align="center"><img src="../../../../.github/assets/images/nvidia/spark-demo-app.jpg" alt="The Latest page of the demo web app: a grid of street and market photos, each with its scene type, time and the objects found, such as person ×4 and car ×2" width="900"></p>

To deploy it, clone the repository and follow its README.

## What this architecture unlocks

You can run vision and language models next to the camera or the line, on the AWS APIs, and deploy them with the same Terraform you use on AWS.

The managed services sit next to the model. S3 holds the inputs, RDS holds the results, and VPC security groups control the traffic between them, so there is no extra platform to learn.

Each model runs in its own instance, with its own CPU and memory limits, its own root volume and its own security group.

The API surface is the same at the edge and on AWS. The profile that points your tools at the Spark is the one that points them back at AWS, so a workload can move between the two.
