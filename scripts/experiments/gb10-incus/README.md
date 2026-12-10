# GB10 Incus lab on one DGX Spark

This directory holds an experiment. It is not part of the Spinifex product. It lets a lab operator install a disposable single-node Spinifex deployment on one NVIDIA DGX Spark and launch the `gb10.large` EC2 instance type. Spinifex runs each `gb10.large` instance as an unprivileged Incus system container with the Spark's GB10 GPU. Ordinary EC2 instance types on the same Spark still run in QEMU with KVM.

Use it only on a Spark that you can erase, with one trusted account. The lab has no EBS, VPC, SSH, IAM or restart support for `gb10.large`, and no GPU memory guard. See [Scope and limits](#scope-and-limits).

## Contents

| Path | Purpose |
|---|---|
| `build-spark-archive.sh` | Builds the linux/arm64 install archive from a clean branch checkout and the pinned Viperblock release |
| `build-spark-archive_test.sh` | Fixture tests for the archive builder and, with an archive, a fixture install by `setup.sh` |
| `probe/gb10-probe.cu` | Deterministic CUDA inference probe |
| `probe/build.sh` | Compiles the probe for compute capability 12.1 (`sm_121`) and checks the target |
| `run.sh` | Standalone Incus check: runs the probe on the host and in disposable Incus containers, without Spinifex |
| `tests/run_test.sh` | Fixture tests for `run.sh` with a fake `incus` and a fake probe |

## The archive

The approved archive was built from branch `exp/gb10-incus-spark` at `a13dd0efc` with Viperblock `v1.25.0` (`6ac0cd50f30eb2a6052bdad859920a65981e8bd3`):

| File | SHA256 |
|---|---|
| `spinifex-v1.25.0-43-ga13dd0efc-linux-arm64.tar.gz` | `183c970c7212868bb5338a1a60d5481b43aab25c20dd371ecc7af93fe9952744` |
| `spx` in the archive | `7d0398cc7d4a596cadbbbe4def2643983faa74666addf2b4b655df83b3036c91` |
| `nbdkit-viperblock-plugin.so` in the archive | `0b3f3369edfd74deb3a9f20be809d631d55529bf8f76bc1318f1fbd9aa0194e6` |

The archive and its build record (`BUILDINFO.txt`) are in `gb10-spark-artifacts/step2/archive/` in the rig workspace. The archive is not published for download. Copy it and its `.sha256` file to the Spark, then check it:

```sh
sha256sum -c spinifex-v1.25.0-43-ga13dd0efc-linux-arm64.tar.gz.sha256
```

Later commits on this branch change only this directory, so the archive stays valid for them.

### Build the archive again

The builder runs on any x86-64 or arm64 Linux host with `docker`, `go`, `git` and `readelf`. It cross-compiles in the Go release builder image, so the host needs no arm64 emulation and no extra packages.

```sh
git -C viperblock worktree add --detach ../viperblock-spark 6ac0cd50f30eb2a6052bdad859920a65981e8bd3
scripts/experiments/gb10-incus/build-spark-archive.sh ../viperblock-spark ./spark-archive
```

The builder stops if the Spinifex or Viperblock tree has a change or an untracked file, if Viperblock is not at the pin, or if the output directory exists. After the build, it stops unless each ELF file is AArch64, built for `linux/arm64` from the expected revision with an unmodified tree, and needs glibc 2.34 or older. The archive has the file layout of `build/Dockerfile.distro`, without microVM images.

Verify an archive:

```sh
SPARK_ARCHIVE=./spark-archive/spinifex-<version>-linux-arm64.tar.gz \
SPARK_SPX_REV=$(git rev-parse HEAD) \
scripts/experiments/gb10-incus/build-spark-archive_test.sh
```

This checks both ELF files and the file set. Then it installs the archive with the `download_spinifex` and `install_files` functions of `setup.sh` into a fixture root, with a stub `sudo` and a stub `nbdkit`, and compares each installed file.

## Preconditions

- One DGX Spark with DGX OS (based on Ubuntu 24.04, arm64), the NVIDIA driver, `nvidia-smi` and `nvidia-container-cli` (libnvidia-container). No other important work runs on it.
- Local console or SSH access to the Spark as a user with `sudo`.
- `/dev/kvm` is present (`ls -l /dev/kvm`).
- Incus from the Ubuntu archive (6.0 on noble): `sudo apt install incus`, then `sudo incus admin init --minimal`. This makes the `default` directory pool. Do not enable the Incus HTTPS listener. The lab uses only the local unix socket.
- The full GB10 PCI address, for example `000f:01:00.0`. Get it with `lspci -D -d 10de:`. The driver must be `nvidia`: `readlink /sys/bus/pci/devices/<address>/driver`.

Stage every image and package before you launch a guest. In the Wattle prototype, a guest's link-local resolver blocked a package fetch while another guest ran.

## 1. Build the CUDA probe

Build on the Spark, so the binary is aarch64 and links against the host glibc:

```sh
probe/build.sh --nvcc /usr/local/cuda/bin/nvcc --out /tmp/gb10-probe
```

The script compiles `sm_121` code and `compute_121` PTX, and links the CUDA runtime statically. A container then needs only the driver library, which `nvidia.runtime` supplies. CUDA 12.9 or later is necessary for `sm_121`. If `cuobjdump` is present, the script uses it to confirm the code in the binary. If not, the script looks for the `-arch sm_121` option that `nvcc` embeds, which is a weaker check. The guest image must have the same or a newer glibc than the Spark.

The probe runs a fixed two-layer MLP (64 inputs, 32 hidden units, 10 outputs, batch of 8) on GPU 0. All values are small integers, so the fp32 result is exact on every GPU. The probe compares the GPU output with constants: checksum `-10674` and classes `8,4,5,7,3,1,1,8`. It never calculates the model on the CPU. It prints one JSON line:

| Exit | `status` | Meaning |
|---|---|---|
| 0 | `pass` | The GPU result is equal to the constants. A check also needs a numeric `checksum` and a 32-digit hex `uuid` |
| 2 | | Usage error |
| 10 | `no_gpu` | CUDA found no usable GPU or driver; `cuda_error` gives the CUDA error name |
| 11 | `cc_mismatch` | The device is not the compute capability given with `--expect-cc` |
| 12 | `result_mismatch` | The kernel ran but the result is wrong |
| 13 | `cuda_error` | Another CUDA error; `stage` and `cuda_error` show where |

Run it on the host first. It must pass with `"device":"NVIDIA GB10"` and `"cc":"12.1"`. Record the `uuid`.

```sh
/tmp/gb10-probe --expect-cc 12.1
```

## 2. Pin the Incus image

The lab container image must be a local arm64 system container image. Use Ubuntu 26.04. It matches the `ubuntu-26.04-arm64` AMI and has a newer glibc than DGX OS.

```sh
sudo incus image copy images:ubuntu/26.04 local: --alias gb10-lab
sudo incus image list local:gb10-lab --format json \
  | jq -r '.[] | "\(.fingerprint) \(.architecture) \(.type)"'
```

The output must be one line with the full 64-digit fingerprint, `aarch64` and `container`. Record the full fingerprint. Spinifex does not enable the lab unless exactly one local image matches the configured fingerprint and that image is an `aarch64` container.

## 3. Check Incus and the GPU without Spinifex

`run.sh` runs the probe on the host and in three disposable unprivileged containers: one with the GPU, one without it (the negative control) and a fresh one with the GPU. It creates and deletes only its own containers. It changes no profile or project.

```sh
./run.sh --image gb10-lab --pool default --gpu pci=000f:01:00.0 \
  --probe /tmp/gb10-probe --out ./runs/spark-precheck
```

| Exit | Meaning |
|---|---|
| 0 | All checks passed and cleanup is complete |
| 1 | A check failed; cleanup is complete |
| 2 | Usage or preflight failure; nothing was created |
| 3 | Cleanup failed; see the `cleanup:` rows in `summary.tsv` |

Guests are named `gb10spike-<run>-{a,n,b}` and carry `user.gb10spike.run=<run id>`. Cleanup deletes only the guests that still carry that key. Each guest uses `--no-profiles`, a root disk in `--pool`, no network device, `security.privileged=false` and `nvidia.runtime=true`. The `--out` directory must not exist. It receives `summary.tsv`, `run.log`, `host-env.txt`, the probe output and the configuration of each guest.

Do not continue until this check passes.

## 4. Install Spinifex

Extract `setup.sh` from the archive and run it with the archive as the local tarball. Then set up OVN, initialize one node and start the services:

```sh
tar -xzf spinifex-v1.25.0-43-ga13dd0efc-linux-arm64.tar.gz ./setup.sh
sudo INSTALL_SPINIFEX_TARBALL="$PWD/spinifex-v1.25.0-43-ga13dd0efc-linux-arm64.tar.gz" bash ./setup.sh
sudo /usr/local/share/spinifex/setup-ovn.sh --management
sudo spx admin init --force --region ap-southeast-2 --az ap-southeast-2a --node node1 --nodes 1
sudo systemctl start spinifex.target
spx version
```

`spx version` must print `spinifex v1.25.0-43-ga13dd0efc (a13dd0efc) linux/arm64`. Then confirm the API and get the account ID:

```sh
export AWS_PROFILE=spinifex
aws sts get-caller-identity --query Account --output text
aws ec2 describe-instance-types --instance-types gb10.large
```

Before you enable the lab, the last command must fail with `InvalidInstanceType`.

## 5. Import the AMIs

```sh
sudo spx admin images import --name ubuntu-26.04-arm64
sudo spx admin images import --name debian-13-arm64
aws ec2 describe-images --query 'Images[].[ImageId,Name,Architecture,State]' --output table
```

The Ubuntu 26.04 arm64 AMI is the lab AMI. It pairs with the Incus image from step 2. The Debian 13 arm64 AMI is the ordinary QEMU control and the wrong-AMI control for `gb10.large`. Both must be `arm64` and `available`.

## 6. Enable the lab

Keep a copy of `/etc/spinifex/spinifex.toml`, then add this section to it:

```toml
# Disposable GB10 lab only. Remove this section to disable it.
[nodes.node1.daemon.native_gpu_lab]
enabled = true
disposable = true
account_id = "<the account ID from step 4>"
image_id = "<the ubuntu-26.04-arm64 AMI ID>"
incus_image_fingerprint = "<the full 64-digit fingerprint from step 2>"
incus_project = "default"
incus_pool = "default"
incus_socket = "/var/lib/incus/unix.socket"
gpu_pci_address = "<the full GB10 PCI address, for example 000f:01:00.0>"
```

Keep `gpu_passthrough` off. The lab and VFIO passthrough cannot run together.

The daemon runs as `spinifex-daemon` with `DevicePolicy=closed`. Give it only what the lab needs with the drop-in `/etc/systemd/system/spinifex-daemon.service.d/50-native-gpu-lab.conf`:

```ini
[Service]
SupplementaryGroups=incus-admin
DeviceAllow=/dev/nvidiactl rw
DeviceAllow=/dev/nvidia0 rw
```

The `incus-admin` group gives access to the root-owned Incus socket. That access is equal to root on the Spark, which is one reason this lab is for a disposable node only. The two NVIDIA devices let the daemon run `nvidia-smi` to read the GPU name at the configured address. This set was sufficient for the Wattle A1000 prototype. If the daemon log shows an `nvidia-smi` error on the Spark, add only the device node that the error names.

```sh
sudo systemctl daemon-reload
sudo systemctl restart spinifex-daemon
sudo journalctl -u spinifex-daemon --since -5min | grep -i 'native-gpu'
```

The log must show `Native-GPU lab enabled on this disposable node` with `instanceType` `gb10.large`. The daemon does not enable the lab, and logs the cause, unless all of these conditions are true:

- `enabled` and `disposable` are true, and GPU passthrough is off.
- The daemon is an arm64 build on an arm64 host.
- `account_id` is an account ID, `image_id` is an AMI ID, and `gpu_pci_address` is a full PCI address.
- The device at that address is bound to `nvidia`, and `nvidia-smi` reports `NVIDIA GB10` at that address.
- The Incus project and pool exist, and exactly one local image matches the fingerprint as an `aarch64` container.

Then check the published type:

```sh
aws ec2 describe-instance-types --instance-types gb10.large \
  --query 'InstanceTypes[].[InstanceType,ProcessorInfo.SupportedArchitectures,VCpuInfo.DefaultVCpus,MemoryInfo.SizeInMiB,GpuInfo.Gpus]'
```

Expect `gb10.large`, `arm64`, 2 vCPUs, 8192 MiB and one NVIDIA GB10 with no GPU memory figure.

## 7. Prove ordinary QEMU EC2 with KVM

Launch a CPU-only arm64 instance from the Debian AMI. Select an arm64 type from `aws ec2 describe-instance-types --filters Name=processor-info.supported-architecture,Values=arm64`.

```sh
aws ec2 run-instances --image-id <debian-13-arm64 AMI> --instance-type <arm64 type> --count 1
aws ec2 describe-instances --instance-ids <cpu id> --query 'Reservations[].Instances[].State.Name'
```

When the state is `running`, find the QEMU process of the instance and check that it uses KVM. Use the process argv and its file descriptors. Do not connect to the QMP monitor: it serves one client, and Spinifex is already attached.

```sh
pid=$(pgrep -f -- "<cpu id>" | head -n1)
tr '\0' ' ' < /proc/$pid/cmdline | grep -o -- '-enable-kvm\|accel=kvm'
sudo ls -l /proc/$pid/fd | grep -c 'anon_inode:kvm-vm'
sudo ls -l /proc/$pid/fd | grep -c vfio
```

Expect KVM in the argv, at least one `anon_inode:kvm-vm` descriptor and no VFIO descriptor. Keep this instance running for the next step.

## 8. Prove gb10.large through EC2

The lab type accepts only the image, type, counts, client token, instance tags and the Availability Zone of the node. It refuses a subnet, security group, key pair, user data, block device mapping or instance profile.

A wrong AMI must fail with `InvalidParameterCombination` and create no instance:

```sh
aws ec2 run-instances --image-id <debian-13-arm64 AMI> --instance-type gb10.large --count 1
```

Launch with a client token that you keep:

```sh
aws ec2 run-instances --image-id <ubuntu-26.04-arm64 AMI> --instance-type gb10.large \
  --count 1 --client-token spark-lab-1
aws ec2 describe-instances --instance-ids <lab id> \
  --query 'Reservations[].Instances[].[InstanceId,State.Name,InstanceType,ImageId,Placement.AvailabilityZone]'
```

When the state is `running`, check that the EC2 instance ID names the Incus container, that the container is unprivileged with the GB10, and that no QEMU process runs for it:

```sh
sudo incus list local: --format csv -c n,s,t
sudo incus config show local:spx-<lab id> --expanded | grep -E 'privileged|nvidia.runtime|limits|base_image|pci'
pgrep -f -- "<lab id>" | xargs -r ps -o pid=,comm= -p
```

Expect `spx-<lab id>`, `RUNNING`, `CONTAINER`, `security.privileged: "false"`, `limits.cpu: "2"`, `limits.memory: 8192MiB`, the pinned fingerprint and the GB10 PCI address. No `qemu-system-aarch64` process can match the lab ID.

Run the probe in the container. Its checksum and GPU UUID must be equal to the host run in step 1:

```sh
sudo incus file push /tmp/gb10-probe local:spx-<lab id>/root/gb10-probe --mode 0755
sudo incus exec local:spx-<lab id> -- /root/gb10-probe --expect-cc 12.1
```

Check token replay and one-slot admission. The replay must return the same instance ID. A new token must fail with `InsufficientInstanceCapacity` while the slot is in use. Neither request can create a container.

```sh
aws ec2 run-instances --image-id <ubuntu-26.04-arm64 AMI> --instance-type gb10.large --count 1 --client-token spark-lab-1
aws ec2 run-instances --image-id <ubuntu-26.04-arm64 AMI> --instance-type gb10.large --count 1 --client-token spark-lab-2
sudo incus list local: --format csv -c n
```

Terminate the instance. The container must be absent after termination.

```sh
aws ec2 terminate-instances --instance-ids <lab id>
aws ec2 describe-instances --instance-ids <lab id> --query 'Reservations[].Instances[].State.Name'
sudo incus info local:spx-<lab id>
```

Expect `terminated` and `Instance not found`. Then launch a new `gb10.large` with a new client token to prove that the slot is free, run the probe again and terminate it. Check that the CPU-only instance from step 7 is still `running`, then terminate it.

## Disable and revert

Terminate every `gb10.large` instance first, and confirm that `sudo incus list local:` shows no `spx-` container. Then:

```sh
sudo rm /etc/systemd/system/spinifex-daemon.service.d/50-native-gpu-lab.conf
# Remove the [nodes.node1.daemon.native_gpu_lab] section, or restore the saved spinifex.toml.
sudo systemctl daemon-reload
sudo systemctl restart spinifex-daemon
aws ec2 describe-instance-types --instance-types gb10.large
```

The last command must fail with `InvalidInstanceType`. To remove Spinifex from the Spark, run `sudo /usr/local/share/spinifex/uninstall-spx.sh`. The Incus image, the pool and the Incus package stay. Remove them with `incus image delete` and `apt remove incus` if you do not need them.

## Scope and limits

- **No EBS, VPC or SSH.** A `gb10.large` instance has a disposable local root in the Incus pool and no network interface. It reports no EBS volume, ENI, IMDS or key pair. The only access is `incus exec` on the Spark. Stop, start and reboot are not supported.
- **No restart recovery.** Terminate every `gb10.large` instance before you restart the daemon or the Spark. A lab instance that is mid-transition at restart holds the GPU slot, and the lab has no operator command to release it. The daemon does not check a restored `running` record against Incus.
- **No GPU memory guard.** The GB10 shares system memory with the host. The container has `limits.memory` 8192 MiB, but this lab does not prove that GPU allocations count against that limit. No guard protects the host or the QEMU instances. Monitor host memory (`free -m`) while the probe runs. Use one trusted account and one harmless workload only.
- **One account, one image, one slot.** Only `account_id` can launch the type, only with `image_id`, and only one instance at a time.
- **Not qualified here:** a real restart, stop and start, the customer network and storage contracts, and the production executor trust boundary. The GB10 feature plan owns these items.

## Tests

```sh
tests/run_test.sh
./build-spark-archive_test.sh
```

`tests/run_test.sh` tests `run.sh` with fixtures:

- The success path and the project flag.
- A wrong guest result, a failed GPU attach and a partial create.
- A failed stop, which ends the run before the next guest.
- A failed ownership lookup after the first probe, which ends the run and leaves the guest in place.
- Probe output with exit 0 but no `pass` status, or with no checksum and UUID.
- An `--out` directory that already exists.
- A resource without the `local:` remote, which the fake rejects.
- A crash and a hang in the negative control.
- A failed delete and a guest that cannot be inspected.
- A name collision, a host with no GPU, and preflight refusals.

The fixtures do not prove real Incus behaviour. Only a real host can show these points:

- The `incus info` error text for a missing instance. Cleanup treats `not found` in that text as absent.
- That `init --no-profiles --storage` gives a bootable container.
- That `nvidia.runtime` with no GPU device gives `no_gpu` instead of an earlier start failure.

## References

- [Incus GPU devices](https://linuxcontainers.org/incus/docs/main/reference/devices_gpu/): physical GPU options for containers.
- [Incus instance options](https://linuxcontainers.org/incus/docs/main/reference/instance_options/): `nvidia.runtime`, `nvidia.driver.capabilities` (default `compute,utility`) and `security.privileged` (default `false`).
- [NVIDIA CUDA GPUs](https://developer.nvidia.com/cuda-gpus): GB10 is compute capability 12.1.
- [DGX Spark porting guide](https://docs.nvidia.com/dgx/dgx-spark-porting-guide/latest/dgx-spark-porting-guide.pdf): GB10 unified memory and memory reporting.
