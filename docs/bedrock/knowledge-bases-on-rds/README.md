---
title: "Bedrock Knowledge Bases on Your Own RDS PostgreSQL"
seoTitle: "Bedrock Knowledge Bases on RDS PostgreSQL — Spinifex Docs"
description: "Store Bedrock knowledge base vectors in your own RDS PostgreSQL instance on Spinifex: prepare the database, set up the IAM role and create the knowledge base."
category: "Bedrock"
tags: ["bedrock", "knowledge-base", "rds", "pgvector", "iam"]
---

# Bedrock Knowledge Bases on Your Own RDS PostgreSQL

## Overview

A Bedrock knowledge base on Spinifex keeps its vectors in an RDS PostgreSQL instance that you own. You prepare the database. Spinifex reads and writes only the table that you name, and only as a database role that you create. This guide shows how to prepare the database, set up the IAM execution role, create the knowledge base and delete it.

## Prerequisites

- A running Spinifex cluster and the AWS CLI configured for it.
- An RDS PostgreSQL instance launched from a current Spinifex RDS image. An instance from an older image is refused. Launch a new instance, or restore a snapshot into a new instance.
- Network access from your workstation to the instance, to run `psql` as the master user.
- An S3 bucket that holds the source documents.
- An embedding model that is staged and served on the cluster. Ask your Spinifex operator. If the model is not served when you start the first sync, the ingestion job fails with `ModelNotReadyException`. To use `retrieve-and-generate`, a text model must also be staged and served.
- Python 3 with `boto3` (Step 4).

## Instructions

## Step 1. Prepare the database

Connect to the database as the master user. Run each statement. Replace `<dimension>` with the output size of your embedding model (for example `1024` for Titan Text Embeddings V2) and `<role-name>` with the name of the IAM execution role that you create in Step 2.

```sql
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE public.chunks (
  id        uuid PRIMARY KEY,
  embedding vector(<dimension>),
  chunks    text,
  metadata  jsonb
);

CREATE INDEX ON public.chunks USING hnsw (embedding vector_cosine_ops);

CREATE ROLE "<role-name>";
GRANT USAGE ON SCHEMA public TO "<role-name>";
GRANT SELECT, INSERT, DELETE ON public.chunks TO "<role-name>";
```

The index is optional. The database role must have exactly the same name as the IAM execution role. Do not add the role to `rds_superuser` and do not give it superuser rights. Spinifex refuses a privileged role.

> [!NOTE]
> The column names above are the AWS defaults. To use other names, set them in `fieldMapping` in Step 4.

## Step 2. Create the execution role

Create an IAM role that trusts `bedrock.amazonaws.com`:

```bash
aws iam create-role --role-name <role-name> \
  --assume-role-policy-document '{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"bedrock.amazonaws.com"},"Action":"sts:AssumeRole"}]}'
```

Attach a policy that allows these actions:

```bash
aws iam put-role-policy --role-name <role-name> --policy-name kb-access \
  --policy-document '{"Version":"2012-10-17","Statement":[
    {"Effect":"Allow","Action":["rds:DescribeDBInstances","rds-data:ExecuteStatement","rds-data:BatchExecuteStatement"],"Resource":"arn:aws:rds:<region>:<account-id>:db:<db-instance-id>"},
    {"Effect":"Allow","Action":["s3:ListBucket"],"Resource":"arn:aws:s3:::<bucket>"},
    {"Effect":"Allow","Action":["s3:GetObject"],"Resource":"arn:aws:s3:::<bucket>/*"}]}'
```

The user that creates the knowledge base also needs `iam:PassRole` on this role.

## Step 3. Write the request file

Save this as `kb.json`:

