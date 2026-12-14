import {
  type CORSRule,
  GetBucketCorsCommand,
  GetBucketLocationCommand,
  GetBucketTaggingCommand,
  GetBucketVersioningCommand,
  HeadObjectCommand,
  ListBucketsCommand,
  ListObjectsV2Command,
  ListObjectVersionsCommand,
  type Tag,
} from "@aws-sdk/client-s3"
import { queryOptions } from "@tanstack/react-query"

import { getS3Client } from "@/lib/aws-client"

// Keys and folders per page of the object browser. S3 counts both toward
// MaxKeys, and caps a page at 1000.
export const OBJECT_PAGE_SIZE = 100

export const s3BucketsQueryOptions = queryOptions({
  queryKey: ["s3", "buckets"],
  queryFn: async () => {
    const command = new ListBucketsCommand({})

    return await getS3Client().send(command)
  },
})

// One page of a folder's listing. `prefix` is the folder plus anything typed
// into the find box, and `token` is the previous page's continuation token.
export const s3BucketObjectsQueryOptions = (
  bucketName: string,
  prefix?: string,
  token?: string,
) =>
  queryOptions({
    queryKey: [
      "s3",
      "buckets",
      bucketName,
      "objects",
      prefix ?? "",
      token ?? "",
    ],
    queryFn: async () => {
      const command = new ListObjectsV2Command({
        Bucket: bucketName,
        // The bucket root lists with no Prefix rather than an empty one.
        Prefix: prefix || undefined,
        Delimiter: "/",
        MaxKeys: OBJECT_PAGE_SIZE,
        ContinuationToken: token,
      })

      return await getS3Client().send(command)
    },
  })

// Where a page of ListObjectVersions starts: the markers the previous page
// returned, or none for the first page.
export interface VersionMarker {
  keyMarker?: string
  versionIdMarker?: string
}

// One page of a folder's versions and delete markers, paged as the object
// listing is but with S3's marker pair in place of a continuation token.
export const s3BucketVersionsQueryOptions = (
  bucketName: string,
  prefix: string,
  marker: VersionMarker = {},
) =>
  queryOptions({
    queryKey: [
      "s3",
      "buckets",
      bucketName,
      "versions",
      prefix,
      marker.keyMarker ?? "",
      marker.versionIdMarker ?? "",
    ],
    queryFn: async () => {
      const command = new ListObjectVersionsCommand({
        Bucket: bucketName,
        Prefix: prefix || undefined,
        Delimiter: "/",
        MaxKeys: OBJECT_PAGE_SIZE,
        KeyMarker: marker.keyMarker,
        VersionIdMarker: marker.versionIdMarker,
      })

      return await getS3Client().send(command)
    },
  })

export const s3ObjectHeadQueryOptions = (bucketName: string, key: string) =>
  queryOptions({
    queryKey: ["s3", "buckets", bucketName, "head", key],
    queryFn: async () => {
      const command = new HeadObjectCommand({ Bucket: bucketName, Key: key })

      return await getS3Client().send(command)
    },
  })

// GetBucketLocation answers no constraint for us-east-1, and the legacy EU
// for eu-west-1.
export function bucketRegion(constraint: string | undefined): string {
  if (!constraint) {
    return "us-east-1"
  }

  return constraint === "EU" ? "eu-west-1" : constraint
}

export const s3BucketLocationQueryOptions = (bucketName: string) =>
  queryOptions({
    queryKey: ["s3", "buckets", bucketName, "location"],
    queryFn: async () => {
      const response = await getS3Client().send(
        new GetBucketLocationCommand({ Bucket: bucketName }),
      )

      return bucketRegion(response.LocationConstraint)
    },
  })

// An untagged bucket is NoSuchTagSet rather than an empty set.
export async function readBucketTags(bucketName: string): Promise<Tag[]> {
  try {
    const response = await getS3Client().send(
      new GetBucketTaggingCommand({ Bucket: bucketName }),
    )

    return response.TagSet ?? []
  } catch (error) {
    if (error instanceof Error && error.name === "NoSuchTagSet") {
      return []
    }

    throw error
  }
}

export const s3BucketTaggingQueryOptions = (bucketName: string) =>
  queryOptions({
    queryKey: ["s3", "buckets", bucketName, "tagging"],
    queryFn: async () => await readBucketTags(bucketName),
  })

export type BucketVersioning = "Enabled" | "Suspended" | "Disabled"

// A bucket that was never versioned answers with no Status at all.
export const s3BucketVersioningQueryOptions = (bucketName: string) =>
  queryOptions({
    queryKey: ["s3", "buckets", bucketName, "versioning"],
    queryFn: async (): Promise<BucketVersioning> => {
      const response = await getS3Client().send(
        new GetBucketVersioningCommand({ Bucket: bucketName }),
      )

      return response.Status ?? "Disabled"
    },
  })

// A bucket with no rules is NoSuchCORSConfiguration, read here as null.
export const s3BucketCorsQueryOptions = (bucketName: string) =>
  queryOptions({
    queryKey: ["s3", "buckets", bucketName, "cors"],
    queryFn: async (): Promise<CORSRule[] | null> => {
      try {
        const response = await getS3Client().send(
          new GetBucketCorsCommand({ Bucket: bucketName }),
        )

        return response.CORSRules ?? []
      } catch (error) {
        if (
          error instanceof Error &&
          error.name === "NoSuchCORSConfiguration"
        ) {
          return null
        }

        throw error
      }
    },
  })
