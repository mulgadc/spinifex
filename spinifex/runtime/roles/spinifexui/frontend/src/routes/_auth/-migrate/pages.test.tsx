import { screen, within } from "@testing-library/react"
import userEvent from "@testing-library/user-event"
import type { ReactElement } from "react"
import { beforeEach, describe, expect, it, vi } from "vitest"

vi.mock("@tanstack/react-router", async (importOriginal) => {
  const { mockRouter } = await import("@/test/router")

  return await mockRouter(importOriginal)
})

import {
  BUNDLE_MS,
  CHECK_MS,
  createMockMigrationClient,
  DISCOVERY_MS,
  type MockMigrationClient,
  sampleConnectionCode,
} from "@/lib/migration/mock-client"
import { MigrationClientContext } from "@/lib/migration/queries"
import { SPIKE_FIXTURE } from "@/lib/migration/spike-fixture"
import { createTestQueryClient, renderWithClient } from "@/test/render"

import { AssessmentPage } from "./assessment-page"
import { ConnectPage } from "./connect-page"
import { CopyPage } from "./copy-page"

const NO_MAPPINGS = { Regions: {}, AvailabilityZones: {}, InstanceTypes: {} }

let clock = 0
let client: MockMigrationClient

function renderPage(page: ReactElement) {
  return renderWithClient(
    <MigrationClientContext value={client}>{page}</MigrationClientContext>,
    createTestQueryClient(),
  )
}

async function assessed(): Promise<{ connectionId: string; id: string }> {
  const { Connection } = await client.CreateConnection({
    Name: "spinny-shop",
    ClientToken: "conn",
  })

  await client.VerifyConnection({
    ConnectionId: Connection.ConnectionId,
    ConnectionCode: sampleConnectionCode(Connection.ConnectionId),
  })

  const { AssessmentId } = await client.StartAssessment({
    ConnectionId: Connection.ConnectionId,
    Regions: ["ap-southeast-2"],
    ClientToken: "asmt",
  })

  clock += DISCOVERY_MS + CHECK_MS

  return { connectionId: Connection.ConnectionId, id: AssessmentId }
}

describe("migration pages", () => {
  beforeEach(() => {
    sessionStorage.clear()
    clock = 1_000_000
    client = createMockMigrationClient({ now: () => clock })
  })

  describe("ConnectPage", () => {
    it("binds the account from a pasted code, with no account ID input", async () => {
      const user = userEvent.setup()

      renderPage(<ConnectPage />)

      await user.click(
        await screen.findByRole("button", { name: "Create connection" }),
      )

      await expect(
        screen.findByTestId("stack-step"),
      ).resolves.toBeInTheDocument()
      expect(screen.queryByLabelText(/account id/iu)).not.toBeInTheDocument()

      await user.click(
        screen.getByRole("button", { name: "Fill sample code (mock)" }),
      )
      await user.click(
        screen.getByRole("button", { name: "Verify connection" }),
      )

      const connected = await screen.findByTestId("connected")

      expect(
        within(connected).getByText(SPIKE_FIXTURE.Source.AwsAccountId),
      ).toBeInTheDocument()
    })

    it("shows the refusal for a damaged code", async () => {
      const user = userEvent.setup()

      await client.CreateConnection({ Name: "spinny-shop", ClientToken: "c" })
      renderPage(<ConnectPage />)

      await user.type(
        await screen.findByLabelText("Connection code"),
        "spxmig1.damaged",
      )
      await user.click(
        screen.getByRole("button", { name: "Verify connection" }),
      )

      await expect(
        screen.findByText("The code was not accepted"),
      ).resolves.toBeInTheDocument()
      expect(screen.queryByTestId("connected")).not.toBeInTheDocument()
    })
  })

  describe("AssessmentPage", () => {
    it("shows the map, the verdict banner and the capacity warning", async () => {
      await assessed()
      renderPage(<AssessmentPage />)

      const verdict = await screen.findByTestId("verdict")

      expect(verdict).toHaveAttribute(
        "data-verdict",
        SPIKE_FIXTURE.Verdict.Verdict,
      )
      expect(
        within(verdict).getByText(SPIKE_FIXTURE.Verdict.Banner),
      ).toBeInTheDocument()

      const map = await screen.findByTestId("resource-map")

      expect(within(map).getAllByText("spinny-vpc").length).toBeGreaterThan(0)
      expect(within(map).getAllByText("spinny-db-1").length).toBeGreaterThan(0)
      expect(screen.getByTestId("capacity")).toHaveTextContent(
        "It does not stop the migration.",
      )
    })
  })

  describe("CopyPage", () => {
    it("shows the block counters and the AMI for each root volume", async () => {
      const { connectionId, id } = await assessed()

      await client.GenerateBundle({
        AssessmentId: id,
        TargetBucketS3Uri: "s3://spinny-shop-migration",
        Mappings: NO_MAPPINGS,
        ClientToken: "b",
      })

      await client.CreateCopyTask({
        ConnectionId: connectionId,
        AssessmentId: id,
        ServiceRoleArn:
          "arn:aws:iam::000000000000:role/spinifex-migration-copy",
        Pass: "initial",
        Volumes: [],
        Buckets: [],
        ClientToken: "copy",
      })

      clock += BUNDLE_MS + 3_600_000
      renderPage(<CopyPage />)

      const task = await screen.findByTestId("copy-task")
      const [rootVolume] = SPIKE_FIXTURE.Volumes

      if (!rootVolume?.ImageId) {
        throw new Error("the fixture's first volume has no AMI")
      }

      const row = task.querySelector(
        `[data-volume="${rootVolume.SourceVolumeId}"]`,
      )

      if (!(row instanceof HTMLElement)) {
        throw new TypeError("no row for the root volume")
      }

      const total = rootVolume.BlocksTotal.toLocaleString()

      expect(within(row).getByText(`${total} of ${total}`)).toBeInTheDocument()
      expect(within(row).getByText(rootVolume.ImageId)).toBeInTheDocument()
    })
  })
})
