import { describe, expect, it } from "vitest"

import { tableEmpty } from "./table-empty"

describe("tableEmpty", () => {
  it("shows the empty text after a successful empty read", () => {
    expect(
      tableEmpty({ isSuccess: true, isError: false }, "No nodes responding."),
    ).toBe("No nodes responding.")
  })

  it("does not show the empty text for a refused read", () => {
    expect(
      tableEmpty({ isSuccess: false, isError: true }, "No nodes responding."),
    ).toBe("Did not load. See the error above.")
  })

  it("does not show the empty text while the read is pending", () => {
    expect(
      tableEmpty({ isSuccess: false, isError: false }, "No nodes responding."),
    ).toBe("Loading…")
  })
})
