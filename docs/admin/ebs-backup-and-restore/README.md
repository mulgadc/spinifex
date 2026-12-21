---
title: "EBS Volumes"
seoTitle: "EBS Volume Backup and Restore with spx — Spinifex Docs"
description: "Back up the EBS volumes of a Spinifex cluster to a directory with spx admin ebs dump, and restore them to the same or a new cluster with spx admin ebs load."
category: "Admin"
tags:
  - backup
  - restore
  - ebs
  - cli
resources:
  - title: "S3 Backup and Restore"
    url: "/docs/s3-backup-and-restore"
  - title: "Spinifex Admin CLI"
    url: "/docs/spinifex-admin-cli"
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
---

# EBS Volumes

> Back up EBS volumes to a directory, and restore them to a cluster.

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Instructions](#instructions)
- [Troubleshooting](#troubleshooting)

---

## Overview

EBS volumes are the disks of your instances. `spx admin ebs dump` copies volumes to a backup directory. `spx admin ebs load` restores them from that directory.

A backup holds only the volumes. It does not hold instances, networks, accounts, users, access keys, AMIs or cluster settings. Keep a record of these items apart from the backup. To back up S3 buckets, see [S3 Backup and Restore](/docs/s3-backup-and-restore).

Use the two commands for these tasks:

- **Move volumes to a new cluster.** Back up the volumes, install a new cluster, then restore the volumes into it.
- **Keep a backup up to date.** Back up into the same directory again. The tool copies only the data that changed.
- **Roll a volume back.** Restore an earlier backup over a volume on the same cluster. You lose all the data written to the volume after the backup.

A restored volume keeps its volume ID, size, type and tags. It is `available`, so you can attach it to an instance.

## Prerequisites

- **A cluster node.** Run the commands on a node of the cluster, as a member of the `spinifex` group. You can also use the wrapper script `/usr/local/share/spinifex/spx-as-spinifex.sh`.
- **The default EBS storage.** Every node must use the `viperblockd` EBS provider. This is the default.
- **Detached volumes for a restore.** Each volume that a restore replaces must be `available`. Stop its instance and detach the volume first. See [Detach a Volume](#detach-a-volume). A backup does not need this step.
- **Free space.** The backup directory needs space for all the selected volumes. It can be a local disk, a removable disk or a mounted network share.
- **The encryption key.** Encrypted volumes restore only on a cluster that has the same encryption key. The key file is `/etc/spinifex/viperblock/encryption.key`. Keep a copy in a safe location, apart from the backup.
- **The same accounts.** Each account that owns a volume must exist on the target cluster, with the same account ID and the same name.

## Instructions

## Detach a Volume

A restore replaces only volumes that are not in use. A volume on a stopped instance is still attached, so you must detach it too. This also applies to the root volume of an instance.

```bash
aws ec2 stop-instances --instance-ids i-0123456789abcdef0
aws ec2 wait instance-stopped --instance-ids i-0123456789abcdef0
aws ec2 detach-volume --volume-id vol-0123456789abcdef0
aws ec2 wait volume-available --volume-ids vol-0123456789abcdef0
```

## Back Up Volumes

You can back up a volume that is attached to a running instance. The volume must be `available` or `in-use`.

The backup holds the data that the cluster storage holds when the command reads the volume. It does not hold writes that the instance did not yet send to the cluster storage. For a backup that holds all the writes, stop the instance before the backup.

A restored volume is always `available`, also when the backup was made from an attached volume.

### Step 1. Do a Test Run

The test run shows the volumes and the data size. It copies nothing.

```bash
spx admin ebs dump /mnt/backup/ebs --dry-run
```

### Step 2. Back Up the Volumes

```bash
spx admin ebs dump /mnt/backup/ebs
```

When the backup is complete, the command shows a summary:

```text
Dumped 3 volumes, 412 objects (2147483648 bytes); copied 37 objects (100663296 bytes).
```

To update the backup later, run the same command with the same directory. The command copies only the changes. If a backup fails before it writes the new `manifest.json`, the previous backup in the directory stays usable.

When a backup is complete, it replaces the previous backup in the directory. The command deletes the data that the new backup does not use. A copy of `manifest.json` does not keep the previous backup. To keep an earlier backup, copy the full directory before you run the command.

A volume made from an AMI, for example a root volume, also includes the data of that AMI. So the backup can be much larger than the volume.

## Restore Volumes to a New Cluster

Use these steps when you replace a cluster. Do steps 1 to 3 before you remove the old cluster.

### Step 1. Record the Accounts

On the old cluster, write down the ID and name of each account:

```bash
spx admin account list
```

### Step 2. Copy the Encryption Key

Copy `/etc/spinifex/viperblock/encryption.key` from the old cluster to a safe location.

### Step 3. Back Up the Old Cluster

Back up the volumes on the old cluster. See [Back Up Volumes](#back-up-volumes).

### Step 4. Put the Encryption Key on the New Cluster

On the first node of the new cluster, put the key in place before you run `spx admin init`:

```bash
sudo mkdir -p /etc/spinifex/viperblock
sudo cp encryption.key /etc/spinifex/viperblock/encryption.key
sudo chmod 0600 /etc/spinifex/viperblock/encryption.key
```

`spx admin init` uses this key and gives it to each node that joins.

### Step 5. Install the New Cluster

Install the cluster. Do not start any instances until the restore is complete.

### Step 6. Create the Accounts Again

Create the accounts one at a time, in the same order as on the old cluster. The cluster gives account IDs in sequence, so the same order gives the same IDs.

```bash
spx admin account create --name <account-name>
```

Make sure that each ID and name is the same as on the old cluster:

```bash
spx admin account list
```

### Step 7. Test the Restore

The test run shows each volume to create. It writes nothing.

```bash
spx admin ebs load /mnt/backup/ebs --dry-run
```

### Step 8. Restore the Volumes

```bash
spx admin ebs load /mnt/backup/ebs
```

Make sure that the output shows each volume as `created`. Then attach the volumes and start your instances.

## Roll Back a Volume on the Same Cluster

> [!WARNING]
> A rollback deletes all data written to the volume after the backup. You cannot undo it.

### Step 1. Detach the Volume

See [Detach a Volume](#detach-a-volume).

### Step 2. Test the Rollback

Do a test run for this volume only. Examine the objects that it will delete.

```bash
spx admin ebs load /mnt/backup/ebs --exclude "*" --include "*/vol-0123456789abcdef0" --dry-run
```

### Step 3. Restore the Volume

```bash
spx admin ebs load /mnt/backup/ebs --exclude "*" --include "*/vol-0123456789abcdef0"
```

Then attach the volume and start the instance.

If the volume has a snapshot that the backup does not hold, the restore stops with `which the backup does not hold`. The rollback can destroy data that the snapshot uses. Delete only the snapshot that the message names, and only if you do not need it.

## Choose the Volumes

With no filter, the commands use every volume. To select volumes, use `--exclude` and `--include`. Each pattern matches `<account-id>/<volume-id>`, and `*` matches any text. When more than one filter matches a volume, the last filter decides. So put `--exclude "*"` first.

| Filters | Volumes |
| --- | --- |
| (none) | All volumes |
| `--exclude "*" --include "000000000002/*"` | All volumes of account `000000000002` |
| `--exclude "*" --include "*/vol-0123456789abcdef0"` | One volume |
| `--exclude "000000000003/*"` | All volumes except those of account `000000000003` |

Use the same filters each time that you back up into one directory. A backup holds only the volumes that its last run selected.

## Keep Your Backups Safe

- **Restore only the newest backup.** Do not restore an older backup of a volume when a newer backup exists. This can weaken the encryption of the volume. Keep one backup directory for a set of volumes, and update it.
- **Do not change the backup directory.** Do not edit, move or delete files in it. Copy the full directory to move it.
- **Protect the backup.** The tool does not encrypt the backup. Encrypted volumes stay encrypted, but other volumes are readable by any person who can read the directory.
- **Do not attach a volume during a restore.**

## Troubleshooting

### Backup or Restore Stops with `need provider viperblockd on every node`

A node uses a different EBS storage type. The tool cannot back up or restore these volumes.

### Backup or Restore Stops with `another dump or load uses the backup directory`

Another backup or restore uses the directory. Wait until it completes, then run the command again.

### Backup Stops with `selected volumes cannot be dumped`

The message gives the reason for each volume:

- `state is ...`: The volume is not `available` or `in-use`, for example because it is `creating` or `deleting`. Wait until the volume is `available` or `in-use`, then run the backup again.
- `it has no map head`: The volume uses an earlier storage format. The tool cannot back up this volume. Leave it out with `--exclude`.

### Restore Stops with `selected volumes are not closed`

A volume is in use. Stop its instance and detach the volume. See [Detach a Volume](#detach-a-volume).

If the reason is `it has a dirty marker`, a node did not save all its writes. Run `spx admin volumes unsealed` to find the node, and start that node again.

### Backup Stops with `no volume matches the filters`

Check the order of your filters. The last filter that matches decides. See [Choose the Volumes](#choose-the-volumes).

### Backup Stops with `changed during the dump`

A volume changed during the backup. For example, the volume started to delete, or its size changed. Or the cluster deleted data that the backup read, three times in sequence. This can occur when the instance writes a large quantity of data. Run the backup again, or stop the instance first. The previous backup did not change.

### Backup Stops with `the backup is complete, but the delete of the blobs it does not name stopped`

The new backup is complete and usable. The command could not delete all the old data, for example because of a disk error or a permission error on the `blobs` directory. The previous backup is not complete. Correct the cause, then run the backup again. The next backup deletes the remaining old data.

### Backup or Restore Stops with `this node has no master key`

The node cannot read the encryption key. Run the command on a node that has the key, as a member of the `spinifex` group. The message `load the Viperblock master key` has the same cause.

### Restore Stops with `is encrypted with master key`

This cluster has a different encryption key. On a new cluster, install the key of the old cluster before `spx admin init`. Do not replace the key on a cluster that holds encrypted volumes.

### Restore Stops with an Account Message

The message contains `create it before the load`, `load needs ACTIVE` or `has the name`. An account does not exist on this cluster, is not active, or has a different name. Make the accounts the same as on the old cluster. See [Step 6. Create the Accounts Again](#step-6-create-the-accounts-again).

### Restore Stops with `volumes are open`

An instance runs on the new cluster. Stop all instances, detach all volumes, and run the restore again.

### Restore Stops with `which the backup does not hold`

The volume has a snapshot that the backup does not hold. Delete the snapshot that the message names if you do not need it, or leave the volume out with `--exclude`.

### Restore Stops with `blob has` or `blob sha256 is`

The backup is damaged. The restore wrote nothing. Use another copy of the backup.

### Restore Stops with `the lease hold was lost`

The restore stopped because of a cluster fault. Do not use the volumes. Make sure that the cluster is healthy, then run the same restore again.

### Restore Reports `the record changed during the load`

Someone attached a volume during the restore. Detach the volume, then restore that volume again.
