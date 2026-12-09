import { describe, expect, it } from "vitest"

import { versionRowId } from "@/lib/s3-versions"

import { versionRows } from "./object-rows"

const older = new Date("2026-12-01T00:00:00Z")
const newer = new Date("2026-12-02T00:00:00Z")

describe("versionRows", () => {
  it("places a delete marker between versions by its date", () => {
    const middle = new Date("2026-12-01T12:00:00Z")

    const rows = versionRows(
      {
        $metadata: {},
        Versions: [
          {
            Key: "c.txt",
            VersionId: "c2",
            IsLatest: true,
            LastModified: newer,
          },
          {
            Key: "c.txt",
            VersionId: "c1",
            IsLatest: false,
            LastModified: older,
          },
        ],
        DeleteMarkers: [
          {
            Key: "c.txt",
            VersionId: "cm",
            IsLatest: false,
            LastModified: middle,
          },
        ],
      },
      "photos",
      "",
    )

    expect(rows.map((row) => row.versionId)).toStrictEqual(["c2", "cm", "c1"])
  })

  it("merges versions and delete markers per key, current first, then newest", () => {
    // Predastore's order: each list in key order, newest first in each key.
    const rows = versionRows(
      {
        $metadata: {},
        Versions: [
          {
            Key: "a.txt",
            VersionId: "a2",
            IsLatest: false,
            LastModified: newer,
            Size: 2,
          },
          {
            Key: "a.txt",
            VersionId: "a1",
            IsLatest: false,
            LastModified: older,
            Size: 1,
          },
          {
            Key: "b.txt",
            VersionId: "b1",
            IsLatest: true,
            LastModified: older,
            Size: 3,
          },
        ],
        DeleteMarkers: [
          {
            Key: "a.txt",
            VersionId: "m1",
            IsLatest: true,
            LastModified: newer,
          },
        ],
      },
      "photos",
      "",
    )

    expect(rows.map((row) => row.id)).toStrictEqual([
      versionRowId("a.txt", "m1"),
      versionRowId("a.txt", "a2"),
      versionRowId("a.txt", "a1"),
      versionRowId("b.txt", "b1"),
    ])
    expect(rows[0]).toMatchObject({ deleteMarker: true, latest: true })
    expect(rows[0]?.size).toBeUndefined()
    expect(rows[3]).toMatchObject({ latest: true, size: 3 })
  })

  it("lists keys in S3 order, not JavaScript string order", () => {
    const rows = versionRows(
      {
        $metadata: {},
        Versions: ["\u{10000}", "", "a", "Z"].map((Key) => ({
          Key,
          VersionId: "v",
          IsLatest: true,
        })),
      },
      "photos",
      "",
    )

    expect(rows.map((row) => row.key)).toStrictEqual([
      "Z",
      "a",
      "",
      "\u{10000}",
    ])
  })

  it("shows common prefixes as folders first", () => {
    const rows = versionRows(
      {
        $metadata: {},
        CommonPrefixes: [{ Prefix: "docs/sub/" }],
        Versions: [{ Key: "docs/a.txt", VersionId: "v", IsLatest: true }],
      },
      "photos",
      "docs/",
    )

    expect(rows.map(({ name, folder }) => [name, folder])).toStrictEqual([
      ["sub/", true],
      ["a.txt", false],
    ])
  })

  it("names a nested key by its sub-path when no prefixes come back", () => {
    const rows = versionRows(
      {
        $metadata: {},
        Versions: [{ Key: "docs/sub/c.txt", VersionId: "v", IsLatest: true }],
      },
      "photos",
      "docs/",
    )

    expect(rows.map((row) => row.name)).toStrictEqual(["sub/c.txt"])
  })
})
