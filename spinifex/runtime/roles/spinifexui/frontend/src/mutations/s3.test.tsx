import { waitFor } from "@testing-library/react"
import { describe, expect, it, vi } from "vitest"

import { createTestQueryClient, renderMutationHook } from "@/test/render"

const mockSend = vi.hoisted(() => vi.fn().mockResolvedValue({}))

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(mockSend)
})

import { versionRowId } from "@/lib/s3-versions"
import {
  s3BucketObjectsQueryOptions,
  s3BucketsQueryOptions,
} from "@/queries/s3"

import {
  copySource,
  downloadObject,
  useCopyObject,
  useCreateBucket,
  useDeleteBucket,
  useDeleteBucketCors,
  useDeleteObject,
  useDeleteObjects,
  useDeleteVersions,
  usePutBucketCors,
  usePutBucketVersioning,
} from "./s3"

describe("useCreateBucket", () => {
  it("sends CreateBucketCommand with bucket name", async () => {
    const { result } = renderMutationHook(() => useCreateBucket())

    result.current.mutate({ bucketName: "my-bucket" })

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "my-bucket",
    })
  })

  it("marks the cached bucket list stale on success", async () => {
    const queryClient = createTestQueryClient()
    queryClient.setQueryData(s3BucketsQueryOptions.queryKey, { $metadata: {} })
    const { result } = renderMutationHook(() => useCreateBucket(), queryClient)

    result.current.mutate({ bucketName: "my-bucket" })

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(
      queryClient.getQueryState(s3BucketsQueryOptions.queryKey)?.isInvalidated,
    ).toBeTruthy()
  })
})

describe("copySource", () => {
  it("encodes each key segment once and keeps the separators", () => {
    expect(copySource("src", "a b/c+d%e?f#g/é.txt")).toBe(
      "src/a%20b/c%2Bd%25e%3Ff%23g/%C3%A9.txt",
    )
  })
})

describe("useCopyObject", () => {
  const input = {
    bucket: "src",
    key: "dir/a b.txt",
    etag: '"abc"',
    destinationBucket: "dst",
    destinationKey: "copy/a b.txt",
  }

  it("copies with the source ETag condition and the default directive", async () => {
    mockSend.mockClear()
    const { result } = renderMutationHook(() => useCopyObject())

    result.current.mutate(input)

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(mockSend.mock.calls[0]?.[0].constructor.name).toBe(
      "CopyObjectCommand",
    )
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "dst",
      Key: "copy/a b.txt",
      CopySource: "src/dir/a%20b.txt",
      CopySourceIfMatch: '"abc"',
    })
  })

  it("marks the destination listing stale when the copy fails", async () => {
    mockSend.mockClear()
    mockSend.mockRejectedValueOnce(new Error("timed out"))
    const queryClient = createTestQueryClient()
    const key = s3BucketObjectsQueryOptions("dst", "").queryKey
    queryClient.setQueryData(key, { $metadata: {} })
    const { result } = renderMutationHook(() => useCopyObject(), queryClient)

    result.current.mutate(input)

    await waitFor(() => {
      expect(result.current.isError).toBeTruthy()
    })
    expect(queryClient.getQueryState(key)?.isInvalidated).toBeTruthy()
  })
})

describe("useDeleteObject", () => {
  it("sends DeleteObjectCommand with bucket and key", async () => {
    const { result } = renderMutationHook(() => useDeleteObject())

    result.current.mutate({ bucket: "my-bucket", key: "photos/cat.jpg" })

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "my-bucket",
      Key: "photos/cat.jpg",
    })
  })

  it("marks every cached listing of the bucket stale on success", async () => {
    const queryClient = createTestQueryClient()
    queryClient.setQueryData(
      s3BucketObjectsQueryOptions("my-bucket").queryKey,
      { $metadata: {} },
    )
    queryClient.setQueryData(
      s3BucketObjectsQueryOptions("my-bucket", "photos/").queryKey,
      { $metadata: {} },
    )
    const { result } = renderMutationHook(() => useDeleteObject(), queryClient)

    result.current.mutate({ bucket: "my-bucket", key: "file.txt" })

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(
      queryClient.getQueryState(
        s3BucketObjectsQueryOptions("my-bucket").queryKey,
      )?.isInvalidated,
    ).toBeTruthy()
    expect(
      queryClient.getQueryState(
        s3BucketObjectsQueryOptions("my-bucket", "photos/").queryKey,
      )?.isInvalidated,
    ).toBeTruthy()
  })
})

interface SentCommand {
  constructor: { name: string }
  input: {
    Prefix?: string
    ContinuationToken?: string
    Delete?: { Objects: { Key: string; VersionId?: string }[]; Quiet?: boolean }
  }
}