```json
{
  "name": "<kb-name>",
  "roleArn": "arn:aws:iam::<account-id>:role/<role-name>",
  "storageConfiguration": {
    "type": "RDS",
    "rdsConfiguration": {
      "resourceArn": "arn:aws:rds:<region>:<account-id>:db:<db-instance-id>",
      "databaseName": "<database>",
      "tableName": "public.chunks",
      "fieldMapping": {
        "primaryKeyField": "id",
        "vectorField": "embedding",
        "textField": "chunks",
        "metadataField": "metadata"
      }
    }
  },
  "knowledgeBaseConfiguration": {
    "type": "VECTOR",
    "vectorKnowledgeBaseConfiguration": {
      "embeddingModelArn": "arn:aws:bedrock:<region>::foundation-model/amazon.titan-embed-text-v2:0",
      "embeddingModelConfiguration": {
        "bedrockEmbeddingModelConfiguration": {"dimensions": <dimension>}
      }
    }
  }
}
```

Do not add `credentialsSecretArn`. Spinifex refuses it. Only `VECTOR` knowledge bases, RDS instances (not Aurora clusters) and S3 data sources are supported.

## Step 4. Create the knowledge base

The AWS CLI and the SDKs that check required members, such as boto3 and the Go SDK, reject this request before they send it, because they require `credentialsSecretArn`. Turn off parameter validation in the AWS CLI or in the SDK.

In the AWS CLI, add `parameter_validation = false` to the profile in `~/.aws/config`:

```ini
[profile spinifex]
parameter_validation = false
```

Then send the request with the `kb.json` file from step 3:

```bash
AWS_PROFILE=spinifex aws bedrock-agent create-knowledge-base --cli-input-json file://kb.json
```

In boto3, set `parameter_validation=False` in the client configuration:

```python
import json, boto3
from botocore.config import Config

client = boto3.client(
    "bedrock-agent",
    region_name="<region>",
    endpoint_url="<spinifex-endpoint>",
    config=Config(parameter_validation=False),
)
print(client.create_knowledge_base(**json.load(open("kb.json"))))
```

Spinifex checks the database when it creates the knowledge base. If the check passes, the response shows the knowledge base ID.

## Step 5. Add a data source and ingest

Create a data source with the S3 bucket, then start an ingestion job:

```bash
aws bedrock-agent create-data-source --knowledge-base-id <kb-id> --name <source-name> \
  --data-source-configuration '{"type":"S3","s3Configuration":{"bucketArn":"arn:aws:s3:::<bucket>"}}' \
  --data-deletion-policy DELETE

aws bedrock-agent start-ingestion-job --knowledge-base-id <kb-id> --data-source-id <data-source-id>
```

`--data-deletion-policy` is `DELETE` (the default) or `RETAIN`.

## Step 6. Query the knowledge base

After the ingestion job completes, retrieve the best matching chunks (not yet verified on a live cluster):

```bash
aws bedrock-agent-runtime retrieve --knowledge-base-id <kb-id> \
  --retrieval-query '{"text":"<question>"}'
```

To get an answer from a model instead, use `aws bedrock-agent-runtime retrieve-and-generate` with the same knowledge base ID (not yet verified).

## Step 7. Delete a data source or knowledge base

> [!WARNING]
> With the `DELETE` policy, deleting a data source removes its rows from your table. Use `RETAIN` to keep the rows.

```bash
aws bedrock-agent delete-data-source --knowledge-base-id <kb-id> --data-source-id <data-source-id>
```

The record moves to `DELETING` and the call returns at once. A background task removes the rows of that data source only, then removes the record. It never drops your table, your database or your instance. A new ingestion job on a `DELETING` data source returns `ConflictException`.

> [!IMPORTANT]
> Keep the execution role and its policy until the delete of the knowledge base is complete. The background task assumes the role to remove the rows. If you delete the role first, the knowledge base stays in `DELETING`. To correct this, see Troubleshooting.

## Step 8. Remove the old vector appliance (upgrades only)

Older Spinifex versions ran a shared vector database named `ochre-vector-pg`. Spinifex no longer uses it and does not remove it. An operator removes the items below. Knowledge bases that used the appliance must be created again on your own instance.

> [!WARNING]
> These steps delete data. Check that nothing else uses these resources.

Items marked "not yet verified" are not yet tested on a live cluster.

