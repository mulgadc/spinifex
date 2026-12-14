import { describe, expect, it, vi } from "vitest"

const mockSend = vi.hoisted(() => vi.fn().mockResolvedValue({}))

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

import { callQueryFn } from "@/test/query"

import {
  bucketRegion,
  s3BucketCorsQueryOptions,
  s3BucketLocationQueryOptions,
  s3BucketObjectsQueryOptions,
  s3BucketsQueryOptions,
  s3BucketTaggingQueryOptions,
  s3BucketVersioningQueryOptions,
  s3BucketVersionsQueryOptions,
} from "./s3"

describe("queryFn", () => {
  it("s3BucketsQueryOptions sends ListBucketsCommand", async () => {
    await callQueryFn(s3BucketsQueryOptions)
    expect(mockSend).toHaveBeenCalledOnce()
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({})
  })

  it("s3BucketObjectsQueryOptions omits an empty prefix", async () => {
    await callQueryFn(s3BucketObjectsQueryOptions("my-bucket", ""))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "my-bucket",
      Prefix: undefined,
      Delimiter: "/",
      MaxKeys: 100,
      ContinuationToken: undefined,
    })
  })

  it("s3BucketObjectsQueryOptions sends prefix when provided", async () => {
    await callQueryFn(s3BucketObjectsQueryOptions("my-bucket", "docs/"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "my-bucket",
      Prefix: "docs/",
      Delimiter: "/",
      MaxKeys: 100,
      ContinuationToken: undefined,
    })
  })

  it("s3BucketObjectsQueryOptions continues from a page's token", async () => {
    await callQueryFn(s3BucketObjectsQueryOptions("my-bucket", "docs/", "t2"))
    expect(mockSend.mock.calls[0]?.[0].input).toMatchObject({
      Prefix: "docs/",
      ContinuationToken: "t2",
    })
  })

  it("s3BucketVersionsQueryOptions lists a folder's first page of versions", async () => {
    await callQueryFn(s3BucketVersionsQueryOptions("my-bucket", "docs/"))
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "my-bucket",
      Prefix: "docs/",
      Delimiter: "/",
      MaxKeys: 100,
      KeyMarker: undefined,
      VersionIdMarker: undefined,
    })
  })

  it("s3BucketVersionsQueryOptions continues from both markers", async () => {
    await callQueryFn(
      s3BucketVersionsQueryOptions("my-bucket", "", {
        keyMarker: "k",
        versionIdMarker: "v",
      }),
    )
    expect(mockSend.mock.calls[0]?.[0].input).toMatchObject({
      Prefix: undefined,
      KeyMarker: "k",
      VersionIdMarker: "v",
    })
  })

  it("keys each page apart, so pages do not overwrite each other", () => {
    expect(
      s3BucketObjectsQueryOptions("my-bucket", "docs/", "t2").queryKey,
    ).not.toStrictEqual(
      s3BucketObjectsQueryOptions("my-bucket", "docs/").queryKey,
    )
  })
})

describe("bucketRegion", () => {
  it.each([
    ["", "us-east-1"],
    [undefined, "us-east-1"],
    ["EU", "eu-west-1"],
    ["ap-southeast-2", "ap-southeast-2"],
  ])("reads constraint %o as %s", (constraint, region) => {
    expect(bucketRegion(constraint)).toBe(region)
  })
})

describe("bucket properties", () => {
  it("reads the Region from GetBucketLocation", async () => {
    mockSend.mockResolvedValueOnce({})

    await expect(
      callQueryFn(s3BucketLocationQueryOptions("photos")),
    ).resolves.toBe("us-east-1")
    expect(mockSend.mock.calls.at(-1)?.[0].input).toStrictEqual({
      Bucket: "photos",
    })
  })

  it("reads an untagged bucket's NoSuchTagSet as no tags", async () => {
    const error = new Error("The TagSet does not exist")
    error.name = "NoSuchTagSet"
    mockSend.mockRejectedValueOnce(error)

    await expect(
      callQueryFn(s3BucketTaggingQueryOptions("photos")),
    ).resolves.toStrictEqual([])
  })

  it("passes any other tagging error through", async () => {
    const error = new Error("Access Denied")
    error.name = "AccessDenied"
    mockSend.mockRejectedValueOnce(error)

    await expect(
      callQueryFn(s3BucketTaggingQueryOptions("photos")),
    ).rejects.toThrow("Access Denied")
  })

  it("reads a never-versioned bucket as Disabled", async () => {
    mockSend.mockResolvedValueOnce({})

    await expect(
      callQueryFn(s3BucketVersioningQueryOptions("photos")),
    ).resolves.toBe("Disabled")
  })

  it("reads the versioning Status when the bucket has one", async () => {
    mockSend.mockResolvedValueOnce({ Status: "Suspended" })

    await expect(
      callQueryFn(s3BucketVersioningQueryOptions("photos")),
    ).resolves.toBe("Suspended")
  })

  it("reads NoSuchCORSConfiguration as no configuration", async () => {
    const error = new Error("The CORS configuration does not exist")
    error.name = "NoSuchCORSConfiguration"
    mockSend.mockRejectedValueOnce(error)

    await expect(
      callQueryFn(s3BucketCorsQueryOptions("photos")),
    ).resolves.toBeNull()
  })

  it("returns the rules of a CORS configuration", async () => {
    const rules = [{ AllowedOrigins: ["*"], AllowedMethods: ["GET"] }]
    mockSend.mockResolvedValueOnce({ CORSRules: rules })

    await expect(
      callQueryFn(s3BucketCorsQueryOptions("photos")),
    ).resolves.toStrictEqual(rules)
    expect(mockSend.mock.calls.at(-1)?.[0].input).toStrictEqual({
      Bucket: "photos",
    })
  })

  it("passes any other CORS error through", async () => {
    const error = new Error("Access Denied")
    error.name = "AccessDenied"
    mockSend.mockRejectedValueOnce(error)

    await expect(
      callQueryFn(s3BucketCorsQueryOptions("photos")),
    ).rejects.toThrow("Access Denied")
  })
})