function sent(name: string): SentCommand["input"][] {
  return mockSend.mock.calls.flatMap(([command]: SentCommand[]) =>
    command?.constructor.name === name ? [command.input] : [],
  )
}

describe("useDeleteBucket", () => {
  it("sends DeleteBucketCommand and marks the bucket list stale", async () => {
    mockSend.mockClear()
    const queryClient = createTestQueryClient()
    queryClient.setQueryData(s3BucketsQueryOptions.queryKey, { $metadata: {} })
    const { result } = renderMutationHook(() => useDeleteBucket(), queryClient)

    result.current.mutate("old-bucket")

    await waitFor(() => {
      expect(result.current.isSuccess).toBeTruthy()
    })
    expect(sent("DeleteBucketCommand")).toStrictEqual([
      { Bucket: "old-bucket" },
    ])
    expect(
      queryClient.getQueryState(s3BucketsQueryOptions.queryKey)?.isInvalidated,
    ).toBeTruthy()
  })
})

describe("useDeleteObjects", () => {
  it("deletes a folder with every key under it, across listing pages", async () => {
    mockSend.mockReset()
    mockSend.mockImplementation(async (command: SentCommand) => {
      if (command.constructor.name !== "ListObjectsV2Command") {
        return {}
      }

      return command.input.ContinuationToken
        ? { Contents: [{ Key: "logs/b" }], IsTruncated: false }
        : {
            Contents: [{ Key: "logs/a" }],
            IsTruncated: true,
            NextContinuationToken: "next",
          }
    })
    const { result } = renderMutationHook(() => useDeleteObjects("bkt"))

    const failed = await result.current(["readme.md", "logs/"])

    expect(failed.size).toBe(0)
    expect(
      sent("ListObjectsV2Command").map((input) => input.Prefix),
    ).toStrictEqual(["logs/", "logs/"])
    expect(
      sent("DeleteObjectsCommand").map((input) =>
        input.Delete?.Objects.map(({ Key }) => Key),
      ),
    ).toStrictEqual([["readme.md"], ["logs/a", "logs/b"]])
  })

  it("splits more than 1000 keys into batches S3 accepts", async () => {
    const keys = Array.from({ length: 1001 }, (_, index) => `k${index}`)
    mockSend.mockReset()
    mockSend.mockImplementation(async (command: SentCommand) =>
      command.constructor.name === "ListObjectsV2Command"
        ? { Contents: keys.map((Key) => ({ Key })) }
        : {},
    )
    const { result } = renderMutationHook(() => useDeleteObjects("bkt"))

    await result.current(["big/"])

    expect(
      sent("DeleteObjectsCommand").map((input) => input.Delete?.Objects.length),
    ).toStrictEqual([1000, 1])
  })

  it("names each refused key, and a folder by how much of it was left", async () => {
    mockSend.mockReset()
    mockSend.mockImplementation(async (command: SentCommand) => {
      if (command.constructor.name === "ListObjectsV2Command") {
        return { Contents: [{ Key: "logs/a" }, { Key: "logs/b" }] }
      }

      return {
        Errors: (command.input.Delete?.Objects ?? [])
          .filter(({ Key }) => Key !== "logs/b")
          .map(({ Key }) => ({ Key, Message: "Access Denied" })),
      }
    })
    const { result } = renderMutationHook(() => useDeleteObjects("bkt"))

    const failed = await result.current(["readme.md", "logs/"])

    expect([...failed]).toStrictEqual([
      ["readme.md", "Access Denied"],
      ["logs/", "1 of 2 objects were not deleted: Access Denied"],
    ])
  })
})

// Answers each DeleteObjects as S3 does with Quiet false: every entry is
// Deleted, with the version it named, unless `refuse` says otherwise.
function answerDeletes(
  refuse: (entry: { Key: string; VersionId?: string }) => boolean = () => false,
) {
  mockSend.mockReset()
  mockSend.mockImplementation(async (command: SentCommand) => {
    const entries = command.input.Delete?.Objects ?? []

    return {
      Deleted: entries.filter((entry) => !refuse(entry)),
      Errors: entries
        .filter((entry) => refuse(entry))
        .map((entry) => ({
          ...entry,
          Code: "AccessDenied",
          Message: "Access Denied",
        })),
    }
  })
}

