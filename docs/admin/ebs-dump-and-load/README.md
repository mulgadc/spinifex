---
title: "EBS Dump and Load"
seoTitle: "Back Up and Restore EBS Volumes with spx admin ebs dump and load — Spinifex Docs"
description: "Copy Viperblock EBS volumes to a backup directory with spx admin ebs dump, and restore them into a rebuilt or existing cluster with spx admin ebs load."
category: "Admin"
tags:
  - storage
  - ebs
  - viperblock
  - backup
  - cli
resources:
  - title: "Object Dump and Load"
    url: "/docs/object-dump-and-load"
  - title: "Spinifex Admin CLI"
    url: "/docs/spinifex-admin-cli"
  - title: "Multi-Node Install"
    url: "/docs/install-multi-node"
---

# EBS Dump and Load

> Copy EBS volumes to a backup directory, and restore them from a backup directory into a cluster.

## Table of Contents

- [Overview](#overview)
- [Requirements](#requirements)
- [What a Backup Does Not Hold](#what-a-backup-does-not-hold)
- [Close a Volume](#close-a-volume)
- [Filters](#filters)
- [Dump](#dump)
- [Load](#load)
- [Operator Rules](#operator-rules)
- [Restore into a Rebuilt Cluster](#restore-into-a-rebuilt-cluster)
- [Replace a Volume on the Same Cluster](#replace-a-volume-on-the-same-cluster)
- [The Backup Directory](#the-backup-directory)
- [Troubleshooting](#troubleshooting)

---

## Overview

`spx admin ebs dump` copies a set of EBS volumes to a backup directory. The backup also holds the snapshots and volume data that each selected volume reads. It also holds the volume and snapshot records. `spx admin ebs load` copies the volumes from a backup directory into a cluster.

Use the two commands for these tasks:

- **Restore into a rebuilt cluster.** You destroy a cluster and install a new cluster with the same master key. Load restores the volumes into the new cluster.
- **Copy only the changes.** A later dump into the same directory copies only the changed objects. Load makes each selected volume equal to the backup.
- **Replace a volume on the same cluster.** Load replaces the data of a volume with the data in the backup. This is a clobber. You lose the writes to the volume after the dump.

A restored volume is `available`. It has its original volume ID, size, type, tags and `SnapshotId`.

Run both commands on a node of the cluster. They read `spinifex.toml` on that node, and they connect to NATS and Predastore with the node's configuration.

Run `spx admin ebs ...` as a member of the `spinifex` group. You can also use the spx wrapper script of the node, `/usr/local/share/spinifex/spx-as-spinifex.sh`. Dump creates `<dir>` with mode `0700`, and the user that runs dump owns it. When you move the backup to another host or user, copy the directory or change its owner with `chown`.

## Requirements

- **The `viperblockd` provider on every node.** Dump and load read `spinifex.toml` before they connect to the cluster. If any node uses another EBS provider, for example `ocibsd` or `qemunbd`, the command stops. Other providers do not keep volumes in Predastore, so a backup cannot hold them. Load also refuses a backup whose manifest names another provider.
- **The same master key.** The Viperblock master key encrypts each encrypted volume. The encryption uses the volume ID. A volume restores only under its own ID, and only on a cluster that has the same master key. The key is the file at `encryption_key_file` in the `[nodes.<name>.viperblock]` table of `spinifex.toml`. The default path is `/etc/spinifex/viperblock/encryption.key`. Dump records the key fingerprint when a selected volume is encrypted. Load compares it with the local key.
- **The same accounts.** The backup records the ID and name of each account that owns a selected volume. On the target cluster, each of these accounts must exist, be `ACTIVE`, and have the same ID and the same name. Load refuses a volume when its account does not agree. The account check applies only to the accounts that own selected volumes. Load writes the AMI snapshot record of the system account without this check. See [Volumes from an AMI](#volumes-from-an-ami).
- **Closed volumes.** Each selected volume must be `available`, with no attachment, no lease and no dirty marker. For a load, this applies only to each selected volume that exists on the target. See [Close a Volume](#close-a-volume).
- **The lease and snapshot index buckets.** Load uses the JetStream buckets `VIPERBLOCK_VOLUME_LEASES` and `spinifex-volume-snapshots`. A running cluster has both.
- **The IAM accounts bucket.** Dump and load read the accounts from the JetStream bucket `spinifex-accounts`. They do not write to IAM, and they do not create a bucket. A running cluster has this bucket.
- **Space for the backup.** The backup directory is a local directory, a mounted network filesystem or a removable disk. It must have free space for all the selected volume data.

## What a Backup Does Not Hold

A backup holds EBS volumes only. It does not hold:

- Instances, VPCs, subnets, security groups or other network objects
- IAM accounts, users, policies or access keys
- AMI records
- The master key or other keys
- Configuration files or JetStream state

So a backup is not a disaster-recovery plan, and it gives no recovery point or recovery time. On a rebuilt cluster, you create the accounts again before the load.

A backup also does not hold the record of a volume that is only a dependency. See [What dump copies](#what-dump-copies).

### Volumes from an AMI

A volume that you create from an AMI has the snapshot prefix of the AMI as a dependency. An instance root volume is an example. So the backup holds the AMI data. The AMI data can be much larger than the data of the volume. The backup also holds the AMI snapshot record of the system account, and load writes this record. The backup does not hold the AMI record.

On a rebuilt cluster, no AMI record names the old AMI prefix. No process deletes this prefix.

## Close a Volume

Dump and load use a volume only when it is closed. A volume attached to a stopped instance is not closed: it stays attached until you detach it, as in AWS.

To close a volume, do these steps:

1. Stop the instance that uses the volume:

   ```bash
   aws ec2 stop-instances --instance-ids i-0123456789abcdef0
   aws ec2 wait instance-stopped --instance-ids i-0123456789abcdef0
   ```

2. Detach the volume:

   ```bash
   aws ec2 detach-volume --volume-id vol-0123456789abcdef0
   ```

3. Wait until the volume is `available`:

   ```bash
   aws ec2 wait volume-available --volume-ids vol-0123456789abcdef0
   ```

A root volume is also an EBS volume. To back up a root volume, stop the instance and detach the root volume too.

## Filters

`--include` and `--exclude` are the filters of `aws s3 sync`. The two commands use the same filter rules as `spx admin s3 dump`:

- At the start, the command includes each volume. With no filter, the command selects every volume.
- The filters apply in command-line order, and the last filter that matches decides.
- `*` matches any characters, `/` included. `?` matches one character. `[seq]` and `[!seq]` match one character in or not in the set.
- You can give each flag more than one time.

The filters match the path `<account-id>/<volume-id>`. For example:

| Filters | Selected volumes |
| --- | --- |
| (none) | Every volume of every account |
| `--exclude "*" --include "000000000002/*"` | Every volume of account `000000000002` |
| `--exclude "*" --include "*/vol-0123456789abcdef0"` | One volume |
| `--exclude "000000000003/*"` | Every volume except the volumes of account `000000000003` |

If you give `--exclude "*"` after `--include`, `--exclude "*"` matches last and the command selects no volume.

Use the same filters for each dump into one directory. A dump writes a new manifest that names only the volumes it selected.

## Dump

```bash
spx admin ebs dump /mnt/backup/ebs
```

```text
spx admin ebs dump <dir> [--include P]... [--exclude P]... [--prune] [--dry-run]
```

Dump creates `<dir>` when it does not exist. Then it does these steps:

1. It locks `<dir>/.lock`. If another dump or load holds the lock, dump stops.
2. It lists the volume records and applies the filters.
3. It checks each selected volume. If a volume is not closed, dump stops before it copies, and names each volume with its reason.
4. It records the ID and name of each owning account, and the master-key fingerprint when a selected volume is encrypted.
5. It finds the objects of each selected volume and of each prefix that the volume reads.
6. It copies each object that is new or changed since the previous dump into `blobs/`.
7. It checks that the record copy of each selected volume is `available`, with no attachment. It reads the lease, the dirty marker, the record and `config.json` again. If one of them changed during the copy, dump stops and writes no manifest.
8. It writes the new `manifest.json`.

When the dump is complete, it prints the counts:

```text
Dumped 3 volumes, 412 objects (2147483648 bytes); copied 37 objects (100663296 bytes).
```

The first count is all of the backup. The second count is the objects that dump read from the cluster during this run.

### What dump copies

For each selected volume, dump copies:

- All the objects under the volume prefix, `<volume-id>/`.
- The volume record.
- The dependency chain. This is the snapshot of the volume, the source volume of that snapshot, and the source volume of each inherited layer of a clone. Dump follows the chain until it finds no new prefix.
- All the objects under each dependency prefix, and the snapshot record of each dependency snapshot.

A source volume that you did not select is only a dependency. Dump copies its objects, but not its record. After a load, it has no record and no API handle.

Dump does not copy AMI records.

### Copy only the changes

Dump into the same directory again to update the backup. Dump reuses the blob of each object whose key, size and ETag are the same as in the previous manifest. It reads only the other objects from the cluster.

The manifest is the commit point. Dump writes it to a temporary file, syncs the file and renames it. If a dump fails at any step, the previous manifest and all its blobs stay in place, and you can load the previous backup.

### Prune old blobs

Without `--prune`, dump deletes no blob. It reports the blobs that the new manifest does not name:

```text
Kept 12 blobs (50331648 bytes) that the manifest does not name.
```

With `--prune`, dump deletes these blobs after it writes the new manifest:

```text
Pruned 12 blobs (50331648 bytes) that the manifest does not name.
```

Only the newest manifest is valid. A blob that the newest manifest does not name is not necessary for a load.

### Dry run

Use `--dry-run` to see what a dump selects:

```bash
spx admin ebs dump /mnt/backup/ebs --dry-run
```

```text
Dry run: 3 volumes, 412 objects (2147483648 bytes); 37 objects (100663296 bytes) to copy. Nothing was written.
```

A dry run does steps 1 to 5. It checks that each selected volume is closed, and it writes no blob and no manifest. It creates `<dir>` and `<dir>/.lock` when they do not exist.

## Load

```bash
spx admin ebs load /mnt/backup/ebs
```

```text
spx admin ebs load <dir> [--include P]... [--exclude P]... [--dry-run]
```

`<dir>` is the backup directory. It must hold a `manifest.json`.

| Flag | Function |
| --- | --- |
| `--include` | Keep the volumes whose `<account-id>/<volume-id>` matches the pattern. Repeatable, in order. |
| `--exclude` | Leave out the volumes whose `<account-id>/<volume-id>` matches the pattern. Repeatable, in order. |
| `--dry-run` | Do the pass 1 checks, report the writes, and write nothing. |

The filters select volumes from the backup. With no filter, load selects every volume in the backup. Load always copies the dependencies of each selected volume.

Load runs in two passes.

### Pass 1: checks

Pass 1 writes no object and no record. Load does these checks:

1. It checks that every node uses `viperblockd`. It locks `<dir>/.lock`, and it checks that the manifest names `viperblockd`.
2. It reads each blob of the selected volumes and their dependencies, and compares its size and SHA-256 with the manifest.
3. It checks that the record of each selected volume in the backup is `available`, with no attachment.
4. When a selected volume is encrypted, it compares the local master-key fingerprint with the fingerprint in the manifest.
5. It checks that the account of each selected volume exists on the target, is `ACTIVE`, and has the name in the manifest.
6. It reads the lease stream. When the stream is below the highest epoch in the backup, it checks that no lease exists on the cluster.
7. For each selected volume that exists on the target, it checks that the volume is closed. It also reads the snapshot index of the target. Each snapshot of the volume in the index must be in the `snapshots` list of that volume in the manifest.

If a check fails, load stops and writes nothing.

Use `--dry-run` to stop after pass 1. Load reads the target prefixes and reports the writes of pass 2:

```text
Advance the lease revisions to 9001.
000000000002/vol-0123456789abcdef0: to be replaced; 37 objects (100663296 bytes) to upload, 4 objects to delete.
000000000002/vol-0fedcba9876543210: to be created; 120 objects (503316480 bytes) to upload, 0 objects to delete.
Dependencies: 12 absent objects (50331648 bytes) to upload.
Dry run: nothing was written.
```

The first line shows only when load must advance the lease stream. A dry run also shows each dependency volume prefix (`vol-...`) that has no volume record. This line does not show an AMI prefix or other prefixes. See [Report items](#report-items).

### Pass 2: writes

1. **Advance the lease stream.** Viperblock writes an epoch into the name of each map and chunk object. A new cluster starts its lease stream again at a low number, so a restored volume with higher epochs does not open. When the lease stream is below the highest epoch in the backup, load moves the stream past that epoch. After this step, each new open of a volume receives an epoch above all the epochs in the backup. Load does this step only when no lease exists.
2. **Hold the leases.** Load holds the lease of each selected volume that exists on the target. It does not hold a lease for a new volume. While load holds a lease, no node can open the volume. Load then checks again that the record did not change and that the volume has no dirty marker. It also checks the snapshot index again. Then, for each encrypted volume whose `config.json` is on the target, load reads that `config.json` and merges the write counters into the restored `config.json`. The merged state keeps the higher of the two counters, so the volume does not use an encryption nonce again. The merge also authenticates the two states. If a hold, a check or a merge fails, load releases the leases and stops before it writes an object.
3. **Copy the dependencies.** Under each dependency prefix, load uploads only the objects that are not on the target. It never replaces or deletes an object under a dependency prefix.
4. **Replace the selected volumes.** Under each selected volume prefix, load uploads each object that is different on the target. Then it deletes each object under the prefix that the backup does not name. Then it uploads `config.json`. For an encrypted volume whose `config.json` was on the target, load uploads the merged state from step 2.
5. **Write the snapshot index.** Load adds each restored snapshot to the index when its source volume is in the load or has a record on the target. Load writes the index before it writes a record. Then `DeleteVolume` refuses to delete a source volume that a snapshot reads, from the time that the record of the source volume is visible. If an index write fails, load stops before it writes a record.
6. **Write the records.** Load writes the record of each selected volume byte for byte from the backup. Pass 1 checked that this record is `available`, with no attachment. Load writes a new record only when no record exists, and replaces a record only when it is the record that pass 1 read. It writes each snapshot record that is not on the target, and it does not change a snapshot record that is on the target.
7. **Release the leases.** Load releases each lease that it holds, also when a step fails. Then it prints the report.

Step 4 deletes data. It deletes only objects under the prefixes of the volumes that you selected. Run `--dry-run` first to see the deletes.

### What load refuses

Load refuses to replace a volume when the snapshot index of the target names a snapshot of the volume outside the backup. The backup must have that snapshot in the `snapshots` list of the volume. That snapshot can read data that only the current volume holds. A clobber destroys that data. Load also refuses when it cannot read the snapshot index.

The backup holds a snapshot of a volume only when another selected volume reads that snapshot. So on the same cluster, load also refuses because of a snapshot from before the dump. Delete the snapshot, or leave the volume out of the load.

### When load loses a lease

Load renews each lease that it holds. Each write to a held volume must end before the lease can expire. If a renewal fails, load does not start a new write to that volume, and a write in progress stops before the lease expires.

One failed write or one lost lease stops the whole load. Load does not start a new write to any volume. It releases all the leases that it holds, prints the report, and exits with an error. The report names each volume whose lease load lost:

```text
000000000002/vol-0123456789abcdef0: the lease hold was lost: lease for vol-0123456789abcdef0 was lost during the hold: volume lease store unavailable
```

When load lost a lease but all the writes were complete, the error is `the lease hold was lost for <volume-id>, ...; load these volumes again`.

Do not use the volumes of a failed load. Find the cause, for example a NATS or JetStream failure. Then run the same load again. A second load is safe. It uploads each object that is different and deletes each object that the backup does not name. Then it writes the records again.

### Report items

Load prints these lines. When load fails in pass 2, it prints the lines for the work that it did before the failure.

| Line | Meaning |
| --- | --- |
| `Advanced the lease revisions to <n>.` | Load advanced the lease stream. |
| `<account-id>/<volume-id>: created; <n> objects (<bytes> bytes) uploaded, <n> objects deleted.` | The target had no record of the volume. `replaced` shows when it had a record. |
| `<account-id>/<volume-id>: the data is restored, but the record changed during the load, so the load did not write the record.` | The record changed or was deleted during the load. See [Operator Rules](#operator-rules). |
| `<account-id>/<volume-id>: the lease hold was lost: <error>` | Load lost the lease of the volume. See [When load loses a lease](#when-load-loses-a-lease). |
| `Dependencies: <n> absent objects (<bytes> bytes) uploaded.` | The objects that load added under the dependency prefixes. |
| `Dependency prefix <volume-id> has no volume record on this cluster. Nothing deletes it.` | A source volume is only a dependency. Its objects stay in Predastore, and no command deletes them. Load shows this line only for a volume-ID prefix. |

## Operator Rules

Obey these rules for each dump and load:

- **Do not attach a volume while a load runs.** Load holds the lease of each target volume. No node can open it. But `AttachVolume` does not refuse. If you attach a volume during the load, load leaves the record as attached. Load reports the volume. The instance does not start until load releases the lease.
- **Keep the rebuilt cluster quiet during a load.** Do not launch or start an instance before the load is complete. Load can advance the lease stream only when no volume is open.
- **Load the newest backup.** Do not restore an older backup when a newer backup of the same volume exists. The older backup can reuse encryption nonces of the newer backup. Keep one backup directory for a set of volumes, and dump into it again to update it.
- **Use one run at a time for each directory.** Dump and load hold an exclusive lock on `<dir>/.lock`. A second run on the same directory stops. Do not remove `.lock`.
- **Keep the master key.** A backup of encrypted volumes is not usable without the master key. Keep a copy of the key in a safe location, apart from the backup.
- **Make the accounts equal.** On a rebuilt cluster, create each account with the same ID and name before the load.

## Restore into a Rebuilt Cluster

Use this procedure to move volumes from a cluster that you will destroy into a new cluster.

### On the source cluster

1. Record the accounts. Write down the ID and name of each account, in ID order:

   ```bash
   spx admin account list
   ```

2. Copy the master key to safe media. On a production layout, the file is `/etc/spinifex/viperblock/encryption.key`. Keep it apart from the backup.
3. Close each volume that you will back up. Stop each instance, detach each volume, and wait until each volume is `available`. See [Close a Volume](#close-a-volume).
4. Do a dry run, and examine the counts:

   ```bash
   spx admin ebs dump /mnt/backup/ebs --dry-run
   ```

5. Dump the volumes:

   ```bash
   spx admin ebs dump /mnt/backup/ebs
   ```

6. If the volumes changed after the dump, close them again and dump into the same directory again. Dump copies only the changes.
7. Make sure that the last dump printed `Dumped ...` and exited with status 0. Writes to a volume after the last dump are lost with the source cluster.

### On the target cluster

1. Put the master key on the first node before you run `spx admin init`. With a cluster bootstrap playbook, do this step after provisioning and before bootstrap:
   1. On a new node, the directory does not exist. Create it:

      ```bash
      sudo mkdir -p /etc/spinifex/viperblock
      ```

   2. Copy the key file to `/etc/spinifex/viperblock/encryption.key`. Set its mode to `0600`.

   `spx admin init` uses a key that exists at this path, and gives it to each node that joins. After init, the key has owner `root:spinifex` and mode `0640`. This is correct.
2. Install the cluster. Use the `viperblockd` EBS provider on every node.
3. Create the accounts again, in the same ID order and with the same names:

   ```bash
   spx admin account create --name <account-name>
   ```

   IAM gives account IDs in sequence, from `000000000002`. Examine the result:

   ```bash
   spx admin account list
   ```

   Each account that owns a volume in the backup must have the same ID and name as on the source cluster.
4. Do not launch or start an instance. Make sure that no volume is attached.
5. Mount the backup directory on a node of the cluster.
6. Do a dry run of the load before the load. Examine the volumes, uploads and deletes:

   ```bash
   spx admin ebs load /mnt/backup/ebs --dry-run
   ```

   The line `Advance the lease revisions to N.` shows that load will advance the lease stream. Load does this only when no volume on the cluster is open. So run the load before you start an instance.

7. Load the backup:

   ```bash
   spx admin ebs load /mnt/backup/ebs
   ```

8. Make sure that load reports each volume as created.

   When a volume is from an AMI, load also writes the AMI snapshot record of the system account. The new cluster has no AMI record for the old AMI prefix, and no process deletes that prefix. See [Volumes from an AMI](#volumes-from-an-ami).
9. Launch or start the instances, and attach the restored volumes.

A restored volume record can name a snapshot that has no record on the new cluster. For example, the backup did not hold the snapshot. AWS also shows the `SnapshotId` of a deleted snapshot.

## Replace a Volume on the Same Cluster

Load can replace the data of a volume with the data of an earlier dump on the same cluster.

> **WARNING:** Load deletes the writes to the volume after the dump. You cannot undo a load.

1. Close the volume. See [Close a Volume](#close-a-volume).
2. Do a dry run with a filter for the volume:

   ```bash
   spx admin ebs load /mnt/backup/ebs --exclude "*" --include "*/vol-0123456789abcdef0" --dry-run
   ```

3. Examine the deletes. Load the volume:

   ```bash
   spx admin ebs load /mnt/backup/ebs --exclude "*" --include "*/vol-0123456789abcdef0"
   ```

4. Attach the volume and start the instance.

If the volume has a snapshot on the cluster, load refuses. This applies to a snapshot from before or after the dump. It does not apply when another selected volume of the backup reads the snapshot. Delete the snapshot if you do not need it, or leave the volume out of the load. See [What load refuses](#what-load-refuses).

## The Backup Directory

```text
<dir>/.lock
<dir>/manifest.json
<dir>/blobs/<sha256>
```

| Entry | Content |
| --- | --- |
| `.lock` | The lock file. Dump and load hold `flock(LOCK_EX)` on it for the whole run. |
| `manifest.json` | The commit point. It names each object in the backup, and each object names its blob. |
| `blobs/<sha256>` | The body of one or more objects. Dump stores a body one time, under its SHA-256. |

The manifest holds these fields:

| Field | Content |
| --- | --- |
| `format_version` | `1` |
| `provider` | `viperblockd` |
| `created_at`, `tool_version`, `filters` | The dump time, the `spx` version and the filters |
| `key_fingerprint` | The master-key fingerprint, or empty when no selected volume is encrypted |
| `max_epoch` | The highest epoch in an object key of the backup |
| `accounts[]` | The `account_id` and `account_name` of each account that owns a selected volume |
| `volumes[]` | The `account_id`, `volume_id` and `encrypted` of each selected volume, its `snapshots` in the backup, and the prefixes that it reads (`depends_on`) |
| `objects[]` | The `key`, `size`, `etag` and `sha256` of each object, and its `role`: `selected`, `dependency` or `record` |

Do not edit the manifest or the blobs. Load compares each blob with the SHA-256 in the manifest, and stops when one is different.

Dump does not encrypt the backup. The volume data of an encrypted volume stays encrypted with the master key. The records and the data of an unencrypted volume are plain. Keep the backup on media with access control.

## Troubleshooting

### Dump or Load Stops with "need provider viperblockd on every node"

The full message is `EBS dump and load need provider viperblockd on every node; these nodes use another: <node> (<provider>)`. One or more nodes in `spinifex.toml` use another EBS provider. Dump and load support only `viperblockd`. You cannot back up volumes of another provider with these commands.

### Dump or Load Stops with "the config names no nodes"

The `spinifex.toml` of this node has no `[nodes]` table, so the command cannot find the EBS provider. Run the command on a node of the cluster.

### Dump or Load Stops with "this node's config sets no Predastore bucket"

The node config has no Predastore bucket. Run the command on a node whose `spinifex.toml` has a Predastore table with a bucket.

### Dump or Load Stops with "another dump or load uses the backup directory"

The full message is `another dump or load uses the backup directory: <dir>`. Another dump or load holds `<dir>/.lock`. Wait until it is complete, then run the command again. Do not remove `.lock`.

### Dump or Load Stops with "selected volumes are not closed"

The message starts with `<n> selected volumes are not closed:`. It names each volume with one or more reasons. Load checks only the selected volumes that exist on the target.

| Reason | Action |
| --- | --- |
| `state is <state>` | Wait until the volume is `available`. |
| `attached to <instance-id>` | Stop the instance and detach the volume. |
| `a node holds its lease` | A node has the volume open. Stop the instance and detach the volume, then wait until the volume is `available`. |
| `it has a dirty marker` | A node holds writes to the volume that it did not seal to Predastore. Run `spx admin volumes unsealed` to find the node. Bring the node back into service so that it seals the writes, then run the command again. |

To dump or load the other volumes, leave the named volumes out with `--exclude "<account-id>/<volume-id>"`.

### Dump Stops with "no volume matches the filters"

The filters select no volume. Examine the order of the filters: the last filter that matches decides. Use `--dry-run` to test the filters.

### Dump or Load Stops with "is encrypted and this node has no master key"

The full message is `volume <volume-id> is encrypted and this node has no master key`. A selected volume is encrypted, and `spinifex.toml` on this node sets no `encryption_key_file` for Viperblock. Run the command on a node that has the master key.

### Dump or Load Stops with "load the Viperblock master key"

The command cannot read the file at `encryption_key_file`. Make sure that the file exists and that your user can read it.

### Dump Stops with "changed during the dump"

A selected volume or one of its objects changed while dump copied it. For example, a node opened the volume, someone attached the volume, or a record changed. Dump wrote no manifest, and the previous backup is unchanged. Close the volume again and run the dump again.

### Dump or Load Stops with "this spx reads version 1"

The full message is `the manifest has format version <n>; this spx reads version 1`. Use an `spx` version that reads the format of the backup.

### Load Stops with "load restores only viperblockd"

The full message is `the backup is from provider "<provider>"; load restores only viperblockd`. The backup is not from a `viperblockd` cluster. Load cannot restore it.

### Load Stops with "no volume in the backup matches the filters"

The filters select no volume of the backup. Examine the order of the filters: the last filter that matches decides. Use `--dry-run` to test the filters.

### Load Stops with "the manifest names"

The message is one of these:

- `object <key>: blob has <n> bytes, the manifest names <n>`
- `object <key>: blob sha256 is <sha256>, the manifest names <sha256>`

A blob has a different size or SHA-256 from the manifest. When a blob is not in the backup, the message starts with `object <key>:` and names the file that load cannot open. The message `the backup holds no record of volume <volume-id>` also shows a damaged backup. In each case, the backup is damaged and load wrote nothing. Restore the backup directory from another copy, or dump again from the source cluster when it exists.

### Load Stops with "does not show a closed volume"

The full message is `the backup record of volume <volume-id> does not show a closed volume: <reasons>; load restores only an available volume with no attachment`. The record of the volume in the backup is not `available`, or it has an attachment. Load wrote nothing. Leave the volume out with `--exclude "<account-id>/<volume-id>"`, or dump the volume again when it is closed. The message `the backup record of volume <volume-id> names volume <volume-id>` shows a damaged backup.

### Load Stops with "is encrypted with master key"

The full message is `volume <volume-id> is encrypted with master key <fingerprint>; this node has key <fingerprint>`. The local master key is not the key of the volumes in the backup. Install the master key of the source cluster. On a new cluster, put the key at `/etc/spinifex/viperblock/encryption.key` before `spx admin init`. Do not replace the key on a cluster that holds encrypted volumes. Those volumes do not open with another key.

### Load Stops with an Account Message

The message is one of these:

- `account <account-id> (<name>) is not on this cluster; create it before the load: <error>`
- `account <account-id> has status <status>; load needs ACTIVE`
- `account <account-id> has the name "<name>" on this cluster and "<name>" in the backup`
- `the backup records no account <account-id>`

The account of a selected volume does not exist on the target, is not `ACTIVE`, or has another name. Create the account with the same name, in the same ID order, or activate it. Run `spx admin account list` to compare the IDs and names with the source cluster. To load the other volumes, leave out the volumes of that account with `--exclude "<account-id>/*"`. The last message shows a damaged backup.

### Load Stops with "load advances the revisions only on a cluster with no open volume"

The full message is `the lease revisions (<n>) are below the backup's highest epoch (<n>), and <n> volumes are open; load advances the revisions only on a cluster with no open volume`. In pass 2, the message is `VIPERBLOCK_VOLUME_LEASES holds <n> lease entries, so its revisions cannot advance to <n>`.

The lease stream must move past the epochs of the backup, and a node has a volume open. Stop each instance and detach each volume on the target cluster. Wait until no volume is open, then run the load again.

### Dump or Load Stops with "open the IAM accounts bucket"

The message starts with `open the IAM accounts bucket spinifex-accounts:`. The command cannot open the accounts bucket, and it does not create it. Make sure that the cluster runs, that IAM started, and that NATS and JetStream are healthy. Then run the command again.

### Load Stops with "open the lease bucket" or "open the snapshot index"

The message starts with `open the lease bucket VIPERBLOCK_VOLUME_LEASES:` or `open the snapshot index spinifex-volume-snapshots:`. Load cannot open a JetStream bucket that it needs. A running cluster has both buckets. Make sure that the cluster runs and that NATS and JetStream are healthy, then run the load again.

### Load Stops with "which the backup does not hold"

The full message is `volume <volume-id> has snapshot <snapshot-id>, which the backup does not hold; a replace would delete the data that it reads`. The snapshot index of the target names a snapshot of a selected volume that is not in the `snapshots` list of that volume in the backup. On the same cluster, this can be a snapshot from before the dump. A clobber destroys data that the snapshot reads. Load refuses, and writes nothing. Do one of these steps:

- Delete the snapshot if you do not need it, then run the load again.
- Leave the volume out of the load with `--exclude "<account-id>/<volume-id>"`.

When load cannot read the snapshot index, the message is `volume <volume-id>: read the snapshot index: <error>` or `volume <volume-id>: the snapshot index entry cannot be read: <error>`. Make sure that NATS and JetStream are healthy, then run the load again.

### Load Stops with "hold the lease"

The message starts with `volume <volume-id>: hold the lease:`. Load cannot hold the lease of a volume that exists on the target. For example, a node opened the volume after pass 1. Load released the other leases and wrote no object. Close the volume, then run the load again.

### Load Stops with "after the checks"

The message is one of these:

- `volume <volume-id>: the record changed after the checks: changed during the dump`
- `volume <volume-id>: a dirty marker was written after the checks: changed during the dump`

The volume changed between pass 1 and the lease hold of pass 2. Load released the leases and wrote no object. Close the volume, then run the load again.

### Load Stops with "merge config.json"

The message starts with `volume <volume-id>: merge config.json: merge state:`. The `config.json` of an encrypted volume on the target, or in the backup, does not authenticate with the master key of this node. Load released the leases and wrote no object. Make sure that the node has the correct master key. If the `config.json` on the target is damaged, examine the volume before you run the load again.

### Load Stops with "lost during the hold" or "the lease hold was lost"

The message is one of these:

- `volume <volume-id>: stopped before the write: lease for <volume-id> was lost during the hold: volume lease store unavailable`
- `volume <volume-id>: put <key>: <error>`, when a write in progress stops at the lease deadline
- `the lease hold was lost for <volume-id>, ...; load these volumes again`

Load lost the lease of a volume, or a write failed. Load stopped the whole load and released all the leases. See [When load loses a lease](#when-load-loses-a-lease).

### Load Reports that the Record Changed during the Load

The report line is `<account-id>/<volume-id>: the data is restored, but the record changed during the load, so the load did not write the record.` Someone attached the volume, or changed or deleted its record, while load ran. Load restored the data but did not write the record. Detach the volume, then run the load again for that volume.
