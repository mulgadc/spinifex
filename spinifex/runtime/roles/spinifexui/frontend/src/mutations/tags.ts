import {
  CreateTagsCommand as Ec2CreateTagsCommand,
  DeleteTagsCommand as Ec2DeleteTagsCommand,
} from "@aws-sdk/client-ec2"
import {
  TagResourceCommand as EcsTagResourceCommand,
  UntagResourceCommand as EcsUntagResourceCommand,
} from "@aws-sdk/client-ecs"
import {
  TagResourceCommand as EksTagResourceCommand,
  UntagResourceCommand as EksUntagResourceCommand,
} from "@aws-sdk/client-eks"
import {
  AddTagsCommand as Elbv2AddTagsCommand,
  RemoveTagsCommand as Elbv2RemoveTagsCommand,
} from "@aws-sdk/client-elastic-load-balancing-v2"
import {
  TagInstanceProfileCommand,
  TagPolicyCommand,
  TagRoleCommand,
  TagUserCommand,
  UntagInstanceProfileCommand,
  UntagPolicyCommand,
  UntagRoleCommand,
  UntagUserCommand,
} from "@aws-sdk/client-iam"
import {
  AddTagsToResourceCommand,
  RemoveTagsFromResourceCommand,
} from "@aws-sdk/client-rds"
import {
  DeleteBucketTaggingCommand,
  PutBucketTaggingCommand,
} from "@aws-sdk/client-s3"
import { type QueryKey, useQueryClient } from "@tanstack/react-query"

import {
  getEc2Client,
  getEcsClient,
  getEksClient,
  getElbv2Client,
  getIamClient,
  getRdsClient,
  getS3Client,
} from "@/lib/aws-client"
import { readBucketTags, s3BucketTaggingQueryOptions } from "@/queries/s3"

export interface TagWriter {
  // `originalKey` is the key the row had, absent for a new tag.
  onPut: (key: string, value: string, originalKey?: string) => Promise<void>
  onRemove: (key: string) => Promise<void>
}

// The calls' outputs carry nothing the editor reads.
type Send = Promise<object>

// Each service tags through its own pair of calls; the editor sees one shape,
// and every write refreshes the queries that carry the resource's tags.
function useTagWriter(
  invalidate: QueryKey,
  put: (key: string, value: string, originalKey?: string) => Send,
  remove: (key: string) => Send,
): TagWriter {
  const queryClient = useQueryClient()

  async function then(work: Send) {
    await work
    await queryClient.invalidateQueries({ queryKey: invalidate })
  }

  return {
    onPut: async (key, value, originalKey) => {
      await then(put(key, value, originalKey))
    },
    onRemove: async (key) => {
      await then(remove(key))
    },
  }
}

// `invalidate` is the resource's list key, which prefixes its detail key too.
export function useEc2TagWriter(
  resourceId: string,
  invalidate: QueryKey,
): TagWriter {
  return useTagWriter(
    invalidate,
    async (key, value) =>
      await getEc2Client().send(
        new Ec2CreateTagsCommand({
          Resources: [resourceId],
          Tags: [{ Key: key, Value: value }],
        }),
      ),
    async (key) =>
      await getEc2Client().send(
        new Ec2DeleteTagsCommand({
          Resources: [resourceId],
          Tags: [{ Key: key }],
        }),
      ),
  )
}

export function useElbv2TagWriter(arn: string): TagWriter {
  return useTagWriter(
    ["elbv2", "tags"],
    async (key, value) =>
      await getElbv2Client().send(
        new Elbv2AddTagsCommand({
          ResourceArns: [arn],
          Tags: [{ Key: key, Value: value }],
        }),
      ),
    async (key) =>
      await getElbv2Client().send(
        new Elbv2RemoveTagsCommand({ ResourceArns: [arn], TagKeys: [key] }),
      ),
  )
}

export function useRdsTagWriter(arn: string): TagWriter {
  return useTagWriter(
    ["rds", "tags"],
    async (key, value) =>
      await getRdsClient().send(
        new AddTagsToResourceCommand({
          ResourceName: arn,
          Tags: [{ Key: key, Value: value }],
        }),
      ),
    async (key) =>
      await getRdsClient().send(
        new RemoveTagsFromResourceCommand({
          ResourceName: arn,
          TagKeys: [key],
        }),
      ),
  )
}

export function useEksTagWriter(arn: string): TagWriter {
  return useTagWriter(
    ["eks", "clusters"],
    async (key, value) =>
      await getEksClient().send(
        new EksTagResourceCommand({ resourceArn: arn, tags: { [key]: value } }),
      ),
    async (key) =>
      await getEksClient().send(
        new EksUntagResourceCommand({ resourceArn: arn, tagKeys: [key] }),
      ),
  )
}

