import { describe, expect, it } from "vitest"

import { compareKeys, splitVersionRowId, versionRowId } from "./s3-versions"

describe("compareKeys", () => {
  it("orders keys by UTF-8 bytes, as S3 lists them", () => {
    const keys = ["\u{10000}", "a", "", "Z"]

    expect(keys.toSorted(compareKeys)).toStrictEqual([
      "Z",
      "a",
      "",
      "\u{10000}",
    ])
  })

  it("puts a key before the longer keys it starts", () => {
    expect(compareKeys("a", "a/b")).toBeLessThan(0)
  })
})

describe("versionRowId", () => {
  it("splits back into the key and version, also for a key with the separator", () => {
    expect(
      splitVersionRowId(versionRowId("dir/a version b.txt", "null")),
    ).toStrictEqual({ key: "dir/a version b.txt", versionId: "null" })
  })
})
