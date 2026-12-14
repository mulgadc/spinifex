import {
  CopyObjectCommand,
  type CORSRule,
  CreateBucketCommand,
  DeleteBucketCommand,
  DeleteBucketCorsCommand,
  DeleteObjectCommand,
  DeleteObjectsCommand,
  GetObjectCommand,
  ListObjectsV2Command,
  PutBucketCorsCommand,
  PutBucketVersioningCommand,
} from "@aws-sdk/client-s3"
import { useMutation, useQueryClient } from "@tanstack/react-query"

import { getS3Client, getS3SingleAttemptClient } from "@/lib/aws-client"
import { splitVersionRowId, versionRowId } from "@/lib/s3-versions"
import {
  s3BucketCorsQueryOptions,
  s3BucketVersioningQueryOptions,
} from "@/queries/s3"
import type { CreateBucketFormData } from "@/types/s3"

export function useCreateBucket() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async ({ bucketName }: CreateBucketFormData) => {
      const command = new CreateBucketCommand({
        Bucket: bucketName,
      })

      return await getS3Client().send(command)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({
        queryKey: ["s3", "buckets"],
      })
    },
  })
}

// The x-amz-copy-source header names "<bucket>/<key>" URL-encoded. Each key
// segment is encoded alone, so "/" stays a separator and "?" stays in the key.
export function copySource(bucket: string, key: string): string {
  return `${bucket}/${key.split("/").map(encodeURIComponent).join("/")}`
}

export interface CopyObjectInput {
  bucket: string
  key: string
  // The source ETag the console read; S3 refuses the copy if it changed.
  etag: string
  destinationBucket: string
  destinationKey: string
}

// Copies one object and keeps its metadata, as the default COPY directive
// does. It is sent once, and resolves after the destination's listing is
// refreshed.
export function useCopyObject() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (input: CopyObjectInput) =>
      await getS3SingleAttemptClient().send(
        new CopyObjectCommand({
          Bucket: input.destinationBucket,
          Key: input.destinationKey,
          CopySource: copySource(input.bucket, input.key),
          CopySourceIfMatch: input.etag,
        }),
      ),
    // A copy that timed out at the proxy can still have written the object.
    onSettled: async (_data, _error, input) => {
      await queryClient.invalidateQueries({
        queryKey: ["s3", "buckets", input.destinationBucket],
      })
    },
  })
}

export function useDeleteObject() {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async ({ bucket, key }: { bucket: string; key: string }) => {
      const command = new DeleteObjectCommand({
        Bucket: bucket,
        Key: key,
      })

      return await getS3Client().send(command)
    },
    onSuccess: (_, variables) => {
      void queryClient.invalidateQueries({
        queryKey: ["s3", "buckets", variables.bucket],
      })
    },
  })
}

export function useDeleteBucket() {
  const queryClient = useQueryClient()

  return useMutation({
    // S3 refuses a bucket that still holds objects, with BucketNotEmpty.
    mutationFn: async (bucket: string) =>
      await getS3Client().send(new DeleteBucketCommand({ Bucket: bucket })),
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: ["s3", "buckets"] })
    },
  })
}

// Resolves after the state on screen is refreshed, so a form that closes on
// success shows the new state.
export function usePutBucketVersioning(bucket: string) {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (status: "Enabled" | "Suspended") =>
      await getS3Client().send(
        new PutBucketVersioningCommand({
          Bucket: bucket,
          VersioningConfiguration: { Status: status },
        }),
      ),
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: s3BucketVersioningQueryOptions(bucket).queryKey,
      })
    },
  })
}

// PutBucketCors replaces every rule. Both CORS writes resolve after the rules
// on screen are refreshed.
export function usePutBucketCors(bucket: string) {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async (rules: CORSRule[]) =>
      await getS3Client().send(
        new PutBucketCorsCommand({
          Bucket: bucket,
          CORSConfiguration: { CORSRules: rules },
        }),
      ),
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: s3BucketCorsQueryOptions(bucket).queryKey,
      })
    },
  })
}

export function useDeleteBucketCors(bucket: string) {
  const queryClient = useQueryClient()

  return useMutation({
    mutationFn: async () =>
      await getS3Client().send(new DeleteBucketCorsCommand({ Bucket: bucket })),
    onSuccess: async () => {
      await queryClient.invalidateQueries({
        queryKey: s3BucketCorsQueryOptions(bucket).queryKey,
      })
    },
  })
}

// DeleteObjects takes at most 1000 keys a call.
const DELETE_BATCH = 1000

// Deletes keys in batches and returns the ones S3 refused, with its message.
async function deleteKeys(
  bucket: string,
  keys: readonly string[],
): Promise<Map<string, string>> {
  const refused = new Map<string, string>()

  for (let start = 0; start < keys.length; start += DELETE_BATCH) {
    const batch = keys.slice(start, start + DELETE_BATCH)

    // oxlint-disable-next-line no-await-in-loop -- one batch at a time keeps the load on the store even
    const result = await getS3Client().send(
      new DeleteObjectsCommand({
        Bucket: bucket,
        Delete: { Objects: batch.map((Key) => ({ Key })), Quiet: true },
      }),
    )

    for (const error of result.Errors ?? []) {
      if (error.Key) {
        refused.set(error.Key, error.Message ?? error.Code ?? "Refused")
      }
    }
  }

  return refused
}

