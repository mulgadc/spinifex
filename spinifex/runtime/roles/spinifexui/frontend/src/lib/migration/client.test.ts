import { describe, expect, it, vi } from "vitest"

import { type AssessmentActions, createMigrationClient } from "./client"
import { createMockMigrationClient } from "./mock-client"

describe("createMigrationClient", () => {
  it("uses the mock for every action when no real group is given", () => {
    const mock = createMockMigrationClient()
    const client = createMigrationClient(mock, {})

    expect(client.CreateConnection).toBe(mock.CreateConnection)
    expect(client.CreateCopyTask).toBe(mock.CreateCopyTask)
  })

  it("replaces a whole group with the real actions", () => {
    const mock = createMockMigrationClient()

    const real: AssessmentActions = {
      StartAssessment: vi.fn(),
      DescribeAssessments: vi.fn(),
      GetAssessmentResults: vi.fn(),
      GenerateBundle: vi.fn(),
    }

    const client = createMigrationClient(mock, { assessment: real })

    expect(client.StartAssessment).toBe(real.StartAssessment)
    expect(client.GenerateBundle).toBe(real.GenerateBundle)
    expect(client.CreateConnection).toBe(mock.CreateConnection)
  })
})