1. Delete the RDS instance `ochre-vector-pg` as the system account (`000000000000`) with `aws rds delete-db-instance`. Not yet verified.
2. Delete the NATS KV bucket `ochre-vector-platform` with `nats kv del ochre-vector-platform`. Not yet verified.
3. Delete the S3 bucket `ochre-vector-backups` in the system account, with its objects. Not yet verified.
4. Delete the network interface on each node that has the tag `spinifex:ochrevector-role=daemon-port` with `aws ec2 delete-network-interface`. If a host crashed, also run `ovs-vsctl del-port br-int vhp-<eni-id>` on that host. Not yet verified.
5. Remove the old `ochre_vector` keys `enabled`, `embedding_model` and `postgres_image` from `spinifex.toml`. Spinifex ignores them, so this is optional.

## Conclusion

Your knowledge base now stores its vectors in your own database. To launch the database, see the [RDS quickstart](/docs/rds-quickstart).

## Troubleshooting

The errors that start with "the RDS instance" come from create-knowledge-base. They read "the RDS instance … cannot be used as the store: <reason>".

### The knowledge base database role does not exist

The database has no role with the name of the execution role. Run the `CREATE ROLE` statement in Step 1. The name must match the last part of the role ARN.

### The knowledge base database role is not allowed

The role has superuser, createrole, createdb, bypassrls or replication rights, or it is a member of `rds_superuser`. Use a plain role with only the grants in Step 1.

### The database does not exist

The `databaseName` is wrong. List the databases with `\l` in `psql` and correct the request.

### The knowledge base table is missing or not visible to the role

The table does not exist, or the role cannot read it. Check the `tableName` (use `schema.table` for a schema other than `public`). Grant `USAGE` on the schema and `SELECT` on the table.

### A mapped knowledge base column is missing

A name in `fieldMapping` does not match a column. The four mapped columns must be different columns.

### The vector column dimension does not match the embedding model

The `vector(<dimension>)` size differs from `dimensions` in the request. Use one value in both places.

### A mapped knowledge base column has the wrong type

The vector column must be `vector(<dimension>)`, the text column `text`, `varchar` or `bpchar`, and the metadata column `json` or `jsonb`.

### The instance runs guest software that cannot serve a knowledge base

The instance uses an old RDS image. Launch a new instance from a current image, or restore a snapshot into a new instance.

### The RDS DB instance does not exist in your account

The `resourceArn` must be `arn:aws:rds:<region>:<account-id>:db:<db-instance-id>` for an instance in your account and region.

### ValidationException: the role cannot be assumed by Bedrock

The execution role does not trust `bedrock.amazonaws.com`. Correct the trust policy in Step 2.

### AccessDeniedException: the knowledge base execution role cannot be authorized

The execution role does not allow one of the actions in Step 2 on the instance ARN, or the caller does not have `iam:PassRole` on the role. Correct the policy and try again.

### ValidationException: credentialsSecretArn is not supported

Remove `credentialsSecretArn` from the request. Spinifex uses the database role instead of a secret.

### The ingestion job fails with ModelNotReadyException

The embedding model is not served on the cluster. Ask your Spinifex operator to stage and serve the model. Then start the ingestion job again.

### The knowledge base stays in DELETING

The execution role was deleted before the delete of the knowledge base was complete. Create the role again with the same name, the `bedrock.amazonaws.com` trust policy from Step 2 and the same policy. The delete then completes. Delete the role only after the knowledge base no longer appears in `list-knowledge-bases`.

### The data source stays in DELETING because of a foreign key

Another table has a foreign key onto the knowledge base table. The key cascades, sets null or sets default when a row is deleted. Spinifex refuses to remove the rows of the data source while such a key exists, because the delete would change the other table. No row is deleted, and the data source stays in `DELETING`. Drop the foreign key, or change it to `NO ACTION` or `RESTRICT`. Spinifex then tries again and the delete completes.

The same refusal applies to an ingestion job that replaces the rows of a document that is already stored. The document is listed as failed with the reason `cascade-refused`, and its earlier rows stay. A large document is written in several requests. The new rows are then already stored when the last request is refused, so the old rows and the new rows both stay. Change the foreign key and start the ingestion job again. That job removes the extra rows. A first ingestion of a document is not refused. The key can be on the knowledge base table, on one of its partitions or on a table that inherits from it.
