---
title: "S3 Buckets"
seoTitle: "S3 Bucket Backup and Restore with spx — Spinifex Docs"
description: "Back up the S3 buckets of a Spinifex cluster to an archive file with spx admin s3 dump, and restore them to the same or a new cluster with spx admin s3 load."
category: "Admin"
tags:
  - backup
  - restore
  - s3
  - cli
resources:
  - title: "EBS Backup and Restore"
    url: "/docs/ebs-backup-and-restore"
  - title: "Spinifex Admin CLI"
    url: "/docs/spinifex-admin-cli"
  - title: "Predastore Distributed Storage"
    url: "/docs/predastore-distributed-storage"
---

# S3 Buckets

> Back up S3 buckets to an archive file, and restore them to a cluster.

## Table of Contents

- [Overview](#overview)
- [Prerequisites](#prerequisites)
- [Instructions](#instructions)
- [Troubleshooting](#troubleshooting)

---

## Overview

S3 buckets hold objects (files). `spx admin s3 dump` writes the objects of your buckets to one archive file. `spx admin s3 load` restores the objects from that file.

A backup holds only the objects. It does not hold instances, accounts, users, access keys or cluster settings. To back up EBS volumes, see [EBS Backup and Restore](/docs/ebs-backup-and-restore).

Use the two commands for these tasks:

- **Keep a copy of your buckets.** Write the objects of one bucket or all buckets to one archive file.
- **Copy objects to a different location.** Restore the archive into a new bucket or into another cluster.

A restore never deletes an object, and it does not replace an object that exists. If an object with the same name exists, the restore stops before it writes, or skips that object if you tell it to. Objects larger than 5 GiB have one exception. See [Large Objects](#large-objects).

The archive holds the current version of each object, with its content type and metadata. It does not hold earlier versions, bucket policies, ACLs, tags, lifecycle rules or encryption settings.

## Prerequisites

- **A cluster node.** Run the commands on a node of the cluster, as a member of the `spinifex` group. You can also use the wrapper script `/usr/local/share/spinifex/spx-as-spinifex.sh`.
- **Free space.** The archive file needs space for the selected objects. A restore also needs temporary space for the largest object. See [Temporary Space](#temporary-space).

## Instructions

## Back Up Buckets

Give the data to back up and an archive file name:

```bash
spx admin s3 dump s3://my-bucket -o my-bucket.tar.zst
```

| Source | Backs up |
| --- | --- |
| `s3://` | All your buckets |
| `s3://my-bucket` | One bucket |
| `s3://my-bucket/logs` | The objects in the `logs/` folder of one bucket |

To see the object count and size, and to check the free space, do a test run first. It writes nothing.

```bash
spx admin s3 dump s3://my-bucket -o my-bucket.tar.zst --dry-run
```

The command never replaces a file. If `my-bucket.tar.zst` exists, it stops. If the backup fails, no archive file is left.

## Restore Buckets

Do a test run first. It shows the buckets to create and the objects to write, and it writes nothing.

```bash
spx admin s3 load my-bucket.tar.zst --dry-run
```

Then restore the objects:

```bash
spx admin s3 load my-bucket.tar.zst
```

The restore puts each object back in the bucket that it came from, and creates the bucket if necessary. It then shows a summary:

```text
Loaded 5 objects, skipped 0, created 1 buckets.
```

Use these options to change what the restore does:

| Option | Function |
| --- | --- |
| `--rename my-bucket:my-bucket-copy` | Restore into a different bucket. You can give this option more than one time. |
| `--skip-existing` | Keep objects that already exist, and restore the other objects. |
| `--exclude "*" --include "photos/*"` | Restore only the `photos` bucket. Patterns match `bucket/object-name`, as in the archive. |

### Large Objects

The restore sends an object larger than 5 GiB in parts. The test run shows `(multipart)` after the size of each of these objects. At the end, the cluster joins the parts into one object. The restore waits up to 2 minutes, plus 1 minute for each GiB of the object, for this step to complete.

> [!WARNING]
> Do not write to the target buckets while a restore runs. A large object in the archive can replace an object that another client writes with the same name at the same time.

### Temporary Space

The restore keeps each object in a temporary directory before it writes it. If `/tmp` is small, set `TMPDIR` to a directory with more space:

```bash
TMPDIR=/var/tmp spx admin s3 load my-bucket.tar.zst
```

## If a Restore Stops

A restore that stops deletes nothing. Each object that it wrote is complete. It shows the path of a report file that lists each object that it wrote:

```text
Load stopped: 2 objects written, 0 skipped, 1 buckets created. Nothing was deleted.
Report: /tmp/spx-s3-load-report-1234567890.json
```

To continue, correct the fault and run the same command again with `--skip-existing`.

If the restore stopped during a large object, the report can list the upload in `open_uploads`. An open upload uses storage until you cancel it. Cancel each upload with the bucket, object name and `upload_id` from the report:

```bash
aws s3api abort-multipart-upload --bucket my-bucket --key big.bin --upload-id <upload_id>
```

If an entry has no `upload_id`, find the upload:

```bash
aws s3api list-multipart-uploads --bucket my-bucket --prefix big.bin
```

Cancel it only when its start time matches the failed restore and no other client uses that object name.

## Copy Buckets to Another Cluster

To copy objects directly to a node of another cluster with no local file:

```bash
spx admin s3 dump s3://my-bucket | ssh other-node spx admin s3 load -
```

## Encrypt an Archive

The tool does not encrypt the archive. To encrypt it, send the output to an encryption tool, for example GnuPG. The `set -o pipefail` line tells the shell to report an error from any command in the pipe.

```bash
set -o pipefail
spx admin s3 dump s3://my-bucket | gpg -c -o my-bucket.tar.zst.gpg
```

With a pipe, the command cannot check free space. Before you keep the file, make sure that the dump command shows no error.

To restore an encrypted archive, decrypt it into the restore command:

```bash
gpg -d my-bucket.tar.zst.gpg | spx admin s3 load -
```

## Limits

- **One account for each backup.** The commands use the storage credentials of the node. A backup holds only the buckets of the account that owns those credentials, and a restore creates buckets in that account.
- **One Region for each backup.** If you have buckets in more than one Region, back up each Region separately with `--region`.
- **5 TiB for each object.** The cluster cannot store an object larger than 5 TiB.

## Troubleshooting

### Backup Stops with `selected buckets are not in Region`

Your buckets are in more than one Region. Back up each Region separately with `--region`. Leave the buckets of other Regions out with `--exclude "<bucket>/*"`.

### Restore Stops with `target objects exist`

Some objects already exist. Use `--rename` to restore into a new bucket, or add `--skip-existing`.

### Restore Stops with `no space left on device`

The temporary directory is full. Set `TMPDIR` to a directory with more free space. See [Temporary Space](#temporary-space).

### Restore Stops with `incomplete archive`

The archive file is not complete, for example because the backup failed. Make the backup again.
