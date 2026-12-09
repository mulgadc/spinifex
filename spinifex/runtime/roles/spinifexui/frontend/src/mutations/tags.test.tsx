import type { PutBucketTaggingCommandInput, Tag } from "@aws-sdk/client-s3"
import { beforeEach, describe, expect, it, vi } from "vitest"

import { renderMutationHook } from "@/test/render"

const sdk = await vi.hoisted(async () => {
  const { createFakeSdk } = await import("@/test/fake-sdk")

  return createFakeSdk()
})

vi.mock("@/lib/aws-client", async () => {
  const { mockAwsClients } = await import("@/test/aws-clients")

  return mockAwsClients(sdk.send)
})

import { useS3BucketTagWriter } from "./tags"

// The bucket's stored tag set, as predastore keeps it: PutBucketTagging
// replaces it whole, and an empty set is NoSuchTagSet.
let stored: Tag[] = []

function noSuchTagSet() {
  const error = new Error("The TagSet does not exist")
  error.name = "NoSuchTagSet"

  return error
}

function read() {
  if (stored.length === 0) {
    throw noSuchTagSet()
  }

  return { TagSet: stored }
}

function writer() {
  return renderMutationHook(() => useS3BucketTagWriter("photos")).result.current
}

function sent(name: string) {
  return sdk.send.mock.calls.filter(
    ([command]) => command.constructor.name === name,
  )
}

describe("useS3BucketTagWriter", () => {
  beforeEach(() => {
    sdk.reset()
    sdk.send.mockClear()
    stored = [{ Key: "env", Value: "prod" }]
    sdk.setHandler("GetBucketTaggingCommand", read)
    sdk.setHandler(
      "PutBucketTaggingCommand",
      (input: PutBucketTaggingCommandInput) => {
        stored = input.Tagging?.TagSet ?? []

        return {}
      },
    )
    sdk.setHandler("DeleteBucketTaggingCommand", () => {
      stored = []

      return {}
    })
  })

  it("adds a key to the set it read", async () => {
    await writer().onPut("team", "web")

    expect(stored).toStrictEqual([
      { Key: "env", Value: "prod" },
      { Key: "team", Value: "web" },
    ])
  })

  it("changes only the value of an existing key", async () => {
    stored = [
      { Key: "env", Value: "prod" },
      { Key: "team", Value: "web" },
    ]

    await writer().onPut("env", "dev", "env")

    expect(stored).toStrictEqual([
      { Key: "env", Value: "dev" },
      { Key: "team", Value: "web" },
    ])
  })

  it("adds the first tag to an untagged bucket", async () => {
    stored = []

    await writer().onPut("env", "prod")

    expect(stored).toStrictEqual([{ Key: "env", Value: "prod" }])
  })

  it("writes the set without a removed key", async () => {
    stored = [
      { Key: "env", Value: "prod" },
      { Key: "team", Value: "web" },
    ]

    await writer().onRemove("env")

    expect(stored).toStrictEqual([{ Key: "team", Value: "web" }])
    expect(sent("DeleteBucketTaggingCommand")).toHaveLength(0)
  })

  it("removes the last tag with DeleteBucketTagging", async () => {
    await writer().onRemove("env")

    expect(sent("PutBucketTaggingCommand")).toHaveLength(0)
    expect(sent("DeleteBucketTaggingCommand")).toHaveLength(1)
  })

  it("writes nothing when the read fails", async () => {
    const denied = new Error("Access Denied")
    denied.name = "AccessDenied"
    sdk.setHandler("GetBucketTaggingCommand", () => {
      throw denied
    })

    await expect(writer().onPut("team", "web")).rejects.toThrow("Access Denied")
    expect(sent("PutBucketTaggingCommand")).toHaveLength(0)
    expect(sent("DeleteBucketTaggingCommand")).toHaveLength(0)
  })

  it("runs one edit a bucket at a time across writers, so an add survives removing the last tag", async () => {
    let released = false

    sdk.setHandler("GetBucketTaggingCommand", async () => {
      sdk.setHandler("GetBucketTaggingCommand", read)
      await vi.waitFor(() => {
        expect(released).toBeTruthy()
      })

      return read()
    })

    // A second writer, as the page has after leaving and coming back.
    const add = writer().onPut("team", "web")
    const remove = writer().onRemove("env")

    await vi.waitFor(() => {
      expect(sent("GetBucketTaggingCommand")).toHaveLength(1)
    })
    released = true
    await Promise.all([add, remove])

    expect(sent("GetBucketTaggingCommand")).toHaveLength(2)
    expect(sent("DeleteBucketTaggingCommand")).toHaveLength(0)
    expect(stored).toStrictEqual([{ Key: "team", Value: "web" }])
  })

  it("refuses a rename onto a key that was added since the editor read", async () => {
    stored = [
      { Key: "env", Value: "prod" },
      { Key: "owner", Value: "web" },
    ]

    await expect(writer().onPut("owner", "prod", "env")).rejects.toThrow(
      "A tag with key owner already exists",
    )
    expect(sent("PutBucketTaggingCommand")).toHaveLength(0)
    expect(stored).toStrictEqual([
      { Key: "env", Value: "prod" },
      { Key: "owner", Value: "web" },
    ])
  })

  it("refuses a new tag whose key was added since the editor read", async () => {
    await expect(writer().onPut("env", "dev")).rejects.toThrow(
      "A tag with key env already exists",
    )
    expect(sent("PutBucketTaggingCommand")).toHaveLength(0)
  })

  it("runs the next edit after one that failed", async () => {
    sdk.setHandler("PutBucketTaggingCommand", () => {
      sdk.setHandler(
        "PutBucketTaggingCommand",
        (input: PutBucketTaggingCommandInput) => {
          stored = input.Tagging?.TagSet ?? []

          return {}
        },
      )
      throw new Error("InvalidTag")
    })

    const tags = writer()
    const failed = tags.onPut("a", "1")
    const next = tags.onPut("b", "2")

    await expect(failed).rejects.toThrow("InvalidTag")
    await next

    expect(stored).toStrictEqual([
      { Key: "env", Value: "prod" },
      { Key: "b", Value: "2" },
    ])
  })
})
