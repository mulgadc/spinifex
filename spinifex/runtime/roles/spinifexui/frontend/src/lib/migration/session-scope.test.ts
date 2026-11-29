import { describe, expect, it } from "vitest"

import { claimStorage, OWNER_KEY, sessionTag } from "./session-scope"

function memoryStorage() {
  const items = new Map<string, string>()

  return {
    getItem: (key: string) => items.get(key) ?? null,
    setItem: (key: string, value: string) => {
      items.set(key, value)
    },
    removeItem: (key: string) => {
      items.delete(key)
    },
    items,
  }
}

describe("claimStorage", () => {
  it("drops the records of the previous session in the same tab", () => {
    const storage = memoryStorage()
    const first = sessionTag("ASIAFIRSTUSER0000001")
    const second = sessionTag("ASIASECONDUSER000002")

    claimStorage(storage, first, ["records"])
    storage.setItem("records", "arn:aws:iam::111111111111:role/Discovery")

    expect(claimStorage(storage, first, ["records"])).toBeFalsy()
    expect(storage.getItem("records")).not.toBeNull()

    expect(claimStorage(storage, second, ["records"])).toBeTruthy()
    expect(storage.getItem("records")).toBeNull()
    expect(storage.getItem(OWNER_KEY)).toBe(second)
  })

  it("stores no part of the access key", () => {
    const storage = memoryStorage()

    claimStorage(storage, sessionTag("ASIAFIRSTUSER0000001"), [])

    expect([...storage.items.values()].join(",")).not.toContain("ASIA")
  })
})