export function useEcsTagWriter(arn: string): TagWriter {
  return useTagWriter(
    ["ecs", "clusters"],
    async (key, value) =>
      await getEcsClient().send(
        new EcsTagResourceCommand({
          resourceArn: arn,
          tags: [{ key, value }],
        }),
      ),
    async (key) =>
      await getEcsClient().send(
        new EcsUntagResourceCommand({ resourceArn: arn, tagKeys: [key] }),
      ),
  )
}

export type IamTaggable = "user" | "role" | "policy" | "instance-profile"

const IAM_LIST_KEYS: Record<IamTaggable, QueryKey> = {
  user: ["iam", "users"],
  role: ["iam", "roles"],
  policy: ["iam", "policies"],
  "instance-profile": ["iam", "instance-profiles"],
}

interface IamCalls {
  put: (id: string, key: string, value: string) => Send
  remove: (id: string, key: string) => Send
}

const IAM_CALLS: Record<IamTaggable, IamCalls> = {
  user: {
    put: async (UserName, Key, Value) =>
      await getIamClient().send(
        new TagUserCommand({ UserName, Tags: [{ Key, Value }] }),
      ),
    remove: async (UserName, key) =>
      await getIamClient().send(
        new UntagUserCommand({ UserName, TagKeys: [key] }),
      ),
  },
  role: {
    put: async (RoleName, Key, Value) =>
      await getIamClient().send(
        new TagRoleCommand({ RoleName, Tags: [{ Key, Value }] }),
      ),
    remove: async (RoleName, key) =>
      await getIamClient().send(
        new UntagRoleCommand({ RoleName, TagKeys: [key] }),
      ),
  },
  policy: {
    put: async (PolicyArn, Key, Value) =>
      await getIamClient().send(
        new TagPolicyCommand({ PolicyArn, Tags: [{ Key, Value }] }),
      ),
    remove: async (PolicyArn, key) =>
      await getIamClient().send(
        new UntagPolicyCommand({ PolicyArn, TagKeys: [key] }),
      ),
  },
  "instance-profile": {
    put: async (InstanceProfileName, Key, Value) =>
      await getIamClient().send(
        new TagInstanceProfileCommand({
          InstanceProfileName,
          Tags: [{ Key, Value }],
        }),
      ),
    remove: async (InstanceProfileName, key) =>
      await getIamClient().send(
        new UntagInstanceProfileCommand({
          InstanceProfileName,
          TagKeys: [key],
        }),
      ),
  },
}

// `id` is the name, or the ARN for a managed policy.
export function useIamTagWriter(kind: IamTaggable, id: string): TagWriter {
  const calls = IAM_CALLS[kind]

  return useTagWriter(
    IAM_LIST_KEYS[kind],
    async (key, value) => await calls.put(id, key, value),
    async (key) => await calls.remove(id, key),
  )
}

// Reads the bucket's tags, edits them, and writes the whole set back, as
// PutBucketTagging replaces it. No tags left is DeleteBucketTagging.
async function rewriteBucketTags(
  bucket: string,
  edit: (tags: Map<string, string>) => void,
): Send {
  const current = await readBucketTags(bucket)

  const tags = new Map(
    current.flatMap(({ Key, Value }) =>
      Key === undefined ? [] : [[Key, Value ?? ""] as const],
    ),
  )

  edit(tags)

  return await (tags.size === 0
    ? getS3Client().send(new DeleteBucketTaggingCommand({ Bucket: bucket }))
    : getS3Client().send(
        new PutBucketTaggingCommand({
          Bucket: bucket,
          Tagging: {
            TagSet: [...tags].map(([Key, Value]) => ({ Key, Value })),
          },
        }),
      ))
}

// The caller sees the edit's failure; the queue only waits for it to end.
async function settled(work: Send): Promise<void> {
  try {
    await work
  } catch {
    // Reported by the edit's own promise.
  }
}

// The edits waiting on each bucket. Module scope, so leaving the page and
// coming back while a write is in flight still queues behind it.
const bucketQueues = new Map<string, Promise<void>>()

// Edits to one bucket run one at a time from read to write, so two saves
// cannot each write back a set that drops the other's change.
async function oneAtATime(
  bucket: string,
  edit: (tags: Map<string, string>) => void,
): Send {
  const previous = bucketQueues.get(bucket)

  const run = (async () => {
    await previous

    return await rewriteBucketTags(bucket, edit)
  })()

  const done = settled(run)

  bucketQueues.set(bucket, done)

  try {
    return await run
  } finally {
    if (bucketQueues.get(bucket) === done) {
      bucketQueues.delete(bucket)
    }
  }
}

export function useS3BucketTagWriter(bucket: string): TagWriter {
  return useTagWriter(
    s3BucketTaggingQueryOptions(bucket).queryKey,
    async (key, value, originalKey) =>
      await oneAtATime(bucket, (tags) => {
        // A new or renamed key may have been taken since the editor read.
        if (key !== originalKey && tags.has(key)) {
          throw new Error(`A tag with key ${key} already exists`)
        }

        tags.set(key, value)
      }),
    async (key) =>
      await oneAtATime(bucket, (tags) => {
        tags.delete(key)
      }),
  )
}
