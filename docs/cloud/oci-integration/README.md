---
title: "Oracle Cloud Infrastructure (OCI)"
seoTitle: "Run Spinifex on Oracle Cloud Infrastructure — Spinifex Docs"
description: "Deploy Spinifex on Oracle Cloud Infrastructure end to end with Terraform, on one node or three, and give guests real public addresses through OCI's own API."
category: "Cloud Install"
tags:
  - install
  - oci
  - oracle cloud
  - terraform
  - cluster
resources:
  - title: "OCI Architecture and Operations"
    url: "/docs/oci-architecture"
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
  - title: "Host Firewall"
    url: "/docs/host-firewall"
  - title: "Spinifex Repository"
    url: "https://github.com/mulgadc/spinifex"
---

# Running Spinifex on Oracle Cloud Infrastructure

> Run the AWS surface (EC2, EBS, S3, VPC) inside your own OCI tenancy, with guests that get real, publicly reachable addresses through OCI's API.

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [1. Clone the Spinifex repository](#1-clone-the-spinifex-repository)
- [2. OCI Credentials for Spinifex](#2-oci-credentials-for-spinifex)
  - [2.1 Instance principal (preferred)](#21-instance-principal-preferred)
  - [2.2 Advanced: OCI IAM user with scoped permissions](#22-advanced-oci-iam-user-with-scoped-permissions)
- [3. Choose deployment method](#3-choose-deployment-method)
- [4. Write your Terraform inputs](#4-write-your-terraform-inputs)
- [5. Deploy](#5-deploy)
- [6. Check it worked](#6-check-it-worked)
- [7. Obtain AWS credentials](#7-obtain-aws-credentials)
- [8. Set up your cluster](#8-set-up-your-cluster)
- [Harden it before production](#harden-it-before-production)
- [Next steps](#next-steps)
- [Removing the deployment](#removing-the-deployment)
- [EBS on OCI Block Volumes](#ebs-on-oci-block-volumes)
- [Testing the OCI Block Volumes provider live](#testing-the-oci-block-volumes-provider-live)
- [Troubleshooting](#troubleshooting)

---

## Overview

Spinifex is an open-source infrastructure platform that brings core AWS services to bare-metal, edge, and on-prem environments. It serves the EC2, EBS, S3, VPC, IAM and STS APIs over a SigV4 endpoint of your own, so the AWS CLI, the AWS SDKs and the AWS Terraform provider all work against it unmodified. Nothing a tenant has written has to be rewritten to run on it.

This guide installs Spinifex on Oracle Cloud Infrastructure, on one instance or three, with guests that get real public addresses from OCI's own pool. The install is the same product you would put on your own servers, so [Single-Node Install](/docs/install) and [Multi-Node Install](/docs/install-multi-node) describe the same formation, storage and networking. What differs here is the layer underneath, because a VCN is not an Ethernet segment and public addresses come from an API rather than a range you choose.

**Why run it on OCI:**

- **Cost.** OCI prices compute and block storage below the large US clouds, and one Spinifex node serves a tenant's whole fleet as QEMU guests on hardware you are billed for once.
- **Egress.** Oracle's outbound-transfer allowance and per-GB rate are far cheaper than the majors, and guest-to-guest traffic rides the private plane, where it is not billed as internet egress at all.
- **Portability.** Your tenants code against Spinifex, not against OCI, so the same workloads move to your own rack or an edge site later as a deployment decision rather than a rewrite.
- **Real public addresses.** Spinifex registers each guest's address with OCI, so a guest is reachable on the internet rather than hidden behind a shared NAT.

**What gets installed**, on every node:

- Spinifex daemon and CLI
- QEMU/KVM for guests
- OVN and Open vSwitch for VPC networking
- [Predastore](https://github.com/mulgadc/predastore), S3-compatible object storage
- [Viperblock](https://github.com/mulgadc/viperblock), EBS-compatible block storage
- The OCI public-address allocator, which is the one component specific to this platform

Nodes run **Ubuntu 26.04**, resolved at plan time as the newest Canonical platform image for your shape and region. Oracle Linux support as the host OS to run Spinifex is under active development.

**Terraform creates the OCI infrastructure:** the VCN, block volumes and both VNICs per node. The `validate-topology.sh` driver then waits for cloud-init, installs Spinifex, forms the cluster, configures the allocator and verifies it. That separation matters when a run needs to resume after a host-side failure.

What sits underneath is in [Architecture and Operations](oci-architecture/README.md), which also carries the IAM policy, the quotas, every variable and the troubleshooting.

## Prerequisites

|                                            |                                                                                                                                                                                            |
| ------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| **An OCI compartment OCID**                | This deploys into a compartment that already exists. Creating one needs tenancy-root rights the API user must not have                                                                     |
| **OCI credentials in `~/.oci/config`**     | For Terraform, to build the infrastructure. `oci setup config` writes one, or write it by hand                                                                                             |
| **A runtime credential for the nodes**     | Separate from the above, and the subject of step 2: either an instance principal or a scoped API key. Without one a node comes up healthy and still cannot give any guest a public address |
| **Terraform or OpenTofu, `git`, Python 3** | On your workstation. The Python helper is standard library only, so there is nothing to `pip install`                                                                                      |

Check two quotas before you start, because both refuse at apply time rather than at plan time. **Reserved public IPs** are capped at 50 per region across the whole tenancy, and the **compute limit for your shape** starts at zero for bare metal on many new tenancies. [Quotas](oci-architecture/README.md#quotas) has the commands.

An instance-principal deployment also needs capacity for **one additional OCI Dynamic Group**. Dynamic Groups are tenancy-wide Identity objects; the first-run command creates one named `<deployment_name>-nodes` and its policy.

For the workstation (Linux, MacOS, Windows [WSL]) that will be used to deploy Spinifex on OCI the following prerequisites are required.

### OCI CLI tool

Ensure the `oci` CLI tool is pre-installed. Follow the install guide at: [https://docs.oracle.com/en-us/iaas/Content/API/Concepts/cliconcepts.htm](https://docs.oracle.com/en-us/iaas/Content/API/Concepts/cliconcepts.htm)

Once installed configure your OCI credentials (~/.oci/config) which will be used in later steps in the installation tutorial.

`oci setup config`

That writes a `[DEFAULT]` profile, which every command below reads with no flag. **If your config holds named profiles instead, name the one to use once:**

```sh
export OCI_CLI_PROFILE=my-profile
```

The driver also accepts explicit `--oci-profile` and `--identity-oci-profile` arguments. Prefer those in the commands below when using named profiles: they make the infrastructure profile and tenancy-admin identity profile unambiguous.

### OCI Compartment

Now set `$CID` to the compartment you are deploying into. It is used throughout this guide and again as `compartment_ocid` in step 4, so set it once and keep the same shell.

Which OCID to use depends on how your tenancy is laid out.

**A tenancy with compartments in it.** List compartments in OCI and pick one where to deploy Spinifex. The OCID is in the `id` column:

```sh
oci iam compartment list --compartment-id-in-subtree true --access-level ACCESSIBLE --all \
    --query 'data[?"lifecycle-state"==`ACTIVE`].{name:name,id:id}' --output table
```

**A tenancy with nothing but the root.** The command above will return nothing, which is correct rather than broken: it lists the children of your tenancy and never the tenancy itself. To deploy into the root by using the tenancy OCID, which is the `tenancy=` line of your `~/.oci/config`, or ask the CLI for it:

```sh
oci iam availability-domain list --query 'data[0]."compartment-id"' --raw-output
```

Next, specify your tenancy as `CID`:

```sh
export CID="ocid1.compartment.oc1..xxx"
```

Confirm the credential and the compartment together:

```sh
oci compute shape list --compartment-id $CID
```

Expected output to confirm API key and compartment works as expected:

```json
{
  "data": [
    {
      "baseline-ocpu-utilizations": null,
      "billing-type": "PAID",
      ...
    }
  ]
}
```

### Install Terraform / OpenTofu

The next prerequisite is to install Terraform or OpenTofu to deploy the Spinifex stack on OCI.

- Terraform - [https://developer.hashicorp.com/terraform/install](https://developer.hashicorp.com/terraform/install)
- OpenTofu - [https://opentofu.org/docs/intro/install/](https://opentofu.org/docs/intro/install/)

The deployment scripts of Spinifex will automatically detect to use Terraform or OpenTofu depending what is setup in your environment.

## Instructions

## 1. Clone the Spinifex repository

To begin the deployment of Spinifex on OCI deploy the repository:

```bash
git clone https://github.com/mulgadc/spinifex.git
cd spinifex/scripts/terraform/oci-spx
```

> [!NOTE]
> **To deploy the development branch instead of the release**, add `git switch dev` before the `cd`, and pass `--channel dev` in step 5. The two choose different things: the branch chooses the Terraform and the deploy driver, and `--channel` chooses which Spinifex build lands on the nodes. Use the release for anything you intend to keep.

Then make a new SSH keypair the deploy installs on every Spinifex node which you can login with:

```bash
ssh-keygen -t ed25519 -f ~/.ssh/oci-spx -N '' -C spinifex-oci
```

Terraform reads your OCI credential from `~/.oci/config` which is a prerequisites step above, taking the tenancy, the user, the fingerprint, the key and **the region** from the profile. A config holding a single `[DEFAULT]` profile, which is what `oci setup config` writes, needs nothing further.

Optionally with more than one profile you can define one using the environment variable `OCI_CLI_PROFILE`

```bash
export OCI_CLI_PROFILE=customprofile
```

## 2. OCI Credentials for Spinifex

Spinifex calls the OCI API at runtime to register each guest's public address, so every node needs a credential that can manage private and public IPs in your compartment.

There are two ways to provide OCI API access to Spinifex, and they differ in who has to authorise them rather than in what Spinifex is allowed to do. Both grant [the same four network permissions](oci-architecture/README.md#the-iam-policy), plus the two volume grants in [IAM policy](#iam-policy) when EBS uses `ocibsd`, which is the default.

|                    | [2.1 Instance principal](#21-instance-principal-preferred) | [2.2 OCI IAM user](#22-advanced-oci-iam-user-with-scoped-permissions) |
| ------------------ | ---------------------------------------------------------- | ------------------------------------------------------------ |
| **Key material**   | None. Each node authenticates as itself                    | A private key on every node, at `/etc/spinifex/oci/`         |
| **Who can set up** | A tenancy admin, once per tenancy                          | Anyone with identity rights in the tenancy                   |
| **Rotation**       | Nothing to rotate                                          | Yours to rotate and redistribute                             |
| **What you set**   | Pass `--instance-principal`; add `--setup-instance-principal` on the first deployment | Nothing extra; step 5 installs the key for you |

**Use 2.1 if you are a tenancy admin.** It is the better of the two because there is no key to leak, rotate or forget about, and a replaced node needs no handoff. Use 2.2 when your compartment was allocated to you inside someone else's tenancy, which is the common case and the reason 2.2 exists at all.

Both routes below need `$CID` from the prerequisites step, so confirm it is still set in this shell:

```bash
echo "${CID:?set it as shown under OCI CLI tool}"
```

Choose one authentication method below. The deployment commands in step 5 make the choice explicit.

### 2.1 Instance principal (preferred)

Each node authenticates with the certificate its own metadata service serves at `/opc/v2/identity/cert.pem`, so no key is written to a host. Authorising that needs a Dynamic Group and policy, both of which are tenancy-root resources.

The deployment command in [step 5](#5-deploy) creates these resources on a first run when given `--setup-instance-principal`. It needs a tenancy-admin profile for that one action; later deployments use the existing group with `--instance-principal` only.

The Dynamic Group matches the target compartment, so it covers replacement nodes automatically. Its independent Terraform state is stored in `.identity/`; retain that directory until the Dynamic Group and policy are intentionally removed.

> [!WARNING]
> A tenancy at its Dynamic Group object limit rejects the first-run command with `DynamicResourceGroups` quota errors. Free capacity or request a quota increase before retrying; do not delete an unfamiliar Dynamic Group.

### 2.2 Advanced: OCI IAM user with scoped permissions

This route creates a dedicated OCI user holding only the permissions Spinifex needs, and installs its key on each node. It needs identity rights in the tenancy but no tenancy-root rights, so it works in an allocated compartment.

Skip this section if you have enabled the instance principal authentication path.

#### Generate the key

```bash
openssl genrsa -out ~/.oci/oci_api_key_spx.pem 2048
chmod 600 ~/.oci/oci_api_key_spx.pem
openssl rsa -pubout -in ~/.oci/oci_api_key_spx.pem -out ~/.oci/oci_api_key_spx_public.pem
openssl rsa -pubout -outform DER -in ~/.oci/oci_api_key_spx.pem | openssl md5 -c
```

The last command prints the **fingerprint**, which is how OCI names a key everywhere it refers to one. Keep it; you need it in the config file at the end of this step.

#### Create a user and a group for it

Both of these are identity resources, so they are created in the tenancy rather than in your compartment. This step requires the prerequisite `oci` CLI tool to be installed and configured with an API scope that includes creating new user accounts and groups.

Replace `admin@yourdomain.com` with your administrator email which will be linked to the new OCI user account.

```bash
export ADMIN_EMAIL=admin@yourdomain.com

USER_OCID=$(oci iam user create --name spinifex-allocator \
    --email $ADMIN_EMAIL \
    --description "Spinifex external-address allocator" \
    --query 'data.id' --raw-output)

GROUP_OCID=$(oci iam group create --name SpinifexOperators \
    --description "May manage the private and public IPs behind Spinifex external addresses" \
    --query 'data.id' --raw-output)

oci iam group add-user --group-id "$GROUP_OCID" --user-id "$USER_OCID"
```

On success the output will include:

```json
{
  "data": {
    "compartment-id": "ocid1.tenancy.oc1..xxx",
    "group-id": "ocid1.group.oc1..xxx",
    "id": "ocid1.groupmembership.oc1..axxx",
    "inactive-status": null,
    "lifecycle-state": "ACTIVE",
    "time-created": "2026-10-05T19:39:48.478000+00:00",
    "user-id": "ocid1.user.oc1..xxx"
  }
}
```

An email will be sent to the designated `$ADMIN_EMAIL` defined, you are required to click the "Activate Your Account" link to fully activate the new account in OCI.

> [!NOTE]
> **If these fail with `NotAuthorizedOrNotFound`, you do not have identity rights in the tenancy**, which is normal when someone allocated you a compartment inside theirs. Ask whoever owns the tenancy to grant you the required permissions.

#### Grant the group its six permissions

The first four statements authorise the [twelve network operations](oci-architecture/README.md#the-iam-policy) that the address allocator calls.
The last two let the `ocibsd` EBS provider manage block volumes and attach them to the node.
This attaches the policy to `$CID`, the compartment you are deploying into.

```bash
oci iam policy create --compartment-id "$CID" --name SpinifexOperators \
    --description "Spinifex external-address allocation" \
    --statements '[
      "Allow group SpinifexOperators to use vnics in compartment id '"$CID"'",
      "Allow group SpinifexOperators to manage private-ips in compartment id '"$CID"'",
      "Allow group SpinifexOperators to manage public-ips in compartment id '"$CID"'",
      "Allow group SpinifexOperators to use subnets in compartment id '"$CID"'",
      "Allow group SpinifexOperators to manage volume-family in compartment id '"$CID"'",
      "Allow group SpinifexOperators to use instances in compartment id '"$CID"'"
    ]'
```

> [!NOTE]
> **If this fails with `NotAuthorizedOrNotFound`, confirm `$CID` is the compartment you are deploying into.** It is a `ocid1.compartment.oc1..` OCID, or your tenancy OCID if you deploy into the root compartment. An identity-domain OCID is a different resource and will not work here.

Without the last two statements, `spx admin init` stops, because EBS uses the `ocibsd` provider by default.

#### Upload the public key to that user

```bash
oci iam user api-key upload --user-id "$USER_OCID" \
    --key-file ~/.oci/oci_api_key_spx_public.pem
```

This will output:

```json
{
  "data": {
    "fingerprint": "xxx",
    "inactive-status": null,
    "key-id": "ocid1.tenancy.oc1..xxx",
    "key-value": "-----BEGIN PUBLIC KEY-----xxxx-----END PUBLIC KEY-----",
    "lifecycle-state": "ACTIVE",
    "time-created": "2026-10-05T19:51:58.843000+00:00",
    "user-id": "ocid1.user.oc1..axxx"
  },
  "etag": "xxx"
}
```

#### Write the profile and prove it works

The Spinifex nodes authenticate with an OCI SDK config under the profile name `spinifex`. Write that profile on your workstation first, because it is both what the nodes get and the only way to test the credential before a deployment depends on it:

```ini
# ~/.oci/config
[spinifex]
user=<the USER_OCID from above>
fingerprint=<the fingerprint from above>
tenancy=<your tenancy OCID, the same one your DEFAULT profile uses>
region=<your region, e.g. ap-sydney-1>
key_file=~/.oci/oci_api_key_spx.pem
```

Then confirm the key, the user, the group and the policy all line up. This call needs exactly the `public-ips` grant above, so it fails in the same way a node would:

```bash
oci network public-ip list --compartment-id "$CID" --scope REGION --all --profile spinifex
```

An empty response is a pass, because the permission is what is being tested rather than the contents. `NotAuthorizedOrNotFound` means the policy is not in force: check that the statements name the compartment by `compartment id`, and that the user is actually in the group.

**Do this before step 5.** confirm the new OCI account can correctly authenticate and issue the required API calls for Spinifex to function correctly once installed.

> [!WARNING]
> **Do not set `OCI_CLI_PROFILE=spinifex`.** That variable chooses the profile **Terraform** builds the infrastructure with, and this one cannot: creating a VCN, a subnet and instances is far outside the four grants above, so the apply fails on the first resource. The nodes find the `spinifex` profile by name without being told.

#### Validate deployment

Prior to running the Terraform scripts to deploy Spinifex, verify the OCI configuration and environment is correctly setup:

```bash
./spx-oci-config.sh --dry-run ~/.ssh/oci-spx
```

Expected output:

```text
[spx-oci-config] credential: the [spinifex] profile in ~/.oci/config
[spx-oci-config] user: ocid1.user.oc1..aaaa...
[spx-oci-config] fingerprint: a1:b2:...
[spx-oci-config] region: ap-sydney-1
[spx-oci-config] would write /etc/spinifex/oci/config and /etc/spinifex/oci/oci_api_key.pem as 0640 root:spinifex on: (no hosts given)
```

Step 5 runs this script for real, over SSH, once the nodes are formed. Those two files are what the allocator authenticates with, and the `spinifex` profile name in the second one is what it looks for.

**The `credential:` line is the one to check.** It has to name the `[spinifex]` profile. If instead it prints two `WARNING:` lines about falling back to "the credential Terraform builds with", the profile was not found and your nodes would get your full-access credential rather than the scoped one you just made.

## 3. Choose deployment method

Choose how to deploy Spinifex on OCI, either as a single node, or at minimum a three node cluster for added resiliency and redundancy.

|                                | Single node                                  | Three nodes                                                                                     |
| ------------------------------ | -------------------------------------------- | ----------------------------------------------------------------------------------------------- |
| **`node_count`**               | `1`                                          | `3`                                                                                             |
| **Survives losing a node**     | No                                           | Yes. NATS keeps quorum, predastore RS(2,1) keeps the data readable, the OVN raft keeps a leader |
| **Public addresses available** | 64                                           | 192, three VNICs' worth, still bounded by the regional quota                                    |
| **Fault domains**              | One                                          | Three, one per node, chosen by Terraform                                                        |
| **Use it for**                 | Evaluation, a lab, an edge site with one box | Production. Multi-node resiliency                                                               |

## 4. Write your Terraform inputs

The driver supplies safe defaults for each topology. For a first deployment, provide only the target compartment; add the optional overrides after the cluster works.

Recommended compute shapes for a VM deployment:

- `VM.Standard.E6.Flex` - Higher performance, 5th Gen AMD EPYC processor
- `VM.Standard.E5.Flex` - Base-line performance, 4th Gen AMD EPYC processor

Recommended bare metal shapes, preferred for large-scale production workloads:

- `BM.Standard.E5.192` - 192 OCPU / 2304 GB RAM. Higher performance, 4th Gen AMD EPYC processor
- `BM.Standard3.64` - 64 OCPU / 1024 GB RAM. Baseline, Intel Xeon Platinum 8358
- `BM.Standard.E2.64` - 64 OCPU / 512 GB RAM. Legacy, 1st Gen AMD EPYC processor

```bash
cat > terraform.auto.tfvars <<EOF
# Existing OCI compartment where every POC resource is created. Required.
compartment_ocid = "$CID"

# Number of Spinifex nodes. Keep this aligned with --topology: 1 for vm-single
# or bm, and 3 for vm-multi. Omit it to use the topology's default.
node_count = 3

# OCI Flex VM shape. Use a fixed BM.* shape for a bare-metal deployment.
compute_shape = "VM.Standard.E6.Flex"

# CPU allocation per Flex VM, measured in OCI OCPUs (one OCPU is two vCPUs).
# Ignored by fixed-shape bare-metal instances.
compute_ocpus = 8

# Memory allocation per Flex VM in GiB. Ignored by fixed-shape bare-metal instances.
compute_memory_in_gbs = 32

# Persistent block-volume capacity, in GiB, mounted as /var/lib/spinifex on each node.
data_volume_size_in_gbs = 1024

# Block-volume performance setting, in VPUs per GiB. Higher values cost more and
# provide more IOPS. Consult OCI volume-performance limits before increasing it.
data_volume_vpus_per_gb = 60

# OCI authentication mode used by the Spinifex public-IP allocator. "adopt" means
# the Dynamic Group and policy already exist. The driver's --instance-principal
# flag enforces this mode; do not set this to "create" in a normal deployment state.
# For the API-key route in section 2.2, set "off" or remove this line. With "adopt"
# the driver does not run the credential hook.
instance_principal = "adopt"

# OCI security-list sources allowed to reach the public subnet. These rules also
# affect guests with public OCI addresses, so keep 0.0.0.0/0 for a public POC and
# use the Spinifex host firewall to restrict node SSH/console access instead.
node_client_cidr_allow_list = ["0.0.0.0/0"]
EOF
```

The heredoc delimiter is unquoted, which is what lets `$CID` expand from the variable you exported in step 2. Check the file rather than assume, because a literal `$CID` in there fails at plan time with an unhelpful message about an invalid OCID:

```bash
grep compartment_ocid terraform.auto.tfvars
```

`--topology vm-single`, `vm-multi`, and `bm` select the default node count and compute shape. Values in `terraform.auto.tfvars` intentionally override those defaults. `compute_ocpus` and `compute_memory_in_gbs` size a VM flex shape and are ignored on a fixed bare-metal one.

[Every Terraform variable](oci-architecture/README.md#every-terraform-variable) has the full list.

> [!NOTE]
> **Leave `node_client_cidr_allow_list` at its `0.0.0.0/0` default for now.** It is an OCI security-list rule covering the whole public subnet, and your guests' public addresses cross it too, so narrowing it to your own address cuts internet access to every guest rather than just to the node. [Harden it before production](#harden-it-before-production) locks the node down in the layer that can tell the two apart.

## 5. Deploy

Choose `vm-single` for an evaluation, `vm-multi` for the recommended three-node cluster, or `bm` for a bare-metal host.

### First instance-principal deployment

This command creates the tenancy-wide Dynamic Group/policy, provisions the OCI infrastructure, installs Spinifex, forms the cluster, configures OCI public addressing and verifies the allocator:

```bash
./validate-topology.sh \
    --topology vm-multi \
    --instance-principal \
    --setup-instance-principal \
    --oci-profile <compartment-deployer-profile> \
    --identity-oci-profile <tenancy-admin-profile> \
    --ssh-public-key ~/.ssh/oci-spx.pub \
    --ssh-private-key ~/.ssh/oci-spx \
    --skip-workload \
    --keep
```

If one profile has both tenancy and compartment permissions, use its name for both profile arguments. `--keep` leaves the POC running when validation completes.

### Later instance-principal deployments

After the Dynamic Group and policy exist, omit `--setup-instance-principal`:

```bash
./validate-topology.sh \
    --topology vm-multi \
    --instance-principal \
    --oci-profile <compartment-deployer-profile> \
    --ssh-public-key ~/.ssh/oci-spx.pub \
    --ssh-private-key ~/.ssh/oci-spx \
    --skip-workload \
    --keep
```

### Advanced: OCI API-key deployment

For the API-key path from [section 2.2](#22-advanced-oci-iam-user-with-scoped-permissions), use the credential hook instead of `--instance-principal`:

```bash
./validate-topology.sh \
    --topology vm-multi \
    --oci-profile <compartment-deployer-profile> \
    --credential-hook ./spx-oci-config.sh \
    --ssh-public-key ~/.ssh/oci-spx.pub \
    --ssh-private-key ~/.ssh/oci-spx \
    --skip-workload \
    --keep
```

### Install Spinifex on existing OCI infrastructure

Use this path when your team has already applied the [Terraform-only OCI configuration](https://github.com/mulgadc/spinifex/blob/main/scripts/terraform/oci-spx/README.md) and wants the validation driver to install and verify Spinifex without creating, changing, or destroying the OCI infrastructure.

The Terraform apply must have produced its normal `hosts_file`, `compute_shape`, and `instance_principal` outputs. Its default local state file is `scripts/terraform/oci-spx/terraform.tfstate`.

For existing infrastructure that uses an already-created instance principal (`instance_principal = "adopt"` in the Terraform inputs), run:

```bash
./validate-topology.sh \
    --topology vm-multi \
    --existing-state-file "$PWD/terraform.tfstate" \
    --instance-principal \
    --oci-profile <compartment-deployer-profile> \
    --ssh-public-key ~/.ssh/oci-spx.pub \
    --ssh-private-key ~/.ssh/oci-spx \
    --skip-workload
```

If the Dynamic Group and policy do not exist yet, add `--setup-instance-principal` and `--identity-oci-profile <tenancy-admin-profile>` to that command. The driver creates only those identity resources; it still leaves the existing OCI infrastructure untouched.

For existing infrastructure using the API-key path (`instance_principal = "off"`), use the credential hook instead:

```bash
./validate-topology.sh \
    --topology vm-multi \
    --existing-state-file "$PWD/terraform.tfstate" \
    --oci-profile <compartment-deployer-profile> \
    --credential-hook ./spx-oci-config.sh \
    --ssh-public-key ~/.ssh/oci-spx.pub \
    --ssh-private-key ~/.ssh/oci-spx \
    --skip-workload
```

`--existing-state-file` puts the driver in existing-infrastructure mode: Terraform apply and destroy are skipped, and the hosts are always kept. Pass `--existing-hosts-file /path/to/hosts` instead when Terraform state is unavailable; the file must contain one public SSH IP address per line.
A hosts file works only with `--ebs-provider viperblockd`, because `ocibsd` reads the compartment and availability domain from the Terraform state. With a hosts file, explicitly pass either `--instance-principal` or `--credential-hook` because the driver cannot infer the credential mode.

| Argument            | What to pass                                                                                                                                                                                                                            |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--topology`        | `vm-single` for one VM, `vm-multi` for three, `bm` for one bare-metal host. Required, with no default, so a command cannot be aimed at the wrong one by omission. It supplies a shape and node count only where your tfvars is silent |
| `--instance-principal` | Authenticate Spinifex nodes through their OCI instance identity. This is the recommended route. |
| `--setup-instance-principal` | First deployment only: create the tenancy-wide Dynamic Group and policy. Needs `--identity-oci-profile` when the tenancy admin uses a different profile. |
| `--channel`         | Nothing, normally. It defaults to `latest`, the published release. Pass `dev` to install the newest pre-release instead, or `--version <tag>` to pin an exact build                                                                     |
| `--credential-hook` | `./spx-oci-config.sh`, which installs the step 2.2 credential on every node. Do not pass it with `--instance-principal`, because there is then no key to install. |
| `--skip-workload`   | Stop once the cluster is verified. Drop it and the driver also runs the published Terraform workbooks on the node, which launches real guests on public addresses and tears each one down again                                         |
| `--keep`            | **This is what makes it a deployment rather than a test.** Without it the driver destroys everything at the end, which is right for CI and testing a deployment                                                                         |

**Your `terraform.auto.tfvars` outranks the topology**, so `--topology bm` with `compute_shape = "BM.Standard.E5.192"` in that file deploys on that shape.

Add `--dry-run` to print the plan and change nothing.

### Reinstall Spinifex on a deployment

To put a new build on a deployment, run the same command with `--reinstall` added.
For a build of your own checkout, run `make distro-amd64` at the repository root, and add `--distro ../../../dist/spinifex-<version>-linux-amd64.tar.gz --setup-sh ../../../scripts/setup.sh`.

The driver keeps a formed cluster.
Before it changes a host, it asks each node whether `spx admin init` has run on it.
When every node answers yes, it does not form the cluster again, and it keeps the OVN configuration of each node.
When no node answers yes, it installs and forms a new cluster.
The [Troubleshooting](#troubleshooting) section tells you what to do when it stops before it changes a host.

> [!NOTE]
> **If `--channel dev` fails to download, pass a tag instead.** `dev` is the one channel that resolves through an unauthenticated GitHub API call, so it can be rate-limited by Github. Take the newest tag from the [releases page](https://github.com/mulgadc/spinifex/releases) and swap `--channel dev` for `--version <tag>`, which resolves by redirect and cannot trip the same limit. A tag is also what to use for a repeatable deployment, where you want the build pinned rather than current.

## 6. Check it worked

For an instance-principal deployment, the decisive lines on **each node** are:

```text
ocinet resolved the external VNIC from its interface
ocinet credential authorised to allocate
OCI allocator ready
```

`ocinet credential authorised to allocate` is the line to look for, and it is the line the driver waits for in the `spinifex-daemon` journal.
It proves that the node authenticated to OCI and holds each permission an allocation needs, which is what allows a guest to receive a public address.

`running the credential hook` is `spx-oci-config.sh`, and its own output is captured rather than printed. If the deploy stops there, read `credential-hook.log` in the state directory the driver names at startup — its `credential:` line says which credential went onto the nodes. On the instance-principal route those two lines are absent, because there is no handoff to make.

### Access the Spinifex node

Near its end, the deploy prints the command to get in (`ssh in with:`), so you can paste it straight back. The addresses are also on disk, one per line, which is what to read from a script:

```bash
cat .validate-vm-multi/hosts

ssh -i ~/.ssh/oci-spx ubuntu@"$(head -1 .validate-vm-multi/hosts)"
```

Replace `vm-multi` with the topology you deployed. The first address is the node the cluster formed on. For a three-node cluster, verify membership directly:

```bash
ssh -i ~/.ssh/oci-spx ubuntu@"$(head -1 .validate-vm-multi/hosts)" \
  'sudo spx get nodes'
```

Expect three nodes with `Ready` status.

## 7. Obtain AWS credentials

The driver can display the AWS access key and secret generated on node 1. Run this **locally and interactively** after a kept instance-principal deployment:

```bash
./validate-topology.sh \
  --topology vm-multi \
  --instance-principal \
  --oci-profile <compartment-deployer-profile> \
  --ssh-public-key ~/.ssh/oci-spx.pub \
  --ssh-private-key ~/.ssh/oci-spx \
  --skip-workload \
  --keep \
  --show-aws-credentials
```

This safely resumes the deployment workflow: it checks the existing OCI infrastructure and cluster, then prints node 1's `~/.aws/credentials` to your terminal after all nodes are Ready. Do **not** include `--setup-instance-principal` here; the Dynamic Group/policy already exists.

> [!WARNING]
> `--show-aws-credentials` reveals an AWS secret. Do not use it in CI, redirect its output, or paste the credentials into chat, tickets, source control, or logs.

The output has this shape:

```ini
[spinifex]
aws_access_key_id     = <access-key>
aws_secret_access_key = <secret-key>
```

Use the displayed values to sign into the console at:

```bash
echo "https://$(head -1 .validate-vm-multi/hosts):3000/"
```

Replace `vm-multi` if you deployed another topology. The console uses the same access key and secret shown by the deployment command.

To call the AWS surface from node 1, its generated `[spinifex]` AWS profile is already available:

```bash
ssh -i ~/.ssh/oci-spx ubuntu@"$(head -1 .validate-vm-multi/hosts)" \
  'export AWS_PROFILE=spinifex; aws ec2 describe-instance-types'
```

If this returns a list of available instance types, your installation is working.

<p align="center">
  <img src="../../../.github/assets/dashboard.webp" alt="Spinifex Web UI" width="900">
</p>


**Congratulations! Spinifex is installed.**

## 8. Set up your cluster

Spinifex is running, but it holds nothing yet — no machine images, no networks, no instances.

Continue to [Setting Up Your Cluster](/docs/setting-up-your-cluster) to import an AMI, create an SSH key pair, create a VPC with a public subnet, and launch your first instance.

## Harden it before production

The deployment comes up usable, not locked down. Three layers filter traffic here and the first job is telling them apart, which [Firewalls, in all three layers](oci-architecture/README.md#firewalls-in-all-three-layers) does in full. The short version:

**1. Arm the Spinifex host firewall.** It is installed but not armed on this path. Arming it gives you the proper policy: the public plane open, the cluster plane scoped to peers only, and SSH scoped to a list you own.

```bash
# On every node.
sudo env SETUP_STAGES=firewall /usr/local/share/spinifex/setup.sh --firewall on
```

**2. Narrow SSH.** It is open to the world until you do, which comes from the Ubuntu image's own rules rather than from ours. Edit the one file the installer creates and never overwrites:

```bash
# /etc/spinifex/firewall/custom.nft
define trusted_ssh_peers = { 203.0.113.10/32 }
```

```bash
sudo nft -c -f /etc/spinifex/firewall/spinifex.nft     # check, then apply
sudo /usr/local/lib/spinifex/spinifex-firewall-apply
```

**3. Decide about the console on port 3000.** The S3 gate (8443) and the AWS gateway (9999) are the product's public surface and should stay public. The web console need not be.

**Leave the OCI security list open.** Guest public addresses cross it, so narrowing `node_client_cidr_allow_list` breaks your tenants instead of protecting the node. The host firewall above is the layer that can tell a node's listener from a guest's.

Full detail, including which port serves what and why forming a cluster starts by turning the policy off, is in [Host Firewall](/docs/host-firewall).

## Next steps

**Set up your cluster.** It is running but holds nothing yet: no images, no networks, no instances. [Setting Up Your Cluster](/docs/setting-up-your-cluster) imports an AMI, creates a key pair and a VPC, and launches your first instance.

**Run your existing Terraform against it.** Everything above builds infrastructure _on_ OCI with the OCI provider. From here you use the **AWS** provider, unmodified from the registry, pointed at your own cluster. Your `aws_vpc`, `aws_instance`, `aws_db_instance`, `aws_ecs_service` and `aws_eks_cluster` resources stay as they are in git. Three things differ, and only three:

```hcl
provider "aws" {
  region     = "ap-southeast-2"
  access_key = var.access_key
  secret_key = var.secret_key

  endpoints {
    ec2 = var.spinifex_endpoint      # https://<node private IP>:9999
    s3  = var.predastore_endpoint    # https://<node private IP>:8443
    iam = var.spinifex_endpoint
    sts = var.spinifex_endpoint
  }

  s3_use_path_style       = true
  skip_metadata_api_check = true
  skip_region_validation  = true
}
```

> **Use the node's private address, not its public one.** The node certificate carries no SAN for the public address, because that address is never on the wire: OCI NATs it to a private one. A call to `https://<public IP>:9999` fails TLS verification with _hostname doesn't match_. Run Terraform from a node, or from anything else inside the VCN.

The [Terraform workbooks](../../terraform-workbooks/nginx-alb/README.md) we ship are the worked examples. `e2e-cloudvendor-nightly` runs them on a single VM, on three VMs and on bare metal, publishing a table per topology on its own run page, so read that for the build you are installing.

**Oracle Linux guests.** Four Oracle Linux images are in the catalog, so you can run the distro your Oracle support contract covers:

```bash
sudo spx admin images import --name oracle-10.1-x86_64 --config /etc/spinifex/spinifex.toml
```

The four are `oracle-10.1-x86_64`, `oracle-10.1-arm64`, `oracle-9.8-x86_64` and `oracle-9.8-arm64`. All of them boot **UEFI**, so launch them into a shape that boots UEFI or the failure looks like a hung boot rather than a rejected image. **Log in as `cloud-user`, not `opc`.** These are the generic KVM cloud images from `yum.oracle.com`, which refuse `opc`, `oracle` and `ec2-user` alike. The UI's instance detail page shows the right user per AMI.

## Removing the deployment

```bash
./validate-topology.sh \
  --topology vm-multi \
  --oci-profile <compartment-deployer-profile> \
  --ssh-public-key ~/.ssh/oci-spx.pub \
  --ssh-private-key ~/.ssh/oci-spx \
  --destroy-only
```

It destroys whatever that topology's Terraform state holds, so it can only remove what this configuration created.

The ocibsd EBS volumes and backups are in no Terraform state, so the destroy leaves them.
A successful destroy marks the state directory for the sweep.
The next `e2e-oci.sh` run with the same `OCI_STATE_ROOT` then deletes every volume and backup tagged with the cluster ID, whether it is `./e2e-oci.sh --sweep-only` or a full test run.
The sweep does not reach a `--keep` deployment that you have not destroyed.
A checkout from before this marker ignores it, so while an older checkout shares the state root, keep the deployment in its own `OCI_STATE_ROOT`.

If this was the only Spinifex cluster using the instance-principal Dynamic Group and policy, remove those tenancy-wide resources as well:

```bash
./validate-topology.sh \
  --topology vm-multi \
  --oci-profile <compartment-deployer-profile> \
  --identity-oci-profile <tenancy-admin-profile> \
  --ssh-public-key ~/.ssh/oci-spx.pub \
  --ssh-private-key ~/.ssh/oci-spx \
  --destroy-only \
  --destroy-identity
```

Do not use `--destroy-identity` if another Spinifex cluster uses the same Dynamic Group.

### Check for leftover public IPs afterwards

**Terraform does not own the addresses Spinifex allocates, so a destroy can leave them behind.**
A reserved public IP and the private IP under it are created by the running node when a guest asks for an address, not by this configuration.
They are in no Terraform state, so `--destroy-only` cannot see them and does not try.

Each one bills, and each holds one of the tenancy's 50 reserved-public-IP slots.
A tenancy at that ceiling refuses every later launch with `AddressLimitExceeded`, on every deployment in it and not only the one that leaked.

A running node collects its own: the allocator reconciles every ten minutes and deletes detached addresses carrying the `spinifex-` prefix that no binding claims.
Destroying the node is what defeats that, because the sweep goes away with the host that ran it.
So list them after a teardown:

```bash
oci network public-ip list --compartment-id "$COMPARTMENT_OCID" --scope REGION --lifetime RESERVED --all \
    --query 'data[?starts_with("display-name", `spinifex-`)].{ip:"ip-address",name:"display-name",attached:"private-ip-id",created:"time-created"}' \
    --output table
```

**A row with a non-empty `attached` is not garbage.**
It is bound to a VNIC, which means either a guest is receiving traffic on it or another deployment in the same compartment holds it.
Only rows with an empty `attached` are candidates, and then one at a time:

```bash
oci network public-ip delete --public-ip-id <ocid> --force
```

Use the limits API rather than a count to judge the headroom, because the two disagree and only one of them is what the service enforces:

```bash
oci limits resource-availability get --service-name vcn \
    --limit-name reserved-public-ip-count --compartment-id "$TENANCY_OCID"
```

## EBS on OCI Block Volumes

On an OCI instance, virtual machine or bare metal, EBS volumes are backed by OCI Block Volumes through the `ocibsd` provider instead of Viperblock. Each EBS volume is one OCI block volume, attached over iSCSI to the node that runs the instance using it.

### How the provider is chosen

There is no flag. `spx admin init` takes the provider from the first of these that gives one:

1. The existing `/etc/spinifex/spinifex.toml`, whose provider the node keeps; a node table that omits it is `viperblockd`.
2. The `SPINIFEX_EBS_PROVIDER` environment variable: `viperblockd`, `qemunbd` or `ocibsd`.
3. The OCI instance metadata service (IMDS v2), read with a one-second timeout. Any OCI shape, `VM.*` or `BM.*`, selects `ocibsd`; no answer selects `viperblockd`.

Init prints its choice and where it came from, for example `EBS provider: ocibsd (detected: OCI instance <shape>)`. Joining nodes take the provider from formation rather than choosing their own. The choice is written once for every node and cannot be changed without wiping and re-forming the cluster.

For `ocibsd`, init fills the compartment and availability domain from instance metadata unless the existing config names them, generates a cluster ID that tags every OCI volume and backup the cluster makes, and defaults `auth` to `instance_principal` when the existing config names no credential. It then reads the compartment's volumes with that credential, and stops with an error naming the needed policy, `manage volume-family` and `use instances`, if the read is refused. It never falls back to Viperblock.

The settings land in the node's table in `spinifex.toml`:

```toml
[nodes.<node>.ebs]
provider = "ocibsd"

[nodes.<node>.ebs.oci]
compartment_id = "<compartment-ocid>"
availability_domain = "<availability-domain>"
cluster_id = "<generated-cluster-id>"
auth = "instance_principal"
```

On an OCI instance, `setup.sh` installs the iSCSI initiator (`open-iscsi` with apt, `iscsi-initiator-utils` with dnf) and stages the `ocibsd` files under `/usr/local/share/spinifex/ocibsd`. When the provider resolves to `ocibsd`, init and join install the `spinifex-ocibsd.service` unit, its udev rule and a `spinifex-daemon` drop-in, mask `spinifex-viperblock.service`, and enable `spinifex-ocibsd.service`, so exactly one service answers for EBS on the node.

On bare metal the instance boots from an iSCSI boot volume, so the node already holds a session to an `iqn.2015-02.oracle.boot` target; `ocibsd` only ever logs out sessions to its own cluster's volumes and leaves that one alone.
`ocibsd` attaches its volumes with the Oracle Cloud Agent's iSCSI login turned off, so the agent's Block Volume Management plugin can stay enabled for the instance's other attachments.

To keep Viperblock on an OCI instance, name it before init:

```bash
sudo env SPINIFEX_EBS_PROVIDER=viperblockd spx admin init <your usual flags>
```

`validate-topology.sh` does this only with `--ebs-provider viperblockd`; by default every topology relies on detection. Build such nodes with `ebs_provider = "viperblockd"` in your tfvars, since the Terraform default is `ocibsd`.

### One availability domain per cluster

Every volume is created in the availability domain the cluster recorded at init, whichever node handles the request. Config validation refuses nodes that name different compartments or availability domains, and `spinifex-ocibsd` refuses to start on a node whose instance metadata places it in another availability domain. Deploy every node of an `ocibsd` cluster into one availability domain.

### IAM policy

The node's credential needs two grants in the compartment, on top of the four the address allocator needs:

```text
Allow dynamic-group <dynamic-group-name> to manage volume-family in compartment id <compartment-ocid>
Allow dynamic-group <dynamic-group-name> to use instances in compartment id <compartment-ocid>
```

`manage volume-family` covers volumes, backups and attachments, and `use instances` covers attaching them to the node. The instance-principal policy that `--setup-instance-principal` or `setup-identity.sh` creates grants both by default, for a Dynamic Group matching `ALL {instance.compartment.id = '<compartment-ocid>'}`. Built with `--ebs-provider viperblockd` it grants neither, and because the policy is shared by every deployment in the compartment, that run removes them. A policy created while `viperblockd` was the default lacks them too, so `spx admin init` refuses the instance principal until `setup-identity.sh` is run again.

For an API key, [section 2.2](#grant-the-group-its-six-permissions) grants the same two verbs to the key user's group:

```text
Allow group <group-name> to manage volume-family in compartment id <compartment-ocid>
Allow group <group-name> to use instances in compartment id <compartment-ocid>
```

`terraform output -json api_key_policy_statements` prints all six for the group named by `api_key_group_name` (default `spinifex-nodes`) when `ebs_provider = "ocibsd"`, the default, and only the four address grants with `ebs_provider = "viperblockd"`. Because init defaults to the instance principal, an API-key node needs its credential named in `spinifex.toml` before init, which init then keeps:

```toml
[nodes.<node>.ebs]
provider = "ocibsd"

[nodes.<node>.ebs.oci]
auth = "config_file"
config_file = "/etc/spinifex/oci/config"
config_profile = "spinifex"
```

`validate-topology.sh` writes this for you on an API-key run of an `ocibsd` topology, after the credential hook has installed the key.

### The 50 GB floor

OCI creates no block volume smaller than 50 GB, where OCI's GB is 2^30 bytes. The OCI volume is the requested size rounded up to a whole GB, and never less than 50 GB. Spinifex records the requested size in a `spinifex-capacity-bytes` tag, reports it as the EBS volume's size, and presents exactly that size to the guest, so a 1 GiB EBS volume is 1 GiB to the API and the guest. OCI bills for the 50 GB volume underneath it.

## Testing the OCI Block Volumes provider live

`providers/ebs/ocibsd/live_test.go` runs the EBS provider conformance suite, in process and over NATS, against a real compartment and one OCI instance.
It also checks that OCI's GB is 2^30 bytes on the attached device, and that recreating a deleted volume under the same ID never answers with the deleted volume.
The test runs on your workstation with the API-key profile from `~/.oci/config`, and drives `sudo iscsiadm` and the device check on the instance over SSH, so no credential is placed on the instance.
Every subtest skips unless `SPINIFEX_OCIBSD_LIVE` is set.

| Variable | Meaning |
| --- | --- |
| `SPINIFEX_OCIBSD_LIVE` | Any value runs the live tests |
| `SPINIFEX_OCIBSD_COMPARTMENT_ID` | Compartment the volumes and backups are created in |
| `SPINIFEX_OCIBSD_AVAILABILITY_DOMAIN` | The instance's availability domain, where every volume is created |
| `SPINIFEX_OCIBSD_INSTANCE_ID` | OCID of the instance volumes are attached to |
| `SPINIFEX_OCIBSD_SSH_HOST` | Address of that instance |
| `SPINIFEX_OCIBSD_SSH_USER` | SSH user with passwordless `sudo`, `opc` when unset |
| `SPINIFEX_OCIBSD_SSH_KEY` | Private key for that user |
| `SPINIFEX_OCIBSD_SSH_KNOWN_HOSTS` | Known-hosts file, a fresh temporary one when unset |
| `SPINIFEX_OCIBSD_CLUSTER_ID` | `spinifex-cluster` tag value for the run, random when unset and logged either way |
| `SPINIFEX_OCIBSD_OCI_PROFILE` | OCI config profile, `DEFAULT` when unset |

The instance needs `iscsi-initiator-utils` and the Oracle Cloud Agent "Block Volume Management" plugin disabled, so no agent logs sessions in or out behind the test.
The profile needs `manage volume-family` and `use instances` in the compartment.

```bash
cd spinifex
SPINIFEX_OCIBSD_LIVE=1 go test ./providers/ebs/ocibsd/ -run TestLive -count=1 -v -timeout 60m
```

The suite deletes what it creates, but a failed run can leave volumes and backups behind, and OCI bills for them.
Sweep everything tagged `spinifex-cluster=<cluster ID>` in the compartment after every run.

## Troubleshooting

The deploy stops at the first failure and names the log it wrote, all under `.validate-<topology>/`. Add `--keep-on-fail` to leave a failed deployment up so you can log in and look. **It keeps billing** until you run `--destroy-only`.

[Troubleshooting](oci-architecture/README.md#troubleshooting) covers the symptoms worth knowing in advance, several of which point at the wrong layer on first reading:

- [If a deploy stage fails](oci-architecture/README.md#if-a-deploy-stage-fails), and which log holds the answer
- [A guest's public address is unreachable](oci-architecture/README.md#a-guests-public-address-is-unreachable)
- [A node that was fine and then was not](oci-architecture/README.md#a-node-that-was-fine-and-then-was-not), where one command answers all of it
- [Guests cannot reach instance metadata](oci-architecture/README.md#guests-cannot-reach-instance-metadata), because OCI and AWS guests want the same address
- [Addresses and quotas](oci-architecture/README.md#addresses-and-quotas), including why a detached address still bills

**The driver stops with `could not read the formation state of <host>` or `the hosts disagree`.**
It stopped before it changed a host.
In the first case, make sure that you can connect to each named host with SSH, and run the command again.
In the second case, some nodes are formed and some are not.
Make sure that the hosts file or Terraform state names the nodes of one cluster, then examine `/etc/spinifex/spinifex.toml` on each named node.
A formation that failed part of the way through can also cause this, and the driver does not repair it.
Destroy and deploy again only a deployment that holds no data you need.

**The driver stops with `cloud-init did not finish on <host>`.**
The node did not write `/var/lib/cloud/instance/boot-finished` within 20 minutes, or it did not answer.
Log in and run `cloud-init status --long` to find the module that failed.
Set `OCI_CLOUD_INIT_TIMEOUT` to a number of seconds to change the limit.

Installing by hand instead of with Terraform is [Deploying without Terraform](oci-architecture/README.md#deploying-without-terraform).
