---
title: "Object Dump and Load"
seoTitle: "Copy S3 Objects with spx admin s3 dump and load — Spinifex Docs"
description: "Write the objects of an S3-compatible store to an archive with spx admin s3 dump, and write an archive into a store with spx admin s3 load."
category: "Admin"
tags:
  - storage
  - s3
  - predastore
  - export
  - cli
resources:
  - title: "Predastore Distributed Storage"
    url: "/docs/predastore-distributed-storage"
  - title: "Spinifex Admin CLI"
    url: "/docs/spinifex-admin-cli"
---

# Object Dump and Load

> Copy the objects of an S3-compatible store to an archive, and from an archive into a store.

## Table of Contents

- [Overview](#overview)
- [Selecting the Store](#selecting-the-store)
- [Dump](#dump)
- [Load](#load)
- [Filters](#filters)
- [Renaming Buckets](#renaming-buckets)
- [Encrypting and Moving an Archive](#encrypting-and-moving-an-archive)
- [The Archive Layout](#the-archive-layout)
- [Limits](#limits)
- [Troubleshooting](#troubleshooting)

---

## Overview

`spx admin s3 dump` reads objects from a store and writes them to one archive. `spx admin s3 load` reads an archive and writes its objects into a store. The store can be this cluster's Predastore or any S3-compatible endpoint, and the two commands can use different stores.

Dump and load copy objects only. They do not copy JetStream state, Predastore metadata, keys or configuration. An archive is therefore not a backup of the platform.

Load never deletes an object. It does not replace an object, with one exception for objects above 5 GiB (see [Objects above 5 GiB](#objects-above-5-gib)). If load stops, it writes a report of what it wrote, and you decide what to do with those objects.

## Selecting the Store

Both commands use the same store flags as `spx admin s3 status`:

| Flag | Default |
| --- | --- |
| `--endpoint-url` | This cluster's Predastore, from this node's config |
| `--region` | This node's Predastore Region. With `--endpoint-url`, the Region of the AWS config. |
| `--ca-bundle` | This node's CA |
| `--profile` | The AWS credential chain. Use it only with `--endpoint-url`. |

## Dump

```bash
spx admin s3 dump s3://my-bucket -o my-bucket.tar.zst
```

The source is one of these:

- `s3://` (the default): every bucket that `ListBuckets` returns for your credential.
- `s3://bucket`: one bucket.
- `s3://bucket/prefix`: the keys below the prefix. Dump treats the prefix as a directory, as `aws s3 sync` does. `s3://b/logs` selects `logs/a` but not `logs-old/a`.

Dump lists the source first, and prints the object count and bytes of each bucket and the total. Then it reads each object and writes it to the archive. The archive is compressed with zstd. Use `--no-compress` to write a plain tar stream.

With `-o <file>`, dump does these checks before it writes:

- If `<file>` exists, dump stops. A dump never replaces a file.
- If the filesystem of `<file>` has not enough free space for the archive without compression, dump stops.

Dump writes to a temporary file in the same directory, named `.<file>.*.partial`. When the archive is complete, dump syncs the file and links it to `<file>`. If the dump fails or you interrupt it, dump removes its temporary file, and `<file>` does not exist.

With no `-o`, or with `-o -`, the archive goes to stdout and the summary goes to stderr. Dump does not write an archive to a terminal.

Use `--dry-run` to see what a dump selects. It prints the totals, does the `-o` checks, and writes nothing.

If an object is deleted after the listing, dump records it as skipped and continues. Any other read error stops the dump.

Dump stops before it writes in these conditions:

- A selected bucket is in a Region other than the store's Region. The error names each bucket and its Region. Dump each Region in a separate run with `--region`, and leave the other buckets out with `--exclude "<bucket>/*"`.
- A selected key has a `.` or `..` path segment. Leave the key out with `--exclude`.

## Load

```bash
spx admin s3 load my-bucket.tar.zst
```

Load reads a file, or stdin when you give `-` or no file. It detects zstd compression from the archive. It does not read an archive from a terminal.

Load runs in two passes.

**Pass 1 makes no write.** Load reads the manifest, applies the filters and the renames, and looks for each target key in each target bucket that exists. If a target key exists, load stops and lists the keys. With `--skip-existing`, load leaves those objects as they are and loads the other objects.

Use `--dry-run` to stop after pass 1. Load prints the buckets to create, the objects to write and the objects to skip.

**Pass 2 writes.** Load creates each missing bucket before it writes an object. Then it writes each object only when its body matches the size and SHA-256 in the archive, and its content type and user metadata match their SHA-256. Each write of an object of 5 GiB or less is conditional (`If-None-Match: *`), so load does not replace an object that another client writes after pass 1. If that occurs, load stops, or skips the key with `--skip-existing`. A larger object has a short window (see [Objects above 5 GiB](#objects-above-5-gib)).

When the archive is complete and every object is written or skipped, load prints the counts:

```text
Loaded 5 objects, skipped 0, created 1 buckets.
```

### Objects above 5 GiB

AWS and Predastore accept at most 5 GiB in one `PutObject`. Load writes a larger object with a multipart upload:

1. Load starts an upload with the content type and the metadata of the object.
2. It sends the parts from the spool file, one at a time. A part is 64 MiB, or larger when the object needs more than 10,000 parts.
3. It checks that the target key does not exist. If the key exists, load aborts the upload, then stops, or skips the key with `--skip-existing`.
4. It completes the upload.

`--dry-run` shows `(multipart)` after the size of each object that load writes in parts. The label uses the size in the archive listing. Load uses the size of the verified body to select the write path.

**The replace window.** The complete of step 4 has no condition, because Predastore does not accept `If-None-Match` on `CompleteMultipartUpload`. If another client writes the target key after the check of step 3 and before the store publishes the completed object, load replaces the object of that client. The window starts at the `HeadObject` reply and ends when the complete finishes. Predastore writes the whole object again during the complete, so the window can be minutes long for a large object. It does not include the time to send the parts. Objects of 5 GiB or less do not have this window.

**The complete can take minutes.** Predastore writes the whole object again before it replies to the complete. Load waits up to 2 minutes plus 1 minute for each GiB of the object. If the complete does not reply in that time, load stops and puts the key in `uncertain`.

The largest object is the limit of the store: 5 TiB on Predastore, and 48.8 TiB on AWS.

### Spool space

Load writes each object body to a temporary file before it writes the object to the store. It checks the body there first. The temporary directory must have free space for the largest object in the archive. Load removes each temporary file after the write.

Load uses `TMPDIR`, or `/tmp` when `TMPDIR` is not set. If `/tmp` is a tmpfs, it holds the body in memory. For large objects, set `TMPDIR` to a directory on a disk:

```bash
TMPDIR=/var/tmp spx admin s3 load my-bucket.tar.zst
```

### Buckets in us-east-1

On an S3 store in `us-east-1`, `CreateBucket` for a bucket that you already own returns success and resets the bucket ACL. Load cannot tell that bucket from a new bucket, so it does not create buckets in `us-east-1`. It stops before it writes an object, and the error names the bucket.

Create the target buckets first, then run the load again:

```bash
aws s3api create-bucket --bucket my-bucket-copy --endpoint-url https://s3.example.com
```

### The failure report

Load stops on an error, on an incomplete or changed archive, and on SIGINT or SIGTERM. It exits with a non-zero status and deletes nothing. Each object that it wrote is complete and correct, because load checked the body before the write.

Load prints the counts and the path of a JSON report to stderr:

```text
Load stopped: 2 objects written, 0 skipped, 1 buckets created. Nothing was deleted.
Report: /tmp/spx-s3-load-report-1234567890.json
```

The report is in `TMPDIR`. It holds the error, the buckets that load created, each key that it wrote with its `etag` and `version_id`, each key that it skipped, each key in `uncertain`, and each multipart upload in `open_uploads`. The error shows only the scheme and host of an endpoint URL and hides the message text of an S3 error reply, because they can hold a token. The S3 error code stays.

A key is in `uncertain` when its write failed and the store did not refuse it, for example because the connection closed. The store can hold an object that load wrote, an object that another client wrote, or no object. Load prints the count to stderr. An `uncertain` entry has no ETag, so it does not show that load wrote the object.

```json
{
  "time": "2026-12-02T06:00:00Z",
  "complete": false,
  "error": "incomplete archive: the stream ends before end.json",
  "created_buckets": ["my-bucket-copy"],
  "written": [
    {"bucket": "my-bucket-copy", "key": "a.txt", "etag": "\"5d41402abc4b2a76b9719d911017c592\""}
  ],
  "skipped": [],
  "uncertain": [],
  "open_uploads": []
}
```

A multipart upload is in `open_uploads` when load could not close it. The upload can hold parts, and the store keeps them until you abort it. Load does not abort the upload of an `uncertain` complete, because the complete can have written the object. Check each entry, then abort the upload:

```bash
aws s3api abort-multipart-upload --bucket my-bucket-copy --key big.bin --upload-id <upload_id>
```

An entry with no `upload_id` is a start whose reply did not come. Find the upload with `list-multipart-uploads`. Another client can have an upload open for the same key, so abort an upload only when its `Initiated` time and initiator match the failed load and no other client uses the key:

```bash
aws s3api list-multipart-uploads --bucket my-bucket-copy --prefix big.bin
```

Use the report to continue or to undo the load:

- **To continue,** correct the cause and run the same load again with `--skip-existing`. Load skips the keys that it wrote before and writes the remaining keys.
- **To undo,** delete the keys in `written`, then the buckets in `created_buckets`. A matching ETag does not prove that an object is the one load wrote: another client can write the same body with other metadata, and the ETag is the same.
  - When the report gives a version ID that is not `null`, delete that version (`aws s3api delete-object --version-id`). This deletes only the object that load wrote.
  - When the version ID is `null` or empty, use the rules for an unversioned bucket below. In a bucket with versioning suspended, a later write by another client also has the version ID `null`.
  - In an unversioned bucket that load created (in `created_buckets`), delete the keys only when no other client had access to the bucket after the load started.
  - In an unversioned bucket that existed before the load, the report cannot show that a key still holds the object that load wrote. Delete the key only when you have other proof, for example the store's access log.
  - Do not delete an `uncertain` key because of the report. Delete it only when you have other proof that the load wrote it.

## Filters

`--include` and `--exclude` are the filters of `aws s3 sync`. You can give each flag more than one time, and the order is important:

- Each object is included at the start.
- The filters apply in command-line order, and the last filter that matches the path decides.
- `*` matches any characters, `/` included. `?` matches one character. `[seq]` and `[!seq]` match one character in or not in the set.
- A pattern that starts with `/` is not relative to the source, so it matches no object.

A pattern is relative to the source:

| Source | Path that the pattern matches | Example |
| --- | --- | --- |
| `s3://` | `bucket/key` | `--exclude "logs/*"` leaves out the bucket `logs` |
| `s3://bucket` | `key` | `--exclude "logs/*"` leaves out the keys below `logs/` |
| `s3://bucket/prefix` | the key below `prefix/` | `--exclude "*.tmp"` leaves out each `.tmp` key below the prefix |

This dump keeps only the `.log` keys of every bucket:

```bash
spx admin s3 dump --exclude "*" --include "*.log" -o logs.tar.zst
```

If you give the two filters in the opposite order, `--exclude "*"` matches last and the dump selects no object.

Load applies its filters to the path `bucket/key` as it was dumped, before the renames. This load writes only the bucket `photos` from an archive of every bucket:

```bash
spx admin s3 load all.tar.zst --exclude "*" --include "photos/*"
```

## Renaming Buckets

`--rename src:dest` loads the objects of bucket `src` into bucket `dest`. You can give it more than one time. It renames buckets only, not keys. Load applies the renames after the filters, so the filters use the dumped names.

```bash
spx admin s3 load my-bucket.tar.zst --rename my-bucket:my-bucket-copy
```

Load stops before it writes in these conditions:

- `src` is not a bucket in the archive.
- Two buckets go into one destination, for example by two renames, or by a rename into the name of another bucket in the archive.
- `dest` is not a valid bucket name.

The bucket `src` in the target store does not change.

## Encrypting and Moving an Archive

Dump and load do not encrypt or send data. Use a pipe for these steps. With [age](https://age-encryption.org):

```bash
spx admin s3 dump s3://my-bucket | age -r age1example... > my-bucket.tar.zst.age
age -d -i key.txt my-bucket.tar.zst.age | spx admin s3 load -
```

With GnuPG and a passphrase:

```bash
spx admin s3 dump s3://my-bucket | gpg -c -o my-bucket.tar.zst.gpg
gpg -d my-bucket.tar.zst.gpg | spx admin s3 load -
```

To copy objects from one store to another with no local file:

```bash
spx admin s3 dump s3://my-bucket | ssh other-node spx admin s3 load -
```

With a pipe, dump cannot check free space, and a failed dump can leave part of an archive in the file that the next command writes. Load finds that the archive is incomplete and stops with a report. Make sure that `dump` exits with status 0 before you keep the file. In bash, `set -o pipefail` gives the failure of any command in the pipe.

## The Archive Layout

An archive is a POSIX tar stream. With compression, one zstd stream holds the full tar stream. The entries are in this order:

| Entry | Content |
| --- | --- |
| `manifest.json` | The format version (`1`), the source, the filters, the creation time, the `spx` version, the buckets, and each selected object with its index, bucket, key and size at list time |
| `objects/000000001` | The body of object 1 |
| `objects/000000001.json` | The bucket, key, size, SHA-256, ETag, content type, user metadata and last modified time of object 1, as dump read it, and the SHA-256 of the ETag, content type, user metadata and last modified time |
| `objects/000000002`, ... | The next objects, in manifest order |
| `end.json` | The count of objects written, and each skipped object with the reason |

A key is never a path in the archive. Keys are only data in the JSON entries.

An archive is complete only when all of these are true:

- `end.json` is present.
- The tar stream ends with its end-of-archive blocks.
- The zstd stream, when used, ends without an error.
- Each object in the manifest has a body and a record, or a skipped entry.
- The bucket and key of each record are those of the manifest.

Load reports any other archive as incomplete or corrupt.

## Limits

- **One account.** `ListBuckets` returns the buckets of your credential's account only. Load creates buckets in the account of the loading credential. To copy more than one account, do one dump for each account.
- **Current objects only.** An archive holds the current version of each object, its content type and its user metadata. It holds no earlier versions, versioning state, bucket policies, ACLs, tags, lifecycle rules or encryption settings.
- **Object size.** Load writes an object above 5 GiB with a multipart upload (see [Objects above 5 GiB](#objects-above-5-gib)). The store refuses an object above its own limit: 5 TiB on Predastore.
- **Keys that end in `/`.** Predastore writes the key `dir/` as `dir`. Load refuses an archive that selects a key that ends in `/`, before it writes anything. Add `--exclude "*/"` to load the other keys. With `--endpoint-url`, load cannot find the type of the store, so it also refuses these keys. If you know that the endpoint keeps the final `/`, for example AWS S3, add `--endpoint-keeps-trailing-slash` to load them. On this cluster's Predastore, load always refuses them.
- **Memory.** Dump and load keep the object list in memory, about 200 bytes for each object.

## Troubleshooting

### Dump Stops with "selected buckets are not in Region"

Your account has buckets in more than one Region. Dump each Region with its own `--region`, and add `--exclude "<bucket>/*"` for each bucket of the other Regions.

### Load Stops with "target objects exist"

The target store holds one or more of the keys. Use `--rename` to load into a new bucket, or add `--skip-existing` to keep the objects that exist and load the others.

### Load Stops with "create it first"

The store does not create buckets for load, for example an S3 store in `us-east-1`. Create the named buckets, then run the load again. See [Buckets in us-east-1](#buckets-in-us-east-1).

### Load Stops with "the store can drop the final / of a key"

The archive has keys that end in `/`, for example directory markers from AWS. The error lists the keys. Add `--exclude "*/"` to load the other keys. With `--endpoint-url` and an endpoint that keeps the final `/`, add `--endpoint-keeps-trailing-slash`. See [Limits](#limits).

### Load Stops with "no space left on device"

The temporary directory cannot hold an object body. Set `TMPDIR` to a directory with more free space. See [Spool space](#spool-space).