// Every key under a prefix, across pages, as a folder delete needs them all.
async function keysUnder(bucket: string, prefix: string): Promise<string[]> {
  const keys: string[] = []
  let token: string | undefined

  do {
    // oxlint-disable-next-line no-await-in-loop -- each page needs the last one's token
    const page = await getS3Client().send(
      new ListObjectsV2Command({
        Bucket: bucket,
        Prefix: prefix,
        ContinuationToken: token,
      }),
    )

    for (const object of page.Contents ?? []) {
      if (object.Key) {
        keys.push(object.Key)
      }
    }

    token = page.IsTruncated ? page.NextContinuationToken : undefined
  } while (token)

  return keys
}

// Deletes the browser's selection: an ID ending in "/" is a folder, which
// goes with everything under it. Returns the IDs that failed, with why.
export function useDeleteObjects(bucket: string) {
  const queryClient = useQueryClient()

  return async (ids: readonly string[]) => {
    const failed = new Map<string, string>()
    const objects = ids.filter((id) => !id.endsWith("/"))

    try {
      for (const [key, message] of await deleteKeys(bucket, objects)) {
        failed.set(key, message)
      }

      for (const folder of ids.filter((id) => id.endsWith("/"))) {
        // oxlint-disable-next-line no-await-in-loop -- folders go one at a time, so each failure lands on its own row
        const keys = await keysUnder(bucket, folder)
        // oxlint-disable-next-line no-await-in-loop
        const refused = await deleteKeys(bucket, keys)
        const [first] = refused.values()

        if (first !== undefined) {
          failed.set(
            folder,
            `${refused.size} of ${keys.length} objects were not deleted: ${first}`,
          )
        }
      }
    } finally {
      await queryClient.invalidateQueries({
        queryKey: ["s3", "buckets", bucket],
      })
    }

    return failed
  }
}

// Permanently deletes version rows (see versionRowId), 1000 to a call. A row
// is done only when S3 names its key and version in Deleted; a call that fails
// whole fails its rows and every row not yet sent.
export function useDeleteVersions(bucket: string) {
  const queryClient = useQueryClient()

  return async (ids: readonly string[]) => {
    const failed = new Map<string, string>()

    // A write can replace a null version, so the console never deletes one.
    const targets = ids.filter((id) => {
      if (splitVersionRowId(id).versionId !== "null") {
        return true
      }

      failed.set(id, "The console does not delete a null version")

      return false
    })

    try {
      for (let start = 0; start < targets.length; start += DELETE_BATCH) {
        const batch = targets.slice(start, start + DELETE_BATCH)
        let result

        try {
          // oxlint-disable-next-line no-await-in-loop -- one batch at a time keeps the load on the store even
          result = await getS3Client().send(
            new DeleteObjectsCommand({
              Bucket: bucket,
              Delete: {
                Objects: batch.map((id) => {
                  const { key, versionId } = splitVersionRowId(id)

                  return { Key: key, VersionId: versionId }
                }),
                Quiet: false,
              },
            }),
          )
        } catch (error) {
          const message = error instanceof Error ? error.message : String(error)

          for (const id of targets.slice(start)) {
            failed.set(id, message)
          }

          break
        }

        const done = new Set<string>()
        const refused = new Map<string, string>()

        for (const { Key, VersionId } of result.Deleted ?? []) {
          if (Key !== undefined && VersionId !== undefined) {
            done.add(versionRowId(Key, VersionId))
          }
        }

        for (const { Key, VersionId, Message, Code } of result.Errors ?? []) {
          if (Key !== undefined && VersionId !== undefined) {
            refused.set(
              versionRowId(Key, VersionId),
              Message ?? Code ?? "Refused",
            )
          }
        }

        for (const id of batch) {
          if (!done.has(id)) {
            failed.set(id, refused.get(id) ?? "S3 did not confirm the delete")
          }
        }
      }
    } finally {
      // The result does not wait for the refetch, which can scan the bucket.
      void queryClient.invalidateQueries({
        queryKey: ["s3", "buckets", bucket],
      })
    }

    return failed
  }
}

// Saves an object through the browser. The body is read whole, which suits
// the console's use; a very large object is better fetched with the CLI.
export async function downloadObject(
  bucket: string,
  key: string,
  versionId?: string,
) {
  const response = await getS3Client().send(
    new GetObjectCommand({ Bucket: bucket, Key: key, VersionId: versionId }),
  )

  if (!response.Body) {
    return
  }

  // tsgolint cannot resolve the SDK's conditional streaming-blob type and
  // reports Body as an error type; tsc types it correctly.
  // oxlint-disable-next-line typescript/no-unsafe-call, typescript/no-unsafe-member-access, typescript/no-unsafe-assignment
  const bytes = await response.Body.transformToByteArray()

  const url = URL.createObjectURL(
    // The SDK types the bytes over ArrayBufferLike; Blob needs an ArrayBuffer copy.
    new Blob([new Uint8Array(bytes)], { type: response.ContentType }),
  )

  const link = document.createElement("a")

  link.href = url
  link.download = key.split("/").at(-1) ?? key
  document.body.append(link)
  link.click()
  link.remove()
  URL.revokeObjectURL(url)
}
