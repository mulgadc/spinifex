import { describe, expect, it } from "vitest"

import { migrationError } from "./real-client"

describe("migrationError", () => {
  it("keeps the code and the text that AWS returned", () => {
    const err = migrationError(
      "VerifyConnection",
      400,
      JSON.stringify({
        __type: "ValidationException",
        message:
          "AWS IAM Roles Anywhere CreateSession failed: HTTP 403 AccessDeniedException: Unable to assume role",
      }),
    )

    expect(err.name).toBe("ValidationException")
    expect(err.status).toBe(400)
    expect(err.message).toContain("HTTP 403 AccessDeniedException")
  })

  it("drops a namespace from the code", () => {
    const err = migrationError(
      "DescribeConnections",
      404,
      JSON.stringify({ __type: "com.example#ResourceNotFoundException" }),
    )

    expect(err.name).toBe("ResourceNotFoundException")
    expect(err.message).toBe("DescribeConnections failed: 404")
  })

  it("keeps a body that is not JSON", () => {
    const err = migrationError("CreateConnection", 502, "Bad Gateway")

    expect(err.name).toBe("SignedFetchError")
    expect(err.message).toBe("Bad Gateway")
  })
})