describe("useDeleteVersions", () => {
  it("never sends a null version", async () => {
    const nullRow = versionRowId("a.txt", "null")

    answerDeletes()
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current([nullRow, versionRowId("a.txt", "v1")])

    expect([...failed.keys()]).toStrictEqual([nullRow])
    expect(sent("DeleteObjectsCommand")[0]?.Delete?.Objects).toStrictEqual([
      { Key: "a.txt", VersionId: "v1" },
    ])
  })

  it("names every version, with Quiet off, 1000 to a call", async () => {
    const ids = Array.from({ length: 1001 }, (_, index) =>
      versionRowId(`k${index}`, `v${index}`),
    )

    answerDeletes()
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current(ids)

    expect(failed.size).toBe(0)
    const calls = sent("DeleteObjectsCommand")
    expect(calls.map((input) => input.Delete?.Objects.length)).toStrictEqual([
      1000, 1,
    ])
    expect(calls[1]?.Delete).toStrictEqual({
      Objects: [{ Key: "k1000", VersionId: "v1000" }],
      Quiet: false,
    })
  })

  it("fails only the version S3 refused, by its version ID", async () => {
    const first = versionRowId("a.txt", "v1")
    const second = versionRowId("a.txt", "v2")
    answerDeletes(({ VersionId }) => VersionId === "v2")
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current([first, second])

    expect([...failed]).toStrictEqual([[second, "Access Denied"]])
  })

  it("marks nothing done that S3 did not name by key and version", async () => {
    const first = versionRowId("a.txt", "v1")
    const second = versionRowId("a.txt", "v2")
    mockSend.mockReset()
    // Predastore before it echoed versions: a key-only error, and a Deleted
    // entry for a version that was already gone.
    mockSend.mockResolvedValue({
      Deleted: [{ Key: "a.txt" }],
      Errors: [
        { Key: "a.txt", Code: "AccessDenied", Message: "Access Denied" },
      ],
    })
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current([first, second])

    expect([...failed]).toStrictEqual([
      [first, "S3 did not confirm the delete"],
      [second, "S3 did not confirm the delete"],
    ])
  })

  it("counts a delete marker done by the version it was asked about", async () => {
    const marker = versionRowId("a.txt", "m1")
    mockSend.mockReset()
    mockSend.mockResolvedValue({
      Deleted: [
        {
          Key: "a.txt",
          VersionId: "m1",
          DeleteMarker: true,
          DeleteMarkerVersionId: "m1",
        },
      ],
    })
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current([marker])
    expect(failed.size).toBe(0)
  })

  it("keeps earlier results when a later call fails whole, and sends no more", async () => {
    const ids = Array.from({ length: 2001 }, (_, index) =>
      versionRowId(`k${index}`, "v"),
    )

    answerDeletes()
    mockSend
      .mockImplementationOnce(async (command: SentCommand) => ({
        Deleted: command.input.Delete?.Objects,
      }))
      .mockRejectedValueOnce(new Error("socket hang up"))
    const { result } = renderMutationHook(() => useDeleteVersions("bkt"))

    const failed = await result.current(ids)

    expect(sent("DeleteObjectsCommand")).toHaveLength(2)
    expect(failed.size).toBe(1001)
    expect(failed.has(ids[999] ?? "")).toBeFalsy()
    expect(failed.get(ids[1000] ?? "")).toBe("socket hang up")
    expect(failed.get(ids[2000] ?? "")).toBe("socket hang up")
  })
})

describe("downloadObject", () => {
  it("reads the version it is given", async () => {
    mockSend.mockReset()
    mockSend.mockResolvedValue({})

    await downloadObject("bkt", "a.txt", "v1")

    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "bkt",
      Key: "a.txt",
      VersionId: "v1",
    })
  })
})

describe("usePutBucketVersioning", () => {
  it("sends the chosen Status and no MfaDelete", async () => {
    mockSend.mockClear()

    const { result } = renderMutationHook(() =>
      usePutBucketVersioning("photos"),
    )

    await result.current.mutateAsync("Suspended")

    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "photos",
      VersioningConfiguration: { Status: "Suspended" },
    })
  })
})

describe("usePutBucketCors", () => {
  it("sends the rules it is given as the whole configuration", async () => {
    mockSend.mockClear()

    const rules = [
      { AllowedOrigins: ["https://app.example.com"], AllowedMethods: ["PUT"] },
    ]

    const { result } = renderMutationHook(() => usePutBucketCors("photos"))

    await result.current.mutateAsync(rules)

    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "photos",
      CORSConfiguration: { CORSRules: rules },
    })
  })
})

describe("useDeleteBucketCors", () => {
  it("sends DeleteBucketCors for the bucket", async () => {
    mockSend.mockClear()

    const { result } = renderMutationHook(() => useDeleteBucketCors("photos"))

    await result.current.mutateAsync()

    expect(mockSend.mock.calls[0]?.[0].constructor.name).toBe(
      "DeleteBucketCorsCommand",
    )
    expect(mockSend.mock.calls[0]?.[0].input).toStrictEqual({
      Bucket: "photos",
    })
  })
})
